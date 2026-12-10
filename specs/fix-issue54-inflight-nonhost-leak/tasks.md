# Tasks: Anonymous non-host reservation leak (Issue #54)

**Feature Directory**: `specs/fix-issue54-inflight-nonhost-leak/`

## Story 1 — Go session gate leak and nil quota

- [x] T001 (Red) Add `internal/session/issue54_inflight_test.go` covering empty `ToolCallID` with
      `hk-pre-1` / `hk-post-2` mismatch, `ActiveToolCalls() == 0`, and successful
      `sofa_complete_work` / `sofa_qc_submit_verdict` calls. Red evidence: `ActiveToolCalls()` was
      `1` and both handoffs returned "other tool calls are still in flight".
- [x] T002 (Red) Add the nil-quota `PostToolUse` no-panic regression test. `QuotaTracker.Remaining`
      is already nil-safe; the test pins the explicit guard added in T004.
- [x] T003 (Green) `correlationKey` ignores `HookCallID` when `ToolCallID` is empty.
- [x] T004 (Green) Guard the anonymous `PostToolUse` quota probe with `g.quota != nil`.

## Story 2 — Claude harness pre-hook and can_use_tool release

- [x] T005 (Red) Add Python tests for read-only pre-hook denial before `callbacks.pre_tool_use` and
      for `_allow_after_pre_hook` releasing a registered call with `post_tool_use(succeeded=False)`.
- [x] T006 (Green) Track host-registered tool calls and release the matching reservation when
      `_allow_after_pre_hook` denies.

## Story 3 — Verification

- [x] T007 Run targeted Go tests and `go test ./... -count=1`. Evidence: `go test ./internal/session
      -run TestIssue54 -count=1` and `go test ./internal/session -count=1` pass.
- [x] T008 Run `go run ./scripts/check-go-quality.go`. Evidence: gofmt, `go vet ./...`, and
      `go test ./... -count=1 -p 1` pass.
- [x] T009 Run Python tests when available; otherwise run `py_compile` and record the limitation.
      pytest is not installed and the temporary pip bootstrap could not complete over the flaky
      package mirror; `py_compile` passes and a dependency-free smoke harness exercises the real
      `sdk_backend.py` methods successfully.
- [x] T010 Write `/.sofa/artifacts/summary.md`.
