# Research — Slice 052c: Daemon `PollTrap` + RunActor trap polling

All decisions below are grounded in the merged tree at the `052b` head
(`e55e824 feat(052b): merge trap github_pr polling handler and CI aggregation`).

## R1 — Call `internal/trap/runtime` as-is; never reimplement it

`internal/trap/runtime/poller.go` already owns the whole deterministic tick contract:

- `DefaultTrapPollInterval` aliases `trapspec.DefaultPollInterval` (line 21-23).
- `PollState` constants `WAITING/PASS/REWORK/PR_CLOSED` (lines 26-41).
- `PollRequest{Address,TrapType,TrapName,Config,Caller,ArmedAt,Now,LookupEnv}` (lines 43-65).
- `PollOutcome{State,Output,Summary,ReworkName,ReworkOn,LastObserved,Details,UpdatedURL,UpdatedBranch,UpdatedSHA}` (lines 68-96).
- `NewDispatcher(handlers ...PollHandler)` + `(*Dispatcher).Poll` routing by trap type (lines 120-195).
- `PollInterval(cfg)` normalization (lines 213-219), `PollExpired(armedAt,now,timeout)` (lines 230-235) and
  `PollTimeoutError(address,timeout,lastObserved)` wrapping `ErrPollTimeout` (lines 239-249).

`probe_handler.go` and `github_pr_handler.go` own all type-specific rules (probe output
validation `{status,summary,payload}`, env redaction, PR merged/closed/checks/`head_sha`
fencing). Re-deriving any of this in the daemon or the actor would violate AGENTS.md §5
("NEVER Re-Implement `golden` Capabilities" generalized to the frozen runtime contract) and
`docs/stage5/052-trap-polling-probe-and-github-pr.md` §2's file list. **Decision:** 052c only
constructs handlers, calls `Poll` once per dispatch, and maps the `PollOutcome` onto actor
state.

## R2 — Probe execution reuses `runtime.NewActionToolProbeRunner`

The daemon must run a probe tool exactly once per `PollTrap` call without duplicating
`actionruntime.NewToolHandler` wiring. `probe_handler.go` already exposes
`runtime.NewActionToolProbeRunner(runtime.ActionToolProbeRunnerOptions{...})`
(lines 663-793), whose `Invoke` builds the very same `ToolHandlerOptions` as
`ExecuteAction` (`Binding`, `Tools`, `Sandboxes`, `HostEngine`, `Container`, `BundleDir`,
`ImportsDir`, `WorkspaceDir`, `SkillDirs`, `LookupEnv`, `AllowHost`) and executes exactly one
`actionruntime.Request` in a fresh removed-on-exit temp work dir (lines 709-764).

The slice brief described a hand-written `newProbeRunner(req)` adapter that would set
`WorkDir = req.WorkspaceDir`. The frozen runner instead allocates an isolated temp dir and
still forwards `WorkspaceDir` for bundle shadow checks. Reusing it is strictly safer and
satisfies AGENTS.md §5/§2. **Decision:** `daemon.pollTrap` constructs
`runtime.NewActionToolProbeRunner` with `AllowHost: d.opts.DevMode`,
`HostEngine: d.actionHostEngine()`, `Container: d.actionContainerRunner()`,
`LookupEnv: d.actionLookupEnv()` and the request's `BundleDir/ImportsDir/WorkspaceDir/SkillDirs`;
the adapter never registers a slot and never touches `d.activeTask`/`activeTasks`.

## R3 — Non-human traps need a new `applyeval` helper

`applyeval.evalTrapStep` (`internal/applyeval/after.go:344-379`) publishes only
`{address,kind,type,name}` for `trapType != "human"` (lines 371-379). That is the value
namespace the HCL `trap.<type>.<name>` traversal resolves to, and it must stay byte-identical
to avoid breaking `after`/`upstream` references (regression test guarded in
`internal/applyeval/after_test.go`). Therefore the step config needed to arm a poll trap
(`tool`, `sandbox`, `env_refs`, `pass_on`, `reworks`, `poll_interval`, `timeout`,
`checks_fail_fast`, evaluated `input`/`source`/`pr_number`) cannot be read from the published
value. **Decision:** add one exported helper `EvalPollTrapConfig` that reuses
`newAfterStepContext` (line 509-529) and `evalAfterExpression` (line 492-507) and copies the
static plan fields straight from the authoritative key names exported by
`internal/planner/export.go:988-1018`.

