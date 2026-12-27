package runner

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

type sidecarClaim struct {
	done     chan struct{}
	doneOnce sync.Once
	ctx      context.Context
	cancel   context.CancelFunc
	role     string
	turnID   string
	sourceID string
	session  SidecarSessionHandle
	opened   bool
}

func (c *sidecarClaim) finish() {
	if c != nil {
		if c.cancel != nil {
			c.cancel()
		}
		c.doneOnce.Do(func() { close(c.done) })
	}
}

// bindSidecarContext binds a sidecar reservation to both the task lifetime and the interaction
// lifetime. Cancelling either parent cancels the in-flight fork and turn promptly.
func bindSidecarContext(taskCtx, interactionCtx context.Context) (context.Context, context.CancelFunc) {
	if taskCtx == nil {
		taskCtx = context.Background()
	}
	ctx, cancel := context.WithCancel(taskCtx)
	if interactionCtx == nil {
		return ctx, cancel
	}
	if interactionCtx.Err() != nil {
		cancel()
		return ctx, cancel
	}
	stop := context.AfterFunc(interactionCtx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

type sidecarTask struct {
	taskID   string
	runID    string
	nodeAddr string
	epoch    int64
	ctx      context.Context
	sessions *LiveSessionRegistry
	secrets  nibexecutor.SecretAccess

	opMu chan struct{}

	mu         sync.Mutex
	claim      *sidecarClaim
	session    SidecarSessionHandle
	role       string
	sourceID   string
	turns      []SidecarTurnRecord
	sessionSeq uint64
	idleSeq    uint64
	idle       *time.Timer
	removed    bool
}

// SidecarEventSink publishes automatic sidecar lifecycle events (idle close, task teardown, and
// E-Stop cleanup) on the lifetime-independent sofa.node.sidecar PubSub topic.
type SidecarEventSink interface {
	EmitSidecarEvent(ctx context.Context, event SidecarEvent) error
}

// NibSidecarEventSink adapts the runner sidecar event type to the nib worker event sink used by
// the production Dapr PubSub publisher.
type NibSidecarEventSink struct {
	Sink nibworker.SidecarEventSink
}

// EmitSidecarEvent converts and forwards one runner sidecar event to the wrapped nib sink.
func (s NibSidecarEventSink) EmitSidecarEvent(ctx context.Context, event SidecarEvent) error {
	if s.Sink == nil {
		return nil
	}
	return s.Sink.EmitSidecarEvent(ctx, nibworker.SidecarEvent{
		RunID:            event.RunID,
		NodeAddr:         event.NodeAddr,
		Epoch:            event.Epoch,
		Kind:             event.Kind,
		TurnID:           event.TurnID,
		SidecarSessionID: event.SidecarSessionID,
		SourceRole:       event.SourceRole,
		SourceSessionID:  event.SourceSessionID,
		SessionRole:      event.SourceRole,
		SessionID:        event.SourceSessionID,
		ToolCallID:       event.ToolCallID,
		ToolName:         event.ToolName,
		Text:             event.Text,
		Error:            event.Error,
		Timestamp:        event.Timestamp,
	})
}

// SidecarManager owns the read-only sidecar sessions of every running task, indexed by task ID.
type SidecarManager struct {
	opener    SidecarOpener
	eventSink SidecarEventSink

	turnTimeoutOverride      time.Duration
	idleTimeoutOverride      time.Duration
	lifecycleTimeoutOverride time.Duration
	idleAfterFunc            func(time.Duration, func()) *time.Timer

	mu    sync.Mutex
	tasks map[string]*sidecarTask
}

func (m *SidecarManager) openerOrDefault() SidecarOpener {
	if m != nil && m.opener != nil {
		return m.opener
	}
	return ClosedSidecarOpener{}
}

func (m *SidecarManager) turnTimeout() time.Duration {
	if m != nil && m.turnTimeoutOverride > 0 {
		return m.turnTimeoutOverride
	}
	return DefaultSidecarTurnTimeout
}

func (m *SidecarManager) idleTimeout() time.Duration {
	if m != nil && m.idleTimeoutOverride > 0 {
		return m.idleTimeoutOverride
	}
	return DefaultSidecarIdleTimeout
}

func (m *SidecarManager) lifecycleTimeout() time.Duration {
	if m != nil && m.lifecycleTimeoutOverride > 0 {
		return m.lifecycleTimeoutOverride
	}
	return DefaultSidecarLifecycleTimeout
}

func (m *SidecarManager) publishEvent(event SidecarEvent) {
	if m == nil || m.eventSink == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = m.eventSink.EmitSidecarEvent(ctx, event)
}

func (m *SidecarManager) automaticEmit(event SidecarEvent) error {
	m.publishEvent(event)
	return nil
}

// RegisterTask binds a running task's live session registry and secret access to the manager.
func (m *SidecarManager) RegisterTask(
	taskID, runID, nodeAddr string,
	epoch int64,
	taskCtx context.Context,
	sessions *LiveSessionRegistry,
	secretAccess nibexecutor.SecretAccess,
) {
	if m == nil || strings.TrimSpace(taskID) == "" {
		return
	}
	if taskCtx == nil {
		taskCtx = context.Background()
	}
	task := &sidecarTask{
		taskID:   taskID,
		runID:    runID,
		nodeAddr: nodeAddr,
		epoch:    epoch,
		ctx:      taskCtx,
		sessions: sessions,
		secrets:  secretAccess,
		opMu:     make(chan struct{}, 1),
	}
	m.mu.Lock()
	if m.tasks == nil {
		m.tasks = make(map[string]*sidecarTask)
	}
	previous := m.tasks[taskID]
	m.tasks[taskID] = task
	m.mu.Unlock()
	if previous != nil {
		m.shutdownTask(previous)
	}
}

func (m *SidecarManager) lookupTask(taskID string) *sidecarTask {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tasks[taskID]
}

func (m *SidecarManager) detachTask(taskID string) *sidecarTask {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	task := m.tasks[taskID]
	delete(m.tasks, taskID)
	m.mu.Unlock()
	return task
}

// UnregisterTask closes the task's sidecar synchronously and cancels any active turn.
func (m *SidecarManager) UnregisterTask(taskID string) {
	task := m.detachTask(taskID)
	if task != nil {
		m.shutdownTask(task)
	}
}

func (t *sidecarTask) acquireOp(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case t.opMu <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (t *sidecarTask) releaseOp() { <-t.opMu }

func normalizeSidecarRedaction(value string) string {
	return strings.ReplaceAll(value, "[redacted]", "[REDACTED]")
}

func (t *sidecarTask) scrubStrict(value string) string {
	if t == nil || value == "" || t.secrets == nil {
		return value
	}
	if strict, ok := t.secrets.(nibexecutor.SecretStrictScrubber); ok {
		return normalizeSidecarRedaction(strict.ScrubStrict(value))
	}
	return normalizeSidecarRedaction(t.secrets.Scrub(value))
}

func (t *sidecarTask) stopIdleLocked() {
	if t.idle != nil {
		t.idle.Stop()
		t.idle = nil
	}
	t.idleSeq++
}

func (t *sidecarTask) detachLocked() (SidecarSessionHandle, string, string, string) {
	claim := t.claim
	session := t.session
	role := t.role
	sourceID := t.sourceID
	turnID := ""
	if claim != nil {
		turnID = claim.turnID
	}
	t.claim = nil
	t.session = nil
	t.role = ""
	t.sourceID = ""
	t.turns = nil
	t.sessionSeq++
	t.stopIdleLocked()
	return session, role, sourceID, turnID
}

func (m *SidecarManager) closeSession(
	task *sidecarTask,
	session SidecarSessionHandle,
	role, sourceID, turnID string,
	emit func(SidecarEvent) error,
) bool {
	if session == nil {
		return false
	}
	sessionID := session.ID()
	m.closeStaleSession(session)
	if emit != nil {
		event := task.event(SidecarEventSessionClosed, turnID, sessionID, role, sourceID)
		_ = emit(event)
	}
	return true
}

func (m *SidecarManager) closeStaleSession(session SidecarSessionHandle) {
	if session == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), m.lifecycleTimeout())
	_ = session.Close(ctx)
	cancel()
}

func (m *SidecarManager) shutdownTask(task *sidecarTask) {
	if task == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), m.lifecycleTimeout())
	acquireErr := task.acquireOp(ctx)
	cancel()
	if acquireErr != nil {
		m.forceShutdownTask(task)
		return
	}
	defer task.releaseOp()
	m.shutdownTaskLocked(task)
}

