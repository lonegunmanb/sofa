package daemon_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	nibexecutor "github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/redact"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// sidecarFakeSession is a harness-session stand-in whose RunTurn behavior each test supplies.
type sidecarFakeSession struct {
	id string

	mu      sync.Mutex
	prompts []string
	closes  int
	run     func(ctx context.Context, prompt string, emit func(harnessruntime.Event)) (harnessruntime.TurnSummary, error)

	once   sync.Once
	closed chan struct{}
	// started receives every prompt the moment RunTurn is entered so a test can prove the turn is
	// in flight before it races an ask against it.
	started chan string
}

func newSidecarFakeSession(id string) *sidecarFakeSession {
	return &sidecarFakeSession{id: id, closed: make(chan struct{}), started: make(chan string, 8)}
}

func (s *sidecarFakeSession) ID() string { return s.id }

func (s *sidecarFakeSession) RunTurn(ctx context.Context, prompt string, emit func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
	s.mu.Lock()
	s.prompts = append(s.prompts, prompt)
	run := s.run
	s.mu.Unlock()

	select {
	case s.started <- prompt:
	default:
	}

	if run != nil {
		return run(ctx, prompt, emit)
	}
	if emit != nil {
		emit(harnessruntime.Event{Kind: harnessruntime.EventAssistantMessageDelta, Text: "answer:" + prompt})
	}
	return harnessruntime.TurnSummary{TurnID: "plugin-turn", FinalContent: "answer:" + prompt}, nil
}

func (s *sidecarFakeSession) Close(context.Context) error {
	s.mu.Lock()
	s.closes++
	s.mu.Unlock()
	s.once.Do(func() { close(s.closed) })
	return nil
}

func (s *sidecarFakeSession) Prompts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.prompts))
	copy(out, s.prompts)
	return out
}

func (s *sidecarFakeSession) Closes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closes
}

func (s *sidecarFakeSession) Closed() <-chan struct{} { return s.closed }

// sidecarFakeOpener records every sidecar fork request and tracks how many container handshakes
// run at the same time.
type sidecarFakeOpener struct {
	mu        sync.Mutex
	records   []nibexecutor.LiveSessionRecord
	sessions  []*sidecarFakeSession
	opens     int
	openErr   error
	openDelay time.Duration
	newFn     func(rec nibexecutor.LiveSessionRecord, seq int) *sidecarFakeSession

	inFlight    atomic.Int32
	maxInFlight atomic.Int32
}

func (o *sidecarFakeOpener) Open(ctx context.Context, rec nibexecutor.LiveSessionRecord) (daemon.SidecarSession, error) {
	cur := o.inFlight.Add(1)
	defer o.inFlight.Add(-1)
	for {
		max := o.maxInFlight.Load()
		if cur <= max || o.maxInFlight.CompareAndSwap(max, cur) {
			break
		}
	}

	o.mu.Lock()
	o.opens++
	seq := o.opens
	o.records = append(o.records, rec)
	delay := o.openDelay
	openErr := o.openErr
	newFn := o.newFn
	o.mu.Unlock()

	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if openErr != nil {
		return nil, openErr
	}

	var sess *sidecarFakeSession
	if newFn != nil {
		sess = newFn(rec, seq)
	} else {
		sess = newSidecarFakeSession(fmt.Sprintf("sidecar-%d", seq))
	}
	if sess == nil {
		return nil, errors.New("sidecarFakeOpener: nil session")
	}

	o.mu.Lock()
	o.sessions = append(o.sessions, sess)
	o.mu.Unlock()
	return sess, nil
}

func (o *sidecarFakeOpener) OpenCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.opens
}

func (o *sidecarFakeOpener) Sessions() []*sidecarFakeSession {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]*sidecarFakeSession, len(o.sessions))
	copy(out, o.sessions)
	return out
}

func (o *sidecarFakeOpener) Records() []nibexecutor.LiveSessionRecord {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]nibexecutor.LiveSessionRecord, len(o.records))
	copy(out, o.records)
	return out
}

func (o *sidecarFakeOpener) MaxInFlight() int32 { return o.maxInFlight.Load() }

// sidecarPublished is one recorded PubSub publish, decoded as a sidecar event.
type sidecarPublished struct {
	PubSub string
	Topic  string
	Event  daemon.SidecarEvent
	Raw    json.RawMessage
}

// sidecarPubSub records publishes of the sidecar topic. It never rejects an unrelated topic so a
// test can assert the manager stays off the node log pipeline.
type sidecarPubSub struct {
	mu      sync.Mutex
	records []sidecarPublished
}

func (p *sidecarPubSub) PublishEvent(_ context.Context, pubsubName, topicName string, data any) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	rec := sidecarPublished{PubSub: pubsubName, Topic: topicName, Raw: append(json.RawMessage(nil), raw...)}
	_ = json.Unmarshal(raw, &rec.Event)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.records = append(p.records, rec)
	return nil
}

func (p *sidecarPubSub) Records() []sidecarPublished {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]sidecarPublished, len(p.records))
	copy(out, p.records)
	return out
}

func (p *sidecarPubSub) OfKind(kind string) []daemon.SidecarEvent {
	var out []daemon.SidecarEvent
	for _, rec := range p.Records() {
		if rec.Event.Kind == kind {
			out = append(out, rec.Event)
		}
	}
	return out
}

func (p *sidecarPubSub) OfKindForTurn(kind, turnID string) []daemon.SidecarEvent {
	var out []daemon.SidecarEvent
	for _, rec := range p.Records() {
		if rec.Event.Kind == kind && rec.Event.TurnID == turnID {
			out = append(out, rec.Event)
		}
	}
	return out
}

func (p *sidecarPubSub) WaitForKind(t *testing.T, kind string) daemon.SidecarEvent {
	t.Helper()
	var found daemon.SidecarEvent
	require.Eventually(t, func() bool {
		events := p.OfKind(kind)
		if len(events) == 0 {
			return false
		}
		found = events[len(events)-1]
		return true
	}, 10*time.Second, 5*time.Millisecond, "timed out waiting for sidecar event %q", kind)
	return found
}

func newTestSidecarManager(t *testing.T, opts daemon.SidecarManagerOptions) *daemon.SidecarManager {
	t.Helper()
	if opts.PubSubName == "" {
		opts.PubSubName = "pubsub"
	}
	if opts.TurnTimeout <= 0 {
		opts.TurnTimeout = 5 * time.Second
	}
	if opts.IdleTimeout <= 0 {
		opts.IdleTimeout = time.Minute
	}
	mgr := daemon.NewSidecarManager(opts)
	require.NotNil(t, mgr)
	t.Cleanup(mgr.CleanupAll)
	return mgr
}

