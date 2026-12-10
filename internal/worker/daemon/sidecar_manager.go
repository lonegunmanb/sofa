package daemon

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	harnessruntime "github.com/lonegunmanb/sofa/internal/harness/runtime"
	"github.com/lonegunmanb/sofa/internal/redact"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
)

// SidecarSession is one open read-only forked harness session a SidecarManager drives.
type SidecarSession interface {
	// ID returns the plugin session id of the sidecar.
	ID() string
	// RunTurn streams one answer from the forked session.
	RunTurn(ctx context.Context, prompt string, onEvent func(harnessruntime.Event)) (harnessruntime.TurnSummary, error)
	// Close tears the session and its plugin process/container down. It must be idempotent.
	Close(ctx context.Context) error
}

// SidecarOpener forks a live harness session into a read-only sidecar. The production
// implementation wraps runner.SidecarExecutor; tests inject a fake.
type SidecarOpener interface {
	Open(ctx context.Context, rec runner.LiveSessionRecord) (SidecarSession, error)
}

// executorSidecarOpener adapts runner.SidecarExecutor to the SidecarOpener seam.
type executorSidecarOpener struct {
	executor *runner.SidecarExecutor
}

func (o executorSidecarOpener) Open(ctx context.Context, rec runner.LiveSessionRecord) (SidecarSession, error) {
	if o.executor == nil {
		return nil, errors.New("worker daemon: sidecar executor is not configured")
	}
	sess, err := o.executor.Open(ctx, rec)
	if err != nil {
		return nil, err
	}
	return &executorSidecarSession{sess: sess}, nil
}

// executorSidecarSession adapts *runner.SidecarSession to SidecarSession.
type executorSidecarSession struct {
	sess *runner.SidecarSession
}

func (s *executorSidecarSession) ID() string {
	if s == nil || s.sess == nil {
		return ""
	}
	return s.sess.ID()
}

func (s *executorSidecarSession) RunTurn(ctx context.Context, prompt string, onEvent func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
	if s == nil || s.sess == nil {
		return harnessruntime.TurnSummary{}, errors.New("worker daemon: sidecar session is not open")
	}
	session := s.sess.Session()
	if session == nil {
		return harnessruntime.TurnSummary{}, errors.New("worker daemon: sidecar session is not open")
	}
	return session.RunTurn(ctx, prompt, onEvent)
}

func (s *executorSidecarSession) Close(ctx context.Context) error {
	if s == nil || s.sess == nil {
		return nil
	}
	return s.sess.Close(ctx)
}

// SidecarManagerOptions configures a SidecarManager.
type SidecarManagerOptions struct {
	// PubSub publishes the sidecar streaming events. Nil disables publishing.
	PubSub PubSubPublisher
	// PubSubName is the Dapr PubSub component the events are published to.
	PubSubName string
	// Opener forks the sidecar session. Nil uses the production runner.SidecarExecutor.
	Opener SidecarOpener
	// TurnTimeout bounds one sidecar turn; zero uses DefaultSidecarTurnTimeout.
	TurnTimeout time.Duration
	// IdleTimeout reclaims an idle sidecar session; zero uses DefaultSidecarIdleTimeout.
	IdleTimeout time.Duration
	// LifecycleTimeout bounds one preemption or cleanup handshake; zero uses
	// DefaultSidecarLifecycleTimeout.
	LifecycleTimeout time.Duration
	// StreamHoldback caps the streaming redaction hold-back window; zero uses
	// DefaultSidecarStreamHoldback.
	StreamHoldback int
}

// SidecarNodeRegistration registers one live node execution with the sidecar manager.
type SidecarNodeRegistration struct {
	RunID    string
	NodeAddr string
	Epoch    int64
	// Context is the node execution context: cancelling it stops every sidecar turn of the node.
	Context context.Context
	// Sessions holds the forkable live harness sessions of the node.
	Sessions *runner.LiveSessionRegistry
	// Redactor scrubs the sidecar question, answer and error text.
	Redactor *redact.Redactor
}

