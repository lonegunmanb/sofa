# Plan: Slice 215b — Decouple Callers from `internal/legacy` Types

## 1. Current State (Baseline Findings)

- `internal/legacy/node`, `internal/legacy/node/sofahooks`,
  `internal/legacy/worker/daemon`, and `internal/legacy/worker/executor` are still present
  and are still imported by production and test packages across `internal/actor/run`,
  `internal/server`, `internal/mcpserver`, `internal/cli`, `internal/uidemo`,
  `internal/examples/minimal_domain`, `internal/worker/runner`, `internal/trap/spec`,
  `internal/actor/merge`, `internal/actor/mergeapi`, `internal/actor/gen/merge`, plus the
  transitional `internal/action/runtime/alias_nib.go` and `internal/git/alias_nib.go`.
- Legacy packages do not import the formal destination packages `internal/actor/run`,
  `internal/server`, `internal/worker/runner`, or `nib/model` today, so moving shared DTOs
  there is cycle-free once callers stop importing `internal/legacy/...`.
- Business behavior is already on the Stage 13 architecture (`nib/client`, `TaskActor`,
  `ProcessRegistryActor`, `sofa.worker.v1`, `sofa.merge.v1`); this slice only relocates
  shared structs/constants/errors and updates imports.

## Old-Path Parity Table

| Old flag / caller / field | New destination |
| :--- | :--- |
| `internal/legacy/node` DTOs/constants/errors used by `internal/actor/run` (`DecisionCard`, `DecisionAnswer`, `DecisionContextSnapshot`, `TrapOption`, `NodeStatus`/`Status*`, `StartOrResumeReq/Resp`, `AdvanceForReworkReq/Resp`, `ResetForRerunReq/Resp`, `EnqueueInterjectionReq/Resp`, `RaiseTrapDecisionReq/Resp`, `GetNodeStateReq/Resp`, `NodeEventNotification`, `TrapAnswer`, `PauseNodeReq/Resp`, `SubmitDecisionReq/Resp`, `RecordAfterStepsReq/Resp`, `SeedReusedNodeReq/Resp`, `ReusedNodeOrigin`, `RefEntry`/`RefKind*`, `Config`, `ErrInvalidDecision`, `ErrInvalidInput`, `ErrInvalidState`) | `internal/actor/run` canonical definitions (with `internal/legacy/node` importing/aliasing them where legacy still needs them) |
| `internal/legacy/node` DTOs used by `internal/server`, `internal/mcpserver`, `internal/cli`, `internal/uidemo`, `internal/examples/minimal_domain` (`WorkerConfigSummary`, `SessionConfigSummary`, `GetNodeStateResp`, `DecisionCard`/`DecisionStatus*`/`DecisionKind*`, `EnqueueInterjectionReq/Resp`, `SubmitDecisionReq/Resp`, `InterjectionStatus*`, `ErrInvalid*`, `NodeStatus`/`Status*`, `EncodeNodeActorID`, summaries) | Shared node DTOs re-exported from `internal/actor/run` or defined in `internal/server` per single-owner rule with identical JSON tags/fields; every caller rewired to the canonical package |
| `internal/legacy/node/sofahooks` (`SofaRunHooks`, `New`, `BuildWorkerConfigSummary`) used by `internal/cli`, `internal/server`, `internal/actor/run` tests | `internal/actor/run/sofahooks` (or `internal/server` config summary helper) canonical implementation; callers rewired with no legacy import |
| `internal/legacy/worker/executor` DTOs/spi structs used by `internal/actor/run`, `internal/actor/merge`, `internal/actor/mergeapi`, `internal/server`, `internal/examples/minimal_domain`, `internal/worker/runner`, `internal/trap/spec` (`NodeOutcome`, `OutcomeStatus`, `Status*`, `MergeStatus*`, `NodeExecutionRequest`/`ExecutionEnv`, `ExecuteActionRequest/Result`, `ActionNodeAddress`, `ActionWireValue`, `ActionRetry`, `SourceCredential`, `PollTrapRequest/Result`, `MergeCandidateRequest/Result`, `ArbitrationResumeDirective`, `AuthConfig`, `GitAdapter`, `MergeStrategy`, `ExternalToolEnvConfig`, `TrapRework`) | `internal/worker/runner` canonical definitions (and `nib/model` for dependency-free shared enums if needed); `internal/legacy/worker/executor` imports/aliases them for its own compilation; `alias_nib.go` shims updated to canonical package or removed |
| `internal/legacy/worker/daemon` DTOs/constants used by `internal/actor/run`, `internal/server`, `internal/cli`, `internal/uidemo`, `internal/examples/minimal_domain`, `internal/mcpserver` (`LogEvent`, `EventsTopic`, `NodeLogBlobKey`, `Sidecar*Request/Response/Event/Status/Error*`, `SidecarEventsTopic`, `InvokeSidecar*`, `CleanupRunRequest/Response`, `ExecuteActionRequest/Response`, `PollTrapRequest/Response`, `StartNodeRequest/Response`, `PauseNodeRequest/Response`, `AbortNodeRequest/Response`, `NodeOutcomeReport`, `MergeOutcomeReport`, `New*` helpers) | `internal/server` (log/sidecar wire DTOs) or `internal/worker/runner` (executor-facing daemon DTOs), whichever keeps legacy packages cycle-free; callers rewired with zero legacy import |
| `internal/action/runtime/alias_nib.go`, `internal/git/alias_nib.go`, `internal/worker/runner/alias_nib.go` legacy `worker/executor` aliases | Updated to canonical `internal/worker/runner` / `nib/model` definitions (or removed when no callers remain) |
| Existing JSON/CLI/API fields on `DecisionCard`, `GetNodeStateResp`, `Sidecar*`, `WorkerConfigSummary`, `JobOutcome`, and moved executor DTOs | Preserved byte-for-byte field names/JSON tags/omitempty semantics; verified by compat round-trip and server/MCP/CLI tests |