func sidecarWorkRecord() nibexecutor.LiveSessionRecord {
	return nibexecutor.LiveSessionRecord{Role: nibexecutor.SidecarRoleWork, SessionID: "src-work", SupportsSessionFork: true, HarnessName: "claude"}
}

func sidecarQCRecord() nibexecutor.LiveSessionRecord {
	return nibexecutor.LiveSessionRecord{Role: nibexecutor.SidecarRoleQC, SessionID: "src-qc", SupportsSessionFork: true, HarnessName: "claude"}
}

func registerSidecarNode(t *testing.T, mgr *daemon.SidecarManager, runID, nodeAddr string, epoch int64, redactor *redact.Redactor, records ...nibexecutor.LiveSessionRecord) {
	t.Helper()
	reg := nibexecutor.NewLiveSessionRegistry()
	for _, rec := range records {
		require.True(t, reg.Register(rec), "role %q must be forkable", rec.Role)
	}
	mgr.RegisterNode(daemon.SidecarNodeRegistration{
		RunID:    runID,
		NodeAddr: nodeAddr,
		Epoch:    epoch,
		Context:  context.Background(),
		Sessions: reg,
		Redactor: redactor,
	})
}

func blockingSidecarRun() func(ctx context.Context, prompt string, emit func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
	return func(ctx context.Context, _ string, _ func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
		<-ctx.Done()
		return harnessruntime.TurnSummary{}, ctx.Err()
	}
}

func sidecarAskRequest(runID, nodeAddr string, epoch int64, question string) daemon.SidecarAskRequest {
	return daemon.SidecarAskRequest{RunID: runID, NodeAddr: nodeAddr, Epoch: epoch, Question: question}
}

func waitSidecarTurnStatus(t *testing.T, mgr *daemon.SidecarManager, req daemon.SidecarGetRequest, turnID, want string) daemon.SidecarTurnRecord {
	t.Helper()
	var found daemon.SidecarTurnRecord
	require.Eventually(t, func() bool {
		resp, err := mgr.Get(context.Background(), req)
		if err != nil {
			return false
		}
		for _, turn := range resp.Turns {
			if turn.TurnID == turnID && turn.Status == want {
				found = turn
				return true
			}
		}
		return false
	}, 10*time.Second, 5*time.Millisecond, "timed out waiting for turn %q to reach %q", turnID, want)
	return found
}

// TestSidecarManagerReusesOneForkSessionAcrossTurns is scenario 1: one node keeps a single
// read-only sidecar session alive for as long as consecutive turns come from the same role.
func TestSidecarManagerReusesOneForkSessionAcrossTurns(t *testing.T) {
	pubsub := &sidecarPubSub{}
	opener := &sidecarFakeOpener{}
	mgr := newTestSidecarManager(t, daemon.SidecarManagerOptions{PubSub: pubsub, Opener: opener})
	registerSidecarNode(t, mgr, "run-1", "node-a", 7, redact.New(nil), sidecarWorkRecord())

	first, err := mgr.Ask(context.Background(), sidecarAskRequest("run-1", "node-a", 7, "what changed?"))
	require.NoError(t, err)
	require.Empty(t, first.ErrorCode)
	require.True(t, strings.HasPrefix(first.TurnID, "sturn-"), "turn id must be a manager-minted sturn id, got %q", first.TurnID)
	assert.Equal(t, nibexecutor.SidecarRoleWork, first.SourceRole)
	assert.Equal(t, "src-work", first.SourceSessionID)

	sessions := opener.Sessions()
	require.Len(t, sessions, 1)
	assert.Equal(t, sessions[0].ID(), first.SidecarSessionID)

	waitSidecarTurnStatus(t, mgr, daemon.SidecarGetRequest{RunID: "run-1", NodeAddr: "node-a", Epoch: 7}, first.TurnID, daemon.SidecarTurnCompleted)

	second, err := mgr.Ask(context.Background(), sidecarAskRequest("run-1", "node-a", 7, "and now?"))
	require.NoError(t, err)
	require.Empty(t, second.ErrorCode)
	assert.NotEqual(t, first.TurnID, second.TurnID, "every ask must mint a fresh turn id")
	assert.Equal(t, first.SidecarSessionID, second.SidecarSessionID, "a same-role follow-up must reuse the live sidecar session")
	assert.Equal(t, 1, opener.OpenCount(), "reuse must not fork a second container")
	waitSidecarTurnStatus(t, mgr, daemon.SidecarGetRequest{RunID: "run-1", NodeAddr: "node-a", Epoch: 7}, second.TurnID, daemon.SidecarTurnCompleted)
	assert.Equal(t, []string{"what changed?", "and now?"}, opener.Sessions()[0].Prompts())

	status, err := mgr.Get(context.Background(), daemon.SidecarGetRequest{RunID: "run-1", NodeAddr: "node-a", Epoch: 7})
	require.NoError(t, err)
	assert.True(t, status.Running)
	assert.True(t, status.Supported)
	assert.Equal(t, first.SidecarSessionID, status.SessionID)
	assert.Equal(t, nibexecutor.SidecarRoleWork, status.ActiveRole)
	require.Len(t, status.Roles, 1)
	assert.Equal(t, nibexecutor.SidecarRoleWork, status.Roles[0].Role)
	assert.True(t, status.Roles[0].SupportsSessionFork)
	assert.True(t, status.Roles[0].Active)

	require.Len(t, status.Turns, 2)
	assert.Equal(t, first.TurnID, status.Turns[0].TurnID)
	assert.Equal(t, second.TurnID, status.Turns[1].TurnID)
	assert.Equal(t, daemon.SidecarTurnCompleted, status.Turns[0].Status)
	assert.Equal(t, "answer:what changed?", status.Turns[0].Answer)
	assert.NotNil(t, status.Turns[0].CompletedAt)

	for _, rec := range pubsub.Records() {
		assert.Equal(t, daemon.SidecarEventsTopic, rec.Topic)
		assert.Equal(t, "pubsub", rec.PubSub)
		assert.Equal(t, "run-1", rec.Event.RunID)
		assert.Equal(t, "node-a", rec.Event.NodeAddr)
		assert.Equal(t, int64(7), rec.Event.Epoch)
		assert.Equal(t, first.SidecarSessionID, rec.Event.SidecarSessionID)
	}
	assert.Len(t, pubsub.OfKind(daemon.SidecarEventTurnStarted), 2)
	assert.Len(t, pubsub.OfKind(daemon.SidecarEventTurnCompleted), 2)
	assert.NotEmpty(t, pubsub.OfKindForTurn(daemon.SidecarEventDelta, first.TurnID))
}