func (m *SidecarManager) shutdownTaskLocked(task *sidecarTask) {
	task.mu.Lock()
	task.removed = true
	claim := task.claim
	session, role, sourceID, turnID := task.detachLocked()
	task.mu.Unlock()
	if claim != nil {
		claim.cancel()
		m.awaitClaim(claim)
	}
	m.closeSession(task, session, role, sourceID, turnID, m.automaticEmit)
}

func (m *SidecarManager) forceShutdownTask(task *sidecarTask) {
	task.mu.Lock()
	task.removed = true
	claim := task.claim
	session, role, sourceID, turnID := task.detachLocked()
	task.mu.Unlock()
	if claim != nil {
		claim.cancel()
	}
	m.closeSession(task, session, role, sourceID, turnID, m.automaticEmit)
}

func (m *SidecarManager) awaitClaim(claim *sidecarClaim) {
	if claim == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), m.lifecycleTimeout())
	defer cancel()
	select {
	case <-claim.done:
	case <-ctx.Done():
	}
}

type sidecarSnapshotRef struct {
	taskID  string
	task    *sidecarTask
	claim   *sidecarClaim
	session SidecarSessionHandle
}

// SnapshotCleanup captures the exact in-flight sidecar sessions at E-Stop time. The returned
// closure only closes those captured sessions and never touches sessions created afterwards.
func (m *SidecarManager) SnapshotCleanup() func(context.Context) int {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	refs := make([]sidecarSnapshotRef, 0, len(m.tasks))
	for taskID, task := range m.tasks {
		task.mu.Lock()
		ref := sidecarSnapshotRef{taskID: taskID, task: task, claim: task.claim, session: task.session}
		task.mu.Unlock()
		refs = append(refs, ref)
	}
	m.mu.Unlock()
	return func(ctx context.Context) int {
		if ctx == nil {
			ctx = context.Background()
		}
		closed := 0
		for _, ref := range refs {
			if m.cleanupSnapshotRef(ctx, ref) {
				closed++
			}
		}
		return closed
	}
}

