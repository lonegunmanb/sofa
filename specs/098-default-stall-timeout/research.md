# Research: Stall Timeout Propagation (B.2 step 3)

## Question

`docs/stage5/bugfix-harness-observability-and-hang-prevention.md` §B.2.3 asks: verify whether
`s.cfg.RunDefaults.StallTimeout` / `WatchdogCheckInterval` are already forwarded through
`handlers.StartRun` → `RunActor` → `NodeActor` → `WorkerDaemon` → `WorkerRunner` →
`runner.NodeExecutionRequest`. Patch `internal/server/handlers.go` only if a hop is missing.

## Answer

**No gap exists. `internal/server/handlers.go` requires no change.**

The only defect is upstream of the chain: `internal/cli/server_cmd.go` never populates
`RunStartDefaults.StallTimeout`, so the zero value enters a chain that already forwards it
faithfully.

## Hop-by-hop trace (file:line evidence, verified in-tree)

| # | Hop | Evidence | Behaviour |
|---|-----|----------|-----------|
| 1 | `StartRun` handler → `run.StartRunReq` | `internal/server/handlers.go:575-586` (fields at `:584-585`) | Copies `s.cfg.RunDefaults.StallTimeout` and `WatchdogCheckInterval` verbatim, no `> 0` guard. |
| 2 | `RunActor.StartRun` → persisted state | `internal/actor/run/run_actor.go:409-410` (struct fields at `:134-135`, JSON keys `stall_timeout` / `watchdog_check_interval`) | Assigns `req.StallTimeout` / `req.WatchdogCheckInterval` into `persistedRunState`, so the values survive actor reactivation. |
| 3 | persisted state → `node.StartOrResumeReq` | `internal/actor/run/run_actor.go:1543-1544` | Copies `st.StallTimeout` / `st.WatchdogCheckInterval` into the node dispatch request. |
| 4 | `NodeActor` → `DispatchSpec` | `internal/actor/node/actor.go:1965-1970` inside `mergeDispatchSpec` | Copies `req.StallTimeout` when `> 0`; a `0` leaves the cloned previous spec value untouched. Dispatch specs are created fresh per run from the run-level request, so `0` is preserved as `0`. |
| 5 | `DispatchSpec` → `daemon.StartNodeRequest` | `internal/actor/node/actor.go:2056-2057` in `buildDaemonStartNodeRequest` | Unconditional field copy. |
| 6 | `WorkerDaemon` → `runner.NodeExecutionRequest` | `internal/worker/daemon/daemon.go:781-782` | Unconditional field copy into `execReq`. |
| 7 | `NodeExecutionRequest` → session config | `internal/worker/runner/types.go:267-268`, consumed at `internal/worker/runner/worker_runner.go:1166-1167` (work) and `:1386-1387` (QC) | Unconditional copy into `session.WorkSessionConfig` / `QCSessionConfig`. |
| 8 | session config → watchdog options | `internal/session/runner.go:174-175`, `:278-279`, `:456` | Sets `WatchdogTurnOptions.StallTimeout` / `CheckInterval`. |
| 9 | Watchdog gate | `internal/session/watchdog.go:202` (`if opts.StallTimeout > 0`) | Watchdog starts only for a positive value — hence the production bug. |

Conclusion: guard-free monotonic forwarding from step 1 to step 8. Therefore a `handlers.go`
fallback would be redundant **and harmful**: it could not distinguish "operator explicitly
disabled the watchdog with `0`" from "not configured", and would re-enable a deliberately
disabled watchdog.

## Decisions recorded during research

1. **No `handlers.go` change.** Verified above; `0` must remain `0`.
2. **`DefaultWatchdogCheckInterval = 1s`** is injected unconditionally at both `server.New`
   call sites. `watchdog.go:203-206` already falls back to `StallTimeout / 4` when
   `CheckInterval <= 0`, but an explicit `1s` gives predictable detection latency for the
   default 10m stall window and matches the blueprint.
3. **Pure exported resolver.** `cli_test` is an external test package, so the resolver must be
   exported, mirroring the existing exported `cli.DevWorkerTempDir` helper pattern
   (`internal/cli/server_cmd.go:190`).
4. **Blank environment value is treated as unset.** `SOFA_STALL_TIMEOUT=""` or whitespace-only
   is ignored so it falls through to the default, matching the repository-wide
   `envOrDefault` semantics (`internal/cli/client.go:43-50`). Any non-blank unparsable value is
   a hard error.