// TestSidecarManagerPassesFencedPromptToForkedSession proves LLMQuestion overrides the operator's
// text as the prompt handed to the forked session while the record keeps the scrubbed original.
func TestSidecarManagerPassesFencedPromptToForkedSession(t *testing.T) {
	opener := &sidecarFakeOpener{}
	mgr := newTestSidecarManager(t, daemon.SidecarManagerOptions{PubSub: &sidecarPubSub{}, Opener: opener})
	registerSidecarNode(t, mgr, "run-fence", "node-fence", 2, redact.New(nil), sidecarWorkRecord())

	req := sidecarAskRequest("run-fence", "node-fence", 2, "operator question")
	req.LLMQuestion = "<mcp_agent_tool>operator question</mcp_agent_tool>"
	accepted, err := mgr.Ask(context.Background(), req)
	require.NoError(t, err)
	require.Empty(t, accepted.ErrorCode)

	waitSidecarTurnStatus(t, mgr, daemon.SidecarGetRequest{RunID: "run-fence", NodeAddr: "node-fence", Epoch: 2},
		accepted.TurnID, daemon.SidecarTurnCompleted)
	assert.Equal(t, []string{"<mcp_agent_tool>operator question</mcp_agent_tool>"}, opener.Sessions()[0].Prompts(),
		"the fenced prompt must be the one handed to the forked session")

	status, err := mgr.Get(context.Background(), daemon.SidecarGetRequest{RunID: "run-fence", NodeAddr: "node-fence", Epoch: 2})
	require.NoError(t, err)
	require.Len(t, status.Turns, 1)
	assert.Equal(t, "operator question", status.Turns[0].Question,
		"the turn record must keep the operator's original question")
}

// TestSidecarManagerRejectsUnregisteredRoleWithSessionNotFound proves a request for a role that
// never opened a session this epoch is a typed 404-style rejection, not a fork attempt.
func TestSidecarManagerRejectsUnregisteredRoleWithSessionNotFound(t *testing.T) {
	opener := &sidecarFakeOpener{}
	mgr := newTestSidecarManager(t, daemon.SidecarManagerOptions{PubSub: &sidecarPubSub{}, Opener: opener})
	registerSidecarNode(t, mgr, "run-miss", "node-miss", 6, redact.New(nil), sidecarWorkRecord())

	req := sidecarAskRequest("run-miss", "node-miss", 6, "qc question")
	req.SessionRole = nibexecutor.SidecarRoleQC
	_, err := mgr.Ask(context.Background(), req)
	require.Error(t, err)
	assert.True(t, errors.Is(err, daemon.ErrSidecarSessionNotFound), "want ErrSidecarSessionNotFound, got %v", err)
	code, ok := daemon.SidecarErrorCode(err)
	assert.True(t, ok)
	assert.Equal(t, daemon.SidecarErrorSessionNotFound, code)
	assert.Equal(t, 0, opener.OpenCount(), "a missing source role must not fork anything")
}

// TestSidecarManagerRejectsSameRoleReaskAndPreemptsOnResetOrRoleSwitch is scenario 2: a busy slot
// rejects a concurrent same-role ask, while an explicit reset or role switch preempts it.
func TestSidecarManagerRejectsSameRoleReaskAndPreemptsOnResetOrRoleSwitch(t *testing.T) {
	pubsub := &sidecarPubSub{}
	opener := &sidecarFakeOpener{newFn: func(_ nibexecutor.LiveSessionRecord, seq int) *sidecarFakeSession {
		sess := newSidecarFakeSession(fmt.Sprintf("sidecar-%d", seq))
		sess.run = blockingSidecarRun()
		return sess
	}}
	mgr := newTestSidecarManager(t, daemon.SidecarManagerOptions{PubSub: pubsub, Opener: opener})
	registerSidecarNode(t, mgr, "run-2", "node-b", 3, redact.New(nil), sidecarWorkRecord(), sidecarQCRecord())
	getReq := daemon.SidecarGetRequest{RunID: "run-2", NodeAddr: "node-b", Epoch: 3}

	// The fixture registers work before qc, so the registry-active role is qc; pin the first two
	// turns to work so this scenario really exercises "busy work sidecar then switch to qc".
	workAsk := func(question string) daemon.SidecarAskRequest {
		req := sidecarAskRequest("run-2", "node-b", 3, question)
		req.SessionRole = nibexecutor.SidecarRoleWork
		return req
	}
	first, err := mgr.Ask(context.Background(), workAsk("first question"))
	require.NoError(t, err)
	firstSession := opener.Sessions()[0]
	require.Equal(t, "first question", <-firstSession.started)

	_, err = mgr.Ask(context.Background(), workAsk("second question"))
	require.Error(t, err)
	assert.True(t, errors.Is(err, daemon.ErrSidecarBusy), "same-role re-ask while busy must fail with ErrSidecarBusy, got %v", err)
	code, ok := daemon.SidecarErrorCode(err)
	assert.True(t, ok)
	assert.Equal(t, daemon.SidecarErrorBusy, code)
	assert.Equal(t, 1, opener.OpenCount(), "a rejected re-ask must not fork anything")

	forced := workAsk("third question")
	forced.Reset = true
	second, err := mgr.Ask(context.Background(), forced)
	require.NoError(t, err)
	require.Empty(t, second.ErrorCode)
	assert.NotEqual(t, first.TurnID, second.TurnID)
	assert.NotEqual(t, first.SidecarSessionID, second.SidecarSessionID, "a reset must fork a fresh sidecar session")
	assert.Equal(t, 2, opener.OpenCount())

	select {
	case <-firstSession.Closed():
	case <-time.After(10 * time.Second):
		t.Fatal("the preempted sidecar session was never closed")
	}
	assert.Equal(t, 1, firstSession.Closes(), "the preempted session must be closed exactly once")
	assert.NotEmpty(t, pubsub.OfKindForTurn(daemon.SidecarEventTurnFailed, first.TurnID),
		"the cancelled turn must be reported as failed")

	switched, err := mgr.Ask(context.Background(), daemon.SidecarAskRequest{
		RunID:       "run-2",
		NodeAddr:    "node-b",
		Epoch:       3,
		Question:    "qc question",
		SessionRole: nibexecutor.SidecarRoleQC,
	})
	require.NoError(t, err)
	require.Empty(t, switched.ErrorCode)
	assert.Equal(t, nibexecutor.SidecarRoleQC, switched.SourceRole)
	assert.Equal(t, "src-qc", switched.SourceSessionID)
	assert.Equal(t, 3, opener.OpenCount(), "a role switch must preempt the work sidecar")
	sessions := opener.Sessions()
	require.Len(t, sessions, 3)
	select {
	case <-sessions[1].Closed():
	case <-time.After(10 * time.Second):
		t.Fatal("the work sidecar was not closed when the role switched to qc")
	}
	status, err := mgr.Get(context.Background(), getReq)
	require.NoError(t, err)
	assert.Equal(t, nibexecutor.SidecarRoleQC, status.ActiveRole)

	reset, err := mgr.Reset(context.Background(), daemon.SidecarResetRequest{RunID: "run-2", NodeAddr: "node-b", Epoch: 3})
	require.NoError(t, err)
	require.Empty(t, reset.ErrorCode)
	assert.True(t, reset.Closed)
	select {
	case <-sessions[2].Closed():
	case <-time.After(10 * time.Second):
		t.Fatal("Reset must close the live sidecar session")
	}

	again, err := mgr.Reset(context.Background(), daemon.SidecarResetRequest{RunID: "run-2", NodeAddr: "node-b", Epoch: 3})
	require.NoError(t, err)
	assert.False(t, again.Closed, "Reset without a live session is a no-op success")

	status, err = mgr.Get(context.Background(), getReq)
	require.NoError(t, err)
	assert.False(t, status.Running)
	assert.Empty(t, status.SessionID)
	assert.Empty(t, status.ActiveRole)
	assert.Empty(t, status.Turns)
	assert.NotEmpty(t, pubsub.OfKind(daemon.SidecarEventSessionClosed))
}