// SidecarManager owns the single read-only sidecar session of every running node execution. It
// indexes slots by (run_id, node_addr, epoch), serialises each slot's lifecycle transitions on a
// per-slot opMu, and streams the conversation to SidecarEventsTopic only.
type SidecarManager struct {
	pubsub           PubSubPublisher
	pubsubName       string
	opener           SidecarOpener
	turnTimeout      time.Duration
	idleTimeout      time.Duration
	lifecycleTimeout time.Duration
	streamHoldback   int

	mu    sync.Mutex
	nodes map[string]*sidecarSlot
}

// NewSidecarManager builds a manager. A nil PubSub keeps the manager fully functional; it simply
// publishes nothing.
func NewSidecarManager(opts SidecarManagerOptions) *SidecarManager {
	m := &SidecarManager{
		pubsub:           opts.PubSub,
		pubsubName:       strings.TrimSpace(opts.PubSubName),
		opener:           opts.Opener,
		turnTimeout:      opts.TurnTimeout,
		idleTimeout:      opts.IdleTimeout,
		lifecycleTimeout: opts.LifecycleTimeout,
		streamHoldback:   opts.StreamHoldback,
		nodes:            make(map[string]*sidecarSlot),
	}
	if m.pubsubName == "" {
		m.pubsubName = PubSubComponentName
	}
	if m.opener == nil {
		m.opener = executorSidecarOpener{executor: &runner.SidecarExecutor{}}
	}
	if m.turnTimeout <= 0 {
		m.turnTimeout = DefaultSidecarTurnTimeout
	}
	if m.idleTimeout <= 0 {
		m.idleTimeout = DefaultSidecarIdleTimeout
	}
	if m.lifecycleTimeout <= 0 {
		m.lifecycleTimeout = DefaultSidecarLifecycleTimeout
	}
	if m.streamHoldback <= 0 {
		m.streamHoldback = DefaultSidecarStreamHoldback
	}
	return m
}

// sidecarClaim is the reservation a running ask holds on its slot. It is taken before the costly
// container handshake so a concurrent same-role ask is rejected instead of starting a second
// container, and it is cancellable so a preemption stops the handshake or the turn immediately.
type sidecarClaim struct {
	done   chan struct{}
	cancel context.CancelFunc
	role   string
	turnID string
}

// sidecarOpened reports the outcome of the fork handshake to the caller of Ask.
type sidecarOpened struct {
	sessionID string
	role      string
	sourceID  string
	err       error
}

// sidecarSlot is the sidecar state of one (run_id, node_addr, epoch) node execution.
type sidecarSlot struct {
	runID    string
	nodeAddr string
	epoch    int64
	ctx      context.Context
	sessions *runner.LiveSessionRegistry
	redactor *redact.Redactor

	// opMu serialises every lifecycle transition (fork, preempt, idle reclaim, cleanup). It is a
	// channel so a caller acquires it with a bounded, cancellable wait.
	opMu chan struct{}

	mu       sync.Mutex
	claim    *sidecarClaim
	session  SidecarSession
	role     string
	sourceID string
	turns    []SidecarTurnRecord
	idleSeq  uint64
	idle     *time.Timer
	removed  bool
}

func (s *sidecarSlot) key() string {
	return nodeTaskKey(s.runID, s.nodeAddr, uint64(s.epoch))
}

// sidecarSlotKey builds the manager index key of one node execution.
func sidecarSlotKey(runID, nodeAddr string, epoch int64) string {
	return nodeTaskKey(strings.TrimSpace(runID), strings.TrimSpace(nodeAddr), uint64(epoch))
}

func (s *sidecarSlot) acquireOp(ctx context.Context) error {
	select {
	case s.opMu <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *sidecarSlot) releaseOp() { <-s.opMu }

func (s *sidecarSlot) stopIdleLocked() bool {
	if s.idle == nil {
		return false
	}
	s.idle.Stop()
	s.idle = nil
	return true
}

func (s *sidecarSlot) busyRole() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.claim == nil {
		return "", false
	}
	return s.claim.role, true
}

