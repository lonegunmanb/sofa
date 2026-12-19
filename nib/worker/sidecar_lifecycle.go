package worker

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

type sidecarClaim struct {
	done     chan struct{}
	cancel   context.CancelFunc
	role     string
	turnID   string
	sourceID string
}

type sidecarOpened struct {
	turnID    string
	sessionID string
	role      string
	sourceID  string
	err       error
}

type sidecarClaimPlan struct {
	role        string
	record      executor.SessionRegistration
	question    string
	llmQuestion string
	turn        SidecarTurnRecord
	session     SidecarSession
}

type sidecarClaimState struct {
	busy       *sidecarClaim
	activeRole string
	sourceID   string
	session    SidecarSession
}

func (s *sidecarSlot) acquireOp(ctx context.Context) error {
	select {
	case s.opMu <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *sidecarSlot) releaseOp() {
	<-s.opMu
}

func (s *sidecarSlot) busyRole() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.claim == nil {
		return "", false
	}
	return s.claim.role, true
}

func (s *sidecarSlot) claimState() sidecarClaimState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return sidecarClaimState{
		busy:       s.claim,
		activeRole: s.role,
		sourceID:   s.sourceID,
		session:    s.session,
	}
}

func (s *sidecarSlot) stopIdleLocked() {
	if s.idle != nil {
		s.idle.Stop()
		s.idle = nil
	}
	s.idleSeq++
}

func (m *SidecarManager) claimSlot(
	slot *sidecarSlot,
	requestRole string,
	reset bool,
	question, llmQuestion string,
) (*sidecarClaim, <-chan sidecarOpened, error) {
	role, rec, session, err := m.resolveClaimState(slot, requestRole, reset)
	if err != nil {
		return nil, nil, err
	}
	turn := SidecarTurnRecord{
		TurnID:          "sturn-" + uuid.NewString(),
		SourceRole:      role,
		SourceSessionID: rec.SessionID,
		Question:        slot.scrubStrict(question),
		Status:          SidecarTurnRunning,
		StartedAt:       time.Now().UTC(),
	}
	claimCtx, cancel := context.WithCancel(slot.ctx)
	claim := &sidecarClaim{
		done:     make(chan struct{}),
		cancel:   cancel,
		role:     role,
		turnID:   turn.TurnID,
		sourceID: rec.SessionID,
	}
	opened := make(chan sidecarOpened, 1)
	slot.mu.Lock()
	slot.claim = claim
	slot.stopIdleLocked()
	slot.turns = append(slot.turns, turn)
	slot.mu.Unlock()
	plan := sidecarClaimPlan{
		role: role, record: rec, question: question,
		llmQuestion: llmQuestion, turn: turn, session: session,
	}
	go m.runClaim(slot, claimCtx, claim, opened, plan)
	return claim, opened, nil
}

func (m *SidecarManager) resolveClaimState(
	slot *sidecarSlot,
	requestRole string,
	reset bool,
) (string, executor.SessionRegistration, SidecarSession, error) {
	state := slot.claimState()
	role, err := resolveClaimRole(slot, requestRole, state.busy, state.activeRole)
	if err != nil {
		return "", executor.SessionRegistration{}, nil, err
	}
	if state.busy != nil {
		if state.busy.role == role && !reset {
			return "", executor.SessionRegistration{}, nil,
				NewSidecarError(SidecarErrorBusy, ErrSidecarBusy)
		}
		m.preemptSlot(slot)
		state = slot.claimState()
	}
	rec, err := m.resolveRecord(slot, role)
	if err != nil {
		return "", executor.SessionRegistration{}, nil, err
	}
	if reset || state.session == nil || state.activeRole != role {
		state.session = m.detachClaimSession(slot, state.session, state.activeRole, state.sourceID)
	}
	return role, rec, state.session, nil
}

func resolveClaimRole(slot *sidecarSlot, requestRole string, busy *sidecarClaim, activeRole string) (string, error) {
	role := requestRole
	if role == "" && busy != nil {
		role = busy.role
	}
	if role == "" {
		role = activeRole
	}
	if role == "" && slot.sessions != nil {
		role = slot.sessions.ActiveRole()
	}
	if role == "" {
		return "", NewSidecarError(SidecarErrorSessionNotFound, ErrSidecarSessionNotFound)
	}
	return role, nil
}