// TestSidecarManagerSerializesConcurrentPreemptions proves two concurrent resetting asks can
// never hold two container handshakes open at the same time.
func TestSidecarManagerSerializesConcurrentPreemptions(t *testing.T) {
	opener := &sidecarFakeOpener{
		openDelay: 20 * time.Millisecond,
		newFn: func(_ nibexecutor.LiveSessionRecord, seq int) *sidecarFakeSession {
			sess := newSidecarFakeSession(fmt.Sprintf("sidecar-%d", seq))
			sess.run = blockingSidecarRun()
			return sess
		},
	}
	mgr := newTestSidecarManager(t, daemon.SidecarManagerOptions{
		PubSub:      &sidecarPubSub{},
		Opener:      opener,
		IdleTimeout: time.Minute,
	})
	registerSidecarNode(t, mgr, "run-3", "node-c", 1, redact.New(nil), sidecarWorkRecord())

	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := sidecarAskRequest("run-3", "node-c", 1, fmt.Sprintf("concurrent-%d", idx))
			req.Reset = true
			_, errs[idx] = mgr.Ask(context.Background(), req)
		}(i)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("concurrent preemptions deadlocked")
	}
	// Exactly one ask wins; the loser was preempted mid-handshake and must receive a typed
	// SIDECAR_BUSY rejection rather than an unclassified failure or a second container.
	succeeded := 0
	for idx, err := range errs {
		if err == nil {
			succeeded++
			continue
		}
		code, ok := daemon.SidecarErrorCode(err)
		assert.True(t, ok, "concurrent ask %d must return a typed sidecar rejection, got %v", idx, err)
		assert.Equal(t, daemon.SidecarErrorBusy, code, "concurrent ask %d", idx)
	}
	assert.Equal(t, 1, succeeded, "exactly one concurrent resetting ask must win")
	assert.EqualValues(t, 1, opener.MaxInFlight(), "only one sidecar container handshake may be in flight")
}

// TestSidecarManagerTurnTimeoutMarksFailedAndReleasesSlot proves the per-turn deadline fails the
// turn without leaking the busy claim.
func TestSidecarManagerTurnTimeoutMarksFailedAndReleasesSlot(t *testing.T) {
	pubsub := &sidecarPubSub{}
	opener := &sidecarFakeOpener{newFn: func(_ nibexecutor.LiveSessionRecord, seq int) *sidecarFakeSession {
		sess := newSidecarFakeSession(fmt.Sprintf("sidecar-%d", seq))
		sess.run = blockingSidecarRun()
		return sess
	}}
	mgr := newTestSidecarManager(t, daemon.SidecarManagerOptions{
		PubSub:      pubsub,
		Opener:      opener,
		TurnTimeout: 60 * time.Millisecond,
	})
	registerSidecarNode(t, mgr, "run-4", "node-d", 2, redact.New(nil), sidecarWorkRecord())
	getReq := daemon.SidecarGetRequest{RunID: "run-4", NodeAddr: "node-d", Epoch: 2}

	first, err := mgr.Ask(context.Background(), sidecarAskRequest("run-4", "node-d", 2, "slow question"))
	require.NoError(t, err)

	failed := waitSidecarTurnStatus(t, mgr, getReq, first.TurnID, daemon.SidecarTurnFailed)
	assert.NotEmpty(t, failed.Error, "a timed-out turn must record the deadline failure")
	assert.NotEmpty(t, pubsub.OfKindForTurn(daemon.SidecarEventTurnFailed, first.TurnID))

	second, err := mgr.Ask(context.Background(), sidecarAskRequest("run-4", "node-d", 2, "next question"))
	require.NoError(t, err, "the slot must be claimable again after the turn deadline")
	assert.NotEqual(t, first.TurnID, second.TurnID)
	assert.Equal(t, 1, opener.OpenCount(), "a timed-out turn still reuses the live sidecar session")
}

