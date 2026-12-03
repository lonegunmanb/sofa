# Feature Specification — 052c Daemon `PollTrap` + RunActor trap polling

## Purpose

Wire the already-merged, frozen `internal/trap/runtime` poll engine (`052a` `poller.go`,
`052b` `probe_handler.go` + `github_pr_handler.go`) into the two runtime owners of Stage 5
`052`:

1. **`WorkerDaemon.PollTrap`** — a short-lived Dapr service endpoint (`poll_trap`) that runs
   exactly **one** poll attempt per call (one probe tool run, or one GitHub REST read) and
   returns the deterministic poll outcome. It never fabricates a `WAITING` and never persists
   run state.
2. **`RunActor` after-chain polling** — immediate `t=0` poll on entering a `trap "probe"` /
   `trap "github_pr"` step, a periodic Dapr reminder (default
   `runtime.DefaultTrapPollInterval == 1m`, overridable by `poll_interval`) while `WAITING`,
   outer-timeout enforcement, `PASS` upstream advance, `REWORK` via the `051` routing with a
   stale-`head_sha` guard, and `PR_CLOSED` → `DecisionKindTrapPRClosed` human card with
   `continue_rework` / `abort_run`.

This is the final slice of Stage 5 `052`; `052a` and `052b` are already on `main`.

## Scope boundary (hard)

In scope:

- ADDITIVE one exported helper `applyeval.EvalPollTrapConfig` (+ tests) in
  `internal/applyeval/after.go`.
- ADDITIVE wire types, route `poll_trap`, `WorkerDaemon.PollTrap`, a probe runner adapter and
  `githubPRPollOptions` in `internal/worker/daemon/daemon.go` (+ tests).
- ADDITIVE `AfterStepRecord` poll fields, `persistedRunState.TrapPollReminders`,
  `ReminderScheduler.EnsurePeriodicStepReminder`, `WorkerActionDispatcher.PollTrap` (interface
  + Dapr impl) in `internal/actor/run/types.go`.
- ADDITIVE exactly one constant `node.DecisionKindTrapPRClosed` in
  `internal/actor/node/types.go`.
- `internal/actor/run/after_chain.go`: schedule the `t=0` poll, periodic reminder, poll
  dispatch/apply helpers and the shared timeout helper.
- `internal/actor/run/run_actor.go`: accept poll reminders, poll outcomes
  (`WAITING`/`PASS`/`REWORK`/`PR_CLOSED`), extract the `051` rework routing into a reusable
  locked helper, and branch `SubmitTrapDecision` on `DecisionKindTrapPRClosed`.
- `specs/052c-daemon-and-actor-trap-polling/`.

Out of scope — MUST NOT be edited:

- `internal/trap/runtime/**` (frozen `052a`/`052b` contract), `internal/trap/spec/**`.
- `docs/stage5/052-trap-polling-probe-and-github-pr.md`.
- Any `internal/actor/node/**` change beyond the single added constant; no NodeActor
  behavior change and no `RaiseTrapDecisionReq` change.
- REST routes, CLI commands, `web/**` (`053` owns UI and legacy `human_approval` removal).
- New Go module dependencies; any re-implementation of `golden` capability.

## User stories

### US1 — One-poll-per-call daemon endpoint

As the RunActor, I want a `poll_trap` Dapr endpoint that performs exactly one probe run or one
GitHub read and returns the outcome, so the actor can poll deterministically without the
daemon owning timers.

- **Given** a dev-mode host probe tool printing `{"status":"pending"}`, **when** `PollTrap`
  runs, **then** it returns `WAITING` with a `Summary` and invokes the tool exactly once.
- **Given** the same tool printing `{"status":"ready","summary":"ok","payload":{...}}`,
  **when** `PollTrap` runs, **then** it returns `PASS` with a decodable typed `Output`.
- **Given** a valid request, **when** `PollTrap` returns, **then** the daemon holds zero
  worker slots and zero `activeTask` entries.

### US2 — Daemon validation and security

As an operator, I want the daemon to reject malformed/foreign/unsafe poll requests before any
tool or network I/O.

- **Given** a blank `run_id`, **when** `PollTrap` runs, **then** it errors deterministically.
- **Given** a `process_id` that differs from the active process, **when** `PollTrap` runs,
  **then** it returns the same ownership error wording as `ExecuteAction`.
- **Given** `trap_type = "timer"`, **when** `PollTrap` runs, **then** it errors with
  `unsupported trap type "timer" for poll_trap`.
- **Given** `DevMode: false` and `Sandbox.Runtime == host`, **when** `PollTrap` runs, **then**
  it errors mentioning single-node `sofa server --dev` mode and never executes the tool.
- **Given** any error or response, **when** it is serialized, **then** no env value or token
  value appears.

### US3 — Immediate `t=0` poll and periodic reminder

As the RunActor, I want the first poll to fire immediately on entering the trap step and a
periodic reminder to drive later polls, so latency is low and no container/slot is held
between ticks.

