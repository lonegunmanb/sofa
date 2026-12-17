# Plan — Slice 213a

## Architecture

- Extend the merge actor contract with task-oriented effects that are driven through `nib/client`:
  submit, query/reconcile, cancel, and acknowledge terminal.
- Represent each merge ticket's nib task state in the persisted merge domain (task ID, generation,
  submission timestamp, terminal adoption marker, acknowledgment marker).
- Replace `TryDispatch`/`LaunchClaimed`/`SweepReleases` registry-slot transitions with task
  submission, tracking, terminal adoption, and `AckTaskTerminal` retry transitions.
- Implement the client boundary in a focused adapter using `*nibclient.Client`; keep the Dapr
  client provider for actor plumbing only.

### Contract shape

- A deterministic task identity is derived from the merge actor, ticket, run, and merge epoch.
- Dispatch submits one `model.TaskSpec` with `Executor: "sofa.merge.v1"` through the injected
  `nib/client` boundary and persists `TaskID`, `Generation`, and submission state before moving on.
- Polling reads `GetTask`; terminal statuses are adopted only after artifacts are pinned, the
  adopted terminal result is persisted in merge state, and only then is `AckTaskTerminal` called.
- Failed `AckTaskTerminal` calls remain durable retry work and never trigger a second `SubmitTask`.
- Cancellation issues `CancelTask` and retains retry state until the terminal cancellation receipt is
  adopted and acknowledged.

### Single-cut adoption sequence

- Turn 1 (`TrackTask`): call `GetTask`; on a terminal receipt, read the merge checkpoint blob, pin
  any consumed output artifacts, and persist the adopted rich result into merge domain state.
- Turn 2 (`AckTerminal`): call `AckTaskTerminal` only for tickets whose terminal state is already
  persisted, then clear the retry obligation in the next state save. A crash between the two turns
  retries the acknowledgement without ever resubmitting the merge task.

### Verified source coordinates

- Contract: `contracts/actors/merge_spec.go` (`MergeCtrl` ~210, `MergeEffects` ~247,
  `OnTryDispatch` ~260, `OnLaunchClaimed` ~320, `OnSweepReleases` ~378, `OnCancelByRun` ~475).
- Production generated actor: `internal/actor/gen/merge/merge_actor.gen.go` (`MergeActor` ~27,
  `runTryDispatchOnce` ~220, `runLaunchClaimedOnce` ~746), with hand-written facades in
  `internal/actor/gen/merge/actor.go` (`Options` ~39, `NewMergeActor` ~61, `ReminderCall` ~528),
  `effects.go` (`ClaimSlot` ~59, `ReleaseClaim` ~120, `LaunchWorker` ~170), `logic.go`,
  `types.go`, and `domain/{state,logic}.go`.
- Legacy/shared package: `internal/actor/merge/types.go` owns `SlotManager` and shared DTOs;
  `internal/actor/merge/actor.go` still has `ClaimSlot`/`ReleaseSlot` paths and `ClientStub`
  (~2113). `internal/actor/run/**` and `internal/cli/server_cmd.go` depend on
  `merge.NewClientStub`/`ClientStub`; preserve those symbols. `internal/actor/run/**` must not be
  edited.
- `server_cmd.go` registers `genmerge.NewMergeActor` with `ClientProvider`, `BlobStore`, and
  `RelayPublisher`; add optional `TaskClient`/artifact-pin boundaries without breaking these
  callers.
- `nib/client.Client` methods: `SubmitTask(model.TaskSpec, SubmitTaskOptions)`,
  `GetTask(taskID, generation)`, `CancelTask(task.CancelTaskReq)`, and
  `AckTaskTerminal(task.AckTaskTerminalReq)`. `GetTaskResp` exposes `Terminal` and
  `CheckpointBlobKey`; `sofa.merge.v1` writes `mergeDigestInput` JSON at the checkpoint blob key.
- `TaskActor.Cancel` writes a tombstone when the task does not exist yet, so queued merge tickets
  can be cancelled through `nib/client.CancelTask` using their deterministic task ID.