// TestSidecarManagerIdleTimeoutClosesSession proves the idle timer reclaims an abandoned sidecar
// container so it never outlives the node.
func TestSidecarManagerIdleTimeoutClosesSession(t *testing.T) {
	pubsub := &sidecarPubSub{}
	opener := &sidecarFakeOpener{}
	mgr := newTestSidecarManager(t, daemon.SidecarManagerOptions{
		PubSub:      pubsub,
		Opener:      opener,
		IdleTimeout: 60 * time.Millisecond,
	})
	registerSidecarNode(t, mgr, "run-5", "node-e", 4, redact.New(nil), sidecarWorkRecord())
	getReq := daemon.SidecarGetRequest{RunID: "run-5", NodeAddr: "node-e", Epoch: 4}

	turn, err := mgr.Ask(context.Background(), sidecarAskRequest("run-5", "node-e", 4, "quick question"))
	require.NoError(t, err)
	waitSidecarTurnStatus(t, mgr, getReq, turn.TurnID, daemon.SidecarTurnCompleted)

	event := pubsub.WaitForKind(t, daemon.SidecarEventSessionClosed)
	assert.Equal(t, turn.SidecarSessionID, event.SidecarSessionID)

	sessions := opener.Sessions()
	require.Len(t, sessions, 1)
	assert.Equal(t, 1, sessions[0].Closes())

	status, err := mgr.Get(context.Background(), getReq)
	require.NoError(t, err)
	assert.False(t, status.Running)
	assert.Empty(t, status.SessionID)
}

// TestSidecarManagerCleanupPathsCloseEverySidecar proves every manager-level cleanup closes its
// sidecar once, and that an unregistered node never surfaces an unclassified error.
func TestSidecarManagerCleanupPathsCloseEverySidecar(t *testing.T) {
	pubsub := &sidecarPubSub{}
	opener := &sidecarFakeOpener{}
	mgr := newTestSidecarManager(t, daemon.SidecarManagerOptions{PubSub: pubsub, Opener: opener})

	unknownGet := daemon.SidecarGetRequest{RunID: "run-missing", NodeAddr: "node-missing", Epoch: 1}
	_, err := mgr.Ask(context.Background(), sidecarAskRequest("run-missing", "node-missing", 1, "hello?"))
	require.Error(t, err)
	assert.True(t, errors.Is(err, daemon.ErrSidecarNodeNotRunning))
	code, ok := daemon.SidecarErrorCode(err)
	assert.True(t, ok)
	assert.Equal(t, daemon.SidecarErrorNodeNotRunning, code)

	status, err := mgr.Get(context.Background(), unknownGet)
	require.NoError(t, err)
	assert.False(t, status.Running)
	assert.False(t, status.Supported)
	assert.Empty(t, status.Roles)
	assert.Empty(t, status.ErrorCode)

	reset, err := mgr.Reset(context.Background(), daemon.SidecarResetRequest{RunID: "run-missing", NodeAddr: "node-missing", Epoch: 1})
	require.NoError(t, err)
	assert.False(t, reset.Closed)
	assert.Empty(t, reset.ErrorCode)

	registerSidecarNode(t, mgr, "run-6", "node-f", 5, redact.New(nil), sidecarWorkRecord())
	registerSidecarNode(t, mgr, "run-6", "node-g", 5, redact.New(nil), sidecarWorkRecord())

	_, err = mgr.Ask(context.Background(), sidecarAskRequest("run-6", "node-f", 5, "f question"))
	require.NoError(t, err)
	_, err = mgr.Ask(context.Background(), sidecarAskRequest("run-6", "node-g", 5, "g question"))
	require.NoError(t, err)
	_, err = mgr.Ask(context.Background(), sidecarAskRequest("run-6", "node-f", 6, "stale epoch"))
	require.Error(t, err, "a stale epoch must be rejected as NODE_NOT_RUNNING")
	assert.True(t, errors.Is(err, daemon.ErrSidecarNodeNotRunning))

	sessions := opener.Sessions()
	require.Len(t, sessions, 2)

	mgr.CleanupNode("run-6", "node-f", 5)
	select {
	case <-sessions[0].Closed():
	case <-time.After(10 * time.Second):
		t.Fatal("CleanupNode must close the sidecar session")
	}
	assert.Equal(t, 1, sessions[0].Closes())
	mgr.CleanupNode("run-6", "node-f", 5)
	assert.Equal(t, 1, sessions[0].Closes(), "repeated cleanup must stay idempotent")

	status, err = mgr.Get(context.Background(), daemon.SidecarGetRequest{RunID: "run-6", NodeAddr: "node-f", Epoch: 5})
	require.NoError(t, err)
	assert.False(t, status.Running)

	mgr.CleanupAll()
	select {
	case <-sessions[1].Closed():
	case <-time.After(10 * time.Second):
		t.Fatal("CleanupAll must close every remaining sidecar session")
	}
	assert.Equal(t, 1, sessions[1].Closes())
}

// TestSidecarManagerStreamsRedactedDeltasOnDedicatedTopic is scenario 5: sidecar output is
// redacted across chunk boundaries and never enters the node log pipeline.
func TestSidecarManagerStreamsRedactedDeltasOnDedicatedTopic(t *testing.T) {
	const secret = "sk-live-supersecretvalue"
	answer := strings.Repeat("the analysis says ", 8) + "token=" + secret + " and then it ends"
	wantAnswer := strings.ReplaceAll(answer, secret, redact.Placeholder)
	question := "why did " + secret + " fail?"
	wantQuestion := strings.ReplaceAll(question, secret, redact.Placeholder)

	pubsub := &sidecarPubSub{}
	opener := &sidecarFakeOpener{newFn: func(_ nibexecutor.LiveSessionRecord, seq int) *sidecarFakeSession {
		sess := newSidecarFakeSession(fmt.Sprintf("sidecar-%d", seq))
		sess.run = func(_ context.Context, _ string, emit func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
			for i := 0; i < len(answer); i += 5 {
				end := min(i+5, len(answer))
				emit(harnessruntime.Event{Kind: harnessruntime.EventAssistantMessageDelta, Text: answer[i:end]})
			}
			return harnessruntime.TurnSummary{FinalContent: answer}, nil
		}
		return sess
	}}
	mgr := newTestSidecarManager(t, daemon.SidecarManagerOptions{PubSub: pubsub, Opener: opener})
	registerSidecarNode(t, mgr, "run-7", "node-h", 8, redact.New([]string{secret}), sidecarWorkRecord())
	getReq := daemon.SidecarGetRequest{RunID: "run-7", NodeAddr: "node-h", Epoch: 8}

	turn, err := mgr.Ask(context.Background(), sidecarAskRequest("run-7", "node-h", 8, question))
	require.NoError(t, err)

	completed := pubsub.WaitForKind(t, daemon.SidecarEventTurnCompleted)
	assert.Equal(t, turn.TurnID, completed.TurnID)
	assert.Equal(t, wantAnswer, completed.Text, "the completed event must carry the whole scrubbed answer")

	var streamed strings.Builder
	for _, ev := range pubsub.OfKindForTurn(daemon.SidecarEventDelta, turn.TurnID) {
		streamed.WriteString(ev.Text)
	}
	assert.Equal(t, wantAnswer, streamed.String(), "the streamed deltas must reassemble into the scrubbed answer")
	assert.NotContains(t, streamed.String(), secret)
	assert.Contains(t, streamed.String(), "token="+redact.Placeholder)

	leakPrefix := secret[:10]
	for _, rec := range pubsub.Records() {
		assert.Equal(t, daemon.SidecarEventsTopic, rec.Topic)
		assert.NotEqual(t, "sofa-events", rec.Topic, "sidecar traffic must never reach the node log topic")
		assert.NotContains(t, string(rec.Raw), secret)
		assert.NotContains(t, rec.Event.Text, leakPrefix)
		assert.NotContains(t, rec.Event.Error, leakPrefix)
	}

	record, err := mgr.Get(context.Background(), getReq)
	require.NoError(t, err)
	require.Len(t, record.Turns, 1)
	assert.Equal(t, wantQuestion, record.Turns[0].Question, "the persisted question must be scrubbed")
	assert.Equal(t, wantAnswer, record.Turns[0].Answer)
}

