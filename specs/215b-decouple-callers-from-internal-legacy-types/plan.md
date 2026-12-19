# Plan: Slice 215b — Decouple Callers from `internal/legacy` Types

## 1. Baseline Findings

- `internal/legacy/node`, `internal/legacy/node/sofahooks`,
  `internal/legacy/worker/daemon`, and `internal/legacy/worker/executor` were imported by
  production and test packages across `internal/actor/run`, `internal/server`,
  `internal/mcpserver`, `internal/cli`, `internal/uidemo`,
  `internal/examples/minimal_domain`, `internal/worker/runner`, `internal/trap/spec`,
  `internal/actor/merge`, `internal/actor/mergeapi`, `internal/actor/gen/merge`, plus the
  transitional `internal/action/runtime/alias_nib.go`, `internal/git/alias_nib.go`, and
  `internal/worker/runner/alias_nib.go`.
- At the start of the slice `internal/legacy/node` owned the shared Node DTOs and
  `internal/legacy/worker/{daemon,executor}` owned the daemon/executor wire DTOs, while
  the canonical packages only held their own internals.
- The relocation is structural: no business logic, scheduling transition, actor state
  machine, JSON field name, or CLI flag changes.

## Old-Path Parity Table

| Old flag / caller / field | New destination |
| :--- | :--- |
| `internal/legacy/node/types.go` DTOs/constants/errors (`NodeStatus`/`Status*`, `DecisionCard*`, `DecisionCategory`, `DecisionAnswer`, `DecisionContextSnapshot`, `TrapOption`, `ArbitrationDecisionContext`, `Interjection*`, `StartOrResume*`, `OnWorkerDeadResp`, `PauseNode*`, `AdvanceForRework*`, `ResetForRerun*`, `ReportNodeOutcomeResp`, `SubmitDecision*`, `GetNodeState*`, `SessionConfigSummary`, `ReusedNodeOrigin`, `SeedReusedNode*`, `AfterStepRecord` -> `NodeAfterStepRecord`, `RecordAfterSteps*`, `EpochFencedResp`, `MintScopedBlobURL*`, `RegisterCheckpointBranchReq`, `BindMigrationStart*`, `GetMigrationStart*`, `RegisterWorkBranchReq`, `BeginCheckpoint*`, `AppendFinalSHAReq`, `CompleteCheckpointReq`, `ListCheckpoints*`, `ListConversation*`, `PostBoardMessage*`, `BootstrapSessionContext*`, `EnqueueInterjection*`, `DrainInterjections*`, `HasPendingInterjections*`, `QCLedgerSnapshot*`, `DispatchSpec`, `NodeEventNotification`, `TrapAnswer`, `TryDispatch*`, `RaiseTrapDecision*`, `ErrInvalid*`, `Encode/DecodeNodeActorID`, `BranchOutboxMessageID`, `NodeOutboxMessageID`) | `internal/actor/run/{node_types.go,types.go,node_dto_core.go}` (with `internal/legacy/node/types.go` kept as thin aliases until 215c) |
| `internal/legacy/node/node_domain.go` domain refs/errors (`RefKind*`, `DomainError`, `SourceRef`, `RefEntry`, `RefRegistration`, `CheckpointRef`, `StartNodeRequest`, `NodeState`, `PublishPayload`, `NodeHooks`, `NodeDomain`, `NoopNodeHooks`, `NoopNodeDomain`, `NewDomainError`, `ErrInvalidRevision`, `ErrProtectedSourceRef`, `ErrRefOwnershipConflict`, `ErrorCode*`) | `internal/actor/run/node_domain.go` (legacy `node_domain.go` re-exports aliases) |
| `internal/legacy/node/config_summary.go` (`WorkerConfigSummary`, `ResolvedSandboxSummary`, `SandboxMountSummary`, `ResolvedHarnessSummary`, `ResolvedProviderSummary`, `RetrySummary`, `ArtifactDeclSummary`, `ImportArtifactSummary`, `GatekeeperSummary`, `WorkerQCSummary`, `FallbackSummary`) | `internal/actor/run/node_config_summary.go` (legacy `config_summary.go` re-exports aliases) |
| `internal/legacy/node/control_plane_client.go` (`RemoteNodeControlPlane`, `NewRemoteNodeControlPlane`, `NewRemoteNodeControlPlaneForNode`, error-code mapping, checkpoint cloning) | `internal/actor/run/node_control_plane_client.go` (legacy file forwards to `run`) |
| `internal/legacy/node/actor.go` `ClientStub`, `NewClientStub`, `NewClientStubForNode` | `internal/actor/run/node_client_stub.go` (legacy `types.go` aliases the canonical type/constructors) |
| `internal/legacy/node/sofahooks` (`SofaRunHooks`, `New`, `Hooks`, `BuildWorkerConfigSummary`, `WorkerConfigOption`, `With*`, sensitive mark helpers) | `internal/actor/run/sofahooks/{hooks.go,node_domain.go,config_summary.go}`; `internal/legacy/node/sofahooks/{hooks.go,config_summary.go}` re-export aliases |
| `internal/legacy/worker/executor` DTOs/SPI structs (`NodeOutcome`, `OutcomeStatus`, `Status*`, `ArbitrationDecisionPayload`, `ArbitrationResumeDirective`, `NodeExecutionRequest`/`ExecuteNodeRequest`, `StartNodeRequest`, `ExecutionEnv`, `PluginResolveConfig`, `ExternalToolEnvConfig`, `ExecuteAction*`, `ActionNodeAddress`, `ActionWireValue`, `ActionRetry`, `SourceCredential`, `PollTrap*`, `MergeCandidate*`, `MergeStatus*`, `LiveSession*`, `Sidecar*` executor types) | `internal/worker/runner/executor_{node,action,trap,merge,outcome,sidecar,control,ctx,env,wire}.go` (legacy `internal/legacy/worker/executor/aliases.go` re-exports aliases) |
| `internal/legacy/worker/executor` git types (`AuthConfig`, `RebaseOutcome`, `MergeStrategy`, `Strategy*`, `NormalizeMergeStrategy`, `GitAdapter`, `Adapter`) | `internal/git/executor.go` |
| `internal/legacy/worker/executor` container types (`ContainerRunRequest`, `ContainerRunResult`, `ContainerRunner`) | `internal/action/runtime/container.go` |
| `internal/legacy/worker/executor` trap rework type (`TrapRework`) | `internal/trap/spec/rework.go` (`ReworkConfig` alias in `schema.go`) |
| `internal/legacy/worker/daemon` daemon DTOs/constants/helpers (`EventsTopic`, `NodeLogBlobKey`, `LogEvent`, `NodeOutcomeReport`, `MergeOutcomeReport`, `StartNodeResponse`, `AbortNode*`, `PauseNode*`, `AbortMerge*`, `RunMergeCandidate*`, `CleanupRun*`, `ExecuteActionResponse`, `PollTrapResponse`, `RegistryClient`, `PubSubPublisher`, `NodeResultReporter`, `MergeResultReporter`, `LeaseLister`, `ListSlotLeases`, `NewDaprRegistryClient`, `NewDaprPubSubPublisher`) | `internal/worker/runner/{daemon_types.go,daemon_clients.go}` (legacy `daemon_aliases.go` and `alias_nib.go` re-export for the legacy daemon) |
| `internal/legacy/worker/daemon` sidecar DTOs/client (`SidecarEventsTopic`, `SidecarEvent*`, `SidecarTurn*`, `SidecarAsk*`, `SidecarGet*`, `SidecarReset*`, `SidecarSessionStatus`, `SidecarBusinessError`, `NewSidecarError`, `SidecarErrorCode`, `ClosedSidecarOpener`, `InvokeSidecar*`, `*SidecarError*`) | `internal/worker/runner/{daemon_sidecar_types.go,daemon_sidecar_client.go}` (legacy `daemon_aliases.go`/`sidecar_shims.go` forward to `runner`) |
| `internal/action/runtime/alias_nib.go`, `internal/git/alias_nib.go`, `internal/worker/runner/alias_nib.go` | Deleted; all callers import `internal/worker/runner`, `internal/git`, and `internal/action/runtime` directly |
| Non-legacy callers in `internal/actor/{run,merge,mergeapi,gen/merge}`, `internal/server`, `internal/mcpserver`, `internal/cli`, `internal/uidemo`, `internal/examples/minimal_domain`, `internal/worker/runner`, `internal/trap/spec` | Rewired to canonical owners above; zero `internal/legacy/` imports outside `internal/legacy/**` and `*/alias_nib.go` |
| Transitional legacy constructor bridges for `NodeActor`/`WorkerDaemon` (needed until 215c deletes the legacy stack) | `internal/legacybridge/alias_nib.go` (integration tests), `internal/cli/alias_nib.go` (`server_cmd.go`, `worker_cmd.go`), `internal/examples/minimal_domain/alias_nib.go` (`runtime.go`), `internal/server/alias_nib.go` (documentation-only placeholder); no other non-legacy file references legacy packages |
| Existing JSON/CLI/API fields on `DecisionCard`, `GetNodeStateResp`, `WorkerConfigSummary`, `Sidecar*`, `NodeOutcome`, `ExecuteNodeRequest`, `LogEvent`, `NodeOutcomeReport` | Preserved field names, JSON tags, constants, `omitempty` semantics, and legacy-shaped decoding; verified by compatibility tests and all package test suites |

