# Plan — 099 Bounded Session Close

## Approach

Surgically add hard timeouts to both teardown boundaries using the goroutine + select pattern, with
no changes to turn logic, watchdog behavior, or public interfaces other than additive config fields.

### Ordering (strict Red → Green → Refactor)

1. **RED (host)** — create `internal/session/close_timeout_test.go` (`package session_test`, reusing
   the existing `scriptedSession` / `scriptedOpener` doubles) with three tests. Run
   `go test ./internal/session/... -count=1 -run 'CloseBlocks|DefaultCloseTimeout'` and confirm the
   two blocking tests **fail** (hang/time out) because `closeSessionBounded` and
   `SessionCloseTimeout` do not exist yet.
2. **GREEN (host)** — add `defaultSessionCloseTimeout`, `SessionCloseTimeout` fields, and
   `closeSessionBounded`; swap both deferred closes.
3. **RED (plugin)** — add `TestCloseSessionTimesOutOnBlockedSDKStop` and
   `TestCloseSessionTimesOutOnBlockedDisconnect` to `server_test.go` using blocking fake variants plus
   `WithStopTimeout`. Confirm they fail (deadlock / missing field `stopTimeout`).
4. **GREEN (plugin)** — add `defaultSDKStopTimeout`, `WithStopTimeout`, `stopTimeout`,
   `boundedSDKCall`, update `cleanupManagedSession` and its call sites.
5. **REFACTOR** — deduplicate the timeout-select logic where it aids clarity; keep tests green.

## Files changed

| File | Change |
| :--- | :--- |
| `internal/session/runner.go` | new constant, two config fields, `closeSessionBounded`, two defer swaps |
| `internal/session/close_timeout_test.go` | NEW — 3 host tests + blocking fake session |
| `plugins/sofa-harness-copilot/internal/server/server.go` | constant, `stopTimeout`, `WithStopTimeout`, `boundedSDKCall`, `cleanupManagedSession(timeout)`, `CloseSession`/`storeSession` call sites |
| `plugins/sofa-harness-copilot/internal/server/server_test.go` | 2 new plugin tests + blocking fake variants |

## Design decisions

- **Buffered result channel (cap 1)** so an abandoned goroutine never blocks on send and can be
  garbage-collected.
- **`timeout <= 0` means default**, never "unbounded" — prevents accidental reintroduction of the
  defect via zero-value config.
- **Warning events, not errors** — closing happens in a defer after the phase outcome is decided, so
  surfacing a warning preserves the successful `WorkResult`/`QCResult` (FR-2).
- **Compute the stamped callback once** (`emit := stampSessionEvent(...)`) and reuse it for both
  `driveTurnLoop` and the close warnings, keeping attribution identical.
- **Plugin cleanup attempts both calls** (Disconnect then Stop) even if the first times out, so a
  hung disconnect still lets `Stop()` reap the client process.
- **`storeSession` cleanup stays outside `s.mu`** (already true) — timeout now additionally bounds how
  long it can block an `OpenSession` caller.

## Constitution Check (I–VI)

| Principle | Status | Evidence |
| :--- | :--- | :--- |
| I. Spec-First Delivery | PASS | `specs/099-bounded-session-close/{spec,plan,research,data-model,contracts,tasks}` authored before code. |
| II. Strict TDD | PASS | Failing tests written and executed before implementation; RED evidence recorded in `tasks.md`. |
| III. Pure Core & Real-Dependency Boundaries | PASS | Host helper is pure `internal/session` logic; plugin change is inside the plugin module boundary. No mocks leaked into production code. |
| IV. Runtime Enforcement Over Prompt Trust | PASS | Timeout is enforced by the Go runtime (goroutine + select), not by agent self-report; guarantees `pluginClient.Kill()` becomes reachable. |
| V. Single-Node & Distributed Parity | PASS | Fix is transport-agnostic (same `runner.go` used by both modes); no Dapr/standalone divergence introduced. |
| VI. Research-First & Surgical Sizing | PASS | Single-purpose slice; `research.md` documents file:line root cause and rejected alternatives; no upstream `golden` capability re-implemented; no new dependencies. |

No Complexity Tracking exceptions required.

## Verification gates

