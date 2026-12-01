# Tasks — 099 Bounded Session Close

Dependency-ordered. Every story lists **failing test tasks before implementation tasks**
(Constitution II).

## T001 — RED: host blocked-close Work test
- [x] T001 Create `internal/session/close_timeout_test.go` (`package session_test`) with
  `blockingCloseSession` (embeds/reuses `scriptedSession`, `Close` blocks on a channel until released)
  and `TestRunWorkPhaseReturnsResultWhenCloseBlocks`.
- [x] T002 Run `go test ./internal/session/... -count=1 -run TestRunWorkPhaseReturnsResultWhenCloseBlocks`;
  record the failure reason (no `SessionCloseTimeout` field / `RunWorkPhase` hangs).

## T002 — RED: host blocked-close QC test
- [x] T003 Add `TestRunQCPhaseReturnsVerdictWhenCloseBlocks`.
- [x] T004 Run it; record failure.

## T003 — RED: default path test
- [x] T005 Add `TestRunWorkPhaseDefaultCloseTimeoutIsTenSeconds` (fast close, `SessionCloseTimeout: 0`,
  no warning event, session closed).

## T004 — GREEN: host implementation
- [x] T006 `internal/session/runner.go`: add `defaultSessionCloseTimeout = 10 * time.Second`.
- [x] T007 Add `SessionCloseTimeout time.Duration` to `WorkSessionConfig` and `QCSessionConfig`.
- [x] T008 Implement `closeSessionBounded(...)` per `contracts/bounded-session-close.md`.
- [x] T009 Replace both `defer func(){ _ = sess.Close(context.Background()) }()` with
  `defer closeSessionBounded(sess, cfg.SessionCloseTimeout, emit, cfg.SessionRole, cfg.Round, cfg.Model)`
  where `emit := stampSessionEvent(...)` is computed once and reused by `driveTurnLoop`.
- [x] T010 `go test ./internal/session/... -count=1` → GREEN for T001–T003.

## T005 — RED: plugin blocked Stop test
- [x] T011 Add blocking variant to `fakeSDKClient` (`stopBlock chan struct{}`) without changing
  existing behavior when nil.
- [x] T012 Add `TestCloseSessionTimesOutOnBlockedSDKStop` using `WithStopTimeout(50ms)`.
- [x] T013 Run `go -C plugins/sofa-harness-copilot test ./internal/server/... -run TestCloseSessionTimesOut`;
  record failure (compile error: `WithStopTimeout` / `stopTimeout` missing).

## T006 — RED: plugin blocked Disconnect test
- [x] T014 Add `disconnectBlock chan struct{}` to `fakeSDKSession` and
  `TestCloseSessionTimesOutOnBlockedDisconnect`.
- [x] T015 Run it; record failure.

## T007 — GREEN: plugin implementation
- [x] T016 `server.go`: add `defaultSDKStopTimeout = 5 * time.Second`, `Server.stopTimeout`,
  `WithStopTimeout`, `sdkStopTimeout()` helper.
- [x] T017 Implement `boundedSDKCall(op, timeout, fn)`.
- [x] T018 Update `cleanupManagedSession(managed, timeout)`; call sites in `CloseSession` and
  `storeSession`.
- [x] T019 `go -C plugins/sofa-harness-copilot test ./... -count=1` → GREEN for T005–T006.

## T008 — REFACTOR + verification
- [x] T020 Review for duplication; keep green.
- [x] T021 `gofmt -l .`, `go vet ./...`, `go test ./internal/session/... -count=1`,
  `go test ./internal/session/... -race -count=1`, `go test ./... -count=1`,
  `go -C plugins/sofa-harness-copilot test ./... -count=1`.

## RED/GREEN evidence log

- RED (host): `go test ./internal/session/... -run TestRunWorkPhaseReturnsResultWhenCloseBlocks` →
  `close_timeout_test.go:97:3: unknown field SessionCloseTimeout in struct literal of type "github.com/lonegunmanb/sofa/internal/session".WorkSessionConfig` (and QC :146, default :186). Build failed as expected.
- RED (plugin): `go -C plugins/sofa-harness-copilot test ./internal/server/... -run TestCloseSessionTimesOut` →
  `server_test.go:1283:3: undefined: WithStopTimeout` (and :1311). Build failed as expected.
- GREEN (host): `go test ./internal/session/... -run 'TestRunWorkPhaseReturnsResultWhenCloseBlocks|TestRunQCPhaseReturnsVerdictWhenCloseBlocks|TestRunWorkPhaseDefaultCloseTimeoutIsTenSeconds' -v`
  → `--- PASS: TestRunWorkPhaseReturnsResultWhenCloseBlocks (0.05s)`, `--- PASS: TestRunQCPhaseReturnsVerdictWhenCloseBlocks (0.05s)`, `--- PASS: TestRunWorkPhaseDefaultCloseTimeoutIsTenSeconds (0.00s)`.
