package run

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/applyeval"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/protocol"
	trapruntime "github.com/lonegunmanb/sofa/internal/trap/runtime"
	trapspec "github.com/lonegunmanb/sofa/internal/trap/spec"
	"github.com/lonegunmanb/sofa/internal/worker/daemon"
	"github.com/zclconf/go-cty/cty"
)

// trapPollReminderPrefix identifies periodic polling-trap reminders.
const trapPollReminderPrefix = "trap-poll-"

// trapPollInFlightGrace is the slack added to the outer timeout before an outstanding poll is
// considered abandoned and retried. A poll runs in one container invocation, so the grace only
// has to absorb transport latency, never the probe itself.
const trapPollInFlightGrace = 30 * time.Second

// TrapPollReminderName is the deterministic periodic reminder name of a polling trap step. The
// epoch is part of the name so a rework round starts a fresh reminder while a replay of the same
// round stays idempotent.
func TrapPollReminderName(hostCanonical string, stepIndex int, epoch uint64) string {
	sum := sha256.Sum256([]byte(hostCanonical))
	return trapPollReminderPrefix + hex.EncodeToString(sum[:])[:16] + "-" +
		strconv.Itoa(stepIndex) + "-" + strconv.FormatUint(epoch, 10)
}

// isTrapPollReminderName reports whether a reminder name belongs to a polling trap step.
func isTrapPollReminderName(name string) bool {
	return strings.HasPrefix(name, trapPollReminderPrefix)
}

// trapPollAction is one poll attempt scheduled by the reconcile planner. It is dispatched after
// the actor lock is released, exactly like an after-step action dispatch.
type trapPollAction struct {
	hostCanon string
	stepIndex int
	epoch     uint64
	// token is the PollStartedAt of the dispatch; only the reply carrying it is applied.
	token  time.Time
	req    daemon.PollTrapRequest
	reason string
	// tolerations is the trap's dynamically evaluated toleration set (slice 146).
	tolerations []string
}

// trapPollReminderAction (un)registers one periodic polling reminder outside the actor lock.
type trapPollReminderAction struct {
	canon      string
	name       string
	dueTime    time.Duration
	period     time.Duration
	unregister bool
}

// isTrapPollStep reports whether an after step is parked in a polling trap (probe / github_pr).
func isTrapPollStep(step AfterStepRecord) bool {
	if step.Kind != applyeval.AfterKindTrap {
		return false
	}
	return step.TrapType == trapspec.TypeProbe || step.TrapType == trapspec.TypeGitHubPR
}

// normalizedPollInterval is the effective cadence of a polling trap step.
func normalizedPollInterval(step AfterStepRecord) time.Duration {
	if step.PollInterval <= 0 {
		return trapruntime.DefaultTrapPollInterval
	}
	return step.PollInterval
}

// pollDeadline converts the frozen timeout helper into the persisted deadline shape.
func pollDeadline(armedAt time.Time, timeout *time.Duration) *time.Time {
	deadline, ok := trapruntime.PollDeadline(armedAt, timeout)
	if !ok {
		return nil
	}
	return &deadline
}

// trapPollTimeout derives the outer timeout of a parked polling step from its persisted
// deadline, so the armed step stays self-describing across restarts and no second config
// evaluation is needed to enforce it.
func trapPollTimeout(step AfterStepRecord) *time.Duration {
	if step.DeadlineAt == nil {
		return nil
	}
	timeout := step.DeadlineAt.Sub(step.ArmedAt)
	return &timeout
}

// armTrapPollStepLocked parks a `trap "probe"` / `trap "github_pr"` step in a zero-slot
// suspension: it evaluates the deferred trap config, records the poll cadence and the outer
// timeout, schedules the immediate `t=0` poll and registers the periodic reminder.
func (a *RunActor) armTrapPollStepLocked(
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	canon string,
	rec *nodeStateRecord,
	index int,
	res *reconcilePlanResult,
) error {
	step := &rec.AfterSteps[index]
	cfg, scopePlan, err := a.evalPollTrapConfigLocked(st, loaded, canon, rec, index)
	if err != nil {
		return err
	}

	now := a.opts.Clock()
	step.TrapType = nonEmptyString(strings.TrimSpace(cfg.Type), step.TrapType)
	step.PollInterval = trapruntime.PollInterval(cfg)
	if step.ArmedAt.IsZero() {
		step.ArmedAt = now
	}
	step.ExpectedHeadSHA = a.trapPollExpectedHeadSHA(loaded, canon, rec)
	step.LastReworkSHA = recallTrapReworkSHA(st, canon, step.Address)
	step.DeadlineAt = pollDeadline(step.ArmedAt, cfg.Timeout)
	step.PollReminderName = TrapPollReminderName(canon, index, rec.CurrentEpoch)
	step.Status = node.StatusArmed
	step.ErrorMessage = ""
	// Anchor the poll cadence at the arm instant. The immediate t=0 poll is already in flight, so
	// without this anchor a re-plan racing the arm would compute a zero cadence and register an
	// immediate re-poll; a resume clears it to request exactly that immediate poll.
	step.PollLastAt = now
	step.PollInFlight = false
	res.persist = true

	// An already elapsed outer timeout must fail before a single container is started.
	if trapruntime.PollExpired(step.ArmedAt, now, cfg.Timeout) {
		a.failTrapPollTimeoutLocked(st, rec, index, cfg.Timeout, res)
		return nil
	}

	req, err := a.buildTrapPollRequest(st, loaded, scopePlan, canon, rec, index, cfg, now)
	if err != nil {
		return err
	}
	step.PollInFlight = true
	step.PollStartedAt = now
	tolerations, tolErr := a.evalPollTrapTolerationsLocked(st, loaded, canon, rec, index)
	if tolErr != nil {
		return tolErr
	}
	res.trapPolls = append(res.trapPolls, trapPollAction{
		hostCanon:   canon,
		stepIndex:   index,
		epoch:       rec.CurrentEpoch,
		token:       now,
		req:         req,
		reason:      "arm",
		tolerations: tolerations,
	})

	interval := step.PollInterval
	due := interval
	res.trapPollReminders = append(res.trapPollReminders, trapPollReminderAction{
		canon:   canon,
		name:    step.PollReminderName,
		dueTime: due,
		period:  interval,
	})
	return nil
}

