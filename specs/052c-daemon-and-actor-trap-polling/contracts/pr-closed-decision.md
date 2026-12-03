# Contract — `PR_CLOSED` decision card

Owner: `internal/actor/run` (RunActor-owned card in `persistedRunState.TrapDecisions`).

## Why RunActor-owned

`github_pr_handler.go` (frozen `052b`) returns `PollPRClosed` with
`Details{decision_kind, pr_number, url, reason, options}` and no card, because a poll step may
have no NodeActor to raise onto and the card must survive even if a raise fails.
`ListDecisions` already reads `st.TrapDecisions` (the same store the RunActor-owned merge card
uses), so appending there gives the dashboard the card for free (`053` renders it).

## Card shape

```go
node.TrapDecision{
	ID:        trapPollCardID(hostCanon, rec.Index, rec.CurrentEpoch), // "trap-pr-closed-<hash>-<idx>-<epoch>"
	Kind:      node.DecisionKindTrapPRClosed,   // "trap_pr_closed"
	TrapType:  "github_pr",
	TrapName:  rec.Address,
	Question:  <from resp.Details + rec.LastObserved>,
	Options:   []string{"continue_rework", "abort_run"},
	CommitSHA: rec.CommitSHA,
	RaisedAt:  now,
	Epoch:     rec.CurrentEpoch,
	Status:    pending,
}
```

Question template (deterministic, no secrets):

```
GitHub PR #<pr_number> (<url>) was closed without merge: <reason>.
Last observed status: <rec.LastObserved>.
Choose "continue_rework" to run another rework round (bypasses max_reworks), or
"abort_run" to stop the run.
```

Missing detail keys are omitted rather than rendered as `<nil>`.

Alongside the card:

- `rec.Status = node.StatusWaitingHuman`
- `st.Status = RunStatusWaitingHuman`
- `st.AwaitedStepCanon = hostCanon`
- `st.AwaitedStepIndex = rec.Index`
- `rec.PollInFlight = false`; `rec.LastObserved = resp.LastObserved` (fallback `resp.Summary`)
- poll reminder **paused/unregistered**; `st.TrapPollReminders[hostCanon]` cleared
- no container, no worker slot

The card is visible through `ListDecisions` (asserted in tests).

### Waiting durability

A pending `trap_pr_closed` card keeps the run in `WAITING_HUMAN` across ordinary reconciles.
`hasWaitingHuman` derives the run status from worker node status, so the derivation also counts
a parked RunActor-owned `trap_pr_closed` card (`hasParkedTrapPRClosedCard`). Without that, the
next `Reconcile` would recompute the run as `RUNNING` and the human card would silently lose its
waiting state. Tests reconcile while the card is unanswered and assert the status is preserved.

## Answer branches (`SubmitTrapDecision` → `applyTrapPRClosedAnswerLocked`)

### `continue_rework`

- Clear the chain: `AfterSteps = nil`, `AfterChainResolved = false`,
  `AfterChainArmed = false`, `Result = nil`, `Artifacts = nil`, `CommitSHA = ""`.
- `rec.Status = node.StatusPending`.
- `st.PendingFallbackReason = "GitHub PR #<n> closed without merge; human requested another rework round"`.
- `st.Status = RunStatusRunning`; `st.AwaitedStepCanon = ""`; `st.AwaitedStepIndex = 0`.
- Emit `node.AdvanceForReworkReq{BaseSHA: rec.BaseSHA, BasedSource: rec.BasedSource,
  Reason: <same string>, ExpectedEpoch: rec.CurrentEpoch + 1}` to the caller canonical address.
- **Do not** increment `rec.TrapReworkCounts` — the human override is explicitly unblocked by
  `max_reworks` (explicitly tested with an exhausted budget).
- Card marked answered.

### `abort_run`

- `rec.Status = node.StatusFailed`; `rec.Outcome = "aborted"`;
  `rec.ErrorMessage = "GitHub PR #<n> was closed without merge; run aborted by human"`.
- Node `FAILED`; `st.Status = RunStatusFailed`; clear `st.TrapPollReminders`.
- Unregister poll + reconcile reminders.
- Terminal publication goes through the established effector (`trapAnswerActions.terminalPublish`
  → `publishTerminalRun`), exactly like the timeout and PASS paths, so operator/event/notification
  state is published instead of being skipped.
- Card marked answered. The abort test asserts the publication call and the stopped reconcile
  reminder, not just the three status fields.

### Any other option

Returns `fmt.Errorf("trap PR closed decision: unsupported option %q", answer)`; the card stays
pending and no state mutates.

## Existing human path

`node.DecisionKindTrapHuman` handling stays byte-identical; its tests are untouched and must
remain green.