func (m *SidecarManager) resolveRecord(slot *sidecarSlot, role string) (executor.SessionRegistration, error) {
	if slot.sessions == nil {
		return executor.SessionRegistration{}, NewSidecarError(SidecarErrorSessionNotFound, ErrSidecarSessionNotFound)
	}
	rec, err := slot.sessions.Resolve(role)
	if err != nil {
		if errors.Is(err, executor.ErrSessionNotFound) {
			return executor.SessionRegistration{}, NewSidecarError(SidecarErrorSessionNotFound, ErrSidecarSessionNotFound, err.Error())
		}
		return executor.SessionRegistration{}, err
	}
	if !rec.SupportsSessionFork {
		return executor.SessionRegistration{}, NewSidecarError(SidecarErrorUnsupported, ErrSidecarUnsupported,
			"harness %q session %q", rec.HarnessName, rec.SessionID)
	}
	return rec, nil
}

func (m *SidecarManager) detachClaimSession(
	slot *sidecarSlot,
	session SidecarSession,
	role, sourceID string,
) SidecarSession {
	if session == nil {
		return nil
	}
	slot.mu.Lock()
	stillAttached := slot.session == session
	if stillAttached {
		slot.session = nil
		slot.role = ""
		slot.sourceID = ""
		slot.turns = nil
	}
	slot.mu.Unlock()
	if stillAttached {
		m.closeSession(slot, session, role, sourceID)
	}
	return nil
}

func (m *SidecarManager) runClaim(
	slot *sidecarSlot,
	claimCtx context.Context,
	claim *sidecarClaim,
	opened chan<- sidecarOpened,
	plan sidecarClaimPlan,
) {
	defer close(claim.done)
	turnCtx, cancel := context.WithTimeout(claimCtx, m.turnTimeout)
	defer cancel()
	sess := plan.session
	if sess == nil {
		sess = m.forkClaimSession(turnCtx, slot, claim, opened, plan)
		if sess == nil {
			return
		}
	}
	sessionID := sess.ID()
	opened <- sidecarOpened{turnID: claim.turnID, sessionID: sessionID, role: plan.role, sourceID: plan.record.SessionID}
	m.publish(slot, sidecarEventForTurn(slot, SidecarEventTurnStarted, claim, sessionID))
	streams := &sidecarTurnStreams{slot: slot, answer: slot.newStreamScrubber(false), reasoning: slot.newStreamScrubber(false)}
	m.executeSidecarTurn(turnCtx, slot, claim, sess, plan, streams)
}

func (m *SidecarManager) forkClaimSession(
	ctx context.Context,
	slot *sidecarSlot,
	claim *sidecarClaim,
	opened chan<- sidecarOpened,
	plan sidecarClaimPlan,
) SidecarSession {
	forked, err := m.opener.Open(ctx, SidecarOpenRecord{
		Role: plan.record.Role, SessionID: plan.record.SessionID,
		SupportsSessionFork: plan.record.SupportsSessionFork,
		HarnessName:         plan.record.HarnessName,
		RecordJSON:          append([]byte(nil), plan.record.RecordJSON...),
	})
	if err != nil {
		openErr := scrubSidecarError(slot, mapSidecarOpenError(err))
		opened <- sidecarOpened{turnID: claim.turnID, err: openErr}
		m.settle(slot, claim, plan.turn, "", SidecarTurnFailed, slot.scrubStrict(openErr.Error()))
		return nil
	}
	slot.mu.Lock()
	owned := slot.claim == claim && !slot.removed
	removed := slot.removed
	if owned {
		slot.session = forked
		slot.role = plan.role
		slot.sourceID = plan.record.SessionID
	}
	slot.mu.Unlock()
	if owned {
		return forked
	}
	m.closeSidecarSession(forked, plan.role, plan.record.SessionID)
	if removed {
		opened <- sidecarOpened{turnID: claim.turnID, err: NewSidecarError(SidecarErrorNodeNotRunning, ErrSidecarNodeNotRunning)}
	} else {
		opened <- sidecarOpened{turnID: claim.turnID, err: NewSidecarError(SidecarErrorBusy, ErrSidecarBusy, "sidecar fork was preempted")}
	}
	m.settle(slot, claim, plan.turn, "", SidecarTurnFailed, "preempted")
	return nil
}