// evalPollTrapConfigLocked evaluates the deferred trap config of a polling after step from the
// frozen plan archive. Only HCL/cty evaluation happens here: no I/O, no container, no slot.
func (a *RunActor) evalPollTrapConfigLocked(
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	canon string,
	rec *nodeStateRecord,
	index int,
) (trapspec.TrapConfig, *plan.Plan, error) {
	step := rec.AfterSteps[index]
	hostNode, scopePlan, parentPlans, prefix, ok := locateNodeScope(loaded.Plan, canon)
	if !ok {
		return trapspec.TrapConfig{}, nil, fmt.Errorf("run: after chain host %q is not present in the plan", canon)
	}
	trapNode, err := findTrapPlanNodeOrErr(loaded.Plan, canon, step.Address)
	if err != nil {
		return trapspec.TrapConfig{}, nil, err
	}
	hclCtx, err := buildScopeEvalContext(st, scopePlan, parentPlans, prefix)
	if err != nil {
		return trapspec.TrapConfig{}, nil, err
	}
	predecessors, err := predecessorOutputs(rec, index)
	if err != nil {
		return trapspec.TrapConfig{}, nil, err
	}
	cfg, err := applyeval.EvalPollTrapConfig(hclCtx, applyeval.PollTrapEvalInput{
		Planned:      trapNode,
		Step:         applyeval.AfterStepSpec{Index: step.Index, Kind: step.Kind, Address: step.Address},
		Caller:       callerForHost(rec, hostNode, rec.DynamicKey),
		Predecessors: predecessors,
	})
	if err != nil {
		return trapspec.TrapConfig{}, nil, err
	}
	return cfg, scopePlan, nil
}

// evalPollTrapTolerationsLocked evaluates the trap's `tolerations` against the frozen plan archive
// and the runtime outputs of the chain predecessors, so a dynamic toleration gates the probe claim.
func (a *RunActor) evalPollTrapTolerationsLocked(
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	canon string,
	rec *nodeStateRecord,
	index int,
) ([]string, error) {
	step := rec.AfterSteps[index]
	hostNode, scopePlan, parentPlans, prefix, ok := locateNodeScope(loaded.Plan, canon)
	if !ok {
		return nil, fmt.Errorf("run: after chain host %q is not present in the plan", canon)
	}
	if _, err := findTrapPlanNodeOrErr(loaded.Plan, canon, step.Address); err != nil {
		return nil, err
	}
	hclCtx, err := buildScopeEvalContext(st, scopePlan, parentPlans, prefix)
	if err != nil {
		return nil, err
	}
	predecessors, err := predecessorOutputs(rec, index)
	if err != nil {
		return nil, err
	}
	tolerations, err := applyeval.EvalPollTrapTolerations(hclCtx, scopePlan, applyeval.AfterStepSpec{
		Index:   step.Index,
		Kind:    step.Kind,
		Address: step.Address,
	}, callerForHost(rec, hostNode, rec.DynamicKey), predecessors)
	if err != nil {
		return nil, fmt.Errorf("run: evaluate tolerations of trap %q: %w", step.Address, err)
	}
	return tolerations, nil
}

// trapPollExpectedHeadSHA is the commit a polling step is fenced on: the caller commit the trap
// was armed against.
func (a *RunActor) trapPollExpectedHeadSHA(loaded *plan.LoadedArchive, canon string, rec *nodeStateRecord) string {
	hostNode, _, _, _, ok := locateNodeScope(loaded.Plan, canon)
	if !ok {
		return ""
	}
	return strings.TrimSpace(callerForHost(rec, hostNode, rec.DynamicKey).CommitSHA)
}