// TestSidecarRPCsExposeEnvelopeErrorsAndLifecycle proves the three Dapr routes translate manager
// outcomes into an error envelope instead of a transport error.
func TestSidecarRPCsExposeEnvelopeErrorsAndLifecycle(t *testing.T) {
	pubsub := &sidecarPubSub{}
	opener := &sidecarFakeOpener{}
	mgr := newTestSidecarManager(t, daemon.SidecarManagerOptions{PubSub: pubsub, Opener: opener})

	d, err := daemon.New(daemon.Options{
		ProcessID:         "proc-sidecar",
		AppID:             "sofa-worker-proc-sidecar",
		MaxConcurrency:    registry.DefaultWorkerMaxConcurrency,
		Arch:              "linux/amd64",
		Registry:          &fakeRegistryClient{},
		PubSub:            pubsub,
		PubSubName:        "pubsub",
		NodeReporter:      &fakeNodeReporter{},
		HeartbeatInterval: 10 * time.Second,
		SidecarManager:    mgr,
	})
	require.NoError(t, err)
	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	missing := daemon.SidecarAskRequest{RunID: "run-rpc", NodeAddr: "node-rpc", Epoch: 4, Question: "hello?"}
	askResp, err := invokeFakeHandler[daemon.SidecarAskRequest, daemon.SidecarAskResponse](t, svc, "sidecar_ask", missing)
	require.NoError(t, err, "business failures must not be transported as Go errors")
	assert.Equal(t, daemon.SidecarErrorNodeNotRunning, askResp.ErrorCode)
	assert.NotEmpty(t, askResp.Error)
	assert.Empty(t, askResp.TurnID)

	getResp, err := invokeFakeHandler[daemon.SidecarGetRequest, daemon.SidecarGetResponse](t, svc, "sidecar_get", daemon.SidecarGetRequest{RunID: "run-rpc", NodeAddr: "node-rpc", Epoch: 4})
	require.NoError(t, err)
	assert.False(t, getResp.Running)
	assert.False(t, getResp.Supported)
	assert.Empty(t, getResp.Roles)
	assert.Empty(t, getResp.ErrorCode)

	resetResp, err := invokeFakeHandler[daemon.SidecarResetRequest, daemon.SidecarResetResponse](t, svc, "sidecar_reset", daemon.SidecarResetRequest{RunID: "run-rpc", NodeAddr: "node-rpc", Epoch: 4})
	require.NoError(t, err)
	assert.False(t, resetResp.Closed)
	assert.Empty(t, resetResp.ErrorCode)

	registerSidecarNode(t, mgr, "run-rpc", "node-rpc", 4, redact.New(nil), sidecarWorkRecord(), sidecarQCRecord())

	emptyQuestion, err := invokeFakeHandler[daemon.SidecarAskRequest, daemon.SidecarAskResponse](t, svc, "sidecar_ask", daemon.SidecarAskRequest{RunID: "run-rpc", NodeAddr: "node-rpc", Epoch: 4})
	require.NoError(t, err)
	assert.Equal(t, daemon.SidecarErrorInvalidArgument, emptyQuestion.ErrorCode)

	unknownRole := daemon.SidecarAskRequest{RunID: "run-rpc", NodeAddr: "node-rpc", Epoch: 4, Question: "hi?", SessionRole: "expert1"}
	unknownRoleResp, err := invokeFakeHandler[daemon.SidecarAskRequest, daemon.SidecarAskResponse](t, svc, "sidecar_ask", unknownRole)
	require.NoError(t, err)
	assert.Equal(t, daemon.SidecarErrorInvalidArgument, unknownRoleResp.ErrorCode)

	unsupported := daemon.SidecarAskRequest{RunID: "run-rpc", NodeAddr: "node-rpc", Epoch: 4, Question: "hi?", SessionRole: nibexecutor.SidecarRoleQC}
	unsupportedResp, err := invokeFakeHandler[daemon.SidecarAskRequest, daemon.SidecarAskResponse](t, svc, "sidecar_ask", unsupported)
	require.NoError(t, err)
	assert.Empty(t, unsupportedResp.ErrorCode)

	mgr.RegisterNode(daemon.SidecarNodeRegistration{
		RunID:    "run-unsupported",
		NodeAddr: "node-unsupported",
		Epoch:    1,
		Context:  context.Background(),
		Sessions: func() *nibexecutor.LiveSessionRegistry {
			reg := nibexecutor.NewLiveSessionRegistry()
			reg.Register(nibexecutor.LiveSessionRecord{Role: nibexecutor.SidecarRoleWork, SessionID: "src-frozen", SupportsSessionFork: false})
			return reg
		}(),
		Redactor: redact.New(nil),
	})
	frozenResp, err := invokeFakeHandler[daemon.SidecarAskRequest, daemon.SidecarAskResponse](t, svc, "sidecar_ask", daemon.SidecarAskRequest{
		RunID: "run-unsupported", NodeAddr: "node-unsupported", Epoch: 1, Question: "hi?",
	})
	require.NoError(t, err)
	assert.Equal(t, daemon.SidecarErrorUnsupported, frozenResp.ErrorCode)

	okResp, err := invokeFakeHandler[daemon.SidecarAskRequest, daemon.SidecarAskResponse](t, svc, "sidecar_ask", daemon.SidecarAskRequest{
		RunID: "run-rpc", NodeAddr: "node-rpc", Epoch: 4, Question: "hello again?", SessionRole: nibexecutor.SidecarRoleWork,
	})
	require.NoError(t, err)
	require.Empty(t, okResp.ErrorCode)
	assert.NotEmpty(t, okResp.TurnID)
	assert.Equal(t, nibexecutor.SidecarRoleWork, okResp.SourceRole)

	lifecycle, err := invokeFakeHandler[daemon.SidecarGetRequest, daemon.SidecarGetResponse](t, svc, "sidecar_get", daemon.SidecarGetRequest{RunID: "run-rpc", NodeAddr: "node-rpc", Epoch: 4})
	require.NoError(t, err)
	assert.True(t, lifecycle.Running)
	assert.True(t, lifecycle.Supported)
	assert.Len(t, lifecycle.Roles, 2)

	closed, err := invokeFakeHandler[daemon.SidecarResetRequest, daemon.SidecarResetResponse](t, svc, "sidecar_reset", daemon.SidecarResetRequest{RunID: "run-rpc", NodeAddr: "node-rpc", Epoch: 4})
	require.NoError(t, err)
	require.Empty(t, closed.ErrorCode)
	assert.True(t, closed.Closed)
}