func scrubSidecarError(slot *sidecarSlot, err error) error {
	if err == nil {
		return nil
	}
	var sidecarErr *SidecarError
	if errors.As(err, &sidecarErr) && sidecarErr != nil {
		message := sidecarErr.Message
		if message == "" && sidecarErr.Err != nil {
			message = sidecarErr.Err.Error()
		}
		if message == "" {
			message = sidecarErr.Code
		}
		return &SidecarError{
			Code:    sidecarErr.Code,
			Message: slot.scrubStrict(message),
			Err:     sidecarErr.Err,
		}
	}
	return NewSidecarError(SidecarErrorInternal, err, "%s", slot.scrubStrict(err.Error()))
}

func mapSidecarOpenError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, ErrSidecarUnsupported):
		return NewSidecarError(SidecarErrorUnsupported, ErrSidecarUnsupported)
	case errors.Is(err, ErrSidecarSessionNotFound), errors.Is(err, executor.ErrSessionNotFound):
		return NewSidecarError(SidecarErrorSessionNotFound, ErrSidecarSessionNotFound)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return NewSidecarError(SidecarErrorBusy, ErrSidecarBusy, "sidecar fork was cancelled")
	default:
		return err
	}
}

type sidecarTurnStreams struct {
	slot          *sidecarSlot
	answer        *sidecarStreamScrubber
	reasoning     *sidecarStreamScrubber
	answerText    strings.Builder
	reasoningText strings.Builder
}

func (m *SidecarManager) executeSidecarTurn(
	turnCtx context.Context,
	slot *sidecarSlot,
	claim *sidecarClaim,
	sess SidecarSession,
	plan sidecarClaimPlan,
	streams *sidecarTurnStreams,
) {
	sessionID := sess.ID()
	prompt := plan.llmQuestion
	if strings.TrimSpace(prompt) == "" {
		prompt = plan.question
	}
	onEvent := func(ev SidecarStreamEvent) {
		m.handleSidecarEvent(slot, claim, sessionID, streams, ev)
	}
	summary, runErr := sess.RunTurn(turnCtx, prompt, onEvent)
	streams.flush(m, slot, claim, sessionID)
	streamed := streams.answerText.String()
	if runErr != nil {
		_, message := sidecarErrorCode(runErr)
		errText := slot.scrubStrict(message)
		event := sidecarEventForTurn(slot, SidecarEventTurnFailed, claim, sessionID)
		event.Text = streamed
		event.Error = errText
		m.publish(slot, event)
		m.settle(slot, claim, plan.turn, sessionID, SidecarTurnFailed, errText)
		return
	}
	final := slot.scrubStrict(summary.FinalContent)
	if strings.TrimSpace(final) == "" {
		final = streamed
	}
	event := sidecarEventForTurn(slot, SidecarEventTurnCompleted, claim, sessionID)
	event.Text = final
	m.publish(slot, event)
	m.settle(slot, claim, plan.turn, sessionID, SidecarTurnCompleted, final)
}

func (t *sidecarTurnStreams) flush(m *SidecarManager, slot *sidecarSlot, claim *sidecarClaim, sessionID string) {
	if text := t.answer.Flush(); text != "" {
		t.answerText.WriteString(text)
		event := sidecarEventForTurn(slot, SidecarEventDelta, claim, sessionID)
		event.Text = text
		m.publish(slot, event)
	}
	if text := t.reasoning.Flush(); text != "" {
		t.reasoningText.WriteString(text)
		event := sidecarEventForTurn(slot, SidecarEventReasoningDelta, claim, sessionID)
		event.Text = text
		m.publish(slot, event)
	}
}

