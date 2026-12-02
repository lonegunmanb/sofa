# Research: Worker Delivery Acknowledgement and Lease Protection

## Decision 1: One helper owns retry classification and protocol lookup

**Decision**: Add `deliverWithAckRetry(generation uint64, deliverFn func(stepCtx context.Context) error) bool` to `WorkerDaemon`, and call it from both `runNodeTask` and `runMergeTask`.

**Rationale**: The node and merge paths currently duplicate the same five-second fire-and-forget defect. A single helper makes the verdict mapping and lease permission identical and leaves reporter-specific payload construction at each caller.

**Alternatives considered**:

- Duplicate retry loops in both task methods: rejected because future protocol changes could diverge between node and merge delivery.
- Push retry into each reporter implementation: rejected because lease ownership and daemon generation are worker-daemon concerns.

## Decision 2: Reuse protocol timing and transition primitives unchanged

**Decision**: Use `protocol.DefaultStepRPCTimeout` through `protocol.NewStepContext`, derive the default 500ms initial delay and 5s ceiling from `protocol.DefaultOutboxRetryPeriod`, and call `protocol.NextBackoff` plus `protocol.LookupOutboxTransition`.

**Rationale**: Slice 01 is the frozen source of truth. The existing daemon has no competing timing constants, and deriving from protocol avoids a second public protocol edit in this slice.

**Alternatives considered**:

- Add new constants to `internal/protocol`: rejected by the slice's exclusive file scope.
- Hard-code independent retry policy without the table: rejected by the unified handoff contract.

## Decision 3: Add normalized test timing overrides to existing `Options`

**Decision**: Add `OutcomeReportTimeout`, `OutcomeRetryInitialBackoff`, and `OutcomeRetryMaxBackoff` to `Options`; normalize non-positive values to protocol defaults in `New`.

**Rationale**: The tests must exercise multiple retries in milliseconds while production uses the frozen 30s and 500ms-to-5s defaults. The repository's worker option type is `Options`, which is the blueprint's daemon options boundary.

**Alternatives considered**:

- Sleep for real production delays in tests: rejected because it would make unit tests slow and flaky.
- Package-level mutable test globals: rejected because it creates parallel-test races.

## Decision 4: Explicit stop context plus generation-change wake channel

**Decision**: Give `WorkerDaemon` a daemon-owned cancelable stop context and a generation-change channel closed whenever generation advances. Delivery retry selects on both the timer and these signals and rechecks generation before every attempt.

**Rationale**: `protocol.NewStepContext` intentionally ignores its parent context, so the daemon needs explicit signals for graceful shutdown and generation fencing. A channel provides immediate wake-up instead of polling.

**Alternatives considered**:

- Reuse task context: rejected because step contexts intentionally ignore caller deadlines/cancellation and task cancellation also models abort, which still needs to report an aborted result.
- Poll generation every interval: rejected because the safety contract requires immediate fencing response.

## Decision 5: Caller releases the slot only after a settling acknowledgement

**Decision**: The helper returns true only for a directive that clears the outbox and releases the worker lease. Both callers invoke the existing best-effort release only on true and while the generation remains current. Fencing and shutdown return false and do not call release.

**Rationale**: This preserves the existing generation-safety contract and avoids a stale worker touching a lease already owned by control-plane recovery. The live task remains registered through the defer chain until delivery settles or safety exit completes.

**Alternatives considered**:

- Release before waiting for acknowledgement: rejected because it reopens the original capacity-loss bug.
- Release on generation fencing: rejected because the old worker no longer owns lease lifecycle.

## Investigated Source

- `internal/worker/daemon/daemon.go`: `runNodeTask`, `runMergeTask`, `Stop`, `selfFenceAndRotate`, `releaseSlotBestEffort`, live-task tracking, and task cleanup defers.
- `internal/worker/daemon/daemon_test.go`: existing fake service, registry, reporters, executors, and handler invocation helpers.
- `internal/protocol/handoff.go`, `table.go`, and `step_ctx.go`: canonical timing constants, verdicts, transition lookup, and backoff.