func (m *SidecarManager) cleanupSnapshotRef(ctx context.Context, ref sidecarSnapshotRef) bool {
	if m.lookupTask(ref.taskID) != ref.task {
		return false
	}
	if err := ref.task.acquireOp(ctx); err != nil {
		return false
	}
	defer ref.task.releaseOp()
	ref.task.mu.Lock()
	if ref.task.removed || !snapshotRefMatchesLocked(ref) {
		ref.task.mu.Unlock()
		return false
	}
	claim := ref.task.claim
	session, role, sourceID, turnID := ref.task.detachLocked()
	ref.task.mu.Unlock()
	if claim != nil {
		claim.cancel()
		m.awaitClaim(claim)
	}
	return m.closeSession(ref.task, session, role, sourceID, turnID, m.automaticEmit)
}

func snapshotRefMatchesLocked(ref sidecarSnapshotRef) bool {
	task := ref.task
	if ref.claim != nil && task.claim == ref.claim {
		return true
	}
	if task.claim != nil {
		return false
	}
	if ref.session != nil && task.session == ref.session {
		return true
	}
	return ref.claim != nil && ref.claim.session != nil && task.session == ref.claim.session
}

// CloseAll closes every live sidecar session and returns how many sessions were closed.
func (m *SidecarManager) CloseAll(ctx context.Context) int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	tasks := make([]*sidecarTask, 0, len(m.tasks))
	for taskID, task := range m.tasks {
		tasks = append(tasks, task)
		delete(m.tasks, taskID)
	}
	m.mu.Unlock()
	closed := 0
	for _, task := range tasks {
		if m.closeTaskWithContext(ctx, task) {
			closed++
		}
	}
	return closed
}

func (m *SidecarManager) closeTaskWithContext(ctx context.Context, task *sidecarTask) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := task.acquireOp(ctx); err != nil {
		task.mu.Lock()
		task.removed = true
		claim := task.claim
		session, role, sourceID, turnID := task.detachLocked()
		task.mu.Unlock()
		if claim != nil {
			claim.cancel()
		}
		return m.closeSession(task, session, role, sourceID, turnID, m.automaticEmit)
	}
	defer task.releaseOp()
	task.mu.Lock()
	task.removed = true
	claim := task.claim
	session, role, sourceID, turnID := task.detachLocked()
	task.mu.Unlock()
	if claim != nil {
		claim.cancel()
		m.awaitClaim(claim)
	}
	return m.closeSession(task, session, role, sourceID, turnID, m.automaticEmit)
}

func validateSidecarRole(role string) (string, error) {
	role = NormalizeSidecarRole(role)
	if role != "" && role != SidecarRoleWork && role != SidecarRoleQC {
		return "", NewSidecarError(SidecarErrorInvalidArgument, ErrSidecarInvalidArgument, "session_role must be work or qc")
	}
	return role, nil
}

func (m *SidecarManager) validateAskRequest(task *sidecarTask, req SidecarAskRequest) error {
	if strings.TrimSpace(req.Question) == "" && strings.TrimSpace(req.LLMQuestion) == "" {
		return NewSidecarError(SidecarErrorInvalidArgument, ErrSidecarInvalidArgument, "question is required")
	}
	if _, err := validateSidecarRole(req.SessionRole); err != nil {
		return err
	}
	if req.RunID != "" && task.runID != "" && req.RunID != task.runID {
		return NewSidecarError(SidecarErrorNodeNotRunning, ErrSidecarNodeNotRunning)
	}
	if req.NodeAddr != "" && task.nodeAddr != "" && req.NodeAddr != task.nodeAddr {
		return NewSidecarError(SidecarErrorNodeNotRunning, ErrSidecarNodeNotRunning)
	}
	if req.Epoch != 0 && task.epoch != 0 && req.Epoch != task.epoch {
		return NewSidecarError(SidecarErrorNodeNotRunning, ErrSidecarNodeNotRunning)
	}
	return nil
}

func (m *SidecarManager) resolveRole(task *sidecarTask, reqRole string) string {
	if reqRole != "" {
		return reqRole
	}
	task.mu.Lock()
	defer task.mu.Unlock()
	if task.claim != nil {
		return task.claim.role
	}
	if task.role != "" {
		return task.role
	}
	if task.sessions != nil {
		return task.sessions.ActiveRole()
	}
	return ""
}

