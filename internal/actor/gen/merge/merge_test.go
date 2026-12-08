package merge_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	genmerge "github.com/lonegunmanb/sofa/internal/actor/gen/merge"
	mergetypes "github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/actor/registry"
	"github.com/lonegunmanb/sofa/internal/actorrt"
	"github.com/lonegunmanb/sofa/internal/protocol"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
)

const (
	mergeTestRepo    = "https://example.com/org/repo.git"
	mergeTestRunID   = "run-1"
	mergeTestNode    = "merge.int"
	mergeTestSHA     = "1111111111111111111111111111111111111111"
	mergeTestNextSHA = "2222222222222222222222222222222222222222"
)

// memoryStateManager is an in-memory actor.StateManagerContext that separates
// staged writes from committed ones, so a test can tell when a turn really
// persisted its envelope.
type memoryStateManager struct {
	mu        sync.Mutex
	persisted map[string][]byte
	staged    map[string]stagedEntry
	saveCount int
}

type stagedEntry struct {
	remove bool
	data   []byte
}

func newMemoryStateManager() *memoryStateManager {
	return &memoryStateManager{
		persisted: make(map[string][]byte),
		staged:    make(map[string]stagedEntry),
	}
}

func (m *memoryStateManager) Add(_ context.Context, stateName string, value any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.staged[stateName]; ok {
		return fmt.Errorf("duplicate staged key %q", stateName)
	}
	if _, ok := m.persisted[stateName]; ok {
		return fmt.Errorf("duplicate persisted key %q", stateName)
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	m.staged[stateName] = stagedEntry{data: raw}
	return nil
}

func (m *memoryStateManager) Get(_ context.Context, stateName string, reply any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if entry, ok := m.staged[stateName]; ok {
		if entry.remove {
			return fmt.Errorf("state %q marked for removal", stateName)
		}
		return json.Unmarshal(entry.data, reply)
	}
	raw, ok := m.persisted[stateName]
	if !ok {
		return fmt.Errorf("state %q not found", stateName)
	}
	return json.Unmarshal(raw, reply)
}

func (m *memoryStateManager) Set(_ context.Context, stateName string, value any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	m.staged[stateName] = stagedEntry{data: raw}
	return nil
}

func (m *memoryStateManager) SetWithTTL(ctx context.Context, stateName string, value any, _ time.Duration) error {
	return m.Set(ctx, stateName, value)
}

func (m *memoryStateManager) Remove(_ context.Context, stateName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.staged[stateName] = stagedEntry{remove: true}
	return nil
}

func (m *memoryStateManager) Contains(_ context.Context, stateName string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if entry, ok := m.staged[stateName]; ok {
		return !entry.remove, nil
	}
	_, ok := m.persisted[stateName]
	return ok, nil
}

func (m *memoryStateManager) Save(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, entry := range m.staged {
		if entry.remove {
			delete(m.persisted, k)
		} else {
			m.persisted[k] = append([]byte(nil), entry.data...)
		}
	}
	m.staged = make(map[string]stagedEntry)
	m.saveCount++
	return nil
}

func (m *memoryStateManager) Flush(_ context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.staged = make(map[string]stagedEntry)
}

func (m *memoryStateManager) SaveCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.saveCount
}

// Keys lists every committed state key, so a test can prove the actor persists
// exactly one envelope and never falls back to the legacy merge queue key.
func (m *memoryStateManager) Keys() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.persisted))
	for k := range m.persisted {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// Raw returns a copy of one committed state value.
func (m *memoryStateManager) Raw(name string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	raw, ok := m.persisted[name]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), raw...), true
}

type fakeConfigResolver struct {
	mu         sync.Mutex
	values     map[string]string
	secretKeys []string
	err        error
}

func (f *fakeConfigResolver) ResolveForNode(_ context.Context, req *config.ResolveForNodeReq) (*config.ResolveForNodeResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	vals := make(map[string]string)
	var missing []string
	for _, k := range req.Keys {
		if v, ok := f.values[k]; ok {
			vals[k] = v
		} else {
			missing = append(missing, k)
		}
	}
	return &config.ResolveForNodeResp{Values: vals, MissingKeys: missing, SecretKeys: slices.Clone(f.secretKeys)}, nil
}

// fakeSlotManager models ProcessRegistryActor's slot ledger. failRelease makes
// every ReleaseSlot fail, which is the transient registry fault the slice is
// about: the claim must stay durable instead of being silently dropped.
type fakeSlotManager struct {
	mu          sync.Mutex
	capacity    int
	active      map[string]registry.SlotLease
	claims      []registry.ClaimSlotReq
	releases    []registry.ReleaseSlotReq
	suspects    []registry.ReportSuspectReq
	seq         int
	failRelease bool
	onClaim     func(req registry.ClaimSlotReq)
}