## R4 — Periodic vs one-shot reminders

`ReminderScheduler.EnsureStepReminder` (`internal/actor/run/types.go:772`) issues a one-shot
Dapr reminder (`Period` empty) and is reused by trap timers. Polling needs a repeating
reminder whose `Period` equals `poll_interval`; re-registering a one-shot reminder on every
`WAITING` would leak reminder churn and couple cadence to reconcile passes. **Decision:** add
`EnsurePeriodicStepReminder(ctx, actorType, actorID, reminderName string, dueTime, period time.Duration)`
implemented on `daprReminderScheduler` with `Period: period.String()` (mirrors
`EnsureReconcileReminder`, `types.go:1288-1320`) and leave `EnsureStepReminder` untouched.

## R5 — `PR_CLOSED` cards are RunActor-owned

`github_pr_handler.go` returns `PR_CLOSED` with `Details{decision_kind:trap_pr_closed,
pr_number,url,reason,options}` but owns no card, no reminder and no rework. Human traps with a
NodeActor host raise cards through `NodeController.RaiseTrapDecision`; merge hosts already keep
their card in `persistedRunState.TrapDecisions` via `newMergeTrapDecisionCard`
(`after_chain.go:75-95`). `PR_CLOSED` has no NodeActor to raise onto (it can happen on any
host kind and must survive a failed raise), and `ListDecisions` already reads
`st.TrapDecisions`. **Decision:** append a RunActor-owned card to `st.TrapDecisions` with the
new `node.DecisionKindTrapPRClosed` kind and answer it through `SubmitTrapDecision`, exactly
like the existing Run-owned merge card path (`run_actor.go:5866-5960`).

## R6 — Extract, don't rewrite, the 051 rework routing

The rework body in `applyTrapAnswerLocked` (`run_actor.go:5560-5730`) performs four coupled
steps: budget count/increment, caller-vs-upstream target selection, caller chain reset
(`AfterSteps=nil, AfterChainResolved=false, AfterChainArmed=false, Result=nil, Artifacts=nil,
CommitSHA=""`, `PendingFallbackReason=reason`, `Status=Pending`), and
`node.AdvanceForReworkReq{BaseSHA,BasedSource,Reason,ExpectedEpoch}`. Polling `REWORK` must
reuse this exact behavior and its budget semantics. **Decision:** extract the body into
`routeTrapReworkLocked(st, rec, callerCanon, reworkName, reason, countTowardBudget bool)
(trapAnswerActions, error)` and call it from both `applyTrapAnswerLocked` (unchanged behavior)
and the new poll path. `countTowardBudget: true` for poll reworks; `PR_CLOSED`'s
`continue_rework` bypasses it entirely.

## R7 — `github_pr` merged upstream adoption via `applyFinalAfterStepOutcome`

`applyFinalAfterStepOutcome` (`after_chain.go:775-796`) already promotes the last non-empty
`(UpdatedBranch, UpdatedSHA)` pair of a chain into `(rec.WorkBranch, rec.CommitSHA)` and marks
the host `SUCCEEDED`. The `052b` handler returns exactly `UpdatedBranch = pull.BaseRef` and
`UpdatedSHA = merge_commit_sha` for a merged pass. **Decision:** persist the `PASS` outcome's
`UpdatedURL/UpdatedBranch/UpdatedSHA` onto the `AfterStepRecord` and let the existing chain
finalization adopt it — no second upstream code path.

## R8 — Concrete-slot-free polling