// RegisterNode registers one live node execution. Registering the same identity twice replaces the
// previous slot after tearing its session down, so a restarted node never inherits a sidecar.
func (m *SidecarManager) RegisterNode(reg SidecarNodeRegistration) {
	runID := strings.TrimSpace(reg.RunID)
	nodeAddr := strings.TrimSpace(reg.NodeAddr)
	if m == nil || runID == "" || nodeAddr == "" {
		return
	}
	ctx := reg.Context
	if ctx == nil {
		ctx = context.Background()
	}
	redactor := reg.Redactor
	if redactor == nil {
		redactor = redact.New(nil)
	}
	slot := &sidecarSlot{
		runID:    runID,
		nodeAddr: nodeAddr,
		epoch:    reg.Epoch,
		ctx:      ctx,
		sessions: reg.Sessions,
		redactor: redactor,
		opMu:     make(chan struct{}, 1),
	}

	m.mu.Lock()
	if m.nodes == nil {
		m.nodes = make(map[string]*sidecarSlot)
	}
	previous := m.nodes[slot.key()]
	m.nodes[slot.key()] = slot
	m.mu.Unlock()

	if previous != nil {
		m.shutdownSlot(previous)
	}
}

func (m *SidecarManager) slot(runID, nodeAddr string, epoch int64) *sidecarSlot {
	if m == nil {
		return nil
	}
	key := sidecarSlotKey(runID, nodeAddr, epoch)
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.nodes[key]
}

// Ask accepts one operator question and streams the answer over SidecarEventsTopic.
func (m *SidecarManager) Ask(ctx context.Context, req SidecarAskRequest) (SidecarAskResponse, error) {
	resp := SidecarAskResponse{}
	question := req.Question
	if strings.TrimSpace(question) == "" && strings.TrimSpace(req.LLMQuestion) == "" {
		return resp, newSidecarError(SidecarErrorInvalidArgument, ErrSidecarInvalidArgument, "question is required")
	}
	role, err := normalizeSidecarRequestRole(req.SessionRole)
	if err != nil {
		return resp, err
	}

	slot := m.slot(req.RunID, req.NodeAddr, req.Epoch)
	if slot == nil {
		return resp, newSidecarError(SidecarErrorNodeNotRunning, ErrSidecarNodeNotRunning)
	}

	// A same-role follow-up while a turn (or its very first handshake) is in flight is rejected
	// without touching opMu, so it can never queue a second container behind the first one.
	if !req.Reset && role != "" {
		if busyRole, busy := slot.busyRole(); busy && busyRole == role {
			return resp, newSidecarError(SidecarErrorBusy, ErrSidecarBusy)
		}
	}

	if ctx == nil {
		ctx = context.Background()
	}
	opCtx, cancel := context.WithTimeout(context.Background(), m.lifecycleTimeout)
	acquireErr := slot.acquireOp(opCtx)
	cancel()
	if acquireErr != nil {
		return resp, newSidecarError(SidecarErrorBusy, ErrSidecarBusy, "sidecar slot is busy")
	}
	claim, opened, claimErr := m.claimSlot(slot, role, req.Reset, question, req.LLMQuestion)
	slot.releaseOp()
	if claimErr != nil {
		return resp, claimErr
	}

	// The claim always reports its handshake outcome, so the wait is bounded by the turn timeout
	// and by the caller's own deadline; the caller is never left polling.
	select {
	case info := <-opened:
		if info.err != nil {
			return resp, info.err
		}
		resp.TurnID = claim.turnID
		resp.SidecarSessionID = info.sessionID
		resp.SourceRole = info.role
		resp.SourceSessionID = info.sourceID
		return resp, nil
	case <-claim.done:
		return resp, newSidecarError(SidecarErrorBusy, ErrSidecarBusy, "sidecar fork was cancelled")
	case <-ctx.Done():
		claim.cancel()
		return resp, newSidecarError(SidecarErrorBusy, ErrSidecarBusy, "sidecar fork was cancelled")
	}
}