// scheduleTrapPollIfDueLocked emits exactly one poll attempt when the step has none outstanding
// and the configured cadence allows it. An abandoned in-flight dispatch is healed here so a
// crashed poll can never wedge the trap.
func (a *RunActor) scheduleTrapPollIfDueLocked(
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	canon string,
	rec *nodeStateRecord,
	index int,
	res *reconcilePlanResult,
) error {
	step := &rec.AfterSteps[index]
	now := a.opts.Clock()
	if step.PollInFlight {
		grace := trapPollInFlightGrace
		if timeout := trapPollTimeout(*step); timeout != nil {
			grace += *timeout
		}
		if !step.PollStartedAt.IsZero() && now.Sub(step.PollStartedAt) <= grace {
			return nil
		}
		step.PollInFlight = false
		res.persist = true
	}
	if !step.PollLastAt.IsZero() && now.Sub(step.PollLastAt) < normalizedPollInterval(*step) {
		return nil
	}
	cfg, scopePlan, err := a.evalPollTrapConfigLocked(st, loaded, canon, rec, index)
	if err != nil {
		return err
	}
	req, err := a.buildTrapPollRequest(st, loaded, scopePlan, canon, rec, index, cfg, now)
	if err != nil {
		return err
	}
	step.PollInFlight = true
	step.PollStartedAt = now
	tolerations, tolErr := a.evalPollTrapTolerationsLocked(st, loaded, canon, rec, index)
	if tolErr != nil {
		return tolErr
	}
	res.trapPolls = append(res.trapPolls, trapPollAction{
		hostCanon:   canon,
		stepIndex:   index,
		epoch:       rec.CurrentEpoch,
		token:       now,
		req:         req,
		reason:      "due",
		tolerations: tolerations,
	})
	res.persist = true
	return nil
}

// buildTrapPollRequest renders the already evaluated trap config as the wire request of exactly
// one poll attempt. Nothing here evaluates HCL: the config is plan/runtime data only.
func (a *RunActor) buildTrapPollRequest(
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	scopePlan *plan.Plan,
	canon string,
	rec *nodeStateRecord,
	index int,
	cfg trapspec.TrapConfig,
	now time.Time,
) (daemon.PollTrapRequest, error) {
	step := rec.AfterSteps[index]
	hostNode, _, _, _, ok := locateNodeScope(loaded.Plan, canon)
	if !ok {
		return daemon.PollTrapRequest{}, fmt.Errorf("run: after chain host %q is not present in the plan", canon)
	}
	callerWire, err := encodeAfterWireValue(applyeval.CallerValue(callerForHost(rec, hostNode, rec.DynamicKey)))
	if err != nil {
		return daemon.PollTrapRequest{}, fmt.Errorf("run: encode caller of trap %q: %w", step.Address, err)
	}
	req := daemon.PollTrapRequest{
		RunID:           st.RunID,
		HostNodeAddr:    rec.CanonicalAddress,
		Epoch:           rec.CurrentEpoch,
		StepIndex:       index,
		Address:         step.Address,
		TrapType:        step.TrapType,
		TrapName:        strings.TrimSpace(cfg.Name),
		EnvRefs:         cfg.EnvRefs,
		PassOn:          cfg.PassOn,
		Reworks:         cfg.Reworks,
		ChecksFailFast:  cfg.ChecksFailFast,
		ExpectedHeadSHA: step.ExpectedHeadSHA,
		ArmedAtUnixNano: step.ArmedAt.UnixNano(),
		Caller:          &callerWire,
		BundleDir:       bundleDirForPlan(loaded, scopePlan),
	}
	nowNanos := now.UnixNano()
	req.NowNanos = &nowNanos
	if cfg.Timeout != nil {
		timeout := int64(*cfg.Timeout)
		req.TimeoutNanos = &timeout
	}
	if cfg.PollInterval != nil {
		interval := int64(*cfg.PollInterval)
		req.PollIntervalNanos = &interval
	}
	if req.Input, err = encodeAfterWireValue(cfg.Input); err != nil {
		return daemon.PollTrapRequest{}, fmt.Errorf("run: encode input of trap %q: %w", step.Address, err)
	}

	switch step.TrapType {
	case trapspec.TypeProbe:
		req.ToolID = strings.TrimSpace(cfg.Tool)
		req.SandboxRef, err = encodeAfterWireValue(cfg.Sandbox)
		if err != nil {
			return daemon.PollTrapRequest{}, fmt.Errorf("run: encode sandbox of trap %q: %w", step.Address, err)
		}
		if scopePlan != nil && req.ToolID != "" {
			if tool, exists := scopePlan.Tools()[req.ToolID]; exists {
				req.Tool = tool
			}
		}
		if isKnownObject(cfg.Sandbox) {
			req.SandboxAddress = readCtyStringAttr(cfg.Sandbox, "address")
			sandboxCfg, sErr := decodeSandboxFromPlanConfig(cfg.Sandbox)
			if sErr != nil {
				return daemon.PollTrapRequest{}, sErr
			}
			req.Sandbox = sandboxCfg
		}
	case trapspec.TypeGitHubPR:
		if req.Source, err = encodeAfterWireValue(cfg.Source); err != nil {
			return daemon.PollTrapRequest{}, fmt.Errorf("run: encode source of trap %q: %w", step.Address, err)
		}
		if req.PRNumber, err = encodeAfterWireValue(cfg.PRNumber); err != nil {
			return daemon.PollTrapRequest{}, fmt.Errorf("run: encode pr_number of trap %q: %w", step.Address, err)
		}
		req.SourceCredentials = collectAfterStepSourceCredentials(st)
	}
	return req, nil
}