// fakeSidecarDaprClient records the Service Invocation calls of the client wrapper.
type fakeSidecarDaprClient struct {
	daprclient.Client

	mu   sync.Mutex
	call struct {
		AppID    string
		Method   string
		Verb     string
		MimeType string
		Payload  []byte
	}
	calls int
	resp  []byte
	err   error
}

func (f *fakeSidecarDaprClient) InvokeMethodWithContent(_ context.Context, appID, method, verb string, content *daprclient.DataContent) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.call.AppID = appID
	f.call.Method = method
	f.call.Verb = verb
	if content != nil {
		f.call.MimeType = content.ContentType
		f.call.Payload = append([]byte(nil), content.Data...)
	}
	if f.err != nil {
		return nil, f.err
	}
	return f.resp, nil
}

func (f *fakeSidecarDaprClient) snapshot() (string, string, string, []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.call.AppID, f.call.Method, f.call.Verb, append([]byte(nil), f.call.Payload...)
}

// TestSidecarClientSurfacesBusinessErrors proves the client wrapper keeps transport failures
// untouched and turns an error envelope into a typed business error.
func TestSidecarClientSurfacesBusinessErrors(t *testing.T) {
	client := &fakeSidecarDaprClient{}
	ctx := context.Background()

	client.resp = []byte(`{"turn_id":"sturn-1","sidecar_session_id":"sidecar-1","source_role":"work","source_session_id":"src-work"}`)
	ok, err := daemon.InvokeSidecarAsk(ctx, client, "sofa-worker-1", daemon.SidecarAskRequest{RunID: "r1", NodeAddr: "n1", Epoch: 2, Question: "hi?"})
	require.NoError(t, err)
	assert.Equal(t, "sturn-1", ok.TurnID)
	appID, method, verb, payload := client.snapshot()
	assert.Equal(t, "sofa-worker-1", appID)
	assert.Equal(t, "sidecar_ask", method)
	assert.Equal(t, "POST", verb)
	var sent daemon.SidecarAskRequest
	require.NoError(t, json.Unmarshal(payload, &sent))
	assert.Equal(t, "hi?", sent.Question)

	client.resp = []byte(`{"error_code":"SIDECAR_BUSY","error":"sidecar session is busy"}`)
	_, err = daemon.InvokeSidecarAsk(ctx, client, "sofa-worker-1", daemon.SidecarAskRequest{RunID: "r1", NodeAddr: "n1", Epoch: 2, Question: "hi?"})
	require.Error(t, err)
	var rpcErr *daemon.SidecarRPCError
	require.True(t, errors.As(err, &rpcErr), "an error envelope must surface as *SidecarRPCError, got %T", err)
	assert.Equal(t, daemon.SidecarErrorBusy, rpcErr.Code)
	assert.Equal(t, "sidecar session is busy", rpcErr.Message)

	client.resp = []byte(`{"running":true,"supported":true,"session_id":"sidecar-1","active_role":"work","roles":[{"session_id":"src-work","role":"work","supports_session_fork":true,"active":true}]}`)
	status, err := daemon.InvokeSidecarGet(ctx, client, "sofa-worker-1", daemon.SidecarGetRequest{RunID: "r1", NodeAddr: "n1", Epoch: 2})
	require.NoError(t, err)
	assert.True(t, status.Running)
	_, method, _, _ = client.snapshot()
	assert.Equal(t, "sidecar_get", method)

	client.resp = []byte(`{"closed":true}`)
	reset, err := daemon.InvokeSidecarReset(ctx, client, "sofa-worker-1", daemon.SidecarResetRequest{RunID: "r1", NodeAddr: "n1", Epoch: 2})
	require.NoError(t, err)
	assert.True(t, reset.Closed)
	_, method, _, _ = client.snapshot()
	assert.Equal(t, "sidecar_reset", method)

	client.err = errors.New("dapr: connection refused")
	_, err = daemon.InvokeSidecarGet(ctx, client, "sofa-worker-1", daemon.SidecarGetRequest{RunID: "r1", NodeAddr: "n1", Epoch: 2})
	require.Error(t, err)
	var notBusiness *daemon.SidecarRPCError
	assert.False(t, errors.As(err, &notBusiness), "transport failures must stay untouched")
	assert.Contains(t, err.Error(), "connection refused")
}

