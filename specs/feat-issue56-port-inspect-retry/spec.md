# Feature Specification: Bounded port-inspect retry (Issue #56)

**Feature Directory**: `specs/feat-issue56-port-inspect-retry/`

**Issue**: GitHub Issue #56 — `feat(sandbox): add bounded retry with backoff in PodmanEngine.Port for transient CLI/WSL failures`

## Problem

`PodmanEngine.Port` runs `<runtime> port <container> <port>` exactly once immediately after
`run -d`. On Windows/WSL hosts the CLI can transiently fail with `exit status 0xffffffff` or a
proxy/relay error, and on every host the port publication may briefly be unready and return empty
stdout. A single-shot query turns those races into node-start failures and rolls back a healthy
container.

## Scope

In scope:

- `internal/sandbox/runtime/podman.go`: bounded exponential retry inside `PodmanEngine.Port`.
- An injectable sleep hook on `PodmanEngineOptions` for deterministic Tier 1 tests.
- Tier 1 tests in `internal/sandbox/runtime/` for transient recovery, deterministic failures,
  retry exhaustion, and context cancellation during backoff.

Out of scope:

- Other container-engine methods, HCL schema, Actor topology, web UI, and all suspended Stage 7
  Track A IM types (`082`–`093`).

## Requirements

- **FR-1** `Port` MUST retry a failed port query up to 4 total attempts (3 retries) with exponential
  backoff starting at 200 ms and capped at 2 s.
- **FR-2** Retryable failures are transient CLI/WSL failures such as `exit status 0xffffffff`,
  WSL proxy/relay errors, and a successful command returning empty/unready port output.
- **FR-3** Deterministic failures (`no such container`, `container not found`, `invalid container
  port`) MUST fail on the first attempt with zero retries.
- **FR-4** `Port` MUST return `ctx.Err()` immediately when the context is canceled or its deadline
  expires, including while waiting for a retry backoff.
- **FR-5** When every attempt fails, the returned error MUST identify the container/port, state the
  attempt count, and wrap the last underlying failure.
- **FR-6** Tests MUST inject a sleep function so no Tier 1 test performs a real backoff sleep.

## Success Criteria

- A transient `exit status 0xffffffff` or empty stdout on the first one or two attempts recovers
  and returns the parsed `127.0.0.1:<port>` on a later attempt with recorded 200 ms/400 ms delays.
- A `no such container` response produces exactly one CLI call and no sleep.
- Four consecutive transient failures produce exactly four CLI calls and an error wrapping the
  final failure.
- Canceling during the first backoff aborts after one CLI call and returns `context.Canceled`.
- `go run ./scripts/check-go-quality.go` passes.