func (m *SidecarManager) resolveRecord(task *sidecarTask, role string) (LiveSessionRecord, error) {
	if role == "" || task.sessions == nil {
		return LiveSessionRecord{}, NewSidecarError(SidecarErrorSessionNotFound, ErrSidecarSessionNotFound)
	}
	rec, err := task.sessions.Resolve(role)
	if err != nil {
		return LiveSessionRecord{}, NewSidecarError(SidecarErrorSessionNotFound, ErrSidecarSessionNotFound, err.Error())
	}
	if !rec.SupportsSessionFork {
		return LiveSessionRecord{}, NewSidecarError(SidecarErrorUnsupported, ErrSidecarUnsupported, "harness %q session %q", rec.HarnessName, rec.SessionID)
	}
	return rec, nil
}

func (m *SidecarManager) preemptLocked(task *sidecarTask, emit func(SidecarEvent) error) error {
	task.mu.Lock()
	claim := task.claim
	session, role, sourceID, turnID := task.detachLocked()
	task.mu.Unlock()
	if claim != nil {
		claim.cancel()
		m.awaitClaim(claim)
	}
	if session != nil {
		if emit != nil {
			event := task.event(SidecarEventSessionClosed, turnID, session.ID(), role, sourceID)
			if err := emit(event); err != nil {
				m.closeSession(task, session, role, sourceID, turnID, nil)
				return err
			}
		}
		m.closeSession(task, session, role, sourceID, turnID, nil)
	}
	return nil
}

type scrubbedSidecarCause struct {
	message string
	cause   error
}

func (e *scrubbedSidecarCause) Error() string { return e.message }

func (e *scrubbedSidecarCause) Unwrap() error { return e.cause }

func scrubSidecarError(task *sidecarTask, err error) error {
	if err == nil {
		return nil
	}
	original := err.Error()
	scrubbed := task.scrubStrict(original)
	if scrubbed == original {
		return err
	}
	var biz *SidecarBusinessError
	if errors.As(err, &biz) && biz != nil {
		return &SidecarBusinessError{
			code: biz.code,
			err:  &scrubbedSidecarCause{message: scrubbed, cause: biz.err},
		}
	}
	return &scrubbedSidecarCause{message: scrubbed, cause: err}
}

func (m *SidecarManager) openSession(task *sidecarTask, rec LiveSessionRecord, claimCtx context.Context) (SidecarSessionHandle, error) {
	if claimCtx == nil {
		claimCtx = task.ctx
	}
	ctx, cancel := context.WithTimeout(claimCtx, m.lifecycleTimeout())
	defer cancel()
	session, err := m.openerOrDefault().Open(ctx, rec)
	if err != nil {
		return nil, scrubSidecarError(task, mapSidecarManagerOpenError(err))
	}
	if session == nil {
		return nil, NewSidecarError(SidecarErrorInternal, errors.New("sidecar opener returned no session"))
	}
	return session, nil
}

func mapSidecarManagerOpenError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := SidecarErrorCode(err); ok {
		return err
	}
	switch {
	case errors.Is(err, ErrSidecarUnsupported):
		return NewSidecarError(SidecarErrorUnsupported, ErrSidecarUnsupported)
	case errors.Is(err, ErrSidecarSessionNotFound):
		return NewSidecarError(SidecarErrorSessionNotFound, ErrSidecarSessionNotFound)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return NewSidecarError(SidecarErrorBusy, ErrSidecarBusy, "sidecar fork was cancelled")
	default:
		return err
	}
}

func (m *SidecarManager) AskStream(
	ctx context.Context,
	taskID string,
	req SidecarAskRequest,
	emit func(SidecarEvent) error,
) (SidecarAskResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	task := m.lookupTask(taskID)
	if task == nil {
		return SidecarAskResponse{}, NewSidecarError(SidecarErrorNodeNotRunning, ErrSidecarNodeNotRunning)
	}
	if err := m.validateAskRequest(task, req); err != nil {
		return SidecarAskResponse{}, err
	}
	if err := task.acquireOp(ctx); err != nil {
		return SidecarAskResponse{}, NewSidecarError(SidecarErrorBusy, ErrSidecarBusy, "sidecar slot is busy")
	}
	prepared, err := m.prepareAskLocked(task, req, ctx, emit)
	task.releaseOp()
	if err != nil {
		return SidecarAskResponse{}, err
	}
	return m.runAsk(task, prepared, req, emit)
}

type sidecarPreparedAsk struct {
	claim   *sidecarClaim
	session SidecarSessionHandle
	rec     LiveSessionRecord
	turn    SidecarTurnRecord
	opened  bool
}