// isKnownObject reports whether val is a wholly known object value.
func isKnownObject(val cty.Value) bool {
	if val == cty.NilVal {
		return false
	}
	unmarked, _ := val.UnmarkDeep()
	return unmarked != cty.NilVal && !unmarked.IsNull() && unmarked.IsKnown() &&
		unmarked.Type().IsObjectType()
}

// rearmTrapPollReminderLocked re-registers the (idempotent) periodic reminder of an ARMED
// polling step. The due time is anchored on the last accepted poll so a redelivered reminder
// never shortens the configured cadence.
func (a *RunActor) rearmTrapPollReminderLocked(st *persistedRunState, canon string, index int, res *reconcilePlanResult) {
	if st == nil {
		return
	}
	rec := st.Nodes[canon]
	if rec == nil || index < 0 || index >= len(rec.AfterSteps) {
		return
	}
	step := rec.AfterSteps[index]
	if step.PollReminderName == "" {
		step.PollReminderName = TrapPollReminderName(canon, index, rec.CurrentEpoch)
		rec.AfterSteps[index] = step
		res.persist = true
	}
	interval := normalizedPollInterval(step)
	due := time.Duration(0)
	if !step.PollLastAt.IsZero() {
		if next := step.PollLastAt.Add(interval); next.After(a.opts.Clock()) {
			due = next.Sub(a.opts.Clock())
		}
	}
	want := a.opts.Clock().Add(due)
	if existing, ok := st.TrapPollReminders[canon]; ok && existing.Equal(want) {
		// Already confirmed registered with the same due time: skip an idempotent
		// re-registration. The marker is only written after a successful registration, so a
		// missing marker means the reminder must be ensured again.
		return
	}
	res.trapPollReminders = append(res.trapPollReminders, trapPollReminderAction{
		canon:   canon,
		name:    step.PollReminderName,
		dueTime: due,
		period:  interval,
	})
}

// recordTrapPollReminderRegistration persists the outcome of an EnsurePeriodicStepReminder call.
// The due marker is written only after a successful registration, so a scheduler error or a crash
// between the scheduler call and the state write re-arms the reminder on the next reconcile
// instead of permanently losing it. An empty due time clears the marker.
func (a *RunActor) recordTrapPollReminderRegistration(ctx context.Context, canon string, due time.Time, registered bool) {
	if canon == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists || st.Status == RunStatusDeleted {
		return
	}
	if !registered {
		if _, ok := st.TrapPollReminders[canon]; !ok {
			return
		}
		delete(st.TrapPollReminders, canon)
		_ = a.saveStateLocked(ctx, st)
		return
	}
	if st.TrapPollReminders == nil {
		st.TrapPollReminders = make(map[string]time.Time)
	}
	if existing, ok := st.TrapPollReminders[canon]; ok && existing.Equal(due) {
		return
	}
	st.TrapPollReminders[canon] = due
	_ = a.saveStateLocked(ctx, st)
}

// checkTrapPollTimeoutLocked enforces the outer timeout of a parked polling step. It reports
// whether the step expired, in which case the run is already marked failed.
func (a *RunActor) checkTrapPollTimeoutLocked(st *persistedRunState, rec *nodeStateRecord, index int, res *reconcilePlanResult) bool {
	step := rec.AfterSteps[index]
	timeout := trapPollTimeout(step)
	if !trapruntime.PollExpired(step.ArmedAt, a.opts.Clock(), timeout) {
		return false
	}
	a.failTrapPollTimeoutLocked(st, rec, index, timeout, res)
	return true
}

// failTrapPollTimeoutLocked fails a polling step whose outer timeout elapsed and tears down the
// periodic reminder. It mirrors the terminal bookkeeping of every other failed node path.
func (a *RunActor) failTrapPollTimeoutLocked(
	st *persistedRunState,
	rec *nodeStateRecord,
	index int,
	timeout *time.Duration,
	res *reconcilePlanResult,
) {
	step := &rec.AfterSteps[index]
	remaining := time.Duration(0)
	if timeout != nil {
		remaining = *timeout
	}
	message := trapruntime.PollTimeoutError(step.Address, remaining, step.LastObserved).Error()
	step.Status = node.StatusFailed
	step.Outcome = "timeout"
	step.ErrorMessage = message
	step.PollInFlight = false
	rec.Status = node.StatusFailed
	rec.ErrorMessage = message
	st.Status = RunStatusFailed
	st.ErrorMessage = fmt.Sprintf("node %s %s", rec.CanonicalAddress, message)
	if st.TrapPollReminders != nil {
		delete(st.TrapPollReminders, rec.CanonicalAddress)
	}
	if step.PollReminderName != "" {
		res.trapPollReminders = append(res.trapPollReminders, trapPollReminderAction{
			name:       step.PollReminderName,
			unregister: true,
		})
	}
	res.persist = true
	res.statusChanged = true
}