func newFakeSlotManager(capacity int) *fakeSlotManager {
	return &fakeSlotManager{capacity: capacity, active: make(map[string]registry.SlotLease)}
}

func (m *fakeSlotManager) ClaimSlot(_ context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
	m.mu.Lock()
	m.claims = append(m.claims, *req)
	onClaim := m.onClaim
	m.mu.Unlock()

	if onClaim != nil {
		onClaim(*req)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for _, l := range m.active {
		if l.LeaseKey == req.LeaseKey {
			return &registry.ClaimSlotResp{Granted: true, LeaseID: l.LeaseID, LeaseKey: l.LeaseKey, ProcessID: l.ProcessID, AppID: l.AppID}, nil
		}
	}
	if len(m.active) >= m.capacity {
		return &registry.ClaimSlotResp{Granted: false, Reason: "no healthy worker with available capacity"}, nil
	}
	m.seq++
	lease := registry.SlotLease{
		LeaseID:        fmt.Sprintf("lease-%d", m.seq),
		LeaseKey:       req.LeaseKey,
		ProcessID:      fmt.Sprintf("proc-%d", m.seq),
		AppID:          fmt.Sprintf("sofa-worker-proc-%d", m.seq),
		OwnerActorType: req.OwnerActorType,
		OwnerActorID:   req.OwnerActorID,
	}
	m.active[lease.LeaseID] = lease
	return &registry.ClaimSlotResp{Granted: true, LeaseID: lease.LeaseID, LeaseKey: lease.LeaseKey, ProcessID: lease.ProcessID, AppID: lease.AppID}, nil
}

func (m *fakeSlotManager) ReleaseSlot(_ context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.releases = append(m.releases, *req)
	if m.failRelease {
		return nil, errors.New("registry unavailable")
	}
	released := false
	if req.LeaseID != "" {
		if _, ok := m.active[req.LeaseID]; ok {
			delete(m.active, req.LeaseID)
			released = true
		}
	} else if req.LeaseKey != "" {
		for id, l := range m.active {
			if l.LeaseKey == req.LeaseKey {
				delete(m.active, id)
				released = true
				break
			}
		}
	}
	return &registry.ReleaseSlotResp{Released: released}, nil
}

func (m *fakeSlotManager) ReportSuspect(_ context.Context, req *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.suspects = append(m.suspects, *req)
	return &registry.ReportSuspectResp{Status: registry.StatusSuspect}, nil
}

func (m *fakeSlotManager) ActiveCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.active)
}

func (m *fakeSlotManager) SetFailRelease(fail bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failRelease = fail
}

func (m *fakeSlotManager) SetCapacity(capacity int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.capacity = capacity
}

func (m *fakeSlotManager) SetOnClaim(fn func(req registry.ClaimSlotReq)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onClaim = fn
}

func (m *fakeSlotManager) ReleaseCalls() []registry.ReleaseSlotReq {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.releases)
}

type dispatchedMergeCall struct {
	AppID string
	Req   daemon.RunMergeCandidateRequest
}

type abortedMergeCall struct {
	AppID string
	Req   daemon.AbortMergeRequest
}

type fakeMergeWorkerDispatcher struct {
	mu       sync.Mutex
	started  []dispatchedMergeCall
	aborted  []abortedMergeCall
	onStart  func(appID string, req daemon.RunMergeCandidateRequest) (daemon.RunMergeCandidateResponse, error)
	startErr error
}

func (d *fakeMergeWorkerDispatcher) RunMergeCandidate(_ context.Context, appID string, req daemon.RunMergeCandidateRequest) (daemon.RunMergeCandidateResponse, error) {
	d.mu.Lock()
	d.started = append(d.started, dispatchedMergeCall{AppID: appID, Req: req})
	onStart := d.onStart
	startErr := d.startErr
	d.mu.Unlock()
	if onStart != nil {
		return onStart(appID, req)
	}
	if startErr != nil {
		return daemon.RunMergeCandidateResponse{}, startErr
	}
	return daemon.RunMergeCandidateResponse{Accepted: true, ProcessID: req.ProcessID}, nil
}

func (d *fakeMergeWorkerDispatcher) AbortMergeCandidate(_ context.Context, appID string, req daemon.AbortMergeRequest) (daemon.AbortMergeResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.aborted = append(d.aborted, abortedMergeCall{AppID: appID, Req: req})
	return daemon.AbortMergeResponse{Aborted: true}, nil
}