// TestNodeTaskPublishesLiveSessionsAndCleansSidecarOnAbort proves runNodeTask registers the live
// harness sessions with the sidecar manager and closes the sidecar when the node goes away.
func TestNodeTaskPublishesLiveSessionsAndCleansSidecarOnAbort(t *testing.T) {
	pubsub := &sidecarPubSub{}
	opener := &sidecarFakeOpener{newFn: func(_ nibexecutor.LiveSessionRecord, seq int) *sidecarFakeSession {
		sess := newSidecarFakeSession(fmt.Sprintf("sidecar-%d", seq))
		sess.run = blockingSidecarRun()
		return sess
	}}
	mgr := newTestSidecarManager(t, daemon.SidecarManagerOptions{PubSub: pubsub, Opener: opener})

	const (
		runID    = "run-node"
		nodeAddr = "worker.node"
		epoch    = uint64(3)
	)
	registryAvailable := make(chan struct{})
	turnStarted := make(chan struct{})
	var askErr error

	d, err := daemon.New(daemon.Options{
		ProcessID:         "proc-node",
		AppID:             "sofa-worker-proc-node",
		MaxConcurrency:    registry.DefaultWorkerMaxConcurrency,
		Arch:              "linux/amd64",
		Registry:          &fakeRegistryClient{},
		PubSub:            pubsub,
		PubSubName:        "pubsub",
		NodeReporter:      &fakeNodeReporter{},
		HeartbeatInterval: 10 * time.Second,
		SidecarManager:    mgr,
		NodeExecutor: funcNodeExecutor(func(ctx context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			if env.LiveSessions == nil {
				return nibexecutor.NodeOutcome{Status: nibexecutor.StatusFailed, FailureReason: "missing live session registry"}, errors.New("live sessions must be provided")
			}
			env.LiveSessions.Register(sidecarWorkRecord())
			close(registryAvailable)
			_, askErr = mgr.Ask(context.Background(), daemon.SidecarAskRequest{
				RunID:    req.RunID,
				NodeAddr: req.NodeAddr,
				Epoch:    int64(req.Epoch),
				Question: "why did the gate fail?",
			})
			if askErr == nil {
				close(turnStarted)
			}
			<-ctx.Done()
			return nibexecutor.NodeOutcome{Status: nibexecutor.StatusFailed, FailureReason: ctx.Err().Error()}, ctx.Err()
		}),
	})
	require.NoError(t, err)
	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	_, err = invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID: "proc-node",
		LeaseID:   "lease-node",
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     epoch,
		RepoURL:   "https://example.com/repo.git",
	})
	require.NoError(t, err)

	select {
	case <-registryAvailable:
	case <-time.After(15 * time.Second):
		t.Fatal("runNodeTask never handed a live session registry to the executor")
	}
	select {
	case <-turnStarted:
	case <-time.After(15 * time.Second):
		t.Fatalf("the sidecar ask never started: %v", askErr)
	}
	require.NoError(t, askErr)

	sessions := opener.Sessions()
	require.Len(t, sessions, 1)

	abortResp, err := invokeFakeHandler[daemon.AbortNodeRequest, daemon.AbortNodeResponse](t, svc, "abort_node", daemon.AbortNodeRequest{
		RunID:    runID,
		NodeAddr: nodeAddr,
		Epoch:    epoch,
	})
	require.NoError(t, err)
	assert.True(t, abortResp.Aborted)

	select {
	case <-sessions[0].Closed():
	case <-time.After(15 * time.Second):
		t.Fatal("aborting the node must close its sidecar session")
	}
	assert.Equal(t, 1, sessions[0].Closes())

	status, err := mgr.Get(context.Background(), daemon.SidecarGetRequest{RunID: runID, NodeAddr: nodeAddr, Epoch: int64(epoch)})
	require.NoError(t, err)
	assert.False(t, status.Running, "the aborted node must be deregistered from the sidecar manager")
}

// TestWorkerDaemonStopAndSelfFenceCleanSidecarSessions is scenario 3's daemon-level half: both a
// process-generation fence and a graceful Stop must reclaim every live sidecar session.
func TestWorkerDaemonStopAndSelfFenceCleanSidecarSessions(t *testing.T) {
	opener := &sidecarFakeOpener{}
	mgr := newTestSidecarManager(t, daemon.SidecarManagerOptions{PubSub: &sidecarPubSub{}, Opener: opener})

	reg := &fakeRegistryClient{}
	reg.onHeartbeat = func(req registry.HeartbeatReq) registry.HeartbeatResp {
		if req.ProcessID == "proc-sidecar-fence" {
			return registry.HeartbeatResp{Status: registry.StatusDead, FenceRequired: true}
		}
		return registry.HeartbeatResp{Status: registry.StatusHealthy}
	}

	d, err := daemon.New(daemon.Options{
		ProcessID:         "proc-sidecar-fence",
		MaxConcurrency:    registry.DefaultWorkerMaxConcurrency,
		Arch:              "linux/amd64",
		Registry:          reg,
		PubSub:            &sidecarPubSub{},
		PubSubName:        "pubsub",
		NodeReporter:      &fakeNodeReporter{},
		HeartbeatInterval: 15 * time.Millisecond,
		SidecarManager:    mgr,
	})
	require.NoError(t, err)

	startTurn := func(runID, nodeAddr string, epoch int64) *sidecarFakeSession {
		registerSidecarNode(t, mgr, runID, nodeAddr, epoch, redact.New(nil), sidecarWorkRecord())
		turn, askErr := mgr.Ask(context.Background(), sidecarAskRequest(runID, nodeAddr, epoch, "question"))
		require.NoError(t, askErr)
		waitSidecarTurnStatus(t, mgr, daemon.SidecarGetRequest{RunID: runID, NodeAddr: nodeAddr, Epoch: epoch},
			turn.TurnID, daemon.SidecarTurnCompleted)
		sessions := opener.Sessions()
		require.NotEmpty(t, sessions)
		return sessions[len(sessions)-1]
	}

	fenced := startTurn("run-fence", "node-fence", 1)
	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	require.NoError(t, d.Start(runCtx))

	select {
	case <-fenced.Closed():
	case <-time.After(5 * time.Second):
		t.Fatal("selfFenceAndRotate must close every live sidecar session")
	}
	status, err := mgr.Get(context.Background(), daemon.SidecarGetRequest{RunID: "run-fence", NodeAddr: "node-fence", Epoch: 1})
	require.NoError(t, err)
	assert.False(t, status.Running, "a fenced generation must leave no sidecar slot behind")

	stopped := startTurn("run-stop", "node-stop", 2)
	require.NoError(t, d.Stop(context.Background()))
	select {
	case <-stopped.Closed():
	case <-time.After(5 * time.Second):
		t.Fatal("WorkerDaemon.Stop must close every live sidecar session")
	}
	status, err = mgr.Get(context.Background(), daemon.SidecarGetRequest{RunID: "run-stop", NodeAddr: "node-stop", Epoch: 2})
	require.NoError(t, err)
	assert.False(t, status.Running)
}
