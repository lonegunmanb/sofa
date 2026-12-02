# Internal Protocol Contract

## Constants

```go
const (
    DefaultStepRPCTimeout    = 30 * time.Second
    DefaultRelayWakeDelay    = 10 * time.Millisecond
    DefaultOutboxRetryPeriod = 5 * time.Second
)
```

## Domain Types

The package publishes the boundary, verdict, outbox state/directive, merge state/event/transition, and table key types from `handoff.go` and `table.go`.

## Default and Custom Tables

```go
func DefaultTables() Tables
func ValidateAllTables() error
func ValidateTables(tables Tables) error
```

- `DefaultTables` MUST return a copied table set: callers cannot mutate package-global maps through the returned value.
- `ValidateTables` MUST accept the supplied maps without mutating them.
- `ValidateAllTables` MUST validate the package defaults.

## Lookup Entry Points

```go
func LookupOutboxTransition(
    boundary HandoffBoundary,
    curState OutboxState,
    verdict AckVerdict,
) OutboxDirective

func LookupMergeTransition(
    curState MergeTrackState,
    event MergeEvent,
    sameEpoch bool,
) MergeTransition
```

- Lookups MUST be direct table reads. They MUST NOT contain event/state/epoch switching or fallback transition logic.
- A missing key yields the zero value; `ValidateTables` prevents missing keys from reaching production defaults.

## Time Primitives

```go
func NewStepContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc)
func NextBackoff(attempt int, initial, max time.Duration) time.Duration
```

- `NewStepContext` MUST return a context based on `context.Background()`, defaulting non-positive timeouts to `DefaultStepRPCTimeout`.
- The parent's deadline and cancellation MUST NOT cancel the returned context.
- Backoff zero and negative attempts return the initial delay, clamped to the maximum.
- Positive attempts double the prior delay until the maximum.
- Non-positive initial or maximum delays return zero.

## Validator Errors

Validation errors MUST be non-nil and identify the failed invariant category sufficiently to distinguish:

1. incomplete coverage or invalid state value;
2. retryable acknowledgement clearing/lease/timer violation;
3. duplicate/stale acknowledgement non-clearing violation;
4. more than one same-epoch rework increment on any reachable path;
5. terminal late-response rollback or side effect.

## Mandatory Test Contract

The implementation MUST provide these tests in `internal/protocol/handoff_test.go`:

- `TestValidateAllTables`
- `TestMergeProtocol_ReplayProductionContextCanceledScenario`
- `TestMergeProtocol_LateEnqueueResponseNeverOverwritesReworkOrMerged`
- `TestMergeProtocol_DuplicateReworkIncrementsCounterExactlyOnce`
- `TestStepContext_DecoupledFromCallerDeadline`

Backoff behavior MUST also be covered by a focused deterministic test.
