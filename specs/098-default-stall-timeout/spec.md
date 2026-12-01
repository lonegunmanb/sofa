# Feature Specification: Default Stall Timeout for `sofa server`

**Feature Branch**: `098-default-stall-timeout`
**Created**: 2026-12-01
**Status**: Implemented
**Slice**: `bugfix-harness-b-default-stall-timeout` (section B of
`docs/stage5/bugfix-harness-observability-and-hang-prevention.md`)

## Problem Statement

`internal/session/watchdog.go:202` only starts the `StallWatchdog` when
`opts.StallTimeout > 0`. The only production constructors of `server.Config` —
`internal/cli/server_cmd.go:299-302` (`--dev`) and `internal/cli/server_cmd.go:456-459`
(distributed) — build `server.RunStartDefaults{RequiredArch, TargetPlatform}` and never set
`StallTimeout`. The zero value therefore reaches `RunStartReq` for every real `sofa server`
deployment, so the watchdog is silently disabled and a deadlocked harness plugin hangs the
node forever (observed 14–17 minute silent stalls with `sofa-harness-copilot` and
`sofa-harness-agy`).

The propagation chain itself is already complete end-to-end (verified hop-by-hop in
`research.md`). The single defect is the missing *server-side default* and the absence of an
operator-facing override.

## Actors

- **Operator**: runs `sofa server --dev` or a distributed `sofa server`; needs hang
  self-healing by default and needs to tune or disable it for debugging.
- **Worker node pipeline**: receives `StallTimeout` / `WatchdogCheckInterval` through
  `RunStartReq` and passes them to the session watchdog.
- **Root-cause auditor**: needs every default documented and unit-tested so the regression
  cannot silently reappear.

## User Stories

### US-1 — Watchdog enabled by default in every server mode (P0)

As an operator starting `sofa server` in either `--dev` or distributed mode, I want a
non-zero default `StallTimeout`, so that a harness plugin that stops making progress is
aborted and resumed instead of hanging the run indefinitely.

**Acceptance scenarios**

1. Starting the server without `--stall-timeout` and without `SOFA_STALL_TIMEOUT` injects
   `StallTimeout = 10m` and `WatchdogCheckInterval = 1s` into `server.RunStartDefaults`.
2. `POST /api/v1/runs` on a server configured with those defaults forwards both values
   verbatim to the backend `StartRunReq`.

### US-2 — Operator override via flag or environment (P1)

As an operator, I want `--stall-timeout` and `SOFA_STALL_TIMEOUT` to override the default, so
that I can raise the threshold for slow reasoning models or disable it for debugging.

**Acceptance scenarios**

1. `SOFA_STALL_TIMEOUT=3m` with no flag resolves to `3m`.
2. An explicit `--stall-timeout` (including `--stall-timeout=0`) always wins over the
   environment and the default.
3. `--stall-timeout=0` disables the watchdog (resolves to `0`), preserving the documented
   "`0` = disabled" semantics of `WatchdogTurnOptions.StallTimeout`.
4. `SOFA_STALL_TIMEOUT=0` also resolves to `0`.
5. `--stall-timeout` appears in `sofa server --help`.

### US-3 — Invalid configuration fails fast (P1)

As an operator, I want an invalid timeout rejected before any daemon, listener, or network
work starts, so that a typo never produces a half-started server.

**Acceptance scenarios**

1. `--stall-timeout=-1s` returns a non-zero exit code and prints a validation message to
   stderr without starting a daemon or binding a listener.
2. `SOFA_STALL_TIMEOUT=garbage` returns an error (wrapping the `time.ParseDuration`
   failure).

## Functional Requirements

- **FR-1**: `internal/server` MUST export `DefaultStallTimeout = 10 * time.Minute` and
  `DefaultWatchdogCheckInterval = 1 * time.Second`.
- **FR-2**: `internal/cli` MUST export a pure resolver
  `ResolveStallTimeout(flagValue time.Duration, flagChanged bool, lookup func(string) (string, bool)) (time.Duration, error)`
  implementing precedence `flag > SOFA_STALL_TIMEOUT > DefaultStallTimeout`.
- **FR-3**: `sofa server` MUST bind `--stall-timeout` (`time.Duration`) for both `--dev` and
  distributed modes.
- **FR-4**: The command MUST return the resolver error before any daemon/network/listener
  work starts.
- **FR-5**: Both `server.New` call sites MUST inject `StallTimeout` and
  `WatchdogCheckInterval` into `RunStartDefaults` while preserving `RequiredArch` and
  `TargetPlatform`.
- **FR-6**: `RunStartDefaults` values MUST reach `run.StartRunReq` unchanged, including an
  explicit `0`.

## Non-Goals

- **No watchdog logic change**: `internal/session/watchdog.go`, `internal/session/runner.go`,
  `internal/harness/runtime/**`, `internal/worker/runner/**`, and
  `plugins/sofa-harness-copilot/**` are owned by sibling slices A/C/D and are untouched.
- **No new `handlers.go` defaulting**: research proves every hop already forwards the values;
  adding a resolver fallback in `handlers.go` would silently convert an explicit `0` into the
  default and break the disable switch.
- No new CLI subcommands, config-file keys, or REST fields.
- No change to the blueprint document.