## 2. Migration Strategy (Structural-Only)

1. **Inventory & ownership**: `rg`/`gopls references` mapped every legacy import and symbol,
   assigned one canonical owner per moved type, and avoided import cycles.
2. **Move DTO definitions**: pure structs/constants/errors/methods moved with identical
   tags and behavior to `internal/actor/run`, `internal/actor/run/sofahooks`,
   `internal/worker/runner`, `internal/git`, `internal/action/runtime`, and
   `internal/trap/spec`. Thin aliases/forwarders remain inside `internal/legacy` so the
   legacy stack still compiles until Slice 215c.
3. **Rewire imports mechanically**: production and non-legacy tests now import canonical
   owners; obsolete `alias_nib.go` legacy aliases were removed, leaving only the explicit
   constructor bridge files above.
4. **Verify no behavior drift**: added boundary, JSON compatibility, negative/stale
   request, and rerun/idempotency tests; full package suites pass.

## 3. Negative & Adversarial Tests

- `TestSlice215bNoLegacyImportsOutsideLegacy` (`internal/actor/run`): repo-wide scan
  asserting zero `internal/legacy/` imports outside `internal/legacy/**` and
  `*/alias_nib.go`.
- `TestSlice215bNoNibInternalImports` (`internal/actor/run`): `[NIB001]` guard asserting
  no `nib/**` file imports `sofa/internal/`.
