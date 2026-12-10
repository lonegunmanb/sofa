# Plan: Bounded port-inspect retry (Issue #56)

**Feature Directory**: `specs/feat-issue56-port-inspect-retry/`

## Approach

1. **Red tests** (`internal/sandbox/runtime/podman_port_retry_test.go`): add a scripted runner and a
   recording sleep hook covering transient recovery, empty-output recovery, deterministic failure,
   exhaustion, and cancellation during backoff. Confirm they fail before implementation.
2. **Green implementation** (`internal/sandbox/runtime/podman.go`): add the sleep hook to
   `PodmanEngineOptions`, classify port-query failures as transient or deterministic, and wrap the
   existing query in a bounded 4-attempt exponential-backoff loop.
3. **Refactor/verification**: keep the helper private, run targeted runtime tests, then run
   `go run ./scripts/check-go-quality.go` and write the artifact summary.

## Design Notes

- The classifier is conservative: deterministic stderr patterns win over transient phrases; only
  explicit CLI/WSL transient patterns or an empty successful response are retried.
- `Sleep` has the same `func(context.Context, time.Duration) error` shape used elsewhere in the
  codebase, so tests record delays while production uses a context-aware timer.
- Non-zero exit codes with no `err` are still treated as failures and preserve the existing error
  text shape.

## Constitution Check

- **I. Spec-First Delivery**: this spec/plan/tasks set precedes production changes. PASS.
- **II. Strict TDD**: failing retry tests are added before the implementation. PASS.
- **III. Pure Core & Real-Dependency Boundaries**: the change stays in the existing container CLI
  adapter and is driven by a fake `CommandRunner` plus fake sleeper in Tier 1. PASS.
- **IV. Runtime Enforcement Over Prompt Trust**: retry decisions use process exit status/output,
  not prompts. PASS.
- **V. Parity & Traceability**: all supported CLIs share the same `Port` path. PASS.
- **VI. Research-First & Surgical Sizing**: the current single-shot implementation and existing
  retry conventions were inspected; scope is one method and its tests. PASS.

## Complexity Tracking

No constitutional exceptions are required.
