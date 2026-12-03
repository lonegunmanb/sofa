# Contract — trap poll state machine (RunActor)

Owner: `internal/actor/run/{after_chain.go,run_actor.go}`.

## Arming

`suspendOnTrapStepLocked(hostCanon, rec, step, caller, predecessors)` for
`rec.TrapType ∈ {probe, github_pr}`:

1. `cfg, err := applyeval.EvalPollTrapConfig(stepCtx, applyeval.PollTrapEvalInput{...})` — pure
   HCL/cty evaluation, no I/O, executed under the lock.
2. `rec.PollInterval = runtime.PollInterval(cfg)`; fall back to
   `runtime.DefaultTrapPollInterval` when non-positive (log and continue).
3. `rec.ArmedAt = now` on first arm (preserved on re-arm).
4. `rec.ExpectedHeadSHA = callerForHost(...).CommitSHA` (empty when the caller has no commit).
5. `rec.Status = node.StatusArmed`; `rec.TrapType = "probe"|"github_pr"`;
   `rec.PollReminderName = "trap-poll-" + hash16(hostCanon) + "-" + stepIndex`.
6. If `runtime.PollExpired(rec.ArmedAt, now, cfg.Timeout)` is already true → return the
   timeout failure actions from `trapPollTimeoutLocked` (no poll).
7. Otherwise emit exactly one `trapPollAction` for `t=0` with reason `"armed"`, and set
   `rec.PollInFlight = true`, `rec.PollStartedAt = now`.

## Reminder

Name: `"trap-poll-" + hex(sha256(hostCanon))[:16] + "-" + strconv.Itoa(stepIndex)`
(deterministic per host/step; epoch is not part of the name so a rework does not orphan a
reminder).

Registration: `EnsurePeriodicStepReminder(ctx, actorType, actorID, rec.PollReminderName,
dueTime, period)` where `period = rec.PollInterval` and `dueTime = rec.PollInterval` (first
fire one interval after the `t=0` poll). The Dapr impl clamps a negative `dueTime` to `0` and
sets `Period: period.String()`.

`st.TrapPollReminders[hostCanon]` records the **confirmed** registration (canonical address →
due time): the marker is written only after `EnsurePeriodicStepReminder` returned without an
error, so a crash between "intent" and "registered" cannot suppress a later ensure. Any
`EnsurePeriodicStepReminder` error deletes the marker and leaves the step needing a re-ensure.
Registration is skipped only when the marker matches **and** the reminder is observed as
registered; a persisted intent is never treated as proof of a live reminder.

## Fire handling (`ReminderCall`)

`isTrapPollReminderName(name)` (prefix `trap-poll-`) is accepted alongside the reconcile and
trap-timer names.

Order of checks on a poll reminder fire:

1. Run in `SUCCEEDED`/`FAILED`/`CANCELLED`, or the step is not `ARMED`/`WAITING_HUMAN` →
   **unregister the poll reminder and return** (never leave an infinite reminder).
2. Early/duplicate fire: `now.Sub(rec.PollLastAt) < rec.PollInterval` → skip the poll but keep
   (re-register) the reminder.
3. Stale in-flight: `rec.PollInFlight && now.Sub(rec.PollStartedAt) > timeout + grace` → clear
   `PollInFlight`, poll again (at most once per tick).
4. Timeout: `runtime.PollExpired(rec.ArmedAt, now, timeout)` → `trapPollTimeoutLocked`.
5. Otherwise emit one `trapPollAction` and continue the reconcile loop; the in-flight token
   prevents the loop's second iteration from double-dispatching.

## Fencing on apply

`applyTrapPollResultLocked(ctx, st, rec, resp)` drops the result unless **all** hold:

