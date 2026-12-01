# Tasks: `098-default-stall-timeout`

Dependency-ordered. Every RED task precedes its GREEN counterpart, per Constitution II.

## Phase 1 — Specification (Constitution I)

- [x] T001 Author `specs/098-default-stall-timeout/spec.md`.
- [x] T002 Author `research.md` with the hop-by-hop propagation trace (B.2 step 3) proving
      `internal/server/handlers.go` needs no change.
- [x] T003 Author `data-model.md` and `contracts/stall-timeout-cli.md`.
- [x] T004 Author `plan.md` including the Constitution Check I–VI.

## Phase 2 — RED: failing tests first

- [x] T005 **(RED)** Create `internal/server/stall_timeout_test.go` with
      `TestStartRunForwardsStallTimeoutDefaults`: build a server whose
      `RunDefaults{StallTimeout: 10*time.Minute, WatchdogCheckInterval: time.Second}`,
      multipart-POST a valid plan, assert the captured `run.StartRunReq` carries both values.
      Run it: **FAILS** — `server.DefaultStallTimeout` / `DefaultWatchdogCheckInterval` do not
      exist yet (compile failure), and no code path sets the defaults.
- [x] T006 **(RED)** Extend `internal/cli/server_cmd_test.go` (package `cli_test`) with:
      - `TestResolveStallTimeoutDefaultsToTenMinutes`
      - `TestResolveStallTimeoutFromEnv`
      - `TestResolveStallTimeoutExplicitZeroDisables`
      - `TestResolveStallTimeoutEnvZeroDisables`
      - `TestResolveStallTimeoutRejectsNegativeFlag`
      - `TestResolveStallTimeoutRejectsMalformedEnv`
      - `TestServerHelpExposesStallTimeoutFlag`
      - `TestServerRejectsNegativeStallTimeoutBeforeStart`
      Run them: **FAILS** — `cli.ResolveStallTimeout` undefined and the flag/help entry
      absent.

RED evidence (captured before any production change):

```
$ go vet ./internal/cli/... ./internal/server/...
vet: internal/cli/server_cmd_test.go:71:18: undefined: cli.ResolveStallTimeout
FAIL	github.com/lonegunmanb/sofa/internal/cli [build failed]

$ go test ./internal/server/ -run TestStartRunForwardsStallTimeoutDefaults -count=1
internal/server/stall_timeout_test.go:25:34: undefined: server.DefaultStallTimeout
internal/server/stall_timeout_test.go:26:34: undefined: server.DefaultWatchdogCheckInterval
FAIL	github.com/lonegunmanb/sofa/internal/server [build failed]
```

GREEN evidence:

```
$ go test ./internal/cli/... ./internal/server/... -count=1
ok  	github.com/lonegunmanb/sofa/internal/cli	0.086s
ok  	github.com/lonegunmanb/sofa/internal/server	0.469s
```

## Phase 3 — GREEN: minimal implementation

- [x] T007 Add the `DefaultStallTimeout` / `DefaultWatchdogCheckInterval` const block with its
      rationale comment to `internal/server/server.go`. (depends on T005)
- [x] T008 Add `stallTimeoutEnv`, `ResolveStallTimeout`, and the `--stall-timeout` flag binding
      to `internal/cli/server_cmd.go`. (depends on T006, T007)
- [x] T009 Resolve inside `RunE` and short-circuit on error before any daemon start; add
      `StallTimeout` to `devServerConfig` and `distributedServerConfig`. (depends on T008)
- [x] T010 Inject `StallTimeout` + `WatchdogCheckInterval` into both `RunStartDefaults` blocks,
      preserving `RequiredArch` / `TargetPlatform`. (depends on T009)

## Phase 4 — REFACTOR & verification

- [x] T011 Re-run targeted tests unchanged (no production-behaviour drift): 11 CLI tests and
      `TestStartRunForwardsStallTimeoutDefaults` all pass.
- [x] T012 `gofmt -l .` → empty.
- [x] T013 `go vet ./...` → clean.
- [x] T014 `go test ./internal/cli/... ./internal/server/... -count=1` → pass.
- [x] T015 `go test ./... -count=1` → pass.
- [x] T016 Confirm no file outside the owned set changed.
