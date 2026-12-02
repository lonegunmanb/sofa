# Tasks — 049d `WorkerDaemon.ExecuteAction`

TDD order: every test task precedes its implementation task. All tasks must be `[x]` on completion.

## Phase 0 — Spec-first

- [x] T000 Author `spec.md`, `research.md`, `data-model.md`, `plan.md`,
      `contracts/execute-action.md`, `contracts/daemon-action-wiring.md`, `quickstart.md`, and `tasks.md`.
- [x] T000b Record the four `research.md` decisions (D1 explicit handler registration, D2 local cty
      DTOs for the `actor/run → daemon` cycle, D3 concrete `*HostEngine`, D4 `BuildRunArgs` reuse).

## Phase 1 — RED

- [x] T001 Write `TestWorkerDaemon_ExecuteActionToolHostModeUsesEnvRefs` (skip on Windows; dev mode +
      `ActionLookupEnv` + real `*HostEngine`; asserts `accepted`, `{echo:"hello"}`, `attempts == 1`).
- [x] T002 Write `TestWorkerDaemon_ExecuteActionRejectsHostToolSandboxWhenNotDevMode` (marker file must
      not exist; subtest proves a non-tool action with a host sandbox is not guard-rejected).
- [x] T003 Write `TestWorkerDaemon_ExecuteActionDispatchesGitPush` + `fakeActionGitAdapter`.
- [x] T004 Write `TestWorkerDaemon_ExecuteActionDispatchesGitHubPR` (one GET + one POST, no duplicate,
      non-empty `Authorization`, no secret leak).
- [x] T005 Write `TestWorkerDaemon_ExecuteActionValidationAndProcessOwnership` (exact error strings).
- [x] T006 Write `TestActionWireValueRoundTrip` (scalars/number/list/nested object, marks stripped,
      `NilVal` ↔ `Unknown` sentinel).
- [x] T007 Write `TestOneShotContainerRunnerBuildsEphemeralArgs` (ephemeral args, unique names sorted
      env, stdin, exit code, nesting rejection without calling the fake).
- [x] T007b Write `TestOneShotContainerRunnerCleansUpAfterFailure` (spawn-failure and
      context-cancellation subtests: exactly one follow-up `<runtime> rm -f <name>` with the same
      runtime binary and container name, no stdin, no `-e` values, cleanup not bound to the
      cancelled parent context; `errors.Is` on the original cause; no stdout/stderr/exit-code
      leakage).
- [x] T007c Write `TestActionContainerDefaultExecFailureClassification` (non-zero exit → normal
      `ContainerRunResult` with captured stdout/stderr; missing runtime binary → wrapped spawn
      error, `-1` exit code, empty output; cancelled context → `context.Canceled`).
- [x] T008 Write `TestWorkerDaemon_ExecuteActionToolErrorRedactsEnv` (stderr secret never surfaces).
- [x] T009 Run the targeted tests and confirm they fail for the expected reason (undefined symbols
      first, then assertion failures).

## Phase 2 — GREEN

- [x] T010 Add the six `Options` fields.
- [x] T011 Add `ActionNodeAddress`, `ActionWireValue`, `ActionRetry`, `SourceCredential`,
      `ExecuteActionRequest`, `ExecuteActionResponse`.
- [x] T012 Implement `encodeActionWireValue` / `decodeActionWireValue` (UnmarkDeep, NilVal/DynamicVal
      sentinels, EmptyObject default).
- [x] T013 Implement `toRetryOverride` and the `actionLookupEnv` / `actionHostEngine` /
      `actionContainerRunner` accessors.
- [x] T014 Implement `ExecuteAction` in the mandated validation order (identity → ownership →
      tool+host guard → decode → execute).
- [x] T015 Implement per-request handler wiring (`git_push`, `github_pr`, `tool`) and
      `actionruntime.ExecutorOptions`.
- [x] T016 Implement response assembly and `Updated*` derivation from a known, non-null output object.
- [x] T017 Implement `ActionContainerExecFunc`, `OneShotContainerRunner`, `NewOneShotContainerRunner`,
      `RunOnce` via `sandboxruntime.BuildRunArgs`, and best-effort `rm -f` cleanup.
- [x] T018 Add `handleExecuteActionInvocation` and register the `execute_action` route; update the
      `RegisterHandlers` doc comment.
- [x] T019 Re-run the targeted daemon tests until green.

## Phase 3 — REFACTOR

- [x] T020 Deduplicate address formatting (delegate to `actionruntime.ActionAddress.String()`), retry
      mapping (single `toRetryOverride`), and output attribute lookup (one helper).
- [x] T021 Confirm no behavior change by re-running the targeted tests; keep `gofmt` clean.

## Phase 4 — Verification gates

- [x] T022 `gofmt -l .` (empty) and `go vet ./...` (clean).
- [x] T023 `go test ./internal/worker/daemon/ -run 'TestWorkerDaemon_ExecuteAction|TestActionWireValue|TestOneShotContainerRunner' -count=1`.
- [x] T024 `go test ./internal/action/runtime/ -count=1` (no 049a/b/c regression, `BuiltinHandlers` pin intact).
- [x] T025 `go test ./... -count=1`.
- [x] T026 `go test -tags integration ./internal/action/runtime/... -count=1`; record skips in `plan.md`.
- [x] T027 Write `/.sofa/artifacts/summary.md` with files changed, test evidence, and 050 contract notes.
- [x] T028 Confirm every task above is `[x]` and no forbidden path was modified.