// dispatchTrapPoll runs exactly one poll attempt outside the actor turn and feeds the reply back
// through the fenced apply path. A missing worker or a transport error only clears the in-flight
// marker: the periodic reminder retries and the outer timeout stays authoritative.
func (a *RunActor) dispatchTrapPoll(ctx context.Context, act trapPollAction) {
	stamped, resp, pollErr := pollTrapOnce(ctx, a.opts.ActionDispatcher, a.opts.ProcessLister, a.opts.SlotManager,
		act.token, act.tolerations, act.req)
	if pollErr != nil {
		a.clearTrapPollInFlight(ctx, act)
		return
	}
	act.req = stamped
	a.applyTrapPollReply(ctx, act, resp)
}

// OnTrapPollResult folds one dispatched poll outcome into the parked step. The reply is fenced by
// applyTrapPollReply; a transport failure only clears the in-flight marker so the periodic reminder
// retries, and the outer trap timeout stays authoritative.
func (a *RunActor) OnTrapPollResult(ctx context.Context, req *TrapPollResultReq) (*TrapPollResultResp, error) {
	if req == nil {
		return &TrapPollResultResp{Accepted: false, ErrorCode: ErrCodeInvalidInput, ErrorMessage: "trap poll result is nil"}, nil
	}
	act := trapPollAction{
		hostCanon: strings.TrimSpace(req.HostNodeAddr),
		stepIndex: req.StepIndex,
		epoch:     req.Epoch,
		token:     req.Token,
		req:       req.Request,
		reason:    req.Reason,
	}
	if req.ErrorMessage != "" || req.Response == nil {
		a.clearTrapPollInFlight(ctx, act)
		return &TrapPollResultResp{Accepted: false, IgnoredStale: true, RunStatus: a.currentRunStatus()}, nil
	}
	a.applyTrapPollReply(ctx, act, *req.Response)
	if a.isAsyncMode() {
		// The follow-up turn owns the reminder bookkeeping and the next plan pass; a completed
		// FallbackAdvancing must not be re-entered on this callback turn.
		a.wakeReconcileAsync(ctx, "trap_poll")
	}
	return &TrapPollResultResp{Accepted: true, RunStatus: a.currentRunStatus()}, nil
}

// currentRunStatus returns the last durably published run status without taking the actor lock.
func (a *RunActor) currentRunStatus() RunStatus {
	if snap := a.lastSnapshot.Load(); snap != nil {
		return snap.Status
	}
	return ""
}

// clearTrapPollInFlight drops a dispatch whose outcome never arrived so the next reminder can
// retry it. The step itself stays ARMED; only the outstanding token is cleared.
func (a *RunActor) clearTrapPollInFlight(ctx context.Context, act trapPollAction) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		return
	}
	rec := st.Nodes[act.hostCanon]
	if rec == nil || act.stepIndex < 0 || act.stepIndex >= len(rec.AfterSteps) {
		return
	}
	step := &rec.AfterSteps[act.stepIndex]
	if step.Status != node.StatusArmed || !step.PollInFlight || !step.PollStartedAt.Equal(act.token) {
		return
	}
	step.PollInFlight = false
	_ = a.saveStateLocked(ctx, st)
}

// applyTrapPollReply applies one accepted poll outcome under the actor lock, then runs the
// post-lock effectors. A stale reply for another epoch, step or dispatch token is a no-op.
func (a *RunActor) applyTrapPollReply(ctx context.Context, act trapPollAction, resp daemon.PollTrapResponse) {
	a.mu.Lock()
	st, exists, err := a.loadStateLocked(ctx)
	a.mu.Unlock()
	if err != nil || !exists {
		return
	}
	loaded, loadErr := a.ensureArchiveLoaded(ctx, st)
	if loadErr != nil {
		loaded = nil
	}

	a.mu.Lock()
	st, exists, err = a.loadStateLocked(ctx)
	if err != nil || !exists {
		a.mu.Unlock()
		return
	}
	rec := st.Nodes[act.hostCanon]
	var answerAct trapAnswerActions
	if rec != nil && act.stepIndex >= 0 && act.stepIndex < len(rec.AfterSteps) {
		answerAct, err = a.applyTrapPollResultLocked(ctx, &st, loaded, rec, act.stepIndex, act, resp)
	}
	if err != nil {
		// A rejected reply must never wedge the step: clear the token so the next reminder
		// retries, and let the outer timeout fail the run if it never converges.
		if rec != nil && act.stepIndex >= 0 && act.stepIndex < len(rec.AfterSteps) {
			step := &rec.AfterSteps[act.stepIndex]
			if step.Status == node.StatusArmed && step.PollStartedAt.Equal(act.token) {
				step.PollInFlight = false
			}
		}
		_ = a.saveStateLocked(ctx, st)
		a.mu.Unlock()
		return
	}
	_ = a.saveStateLocked(ctx, st)
	runID := st.RunID
	a.mu.Unlock()

	a.applyTrapAnswerActions(ctx, runID, act.hostCanon, answerAct)
}