func (m *SidecarManager) prepareAskLocked(
	task *sidecarTask,
	req SidecarAskRequest,
	interactionCtx context.Context,
	emit func(SidecarEvent) error,
) (*sidecarPreparedAsk, error) {
	if m.lookupTask(task.taskID) != task {
		return nil, NewSidecarError(SidecarErrorNodeNotRunning, ErrSidecarNodeNotRunning)
	}
	reqRole, _ := validateSidecarRole(req.SessionRole)
	role := m.resolveRole(task, reqRole)
	task.mu.Lock()
	removed := task.removed
	claim := task.claim
	session := task.session
	activeRole := task.role
	task.mu.Unlock()
	if removed {
		return nil, NewSidecarError(SidecarErrorNodeNotRunning, ErrSidecarNodeNotRunning)
	}
	if claim != nil && claim.role == role && !req.Reset {
		return nil, NewSidecarError(SidecarErrorBusy, ErrSidecarBusy)
	}
	if claim != nil || (session != nil && (req.Reset || activeRole != role)) {
		if err := m.preemptLocked(task, emit); err != nil {
			return nil, err
		}
	}
	rec, err := m.resolveRecord(task, role)
	if err != nil {
		return nil, err
	}
	task.mu.Lock()
	session = task.session
	activeRole = task.role
	task.mu.Unlock()
	if session != nil && !req.Reset && activeRole == role {
		return m.prepareReuseLocked(task, role, rec, req, interactionCtx, session)
	}
	newClaim, err := m.reserveClaimLocked(task, role, rec, interactionCtx, true)
	if err != nil {
		return nil, err
	}
	return &sidecarPreparedAsk{claim: newClaim, rec: rec, opened: true}, nil
}

func (m *SidecarManager) prepareReuseLocked(
	task *sidecarTask,
	role string,
	rec LiveSessionRecord,
	req SidecarAskRequest,
	interactionCtx context.Context,
	session SidecarSessionHandle,
) (*sidecarPreparedAsk, error) {
	claim, err := m.reserveClaimLocked(task, role, rec, interactionCtx, false)
	if err != nil {
		return nil, err
	}
	turn, ok := m.attachSessionLocked(task, claim, session, rec, req)
	if !ok {
		ctxErr := claim.ctx.Err()
		m.releaseClaim(task, claim)
		claim.finish()
		m.armIdleTimer(task)
		if ctxErr != nil {
			return nil, mapSidecarManagerOpenError(ctxErr)
		}
		return nil, NewSidecarError(SidecarErrorBusy, ErrSidecarBusy)
	}
	return &sidecarPreparedAsk{claim: claim, session: session, rec: rec, turn: turn}, nil
}

func (m *SidecarManager) reserveClaimLocked(
	task *sidecarTask,
	role string,
	rec LiveSessionRecord,
	interactionCtx context.Context,
	opened bool,
) (*sidecarClaim, error) {
	claimCtx, cancel := bindSidecarContext(task.ctx, interactionCtx)
	claim := &sidecarClaim{
		done:     make(chan struct{}),
		ctx:      claimCtx,
		cancel:   cancel,
		role:     role,
		turnID:   "sturn-" + uuid.NewString(),
		sourceID: rec.SessionID,
		opened:   opened,
	}
	task.mu.Lock()
	if task.removed || task.claim != nil {
		task.mu.Unlock()
		cancel()
		return nil, NewSidecarError(SidecarErrorBusy, ErrSidecarBusy)
	}
	task.claim = claim
	task.stopIdleLocked()
	task.sessionSeq++
	task.mu.Unlock()
	return claim, nil
}

func (m *SidecarManager) attachSessionLocked(
	task *sidecarTask,
	claim *sidecarClaim,
	session SidecarSessionHandle,
	rec LiveSessionRecord,
	req SidecarAskRequest,
) (SidecarTurnRecord, bool) {
	turn := SidecarTurnRecord{
		TurnID:           claim.turnID,
		SidecarSessionID: session.ID(),
		SourceRole:       claim.role,
		SourceSessionID:  rec.SessionID,
		Question:         task.scrubStrict(req.Question),
		Status:           SidecarTurnRunning,
		StartedAt:        time.Now().UTC(),
	}
	task.mu.Lock()
	defer task.mu.Unlock()
	if task.removed || task.claim != claim || claim.ctx.Err() != nil {
		return SidecarTurnRecord{}, false
	}
	claim.session = session
	task.session = session
	task.role = claim.role
	task.sourceID = rec.SessionID
	task.turns = append(task.turns, turn)
	return turn, true
}

func (m *SidecarManager) releaseClaim(task *sidecarTask, claim *sidecarClaim) {
	if task == nil || claim == nil {
		return
	}
	task.mu.Lock()
	if task.claim == claim {
		task.claim = nil
	}
	task.mu.Unlock()
}

func (m *SidecarManager) completeOpen(
	task *sidecarTask,
	prepared *sidecarPreparedAsk,
	req SidecarAskRequest,
) error {
	claim := prepared.claim
	if ctxErr := claim.ctx.Err(); ctxErr != nil {
		m.releaseClaim(task, claim)
		return mapSidecarManagerOpenError(ctxErr)
	}
	session, err := m.openSession(task, prepared.rec, claim.ctx)
	if err != nil {
		m.releaseClaim(task, claim)
		return err
	}
	if ctxErr := claim.ctx.Err(); ctxErr != nil {
		m.closeStaleSession(session)
		m.releaseClaim(task, claim)
		return mapSidecarManagerOpenError(ctxErr)
	}
	turn, ok := m.attachSessionLocked(task, claim, session, prepared.rec, req)
	if !ok {
		m.closeStaleSession(session)
		m.releaseClaim(task, claim)
		if ctxErr := claim.ctx.Err(); ctxErr != nil {
			return mapSidecarManagerOpenError(ctxErr)
		}
		return NewSidecarError(SidecarErrorNodeNotRunning, ErrSidecarNodeNotRunning)
	}
	prepared.session = session
	prepared.turn = turn
	return nil
}