- **Given** `worker.w1` with `after = [trap.probe.ready]`, **when** the host completes, **then**
  exactly one `PollTrap` is dispatched with `PollIntervalNanos == int64(time.Minute)`,
  `Epoch`/`ExpectedHeadSHA` filled and `processSlotSum == 0`.
- **Given** the `t=0` poll returns `WAITING`, **when** the actor applies it, **then** a periodic
  reminder is registered with `period == 1m` and the step stays `ARMED`.
- **Given** the interval has not elapsed, **when** the reconciler runs again, **then** no extra
  poll is dispatched.

### US4 — `PASS` advances the chain

As the runtime, when a poll passes I want the step to succeed and the serial chain to advance.

- **Given** a second poll (clock advanced, reminder fired) returns `PASS`, **when** the actor
  applies it, **then** the step is `SUCCEEDED` with its output, the next after step dispatches
  once, the poll reminder is unregistered and no slot is held.

### US5 — Timeout fails the step, node and run

As an operator, I want a polling trap to fail deterministically when its outer timeout
elapses, carrying the last observed status.

- **Given** repeated `WAITING` and the clock advanced past `timeout`, **when** the actor
  reconciles, **then** the step, node and run are `FAILED`, the message contains the timeout
  duration and the last observed status, the poll reminder is unregistered and no further
  `PollTrap` is dispatched.

### US6 — `REWORK` routes once with a stale-SHA guard

As the runtime, when a poll observes a rework outcome I want the existing `051` rework routing
applied exactly once, even across duplicate poll results.

- **Given** `REWORK`, **when** the actor applies it, **then** exactly one `AdvanceForRework`
  is emitted on the caller with `ExpectedEpoch`, and the rework budget is consumed once.
- **Given** the same response and `ExpectedHeadSHA` is replayed, **when** the actor applies
  it, **then** there is no second advance and no extra budget decrement.

### US7 — `github_pr` merged publishes the merge commit upstream

As an operator, when the PR merges I want downstream nodes to build on the merge commit.

- **Given** `PASS` merged with `UpdatedSHA = merge_commit_sha`, `UpdatedBranch = base.ref`,
  **when** the after chain finishes, **then** the host `(WorkBranch, CommitSHA) == (base,
  merge_commit_sha)` and downstream `upstream` inputs reference it.

### US8 — `PR_CLOSED` human intervention

As an operator, when a PR is closed without merge I want a RunActor-owned card letting a human
continue reworking (bypassing `max_reworks`) or abort the run.

- **Given** `PR_CLOSED`, **when** the actor applies it, **then** `ListDecisions` exposes a card
  with `Kind == node.DecisionKindTrapPRClosed`, options `[continue_rework, abort_run]`, the
  step and run are `WAITING_HUMAN`, the poll reminder is unregistered and `processSlotSum == 0`.
- **Given** an exhausted `max_reworks`, **when** the human answers `continue_rework`, **then**
  `AdvanceForRework` is emitted on the caller with `ExpectedEpoch`, the chain is cleared,
  `TrapReworkCounts` is unchanged and the run is `RUNNING`.
- **Given** the human answers `abort_run`, **when** the actor applies it, **then** step, node
  and run are `FAILED` with the human-abort message, the card is answered and reminders are
  unregistered.

## Observable behavior table

| Armed state | Poll result | Step | Run | Chain effect |
|-------------|-------------|------|-----|--------------|
| `ARMED` | `WAITING` | `ARMED` | `RUNNING` | keep polling; persist `LastObserved`/`PollLastAt` |
| `ARMED` | `PASS` | `SUCCEEDED` | `RUNNING` | next `after[i+1]` starts on the following pass |
| `ARMED` | `REWORK` | `PENDING` (chain cleared) | `RUNNING` | one `AdvanceForRework` on the caller; budget +1 |
| `ARMED` | `PR_CLOSED` | `WAITING_HUMAN` | `WAITING_HUMAN` | RunActor card; polling paused |
| `ARMED` | timeout elapsed | `FAILED` | `FAILED` | `runtime.PollTimeoutError` message |

## Functional requirements

- **FR-001** `applyeval.EvalPollTrapConfig` evaluates `input_expr`, `source_expr`,
  `pr_number_expr` against the after-step-local context and copies the static plan fields by
  their authoritative export keys.
- **FR-002** `evalTrapStep` output for non-human traps stays byte-identical; regression test
  guards `{address,kind,type,name}`.
- **FR-003** The daemon registers route `poll_trap` and validates in order: `run_id` →
  `process_id` ownership → `address`/`trap_name` → `trap_type` ∈ {`probe`,`github_pr`} →
  type-specific fields → host-sandbox dev-mode gate (probe only).
- **FR-004** The daemon builds `trapspec.TrapConfig` **only** from the request, never from HCL.
- **FR-005** The daemon calls `runtime.NewDispatcher(runtime.NewProbeHandler(...),
  runtime.NewGitHubPRHandler(...)).Poll(...)` once per call and never allocates a worker slot.
