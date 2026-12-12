# Tasks — Slice 185

Every task below is complete. The pre-existing daemon/runner suites are the TDD
safety net: they stopped compiling as soon as the boundary moved and are green once
the aliases, SPI and injected adapters landed.

## Phase 1 — Investigation and boundary proof

- [x] T001 Record the daemon import surface with `go list -f '{{.Imports}}' ./internal/worker/daemon` and identify the five forbidden edges: `internal/worker/runner`, `internal/action/runtime`, `internal/trap/runtime`, `internal/git`, `internal/worker/spec`.
- [x] T002 Inventory every daemon symbol that comes from those packages (`NodeExecutionRequest`, `NodeOutcome`, `MergeCandidateRequest/Result`, `ExecuteActionRequest/Response`, `ActionWireValue`, `PollTrapRequest/Response`, `SidecarOpener`, `LiveSessionRegistry`, ...).
- [x] T003 Confirm the established `internal/*/alias_nib.go` conventions and the pre-existing `internal/git` `nibspec` alias pattern.
- [x] T004 Read `docs/stage12/README.md`, `docs/stage12/nib-substrate-extraction-design.md` (§4.2) and the slice 185 blueprint verbatim.

## Phase 2 — `nib/worker/executor` (TDD: nib unit tests first, then the code they pin)

- [x] T005 Add `nib/worker/executor/doc.go` stating the opaque-payload rule.
- [x] T006 Add `git.go`: `AuthConfig` + `Empty`, `RebaseOutcome`, `MergeStrategy` + the three strategy constants, `NormalizeMergeStrategy`, and the 12-method `GitAdapter`.
- [x] T007 Add `outcome.go`: `OutcomeStatus` + status values, `NodeOutcome`, `ArbitrationDecisionPayload`, `ArbitrationDirectiveAction` + values, `ArbitrationResumeDirective` + `Plan()`/`ValidateApproveE2Fingerprint()`, `ValidCommitSHA`.
- [x] T008 Add `sidecar.go`: roles, sentinels, `LiveSessionRecord` + `Clone`, `NormalizeSidecarRole`, `IsSidecarRole`, `LiveSessionRegistry`, `SidecarSession`, `SidecarOpener`, and the `SidecarSessionRegistrar`/`SidecarHook` aliases.
- [x] T009 Add `control.go`: `NodeStateStore`, `NodeControlPlane`, `MigrationStartBinder`, `SessionBootstrap`, `BoardPostResult`, `NewScrubbingNodeControlPlane`.
- [x] T010 Add `ctx.go` with the single shared `secretRedactorKey` / `taskBlobStoreKey` and their helpers on nib types only.
- [x] T011 Add `container.go`, `wire.go`, `node.go`, `action.go`, `trap.go`, `merge.go`, `env.go` with the frozen DTOs and `ExecutionEnv`.
- [x] T012 Add `wire_test.go` pinning `ActionWireValue` encode/decode (including the `cty.NilVal` absence sentinel, unknown-of-type decode, mark stripping, malformed-type rejection), `IsEmpty`, `ActionNodeAddress.String()` and the JSON tags of `ActionWireValue`/`ActionNodeAddress`/`ActionRetry`/`SourceCredential`.
- [x] T013 Add `outcome_test.go` pinning `ValidCommitSHA`, `Plan()` for all four rulings, the full `ValidateApproveE2Fingerprint` matrix, `NodeOutcome` JSON tags and the status spellings.
- [x] T014 Add `sidecar_test.go` pinning role normalization, register/resolve/active-role, rejection of `expert1`/`expert2` roles without touching state, resolve errors incl. the nil registry, deterministic `Snapshot` order, `Clone` isolation, and the two distinct sentinels.
- [x] T015 Add `git_test.go`, `trap_test.go`, `ctx_test.go`, `control_test.go` pinning strategy normalization, `AuthConfig.Empty`, `TrapRework.Clone` and its untagged field names, the redactor/task-blob-store context round-trips, and board-message scrubbing passthroughs.

## Phase 3 — Real type aliases in `internal/`

- [x] T016 Alias the moved container DTOs in `internal/action/runtime/alias_nib.go`.
- [x] T017 Alias the shared leaf types in `internal/git/alias_nib.go`.
- [x] T018 Alias the ~40 runner-visible types in `internal/worker/runner/alias_nib.go` with `Deprecated:` notes, plus `isSidecarRole`/`normalizeSidecarRole` forwards.
- [x] T019 Alias `internal/trap/spec.ReworkConfig` to `nibexecutor.TrapRework` and move the unexported `clone()` to nib's exported `Clone()`.
- [x] T020 Alias the daemon-visible types in `internal/worker/daemon/alias_nib.go` with a dedicated `const` block for `Status*`/`MergeStatus*`/`SidecarRole*` (no `ErrSidecar*` alias, by design).
- [x] T021 Move the unexported `(*ArbitrationResumeDirective).arbitrationResumePlan()` to nib's exported `Plan()` and rewrite both call sites.

