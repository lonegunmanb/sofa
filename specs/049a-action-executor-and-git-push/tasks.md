# Tasks — Slice 049a: action executor + built-in `git_push`

**Input**: `spec.md`, `plan.md`, `data-model.md`, `contracts/action-runtime.md`,
`contracts/git-push-action.md`
**Rule**: every test task precedes its implementation task (Red → Green → Refactor).

## Phase 1 — Spec-first artifacts

- [x] T001 Author `spec.md` (US1–US4, AC1.1–AC3.6, FC1–FC5, FR-001–FR-014, SC-001–SC-005).
- [x] T002 Author `data-model.md` (`ActionAddress`, `Request`, `Result`, `Handler`, `Executor`,
      retry/timeout resolution, `git_push` `config {}` cty shapes incl. optional
      `token_ref`/`ssh_key_ref`).
- [x] T003 Author `plan.md` with pipeline, reuse map, golden-isomorphism note, Constitution Check
      (Principles I–VI) and Complexity Tracking for the integration-test placement.
- [x] T004 Author `contracts/action-runtime.md` (Go-level contract + full error catalogue).
- [x] T005 Author `contracts/git-push-action.md` (schema, validation order, lease semantics,
      output type identity with 048a).
- [x] T006 Author `quickstart.md` (HCL snippet + expected `Result.Output`).

## Phase 2 — US1: dispatch, registration and env isolation (Tier 1)

- [x] T007 Write `internal/action/runtime/executor_test.go::TestExecutorDispatchesByType`
      (two scripted handlers, captured `Request`, `Types()` registration order) — must fail
      because `Executor` does not exist.
- [x] T008 Write `TestExecutorRejectsInvalidRegistrations` (nil handler, empty `Type()`,
      whitespace-padded `Type()`, duplicate type; original registration survives).
- [x] T009 Write `TestExecutorUnknownTypeError` (exact
      `action runtime: unknown action type "nope" (registered: alpha, beta)`, and `<none>` for an
      empty executor).
- [x] T010 Write `TestExecutorMaterializesOnlyDeclaredEnvRefs` (`t.Setenv("SOFA_TEST_LEAK", ...)`;
      host var absent from `Request.EnvVars`; declared ref resolved) plus unset and blank-source
      subtests asserting
      `action action.git_push.publish env_refs["TOKEN"] ("MISSING") is not set or empty`.
- [x] T011 Write `TestExecutorRemovesAttemptWorkspace` (`WorkDir` exists inside `Execute`, is a
      directory, and is gone after `Run` returns; a second attempt gets a distinct directory).
- [x] T012 Implement `internal/action/runtime/executor.go` registration, dispatch, env
      materialisation and scratch-directory lifecycle (minimal code to pass T007–T011).

## Phase 3 — US2: timeout, retry and permanent errors (Tier 1)

- [x] T013 Write `TestExecutorTimesOutPerAttempt` (blocking handler, `Timeout = 50ms`, retry
      policy with retries available → error contains
      `action action.git_push.slow timed out after 50ms`, `Attempts == 1`, zero recorded sleeps).
- [x] T014 Write `TestExecutorRetriesUntilSuccess` (fail, fail, succeed → `Attempts == 3`; recorded
      delays equal `protocol.NextBackoff(0)` and `protocol.NextBackoff(1)`).
- [x] T015 Write `TestExecutorExhaustsRetries` (always-fail handler → `Attempts == N`,
      error contains `failed after 3 attempt(s)` and wraps the handler error).
- [x] T016 Write `TestExecutorFiltersByErrorMessageRegex` (non-matching error not retried;
      matching error retried).
- [x] T017 Write `TestExecutorDoesNotRetryPermanentError` (`Permanent(err)` → one attempt,
      no sleep, `errors.Is` still finds the wrapped error).
- [x] T018 Write `TestExecutorCancelledContextReturnsCtxErr` (pre-cancelled context →
      `errors.Is(err, context.Canceled)`, zero sleeps, zero handler calls).
- [x] T019 Write `TestExecutorRejectsInvalidRetryOverride` (negative `lifecycle_retries` →
      `action <address> retry: ...`).
- [x] T020 Implement the retry/timeout loop, `Permanent`/`PermanentError`/`IsPermanent`,
      policy resolution and `Sleep` injection in `executor.go`.