- **FR-006** The daemon returns `(PollTrapResponse{}, err)` on any validation or poll failure
  so the actor treats it as retryable transport and never sees a fabricated `WAITING`.
- **FR-007** `AfterStepRecord` gains `ArmedAt`, `PollInterval`, `PollLastAt`, `PollInFlight`,
  `PollStartedAt`, `PollReminderName`, `ExpectedHeadSHA`, `LastObserved`, `LastReworkSHA`
  (all JSON-tagged, backward compatible).
- **FR-008** `persistedRunState.TrapPollReminders` maps the step canonical address to its due
  time, initialized lazily so older state decodes.
- **FR-009** `ReminderScheduler` gains `EnsurePeriodicStepReminder`; `EnsureStepReminder`
  remains untouched.
- **FR-010** `WorkerActionDispatcher` gains `PollTrap`, implemented by the Dapr dispatcher on
  route `poll_trap`.
- **FR-011** Entering a `probe`/`github_pr` trap step computes the interval via
  `runtime.PollInterval`, arms the step (`StatusArmed`, `ArmedAt`, `ExpectedHeadSHA`), emits
  exactly one `trapPollAction` for `t=0`, and sets `PollInFlight`.
- **FR-012** If `runtime.PollExpired` is already true at arm time, the actor fails the step
  through the shared timeout helper instead of polling.
- **FR-013** Poll results are applied only when epoch, process/run/host, step index,
  `ExpectedHeadSHA` and the in-flight token all match; otherwise the result is a no-op that
  only records `LastObserved`.
- **FR-014** `WAITING` persists `LastObserved`/`PollLastAt`, clears `PollInFlight`, keeps
  `ARMED`, ensures the periodic reminder, and never touches slots/containers/reconcile
  controllers.
- **FR-015** `PASS` sets the step `SUCCEEDED` with `decode(resp.Output)`, persists
  `UpdatedURL/Branch/SHA`, clears in-flight, unregisters the poll reminder and lets the normal
  chain progression run.
- **FR-016** `REWORK` reuses the extracted `051` routing helper with `countTowardBudget: true`,
  unregisters the poll reminder and, when `ExpectedHeadSHA == LastReworkSHA`, ignores the
  rework while recording a notice in `LastObserved`.
- **FR-017** `PR_CLOSED` raises a RunActor-owned `DecisionKindTrapPRClosed` card, parks the
  step/run `WAITING_HUMAN`, unregisters (pauses) the poll reminder and holds no slot.
- **FR-018** `SubmitTrapDecision` branches on `DecisionKindTrapPRClosed`; `continue_rework`
  bypasses `max_reworks`, `abort_run` fails the run cleanly, any other option errors and leaves
  the card pending.
- **FR-019** `ReminderCall` accepts poll reminders; on a terminal run or a step no longer
  `ARMED`/`WAITING_HUMAN` it unregisters the poll reminder and returns without polling.
- **FR-020** A poll reminder fire obeys `poll_interval` (skip when not due), heals a stale
  `PollInFlight` at most once per tick, then enforces the timeout before emitting a poll.
- **FR-021** Cold start re-registers the periodic reminder for `ARMED` poll steps and polls
  only when `PollLastAt` is zero or due.
- **FR-022** `ReconcileResp`/`GetRunState` expose the new fields through the existing
  `mirrorAfterSteps`/`NodeRunSummary` path including `LastObserved` and `PollInterval`.
- **FR-023** The `051` rework budget, caller-chain reset and `pass_on` semantics are unchanged;
  the body is extracted, not rewritten.

## Non-goals

- Any UI, REST or CLI surface (`053`).
- Legacy `human_approval` removal.
- New HCL attributes; the frozen schema already defines `poll_interval`, `pr_number`, etc.
- Re-implementing poll semantics owned by `052a`/`052b`.

## Measurable success criteria

- **SC1** `TestEvalPollTrapConfig*` pass in `internal/applyeval`.
- **SC2** `TestWorkerDaemon_PollTrap*` pass in `internal/worker/daemon`.
- **SC3** `TestRunActorTrapProbe*`, `TestRunActorTrapGitHubPR*`,
  `TestRunActorTrapPRClosed*` and `TestRunActorTrapPollColdStart*` pass in
  `internal/actor/run`.
- **SC4** All existing `051` timer/human trap tests stay green.
- **SC5** `gofmt -l .` prints nothing and `go vet ./...` exits 0.
- **SC6** `go test ./internal/applyeval/... ./internal/worker/daemon/... ./internal/actor/run/... ./internal/actor/node/... -count=1`
  passes.
- **SC7** `go test ./... -count=1` passes.
- **SC8** A scope audit shows no change to `internal/trap/runtime/**`, `internal/trap/spec/**`,
  `docs/stage5/052-*.md`, `web/**`, or `internal/actor/node/**` beyond the one constant.