// applyTrapPollResultLocked maps one accepted poll outcome onto the parked step. Every mutation
// is fenced; a stale, duplicated or early reply is dropped without touching the chain.
func (a *RunActor) applyTrapPollResultLocked(
	ctx context.Context,
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	rec *nodeStateRecord,
	index int,
	poll trapPollAction,
	resp daemon.PollTrapResponse,
) (trapAnswerActions, error) {
	var act trapAnswerActions
	step := &rec.AfterSteps[index]
	now := a.opts.Clock()
	if !trapPollReplyMatches(st, rec, step, poll, resp, now) {
		return act, nil
	}
	step.PollInFlight = false

	switch trapruntime.PollState(resp.State) {
	case trapruntime.PollWaiting:
		step.LastObserved = nonEmptyString(strings.TrimSpace(resp.LastObserved), strings.TrimSpace(resp.Summary))
		step.PollLastAt = now
		return act, nil

	case trapruntime.PollPass:
		step.Status = node.StatusSucceeded
		step.Output = afterStepOutputOf(resp.Output)
		step.UpdatedURL = resp.UpdatedURL
		step.UpdatedBranch = resp.UpdatedBranch
		step.UpdatedSHA = resp.UpdatedSHA
		step.LastObserved = nonEmptyString(strings.TrimSpace(resp.LastObserved), strings.TrimSpace(resp.Summary))
		step.ErrorMessage = ""
		step.PollLastAt = now
		act.pollReminder = a.detachTrapPollReminderLocked(st, rec, step)
		if !hasIncompleteAfterChain(rec) {
			applyFinalAfterStepOutcome(rec)
		}
		act.reconcile = true
		return act, nil

	case trapruntime.PollRework:
		return a.applyTrapPollReworkLocked(st, loaded, rec, index, resp, now)

	case trapruntime.PollPRClosed:
		return a.applyTrapPollPRClosedLocked(st, rec, index, resp, now)

	default:
		return act, fmt.Errorf("run: trap %q poll returned unknown state %q", step.Address, resp.State)
	}
}

// trapPollReplyMatches applies every fence of one poll reply: the reply must be accepted, come
// from the exact worker process and host the dispatch was sent to, echo the same run, epoch,
// step, dispatch token and expected head SHA, and the step must still be the armed owner of an
// outstanding dispatch whose outer deadline has not elapsed.
func trapPollReplyMatches(
	st *persistedRunState,
	rec *nodeStateRecord,
	step *AfterStepRecord,
	act trapPollAction,
	resp daemon.PollTrapResponse,
	now time.Time,
) bool {
	if !resp.Accepted {
		return false
	}
	expectedProcess := strings.TrimSpace(act.req.ProcessID)
	if expectedProcess == "" || strings.TrimSpace(resp.ProcessID) != expectedProcess {
		return false
	}
	expectedHost := strings.TrimSpace(act.req.HostNodeAddr)
	if expectedHost == "" || rec.CanonicalAddress != expectedHost {
		return false
	}
	if strings.TrimSpace(resp.HostNodeAddr) != expectedHost {
		return false
	}
	if resp.Epoch != act.epoch || resp.Epoch != rec.CurrentEpoch || resp.StepIndex != step.Index || resp.RunID != st.RunID {
		return false
	}
	if resp.ExpectedHeadSHA != step.ExpectedHeadSHA {
		return false
	}
	if !act.token.Equal(step.PollStartedAt) || !step.PollInFlight {
		return false
	}
	if step.Status != node.StatusArmed {
		return false
	}
	if !eligibleTrapPollRunState(st) {
		return false
	}
	if step.DeadlineAt != nil && !now.Before(*step.DeadlineAt) {
		return false
	}
	return true
}

// eligibleTrapPollRunState reports whether a run may still accept a poll result. A deleted,
// paused or terminal run must never be mutated by a reply that was already on the wire when the
// operator changed its life cycle.
func eligibleTrapPollRunState(st *persistedRunState) bool {
	if st == nil || st.ManualPaused {
		return false
	}
	switch st.Status {
	case RunStatusPending, RunStatusRunning, RunStatusWaitingHuman:
		return true
	default:
		return false
	}
}

