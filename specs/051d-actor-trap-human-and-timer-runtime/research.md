# Research — 051d Actor trap runtime

## R1 — Where does the trap state machine live?

**Decision:** inside `planAfterStepDispatchesLocked` in `internal/actor/run/after_chain.go`, driven by `RunActor.Reconcile`.

**Rationale:** 051c already resolves trap references into `AfterStepRecord{Kind: "trap"}` and evaluates their config via `applyeval.EvalAfterStepConfig`. The existing planner is the only place that serialises chain progress, and it already runs on every wake (node event, reminder, cold start). Adding a second scheduler would duplicate the strict-serial invariant.

**Rejected:** a `TrapActor` per step — violates the zero-slot requirement and adds Dapr state for a declarative resource.

## R2 — Zero-slot suspension and reconcile wake

**Decision:** suspended steps are `ARMED` (timer) or `WAITING_HUMAN` (human). Neither counts as an active step. Arming/raising sets a new `persist` flag on the reconcile plan result instead of `mutated`, so the state is saved but the reconcile loop does not spin.

**Rationale:** the `Reconcile` loop only repeats while the Run is `RUNNING` and `mutated` is set. Using `mutated` for "merely armed" would busy-loop. Using a separate save condition keeps durability.

## R3 — Serial scheduler ordering bug

**Decision:** replace "first PENDING step" with "first non-SUCCEEDED step must be PENDING". Stop otherwise.

**Rationale:** the old scan would skip an earlier `ARMED`/`WAITING_HUMAN` step and dispatch a later action, breaking the serial contract.

## R4 — Timer completion

**Decision:** completion is evaluated inside the same ordered walk: if an `ARMED` step has `DeadlineAt <= clock()`, mark it `SUCCEEDED`, write the RFC3339 output, queue reminder unregistration, set `mutated`, and continue. `ReminderCall` maps the reminder name to (host, step) through `persistedRunState.TrapTimerReminders` and simply triggers `Reconcile`; an early fire re-registers the remaining duration.

**Rationale:** one code path for reminder fire and cold-start recovery guarantees idempotency; the persisted deadline is the single source of truth. The reminder name is deterministic (`trap-timer-<sha16>-<index>`) and safe for the Dapr reminder charset.

## R5 — Human card ownership

**Decision:** worker hosts raise the card through `NodeController.RaiseTrapDecision`; merge hosts persist it in `persistedRunState.TrapDecisions`. Both mirror the chain step as `WAITING_HUMAN`.

**Rationale:** only `worker` hosts have a `NodeActor`. The RunActor remains the authoritative resolver, so both paths funnel into the same `onTrapAnswer` logic. `ListDecisions` concatenates both sources.

## R6 — `pass_on` and `rework` routing

**Decision:** `TrapAnswer` is handled before the status dedup switch. `pass_on` marks the step `SUCCEEDED` and advances (or calls `applyFinalAfterStepOutcome`). `rework`:
- increments `TrapReworkCounts[canon|trapAddr|reworkName]` (persistent, never cleared by resets),
- fails host + Run when the count exceeds `max_reworks`,
- `target = caller|""` clears `AfterSteps`, `AfterChainResolved`, `AfterChainArmed`, the NodeActor mirror, then calls `AdvanceForRework`,
- `target = worker.<upstream>` reuses the exact `StatusFallbackTriggered` cascade: `collectDownstreamNodes`, merge cancellation, `reset*RecordForCascade`, `clearFallbackCascadeActions`, `completeFallbackAdvance`, with the guard persisted in `FallbackAdvancing` so a failed RPC is retried by `collectFallbackAdvanceActions`.

**Rationale:** the fallback cascade is already audited, epoch-fenced and retryable; duplicating it would diverge. `FallbackName` is set to `trap:<reworkName>` so audits stay distinguishable.

## R7 — Feedback validation

**Decision:** `NodeActor.SubmitDecision` validates `trap_human` cards. An option with `require_feedback = true` and blank trimmed `AnswerText` returns an error wrapping both `node.ErrInvalidInput` and `node.ErrInvalidDecision` with "required" in the message. `handleRespondDecision` gains an explicit `errors.Is(..., ErrInvalidInput)` → 400 branch so the mapping does not depend on message text.

**Rationale:** the mandated test asserts both sentinels; the existing handler maps by message substrings, which is brittle.

## R8 — `probe` / `github_pr`

**Decision:** the ordered walk returns a deterministic `unsupported until 052` error for these kinds.

**Rationale:** silent success would corrupt the chain contract; slice 052 owns their execution.
