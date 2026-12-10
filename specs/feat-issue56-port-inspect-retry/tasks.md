# Tasks: Bounded port-inspect retry (Issue #56)

**Feature Directory**: `specs/feat-issue56-port-inspect-retry/`

## Story 1 — Transient port-query recovery

- [x] T001 (Red) Add Tier 1 tests for retrying `exit status 0xffffffff` and empty stdout with an
      injected recording sleeper, asserting the final `127.0.0.1:<port>` and 200 ms/400 ms delays.
      Red evidence: the targeted test build failed with `unknown field Sleep in
      PodmanEngineOptions` before the hook existed.
- [x] T002 (Green) Add the injectable sleep hook and bounded exponential backoff around the port
      command, retrying only transient failures. Evidence: `go test ./internal/sandbox/runtime -run
      TestPodmanEnginePort -count=1` passes.

## Story 2 — Deterministic failure and cancellation

- [x] T003 (Red) Add tests proving `no such container`, `container not found`, and
      `invalid container port` fail after exactly one attempt with no sleep. Evidence: deterministic
      subtests pass and assert one runner call plus zero recorded sleeps.
- [x] T004 (Red) Add tests for retry exhaustion and cancellation during backoff, asserting four
      calls plus a wrapped last error and `ctx.Err()` respectively. Evidence: exhaustion subtests
      assert 4 calls, 3 recorded delays, and `errors.Is`; cancellation asserts one call and
      `context.Canceled`.
- [x] T005 (Green) Implement deterministic-error classification, exhaustion reporting, and
      context-aware sleep handling. Evidence: malformed output also fails after one attempt, while
      empty successful output uses the retry budget.

## Story 3 — Verification

- [x] T006 Run targeted `go test ./internal/sandbox/runtime -count=1` and record Red/Green evidence.
      Evidence: the full runtime package passed in 13.013s.
- [x] T007 Run `go run ./scripts/check-go-quality.go` and record the result. Evidence: the gate
      completed successfully after gofmt, `go vet ./...`, and `go test ./... -count=1 -p 1`.
- [x] T008 Write `/.sofa/artifacts/summary.md` with the change summary and verification evidence.