// Get projects the sidecar state of one node execution. An unregistered node reports
// {running:false, supported:false, roles:[]} instead of an error.
func (m *SidecarManager) Get(_ context.Context, req SidecarGetRequest) (SidecarGetResponse, error) {
	resp := SidecarGetResponse{Roles: []SidecarSessionStatus{}}
	slot := m.slot(req.RunID, req.NodeAddr, req.Epoch)
	if slot == nil {
		return resp, nil
	}

	var records []runner.LiveSessionRecord
	if slot.sessions != nil {
		records = slot.sessions.Snapshot()
	}

	slot.mu.Lock()
	activeRole := slot.role
	session := slot.session
	turns := make([]SidecarTurnRecord, len(slot.turns))
	copy(turns, slot.turns)
	slot.mu.Unlock()

	if session != nil {
		resp.Running = true
		resp.SessionID = session.ID()
		resp.ActiveRole = activeRole
	}
	for _, rec := range records {
		if rec.SupportsSessionFork {
			resp.Supported = true
		}
		resp.Roles = append(resp.Roles, SidecarSessionStatus{
			SessionID:           rec.SessionID,
			Role:                rec.Role,
			SupportsSessionFork: rec.SupportsSessionFork,
			Active:              activeRole != "" && rec.Role == activeRole,
		})
	}
	if len(turns) > 0 {
		resp.Turns = turns
	}
	return resp, nil
}

// Reset tears the node's live sidecar session down. An unregistered node or an idle slot reports
// {closed:false} with no error.
func (m *SidecarManager) Reset(_ context.Context, req SidecarResetRequest) (SidecarResetResponse, error) {
	slot := m.slot(req.RunID, req.NodeAddr, req.Epoch)
	if slot == nil {
		return SidecarResetResponse{}, nil
	}
	opCtx, cancel := context.WithTimeout(context.Background(), m.lifecycleTimeout)
	defer cancel()
	if err := slot.acquireOp(opCtx); err != nil {
		return SidecarResetResponse{}, newSidecarError(SidecarErrorBusy, ErrSidecarBusy, "sidecar slot is busy")
	}
	closed := m.preemptSlot(slot)
	slot.releaseOp()
	return SidecarResetResponse{Closed: closed}, nil
}

// CleanupNode tears one node execution's sidecar down. It is idempotent.
func (m *SidecarManager) CleanupNode(runID, nodeAddr string, epoch int64) {
	if m == nil {
		return
	}
	key := sidecarSlotKey(runID, nodeAddr, epoch)
	m.mu.Lock()
	slot := m.nodes[key]
	delete(m.nodes, key)
	m.mu.Unlock()
	if slot == nil {
		return
	}
	m.shutdownSlot(slot)
}

// CleanupAll tears every sidecar session down; it is used on Stop and on self-fencing so no
// container survives the process generation that owns it.
func (m *SidecarManager) CleanupAll() {
	if m == nil {
		return
	}
	m.mu.Lock()
	slots := make([]*sidecarSlot, 0, len(m.nodes))
	for key, slot := range m.nodes {
		slots = append(slots, slot)
		delete(m.nodes, key)
	}
	m.mu.Unlock()
	for _, slot := range slots {
		m.shutdownSlot(slot)
	}
}