func (m *SidecarManager) handleSidecarEvent(
	slot *sidecarSlot,
	claim *sidecarClaim,
	sessionID string,
	streams *sidecarTurnStreams,
	ev SidecarStreamEvent,
) {
	kind := ev.Kind
	if kind == "" || !strings.HasPrefix(kind, "sidecar.") {
		kind = sidecarStreamKind(ev.Kind)
	}
	text := ev.Text
	errorText := slot.scrubStrict(ev.Error)
	if kind == SidecarEventDelta || kind == SidecarEventReasoningDelta {
		scrubber := streams.answer
		builder := &streams.answerText
		if kind == SidecarEventReasoningDelta {
			scrubber = streams.reasoning
			builder = &streams.reasoningText
		}
		text = scrubber.Write([]byte(ev.Text))
		if text != "" {
			builder.WriteString(text)
		}
		if text == "" && errorText == "" {
			return
		}
	} else {
		text = slot.scrubStrict(text)
	}
	event := sidecarEventForTurn(slot, kind, claim, sessionID)
	event.Text = text
	event.Error = errorText
	event.ToolCallID = ev.ToolCallID
	event.ToolName = ev.ToolName
	if ev.TimestampUnix != 0 {
		event.Timestamp = time.Unix(0, ev.TimestampUnix).UTC()
	}
	m.publish(slot, event)
}

func (m *SidecarManager) settle(
	slot *sidecarSlot,
	claim *sidecarClaim,
	turn SidecarTurnRecord,
	sessionID, status, answer string,
) {
	completedAt := time.Now().UTC()
	turn.SidecarSessionID = sessionID
	turn.Status = status
	turn.CompletedAt = &completedAt
	if status == SidecarTurnFailed {
		turn.Error = answer
	} else {
		turn.Answer = answer
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if slot.removed || slot.claim != claim {
		return
	}
	slot.claim = nil
	for i := range slot.turns {
		if slot.turns[i].TurnID == turn.TurnID {
			slot.turns[i] = turn
			break
		}
	}
	if slot.session != nil {
		slot.stopIdleLocked()
		seq := slot.idleSeq
		slot.idle = time.AfterFunc(m.idleTimeout, func() { m.reclaimIdle(slot, seq) })
	}
}

func (m *SidecarManager) reclaimIdle(slot *sidecarSlot, seq uint64) {
	ctx, cancel := context.WithTimeout(context.Background(), m.lifecycleTimeout)
	defer cancel()
	if err := slot.acquireOp(ctx); err != nil {
		return
	}
	defer slot.releaseOp()
	slot.mu.Lock()
	if slot.removed || slot.claim != nil || slot.idleSeq != seq || slot.session == nil {
		slot.mu.Unlock()
		return
	}
	session := slot.session
	role := slot.role
	sourceID := slot.sourceID
	slot.session = nil
	slot.role = ""
	slot.sourceID = ""
	slot.turns = nil
	slot.idle = nil
	slot.mu.Unlock()
	m.closeSession(slot, session, role, sourceID)
}

func (m *SidecarManager) preemptSlot(slot *sidecarSlot) bool {
	slot.mu.Lock()
	claim := slot.claim
	session := slot.session
	role := slot.role
	sourceID := slot.sourceID
	slot.claim = nil
	slot.session = nil
	slot.role = ""
	slot.sourceID = ""
	slot.turns = nil
	slot.idleSeq++
	slot.stopIdleLocked()
	slot.mu.Unlock()
	if claim == nil && session == nil {
		return false
	}
	if claim != nil {
		claim.cancel()
		m.awaitClaim(claim)
	}
	if session != nil {
		m.closeSession(slot, session, role, sourceID)
		return true
	}
	return false
}

func (m *SidecarManager) awaitClaim(claim *sidecarClaim) {
	if claim == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), m.lifecycleTimeout)
	defer cancel()
	select {
	case <-claim.done:
	case <-ctx.Done():
	}
}

func (m *SidecarManager) shutdownSlot(slot *sidecarSlot) {
	ctx, cancel := context.WithTimeout(context.Background(), m.lifecycleTimeout)
	defer cancel()
	if err := slot.acquireOp(ctx); err != nil {
		m.forceDetach(slot)
		return
	}
	defer slot.releaseOp()
	slot.mu.Lock()
	slot.removed = true
	slot.mu.Unlock()
	m.preemptSlot(slot)
}

func (m *SidecarManager) forceDetach(slot *sidecarSlot) {
	slot.mu.Lock()
	slot.removed = true
	claim := slot.claim
	session := slot.session
	role := slot.role
	sourceID := slot.sourceID
	slot.claim = nil
	slot.session = nil
	slot.role = ""
	slot.sourceID = ""
	slot.turns = nil
	slot.idleSeq++
	slot.stopIdleLocked()
	slot.mu.Unlock()
	if claim != nil {
		claim.cancel()
	}
	if session != nil {
		m.closeSession(slot, session, role, sourceID)
	}
}