func (d *fakeMergeWorkerDispatcher) Started() []dispatchedMergeCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.started)
}

func (d *fakeMergeWorkerDispatcher) Aborted() []abortedMergeCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.aborted)
}

func (d *fakeMergeWorkerDispatcher) SetOnStart(fn func(appID string, req daemon.RunMergeCandidateRequest) (daemon.RunMergeCandidateResponse, error)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.onStart = fn
}

type fakeRunMergeNotifier struct {
	mu            sync.Mutex
	branches      []mergetypes.RegisterManagedBranchReq
	notifications []mergetypes.MergeCandidateNotification
}

func (n *fakeRunMergeNotifier) RegisterManagedBranch(_ context.Context, req mergetypes.RegisterManagedBranchReq) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.branches = append(n.branches, req)
	return nil
}

func (n *fakeRunMergeNotifier) OnMergeCandidateResult(_ context.Context, notice mergetypes.MergeCandidateNotification) (*mergetypes.MergeAckResult, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.notifications = append(n.notifications, notice)
	return &mergetypes.MergeAckResult{Accepted: true}, nil
}

func (n *fakeRunMergeNotifier) Notifications() []mergetypes.MergeCandidateNotification {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.notifications)
}

func (n *fakeRunMergeNotifier) Branches() []mergetypes.RegisterManagedBranchReq {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.branches)
}

type fakeReminderScheduler struct {
	mu           sync.Mutex
	registered   []string
	unregistered []string
	armed        map[string]bool
}

func (r *fakeReminderScheduler) RegisterSlotRetryReminder(_ context.Context, actorType, actorID, reminderName string, _, _ time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := reminderName
	if r.armed == nil {
		r.armed = make(map[string]bool)
	}
	r.armed[key] = true
	r.registered = append(r.registered, actorType+"/"+actorID+"/"+reminderName)
	return nil
}

func (r *fakeReminderScheduler) UnregisterSlotRetryReminder(_ context.Context, actorType, actorID, reminderName string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.armed == nil {
		r.armed = make(map[string]bool)
	}
	delete(r.armed, reminderName)
	r.unregistered = append(r.unregistered, actorType+"/"+actorID+"/"+reminderName)
	return nil
}

func (r *fakeReminderScheduler) IsArmed(reminderName string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.armed[reminderName]
}

func (r *fakeReminderScheduler) Registered() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.registered)
}

func (r *fakeReminderScheduler) Unregistered() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.unregistered)
}

// recordingRelayPublisher makes the actor take the asynchronous relay path while
// keeping every published row observable.
type recordingRelayPublisher struct {
	mu     sync.Mutex
	outbox []protocol.OutboxEnvelope
	wakes  []protocol.WakeEnvelope
}

func (p *recordingRelayPublisher) PublishOutbox(_ context.Context, env protocol.OutboxEnvelope) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.outbox = append(p.outbox, env)
	return nil
}

func (p *recordingRelayPublisher) PublishWake(_ context.Context, wake protocol.WakeEnvelope) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.wakes = append(p.wakes, wake)
	return nil
}

func (p *recordingRelayPublisher) Outbox() []protocol.OutboxEnvelope {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.outbox)
}

type mergeTestRig struct {
	actor     *genmerge.MergeActor
	sm        *memoryStateManager
	slots     *fakeSlotManager
	disp      *fakeMergeWorkerDispatcher
	cfg       *fakeConfigResolver
	notifier  *fakeRunMergeNotifier
	reminders *fakeReminderScheduler
	actorID   string
}

// newMergeTestRig wires the generated MergeActor to in-memory fakes of every
// boundary it crosses, exactly the way a host wires the Dapr adapters.
func newMergeTestRig(t *testing.T, capacity int, mutate func(*genmerge.Options)) *mergeTestRig {
	t.Helper()
	actorID := mergeTestActorID(t)
	rig := &mergeTestRig{
		sm:        newMemoryStateManager(),
		slots:     newFakeSlotManager(capacity),
		disp:      &fakeMergeWorkerDispatcher{},
		cfg:       &fakeConfigResolver{},
		notifier:  &fakeRunMergeNotifier{},
		reminders: &fakeReminderScheduler{armed: make(map[string]bool)},
		actorID:   actorID,
	}
	opts := genmerge.Options{
		ConfigResolver:    rig.cfg,
		SlotManager:       rig.slots,
		WorkerDispatcher:  rig.disp,
		RunNotifier:       rig.notifier,
		ReminderScheduler: rig.reminders,
		SlotRetryInterval: 50 * time.Millisecond,
	}
	if mutate != nil {
		mutate(&opts)
	}
	rig.actor = genmerge.NewMergeActor(opts)
	rig.actor.SetID(actorID)
	rig.actor.SetStateManager(rig.sm)
	return rig
}