// claimSlot reserves the slot for one turn and starts its background execution. The caller must
// hold opMu.
func (m *SidecarManager) claimSlot(slot *sidecarSlot, requestRole string, reset bool, question, llmQuestion string) (*sidecarClaim, <-chan sidecarOpened, error) {
	slot.mu.Lock()
	busy := slot.claim
	activeRole := slot.role
	attachedSourceID := slot.sourceID
	session := slot.session
	slot.mu.Unlock()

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
		return nil, nil, newSidecarError(SidecarErrorSessionNotFound, ErrSidecarSessionNotFound)
	}

	if busy != nil {
		if busy.role == role && !reset {
			return nil, nil, newSidecarError(SidecarErrorBusy, ErrSidecarBusy)
		}
		// One-step preemption: cancel the in-flight handshake/turn, wait for it to release what it
		// owns, and tear down the session it left attached. Preemption clears the attached session
		// and the transcript, so the slot state must be re-read before deciding whether to reuse.
		m.preemptSlot(slot)
		slot.mu.Lock()
		activeRole = slot.role
		attachedSourceID = slot.sourceID
		session = slot.session
		slot.mu.Unlock()
	}

	rec, err := m.resolveRecord(slot, role)
	if err != nil {
		return nil, nil, err
	}

	// Same-epoch continuity: keep the attached sidecar as long as it still serves the requested
	// role, even when the registry already reports a newer live session of that role.
	if reset || session == nil || activeRole != role {
		if session != nil {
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
				m.closeSession(slot, session, activeRole, attachedSourceID)
			}
		}
		session = nil
	}

	turn := SidecarTurnRecord{
		TurnID:          "sturn-" + uuid.NewString(),
		SourceRole:      role,
		SourceSessionID: rec.SessionID,
		Question:        slot.redactor.Scrub(question),
		Status:          SidecarTurnRunning,
		StartedAt:       time.Now().UTC(),
	}

	claimCtx, cancel := context.WithCancel(slot.ctx)
	claim := &sidecarClaim{
		done:   make(chan struct{}),
		cancel: cancel,
		role:   role,
		turnID: turn.TurnID,
	}
	opened := make(chan sidecarOpened, 1)

	slot.mu.Lock()
	slot.claim = claim
	slot.idleSeq++
	slot.stopIdleLocked()
	slot.turns = append(slot.turns, turn)
	slot.mu.Unlock()

	go m.runClaim(slot, claimCtx, claim, slot.redactor, opened, sidecarClaimPlan{
		role:        role,
		record:      rec,
		question:    question,
		llmQuestion: llmQuestion,
		turn:        turn,
		session:     session,
		holdback:    m.streamHoldback,
	})
	return claim, opened, nil
}

// sidecarClaimPlan carries the immutable inputs of one claim into its background execution.
type sidecarClaimPlan struct {
	role        string
	record      runner.LiveSessionRecord
	question    string
	llmQuestion string
	turn        SidecarTurnRecord
	// session is the attached session of a reuse claim; nil forks a fresh one.
	session  SidecarSession
	holdback int
}

