# Plan: Slice 215b — Decouple Callers from `internal/legacy` Types

## 1. Baseline Findings

- `rg 'internal/legacy'` currently hits 55 non-legacy production Go files plus dozens of
  outer-package test files.
- Dependency directions confirmed with `go list`:
  - `internal/worker/runner` imports `internal/action/runtime`, `internal/git`,
    `internal/trap/spec`, and `internal/worker/spec`; those packages therefore cannot import
    `internal/worker/runner`.
  - `internal/actor/run`, `internal/actor/merge`, `internal/actor/mergeapi`, `internal/server`,
    `internal/mcpserver`, `internal/uidemo`, `internal/cli`, and
    `internal/examples/minimal_domain` can import `internal/worker/runner` without a cycle.
  - `nib/model` must remain stdlib-only.
- `internal/legacy/worker/executor` hosts DTOs and interfaces consumed by runner, run,
  mergeapi, merge, server, trap/spec, and action/runtime. DTOs used by `internal/action/runtime`,
  `internal/git`, or `internal/trap/spec` must land in those packages or `nib/model` to avoid
  import cycles.

## Old-Path Parity Table

| Old import / type / caller | New destination |
| :--- | :--- |
| `internal/legacy/node` DTOs (`NodeStatus`, `Status*`, `DecisionCard`, `DecisionCardKind`, `DecisionCardStatus`, `Decision*`, `TrapOption`, `TrapAnswer`, `EnqueueInterjection*`, `Interjection*`, `GetNodeStateReq/Resp`, `SubmitDecisionReq/Resp`, `StartOrResumeReq/Resp`, `PauseNodeReq/Resp`, `AdvanceForReworkReq/Resp`, `ResetForRerunReq/Resp`, `SeedReusedNodeReq/Resp`, `RecordAfterStepsReq/Resp`, `RaiseTrapDecisionReq/Resp`, `RegisterManagedBranchReq`, `ReusedNodeOrigin`, `NodeEventNotification`, `*Summary` types, `SourceRef`, `RefEntry`, `RefKind*`, `AfterStepRecord`, `ErrInvalidDecision`, `ErrInvalidInput`, `ErrInvalidState`) | `internal/actor/run` (shared control-plane DTOs) or `internal/server` (server-only views); `internal/legacy/node` keeps type aliases until Slice 215c deletion |
| `internal/legacy/node` `EncodeNodeActorID` / `DecodeNodeActorID`, `ClientStub` / `NewClientStubForNode`, `RemoteNodeControlPlane` / `NewRemoteNodeControlPlaneForNode` | `internal/actor/run` (client side) with compatibility aliases left in `internal/legacy/node` |
| `internal/legacy/node/sofahooks` (`New`, `BuildWorkerConfigSummary`) | `internal/actor/run/sofahooks` |
| `internal/legacy/worker/executor` Git DTOs (`AuthConfig`, `GitAdapter`, `RebaseOutcome`, `MergeStrategy`, `Strategy*`, `NormalizeMergeStrategy`) | `internal/git` |
| `internal/legacy/worker/executor` container DTOs (`ContainerRunRequest`, `ContainerRunResult`, `ContainerRunner`) | `internal/action/runtime` |
| `internal/legacy/worker/executor` `TrapRework` | `internal/worker/spec` (or `nib/model` if pure) |
| `internal/legacy/worker/executor` remaining DTOs/interfaces used by runner/run/mergeapi/merge/server (`NodeOutcome`, `OutcomeStatus`, `Status*`, `ExecuteNodeRequest/Result`, `ExecutionEnv`, `MergeCandidateRequest/Result`, `MergeStatus*`, `Action*`, `PollTrapRequest/Result`, `Sidecar*`, `LiveSession*`, `Arbitration*`, `ExternalToolEnvConfig`, `PluginResolveConfig`, `NodeControlPlane`, `SessionBootstrap`, `BoardPostResult`, `MigrationStartBinder`, `NodeStateStore`, `SourceCredential`, `ErrSidecar*`, `*SidecarRole*`) | `internal/worker/runner` |
| `internal/legacy/worker/daemon` log/event DTOs (`LogEvent`, `NodeLogBlobKey`, `EventsTopic`) | `internal/server` or `nib/model`/`internal/actor/run` as appropriate |
| `internal/legacy/worker/daemon` sidecar DTOs (`SidecarAskRequest/Response`, `SidecarGet*`, `SidecarReset*`, `SidecarEvent*`, `SidecarTurn*`, `SidecarSessionStatus`, `SidecarRPCError`, `SidecarError*`, `SidecarRole*`, `SidecarEventsTopic`) | `internal/server` or `internal/worker/runner` |
| `internal/legacy/worker/daemon` action/trap/merge/cleanup DTOs (`CleanupRunRequest/Response`, `ExecuteActionRequest/Response`, `PollTrapRequest/Response`, `AbortNode*`, `PauseNode*`, `StartNode*`, `MergeOutcomeReport`, `NodeOutcomeReport`, `Options`, `WorkerDaemon`, `LeaseLister`, `ListSlotLeases`) | `internal/worker/runner` (executor-side DTOs) and/or `internal/actor/run` (control-plane DTOs); `daemon`-only runtime host wiring is removed/replaced |
| `internal/legacy` imports in `internal/legacy/**` and transitional `*/alias_nib.go` | Exempt in 215b; deleted in Slice 215c |

