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
| `internal/legacy/worker/executor` Git DTOs (`AuthConfig`, `GitAdapter`, `RebaseOutcome`, `MergeStrategy`, `StrategyRebase`, `StrategyMerge`, `StrategySquash`, `NormalizeMergeStrategy`) | `internal/git` (real definitions; update `client`, `internal/worker/runner`, `internal/actor/run`, `internal/actor/mergeapi`, `internal/examples/minimal_domain` to use `internal/git`) |
| `internal/legacy/worker/executor` container DTOs (`ContainerRunRequest`, `ContainerRunResult`, `ContainerRunner`) | `internal/action/runtime` (real definitions; remove the legacy-backed duplicate alias from `internal/action/runtime/alias_nib.go`) |
| `internal/legacy/worker/executor` `TrapRework` (+ `Clone`) | `internal/worker/spec` (real definition; `internal/trap/spec`, `internal/worker/runner`, `internal/actor/run` use `workerspec.TrapRework`) |
| `internal/legacy/worker/executor` shared runner DTOs (`OutcomeStatus`, `StatusSucceeded`, `StatusWaitingHuman`, `StatusPaused`, `StatusFallbackTriggered`, `StatusFailed`, `NodeOutcome`, `ArbitrationDecisionPayload`, `ArbitrationDirectiveAction`, `ArbitrationDirective*`, `ArbitrationResumeDirective`, `ExternalToolEnvConfig`, `PluginResolveConfig`, `NodeStateStore`, `NodeControlPlane`, `MigrationStartBinder`, `SessionBootstrap`, `BoardPostResult`, `LiveSessionRecord`, `LiveSessionRegistry`, `NewLiveSessionRegistry`, `SidecarSession`, `SidecarOpener`, `SidecarRoleWork`, `SidecarRoleQC`, `ErrSidecarSessionNotFound`, `ErrSidecarUnsupported`, `IsSidecarRole`, `NormalizeSidecarRole`, `ExecutionEnv`, `ExecuteNodeRequest`, `ExecuteNodeResult`, `NodeExecutor`, `ExecuteActionRequest`, `ExecuteActionResult`, `ActionExecutor`, `ActionNodeAddress`, `ActionWireValue`, `EncodeActionWireValue`, `ActionRetry`, `SourceCredential`, `MergeStatus`, `MergeStatusSucceeded`, `MergeStatusReworkSource`, `MergeCandidateRequest`, `MergeCandidateResult`, `MergeExecutor`, `PollTrapRequest`, `PollTrapResult`, `TrapPoller`, `WithSecretRedactor`, `SecretRedactorFromContext`, `WithTaskBlobStore`, `TaskBlobStoreFromContext`, `NewScrubbingNodeControlPlane`) | `internal/worker/runner` (real definitions in new `legacy_dto.go`/existing files; remove duplicate aliases from `internal/worker/runner/alias_nib.go`; all callers in `server`, `mcpserver`, `cli`, `uidemo`, `examples`, `actor/run`, `actor/merge`, `actor/gen/merge` switch to `internal/worker/runner`) |
| `internal/legacy/worker/executor` sidecar and solver constants/errors already mirrored by `internal/worker/runner/alias_nib.go` | `internal/worker/runner` real declarations; delete the legacy import from `alias_nib.go` (the file remains present but no longer references `internal/legacy`) |
| `internal/legacy/worker/daemon` action/trap/cleanup DTOs (`CleanupRunRequest`, `CleanupRunResponse`, `ExecuteActionRequest`, `ExecuteActionResponse`, `PollTrapRequest`, `PollTrapResponse`) | `internal/actor/run` (control-plane DTOs used by `RunActor`/dispatcher); convert `ExecuteActionRequest`/`PollTrapRequest` to aliases of `internal/worker/runner` types |
| `internal/legacy/worker/daemon` merge/outcome reports (`MergeOutcomeReport`, `NodeOutcomeReport`) | `internal/actor/run` (shared control-plane/worker RPC DTOs); `internal/actor/merge`, `internal/actor/gen/merge`, `internal/cli`, `internal/examples/minimal_domain` switch to `run.*` |
| `internal/legacy/worker/daemon` log/event DTOs (`LogEvent`, `NodeLogBlobKey`, `EventsTopic`) | `nib/model` for pure wire DTO `LogEvent`/`NodeLogBlobKey` (stdlib-only), with constants (`EventsTopic`, `SidecarEventsTopic`) in `internal/actor/run` or `internal/worker/runner` as appropriate; `server`, `cli`, `uidemo`, `actor/run` switch imports |
| `internal/legacy/worker/daemon` sidecar RPC/wire DTOs (`SidecarAskRequest`, `SidecarAskResponse`, `SidecarGetRequest`, `SidecarGetResponse`, `SidecarResetRequest`, `SidecarResetResponse`, `SidecarRPCError`, `SidecarError*`, `InvokeSidecarAsk`, `InvokeSidecarGet`, `InvokeSidecarReset`, `SidecarSessionStatus`, `SidecarTurnRecord`, `SidecarEvent`, `SidecarEventDelta`, `SidecarEventReasoningDelta`, `SidecarEventsTopic`) | `internal/worker/runner` (wire DTOs shared with `server`/`uidemo`/`mcpserver`) |
| `internal/legacy/worker/daemon` node RPC DTOs (`AbortNodeRequest`, `AbortNodeResponse`, `PauseNodeRequest`, `PauseNodeResponse`, `StartNodeRequest`, `StartNodeResponse`) | `internal/actor/run` (`StartNodeRequest` aliases `runner.ExecuteNodeRequest`; other DTOs define the control-plane wire contract) |
| `internal/legacy/worker/daemon` legacy runtime wiring (`WorkerDaemon`, `New`, `Options`, `LeaseLister`, `ListSlotLeases`, `TaskBlobStoreFromContext`) | Replace legacy wiring in `internal/cli/server_cmd.go`, `internal/cli/worker_cmd.go`, and `internal/examples/minimal_domain` with the existing `nib/worker` + `internal/worker/runner` equivalents; no legacy implementation import remains |
| `internal/legacy/node` control-plane DTOs and constants used by `run`, `server`, `mcpserver`, `cli`, `uidemo`, `examples` (`NodeStatus`, `Status*`, `DecisionCard`, `DecisionCardKind`, `DecisionCardStatus`, `Decision*`, `DecisionAnswer`, `DecisionContextSnapshot`, `TrapOption`, `TrapAnswer`, `EnqueueInterjection*`, `DrainInterjections*`, `HasPendingInterjections*`, `Interjection*`, `GetNodeStateReq/Resp`, `SubmitDecisionReq/Resp`, `StartOrResumeReq/Resp`, `PauseNodeReq/Resp`, `AdvanceForReworkReq/Resp`, `ResetForRerunReq/Resp`, `SeedReusedNodeReq/Resp`, `RecordAfterStepsReq/Resp`, `RaiseTrapDecisionReq/Resp`, `RegisterManagedBranchReq`, `BranchOutboxMessageID`, `NodeOutboxMessageID`, `ReusedNodeOrigin`, `NodeEventNotification`, `*Summary` types, `SourceRef`, `RefEntry`, `RefKind*`, `AfterStepRecord`, `ErrInvalidDecision`, `ErrInvalidInput`, `ErrInvalidState`, `ErrInvalidActorID`, `ErrorCode*`, `ActorType`, `ConfigResolver`, `SlotManager`, `RunNotifier`, `ReminderScheduler`, actor-ID helpers `EncodeNodeActorID`/`DecodeNodeActorID`) | `internal/actor/run` (shared control-plane DTOs and actor-ID helpers); `internal/legacy/node` keeps real type aliases/forwarders until Slice 215c deletion |
| `internal/legacy/node` client wiring (`ClientStub`, `NewClientStub`, `NewClientStubForNode`, `RemoteNodeControlPlane`, `NewRemoteNodeControlPlane`, `NewRemoteNodeControlPlaneForNode`) | `internal/actor/run` (moved implementation/interface seam used by `run` and `server`); `internal/legacy/node` forwards to `internal/actor/run` until 215c |
| `internal/legacy/node/sofahooks` (`New`, `BuildWorkerConfigSummary`) | `internal/actor/run/sofahooks` (already exists; move the missing `BuildWorkerConfigSummary` implementation there and switch all callers) |
| `internal/legacy` imports in `internal/legacy/**` and transitional `*/alias_nib.go` | Exempt in 215b (except duplicate declarations must be removed); all transitional aliases deleted in Slice 215c |

## Relocation Notes

- `internal/actor/run` already defines `AfterStepRecord` (run-side authoritative wire value) and
  `RegisterManagedBranchReq` (git branch kind); legacy node mirror/RPC shapes that collide keep
  distinct names (`NodeAfterStepRecord`, `NodeRegisterManagedBranchReq`) while legacy/node aliases
  preserve legacy callers until 215c.
- `internal/legacy/node` and `internal/legacy/worker/daemon` become thin alias/forwarder packages
  over the destination packages in this slice; their actor/daemon implementation bodies remain
  untouched for deletion in 215c.