// runClaim forks (when needed) and executes one turn, then settles the slot. It is the only owner
// of everything it creates, so a preemptor never closes a session this goroutine created and this
// goroutine never closes a session a preemptor detached.
func (m *SidecarManager) runClaim(slot *sidecarSlot, claimCtx context.Context, claim *sidecarClaim, redactor *redact.Redactor, opened chan<- sidecarOpened, plan sidecarClaimPlan) {
	defer close(claim.done)

	turnCtx, cancel := context.WithTimeout(claimCtx, m.turnTimeout)
	defer cancel()

	sess := plan.session
	if sess == nil {
		forked, err := m.opener.Open(turnCtx, plan.record)
		if err != nil {
			opened <- sidecarOpened{err: m.sidecarOpenError(err)}
			m.settle(slot, claim, plan.turn, "", SidecarTurnFailed, redactor.Scrub(err.Error()))
			return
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
		if !owned {
			m.closeSession(slot, forked, plan.role, plan.record.SessionID)
			if removed {
				opened <- sidecarOpened{err: newSidecarError(SidecarErrorNodeNotRunning, ErrSidecarNodeNotRunning)}
			} else {
				opened <- sidecarOpened{err: newSidecarError(SidecarErrorBusy, ErrSidecarBusy, "sidecar fork was preempted")}
			}
			m.settle(slot, claim, plan.turn, "", SidecarTurnFailed, "preempted")
			return
		}
		sess = forked
	}

	sessionID := sess.ID()
	opened <- sidecarOpened{sessionID: sessionID, role: plan.role, sourceID: plan.record.SessionID}
	m.publish(slot.sidecarEvent(SidecarEventTurnStarted, claim.turnID, sessionID, plan.role, plan.record.SessionID))

	answer := newSidecarRedactStream(redactor, plan.holdback)
	reasoning := newSidecarRedactStream(redactor, plan.holdback)
	onEvent := func(ev harnessruntime.Event) {
		switch ev.Kind {
		case harnessruntime.EventAssistantMessageDelta:
			if text, ok := answer.push(ev.Text); ok {
				m.publish(slot.sidecarEventWithText(SidecarEventDelta, claim.turnID, sessionID, text))
			}
		case harnessruntime.EventAssistantReasoningDelta:
			if text, ok := reasoning.push(ev.Text); ok {
				m.publish(slot.sidecarEventWithText(SidecarEventReasoningDelta, claim.turnID, sessionID, text))
			}
		case harnessruntime.EventToolExecutionStart:
			m.publish(slot.sidecarToolEvent(SidecarEventToolStart, claim.turnID, sessionID, ev))
		case harnessruntime.EventToolExecutionComplete:
			m.publish(slot.sidecarToolEvent(SidecarEventToolComplete, claim.turnID, sessionID, ev))
		}
	}

	prompt := plan.llmQuestion
	if strings.TrimSpace(prompt) == "" {
		prompt = plan.question
	}
	summary, runErr := sess.RunTurn(turnCtx, prompt, onEvent)

	// The sliding window always retains a tail; flush it before the terminal event so the streamed
	// text and the recorded answer agree.
	if text, ok := answer.flush(); ok {
		m.publish(slot.sidecarEventWithText(SidecarEventDelta, claim.turnID, sessionID, text))
	}
	if text, ok := reasoning.flush(); ok {
		m.publish(slot.sidecarEventWithText(SidecarEventReasoningDelta, claim.turnID, sessionID, text))
	}
	streamed := answer.answer()

	if runErr != nil {
		errText := redactor.Scrub(runErr.Error())
		m.publish(slot.sidecarEventWithText(SidecarEventTurnFailed, claim.turnID, sessionID, streamed).withError(errText))
		m.settle(slot, claim, plan.turn, sessionID, SidecarTurnFailed, errText)
	} else {
		final := redactor.Scrub(summary.FinalContent)
		if strings.TrimSpace(final) == "" {
			final = streamed
		}
		m.publish(slot.sidecarEventWithText(SidecarEventTurnCompleted, claim.turnID, sessionID, final))
		m.settle(slot, claim, plan.turn, sessionID, SidecarTurnCompleted, final)
	}
}

// sidecarOpenError maps a fork failure onto its business code.
func (m *SidecarManager) sidecarOpenError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, runner.ErrSidecarUnsupported):
		return newSidecarError(SidecarErrorUnsupported, ErrSidecarUnsupported)
	case errors.Is(err, runner.ErrSidecarSessionNotFound):
		return newSidecarError(SidecarErrorSessionNotFound, ErrSidecarSessionNotFound)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return newSidecarError(SidecarErrorBusy, ErrSidecarBusy, "sidecar fork was cancelled")
	default:
		return err
	}
}

// settle publishes the final turn record, releases the claim and re-arms the idle timer.
func (m *SidecarManager) settle(slot *sidecarSlot, claim *sidecarClaim, turn SidecarTurnRecord, sessionID, status, answer string) {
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
		// A preemptor already cleared the turn list; nothing to publish.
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

// reclaimIdle closes a session that stayed idle for the configured window.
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

// preemptSlot cancels and tears down whatever the slot owns right now. The caller must hold opMu,
// which is what guarantees two concurrent preemptions can never start two containers.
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

// shutdownSlot marks a slot removed and tears it down. Cleanup must never be skipped, so an
// opMu timeout falls back to an unguarded detach.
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

// forceDetach is the last-resort cleanup: it cancels the claim and closes the attached session
// without waiting for the claim goroutine, because the caller already exhausted its timeout.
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
	ctx, cancel := context.WithTimeout(context.Background(), m.lifecycleTimeout)
	_ = session.Close(ctx)
	cancel()
	event := slot.sidecarEvent(SidecarEventSessionClosed, "", sessionID, role, sourceID)
	m.publish(event)
}