// applyTrapPollReworkLocked routes a poll REWORK through the frozen 051 rework routing. A
// repeated observation of the same expected head SHA is ignored so one upstream push can never
// consume two rework rounds.
func (a *RunActor) applyTrapPollReworkLocked(
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	rec *nodeStateRecord,
	index int,
	resp daemon.PollTrapResponse,
	now time.Time,
) (trapAnswerActions, error) {
	var act trapAnswerActions
	step := &rec.AfterSteps[index]
	step.PollInFlight = false
	step.PollLastAt = now
	step.LastObserved = nonEmptyString(strings.TrimSpace(resp.LastObserved), strings.TrimSpace(resp.Summary))

	if step.ExpectedHeadSHA != "" && step.ExpectedHeadSHA == step.LastReworkSHA {
		step.LastObserved = fmt.Sprintf("%s (rework already requested for head %s)",
			step.LastObserved, shortSHA(step.ExpectedHeadSHA))
		return act, nil
	}
	if loaded == nil {
		return act, fmt.Errorf("run: trap %q rework requires the run plan archive", step.Address)
	}
	trapNode, err := findTrapPlanNodeOrErr(loaded.Plan, rec.CanonicalAddress, step.Address)
	if err != nil {
		return act, err
	}
	rework, ok := findTrapReworkByName(decodeTrapReworksValue(getCtyAttr(trapNode.Config, "reworks")), resp.ReworkName)
	if !ok {
		return act, fmt.Errorf(
			"%w: poll rework %q of trap %q is not declared by the trap",
			node.ErrInvalidDecision, resp.ReworkName, step.Address,
		)
	}

	reason := fmt.Sprintf("trap %s rework %q: %s",
		step.Address, rework.name, nonEmptyString(strings.TrimSpace(resp.Summary), strings.TrimSpace(resp.LastObserved)))
	step.LastReworkSHA = step.ExpectedHeadSHA
	rememberTrapReworkSHA(st, rec.CanonicalAddress, step.Address, step.ExpectedHeadSHA)
	// The armed reminder must be unregistered before the next cadence fires at the reset caller
	// chain, so the detach action rides along with the routed rework effects.
	detach := a.detachTrapPollReminderLocked(st, rec, step)
	routed, err := routeTrapReworkLocked(st, loaded, rec, step, rework, reason, rec.CurrentEpoch, true)
	routed.pollReminder = detach
	return routed, err
}

// applyTrapPollPRClosedLocked parks a github_pr step that was closed without being merged on a
// RunActor-owned human card. The decision always bypasses `max_reworks`.
func (a *RunActor) applyTrapPollPRClosedLocked(
	st *persistedRunState,
	rec *nodeStateRecord,
	index int,
	resp daemon.PollTrapResponse,
	now time.Time,
) (trapAnswerActions, error) {
	var act trapAnswerActions
	step := &rec.AfterSteps[index]
	step.PollInFlight = false
	step.PollLastAt = now
	step.LastObserved = nonEmptyString(strings.TrimSpace(resp.LastObserved), strings.TrimSpace(resp.Summary))
	step.Status = node.StatusWaitingHuman
	act.pollReminder = a.detachTrapPollReminderLocked(st, rec, step)

	card := a.newTrapPRClosedCard(st, rec, step, index, resp, now)
	st.TrapDecisions = append(st.TrapDecisions, card)
	st.Status = RunStatusWaitingHuman
	st.AwaitedStepCanon = rec.CanonicalAddress
	st.AwaitedStepIndex = index
	act.reconcile = false
	return act, nil
}

// detachTrapPollReminderLocked clears the periodic reminder registration of a resolved step and
// returns the unregister action the post-lock effector must replay.
func (a *RunActor) detachTrapPollReminderLocked(st *persistedRunState, rec *nodeStateRecord, step *AfterStepRecord) *trapPollReminderAction {
	if st.TrapPollReminders != nil {
		delete(st.TrapPollReminders, rec.CanonicalAddress)
	}
	name := step.PollReminderName
	step.PollReminderName = ""
	if name == "" {
		return nil
	}
	return &trapPollReminderAction{canon: rec.CanonicalAddress, name: name, unregister: true}
}

// hasParkedTrapPRClosedCard reports whether the step at index is parked on a RunActor-owned
// closed-PR card. Such a card lives in persistedRunState.TrapDecisions, so the chain must not
// fall through to the `trap "human"` re-raise path (which would demand a prompt and re-raise a
// foreign card).
func hasParkedTrapPRClosedCard(st *persistedRunState, rec *nodeStateRecord, index int) bool {
	if st == nil || rec == nil || index < 0 || index >= len(rec.AfterSteps) {
		return false
	}
	address := rec.AfterSteps[index].Address
	for _, card := range st.TrapDecisions {
		if card.Kind != node.DecisionKindTrapPRClosed || card.Status != node.DecisionStatusPending {
			continue
		}
		if card.NodeAddr == rec.CanonicalAddress && card.TrapName == address {
			return true
		}
	}
	return false
}

// sweepTrapPollReminders unregisters every periodic poll reminder still recorded for a run that
// reached a terminal state or is being deleted, and clears the recorded intent so the sweep is
// idempotent. Dapr keeps reminders until they are explicitly removed, so a leftover poll reminder
// would keep waking a finished (or deleted) run forever. It returns the reminder names it swept.
func (a *RunActor) sweepTrapPollReminders(ctx context.Context) []string {
	if a.opts.ReminderScheduler == nil || a.ID() == "" {
		return nil
	}
	a.mu.Lock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		a.mu.Unlock()
		return nil
	}
	names := make([]string, 0, len(st.TrapPollReminders))
	seen := make(map[string]struct{}, len(st.TrapPollReminders))
	for _, rec := range st.Nodes {
		if rec == nil {
			continue
		}
		for i := range rec.AfterSteps {
			name := rec.AfterSteps[i].PollReminderName
			if name == "" {
				continue
			}
			rec.AfterSteps[i].PollReminderName = ""
			rec.AfterSteps[i].PollInFlight = false
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			names = append(names, name)
		}
	}
	changed := len(names) > 0 || len(st.TrapPollReminders) > 0
	st.TrapPollReminders = nil
	if changed {
		_ = a.saveStateLocked(ctx, st)
	}
	a.mu.Unlock()

	for _, name := range names {
		stepCtx, cancel := protocol.NewStepContext(context.WithoutCancel(ctx), protocol.DefaultStepRPCTimeout)
		_ = a.opts.ReminderScheduler.UnregisterStepReminder(stepCtx, RunActorType, a.ID(), name)
		cancel()
	}
	return names
}