// restart builds a second instance over the same persisted state, which is what
// a Dapr actor reactivation does after a process restart.
func (r *mergeTestRig) restart() *genmerge.MergeActor {
	a := genmerge.NewMergeActor(genmerge.Options{
		ConfigResolver:    r.cfg,
		SlotManager:       r.slots,
		WorkerDispatcher:  r.disp,
		RunNotifier:       r.notifier,
		ReminderScheduler: r.reminders,
		SlotRetryInterval: 50 * time.Millisecond,
	})
	a.SetID(r.actorID)
	a.SetStateManager(r.sm)
	return a
}

func mergeTestActorID(t *testing.T) string {
	t.Helper()
	branch, err := mergetypes.EffectiveTargetBranch(mergeTestRunID, mergeTestNode)
	require.NoError(t, err)
	actorID, err := genmerge.ActorIDForTarget(mergeTestRepo, branch)
	require.NoError(t, err)
	return actorID
}

func enqueueReq(source, branch string) *mergetypes.EnqueueCandidateReq {
	return &mergetypes.EnqueueCandidateReq{
		RunID:           mergeTestRunID,
		MergeNodeAddr:   mergeTestNode,
		MergeEpoch:      1,
		SourceNodeAddr:  source,
		SourceEpoch:     1,
		RepoURL:         mergeTestRepo,
		BasedSource:     "main",
		BaseSHA:         mergeTestSHA,
		CandidateBranch: branch,
		Sandbox:         sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
	}
}

func reportFor(ticket mergetypes.CandidateTicket) *daemon.MergeOutcomeReport {
	return &daemon.MergeOutcomeReport{
		RequestID:       ticket.RequestID,
		RunID:           ticket.RunID,
		MergeNodeAddr:   ticket.MergeNodeAddr,
		Epoch:           ticket.MergeEpoch,
		CandidateBranch: ticket.CandidateBranch,
		LeaseID:         ticket.LeaseID,
		LeaseKey:        ticket.LeaseKey,
		ProcessID:       ticket.WorkerProcessID,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusSucceeded,
			TargetBranch:    ticket.TargetBranch,
			LatestTargetSHA: mergeTestNextSHA,
		},
	}
}

// TestGeneratedMergeActor_PersistsOnlyTheSingleEnvelope covers FR-2: the
// generated actor owns the single actorrt envelope key and never touches the
// legacy merge queue key.
func TestGeneratedMergeActor_PersistsOnlyTheSingleEnvelope(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rig := newMergeTestRig(t, 4, nil)
	resp, err := rig.actor.EnqueueCandidate(ctx, enqueueReq("worker.w1", "sofa/work/run-1/w1"))
	require.NoError(t, err)
	require.True(t, resp.Accepted)

	assert.Equal(t, "MergeActor", rig.actor.Type())
	assert.Equal(t, rig.actorID, rig.actor.ID())
	assert.Equal(t, []string{actorrt.KeyActorEnvelope}, rig.sm.Keys())
	assert.Greater(t, rig.sm.SaveCount(), 0)
}

