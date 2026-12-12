# Spec 185 — Extract `nib/worker/executor` SPI and Decouple `worker/daemon`

**Status**: implemented
**Stage**: 12, Phase 3
**Upstream**: `docs/stage12/README.md`, `docs/stage12/nib-substrate-extraction-design.md`,
`docs/stage12/185-extract-nib-worker-executor-spi.md`
**Dependencies**: 181, 182, 184

## Goal

Freeze the consumer-side contract between the Worker daemon and the domain executors
into the public `github.com/lonegunmanb/sofa/nib/worker/executor` package, and rewrite
`internal/worker/daemon` so it no longer imports any of the five domain packages it used
to reach into directly. Sofa keeps its concrete execution engines and mounts them into
the daemon through the new SPI; nothing about observable sofa behaviour changes.

## Scope

Added — `nib/worker/executor`:

- Executor SPIs: `NodeExecutor`, `ActionExecutor`, `TrapPoller`, `MergeExecutor`.
- Sidecar seam: `SidecarOpener` (aliased as `SidecarSessionRegistrar` and `SidecarHook`),
  `SidecarSession`, `LiveSessionRegistry`, `LiveSessionRecord`, `NormalizeSidecarRole`,
  `IsSidecarRole`, the `SidecarRoleWork` / `SidecarRoleQC` constants, and the
  `ErrSidecarSessionNotFound` / `ErrSidecarUnsupported` sentinels.
- `ExecutionEnv`: the already-assembled sandbox engines, host/container runners, blob
  store, redactor, Git adapter, protected-path registrar, event sink, live-session
  registry, pause predicate, sleep/jitter and every resolved directory the executors need.
- Control-plane contract: `NodeStateStore`, `NodeControlPlane`, `MigrationStartBinder`,
  `SessionBootstrap`, `BoardPostResult`, and `NewScrubbingNodeControlPlane`.
- Frozen wire DTOs: `ActionNodeAddress` (+ identical `String()` rendering),
  `ActionWireValue` (+ `EncodeActionWireValue` / `Decode` / `IsEmpty`), `ActionRetry`,
  `SourceCredential`, `ContainerRunRequest`/`ContainerRunResult`/`ContainerRunner`.
- Result DTOs: `NodeOutcome`, `OutcomeStatus` + status values,
  `ArbitrationDecisionPayload`, `ArbitrationDirectiveAction` + values,
  `ArbitrationResumeDirective` (+ `Plan()` and `ValidateApproveE2Fingerprint()`),
  `ValidCommitSHA`, `MergeCandidateRequest`/`MergeCandidateResult`/`MergeStatus`,
  `ExecuteActionRequest`/`ExecuteActionResult`, `PollTrapRequest`/`PollTrapResult`,
  `TrapRework` (+ `Clone`), `ExecuteNodeRequest`, `PluginResolveConfig`,
  `ExternalToolEnvConfig`.
- Git seam: `GitAdapter`, `AuthConfig` (+ `Empty`), `RebaseOutcome`, `MergeStrategy` +
  `StrategyRebase`/`StrategyMerge`/`StrategySquash`, `NormalizeMergeStrategy`.
- Context plumbing: `WithSecretRedactor`/`SecretRedactorFromContext` and
  `WithTaskBlobStore`/`TaskBlobStoreFromContext` on nib types only (one shared context
  key so the daemon and the runner agree).

Modified:

- `internal/worker/daemon/*.go`: consume the nib SPI; the concrete action/trap/node/merge
  bodies are gone from the daemon.
- `internal/worker/runner/*.go`: own the sofa adapters
  (`SofaNodeExecutor`, `SofaActionExecutor`, `SofaTrapPoller`, `SofaMergeExecutor`,
  `SofaSidecarOpener`) and keep the moved concrete execution bodies.
- `internal/cli/worker_cmd.go`, `internal/cli/server_cmd.go`: inject the adapters.
- `internal/actor/node/actor.go`: the `start_node` producer now marshals the `worker`
  block into the opaque `Worker` payload.
- `internal/{git,action/runtime,trap/spec,worker/runner,worker/daemon}`: real type
  aliases (`type X = nibexecutor.X`) so every existing caller keeps compiling.

## Invariants

1. `nib/worker/executor` (including its tests) MUST NOT import any
   `github.com/lonegunmanb/sofa/internal/...`, `.../cmd/...`, or `.../tools/...` package.
2. `go list -f '{{.Imports}}' ./internal/worker/daemon` MUST NOT contain
   `internal/worker/runner`, `internal/action/runtime`, `internal/trap/runtime`,
   `internal/git`, or `internal/worker/spec`.
3. Every type `internal/` re-exports from the nib package is a real type alias
   (`type X = nibexecutor.X`), never a defined type.
4. The Dapr wire is byte-identical: RPC names, request/response JSON keys, `omitempty`
   placement and the `cty` value encoding are unchanged. `ActionWireValue` keeps its
   `type_json`/`value_json`/`unknown` tags and the `cty.NilVal` → `{unknown:true}`
   absence sentinel.
5. `ActionNodeAddress.String()` still renders `action.<type>.<name>` and
   `action.<type>.<name>["<key>"]`.
6. The sofa-only `worker` plan block crosses the boundary as an opaque
   `json.RawMessage`, so `internal/worker/spec`'s custom codec keeps round-tripping
   byte-for-byte and the daemon never decodes HCL.
7. The daemon keeps process-id validation, the host-sandbox gate, task blob-store
   resolution, and every wire-scrubbing step: adapters may return unscrubbed results
   and the daemon still redacts them.
8. `selfFenceAndRotate`, slot-lease logic and MergeActor business semantics are
   untouched.
9. `internal/worker/daemon` is NOT moved into `nib/` (that stays for slice 186).
10. No changes under `web/**`, `internal/actor/registry/**`,
    `internal/actor/gen/registry/**`, `nib/actor/registry/**`, `contracts/actors/**`,
    or `tools/linters/hookspurity/**`.

## Acceptance Criteria

1. The forbidden-import set of `./internal/worker/daemon` is empty.
2. All `internal/worker/daemon` and `internal/worker/runner` unit tests pass, and the
   `nib/worker/executor` unit tests cover the registry, wire codec, fingerprint
   validator, strategy normalizer, cloning, and context plumbing.
3. `go run scripts/check-go-quality.go` (gofmt + `go vet ./...` + `nibboundary ./nib/...`
   + `go test ./...`) is green.