func (m *SidecarManager) runAsk(
	task *sidecarTask,
	prepared *sidecarPreparedAsk,
	req SidecarAskRequest,
	emit func(SidecarEvent) error,
) (SidecarAskResponse, error) {
	claim := prepared.claim
	defer claim.finish()
	if prepared.opened {
		if err := m.completeOpen(task, prepared, req); err != nil {
			return SidecarAskResponse{}, err
		}
	}
	resp := SidecarAskResponse{
		TurnID:           claim.turnID,
		SidecarSessionID: prepared.session.ID(),
		SourceRole:       claim.role,
		SourceSessionID:  prepared.rec.SessionID,
	}
	if ctxErr := claim.ctx.Err(); ctxErr != nil {
		m.abortBeforeStart(task, prepared)
		return resp, mapSidecarManagerOpenError(ctxErr)
	}
	started := task.event(SidecarEventTurnStarted, claim.turnID, prepared.session.ID(), claim.role, prepared.rec.SessionID)
	if emit != nil {
		if err := emit(started); err != nil {
			claim.cancel()
			if m.settleTask(task, claim, prepared.turn, prepared.session.ID(), SidecarTurnFailed, "", task.scrubStrict(err.Error())) {
				m.armIdleTimer(task)
			}
			return resp, err
		}
	}
	turnCtx, cancel := context.WithTimeout(claim.ctx, m.turnTimeout())
	defer cancel()
	return m.executeTurn(turnCtx, task, claim, prepared.session, prepared.rec, prepared.turn, req, resp, emit)
}

func (m *SidecarManager) abortBeforeStart(task *sidecarTask, prepared *sidecarPreparedAsk) {
	claim := prepared.claim
	task.mu.Lock()
	if task.claim != claim {
		task.mu.Unlock()
		return
	}
	task.claim = nil
	task.removeTurnLocked(claim.turnID)
	var stale SidecarSessionHandle
	if prepared.opened {
		stale = task.session
		task.session = nil
		task.role = ""
		task.sourceID = ""
		task.sessionSeq++
	}
	task.mu.Unlock()
	if stale != nil {
		m.closeStaleSession(stale)
		return
	}
	m.armIdleTimer(task)
}

func (m *SidecarManager) executeTurn(
	turnCtx context.Context,
	task *sidecarTask,
	claim *sidecarClaim,
	session SidecarSessionHandle,
	rec LiveSessionRecord,
	turn SidecarTurnRecord,
	req SidecarAskRequest,
	resp SidecarAskResponse,
	emit func(SidecarEvent) error,
) (SidecarAskResponse, error) {
	prompt := req.LLMQuestion
	if strings.TrimSpace(prompt) == "" {
		prompt = req.Question
	}
	answerScrubber := newSidecarStreamScrubber(task.secrets)
	reasoningScrubber := newSidecarStreamScrubber(task.secrets)
	defer answerScrubber.clear()
	defer reasoningScrubber.clear()
	var answer, reasoning strings.Builder
	var emitErr error
	onEvent := func(ev harnessruntime.Event) {
		if emitErr != nil {
			return
		}
		emitErr = m.handleTurnEvent(task, claim, session, answerScrubber, reasoningScrubber, &answer, &reasoning, ev, emit)
		if emitErr != nil {
			claim.cancel()
		}
	}
	summary, runErr := session.RunTurn(turnCtx, prompt, onEvent)
	if emitErr == nil {
		emitErr = flushTurnStreams(task, claim, session, answerScrubber, reasoningScrubber, &answer, &reasoning, emit)
	}
	if emitErr != nil {
		claim.cancel()
		if m.settleTask(task, claim, turn, session.ID(), SidecarTurnFailed, "", task.scrubStrict(emitErr.Error())) {
			m.armIdleTimer(task)
		}
		return resp, emitErr
	}
	if runErr != nil {
		errText := task.scrubStrict(runErr.Error())
		event := task.event(SidecarEventTurnFailed, claim.turnID, session.ID(), claim.role, rec.SessionID)
		event.Text = answer.String()
		event.Error = errText
		settled := m.settleTask(task, claim, turn, session.ID(), SidecarTurnFailed, "", errText)
		if emit != nil {
			emitErr = emit(event)
		}
		if settled {
			m.armIdleTimer(task)
		}
		if emitErr != nil {
			return resp, emitErr
		}
		return resp, nil
	}
	final := task.scrubStrict(summary.FinalContent)
	if strings.TrimSpace(final) == "" {
		final = answer.String()
	}
	event := task.event(SidecarEventTurnCompleted, claim.turnID, session.ID(), claim.role, rec.SessionID)
	event.Text = final
	settled := m.settleTask(task, claim, turn, session.ID(), SidecarTurnCompleted, final, "")
	if emit != nil {
		emitErr = emit(event)
	}
	if settled {
		m.armIdleTimer(task)
	}
	if emitErr != nil {
		return resp, emitErr
	}
	return resp, nil
}