## Phase 4 — Sofa adapters

- [x] T022 Add `sofa_node_executor.go`: decode the opaque `Worker` payload, prefill `deps.BlobStore` from `env.BlobStore`, wrap the control plane in `NewScrubbingNodeControlPlane`, then run `NewWorkerRunner(deps).Run`.
- [x] T023 Add `sofa_action_executor.go`, `sofa_trap_poller.go` and `sofa_merge_executor.go` (the merge adapter builds the default `git.NewCLIAdapter` from `req.LookupEnv`).
- [x] T024 Add `sofa_sidecar_opener.go` and give `*SidecarSession` a `RunTurn` so it satisfies the nib `SidecarSession` interface.
- [x] T025 Move `toRetryOverride`, `actionUpdatedFields` and `actionOutputString` into `action_glue.go` so both the poller and the adapters can share them.

## Phase 5 — Daemon rewrite

- [x] T026 Replace the local `ActionWireValue`/`ActionRetry`/`SourceCredential`/`ExecuteActionRequest`/`PollTrapRequest`/... bodies with nib-backed aliases and keep the frozen `ExecuteActionResponse`/`PollTrapResponse` wire structs in the daemon.
- [x] T027 Retype `Options` to hold the four SPIs plus `SidecarOpener`, and route `runNodeTask`/`runMergeTask`/`ExecuteAction`/`pollTrapOnce` through them.
- [x] T028 Delete the four local sidecar types in `sidecar_manager.go`, switch to the daemon aliases, compare `nibexecutor.ErrSidecar*`, and make a nil opener fail closed through `closedSidecarOpener`.
- [x] T029 Keep every scrubbing/pre-validation step in the daemon (adapters return raw results): `scrubError`, `redactor.redactValue` + `EncodeActionWireValue`, `scrubMergeResult`, `req.Config.IsEmpty()`/`.Decode()` and `req.Caller.Decode()`.
- [x] T030 Add fail-closed guards so a missing `ActionExecutor`/`TrapPoller` returns a descriptive error instead of nil-panicking.
- [x] T031 Assert `go list -f '{{.Imports}}' ./internal/worker/daemon` no longer lists any of the five forbidden packages.

## Phase 6 — Producers and CLI wiring

- [x] T032 Change `internal/actor/node.buildDaemonStartNodeRequest` to `(daemon.StartNodeRequest, error)` and `json.Marshal` the `worker` block into the opaque `Worker` payload; thread `buildErr` into the existing `startErr` path so `unknownRPC` behaviour is unchanged.
- [x] T033 Inject `SofaNodeExecutor`, `SofaActionExecutor`, `SofaTrapPoller`, `SofaMergeExecutor` and `SofaSidecarOpener` in both `internal/cli/worker_cmd.go` and `internal/cli/server_cmd.go`.

## Phase 7 — Test migration and verification

- [x] T034 Reduce `daemon/export_test.go` to `DefaultActionContainerExec` (nib now exports the codec) and replace `.DecodeActionWireValue()` with `.Decode()`.
- [x] T035 Introduce `capturedNodeExecution{Req, Env}` and migrate every daemon test closure to the 3-argument nib SPI, moving `OnEvent`/`LookupEnv`/`PauseRequested`/`LiveSessions`/`BundleDir`/plugin dirs/`TempRoot`/`HostOS` reads onto `ExecutionEnv`.
- [x] T036 Retarget `TestWorkerDaemon_RunMergeCandidateIsolatedGitEnv` to assert the adapter contract (`req.GitAdapter` nil, `req.LookupEnv` set) now that the default adapter belongs to `SofaMergeExecutor`.
- [x] T037 Add `withDefaultExecutors` to the daemon test helpers so tests keep exercising the production action/trap implementations.
- [x] T038 Migrate `internal/actor/node` (`json.Marshal(decodedSpec.Worker)` before the round-trip) and the 4 `device_passthrough_internal_test.go` call sites.
- [x] T039 Rewrite the `NodeRunnerDepsProvider:` sites in `node_integration_test.go`, `run_integration_test.go` and `server_integration_test.go` to `NodeExecutor: &runner.SofaNodeExecutor{...}`.
- [x] T040 `gofmt -l .` clean, `go build ./...`, `go vet ./...` and `go vet -tags integration ./...` all exit 0.
- [x] T041 `go test ./nib/worker/executor/ ./internal/worker/... ./internal/cli/... ./internal/trap/... ./internal/action/... ./internal/actor/... ./internal/server/... ./internal/git/... -count=1` all green.
- [x] T042 `go run ./cmd/nibboundary ./nib/...` reports zero warnings.
- [x] T043 `go run ./scripts/check-go-quality.go` is green.