// TestGeneratedMergeActor_SerialDispatchAndDeduplication covers FR-8 and the
// queue-head serialisation the hand-written actor owned.
func TestGeneratedMergeActor_SerialDispatchAndDeduplication(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	// A single slot is the whole point: the actor must keep two of the three
	// tickets queued rather than launching them concurrently.
	rig := newMergeTestRig(t, 1, nil)

	reqs := []*mergetypes.EnqueueCandidateReq{
		enqueueReq("worker.w1", "sofa/work/run-1/w1"),
		enqueueReq("worker.w2", "sofa/work/run-1/w2"),
		enqueueReq("worker.w3", "sofa/work/run-1/w3"),
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	accepted := make(map[string]string, len(reqs))
	errCh := make(chan error, len(reqs))
	for _, req := range reqs {
		wg.Add(1)
		go func(req *mergetypes.EnqueueCandidateReq) {
			defer wg.Done()
			resp, err := rig.actor.EnqueueCandidate(ctx, req)
			if err != nil {
				errCh <- err
				return
			}
			if !resp.Accepted {
				errCh <- errors.New("expected Accepted=true")
			}
			mu.Lock()
			accepted[req.CandidateBranch] = resp.Ticket.RequestID
			mu.Unlock()
		}(req)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}

	require.Len(t, rig.disp.Started(), 1, "exactly one candidate may run at a time")
	state, err := rig.actor.GetState(ctx, &mergetypes.GetMergeStateReq{})
	require.NoError(t, err)
	require.NotNil(t, state.InFlight)
	assert.Equal(t, mergetypes.TicketStatusInFlight, state.InFlight.Status)
	assert.Len(t, state.Queue, 2)
	assert.Equal(t, 1, rig.slots.ActiveCount())
	assert.Equal(t, 1, len(rig.notifier.Branches()), "the managed merge branch is registered before dispatch")

	// Re-enqueueing an active candidate must dedup instead of queueing twice.
	again, err := rig.actor.EnqueueCandidate(ctx, enqueueReq("worker.w1", "sofa/work/run-1/w1"))
	require.NoError(t, err)
	assert.True(t, again.Deduplicated)
	assert.Equal(t, accepted["sofa/work/run-1/w1"], again.Ticket.RequestID)
	deltas, err := rig.actor.GetState(ctx, &mergetypes.GetMergeStateReq{})
	require.NoError(t, err)
	assert.Equal(t, len(reqs), countTickets(deltas), "dedup must not add a fourth ticket")
}

// TestGeneratedMergeActor_ReportAdvancesQueueAndNotifiesRun covers the fallback
// delivery path (FR-10): with no RelayPublisher the notice reaches the RunActor
// boundary synchronously.
func TestGeneratedMergeActor_ReportAdvancesQueueAndNotifiesRun(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rig := newMergeTestRig(t, 4, nil)
	_, err := rig.actor.EnqueueCandidate(ctx, enqueueReq("worker.w1", "sofa/work/run-1/w1"))
	require.NoError(t, err)
	_, err = rig.actor.EnqueueCandidate(ctx, enqueueReq("worker.w2", "sofa/work/run-1/w2"))
	require.NoError(t, err)

	state, err := rig.actor.GetState(ctx, &mergetypes.GetMergeStateReq{})
	require.NoError(t, err)
	require.NotNil(t, state.InFlight)
	first := *state.InFlight

	ack, err := rig.actor.ReportCandidateResult(ctx, reportFor(first))
	require.NoError(t, err)
	assert.True(t, ack.Accepted)
	assert.False(t, ack.IgnoredStale)

	notices := rig.notifier.Notifications()
	require.Len(t, notices, 1)
	assert.Equal(t, first.RequestID, notices[0].RequestID)
	assert.Equal(t, mergeTestNextSHA, notices[0].Result.LatestTargetSHA)

	started := rig.disp.Started()
	require.Len(t, started, 2, "the queued candidate dispatches as soon as the head settles")
	assert.NotEqual(t, first.RequestID, started[1].Req.RequestID)
}

// TestGeneratedMergeActor_StaleReportIsIgnored keeps a duplicated worker report
// from mutating the queue, which is the guard the generated ReportOutcome owns.
func TestGeneratedMergeActor_StaleReportIsIgnored(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rig := newMergeTestRig(t, 2, nil)
	_, err := rig.actor.EnqueueCandidate(ctx, enqueueReq("worker.w1", "sofa/work/run-1/w1"))
	require.NoError(t, err)
	state, err := rig.actor.GetState(ctx, &mergetypes.GetMergeStateReq{})
	require.NoError(t, err)
	require.NotNil(t, state.InFlight)

	unknown := reportFor(*state.InFlight)
	unknown.RequestID = "not-in-flight"
	ack, err := rig.actor.ReportCandidateResult(ctx, unknown)
	require.NoError(t, err)
	assert.True(t, ack.IgnoredStale)
	assert.Empty(t, rig.notifier.Notifications())
}

// TestGeneratedMergeActor_CancelByRunRetainsAndSweepsClaim covers two of the six
// swallowed-release sites: cancel of an in-flight candidate must retain the
// claim durably and the sweep must free it once the registry recovers.
func TestGeneratedMergeActor_CancelByRunRetainsAndSweepsClaim(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rig := newMergeTestRig(t, 2, nil)
	_, err := rig.actor.EnqueueCandidate(ctx, enqueueReq("worker.w1", "sofa/work/run-1/w1"))
	require.NoError(t, err)
	require.Equal(t, 1, rig.slots.ActiveCount())

	rig.slots.SetFailRelease(true)
	resp, err := rig.actor.CancelByRun(ctx, &mergetypes.CancelByRunReq{RunID: mergeTestRunID, MergeNodeAddr: mergeTestNode, Reason: "test cancel"})
	require.NoError(t, err)
	assert.True(t, resp.CancelledInFlight)
	assert.Equal(t, 1, rig.slots.ActiveCount(), "a failed release must retain the lease instead of losing it")

	rig.assertRetainedClaimIsSweptAfterRestart(t, ctx)
}

// TestGeneratedMergeActor_WorkerDeadRetainsAndSweepsClaim covers the
// WorkerDeadTicket compensation site.
func TestGeneratedMergeActor_WorkerDeadRetainsAndSweepsClaim(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rig := newMergeTestRig(t, 2, nil)
	_, err := rig.actor.EnqueueCandidate(ctx, enqueueReq("worker.w1", "sofa/work/run-1/w1"))
	require.NoError(t, err)
	state, err := rig.actor.GetState(ctx, &mergetypes.GetMergeStateReq{})
	require.NoError(t, err)
	require.NotNil(t, state.InFlight)
	require.NotEmpty(t, state.InFlight.LeaseID)

	rig.slots.SetFailRelease(true)
	dead, err := rig.actor.OnWorkerDead(ctx, &registry.WorkerDeadNotification{
		LeaseID: state.InFlight.LeaseID, ProcessID: state.InFlight.WorkerProcessID, Reason: "worker crashed",
	})
	require.NoError(t, err)
	assert.True(t, dead.Handled)

	rig.assertRetainedClaimIsSweptAfterRestart(t, ctx)
}

// TestGeneratedMergeActor_LaunchRejectedRetainsAndSweepsClaim covers the
// dispatcher-rejected site, the most common real leak: the worker refuses the
// job and the registry hiccups on the immediate release.
func TestGeneratedMergeActor_LaunchRejectedRetainsAndSweepsClaim(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rig := newMergeTestRig(t, 2, nil)
	rig.disp.SetOnStart(func(string, daemon.RunMergeCandidateRequest) (daemon.RunMergeCandidateResponse, error) {
		return daemon.RunMergeCandidateResponse{Accepted: false}, nil
	})
	rig.slots.SetFailRelease(true)

	_, err := rig.actor.EnqueueCandidate(ctx, enqueueReq("worker.w1", "sofa/work/run-1/w1"))
	require.NoError(t, err)

	state, err := rig.actor.GetState(ctx, &mergetypes.GetMergeStateReq{})
	require.NoError(t, err)
	assert.Nil(t, state.InFlight, "a rejected launch must not park the ticket in flight")

	rig.assertRetainedClaimIsSweptAfterRestart(t, ctx)
}

// TestGeneratedMergeActor_NoDispatcherRetainsAndSweepsClaim covers the
// no-dispatcher site.
func TestGeneratedMergeActor_NoDispatcherRetainsAndSweepsClaim(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rig := newMergeTestRig(t, 2, func(opts *genmerge.Options) { opts.WorkerDispatcher = nil })
	rig.slots.SetFailRelease(true)

	_, err := rig.actor.EnqueueCandidate(ctx, enqueueReq("worker.w1", "sofa/work/run-1/w1"))
	require.NoError(t, err)

	rig.assertRetainedClaimIsSweptAfterRestart(t, ctx)
}

// TestGeneratedMergeActor_SaturatedKeepsHeadQueued proves the saturation path
// keeps the head queued and arms the slot reminder instead of dropping it.
func TestGeneratedMergeActor_SaturatedKeepsHeadQueued(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rig := newMergeTestRig(t, 0, nil)
	_, err := rig.actor.EnqueueCandidate(ctx, enqueueReq("worker.w1", "sofa/work/run-1/w1"))
	require.NoError(t, err)

	assert.Equal(t, 0, rig.slots.ActiveCount())
	assert.True(t, rig.reminders.IsArmed(genmerge.DefaultSlotRetryReminderName))
	state, err := rig.actor.GetState(ctx, &mergetypes.GetMergeStateReq{})
	require.NoError(t, err)
	assert.Nil(t, state.InFlight)
	assert.Len(t, state.Queue, 1)

	// The durable slot reminder is what lets a saturated queue drain later.
	rig.slots.SetCapacity(1)
	rig.actor.ReminderCall(genmerge.DefaultSlotRetryReminderName, nil, "", "")
	assert.Len(t, rig.disp.Started(), 1)
	assert.Equal(t, 1, rig.slots.ActiveCount())
}

// TestGeneratedMergeActor_CancelledDuringClaimLeavesNoLease covers the
// "cancelled while the slot was being acquired" site: the ticket leaves the
// queue mid-claim, so the granted bookkeeping must not strand the claim key.
func TestGeneratedMergeActor_CancelledDuringClaimLeavesNoLease(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rig := newMergeTestRig(t, 2, nil)
	rig.slots.SetOnClaim(func(registry.ClaimSlotReq) {
		_, _ = rig.actor.CancelByRun(ctx, &mergetypes.CancelByRunReq{RunID: mergeTestRunID, MergeNodeAddr: mergeTestNode, Reason: "cancelled mid-claim"})
	})

	_, err := rig.actor.EnqueueCandidate(ctx, enqueueReq("worker.w1", "sofa/work/run-1/w1"))
	require.NoError(t, err)

	assert.Equal(t, 0, rig.slots.ActiveCount())
	assert.False(t, rig.reminders.IsArmed(genmerge.DefaultClaimReleaseRetryReminderName),
		"the pending-release backlog must drain and cancel its reminder")
}

// TestGeneratedMergeActor_ReminderCallRouting covers FR-9: each durable reminder
// name resumes a different action, and an unknown name is inert.
func TestGeneratedMergeActor_ReminderCallRouting(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rig := newMergeTestRig(t, 2, nil)

	// Unknown reminder names must not disturb the actor.
	rig.actor.ReminderCall("merge-unknown-reminder", nil, "", "")
	assert.Empty(t, rig.disp.Started())

	_, err := rig.actor.EnqueueCandidate(ctx, enqueueReq("worker.w1", "sofa/work/run-1/w1"))
	require.NoError(t, err)
	require.Len(t, rig.disp.Started(), 1)

	// The ack retry only drives the outbox and must never re-dispatch.
	rig.actor.ReminderCall(genmerge.DefaultAckRetryReminderName, nil, "", "")
	assert.Len(t, rig.disp.Started(), 1)

	// The slot retry re-drives dispatch; the head is already RUNNING so the
	// guards make this a no-op rather than a double launch.
	rig.actor.ReminderCall(genmerge.DefaultSlotRetryReminderName, nil, "", "")
	assert.Len(t, rig.disp.Started(), 1)

	// The claim-release reminder sweeps an empty backlog without error.
	rig.actor.ReminderCall(genmerge.DefaultClaimReleaseRetryReminderName, nil, "", "")
	assert.Equal(t, 1, rig.slots.ActiveCount())
}

// TestGeneratedMergeActor_MultiInstanceDelayedSetID covers US7: two actors built
// before their identity is known still resolve their own id, persist to their
// own state manager, and never share an envelope.
func TestGeneratedMergeActor_MultiInstanceDelayedSetID(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	build := func(actorID, source, branch string) (*genmerge.MergeActor, *memoryStateManager) {
		sm := newMemoryStateManager()
		a := genmerge.NewMergeActor(genmerge.Options{
			ConfigResolver:    &fakeConfigResolver{},
			SlotManager:       newFakeSlotManager(2),
			WorkerDispatcher:  &fakeMergeWorkerDispatcher{},
			RunNotifier:       &fakeRunMergeNotifier{},
			ReminderScheduler: &fakeReminderScheduler{armed: make(map[string]bool)},
			BlobStore:         nil,
		})
		a.SetID(actorID)
		a.SetStateManager(sm)
		resp, err := a.EnqueueCandidate(ctx, enqueueReq(source, branch))
		require.NoError(t, err)
		require.True(t, resp.Accepted)
		return a, sm
	}

	first, firstSM := build("MergeActor|run-1|merge.a", "worker.w1", "sofa/work/run-1/w1")
	second, secondSM := build("MergeActor|run-1|merge.b", "worker.w2", "sofa/work/run-1/w2")

	assert.Equal(t, "MergeActor|run-1|merge.a", first.ID())
	assert.Equal(t, "MergeActor|run-1|merge.b", second.ID())
	assert.Equal(t, []string{actorrt.KeyActorEnvelope}, firstSM.Keys())
	assert.Equal(t, []string{actorrt.KeyActorEnvelope}, secondSM.Keys())

	firstRaw, ok := firstSM.Raw(actorrt.KeyActorEnvelope)
	require.True(t, ok)
	secondRaw, ok := secondSM.Raw(actorrt.KeyActorEnvelope)
	require.True(t, ok)
	assert.NotEqual(t, string(firstRaw), string(secondRaw))

	// Each instance must ack its own outbox turn, not the other instance's.
	acked, err := first.AckOutbox(ctx, &protocol.AckOutboxReq{MessageID: "merge-to-run:absent", Verdict: protocol.AckRetryableError})
	require.NoError(t, err)
	assert.False(t, acked.Cleared)
}

// TestGeneratedMergeActor_OutboxMessageIDsStayUniqueAfterHeadConsumption covers
// the projected MessageID invariant: consuming the head row must never let the
// next row reuse its identity.
func TestGeneratedMergeActor_OutboxMessageIDsStayUniqueAfterHeadConsumption(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pub := &recordingRelayPublisher{}
	rig := newMergeTestRig(t, 4, func(opts *genmerge.Options) { opts.RelayPublisher = pub })

	// Async hosts register the branch upward before enqueueing.
	first := enqueueReq("worker.w1", "sofa/work/run-1/w1")
	first.BranchPreRegistered = true
	_, err := rig.actor.EnqueueCandidate(ctx, first)
	require.NoError(t, err)
	second := enqueueReq("worker.w2", "sofa/work/run-1/w2")
	second.BranchPreRegistered = true
	_, err = rig.actor.EnqueueCandidate(ctx, second)
	require.NoError(t, err)

	// In relay mode dispatch travels as a wake, so the test drives each cut
	// directly: claim, then launch confirmation.
	_, err = rig.actor.TryDispatch(ctx, genmerge.TryDispatchRequest{})
	require.NoError(t, err)
	_, err = rig.actor.LaunchClaimed(ctx, genmerge.LaunchClaimedRequest{})
	require.NoError(t, err)
	state, err := rig.actor.GetState(ctx, &mergetypes.GetMergeStateReq{})
	require.NoError(t, err)
	require.NotNil(t, state.InFlight)

	ack, err := rig.actor.ReportCandidateResult(ctx, reportFor(*state.InFlight))
	require.NoError(t, err)
	require.True(t, ack.Accepted)

	rows := pub.Outbox()
	require.NotEmpty(t, rows)
	firstID := rows[0].MessageID
	require.NotEmpty(t, firstID)

	cleared, err := rig.actor.AckOutbox(ctx, &protocol.AckOutboxReq{MessageID: firstID, Verdict: protocol.AckAccepted})
	require.NoError(t, err)
	assert.True(t, cleared.Cleared)

	_, err = rig.actor.TryDispatch(ctx, genmerge.TryDispatchRequest{})
	require.NoError(t, err)
	_, err = rig.actor.LaunchClaimed(ctx, genmerge.LaunchClaimedRequest{})
	require.NoError(t, err)
	state, err = rig.actor.GetState(ctx, &mergetypes.GetMergeStateReq{})
	require.NoError(t, err)
	require.NotNil(t, state.InFlight)
	ack, err = rig.actor.ReportCandidateResult(ctx, reportFor(*state.InFlight))
	require.NoError(t, err)
	require.True(t, ack.Accepted)

	rows = pub.Outbox()
	require.GreaterOrEqual(t, len(rows), 2)
	seen := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		require.NotEmpty(t, row.MessageID)
		_, dup := seen[row.MessageID]
		require.False(t, dup, "outbox message id %q was reused after the head row was consumed", row.MessageID)
		seen[row.MessageID] = struct{}{}
	}
	assert.Contains(t, strings.Join(keysOf(seen), ","), firstID)
}

