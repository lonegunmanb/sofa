# Contract: `--stall-timeout` / `SOFA_STALL_TIMEOUT`

## Surface

`sofa server [--dev] [--stall-timeout <duration>]`

| Item | Value |
|------|-------|
| Flag name | `--stall-timeout` |
| Type | `time.Duration` (Go duration string, e.g. `10m`, `90s`, `1h30m`) |
| Environment variable | `SOFA_STALL_TIMEOUT` |
| Default | `server.DefaultStallTimeout` (`10m`) |
| Applies to | `sofa server --dev` and distributed `sofa server` |
| Help text | must be listed in `sofa server --help` |

## Resolution algorithm (`cli.ResolveStallTimeout`)

```
func ResolveStallTimeout(flagValue time.Duration, flagChanged bool, lookup func(string) (string, bool)) (time.Duration, error)
```

1. `flagChanged == true`
   → `flagValue >= 0` returns `(flagValue, nil)`; `flagValue < 0` returns
   `(0, error("--stall-timeout must be >= 0 (0 disables the watchdog), got -1s"))`.
   An explicit `0` therefore disables the watchdog.
2. otherwise, consult `lookup("SOFA_STALL_TIMEOUT")`
   - unset, `ok == false`, or blank after `strings.TrimSpace` → fall through to step 3
   - non-blank → `time.ParseDuration(strings.TrimSpace(v))`
     - parse error → `(0, fmt.Errorf("parse SOFA_STALL_TIMEOUT: %w", err))`
     - parsed `< 0` → `(0, error("SOFA_STALL_TIMEOUT must be >= 0 (0 disables the watchdog), got ..."))`
     - else → `(parsed, nil)`
3. `lookup == nil` or nothing found → `(server.DefaultStallTimeout, nil)`

The function is pure: no clock, no filesystem, no network.

## Error behaviour

- Every error is returned from `RunE` **before** `runDevServer` / `runDistributedServer` is
  invoked, so no daemon, Dapr client, listener, or bind happens.
- `cli.Run` maps a non-usage error to `ExitFailure` (1) and writes `error: <message>` to
  stderr (`internal/cli/command.go:465-469`).
- A malformed flag value (e.g. `--stall-timeout=abc`) is rejected by Cobra's
  `time.Duration` parser and surfaced as `ExitUsage` (2).

## Downstream injection

Both `server.New(server.Config{...})` call sites populate:

```go
RunDefaults: server.RunStartDefaults{
    RequiredArch:          platform.Key(),
    TargetPlatform:        &platform,
    StallTimeout:          resolved,                               // 10m by default
    WatchdogCheckInterval: server.DefaultWatchdogCheckInterval,    // 1s
},
```

`internal/server/handlers.go` forwards both into `run.StartRunReq` unchanged
(`handlers.go:584-585`); no server-side defaulting is added, so an explicit `0` survives
to `WatchdogTurnOptions.StallTimeout` and keeps the watchdog disabled.
