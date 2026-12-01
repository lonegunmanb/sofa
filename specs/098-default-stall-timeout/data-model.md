# Data Model: Default Stall Timeout

## Exported constants (`internal/server/server.go`)

| Symbol | Type | Value | Meaning |
|--------|------|-------|---------|
| `server.DefaultStallTimeout` | `time.Duration` | `10 * time.Minute` | Default watchdog stall threshold injected into `RunStartDefaults`. |
| `server.DefaultWatchdogCheckInterval` | `time.Duration` | `1 * time.Second` | Default watchdog polling interval injected alongside it. |

Rationale for `10m`: it covers a single non-streaming reasoning window of slow models
(`gemini-4-neon`, `deepseek-v4.1`) while still self-healing a genuine deadlock within ten
minutes instead of hanging indefinitely.

## Unchanged structs

`server.RunStartDefaults` (already declared at `internal/server/server.go:22-29`) keeps its
existing fields; only its call-site population changes:

```go
type RunStartDefaults struct {
    RequiredArch          string
    TargetPlatform        *harnessinstaller.Platform
    MaxGatekeeperReworks  int
    MaxArtifactReworks    int
    StallTimeout          time.Duration // now always populated by the CLI
    WatchdogCheckInterval time.Duration // now always populated by the CLI
}
```

`cli.devServerConfig` and `cli.distributedServerConfig` each gain:

```go
StallTimeout time.Duration
```

## Resolution precedence (`cli.ResolveStallTimeout`)

| Priority | Source | Condition | Result |
|----------|--------|-----------|--------|
| 1 | `--stall-timeout` flag | `flagChanged == true` | `flagValue` unchanged, error if `< 0` |
| 2 | `SOFA_STALL_TIMEOUT` env | non-blank value | parsed via `time.ParseDuration`, error if unparsable or `< 0` |
| 3 | `server.DefaultStallTimeout` | neither of the above | `10 * time.Minute` |

## Value semantics

| Value | Behaviour |
|-------|-----------|
| `> 0` | Watchdog armed; `watchdog.go:202` starts the goroutine. |
| `0` | Watchdog **disabled** — the documented debug escape hatch (`--stall-timeout=0` / `SOFA_STALL_TIMEOUT=0`). Must never be coerced back to the default. |
| `< 0` | Configuration error surfaced before any daemon/network start; `WatchdogTurnOptions` would otherwise treat it as "disabled", hiding operator mistakes. |

## State transitions

No new persisted state. Both values already round-trip through `persistedRunState`
(`stall_timeout`, `watchdog_check_interval` JSON keys) and are re-emitted on resume, so a
restarted `RunActor` reuses the originally resolved values.