// countTickets counts every ticket the actor still tracks, queued or in flight.
func countTickets(state *mergetypes.GetMergeStateResp) int {
	total := len(state.Queue)
	if state.InFlight != nil {
		total++
	}
	return total
}

func keysOf(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// assertRetainedClaimIsSweptAfterRestart asserts the slice-129c compensation
// contract: the claim survives as a durable backlog, a retry while the registry
// is still down changes nothing, and a reactivated instance drains it as soon as
// the registry recovers.
func (r *mergeTestRig) assertRetainedClaimIsSweptAfterRestart(t *testing.T, ctx context.Context) {
	t.Helper()
	require.Equal(t, 1, r.slots.ActiveCount(), "the lease must still be held by the registry")
	require.True(t, r.reminders.IsArmed(genmerge.DefaultClaimReleaseRetryReminderName),
		"a retained claim must arm the durable release retry")

	// A retry while the registry is still failing must keep the claim, not drop it.
	r.actor.ReminderCall(genmerge.DefaultClaimReleaseRetryReminderName, nil, "", "")
	require.Equal(t, 1, r.slots.ActiveCount())

	// The backlog is persisted, so a fresh instance can drain it.
	r.slots.SetFailRelease(false)
	restarted := r.restart()
	restarted.ReminderCall(genmerge.DefaultClaimReleaseRetryReminderName, nil, "", "")
	require.Zero(t, r.slots.ActiveCount(), "the sweep must free the retained lease")
	require.False(t, r.reminders.IsArmed(genmerge.DefaultClaimReleaseRetryReminderName),
		"an empty backlog must cancel its reminder")
}