// shortSHA renders a readable prefix of a git SHA for observations and messages.
func shortSHA(sha string) string {
	trimmed := strings.TrimSpace(sha)
	if len(trimmed) <= 12 {
		return trimmed
	}
	return trimmed[:12]
}

// trapPRClosedCardID is the deterministic id of the RunActor-owned "PR closed without merge"
// card. The epoch is part of the id so a rework round raises a fresh card.
func trapPRClosedCardID(hostCanonical string, stepIndex int, epoch uint64) string {
	sum := sha256.Sum256([]byte(hostCanonical))
	return "trap-pr-closed-" + hex.EncodeToString(sum[:])[:16] + "-" +
		strconv.Itoa(stepIndex) + "-" + strconv.FormatUint(epoch, 10)
}

// newTrapPRClosedCard builds the human card of a `github_pr` trap whose PR was closed without
// being merged. The card is owned by the RunActor because the trap never leaves the after chain.
func (a *RunActor) newTrapPRClosedCard(
	st *persistedRunState,
	rec *nodeStateRecord,
	step *AfterStepRecord,
	index int,
	resp daemon.PollTrapResponse,
	now time.Time,
) node.DecisionCard {
	prNumber := strings.TrimSpace(resp.Details["pr_number"])
	url := strings.TrimSpace(resp.Details["url"])
	reason := strings.TrimSpace(resp.Details["reason"])

	question := fmt.Sprintf("GitHub PR #%s was closed without being merged", nonEmptyString(prNumber, "unknown"))
	if url != "" {
		question += " (" + url + ")"
	}
	if reason != "" {
		question += ": " + reason
	}
	question += ". Continue with another rework round or abort the run?"

	return node.DecisionCard{
		CardID:   trapPRClosedCardID(rec.CanonicalAddress, index, rec.CurrentEpoch),
		RunID:    st.RunID,
		NodeAddr: rec.CanonicalAddress,
		Epoch:    rec.CurrentEpoch,
		Kind:     node.DecisionKindTrapPRClosed,
		Status:   node.DecisionStatusPending,
		Question: question,
		Context:  nonEmptyString(strings.TrimSpace(resp.Summary), strings.TrimSpace(step.LastObserved)),
		Options:  []string{"continue_rework", "abort_run"},
		TrapOptions: []node.TrapOption{
			{ID: "continue_rework", Label: "Continue with another rework round"},
			{ID: "abort_run", Label: "Abort the run"},
		},
		TrapType:  nonEmptyString(strings.TrimSpace(step.TrapType), trapspec.TypeGitHubPR),
		TrapName:  step.Address,
		CommitSHA: rec.CommitSHA,
		CreatedAt: now.UTC(),
		UpdatedAt: now.UTC(),
	}
}

// findTrapReworkByName returns the declared rework a poll reports by name.
func findTrapReworkByName(reworks []trapReworkSpec, name string) (trapReworkSpec, bool) {
	name = strings.TrimSpace(name)
	for _, rework := range reworks {
		if rework.name == name {
			return rework, true
		}
	}
	return trapReworkSpec{}, false
}

// trapReworkSHAKey keys the persisted "head SHA already reworked" record of a polling step.
func trapReworkSHAKey(hostCanonical, address string) string {
	return strings.TrimSpace(hostCanonical) + "|" + strings.TrimSpace(address)
}

// recallTrapReworkSHA returns the head SHA a polling step already requested a rework for. The
// record lives on the run rather than the step because a rework clears the after chain and a
// fresh step record would otherwise forget the guard.
func recallTrapReworkSHA(st *persistedRunState, hostCanonical, address string) string {
	if st == nil || st.TrapReworkSHAs == nil {
		return ""
	}
	return strings.TrimSpace(st.TrapReworkSHAs[trapReworkSHAKey(hostCanonical, address)])
}

// rememberTrapReworkSHA latches the head SHA a polling step requested a rework for.
func rememberTrapReworkSHA(st *persistedRunState, hostCanonical, address, sha string) {
	sha = strings.TrimSpace(sha)
	if st == nil || sha == "" {
		return
	}
	if st.TrapReworkSHAs == nil {
		st.TrapReworkSHAs = make(map[string]string)
	}
	st.TrapReworkSHAs[trapReworkSHAKey(hostCanonical, address)] = sha
}