## Phase 4 — US3: built-in `git_push` (Tier 1, fake adapter)

- [x] T021 Write `internal/action/runtime/executor_test.go::TestGitPushHandlerPrepareThenPush`
      (recording fake `git.Adapter`: exact call order `PrepareWorkspace` → `PushCommit`;
      `force_with_lease` absent → lease `""`; prepare args `into.url`, `from.work_branch`,
      `from.commit_sha`, `req.WorkDir`).
- [x] T022 Write `TestGitPushHandlerForceWithLeaseUsesResolvedSHA` (`ResolveBranchSHA` called
      between prepare and push; lease equals the resolved SHA).
- [x] T023 Write `TestGitPushHandlerForceWithLeaseMissingBranchCreatesRef` (adapter resolve error
      `branch "review" not found on repository` → lease `""`, push still attempted).
- [x] T024 Write `TestGitPushHandlerRejectsInvalidConfig` (table: nil/non-object config, unknown
      attribute, missing `from`, `from.kind == "source"`, `from` missing `work_branch`, invalid
      and empty `from.commit_sha`, missing `into`, `into.kind != "source"`, empty `into.url`,
      missing `ref`, non-string `ref`, invalid branch name, non-bool `force_with_lease`;
      zero adapter calls in every case).
- [x] T025 Write `TestGitPushHandlerOutputTypeEqualsPlanTime` (type equals
      `cty.Object({url:string, ref:string, commit_sha:string})`).
- [x] T026 Write `TestBuiltinHandlersRegistersOnlyGitPush` (`len == 1`,
      `Type() == actionspec.TypeGitPush`).
- [x] T027 Implement `internal/action/runtime/git_push_handler.go` (`NewGitPushHandler`,
      `BuiltinHandlers`, `decodeGitPushConfig`, lease resolution, output object).

## Phase 5 — US3: real-git integration (Tier 2)

- [x] T028 Write `internal/action/runtime/git_push_handler_integration_test.go`
      (`//go:build integration`) with helpers creating a bare repo and a seeded source repo.
- [x] T029 Write `TestGitPushIntegrationCreatesAndUpdatesRef` (first push creates
      `refs/heads/<ref>` at `from.commit_sha`; second push with a descendant commit and
      `force_with_lease = true` advances the ref).
- [x] T030 Write `TestGitPushIntegrationLeaseViolationLeavesRefUnchanged` (decorator adapter moves
      the remote head after lease resolution → push fails, ref still points at the moved head).
- [x] T031 Write `TestGitPushIntegrationRejectsInvalidRefBeforeMutation` (invalid `ref` fails with
      `git_push config:` and the bare repo ref set is byte-identical before/after).
- [x] T032 Run `go test -tags=integration ./internal/action/runtime/ -run 'TestGitPush' -count=1`
      and confirm green (no production changes required beyond T027).

## Phase 6 — Verification and wrap-up

- [x] T033 Run `gofmt -l .` (must print nothing).
- [x] T034 Run `go build ./...`.
- [x] T035 Run `go vet ./...`.
- [x] T036 Run `go test ./internal/action/... -count=1`.
- [x] T037 Run `go test ./... -count=1`.
- [x] T038 Run `go test -tags=integration ./internal/action/runtime/ -run 'TestGitPush' -count=1`.
- [x] T039 Confirm no `tool_handler.go`, `github_client.go`, `github_pr_handler.go`, daemon wiring
      or `internal/action/spec` edits exist in the slice diff.
- [x] T040 Write `.sofa/artifacts/summary.md` with gate output.

## Verification log (2026-02-14)

| Gate | Command | Result |
| --- | --- | --- |
| Format | `gofmt -l .` | clean (no output) |
| Build | `go build ./...` | exit 0 |
| Vet | `go vet ./...` | exit 0 |
| Tier 1 (slice) | `go test ./internal/action/... -count=1` | `ok internal/action/runtime 0.068s`, `ok internal/action/spec 0.017s` |
| Tier 1 (repo) | `go test ./... -count=1` | all packages `ok` |
| Tier 2 | `go test -tags=integration ./internal/action/runtime/ -run 'TestGitPush' -count=1` | `ok internal/action/runtime 0.257s` |
