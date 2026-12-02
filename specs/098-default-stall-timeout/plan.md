# Implementation Plan: Default Stall Timeout

**Feature Branch**: `098-default-stall-timeout`
**Slice**: `bugfix-harness-b-default-stall-timeout`
**Status**: Implemented — all quality gates green

## Technical Approach

The propagation chain from `POST /api/v1/runs` down to
`runner.NodeExecutionRequest.StallTimeout` is already complete (evidence in `research.md`).
The fix is therefore confined to (a) declaring the production defaults, (b) resolving an
operator override at the CLI boundary, and (c) injecting both values into the two existing
`server.RunStartDefaults` literals. `internal/server/handlers.go` is deliberately untouched.

### Changes

| File | Change |
|------|--------|
| `internal/server/server.go` | New const block: `DefaultStallTimeout = 10 * time.Minute`, `DefaultWatchdogCheckInterval = 1 * time.Second`, with a rationale comment. |
| `internal/cli/server_cmd.go` | `stallTimeoutEnv` const, exported pure `ResolveStallTimeout`, `--stall-timeout` `DurationVar` binding, `StallTimeout` fields on `devServerConfig` / `distributedServerConfig`, resolution inside `RunE` before any start, and `StallTimeout` + `WatchdogCheckInterval` injected into both `RunStartDefaults` literals. |
| `internal/cli/server_cmd_test.go` | 11 new external-package tests (resolver matrix, env trimming, help flag, fast-fail before start). |
| `internal/server/stall_timeout_test.go` | New `TestStartRunForwardsStallTimeoutDefaults`. |

### Resolution flow

```
RunE
 ├─ ResolveStallTimeout(stallTimeout, Flags().Changed("stall-timeout"), lookupEnvFunc(opts))
 │    ├─ flag changed  → value (error if < 0)
 │    ├─ SOFA_STALL_TIMEOUT non-blank → time.ParseDuration (error if unparsable or < 0)
 │    └─ otherwise → server.DefaultStallTimeout (10m)
 ├─ on error: return immediately (no daemon, no listener, no state directory)
 ├─ --dev   → devServerConfig{StallTimeout: resolved} → runDevServer → server.New(RunDefaults{...})
 └─ default → distributedServerConfig{StallTimeout: resolved} → runDistributedServer → server.New(...)
```

## Constitution Check

| Principle | Compliance | Evidence |
|-----------|-----------|----------|
| **I. Spec-First Delivery** | PASS | `spec.md`, `research.md`, `data-model.md`, `contracts/stall-timeout-cli.md`, `tasks.md` authored before production code. |
| **II. Strict TDD** | PASS | RED captured before implementation: `undefined: cli.ResolveStallTimeout` and `undefined: server.DefaultStallTimeout` / `DefaultWatchdogCheckInterval`; GREEN verified afterwards. No production logic was written before a failing test. |
| **III. Pure Core & Real-Dependency Boundaries** | PASS | `ResolveStallTimeout` is a pure function (no clock, filesystem, or network) unit-tested in-memory; the server test exercises the real chi router over `httptest` with the in-memory backend rather than mocking handlers. |
| **IV. Runtime Enforcement Over Prompt Trust** | PASS | The watchdog trigger remains deterministic (`watchdog.go:202` on a positive `StallTimeout`). No prompt or self-reported signal is involved. An explicit `0` is preserved verbatim, so enforcement cannot be silently re-enabled or disabled. |
| **V. Single-Node & Distributed Parity** | PASS | Both `--dev` and distributed `server.New` call sites inject identical defaults via `RunStartDefaults`; the value round-trips through the same Run/Node actor chain in both modes. |
| **VI. Research-First & Surgical Sizing** | PASS | Hop-by-hop trace in `research.md` inspected the real Actors/Daemon/Runner code and proved no missing hop, avoiding invented `handlers.go` work. The slice touches 2 production files and 2 test files only, no new dependencies. |

**Complexity Tracking**: none — no architectural exception required.

## Verification (commands and results)

Environment note: `proxy.golang.org` is unreachable from this sandbox, so module downloads used
an equivalent Go module proxy mirror; no repository file needed changing (`go.sum` is mounted
read-only and was already complete).

```
$ gofmt -l .
<empty>

$ go vet ./...
<clean — no output>

$ go test ./internal/cli/... ./internal/server/... -count=1
ok  	github.com/lonegunmanb/sofa/internal/cli	0.086s
ok  	github.com/lonegunmanb/sofa/internal/server	0.469s

$ go test ./... -count=1
ok  	github.com/lonegunmanb/sofa/internal/actor/run	0.306s
ok  	github.com/lonegunmanb/sofa/internal/cli	0.127s
ok  	github.com/lonegunmanb/sofa/internal/server	0.499s
ok  	github.com/lonegunmanb/sofa/internal/session	0.148s
ok  	github.com/lonegunmanb/sofa/internal/worker/daemon	0.243s
ok  	github.com/lonegunmanb/sofa/internal/worker/runner	0.204s
... all remaining packages ok; no FAIL lines
```

RED evidence recorded before implementation:

```
$ go vet ./internal/cli/... ./internal/server/...
vet: internal/cli/server_cmd_test.go:71:18: undefined: cli.ResolveStallTimeout

$ go test ./internal/server/ -run TestStartRunForwardsStallTimeoutDefaults -count=1
internal/server/stall_timeout_test.go:25:34: undefined: server.DefaultStallTimeout
internal/server/stall_timeout_test.go:26:34: undefined: server.DefaultWatchdogCheckInterval
FAIL	github.com/lonegunmanb/sofa/internal/server [build failed]
```