Polling must hold no worker slot and no container between ticks. `processSlotSum` derives from
`registry.ProcessRecord.ActiveSlots`; the RunActor only increments it through
`StartOrResume` dispatches (`run_actor.go:955-1020`). `suspendOnTrapStepLocked`
(`after_chain.go:898-955`) already keeps timers/human traps zero-slot; poll traps follow the
same shape: `StatusArmed` + a reminder, no `dispatchNodeAction`, no `afterDispatches` entry.
Asserted by `processSlotSum(h) == 0` in every poll test.

## R9 — Stale-SHA fencing and cold-start delegation

Each poll result carries `(epoch, process_id, run_id, host_node_addr, step_index,
expected_head_sha)` and the actor checks all of them plus `Status == ARMED` and the in-flight
token (`PollStartedAt`) before mutating. This mirrors the existing
`OnAfterStepResult` fencing legs (`after_chain.go:672-700`) and prevents a late result from a
pre-rework round advancing the chain or double-charging the rework budget. On cold start the
actor re-registers the periodic reminder for `ARMED` poll steps and polls only when
`PollLastAt` is zero or the interval elapsed, delegating the "is it due" decision to persisted
state rather than to in-memory timers — consistent with the timer trap cold-start path
(`after_chain.go:1060-1080`).

## R10 — Why `TrapPollReminders` is a separate map

`TrapTimerReminders` stores a structured `trapTimerReminderRecord` keyed by reminder name and
is written by the timer path. Poll due times are a different shape (one due time per step
canonical) and must not collide with timer keys. **Decision:** add
`persistedRunState.TrapPollReminders map[string]time.Time` keyed by step canonical address,
initialized lazily in `loadStateLocked` so older persisted state decodes unchanged.

## R11 — Daemon GitHub wiring has no `actionGitHubOptions()` helper

The slice brief referenced `d.actionGitHubOptions()`. No such helper exists; `ExecuteAction`
reads `d.opts.ActionGitHubAPIBase` / `d.opts.ActionHTTPClient` directly
(`daemon.go:2079-2082`). **Decision:** `githubPRPollOptions(req)` reads the same two option
fields, sets `LookupEnv: d.actionLookupEnv()`, and derives `ResolveSourceCred` from
`req.SourceCredentials`, never logging tokens.
## R12 — Redaction of resolved env values at the `poll_trap` boundary

`internal/trap/runtime` is frozen and already redacts the diagnostics and error strings it
authors (`probe_handler.go:607-631`), and `probe_handler.go` exports no redaction helper (only
`ErrProbeOutput`, `NewProbeHandler`, `NewActionToolProbeRunner`). The daemon therefore cannot
call the frozen implementation, and this slice's hard constraints forbid re-implementing or
bypassing its policy. **Decision:** the daemon keeps its own minimal scrubber limited to the
resolved values it already needed to deliver to the probe (`pollTrapRedactedValue` =
`"[REDACTED]"`, the same convention `internal/action/runtime` and the frozen trap runtime use),
and applies it only where the daemon itself is the author of the serialized string: `Summary`,
`LastObserved`, `ReworkName`, `ReworkOn`, `Updated*`, `Details` values, typed `Output` string
leaves, and returned error text. This is not a policy re-implementation — it is the daemon
refusing to echo the credentials it just handed out — and it is non-lossy for every payload the
tool did not author from its own environment. `error` values keep their `errors.Is`/`Unwrap`
chain through `pollTrapRedactedError`, so actor-side classification is unaffected.

## R13 — Confirmed-registration reminder intent

The first implementation persisted `TrapPollReminders[hostCanon]` *before* calling
`EnsurePeriodicStepReminder` and then suppressed a repeat ensure when the value matched. A crash
(or an ignored registration error, `after_chain.go:1151-1159`) between the write and the actual
Dapr registration therefore lost the periodic reminder forever, and the step would sit `ARMED`
until its timeout. **Decision:** the map records a *confirmed* registration — written only after
a successful ensure, deleted on failure — and the ensure path also fires when the marker matches
but the reminder is not observed as live. Recovery is exercised by a cold-start test that rebuilds
the actor from persisted state with the scheduler cleared and a failed first registration
injected.