## 2. Migration Strategy (Structural-Only)

1. **Inventory & ownership**: use `gopls references` and `rg` to map every imported legacy
   symbol, then choose one canonical owner per moved type so no package outside
   `internal/legacy` needs a legacy import and no import cycle is created.
2. **Move DTO definitions**: move pure structs/constants/errors to their owner package with
   identical tags and methods. Keep thin aliases/forwarders inside `internal/legacy` only
   where legacy internal files still need them, so `internal/legacy/**` still builds.
3. **Rewire imports mechanically**: update each production file listed in the slice
   blueprint and all non-legacy tests to import the canonical owner. Remove transitional
   `alias_nib.go` legacy imports.
4. **Verify no behavior drift**: run targeted package tests before and after; add negative
   and compatibility tests covering JSON round-trips, invalid/stale requests, and boundary
   guards (zero legacy imports outside `internal/legacy`, zero `sofa/internal` imports in
   `nib/`).

## 3. Negative & Adversarial Tests

- `TestSlice215bNoLegacyImportsOutsideLegacy` (repo boundary scan; excludes
  `internal/legacy/**` and asserts zero `internal/legacy/` imports elsewhere).
- `TestSlice215bNoNibInternalImports` (boundary guard for `[NIB001]`; `nib/**` must not
  import `sofa/internal`).
- Moved-DTO compatibility tests: JSON round-trip and `omitempty` parity for
  `DecisionCard`, `GetNodeStateResp`, `Sidecar*`, `WorkerConfigSummary`, and executor
  outcome/request types.
- Negative/invalidation tests: invalid `SubmitDecisionReq`/`EnqueueInterjectionReq`
  inputs and invalid state/decision sentinel behavior remain identical after the move.
- Rerun/idempotency test: repeated canonical DTO round-trip/decoding yields stable
  canonical output, and replaying a stale/duplicate request is rejected with the same
  sentinel.

## 4. Verification

- `gofmt -w` on changed Go files
- `go build ./...`
- `go test ./internal/server/... ./internal/mcpserver/... ./internal/cli/... ./internal/uidemo/... ./internal/worker/runner/...`
- `go test -race -count=1` on changed packages
- `go run ./cmd/nibboundary ./nib/...`
- `go run scripts/check-go-quality.go`