func (m *SidecarManager) closeSession(slot *sidecarSlot, session SidecarSession, role, sourceID string) {
	if session == nil {
		return
	}
	sessionID := session.ID()
	m.closeSidecarSession(session, role, sourceID)
	event := slotSidecarEvent(slot, SidecarEventSessionClosed, "", sessionID, role, sourceID)
	m.publish(slot, event)
}

func (m *SidecarManager) closeSidecarSession(session SidecarSession, _, _ string) {
	if session == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), m.lifecycleTimeout)
	defer cancel()
	_ = session.Close(ctx)
}

func sidecarEventForTurn(slot *sidecarSlot, kind string, claim *sidecarClaim, sessionID string) SidecarEvent {
	turnID, role, sourceID := "", "", ""
	if claim != nil {
		turnID, role, sourceID = claim.turnID, claim.role, claim.sourceID
	}
	event := slotSidecarEvent(slot, kind, turnID, sessionID, role, sourceID)
	if claim != nil && sessionID != "" {
		event.TurnID = turnID
	}
	return event
}

func slotSidecarEvent(slot *sidecarSlot, kind, turnID, sessionID, role, sourceID string) SidecarEvent {
	return SidecarEvent{
		RunID: slot.runID, NodeAddr: slot.nodeAddr, Epoch: slot.epoch,
		Kind: kind, TurnID: turnID, SidecarSessionID: sessionID,
		SourceRole: role, SourceSessionID: sourceID,
		SessionRole: role, SessionID: sourceID,
		Timestamp: time.Now().UTC(),
	}
}

func (m *SidecarManager) publish(slot *sidecarSlot, event SidecarEvent) {
	if m == nil || m.eventSink == nil || slot == nil {
		return
	}
	event.RunID = slot.runID
	event.NodeAddr = slot.nodeAddr
	event.Epoch = slot.epoch
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now().UTC()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = m.eventSink.EmitSidecarEvent(ctx, event)
}

// sidecarStreamScrubber carries split-secret holdback across streamed chunks.
type sidecarStreamScrubber struct {
	strict   bool
	secrets  *secrets.StreamScrubber
	redactor streamPrefixScrubber
	pending  []byte
}

type streamPrefixScrubber interface {
	ScrubStreamPrefix(raw []byte, maxHoldback int) (string, []byte)
	ScrubStrictStreamPrefix(raw []byte, maxHoldback int) (string, []byte)
	Scrub(string) string
	ScrubStrict(string) string
}

func (s *sidecarSlot) newStreamScrubber(strict bool) *sidecarStreamScrubber {
	out := &sidecarStreamScrubber{strict: strict}
	if s == nil {
		return out
	}
	if s.secrets != nil {
		if strict {
			out.secrets = s.secrets.StrictStream()
		} else {
			out.secrets = s.secrets.Stream()
		}
	} else if s.redactor != nil {
		out.redactor = s.redactor
	}
	return out
}

func (s *sidecarStreamScrubber) Write(chunk []byte) string {
	if s == nil {
		return string(chunk)
	}
	if s.secrets != nil {
		return s.secrets.Write(chunk)
	}
	if s.redactor == nil {
		return string(chunk)
	}
	s.pending = append(s.pending, chunk...)
	var emitted string
	var remaining []byte
	if s.strict {
		emitted, remaining = s.redactor.ScrubStrictStreamPrefix(s.pending, secrets.StreamWindowBytes)
	} else {
		emitted, remaining = s.redactor.ScrubStreamPrefix(s.pending, secrets.StreamWindowBytes)
	}
	s.pending = append([]byte(nil), remaining...)
	return emitted
}

func (s *sidecarStreamScrubber) Flush() string {
	if s == nil {
		return ""
	}
	if s.secrets != nil {
		return s.secrets.Flush()
	}
	if len(s.pending) == 0 {
		return ""
	}
	out := string(s.pending)
	s.pending = nil
	if s.redactor == nil {
		return out
	}
	if s.strict {
		return s.redactor.ScrubStrict(out)
	}
	return s.redactor.Scrub(out)
}