- `TestSlice215bDecisionCardJSONCompat`,
  `TestSlice215bLegacyNodePayloadDecodesIntoCanonicalDTOs`,
  `TestSlice215bWorkerConfigSummaryJSONCompat`, `TestSlice215bSidecarDTOJSONCompat`,
  `TestSlice215bLegacySidecarPayloadDecodesIntoCanonicalDTOs`,
  `TestSlice215bExecutorDTOJSONCompat`, `TestSlice215bDaemonDTOJSONCompat`,
  `TestSlice215bWireConstantsPreserved`: legacy payload decoding, field/tag/omitempty
  parity, and stable repeated round-trips.
- `TestSlice215bNodeDecisionAndInterjectionNegativePaths`: invalid interjection inputs,
  chat bypass rejection while a trap card is pending, invalid/unsupported decision and
  feedback-required rejection with the original sentinels, actionable decision acceptance,
  duplicate/stale card replay rejection with `ErrInvalidDecision`, stale-epoch outcome
  rejection, and terminal-state interjection rejection with `ErrInvalidState`.
- `TestSlice215bNodeActorIDEncodingNegativeAndRerun`: deterministic rerun encoding and
  malformed actor-ID decoding rejection with `ErrInvalidActorID`.
- `TestSlice215bSidecarBusinessErrorCompat`: structured business-code preservation and
  fail-closed `ClosedSidecarOpener` rejection.

## 4. Verification

- `gofmt -w` on all changed Go files
- `go build ./...`
- `go test ./internal/server/... ./internal/mcpserver/... ./internal/cli/... ./internal/uidemo/... ./internal/worker/runner/... -count=1`
- `go test -race -count=1` on changed packages
- `go run ./cmd/nibboundary ./nib/...`
- `golangci-lint run` on changed packages
- `go run scripts/check-go-quality.go` (runner gate; QC Gatekeeper also runs it on submission)
