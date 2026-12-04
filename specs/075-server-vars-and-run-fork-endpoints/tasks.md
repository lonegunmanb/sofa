# Tasks: server vars and run fork

**Feature Directory**: `specs/075-server-vars-and-run-fork-endpoints/`

**Ordering rule**: every user story lists RED test tasks before its GREEN implementation tasks.
Tests were run and observed failing before the corresponding implementation landed.

## Phase 1 — Spec-First artifacts

- [x] T001 Author `spec.md` (scope, stories, invariants, acceptance scenarios, quality gates)
- [x] T002 Author `research.md` recording all 12 verified blueprint deltas
- [x] T003 Author `plan.md` with constitution check, touched-file list, cache and fork design
- [x] T004 Author `data-model.md` (`RunVariableItemView`, `ForkRunRequest`, `planVarsEntry`, tiers)
- [x] T005 Author `contracts/vars-crud.md` (3 CRUD endpoint schemas + status codes + zero-clue rule)
- [x] T006 Author `contracts/run-vars.md` (`RunVariableItemView`, response, cache invariants)
- [x] T007 Author `contracts/fork-and-redaction.md` (`ForkRunRequest`, fork steps, value seam)
- [x] T008 Author `quickstart.md` with curl examples for all 5 endpoints

## Phase 2 — RED tests

- [x] T009 RED `internal/server/vars_fork_test.go::TestVarsCRUDAndZeroHintSensitiveMasking`
- [x] T010 RED `internal/server/vars_fork_test.go::TestForkRunOverridesVariablesValidatesAndStartsNewRun`
- [x] T011 RED `internal/server/vars_fork_test.go::TestGetRunVarsCachesImmutablePlanArchiveBySHA256`
- [x] T012 RED `internal/server/vars_fork_test.go::TestForkRunRejectsHostSandboxOutsideDevMode`
- [x] T013 RED `internal/server/vars_fork_test.go::TestForkRunPreflightUsesNewRunScope`
- [x] T014 RED `internal/worker/daemon/daemon_test.go::TestWorkerDaemon_RedactsSensitivePlanVarValues` plus the `buildRequestRedactor` seam tests in `internal/worker/daemon/secret_values_internal_test.go`
- [x] T015 RED `internal/actor/run/sensitive_vars_internal_test.go::TestCollectSensitiveCTYStringsFromPlanSnapshot` / `TestCollectSensitiveVarValuesWithoutVarsIsEmpty` / `TestCollectSensitiveCTYStringsHandlesMarksAndUnknowns`
- [x] T015b RED `internal/actor/node/node_test.go::TestNodeActor_ForwardsSensitiveVarValuesOutOfEnv`
- [x] T016 Confirm every new test fails for the expected reason (compile failure for the missing seam, 4xx/panic for the handlers) and record the output

## Phase 3 — GREEN: vars CRUD surface

- [x] T017 Extend `Backend` interface in `internal/server/handlers.go` with the 4 config-actor methods
- [x] T018 Implement them on `daprBackend` via `config.NewClientStub` + `translateConfigError`
- [x] T019 Add `internal/server/vars_handlers.go` `handleListVars` / `handleUpsertVars` / `handleDeleteVar`
- [x] T020 Map `ErrInvalidKeyName` / `ErrInvalidScope` / `ErrInvalidVarValue` → 400, `ErrKindConflict` → 409
- [x] T021 Add defensive sensitive projection so no `value` can survive in a `/vars` response
- [x] T022 Register the 3 `/vars` routes inside the authenticated group in `server.go`
- [x] T023 Update `memBackend` in `server_test.go` with the 4 methods + compile-time assertion

## Phase 4 — GREEN: `/runs/{run_id}/vars` + immutable archive cache

- [x] T024 Add bounded `planVarsMu` / `planVarsEntries` / `planVarsOrder` fields to `Server`
- [x] T025 Implement cache lookup/store with the mutex never held across blob I/O
- [x] T026 Implement archive download → temp file → `plan.LoadArchive` → `planner.ScanVariableSchemas`
- [x] T027 Capture the `Plan.Context()["var"]` snapshot and its deeply-marked name set
- [x] T028 Implement `RunVariableItemView` projection with the zero-hint OR-rule
- [x] T029 Implement `source_scope` precedence and `is_custom` index-only entries
- [x] T030 Register `GET /runs/{run_id}/vars`

## Phase 5 — GREEN: fork pipeline

- [x] T031 Implement `ForkRunRequest` decoding with `persist_scope` validation
- [x] T032 Implement sensitivity classification + `Backend.UpsertVars` persistence (namespace/global only)
- [x] T033 Implement the merge base: fresh namespace resolution with empty `RunID`, snapshot restore, overlay
- [x] T034 Write `0600` `fork.auto.sofavars.json` into a private temp var dir
- [x] T035 Implement recompile: `LoadDirectoryContext` → `NewSofaConfig` → `Init` → `RunPlan` → `ExportPlan`
- [x] T036 Guard `ModulesDirectory` to non-empty-modules archives only
- [x] T037 Persist the new archive and handle compile errors as scrubbed `422`
- [x] T038 Reuse `planHasHostSandbox` + `DevMode` gate with the `handleCreateRun` message
- [x] T039 Preflight with the **new** run id, upload `runs/<new>/plan/plan.sofaplan`, `StartRun`, `201`
- [x] T040 Delete the uploaded blob when `StartRun` fails
- [x] T041 Register `POST /runs/{run_id}/fork`

## Phase 6 — GREEN: sensitive plan-variable redaction handoff

- [x] T042 Add `SensitiveVarValues []string` to `node.DispatchSpec` and `node.StartOrResumeReq`
- [x] T043 Copy it in `cloneDispatchSpec` and `mergeDispatchSpec`
- [x] T044 Forward it in `buildDaemonStartNodeRequest` as `daemon.StartNodeRequest.SecretValues`
- [x] T045 Collect deeply marked string leaves in `RunActor.prepareWorkerDispatchLocked`
- [x] T046 Append `SecretValues` to `buildRequestRedactor`'s value list (never to `ResolvedEnv`)
- [x] T047 Reuse the redactor for the persisted `.jsonl` / metadata scrubber

## Phase 7 — Verification and closure

- [x] T048 `gofmt -l .` produces no output
- [x] T049 `go vet ./...` passes
- [x] T050 `go test ./... -count=1` passes
- [x] T051 `go test ./internal/server/... ./internal/actor/run/... ./internal/actor/node/... ./internal/worker/daemon/... -count=1` passes
- [x] T052 Tick every task in this file and confirm `research.md` records all deltas
- [x] T053 Write `/.sofa/artifacts/summary.md`

## Phase 8 — QC round 1: `new_custom` redaction

- [x] T054 Classify `new_custom[].sensitive` names in `forkVarSensitivity` before persistence and redaction
- [x] T055 Fix `parseJSONValue` to decode scalar JSON via `ctyjson.ImpliedType` (previously a no-op redactor for strings/numbers/bools)
- [x] T056 `TestForkRunRedactsSensitiveNewCustomValuesFromCompileDiagnostics` asserts the 422 body omits the sensitive plaintext and keeps the non-sensitive sibling
