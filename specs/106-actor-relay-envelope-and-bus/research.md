# Research: Actor Relay Envelope and Lock-Free Relay Bus Foundation

## R1. Why the handler must not be driven by the caller/subscription context

Dapr delivers a topic event on an HTTP/gRPC request whose context is cancelled as soon as the
subscription handler returns or the sidecar connection drops. A wake such as
`RunActor.Reconcile` may cold-start, download/unpack a `.sofaplan`, seed reused nodes, or call
`WorkerDaemon` to start containers — routinely longer than any request timeout. If the wake
invocation inherited the subscription context, the first request's completion (or the client
aborting) would cancel the tail rerun and silently drop work.

Decision: `RelayBus` captures a lifecycle `baseCtx` at construction (cancelled only by
`Shutdown`/`Close`). Each wake attempt derives `context.WithTimeout(baseCtx,
protocol.DefaultStepRPCTimeout /* 30s */)`. The subscription `ctx` is used only to detect that
the handler was invoked; it never becomes the invocation parent.

The same reasoning applies to outbox delivery, but with a tighter bound: target intake
methods are pure state reducers, so `protocol.NewStepContext(context.WithoutCancel(ctx),
protocol.DefaultFastActorRPCTimeout /* 5s */)` is enough. `NewStepContext` already detaches
from its parent by using `context.Background()`; `WithoutCancel` keeps values (tracing) while
removing the deadline/cancel signal.

## R2. Why a 16-worker in-memory pool avoids head-of-line blocking

A single consumer goroutine serializes every test message. A stub that sleeps to emulate a slow
`TryDispatch` would stall unrelated actors, making Tier-1 tests either slow or flaky, and would
mask real head-of-line bugs. A fixed pool of `DefaultInMemoryWorkers = 16` independently
dequeues jobs, so a slow target occupies one worker while the other 15 continue. The pool is a
test/local-run convenience; production uses Dapr's concurrent subscriber model.

## R3. Why a cap-1 channel emulates the Dapr turn lock

Dapr serializes calls per `(actorType, actorID)` and is non-reentrant: a second call for the
same actor waits until the first HTTP callback returns. A buffered channel of capacity 1
reproduces this exactly — the first caller acquires, others block — and a `select` on
`ctx.Done()` reproduces request cancellation while waiting. Re-entrancy from the same goroutine
is not supported (it would self-deadlock, exactly like Dapr), which is the property that makes
residual `A → B → A` synchronous loops fail fast in unit tests.

## R4. Why classification priority puts terminal/stale first

`OnNodeEventResp` returns `accepted=false` together with `error_code=INVALID_DECISION` for
deterministically invalid input. If "not accepted" were classified as retryable, the sender
reminder would re-deliver the same invalid message every 5 seconds forever (poison pill).
Therefore `stale_epoch || ignored_stale || run_status == "DELETED"` and the seven terminal
error codes are checked before `duplicate`/`accepted`/`ok`/`handled`, and they map to
`AckStaleOrDeleted`, whose table row clears the outbox item without a retry timer.

`OnWorkerDeadResp{Handled: false}` for a node no longer running is a *successful* delivery for
`BoundaryRegistryToOwner` — the host acknowledged the notice — so any non-nil `handled`
field is accepted on that boundary only.

## R5. Why the Dapr handler always acknowledges

`pubsub.in-memory` redelivers immediately on `retry=true`; with a 30s target timeout that
becomes a busy loop and duplicates the sender's reminder. The Dapr subscription path therefore
returns `(false, nil)` and lets the sender's 5s outbox reminder re-publish the head item.
In-process dispatchers (`RelayBus.DispatchOutbox`, `InMemoryBus`) surface `retry=true` so local
workers/tests can observe and bound transient retries after `DefaultOutboxRetryPeriod`.

## R6. Why a busy period is capped at two attempts

The contract (mirroring the `golden`/Dapr wake semantics the design doc borrows) guarantees
*coalescing*, not unbounded queuing: a burst of N wakes for one key collapses into at most one
extra attempt. A bare boolean `rerun` flag cannot express that — a wake that lands during the
rerun re-sets the same flag on the same still-owned slot, so a continuous wake stream keeps one
slot alive forever and the "1–2 runs per burst" guarantee silently becomes "unbounded runs on
one slot". Counting attempts on the slot (`wakeState.runs`) makes the budget explicit. When the
budget is spent, settlement performs a *handoff* rather than `continue`: inside one `b.mu`
critical section it deletes the old slot (identity-guarded, so a newer cycle is never erased)
and installs a fresh `wakeState{running: true}`. The pending wake then becomes attempt 1 of a new
single-flight cycle, so the guarantee becomes per busy period and no wake is dropped at the
handoff. The alternative (dropping the third wake) would violate the "no lost wake" property;
the alternative of unbounded looping violates the contract.

## R7. Why local queue admission is detached and bounded

`DaprRelayBus.publish` already uses `context.WithoutCancel` plus a 2s deadline, because a hot
sender turn must not lose its handoff when its own ctx is being torn down. `InMemoryBus`
originally passed the caller ctx to `enqueue`, which broke that in three ways: a pre-cancelled
caller aborted before the handoff was even attempted; a background ctx gave a full queue no
deadline at all; and `enqueue` held `sendMu.RLock` across the blocking send, so `Close` could
never take the write lock to close the stop channel — a saturated bus could not be shut down.
Dropping `sendMu` and selecting on `{queue <- job, <-stop, <-admissionCtx.Done()}` fixes all
three; `Close` sets `closed` and closes `stop` exactly once, which unblocks every blocked
admission, and the queue channel is never closed so a racing send cannot panic.

## R8. Existing capabilities reused (not re-implemented)

- `protocol.NewStepContext` for caller-detached deadlines.
- `protocol.LookupOutboxTransition` for settlement decisions — the relay never hard-codes
  "clear on accepted".
- `protocol.DefaultStepRPCTimeout` (30s), `DefaultOutboxRetryPeriod` (5s).
- Dapr `common.TopicEvent.Struct` for payload decoding; no bespoke CloudEvent parsing.