- GREEN (plugin): `go -C plugins/sofa-harness-copilot test ./internal/server/... -run TestCloseSessionTimesOut -v`
  → `--- PASS: TestCloseSessionTimesOutOnBlockedSDKStop (0.05s)`, `--- PASS: TestCloseSessionTimesOutOnBlockedDisconnect (0.05s)`.
- GATES: `gofmt -l .` empty; `go vet ./...` clean; `go test ./internal/session/... -count=1` ok; `-race` ok;
  `go test ./... -count=1` all ok; plugin module `go test ./... -count=1` ok.

## T009 — QC-001: contract-level coverage expansion (revise round)

- [x] T022 Re-scope `internal/session/close_timeout_test.go` to `package session` so the unexported
  `closeSessionBounded` helper can be exercised directly (local doubles `closeTestSession`,
  `closeTestOpener`, `closeEventRecorder`, `invokeHostTool` replace the external `scripted*` fakes).
- [x] T023 Host: `TestCloseSessionBoundedTimeoutEmitsExactlyOneWarning` — exactly one
  `EventSessionWarning` with "session close timed out" plus the configured role/round/model attribution.
- [x] T024 Host: `TestCloseSessionBoundedErrorEmitsExactlyOneWarning` — non-nil `Close` error yields
  exactly one warning carrying the error text and no result overwrite.
- [x] T025 Host: `TestCloseSessionBoundedFastCloseEmitsNoWarning` — a clean close emits nothing.
- [x] T026 Host: `TestCloseSessionBoundedNilSessionIsNoop` / `TestCloseSessionBoundedNilCallbackIsSafe`
  — nil-receiver and nil-callback safety.
- [x] T027 Host: `TestRunWorkPhaseCloseErrorEmitsSingleWarningAndKeepsResult` /
  `TestRunQCPhaseCloseErrorKeepsVerdict` — FR-3 "never overwrite a successful result".
- [x] T028 Host: `TestRunWorkPhaseNilOnEventIsSafeWithBlockedClose` — a blocked close with a nil
  `OnEvent` must not panic.
- [x] T029 Plugin: `disconnectErr` on `fakeSDKSession` and `stopErr` on `fakeSDKClient` (nil keeps
  existing test behavior unchanged).
- [x] T030 Plugin: `TestCleanupManagedSessionAttemptsStopAfterDisconnectTimeout` — `Stop()` is still
  attempted after `Disconnect` times out, and the SDK slot is cleared.
- [x] T031 Plugin: `TestCleanupManagedSessionJoinsDisconnectAndStopErrors` — `errors.Is` holds for both
  causes and both messages appear (joined error contract).
- [x] T032 Plugin: `TestCleanupManagedSessionTimeoutErrorIsClassified` — `classifyError` yields a
  non-nil TRANSIENT detail containing "timed out".
- [x] T033 Plugin: `TestSDKStopTimeoutFallsBackToDefault` /
  `TestCleanupManagedSessionNonPositiveTimeoutUsesDefault` — `<= 0` falls back to the 5s default and
  does not behave as an immediate deadline.
- [x] T034 Plugin: `TestBoundedSDKCallReturnsUnderlyingError` /
  `TestBoundedSDKCallTimesOutWithOperationName` — helper-level semantics.
- [x] T035 Plugin: `TestCloseSessionDisconnectErrorStillStopsClient` — RPC-level propagation of the
  disconnect error plus a still-attempted `Stop()`.
- [x] T036 Re-run every verification gate.

### QC-001 evidence log

- GREEN (host): `go test ./internal/session/... -count=1 -run 'CloseBlocks|DefaultCloseTimeout|NilOnEvent|CloseSessionBounded|CloseError' -v`
  → 11/11 PASS (`ok github.com/lonegunmanb/sofa/internal/session 0.162s`).
- GREEN (plugin): `go -C plugins/sofa-harness-copilot test ./internal/server/... -count=1 -run 'TestSDKStopTimeout|TestCleanupManagedSession|TestBoundedSDKCall|TestCloseSession' -v`
  → 9/9 PASS (`ok .../internal/server 0.058s`).
- GATES re-run after the expansion: `gofmt -l .` empty; `go vet ./...` clean;
  `go test ./internal/session/... -count=1` ok (0.297s); `-race` ok (1.325s);
  `go test ./... -count=1` no failures; `go -C plugins/sofa-harness-copilot test ./... -count=1` ok (0.062s).
