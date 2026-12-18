# Tasks

- [x] T001 Write `spec.md` and `plan.md` with the Old-Path Parity Table.
- [x] T002 (Red) Add `nib/session/issue100_max_output_tokens_test.go` covering
  matcher allow/deny cases, retry exclusion, deferred interjection draining,
  phase prompts, work/QC/arbitrator/negotiation recovery, bounds, handoff
  priority, and turn-zero Issue #82 recovery.
- [x] T003 (Red) Run `go test ./nib/session -run TestIssue100 -count=1` and
  confirm failure for the missing implementation.
- [x] T004 (Green) Add `output_truncation.go` with matchers, bounds, warning
  helper, and phase-aware continuation prompt.
- [x] T005 (Green) Add nil-safe `DrainDeferredInterjections` in `gates.go`.
- [x] T006 (Green) Exclude output truncation from
  `RetryExecutor.isModelCallRetryable`.
- [x] T007 (Green) Add bounded truncation recovery, handoff priority, and
  turn-zero prompt preservation in `driveTurnLoop`.
- [x] T008 (Green) Wire `newSessionRecovery` into
  `openArbitratorPhaseSession` and `RunArbitratorPhase`.
- [x] T009 (Refactor) Run `go vet ./nib/session`, `go test -race ./nib/session`, and
  `golangci-lint run ./nib/session/...`.
- [x] T010 (Verify) Run `go run ./cmd/nibboundary ./nib/...`, inspect the final
  diff against write boundaries, and write `/.sofa/artifacts/summary.md`.
- [x] T011 (Red -> Green) Add QC adversarial fixtures for incomplete-response
  variants, HTTP 400 parameter-range diagnostics, JSON reason-key boundaries,
  transport-like truncation diagnostics, and active-session propagation after
  watchdog reopen; fix the matcher, `retryTurnFailure` ordering, and phase
  session refresh.
- [x] T012 (Verify) Correct the Old-Path Parity Table wording and re-run
  scoped `nib/session` race tests, `golangci-lint`, `nibboundary`,
  `hookspurity`, `go vet`, `gofmt`, and `git diff --check`.
- [x] T013 (Red -> Green) Add `TestIssue100_Round2MatcherRecovery` covering
  dotted/underscore reason-key suffixes, prose `length of input context`,
  captured tool stderr `invalid patch:`, and positive/negative controls; fix
  whole-key matching, complete delimited reason values, and primary-diagnostic
  validation scoping in `output_truncation.go`.