func (m *SidecarManager) handleTurnEvent(
	task *sidecarTask,
	claim *sidecarClaim,
	session SidecarSessionHandle,
	answerScrubber, reasoningScrubber *sidecarStreamScrubber,
	answer, reasoning *strings.Builder,
	ev harnessruntime.Event,
	emit func(SidecarEvent) error,
) error {
	kind := mapHarnessEventKind(ev.Kind)
	if kind == "" {
		return nil
	}
	if kind == SidecarEventDelta || kind == SidecarEventReasoningDelta {
		scrubber, builder := answerScrubber, answer
		if kind == SidecarEventReasoningDelta {
			scrubber, builder = reasoningScrubber, reasoning
		}
		text := scrubber.write(ev.Text)
		if text == "" {
			return nil
		}
		builder.WriteString(text)
		event := task.event(kind, claim.turnID, session.ID(), claim.role, claim.sourceID)
		event.Text = text
		if emit != nil {
			return emit(event)
		}
		return nil
	}
	event := task.event(kind, claim.turnID, session.ID(), claim.role, claim.sourceID)
	event.Text = task.scrubStrict(ev.Text)
	event.Error = task.scrubStrict(ev.ErrorMessage)
	event.ToolCallID = task.scrubStrict(ev.ToolCallID)
	event.ToolName = task.scrubStrict(ev.ToolName)
	if emit != nil {
		return emit(event)
	}
	return nil
}