func (m *SidecarManager) resolveRecord(slot *sidecarSlot, role string) (runner.LiveSessionRecord, error) {
	if slot.sessions == nil {
		return runner.LiveSessionRecord{}, newSidecarError(SidecarErrorSessionNotFound, ErrSidecarSessionNotFound)
	}
	rec, err := slot.sessions.Resolve(role)
	if err != nil {
		if errors.Is(err, runner.ErrSidecarSessionNotFound) {
			return runner.LiveSessionRecord{}, newSidecarError(SidecarErrorSessionNotFound, ErrSidecarSessionNotFound, "role %q", role)
		}
		return runner.LiveSessionRecord{}, err
	}
	if !rec.SupportsSessionFork {
		return runner.LiveSessionRecord{}, newSidecarError(SidecarErrorUnsupported, ErrSidecarUnsupported, "harness %q session %q", rec.HarnessName, rec.SessionID)
	}
	return rec, nil
}

func (m *SidecarManager) publish(event SidecarEvent) {
	if m == nil || m.pubsub == nil {
		return
	}
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now().UTC()
	}
	ctx, cancel := context.WithTimeout(context.Background(), sidecarPublishTimeout)
	defer cancel()
	_ = m.pubsub.PublishEvent(ctx, m.pubsubName, SidecarEventsTopic, event)
}

func (s *sidecarSlot) sidecarEvent(kind, turnID, sessionID, role, sourceID string) SidecarEvent {
	return SidecarEvent{
		RunID:            s.runID,
		NodeAddr:         s.nodeAddr,
		Epoch:            s.epoch,
		SidecarSessionID: sessionID,
		SourceRole:       role,
		SourceSessionID:  sourceID,
		TurnID:           turnID,
		Kind:             kind,
		Timestamp:        time.Now().UTC(),
	}
}

func (s *sidecarSlot) sidecarEventWithText(kind, turnID, sessionID, text string) SidecarEvent {
	event := s.sidecarEvent(kind, turnID, sessionID, "", "")
	event.Text = text
	return event
}

func (s *sidecarSlot) sidecarToolEvent(kind, turnID, sessionID string, ev harnessruntime.Event) SidecarEvent {
	event := s.sidecarEvent(kind, turnID, sessionID, "", "")
	event.ToolCallID = ev.ToolCallID
	event.ToolName = ev.ToolName
	return event
}

func normalizeSidecarRequestRole(role string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(role))
	switch normalized {
	case "":
		return "", nil
	case runner.SidecarRoleWork, runner.SidecarRoleQC:
		return normalized, nil
	default:
		return "", newSidecarError(SidecarErrorInvalidArgument, ErrSidecarInvalidArgument,
			"session_role %q must be %q or %q", role, runner.SidecarRoleWork, runner.SidecarRoleQC)
	}
}

// sidecarRedactStream applies the sliding-window redaction of one event stream. It retains the
// shortest tail that could still begin a registered secret so a secret split across two deltas is
// never published in cleartext.
type sidecarRedactStream struct {
	redactor *redact.Redactor
	holdback int
	pending  []byte
	text     strings.Builder
}

func newSidecarRedactStream(redactor *redact.Redactor, holdback int) *sidecarRedactStream {
	if holdback <= 0 {
		holdback = DefaultSidecarStreamHoldback
	}
	return &sidecarRedactStream{redactor: redactor, holdback: holdback}
}

func (s *sidecarRedactStream) push(chunk string) (string, bool) {
	if s == nil || chunk == "" {
		return "", false
	}
	s.pending = append(s.pending, chunk...)
	out, rest := s.redactor.ScrubStreamChunk(s.pending, s.holdback)
	s.pending = rest
	if out == "" {
		return "", false
	}
	s.text.WriteString(out)
	return out, true
}

func (s *sidecarRedactStream) flush() (string, bool) {
	if s == nil || len(s.pending) == 0 {
		return "", false
	}
	out := s.redactor.Scrub(string(s.pending))
	s.pending = nil
	if out == "" {
		return "", false
	}
	s.text.WriteString(out)
	return out, true
}

func (s *sidecarRedactStream) answer() string {
	if s == nil {
		return ""
	}
	return s.text.String()
}

func (e SidecarEvent) withError(errText string) SidecarEvent {
	e.Error = errText
	return e
}