- `resp.Accepted`
- `resp.Epoch == rec.CurrentEpoch`
- `resp.ProcessID == a.opts.ProcessID` and `resp.ProcessID != ""` (the dispatch stamps
  `req.ProcessID = proc.AppID`, so the daemon's ownership check and this fence agree)
- `resp.RunID == st.RunID`
- `resp.HostNodeAddr == rec.CanonicalAddress` and `resp.HostNodeAddr != ""`
- `resp.StepIndex == rec.Index`
- `resp.ExpectedHeadSHA == rec.ExpectedHeadSHA`
- `rec.Status == node.StatusArmed`
- `rec.PollInFlight` — an outstanding dispatch token exists
- the run is in an eligible (non-terminal, non-paused) state
- the armed step's deadline has not already expired

A dropped result is a no-op that at most records `LastObserved`. Eventually-consistent Dapr
invocations may deliver a reply after `DeleteRun`, `PauseRun`, a timeout, or a rework reset; the
fences above are what make such a late reply harmless, and each one has a rejection test that
mutates exactly that field.

## Transitions

| State | Effect |
|-------|--------|
| `WAITING` | `rec.LastObserved = resp.LastObserved` (fallback `resp.Summary`); `rec.PollLastAt = now`; `rec.PollInFlight = false`; status stays `ARMED`; `st.Status` stays `RUNNING`; ensure periodic reminder. **No slots, no containers, no node/worker/merge controller calls, no `processSlotSum` change.** |
| `PASS` | `rec.Status = node.StatusSucceeded`; `rec.Output = decode(resp.Output)`; persist `rec.UpdatedURL/UpdatedBranch/UpdatedSHA`; `rec.PollInFlight = false`; unregister poll reminder; delete `st.TrapPollReminders[hostCanon]`. Chain advances on the following pass; the final step triggers `applyFinalAfterStepOutcome`. |
| `REWORK` | `routeTrapReworkLocked(st, rec, callerCanon, resp.ReworkName, reason, true)`; `rec.LastObserved = resp.LastObserved`; the reminder unregister action is **merged into the returned effects**, so the armed step's reminder is gone before the next callback (never deferred to a later tick). When `rec.ExpectedHeadSHA != ""` and `== rec.LastReworkSHA`, ignore (no second `AdvanceForRework`, no extra budget decrement) and record a notice in `LastObserved`. |
| `PR_CLOSED` | See `pr-closed-decision.md`. |
| timeout | `trapPollTimeoutLocked`: cancel reminder, `rec.Status = node.StatusFailed`, `rec.Outcome = "timeout"`, `rec.ErrorMessage = runtime.PollTimeoutError(rec.Address, timeout, rec.LastObserved).Error()`, node `FAILED`, run `FAILED`, unregister reconcile + poll reminders. |

## Terminal cleanup

`DeleteRun` and every terminal transition (`SUCCEEDED`/`FAILED`/`CANCELLED`) unregister **every**
entry in `st.TrapPollReminders` in addition to the generic reconcile reminder, and clear the map.
This covers parallel hosts, where one host's failure ends the run while other hosts are still
armed, and prevents a deleted or finished run from being woken forever.

## Timeout error wrapping

`trapPollTimeoutLocked` stores the message from
`runtime.PollTimeoutError(rec.Address, timeout, rec.LastObserved)`, which wraps
`runtime.ErrPollTimeout`. Tests assert `errors.Is(err, runtime.ErrPollTimeout)` where the error
is reconstructible, and always assert the message contains the formatted duration and the last
observed status.

## Serial chain preservation (051)

`after[i+1]` never starts while `after[i]` is `ARMED`/`WAITING_HUMAN`. `PASS` is the only path
that unblocks the next step. The existing `hasActiveAfterStep`/`planAfterStepDispatchesLocked`
logic is unchanged.

## Cold start / healing

On activation, for every `ARMED` poll step:

- re-register the periodic reminder from `rec.PollInterval` when
  `st.TrapPollReminders[hostCanon]` is missing **or the reminder is not actually registered**
  (cold start after a crash, or a first `EnsurePeriodicStepReminder` that failed);
- dispatch a poll only when `rec.PollLastAt` is zero (never polled) or
  `now.Sub(rec.PollLastAt) >= rec.PollInterval`;
- when `rec.PollInFlight` is set and stale, clear it before re-polling.

Never poll on every reconcile.