## Constraints

- Do not modify `internal/actor/run/**`.
- Never hand-edit generated files under `internal/actor/gen/merge/` or `verification/tla/generated/`.
- Respect `.golangci.yml` complexity and lint gates without adding unjustified `//nolint` comments.

## Verification

1. Targeted merge actor and generated merge tests.
2. `go run ./cmd/sofa-spec-gen` regeneration.
3. `bash scripts/verify-tla.sh` without `--force`.
4. `go run ./cmd/nibboundary ./nib/...`.
5. `go run ./scripts/check-go-quality.go`.

## Implementation notes

- `sofa-spec-gen` owns only `internal/actor/gen/merge/domain_iface.gen.go` and
  `internal/actor/gen/merge/merge_actor.gen.go`. The remaining files in
  `internal/actor/gen/merge/` are hand-written facades around the generated
  interfaces and must be updated alongside the contract.
- `nib/client.Client` exposes `SubmitTask(ctx, model.TaskSpec, SubmitTaskOptions)`,
  `GetTask(ctx, taskID, generation)`, `CancelTask(ctx, task.CancelTaskReq)`, and
  `AckTaskTerminal(ctx, task.AckTaskTerminalReq)`. Define a narrow
  `MergeTaskClient` interface in `internal/actor/merge` satisfied by
  `*nib/client.Client` so tests can assert exact call order while production
  uses the standard HTTP SDK.
- `model.TaskSpec` identity must satisfy
  `TaskID == model.TaskID(Owner, Generation)`. The deterministic merge task
  identity is derived from the merge actor id, ticket id, run id, and merge
  epoch; `Owner.Namespace` uses the sofa brand namespace, `Owner.Kind` is
  `"MergeTicket"`, `Owner.ID` is the run id, and `Owner.SubID` is the ticket id.
- `SofaMergeTaskPayload` already carries the opaque merge request. The merge
  checkpoint blob key reported by `GetTaskResp.CheckpointBlobKey` contains
  `mergeDigestInput` JSON (`merge_status`, `target_branch`, `latest_target_sha`,
  `merged_commit_sha`, `conflict_files`, `failure_report`, `error`) which maps
  back to `runner.MergeCandidateResult`.
- Cancellation uses `CancelTask` with a strictly increasing `ControlVersion`
  persisted per ticket. Queued tasks interrupted before submission rely on the
  pre-submit tombstone written by `TaskActor.Cancel`.
- Terminal adoption is split into two generated turns: `TrackTask` calls
  `GetTask`, optionally pins artifacts, and commits the adopted terminal result;
  `AckTerminal` calls `AckTaskTerminal` only after that durable commit and
  clears the acknowledgement obligation on success. A retry never submits a new
  task for an already adopted receipt.
- The legacy `contracts/actors/merge_registry_compose.go` declaration still
  participates in the TLA+ lock, so the implementation must either keep its
  compile-time anchors decoupled from `MergeEffects` or retire the obsolete
  cluster declaration together with its lock entry, while preserving the
  specgen compose tests.

### Verified coordinates and final design (pre-implementation)

- Contract: `contracts/actors/merge_spec.go` (`MergeCtrl` L214, `MergeEffects`
  L247, `OnTryDispatch` L259, `OnLaunchClaimed` L331, `OnSweepReleases` L379,
  `OnAdmitTicket` L409, `OnReportCandidateResult` L436, `OnCancelByRun` L474,
  `OnWorkerDead` L519, `Query_GetState` L546).
- Legacy compose: `contracts/actors/merge_registry_compose.go` (`//sofa:compose`
  L20, `ComposeMergeAndRegistry` L73, `ClusterInv_InFlightClaimConsistent` L78,
  `ClusterLive_NoLeakedClaimWhenIdle` L96). `specgen.ParseComposeFile` only
  reads directives and `WireRPC`/`WireOutbox`/`TicketClaim` AST calls and maps
  receivers by parameter position; it does not inspect [E]ffects method
  signatures or Go function bodies. Therefore the legacy M2b cluster can stay
  byte-identical by passing a local `MergeRegistryBindings` anchor instead of
  `MergeEffects`, while `MergeEffects` drops all ProcessRegistry methods.