func flushTurnStreams(
	task *sidecarTask,
	claim *sidecarClaim,
	session SidecarSessionHandle,
	answerScrubber, reasoningScrubber *sidecarStreamScrubber,
	answer, reasoning *strings.Builder,
	emit func(SidecarEvent) error,
) error {
	if text := answerScrubber.flush(); text != "" {
		answer.WriteString(text)
		event := task.event(SidecarEventDelta, claim.turnID, session.ID(), claim.role, claim.sourceID)
		event.Text = text
		if emit != nil {
			if err := emit(event); err != nil {
				return err
			}
		}
	}
	if text := reasoningScrubber.flush(); text != "" {
		reasoning.WriteString(text)
		event := task.event(SidecarEventReasoningDelta, claim.turnID, session.ID(), claim.role, claim.sourceID)
		event.Text = text
		if emit != nil {
			if err := emit(event); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *SidecarManager) settleTask(
	task *sidecarTask,
	claim *sidecarClaim,
	turn SidecarTurnRecord,
	sessionID, status, answer, errText string,
) bool {
	completedAt := time.Now().UTC()
	turn.SidecarSessionID = sessionID
	turn.Status = status
	turn.CompletedAt = &completedAt
	if status == SidecarTurnFailed {
		turn.Error = errText
	} else {
		turn.Answer = answer
	}
	task.mu.Lock()
	defer task.mu.Unlock()
	if task.removed || task.claim != claim {
		return false
	}
	task.claim = nil
	for i := range task.turns {
		if task.turns[i].TurnID == turn.TurnID {
			task.turns[i] = turn
			break
		}
	}
	return true
}

func (t *sidecarTask) removeTurnLocked(turnID string) {
	for i := range t.turns {
		if t.turns[i].TurnID == turnID {
			t.turns = append(t.turns[:i], t.turns[i+1:]...)
			return
		}
	}
}

func (m *SidecarManager) armIdleTimer(task *sidecarTask) {
	if task == nil {
		return
	}
	task.mu.Lock()
	if task.removed || task.claim != nil || task.session == nil {
		task.mu.Unlock()
		return
	}
	task.stopIdleLocked()
	seq := task.idleSeq
	idleTimeout := m.idleTimeout()
	after := m.idleAfterFunc
	task.mu.Unlock()
	if after != nil {
		timer := after(idleTimeout, func() { m.reclaimIdle(task, seq) })
		task.mu.Lock()
		if task.idleSeq == seq && !task.removed && task.claim == nil && task.session != nil {
			task.idle = timer
		} else {
			timer.Stop()
		}
		task.mu.Unlock()
		return
	}
	task.mu.Lock()
	if task.idleSeq == seq && !task.removed && task.claim == nil && task.session != nil {
		task.idle = time.AfterFunc(idleTimeout, func() { m.reclaimIdle(task, seq) })
	}
	task.mu.Unlock()
}

func (m *SidecarManager) reclaimIdle(task *sidecarTask, seq uint64) {
	ctx, cancel := context.WithTimeout(context.Background(), m.lifecycleTimeout())
	defer cancel()
	if err := task.acquireOp(ctx); err != nil {
		return
	}
	defer task.releaseOp()
	task.mu.Lock()
	if task.removed || task.claim != nil || task.idleSeq != seq || task.session == nil {
		task.mu.Unlock()
		return
	}
	session, role, sourceID, turnID := task.detachLocked()
	task.mu.Unlock()
	m.closeSession(task, session, role, sourceID, turnID, m.automaticEmit)
}

func (t *sidecarTask) event(kind, turnID, sessionID, role, sourceID string) SidecarEvent {
	return SidecarEvent{
		RunID:            t.runID,
		NodeAddr:         t.nodeAddr,
		Epoch:            t.epoch,
		SidecarSessionID: sessionID,
		SourceRole:       role,
		SourceSessionID:  sourceID,
		TurnID:           turnID,
		Kind:             kind,
		Timestamp:        time.Now().UTC(),
	}
}

// Get returns a non-blocking read-only projection of the task's sidecar state.
func (m *SidecarManager) Get(_ context.Context, taskID string) (SidecarGetResponse, error) {
	resp := SidecarGetResponse{Roles: []SidecarSessionStatus{}}
	task := m.lookupTask(taskID)
	if task == nil {
		return resp, nil
	}
	task.mu.Lock()
	session := task.session
	role := task.role
	turns := append([]SidecarTurnRecord(nil), task.turns...)
	task.mu.Unlock()
	resp.Running = session != nil
	resp.ActiveRole = role
	if session != nil {
		resp.SessionID = session.ID()
	}
	resp.Turns = turns
	if task.sessions != nil {
		for _, rec := range task.sessions.Snapshot() {
			if rec.SupportsSessionFork {
				resp.Supported = true
			}
			resp.Roles = append(resp.Roles, SidecarSessionStatus{
				SessionID:           rec.SessionID,
				Role:                rec.Role,
				SupportsSessionFork: rec.SupportsSessionFork,
				Active:              session != nil && role == rec.Role,
			})
		}
	}
	return resp, nil
}

// Reset idempotently tears down the task's live sidecar session.
func (m *SidecarManager) Reset(ctx context.Context, taskID string) (SidecarResetResponse, error) {
	resp, _, err := m.ResetWithEvent(ctx, taskID)
	return resp, err
}

// ResetWithEvent tears down the task's live sidecar session and returns the optional closed event.
func (m *SidecarManager) ResetWithEvent(ctx context.Context, taskID string) (SidecarResetResponse, *SidecarEvent, error) {
	task := m.lookupTask(taskID)
	if task == nil {
		return SidecarResetResponse{Closed: false}, nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := task.acquireOp(ctx); err != nil {
		return SidecarResetResponse{}, nil, err
	}
	defer task.releaseOp()
	task.mu.Lock()
	claim := task.claim
	session, role, sourceID, turnID := task.detachLocked()
	task.mu.Unlock()
	if claim != nil {
		claim.cancel()
		m.awaitClaim(claim)
	}
	if session == nil {
		return SidecarResetResponse{Closed: false}, nil, nil
	}
	event := task.event(SidecarEventSessionClosed, turnID, session.ID(), role, sourceID)
	m.closeSession(task, session, role, sourceID, turnID, nil)
	return SidecarResetResponse{Closed: true}, &event, nil
}

func mapHarnessEventKind(kind harnessruntime.EventKind) string {
	switch kind {
	case harnessruntime.EventAssistantMessageDelta:
		return SidecarEventDelta
	case harnessruntime.EventAssistantReasoningDelta:
		return SidecarEventReasoningDelta
	case harnessruntime.EventToolExecutionStart:
		return SidecarEventToolStart
	case harnessruntime.EventToolExecutionComplete:
		return SidecarEventToolComplete
	default:
		return ""
	}
}

type sidecarStreamScrubber struct {
	scrubber *secrets.StreamScrubber
	strict   func(string) string
	combined *secrets.ResolvedSecrets
}

type strictStreamProvider interface {
	StrictStream() *secrets.StreamScrubber
}

func newSidecarStreamScrubber(sec nibexecutor.SecretAccess) *sidecarStreamScrubber {
	out := &sidecarStreamScrubber{}
	if sec == nil {
		return out
	}
	if strict, ok := sec.(nibexecutor.SecretStrictScrubber); ok {
		out.strict = strict.ScrubStrict
	} else {
		out.strict = sec.Scrub
	}
	values := uniqueNonEmptyValues(collectSecretValues(sec, nil))
	if len(values) > 0 {
		combined := secrets.NewEmpty()
		combined.AddRedactionValues(values)
		out.combined = combined
		out.scrubber = combined.StrictStream()
		return out
	}
	if provider, ok := sec.(strictStreamProvider); ok {
		out.scrubber = provider.StrictStream()
	}
	return out
}

func uniqueNonEmptyValues(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

func (s *sidecarStreamScrubber) write(text string) string {
	if s == nil {
		return text
	}
	if s.scrubber != nil {
		return normalizeSidecarRedaction(s.scrubber.Write([]byte(text)))
	}
	if s.strict != nil {
		return normalizeSidecarRedaction(s.strict(text))
	}
	return text
}

func (s *sidecarStreamScrubber) flush() string {
	if s == nil || s.scrubber == nil {
		return ""
	}
	return normalizeSidecarRedaction(s.scrubber.Flush())
}

func (s *sidecarStreamScrubber) clear() {
	if s == nil {
		return
	}
	if s.scrubber != nil {
		s.scrubber.Clear()
	}
	if s.combined != nil {
		s.combined.Clear()
	}
}
