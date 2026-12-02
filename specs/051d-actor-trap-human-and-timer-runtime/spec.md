# Feature Specification — 051d Actor trap runtime: zero-slot `human` / `timer` suspension + `rework` routing

## Purpose

Close the runtime loop of Stage 5 `051`. Slice `051a` froze the flat `trap "<type>" "<name>"` schema, `051b` validated traps at plan time and exported `plan.NodeSpec{Kind: "trap", Config: ...}`, and `051c` made `applyeval` evaluate trap after steps. This slice makes the `RunActor` execute the `human` and `timer` trap kinds inside a host's serial `after` chain **without ever occupying a container or a `sofa-worker` slot**, and routes the operator's `pass_on` / `rework` outcomes, including a persistent `max_reworks` budget.

`probe` and `github_pr` runtime execution is explicitly out of scope (slice 052). The RunActor must surface a deterministic "unsupported until 052" error for those kinds instead of silently succeeding.

## Mandatory reading

- `docs/stage5/051-trap-schema-and-human-timer-traps.md` §3.2 and §4 (binding).
- `.specify/memory/constitution.md` (Principles I–VI).
- `specs/051a-*`, `specs/051b-*`, `specs/051c-*` (merged contracts; semantics must not change).
- `AGENTS.md` §2 (investigate before deciding), §4 (mandatory TDD), §5 (never re-implement `golden`).

## User stories

### US1 — A timer trap suspends the chain at zero cost

As an operator, when a `worker`'s `after` chain reaches `trap "timer" "<name>"`, the host suspends until the declared duration elapses without holding a worker slot, and then continues with the chain (or completes the host when it was the last step).

Acceptance:
- The step is persisted as `ARMED` with `TrapType = "timer"` and `DeadlineAt`.
- A Dapr reminder named deterministically by `run.TrapTimerReminderName(hostCanon, stepIndex)` is registered.
- No `execute_action` call and no slot claim happens for the timer step.
- On reminder fire or on cold-start reconcile with `now >= DeadlineAt`, the step becomes `SUCCEEDED` with the RFC3339 timer output and the chain advances exactly once. Duplicate fires are no-ops.
- Run status stays `RUNNING` while the timer waits; arming does not make the reconciler spin.

### US2 — A human trap suspends the chain on a decision card

As an operator, when the chain reaches `trap "human" "<name>"`, I get a `trap_human` decision card carrying the evaluated prompt, bind SHA, artifacts and options; the host sits in `WAITING_HUMAN` with zero containers, and my answer resumes the chain without re-running the worker.

Acceptance:
- `RaiseTrapDecision` appends a PENDING `DecisionKindTrapHuman` card, sets node status `WAITING_HUMAN`, and does **not** bump the epoch, claim a slot, clear the lease or dispatch the worker.
- `SubmitDecision` for a `trap_human` card requires a known `selected_option`; options declaring `require_feedback = true` reject blank feedback with an error wrapping both `node.ErrInvalidInput` and `node.ErrInvalidDecision`, leaving the card PENDING.
- A valid answer marks the card `ANSWERED` and emits a `TrapAnswer` node event with no epoch bump / `QUEUED_SLOT` / lease clear / worker re-dispatch.

### US3 — `pass_on` advances, `rework` routes, `max_reworks` is persistent

As an operator, choosing a `pass_on` option continues the chain; choosing a `rework` option re-runs either the whole host (`target = "caller"`) or an upstream ancestor (`target = "worker.<upstream>"`) with my feedback as the rework reason; exceeding `max_reworks` fails the host and the Run.

Acceptance:
- `pass_on` marks the step `SUCCEEDED` with the human trap output and advances/promotes.
- `rework` increments the persistent `TrapReworkCounts[canonicalHost|trapAddress|reworkName]` counter; the counter survives rerun/reset/cascade.
- `target = "caller"` clears the chain, clears the NodeActor mirror, and calls `AdvanceForRework` once with the formatted feedback.
- `target = "worker.<upstream>"` reuses the fallback cascade (downstream reset + merge cancellation + ancestor `AdvanceForRework`).
- Count `> max_reworks` marks host and Run `FAILED` with a clear message and never advances.
- An undeclared outcome is rejected deterministically with `ErrInvalidInput` and the step does not advance.

### US4 — Traps are pure declarative resources

Trap plan nodes never own a `nodeStateRecord`, never own a `NodeActor`, never dispatch, and never gate `allDAGNodesSucceeded` directly.

## Functional requirements

- FR-001 `node.StatusArmed` is added; `hasActiveAfterStep` excludes `ARMED` and `WAITING_HUMAN`; `hasIncompleteAfterChain` still reports the chain incomplete.
- FR-002 `hasInFlightExecution` and PAUSING→PAUSED finalisation treat suspended trap steps as zero-slot.
- FR-003 The serial scheduler walks the chain in order and only acts when the first non-`SUCCEEDED` step is `PENDING`; it never skips an earlier suspended step.
- FR-004 `ReminderScheduler` gains additive per-step reminder methods; the reconcile reminder contract is unchanged.
- FR-005 `ReminderCall` routes trap-timer reminder names to the persisted reminder→(host, step) mapping and replays the same deadline check; an early fire re-arms the remainder.
- FR-006 `node.DecisionCard` gains an additive `TrapOptions []TrapOption` field; the existing `Options []string` field is untouched.
- FR-007 Merge hosts (no `NodeActor`) persist trap cards in the RunActor-owned `persistedRunState.TrapDecisions`, are included in `ListDecisions`, and are resolved through `RunActor.SubmitTrapDecision`. No REST route is added in this slice.
- FR-008 All trap state mutations are epoch-fenced and persisted before the actor lock is released.
- FR-009 `probe` / `github_pr` after steps fail deterministically with an "unsupported until 052" error.

## Non-goals

- `trap "probe"` / `trap "github_pr"` runtime execution and polling (052).
- Web UI trap cards, dashboard wiring, removal of legacy approval (053).
- Probe sandbox defaults (051a/052).
- Full REST routes for merge-host trap decisions.

## Success criteria

- All nine mandated tests pass (six RunActor, three NodeActor).
- `gofmt -l .` is empty, `go vet ./...` and `go test ./... -count=1` pass.
- No change to 051a/051b/051c semantics and no `golden` capability re-implemented.