- Generated files: `internal/actor/gen/merge/domain_iface.gen.go` and
  `internal/actor/gen/merge/merge_actor.gen.go` only. Hand-written facades:
  `actor.go` (`Options` L41, `NewMergeActor` L61, `EnqueueCandidate` L209,
  `ReportCandidateResult` L361, `CancelByRun` L423, `OnWorkerDead` L478,
  `GetState` L515, `ReminderCall` L528), `effects.go`, `logic.go`, `types.go`,
  `recover.go`, and `domain/{state,logic}.go`.
- Task-backed control projection: `Queue`, `TicketRuns`, `DispatchPhase`
  (`IDLE/SUBMITTED/CANCELING/ACKING`), `InFlight`, `PendingAck`, `LatestEpoch`.
  Remove `TicketClaims`, `InFlightClaim`, and `PendingReleases` from
  `MergeCtrl`; keep `Queue`/`TicketRuns`/`InFlight`/`LatestEpoch` semantics.
- Task-backed actions: `TryDispatch` (BeginSubmit + `SubmitTask`), `TrackTask`
  (`GetTask` + checkpoint read + optional upper-layer pin + terminal adoption),
  `AckTerminal` (`AckTaskTerminal`), `AdmitTicket`, `CancelTicket` (with
  `CancelTask`), `GetMergeState`. Remove `LaunchClaimed`, `SweepReleases`,
  `ReportOutcome`, and `WorkerDeadTicket`.
- Domain state stores per-ticket deterministic `TaskID`, `TaskGeneration`,
  `TaskIssuedAt`, `TaskControlVersion`, `TaskState` (pending/submitting/
  submitted/canceling), and a durable `AckObligations` map so terminal adoption
  survives a crash before `AckTaskTerminal`. `TrackTask` persists adoption
  (including the `MERGE_TO_RUN` notice) before `AckTerminal` runs; a failed ACK
  retries without resubmitting. `CancelTask` on a task that actually exists
  must flow through `TrackTask` to adopt and acknowledge the CANCELED terminal
  receipt; only never-submitted tickets can be dropped after tombstone cancel.
- `internal/actor/merge`: preserve all shared DTO aliases, `RegisterManagedBranchReq`,
  `ConfigResolver`, `RunMergeNotifier`, `ReminderScheduler`, and
  `merge.NewClientStub`/`ClientStub` (used by `internal/cli/server_cmd.go:1327`
  and `internal/actor/run/**` integration tests). Retire the dead legacy
  `internal/actor/merge.MergeActor` slot-manager implementation (no references
  outside that package) and replace it with the narrow `MergeTaskClient`
  interface + deterministic `TaskSpec` builder + standard `*nib/client.Client`
  adapter. Rewrite legacy `merge_test.go`/`candidate_sha_test.go` accordingly;
  update or retire legacy integration tests in that package.
- `internal/actor/gen/merge`: rewrite facades/domain state/logic/recover around
  the new actions. Rename `SlotRetryInterval` only if needed; keep
  `Options.ClientProvider`, `BlobStore`, `RelayPublisher`, `RunNotifier`,
  `ReminderScheduler`, `BaseContext`, and the deprecated `SlotRetryInterval`
  field so `internal/cli/server_cmd.go` and `internal/actor/run/**`
  integration tests still compile (`run/**` must not be edited). Add
  `TaskClient MergeTaskClient` and optional `ArtifactPinner` to `Options`.
- Integration-tagged tests under `internal/actor/run/**` are excluded from
  `scripts/check-go-quality.go`; they must remain untouched. Unit tests under
  `internal/actor/gen/merge` (`merge_test.go`, `recover_issue57_test.go`,
  `tolerations_test.go`) must be rewritten for the task-backed flow; formal
  tests remain build-tagged `formal`.