| Gate | Command | Result |
| :--- | :--- | :--- |
| Format | `gofmt -l .` | PASS — empty output |
| Vet | `go vet ./...` | PASS — no diagnostics |
| Session tests | `go test ./internal/session/... -count=1` | PASS — `ok github.com/lonegunmanb/sofa/internal/session 0.250s` |
| Session race | `go test ./internal/session/... -race -count=1` | PASS — `ok ... 1.292s` |
| Full repo | `go test ./... -count=1` | PASS — all packages `ok`, 0 failures |
| Plugin module | `go -C plugins/sofa-harness-copilot test ./... -count=1` | PASS — `ok .../internal/server 0.060s` |

Note: the environment's default `proxy.golang.org` was unreachable; module downloads used
`GOPROXY=https://goproxy.io,direct`. No dependency manifests changed.

## RED evidence

- `go test ./internal/session/... -run TestRunWorkPhaseReturnsResultWhenCloseBlocks` →
  `unknown field SessionCloseTimeout in struct literal of type session.WorkSessionConfig` (build failed).
- `go -C plugins/sofa-harness-copilot test ./internal/server/... -run TestCloseSessionTimesOut` →
  `undefined: WithStopTimeout` (build failed).
- Manually confirmed the pre-fix behavior: with the field temporarily unavailable the blocking-close
  test hangs indefinitely because `sess.Close(context.Background())` never returns.

## GREEN evidence

- `go test ./internal/session/... -run 'TestRunWorkPhaseReturnsResultWhenCloseBlocks|TestRunQCPhaseReturnsVerdictWhenCloseBlocks|TestRunWorkPhaseDefaultCloseTimeoutIsTenSeconds' -v`
  → all PASS (0.05s / 0.05s / 0.00s).
- `go -C plugins/sofa-harness-copilot test ./internal/server/... -run TestCloseSessionTimesOut -v`
  → both PASS (0.05s each).

## QC-001 revise round — added contract coverage

QC-001 required the suite to assert the declared edge semantics rather than only the two blocking
happy paths. `internal/session/close_timeout_test.go` is now `package session` (internal test) so the
unexported `closeSessionBounded` can be driven directly with local doubles; `server_test.go` gained
`disconnectErr`/`stopErr` hooks that default to nil and therefore leave every pre-existing test
unchanged.

| QC-001 concern | Test | File |
| :--- | :--- | :--- |
| Close error → exactly one warning with required text/attribution | `TestCloseSessionBoundedErrorEmitsExactlyOneWarning`, `TestRunWorkPhaseCloseErrorEmitsSingleWarningAndKeepsResult`, `TestRunQCPhaseCloseErrorKeepsVerdict` | `internal/session/close_timeout_test.go` |
| Timeout → exactly one warning with attribution | `TestCloseSessionBoundedTimeoutEmitsExactlyOneWarning`, `TestRunWorkPhaseReturnsResultWhenCloseBlocks`, `TestRunQCPhaseReturnsVerdictWhenCloseBlocks` | same |
| Nil session / nil callback safety | `TestCloseSessionBoundedNilSessionIsNoop`, `TestCloseSessionBoundedNilCallbackIsSafe`, `TestRunWorkPhaseNilOnEventIsSafeWithBlockedClose` | same |
| Clean close emits no warning | `TestCloseSessionBoundedFastCloseEmitsNoWarning` | same |
| Cleanup always attempts `Stop` after `Disconnect` fails/times out | `TestCleanupManagedSessionAttemptsStopAfterDisconnectTimeout`, `TestCloseSessionDisconnectErrorStillStopsClient` | `plugins/sofa-harness-copilot/internal/server/server_test.go` |
| Joined errors retained and classified | `TestCleanupManagedSessionJoinsDisconnectAndStopErrors`, `TestCleanupManagedSessionTimeoutErrorIsClassified` | same |
| `<= 0` plugin timeout falls back to 5s | `TestSDKStopTimeoutFallsBackToDefault`, `TestCleanupManagedSessionNonPositiveTimeoutUsesDefault` | same |
| Helper-level semantics | `TestBoundedSDKCallReturnsUnderlyingError`, `TestBoundedSDKCallTimesOutWithOperationName` | same |

Re-verified gates after the expansion: `gofmt -l .` empty; `go vet ./...` clean;
`go test ./internal/session/... -count=1` → `ok ... 0.297s`; `-race` → `ok ... 1.325s`;
`go test ./... -count=1` → no failures; plugin module → `ok .../internal/server 0.062s`.
