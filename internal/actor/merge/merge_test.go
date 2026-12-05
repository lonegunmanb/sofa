package merge_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/actor/registry"
	"github.com/lonegunmanb/sofa/internal/blob"
	"github.com/lonegunmanb/sofa/internal/git"
	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	sha1 = "1111111111111111111111111111111111111111"
	sha2 = "2222222222222222222222222222222222222222"
	sha3 = "3333333333333333333333333333333333333333"
	sha4 = "4444444444444444444444444444444444444444"
)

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

type fakeConfigResolver struct {
	mu         sync.Mutex
	values     map[string]string
	secretKeys []string
	err        error
	calls      []config.ResolveForNodeReq
}

func (f *fakeConfigResolver) ResolveForNode(_ context.Context, req *config.ResolveForNodeReq) (*config.ResolveForNodeResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, *req)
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

type fakeSlotManager struct {
	mu          sync.Mutex
	beforeClaim func()
	releaseErrs []error
	// pending models the registry's pending-claim set, so a release that races ahead of the claim
	// it is meant to cancel is visible as a claim left behind.
	pending  map[string]bool
	capacity int
	active   map[string]registry.SlotLease
	suspects []registry.ReportSuspectReq
	releases []registry.ReleaseSlotReq
	claims   []registry.ClaimSlotReq
	seq      int
	nextPID  string
	nextApp  string
	devices  []string
}

func newFakeSlotManager(capacity int) *fakeSlotManager {
	return &fakeSlotManager{
		capacity: capacity,
		active:   make(map[string]registry.SlotLease),
		pending:  make(map[string]bool),
		nextPID:  "proc-1",
		nextApp:  "sofa-worker-proc-1",
	}
}

// livePendingClaims lists the pending claims the registry still holds for a lease key.
func (m *fakeSlotManager) livePendingClaims() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	keys := make([]string, 0, len(m.pending))
	for key := range m.pending {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// releaseCallsSnapshot copies the recorded release attempts under the fake's lock.
func (m *fakeSlotManager) releaseCallsSnapshot() []registry.ReleaseSlotReq {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.releases)
}

// setCapacity changes the registry's free-slot count mid-test, modelling capacity being released
// while another claim is still in flight.
func (m *fakeSlotManager) setCapacity(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.capacity = n
}

// activeLeasesSnapshot copies the leases the registry still considers live.
func (m *fakeSlotManager) activeLeasesSnapshot() map[string]registry.SlotLease {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]registry.SlotLease, len(m.active))
	for id, lease := range m.active {
		out[id] = lease
	}
	return out
}

func (m *fakeSlotManager) ClaimSlot(_ context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.claims = append(m.claims, *req)
	if hook := m.beforeClaim; hook != nil {
		m.mu.Unlock()
		hook()
		m.mu.Lock()
	}
	for _, l := range m.active {
		if l.LeaseKey == req.LeaseKey {
			return &registry.ClaimSlotResp{
				Granted:   true,
				LeaseID:   l.LeaseID,
				LeaseKey:  l.LeaseKey,
				ProcessID: l.ProcessID,
				AppID:     l.AppID,
			}, nil
		}
	}
	if len(m.active) >= m.capacity {
		// Mirror the registry contract: an unsatisfiable claim is queued with an advertised
		// retry hint, never granted.
		m.pending[req.LeaseKey] = true
		return &registry.ClaimSlotResp{
			Granted:         false,
			Pending:         true,
			RetryAfter:      registry.DefaultClaimRetryInterval,
			Reason:          "no healthy worker with available capacity",
			Rejections:      registry.PlacementRejections{CPUMemory: 1},
			PendingQueueLen: len(m.active) + 1,
		}, nil
	}
	m.seq++
	lid := fmt.Sprintf("lease-%d", m.seq)
	lease := registry.SlotLease{
		LeaseID:        lid,
		LeaseKey:       req.LeaseKey,
		ProcessID:      m.nextPID,
		AppID:          m.nextApp,
		OwnerActorType: req.OwnerActorType,
		OwnerActorID:   req.OwnerActorID,
		DeviceIDs:      slices.Clone(m.devices),
	}
	m.active[lid] = lease
	return &registry.ClaimSlotResp{
		Granted:   true,
		LeaseID:   lease.LeaseID,
		LeaseKey:  lease.LeaseKey,
		ProcessID: lease.ProcessID,
		AppID:     lease.AppID,
		DeviceIDs: slices.Clone(lease.DeviceIDs),
	}, nil
}

func (m *fakeSlotManager) ReleaseSlot(_ context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.releases = append(m.releases, *req)
	if len(m.releaseErrs) > 0 {
		err := m.releaseErrs[0]
		m.releaseErrs = m.releaseErrs[1:]
		if err != nil {
			return nil, err
		}
	}
	if req.LeaseKey != "" {
		delete(m.pending, req.LeaseKey)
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

func (m *fakeSlotManager) Claims() []registry.ClaimSlotReq {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.claims)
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
	startErr error
	onStart  func(appID string, req daemon.RunMergeCandidateRequest) (daemon.RunMergeCandidateResponse, error)
}

func (d *fakeMergeWorkerDispatcher) RunMergeCandidate(_ context.Context, appID string, req daemon.RunMergeCandidateRequest) (daemon.RunMergeCandidateResponse, error) {
	d.mu.Lock()
	d.started = append(d.started, dispatchedMergeCall{AppID: appID, Req: req})
	onStart := d.onStart
	err := d.startErr
	d.mu.Unlock()

	if onStart != nil {
		return onStart(appID, req)
	}
	if err != nil {
		return daemon.RunMergeCandidateResponse{}, err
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
	out := make([]dispatchedMergeCall, len(d.started))
	copy(out, d.started)
	return out
}

func (d *fakeMergeWorkerDispatcher) Aborted() []abortedMergeCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]abortedMergeCall, len(d.aborted))
	copy(out, d.aborted)
	return out
}

type fakeRunMergeNotifier struct {
	mu            sync.Mutex
	branches      []merge.RegisterManagedBranchReq
	notifications []merge.MergeCandidateNotification
	callOrder     []string
	regErr        error
	resultFn      func(merge.MergeCandidateNotification) (*merge.MergeAckResult, error)
}

func (n *fakeRunMergeNotifier) RegisterManagedBranch(_ context.Context, req merge.RegisterManagedBranchReq) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.callOrder = append(n.callOrder, "register:"+req.Branch)
	if n.regErr != nil {
		return n.regErr
	}
	n.branches = append(n.branches, req)
	return nil
}

func (n *fakeRunMergeNotifier) OnMergeCandidateResult(_ context.Context, notice merge.MergeCandidateNotification) (*merge.MergeAckResult, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.callOrder = append(n.callOrder, "result:"+notice.SourceNodeAddr)
	n.notifications = append(n.notifications, notice)
	if n.resultFn != nil {
		return n.resultFn(notice)
	}
	return &merge.MergeAckResult{Accepted: true}, nil
}

func (n *fakeRunMergeNotifier) Branches() []merge.RegisterManagedBranchReq {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]merge.RegisterManagedBranchReq, len(n.branches))
	copy(out, n.branches)
	return out
}

func (n *fakeRunMergeNotifier) Notifications() []merge.MergeCandidateNotification {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]merge.MergeCandidateNotification, len(n.notifications))
	copy(out, n.notifications)
	return out
}

type fakeReminderScheduler struct {
	mu           sync.Mutex
	registered   []string
	unregistered []string
	delays       []time.Duration
	periods      []time.Duration
}

func (r *fakeReminderScheduler) RegisterSlotRetryReminder(_ context.Context, actorType, actorID, reminderName string, delay, period time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.registered = append(r.registered, actorType+"/"+actorID+"/"+reminderName)
	r.delays = append(r.delays, delay)
	r.periods = append(r.periods, period)
	return nil
}

func (r *fakeReminderScheduler) UnregisterSlotRetryReminder(_ context.Context, actorType, actorID, reminderName string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unregistered = append(r.unregistered, actorType+"/"+actorID+"/"+reminderName)
	return nil
}

// registeredCount counts the registrations of one reminder name, matching the recorded
// actorType/actorID/name suffix.
func (r *fakeReminderScheduler) registeredCount(reminderName string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	count := 0
	for _, entry := range r.registered {
		if strings.HasSuffix(entry, "/"+reminderName) {
			count++
		}
	}
	return count
}

// unregisteredCount counts the unregistrations of one reminder name.
func (r *fakeReminderScheduler) unregisteredCount(reminderName string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	count := 0
	for _, entry := range r.unregistered {
		if strings.HasSuffix(entry, "/"+reminderName) {
			count++
		}
	}
	return count
}

// delaysFor returns the due times recorded for one reminder name, in registration order.
func (r *fakeReminderScheduler) delaysFor(reminderName string) []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]time.Duration, 0, len(r.registered))
	for i, entry := range r.registered {
		if strings.HasSuffix(entry, "/"+reminderName) && i < len(r.delays) {
			out = append(out, r.delays[i])
		}
	}
	return out
}

func newTestMergeActor(t *testing.T, actorID string, slotMgr *fakeSlotManager, disp *fakeMergeWorkerDispatcher, cfg *fakeConfigResolver, notifier *fakeRunMergeNotifier, rem *fakeReminderScheduler) (*merge.MergeActor, *memoryStateManager) {
	t.Helper()
	sm := newMemoryStateManager()
	a := merge.NewMergeActor(merge.Options{
		ConfigResolver:    cfg,
		SlotManager:       slotMgr,
		WorkerDispatcher:  disp,
		RunNotifier:       notifier,
		ReminderScheduler: rem,
		SlotRetryInterval: 50 * time.Millisecond,
	})
	a.SetID(actorID)
	a.SetStateManager(sm)
	return a, sm
}

func TestMergeActorIDAndEffectiveTargetBranch(t *testing.T) {
	t.Parallel()

	// Every merge node always targets the Run-exclusive managed branch (056b removed
	// merge.target_branch, so there is no shared branch and no shared flag any more).
	bDefault, err := merge.EffectiveTargetBranch("run-1", "merge.integrate")
	require.NoError(t, err)
	assert.Equal(t, git.WorkBranchName("run-1", "merge.integrate"), bDefault)

	// Blank run id or node address is rejected.
	_, err = merge.EffectiveTargetBranch("   ", "merge.integrate")
	require.ErrorIs(t, err, merge.ErrInvalidTarget)
	_, err = merge.EffectiveTargetBranch("run-1", "  ")
	require.ErrorIs(t, err, merge.ErrInvalidTarget)

	// MergeActorID is deterministic 64-char lowercase hex and normalizes URLs & branches.
	id1, err := merge.MergeActorID("https://github.com/Org/Repo.git/", "refs/heads/release/v1")
	require.NoError(t, err)
	id2, err := merge.MergeActorID("HTTPS://GITHUB.COM/Org/Repo", "release/v1")
	require.NoError(t, err)
	assert.Equal(t, id1, id2)
	assert.Regexp(t, regexp.MustCompile(`^[0-9a-f]{64}$`), id1)

	idOther, err := merge.MergeActorID("https://github.com/Org/Repo", "main")
	require.NoError(t, err)
	assert.NotEqual(t, id1, idOther)
}

func TestMergeActor_ConcurrentEnqueueSerialDispatchAndConflictProgression(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	actorID, err := merge.MergeActorID("https://example.com/org/repo.git", git.WorkBranchName("run-1", "merge.int"))
	require.NoError(t, err)

	slots := newFakeSlotManager(4)
	disp := &fakeMergeWorkerDispatcher{}
	notifier := &fakeRunMergeNotifier{}
	rem := &fakeReminderScheduler{}
	a, _ := newTestMergeActor(t, actorID, slots, disp, &fakeConfigResolver{}, notifier, rem)

	// Concurrently enqueue W1, W2, W3.
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for _, item := range []struct {
		src    string
		branch string
	}{
		{"worker.w1", "sofa/work/run-1/w1"},
		{"worker.w2", "sofa/work/run-1/w2"},
		{"worker.w3", "sofa/work/run-1/w3"},
	} {
		wg.Add(1)
		go func(src, branch string) {
			defer wg.Done()
			resp, eErr := a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
				RunID:           "run-1",
				MergeNodeAddr:   "merge.int",
				MergeEpoch:      1,
				SourceNodeAddr:  src,
				SourceEpoch:     1,
				RepoURL:         "https://example.com/org/repo.git",
				BasedSource:     "main",
				BaseSHA:         sha1,
				CandidateBranch: branch,
				Sandbox:         sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
			})
			if eErr != nil {
				errs <- eErr
				return
			}
			if !resp.Accepted {
				errs <- errors.New("expected Accepted=true")
			}
		}(item.src, item.branch)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		require.NoError(t, e)
	}

	// Strictly 1 IN_FLIGHT at a time; remaining 2 are PENDING in Queue.
	started := disp.Started()
	require.Len(t, started, 1)
	first := started[0].Req
	assert.Nil(t, first.SecretKeys, "a merge ticket without resolved config keys must dispatch no secret keys")

	st1, err := a.GetState(ctx, &merge.GetMergeStateReq{})
	require.NoError(t, err)
	require.NotNil(t, st1.InFlight)
	assert.Equal(t, first.RequestID, st1.InFlight.RequestID)
	assert.Equal(t, merge.TicketStatusInFlight, st1.InFlight.Status)
	assert.Len(t, st1.Queue, 2)
	assert.Equal(t, 1, slots.ActiveCount())

	secondQueued := st1.Queue[0]
	thirdQueued := st1.Queue[1]

	// First candidate fails rebase due to conflict -> MergeStatusReworkSource.
	// Target branch must remain unchanged and second candidate MUST immediately dispatch!
	rep1, err := a.ReportCandidateResult(ctx, &daemon.MergeOutcomeReport{
		RequestID:       first.RequestID,
		RunID:           "run-1",
		MergeNodeAddr:   "merge.int",
		Epoch:           1,
		CandidateBranch: first.CandidateBranch,
		LeaseID:         first.LeaseID,
		LeaseKey:        first.LeaseKey,
		ProcessID:       first.ProcessID,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusReworkSource,
			TargetBranch:    git.WorkBranchName("run-1", "merge.int"),
			LatestTargetSHA: sha1,
			ConflictFiles:   []string{"shared.txt"},
			FailureReport:   "rebase conflict on shared.txt",
		},
	})
	require.NoError(t, err)
	assert.True(t, rep1.Accepted)
	assert.False(t, rep1.IgnoredStale)

	notifs := notifier.Notifications()
	require.Len(t, notifs, 1)
	assert.Equal(t, first.RequestID, notifs[0].RequestID)
	assert.Equal(t, runner.MergeStatusReworkSource, notifs[0].Result.Status)
	assert.Equal(t, sha1, notifs[0].Result.LatestTargetSHA)
	assert.Equal(t, []string{"shared.txt"}, notifs[0].Result.ConflictFiles)

	// Second candidate must already be IN_FLIGHT!
	started = disp.Started()
	require.Len(t, started, 2)
	assert.Equal(t, secondQueued.RequestID, started[1].Req.RequestID)

	st2, err := a.GetState(ctx, &merge.GetMergeStateReq{})
	require.NoError(t, err)
	require.NotNil(t, st2.InFlight)
	assert.Equal(t, secondQueued.RequestID, st2.InFlight.RequestID)
	require.Len(t, st2.Queue, 1)
	assert.Equal(t, thirdQueued.RequestID, st2.Queue[0].RequestID)

	// Second candidate succeeds -> LatestTargetSHA advances to sha2 -> third candidate dispatches!
	_, err = a.ReportCandidateResult(ctx, &daemon.MergeOutcomeReport{
		RequestID:       started[1].Req.RequestID,
		RunID:           "run-1",
		MergeNodeAddr:   "merge.int",
		Epoch:           1,
		CandidateBranch: started[1].Req.CandidateBranch,
		LeaseID:         started[1].Req.LeaseID,
		LeaseKey:        started[1].Req.LeaseKey,
		ProcessID:       started[1].Req.ProcessID,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusSucceeded,
			TargetBranch:    git.WorkBranchName("run-1", "merge.int"),
			LatestTargetSHA: sha2,
			MergedCommitSHA: sha2,
		},
	})
	require.NoError(t, err)

	started = disp.Started()
	require.Len(t, started, 3)
	assert.Equal(t, thirdQueued.RequestID, started[2].Req.RequestID)

	// Third candidate succeeds -> LatestTargetSHA advances to sha3 -> queue empty.
	_, err = a.ReportCandidateResult(ctx, &daemon.MergeOutcomeReport{
		RequestID:       started[2].Req.RequestID,
		RunID:           "run-1",
		MergeNodeAddr:   "merge.int",
		Epoch:           1,
		CandidateBranch: started[2].Req.CandidateBranch,
		LeaseID:         started[2].Req.LeaseID,
		LeaseKey:        started[2].Req.LeaseKey,
		ProcessID:       started[2].Req.ProcessID,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusSucceeded,
			TargetBranch:    git.WorkBranchName("run-1", "merge.int"),
			LatestTargetSHA: sha3,
			MergedCommitSHA: sha3,
		},
	})
	require.NoError(t, err)

	stFinal, err := a.GetState(ctx, &merge.GetMergeStateReq{})
	require.NoError(t, err)
	assert.Nil(t, stFinal.InFlight)
	assert.Empty(t, stFinal.Queue)
	assert.Equal(t, sha3, stFinal.LatestTargetSHA)
	assert.Equal(t, 0, slots.ActiveCount())
}

func TestMergeActor_IdempotentEnqueueAndSourceEpochIncrement(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	actorID, err := merge.MergeActorID("https://example.com/org/repo.git", git.WorkBranchName("run-idem", "merge.int"))
	require.NoError(t, err)

	slots := newFakeSlotManager(2)
	disp := &fakeMergeWorkerDispatcher{}
	notifier := &fakeRunMergeNotifier{}
	a, _ := newTestMergeActor(t, actorID, slots, disp, &fakeConfigResolver{}, notifier, &fakeReminderScheduler{})

	req1 := &merge.EnqueueCandidateReq{
		RunID:           "run-idem",
		MergeNodeAddr:   "merge.int",
		MergeEpoch:      1,
		SourceNodeAddr:  "worker.a",
		SourceEpoch:     1,
		RepoURL:         "https://example.com/org/repo.git",
		BasedSource:     "main",
		BaseSHA:         sha1,
		CandidateBranch: "sofa/work/run-idem/a",
		Sandbox:         sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
	}

	r1, err := a.EnqueueCandidate(ctx, req1)
	require.NoError(t, err)
	assert.True(t, r1.Accepted)
	assert.False(t, r1.Deduplicated)
	require.Len(t, disp.Started(), 1)

	// Duplicate while IN_FLIGHT is deduplicated.
	r1Dup, err := a.EnqueueCandidate(ctx, req1)
	require.NoError(t, err)
	assert.True(t, r1Dup.Accepted)
	assert.True(t, r1Dup.Deduplicated)
	assert.Equal(t, r1.Ticket.RequestID, r1Dup.Ticket.RequestID)
	assert.Len(t, disp.Started(), 1)

	// Report REWORK_REQUIRED with LatestTargetSHA = sha2.
	started := disp.Started()[0].Req
	_, err = a.ReportCandidateResult(ctx, &daemon.MergeOutcomeReport{
		RequestID:       started.RequestID,
		RunID:           "run-idem",
		MergeNodeAddr:   "merge.int",
		Epoch:           1,
		CandidateBranch: started.CandidateBranch,
		LeaseID:         started.LeaseID,
		ProcessID:       started.ProcessID,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusReworkSource,
			TargetBranch:    git.WorkBranchName("run-idem", "merge.int"),
			LatestTargetSHA: sha2,
			GatekeeperFailure: &sandboxruntime.GatekeeperFailure{
				Name:     "unit_test",
				ExitCode: 1,
			},
			FailureReport: "gatekeeper unit_test exited 1",
		},
	})
	require.NoError(t, err)

	// Duplicate after REWORK_REQUIRED at same SourceEpoch=1 is still deduplicated.
	r1DupAfter, err := a.EnqueueCandidate(ctx, req1)
	require.NoError(t, err)
	assert.True(t, r1DupAfter.Accepted)
	assert.True(t, r1DupAfter.Deduplicated)
	assert.Equal(t, merge.TicketStatusReworkRequired, r1DupAfter.Ticket.Status)
	assert.Len(t, disp.Started(), 1)

	// After source repairs and increments SourceEpoch -> 2, enqueue creates a new ticket & dispatches!
	req2 := *req1
	req2.SourceEpoch = 2
	req2.BaseSHA = sha2
	r2, err := a.EnqueueCandidate(ctx, &req2)
	require.NoError(t, err)
	assert.True(t, r2.Accepted)
	assert.False(t, r2.Deduplicated)
	assert.NotEqual(t, r1.Ticket.RequestID, r2.Ticket.RequestID)
	require.Len(t, disp.Started(), 2)
}

func TestMergeActor_AlwaysRegistersManagedMergeBranchAndRequeuesAfterEpochBump(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// Every merge node targets the Run-exclusive managed branch, so MergeActor MUST always
	// register KindMergeBranch in the Run ledger before dispatch (056b removed target_branch).
	defBranch := git.WorkBranchName("run-def", "merge.int")
	defID, err := merge.MergeActorID("https://example.com/repo.git", defBranch)
	require.NoError(t, err)

	defSlots := newFakeSlotManager(2)
	defDisp := &fakeMergeWorkerDispatcher{}
	defNotif := &fakeRunMergeNotifier{}
	defActor, _ := newTestMergeActor(t, defID, defSlots, defDisp, &fakeConfigResolver{}, defNotif, &fakeReminderScheduler{})

	_, err = defActor.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
		RunID:           "run-def",
		MergeNodeAddr:   "merge.int",
		MergeEpoch:      1,
		SourceNodeAddr:  "worker.w1",
		SourceEpoch:     1,
		RepoURL:         "https://example.com/repo.git",
		BasedSource:     "main",
		BaseSHA:         sha1,
		CandidateBranch: "sofa/work/run-def/w1",
		Sandbox:         sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
	})
	require.NoError(t, err)

	branches := defNotif.Branches()
	require.Len(t, branches, 1)
	assert.Equal(t, git.KindMergeBranch, branches[0].Kind)
	assert.Equal(t, defBranch, branches[0].Branch)
	assert.Equal(t, sha1, branches[0].BaseSHA)

	defStarted := defDisp.Started()
	require.Len(t, defStarted, 1)

	_, err = defActor.ReportCandidateResult(ctx, &daemon.MergeOutcomeReport{
		RequestID:       defStarted[0].Req.RequestID,
		RunID:           "run-def",
		MergeNodeAddr:   "merge.int",
		Epoch:           1,
		CandidateBranch: defStarted[0].Req.CandidateBranch,
		LeaseID:         defStarted[0].Req.LeaseID,
		ProcessID:       defStarted[0].Req.ProcessID,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusSucceeded,
			TargetBranch:    defBranch,
			LatestTargetSHA: sha2,
			MergedCommitSHA: sha2,
		},
	})
	require.NoError(t, err)

	defNotifs := defNotif.Notifications()
	require.Len(t, defNotifs, 1)
	assert.Equal(t, defBranch, defNotifs[0].TargetBranch)

	// Rerun of Run-exclusive merge node at MergeEpoch: 2 with same upstream SourceEpoch: 1 MUST NOT deduplicate,
	// MUST re-register KindMergeBranch with Epoch: 2, and MUST execute cleanly.
	rerunResp, err := defActor.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
		RunID:           "run-def",
		MergeNodeAddr:   "merge.int",
		MergeEpoch:      2,
		SourceNodeAddr:  "worker.w1",
		SourceEpoch:     1,
		RepoURL:         "https://example.com/repo.git",
		BasedSource:     "main",
		BaseSHA:         sha1,
		CandidateBranch: "sofa/work/run-def/w1",
		Sandbox:         sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
	})
	require.NoError(t, err)
	assert.True(t, rerunResp.Accepted)
	assert.False(t, rerunResp.Deduplicated)
	assert.NotEqual(t, defStarted[0].Req.RequestID, rerunResp.Ticket.RequestID)

	branchesAfterRerun := defNotif.Branches()
	require.Len(t, branchesAfterRerun, 2)
	assert.Equal(t, git.KindMergeBranch, branchesAfterRerun[1].Kind)
	assert.Equal(t, uint64(2), branchesAfterRerun[1].Epoch)
	assert.Equal(t, defBranch, branchesAfterRerun[1].Branch)
	assert.Equal(t, sha1, branchesAfterRerun[1].BaseSHA)

	defStartedAfter := defDisp.Started()
	require.Len(t, defStartedAfter, 2)
	assert.Equal(t, uint64(2), defStartedAfter[1].Req.Epoch)
	assert.Equal(t, rerunResp.Ticket.RequestID, defStartedAfter[1].Req.RequestID)

	_, err = defActor.ReportCandidateResult(ctx, &daemon.MergeOutcomeReport{
		RequestID:       defStartedAfter[1].Req.RequestID,
		RunID:           "run-def",
		MergeNodeAddr:   "merge.int",
		Epoch:           2,
		CandidateBranch: defStartedAfter[1].Req.CandidateBranch,
		LeaseID:         defStartedAfter[1].Req.LeaseID,
		ProcessID:       defStartedAfter[1].Req.ProcessID,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusSucceeded,
			TargetBranch:    defBranch,
			LatestTargetSHA: sha3,
			MergedCommitSHA: sha3,
		},
	})
	require.NoError(t, err)
	require.Len(t, defNotif.Notifications(), 2)
	assert.Equal(t, uint64(2), defNotif.Notifications()[1].MergeEpoch)
	assert.Equal(t, sha3, defNotif.Notifications()[1].Result.MergedCommitSHA)

}

func TestMergeActor_SlotSaturationReminderAndDispatchFailure(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	actorID, err := merge.MergeActorID("https://example.com/repo.git", "integration")
	require.NoError(t, err)

	// Capacity = 0 initially (saturated).
	slots := newFakeSlotManager(0)
	disp := &fakeMergeWorkerDispatcher{}
	rem := &fakeReminderScheduler{}
	a, sm := newTestMergeActor(t, actorID, slots, disp, &fakeConfigResolver{}, &fakeRunMergeNotifier{}, rem)

	resp, err := a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
		RunID:           "run-sat",
		MergeNodeAddr:   "merge.int",
		MergeEpoch:      1,
		SourceNodeAddr:  "worker.w1",
		SourceEpoch:     1,
		RepoURL:         "https://example.com/repo.git",
		CandidateBranch: "sofa/work/run-sat/w1",
		Sandbox:         sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
	})
	require.NoError(t, err)
	assert.True(t, resp.Accepted)
	assert.Empty(t, disp.Started())
	assert.NotEmpty(t, rem.registered)

	// Open capacity and simulate RunMergeCandidate failing first, then succeeding on next reminder.
	slots.mu.Lock()
	slots.capacity = 1
	slots.mu.Unlock()
	disp.mu.Lock()
	disp.startErr = errors.New("worker rpc timeout")
	disp.mu.Unlock()

	savesBefore := sm.SaveCount()
	a.ReminderCall(merge.DefaultSlotRetryReminderName, nil, "50ms", "50ms")
	assert.Greater(t, sm.SaveCount(), savesBefore, "ReminderCall must explicitly Set+Save state")
	assert.Equal(t, 0, slots.ActiveCount(), "failed RunMergeCandidate must release slot immediately")
	require.Len(t, slots.suspects, 1)

	stAfterFail, err := a.GetState(ctx, &merge.GetMergeStateReq{})
	require.NoError(t, err)
	assert.Nil(t, stAfterFail.InFlight)
	require.Len(t, stAfterFail.Queue, 1)
	assert.Equal(t, merge.TicketStatusPending, stAfterFail.Queue[0].Status)

	// Clear dispatch error and trigger ReminderCall again -> succeeds!
	disp.mu.Lock()
	disp.startErr = nil
	disp.mu.Unlock()

	a.ReminderCall(merge.DefaultSlotRetryReminderName, nil, "50ms", "50ms")
	stAfterOK, err := a.GetState(ctx, &merge.GetMergeStateReq{})
	require.NoError(t, err)
	require.NotNil(t, stAfterOK.InFlight)
	assert.Empty(t, stAfterOK.Queue)
	assert.NotEmpty(t, rem.unregistered)
}

func TestMergeActor_OnWorkerDeadRequeuesHeadAndRejectsZombieReport(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	actorID, err := merge.MergeActorID("https://example.com/repo.git", "integration")
	require.NoError(t, err)

	slots := newFakeSlotManager(2)
	slots.nextPID = "proc-dead"
	slots.nextApp = "sofa-worker-proc-dead"
	disp := &fakeMergeWorkerDispatcher{}
	notifier := &fakeRunMergeNotifier{}
	a, _ := newTestMergeActor(t, actorID, slots, disp, &fakeConfigResolver{}, notifier, &fakeReminderScheduler{})

	for _, w := range []string{"worker.w1", "worker.w2"} {
		_, eErr := a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
			RunID:           "run-dead",
			MergeNodeAddr:   "merge.int",
			MergeEpoch:      1,
			SourceNodeAddr:  w,
			SourceEpoch:     1,
			RepoURL:         "https://example.com/repo.git",
			CandidateBranch: "sofa/work/run-dead/" + w,
			Sandbox:         sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
		})
		require.NoError(t, eErr)
	}

	require.Len(t, disp.Started(), 1)
	deadCall := disp.Started()[0].Req
	assert.Equal(t, "proc-dead", deadCall.ProcessID)

	// Simulate ProcessRegistryActor purging dead worker's slot and switching healthy target worker.
	slots.mu.Lock()
	delete(slots.active, deadCall.LeaseID)
	slots.nextPID = "proc-healthy"
	slots.nextApp = "sofa-worker-proc-healthy"
	slots.mu.Unlock()

	deadResp, err := a.OnWorkerDead(ctx, &registry.WorkerDeadNotification{
		LeaseID:   deadCall.LeaseID,
		LeaseKey:  deadCall.LeaseKey,
		ProcessID: "proc-dead",
		AppID:     "sofa-worker-proc-dead",
		Reason:    "missed 3 probes",
	})
	require.NoError(t, err)
	assert.True(t, deadResp.Handled)
	assert.Equal(t, deadCall.RequestID, deadResp.RequestID)

	// W1 (NOT W2!) must be re-dispatched onto proc-healthy with a NEW LeaseID!
	require.Len(t, disp.Started(), 2)
	retryCall := disp.Started()[1].Req
	assert.Equal(t, deadCall.RequestID, retryCall.RequestID)
	assert.Equal(t, "proc-healthy", retryCall.ProcessID)
	assert.NotEqual(t, deadCall.LeaseID, retryCall.LeaseID)

	// Late zombie ReportCandidateResult with old LeaseID MUST be ignored!
	zombieResp, err := a.ReportCandidateResult(ctx, &daemon.MergeOutcomeReport{
		RequestID:       deadCall.RequestID,
		RunID:           "run-dead",
		MergeNodeAddr:   "merge.int",
		Epoch:           1,
		CandidateBranch: deadCall.CandidateBranch,
		LeaseID:         deadCall.LeaseID,
		ProcessID:       "proc-dead",
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusSucceeded,
			TargetBranch:    "integration",
			LatestTargetSHA: sha4,
			MergedCommitSHA: sha4,
		},
	})
	require.NoError(t, err)
	assert.False(t, zombieResp.Accepted)
	assert.True(t, zombieResp.IgnoredStale)

	// W1 is still IN_FLIGHT on proc-healthy, W2 still waiting in Queue.
	stMid, err := a.GetState(ctx, &merge.GetMergeStateReq{})
	require.NoError(t, err)
	require.NotNil(t, stMid.InFlight)
	assert.Equal(t, retryCall.LeaseID, stMid.InFlight.LeaseID)
	require.Len(t, stMid.Queue, 1)

	// Healthy worker finishes W1 -> W2 immediately dispatches!
	okResp, err := a.ReportCandidateResult(ctx, &daemon.MergeOutcomeReport{
		RequestID:       retryCall.RequestID,
		RunID:           "run-dead",
		MergeNodeAddr:   "merge.int",
		Epoch:           1,
		CandidateBranch: retryCall.CandidateBranch,
		LeaseID:         retryCall.LeaseID,
		ProcessID:       "proc-healthy",
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusSucceeded,
			TargetBranch:    "integration",
			LatestTargetSHA: sha2,
			MergedCommitSHA: sha2,
		},
	})
	require.NoError(t, err)
	assert.True(t, okResp.Accepted)
	require.Len(t, disp.Started(), 3)
	assert.Equal(t, "sofa/work/run-dead/worker.w2", disp.Started()[2].Req.CandidateBranch)
}

func TestMergeActor_CancelByRunAbortsInFlightAndAdvancesOtherRun(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	sharedTarget := "integration"
	actorID, err := merge.MergeActorID("https://example.com/repo.git", sharedTarget)
	require.NoError(t, err)

	slots := newFakeSlotManager(2)
	disp := &fakeMergeWorkerDispatcher{}
	notifier := &fakeRunMergeNotifier{}
	a, _ := newTestMergeActor(t, actorID, slots, disp, &fakeConfigResolver{}, notifier, &fakeReminderScheduler{})

	// Enqueue run-A (W1, W2) and run-B (W3) onto the shared integration target.
	_, err = a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
		RunID:           "run-A",
		MergeNodeAddr:   "merge.int",
		MergeEpoch:      1,
		SourceNodeAddr:  "worker.a1",
		SourceEpoch:     1,
		RepoURL:         "https://example.com/repo.git",
		CandidateBranch: "sofa/work/run-A/a1",
		Sandbox:         sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
	})
	require.NoError(t, err)

	_, err = a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
		RunID:           "run-A",
		MergeNodeAddr:   "merge.int",
		MergeEpoch:      1,
		SourceNodeAddr:  "worker.a2",
		SourceEpoch:     1,
		RepoURL:         "https://example.com/repo.git",
		CandidateBranch: "sofa/work/run-A/a2",
		Sandbox:         sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
	})
	require.NoError(t, err)

	rB, err := a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
		RunID:           "run-B",
		MergeNodeAddr:   "merge.int",
		MergeEpoch:      1,
		SourceNodeAddr:  "worker.b1",
		SourceEpoch:     1,
		RepoURL:         "https://example.com/repo.git",
		CandidateBranch: "sofa/work/run-B/b1",
		Sandbox:         sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
	})
	require.NoError(t, err)

	require.Len(t, disp.Started(), 1)
	inFlightA1 := disp.Started()[0].Req

	// CancelByRun("run-A"): must cancel W2 (PENDING), abort W1 (IN_FLIGHT), release W1's slot, and immediately dispatch run-B (W3)!
	cancelResp, err := a.CancelByRun(ctx, &merge.CancelByRunReq{
		RunID:  "run-A",
		Reason: "immediate pause",
	})
	require.NoError(t, err)
	assert.Equal(t, 1, cancelResp.CancelledPending)
	assert.True(t, cancelResp.CancelledInFlight)
	assert.True(t, cancelResp.AbortedWorker)
	assert.Equal(t, inFlightA1.RequestID, cancelResp.InFlightRequestID)

	aborted := disp.Aborted()
	require.Len(t, aborted, 1)
	assert.Equal(t, inFlightA1.RequestID, aborted[0].Req.RequestID)

	// run-B MUST now be IN_FLIGHT!
	require.Len(t, disp.Started(), 2)
	assert.Equal(t, rB.Ticket.RequestID, disp.Started()[1].Req.RequestID)

	// Late aborted report from run-A W1 is ignored without disrupting run-B.
	lateResp, err := a.ReportCandidateResult(ctx, &daemon.MergeOutcomeReport{
		RequestID:       inFlightA1.RequestID,
		RunID:           "run-A",
		MergeNodeAddr:   "merge.int",
		Epoch:           1,
		CandidateBranch: inFlightA1.CandidateBranch,
		LeaseID:         inFlightA1.LeaseID,
		Aborted:         true,
	})
	require.NoError(t, err)
	assert.False(t, lateResp.Accepted)
	assert.True(t, lateResp.IgnoredStale)

	stAfter, err := a.GetState(ctx, &merge.GetMergeStateReq{})
	require.NoError(t, err)
	require.NotNil(t, stAfter.InFlight)
	assert.Equal(t, rB.Ticket.RequestID, stAfter.InFlight.RequestID)
	assert.Empty(t, stAfter.Queue)

	// Resuming run-A after immediate pause can re-enqueue (run-A, merge.int, worker.a2, 1) without being blocked by CANCELLED history.
	rA2Resume, err := a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
		RunID:           "run-A",
		MergeNodeAddr:   "merge.int",
		MergeEpoch:      2,
		SourceNodeAddr:  "worker.a2",
		SourceEpoch:     1,
		RepoURL:         "https://example.com/repo.git",
		CandidateBranch: "sofa/work/run-A/a2",
		Sandbox:         sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
	})
	require.NoError(t, err)
	assert.True(t, rA2Resume.Accepted)
	assert.False(t, rA2Resume.Deduplicated)
}

func TestMergeActor_GitCredentialMaterializationAndMissingKeyError(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	sharedTarget := "main"
	actorID, err := merge.MergeActorID("https://example.com/repo.git", sharedTarget)
	require.NoError(t, err)

	tokRef := "GIT_PUSH_TOKEN"
	cfg := &fakeConfigResolver{
		values: map[string]string{
			"GIT_PUSH_TOKEN": "resolved-secret-token",
		},
		secretKeys: []string{"GIT_PUSH_TOKEN"},
	}
	slots := newFakeSlotManager(2)
	disp := &fakeMergeWorkerDispatcher{}
	notifier := &fakeRunMergeNotifier{}
	a, _ := newTestMergeActor(t, actorID, slots, disp, cfg, notifier, &fakeReminderScheduler{})

	// First ticket asks for MISSING_KEY -> must notify error, dequeue, and proceed to second ticket!
	missingRef := "MISSING_KEY"
	_, err = a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
		RunID:           "run-cred",
		MergeNodeAddr:   "merge.int",
		MergeEpoch:      1,
		SourceNodeAddr:  "worker.bad",
		SourceEpoch:     1,
		RepoURL:         "https://example.com/repo.git",
		CandidateBranch: "sofa/work/run-cred/bad",
		TokenRef:        &missingRef,
		Sandbox:         sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
	})
	require.NoError(t, err)

	// Bad ticket must have been dequeued and reported to RunActor, leaving queue ready for valid ticket.
	notifs := notifier.Notifications()
	require.Len(t, notifs, 1)
	assert.Equal(t, "worker.bad", notifs[0].SourceNodeAddr)
	assert.Contains(t, strings.ToLower(notifs[0].ErrorMessage), "missing")
	assert.Empty(t, disp.Started())

	// Second ticket has valid TokenRef -> resolved into ResolvedEnv and Auth!
	_, err = a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
		RunID:           "run-cred",
		MergeNodeAddr:   "merge.int",
		MergeEpoch:      1,
		SourceNodeAddr:  "worker.good",
		SourceEpoch:     1,
		Namespace:       "prod",
		RepoURL:         "https://example.com/repo.git",
		CandidateBranch: "sofa/work/run-cred/good",
		TokenRef:        &tokRef,
		Sandbox:         sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
	})
	require.NoError(t, err)

	started := disp.Started()
	require.Len(t, started, 1)
	require.NotNil(t, started[0].Req.Auth.TokenRef)
	assert.Equal(t, "GIT_PUSH_TOKEN", *started[0].Req.Auth.TokenRef)
	assert.Equal(t, "resolved-secret-token", started[0].Req.ResolvedEnv["GIT_PUSH_TOKEN"])
	assert.Equal(t, []string{"GIT_PUSH_TOKEN"}, started[0].Req.SecretKeys,
		"the config resolver's secret key set must reach the merge worker")
}

func TestMergeActor_OutboxStopsRetryingOnStaleOrDeletedRun(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		ack       *merge.MergeAckResult
		errorCode string
		runStatus string
	}{
		{
			name:      "stale",
			ack:       &merge.MergeAckResult{IgnoredStale: true, RunStatus: "RUNNING"},
			runStatus: "RUNNING",
		},
		{
			name:      "not found",
			ack:       &merge.MergeAckResult{ErrorCode: "NOT_FOUND"},
			errorCode: "NOT_FOUND",
		},
		{
			name:      "deleted",
			ack:       &merge.MergeAckResult{RunStatus: "DELETED"},
			runStatus: "DELETED",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			actorID, err := merge.MergeActorID("https://example.com/org/repo.git", git.WorkBranchName("run-ack-settle", "merge.int"))
			require.NoError(t, err)

			slots := newFakeSlotManager(1)
			disp := &fakeMergeWorkerDispatcher{}
			notifier := &fakeRunMergeNotifier{}
			ackCalls := 0
			notifier.resultFn = func(merge.MergeCandidateNotification) (*merge.MergeAckResult, error) {
				ackCalls++
				if ackCalls == 1 {
					return nil, errors.New("run unavailable")
				}
				return tc.ack, nil
			}
			rem := &fakeReminderScheduler{}
			a, _ := newTestMergeActor(t, actorID, slots, disp, &fakeConfigResolver{}, notifier, rem)

			_, err = a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
				RunID:           "run-ack-settle",
				MergeNodeAddr:   "merge.int",
				MergeEpoch:      1,
				SourceNodeAddr:  "worker.a",
				SourceEpoch:     1,
				RepoURL:         "https://example.com/org/repo.git",
				BasedSource:     "main",
				BaseSHA:         sha1,
				CandidateBranch: "sofa/work/run-ack-settle/a",
				Sandbox:         sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
			})
			require.NoError(t, err)
			require.Len(t, disp.Started(), 1)
			started := disp.Started()[0].Req

			_, err = a.ReportCandidateResult(ctx, &daemon.MergeOutcomeReport{
				RequestID: started.RequestID,
				LeaseID:   started.LeaseID,
				ProcessID: started.ProcessID,
				Result: runner.MergeCandidateResult{
					Status:          runner.MergeStatusSucceeded,
					TargetBranch:    git.WorkBranchName("run-ack-settle", "merge.int"),
					LatestTargetSHA: sha2,
					MergedCommitSHA: sha2,
				},
			})
			require.NoError(t, err)
			require.Contains(t, rem.registered, merge.ActorType+"/"+actorID+"/"+merge.DefaultAckRetryReminderName)

			a.ReminderCall(merge.DefaultAckRetryReminderName, nil, merge.DefaultAckRetryReminderName, "5s")
			assert.Equal(t, 2, ackCalls)
			assert.Contains(t, rem.unregistered, merge.ActorType+"/"+actorID+"/"+merge.DefaultAckRetryReminderName)

			// A second reminder is harmless: there is no outstanding acknowledgement to resend.
			a.ReminderCall(merge.DefaultAckRetryReminderName, nil, merge.DefaultAckRetryReminderName, "5s")
			assert.Equal(t, 2, ackCalls)
		})
	}
}

func TestMergeActor_DeduplicatesFailedTicketButAllowsRetryAfterCancelled(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	actorID, err := merge.MergeActorID("https://example.com/org/repo.git", git.WorkBranchName("run-terminal", "merge.int"))
	require.NoError(t, err)

	slots := newFakeSlotManager(1)
	disp := &fakeMergeWorkerDispatcher{}
	notifier := &fakeRunMergeNotifier{}
	a, _ := newTestMergeActor(t, actorID, slots, disp, &fakeConfigResolver{}, notifier, &fakeReminderScheduler{})
	baseReq := func(source string) *merge.EnqueueCandidateReq {
		return &merge.EnqueueCandidateReq{
			RunID:           "run-terminal",
			MergeNodeAddr:   "merge.int",
			MergeEpoch:      1,
			SourceNodeAddr:  source,
			SourceEpoch:     1,
			RepoURL:         "https://example.com/org/repo.git",
			BasedSource:     "main",
			BaseSHA:         sha1,
			CandidateBranch: git.WorkBranchName("run-terminal", source),
			Sandbox:         sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
		}
	}

	failedReq := baseReq("worker.failed")
	first, err := a.EnqueueCandidate(ctx, failedReq)
	require.NoError(t, err)
	require.False(t, first.Deduplicated)
	startedFailed := disp.Started()[0].Req
	_, err = a.ReportCandidateResult(ctx, &daemon.MergeOutcomeReport{
		RequestID:  startedFailed.RequestID,
		LeaseID:    startedFailed.LeaseID,
		ProcessID:  startedFailed.ProcessID,
		ErrMessage: "git authentication failed",
	})
	require.NoError(t, err)

	failedAgain, err := a.EnqueueCandidate(ctx, failedReq)
	require.NoError(t, err)
	assert.True(t, failedAgain.Deduplicated, "hard-failed tickets must remain terminal")
	assert.Equal(t, merge.TicketStatusFailed, failedAgain.Ticket.Status)
	assert.Len(t, disp.Started(), 1, "a failed terminal ticket must not be dispatched again")

	cancelledReq := baseReq("worker.cancelled")
	beforeCancel, err := a.EnqueueCandidate(ctx, cancelledReq)
	require.NoError(t, err)
	require.False(t, beforeCancel.Deduplicated)
	require.Len(t, disp.Started(), 2)

	_, err = a.CancelByRun(ctx, &merge.CancelByRunReq{
		RunID:         "run-terminal",
		MergeNodeAddr: "merge.int",
		Reason:        "pause:immediate",
	})
	require.NoError(t, err)

	afterResume, err := a.EnqueueCandidate(ctx, cancelledReq)
	require.NoError(t, err)
	assert.False(t, afterResume.Deduplicated, "cancelled tickets must remain retryable at the same epoch")
	assert.NotEqual(t, beforeCancel.Ticket.RequestID, afterResume.Ticket.RequestID)
	assert.Len(t, disp.Started(), 3)
}

type mergeFakePresigner struct{}

var errMergeFakeNoStore = errors.New("mergeFakePresigner does not store objects")

func (mergeFakePresigner) Put(context.Context, string, io.Reader, string) (blob.ObjectMeta, error) {
	return blob.ObjectMeta{}, errMergeFakeNoStore
}

func (mergeFakePresigner) Get(context.Context, string, string) (io.ReadCloser, blob.ObjectMeta, error) {
	return nil, blob.ObjectMeta{}, errMergeFakeNoStore
}

func (mergeFakePresigner) Stat(context.Context, string) (blob.ObjectMeta, error) {
	return blob.ObjectMeta{}, errMergeFakeNoStore
}

func (mergeFakePresigner) Delete(context.Context, string) error { return errMergeFakeNoStore }

func (mergeFakePresigner) DeletePrefix(context.Context, string) error { return errMergeFakeNoStore }

func (mergeFakePresigner) PresignGet(_ context.Context, key string, _ time.Duration) (blob.PresignedURL, error) {
	return blob.PresignedURL{
		URL:       "https://presign.example/" + key + "?X-Amz-Signature=stub",
		Method:    http.MethodGet,
		ExpiresAt: time.Now().Add(blob.DefaultPresignTTL),
	}, nil
}

func (p mergeFakePresigner) PresignHead(ctx context.Context, key string, ttl time.Duration) (blob.PresignedURL, error) {
	out, err := p.PresignGet(ctx, key, ttl)
	out.Method = http.MethodHead
	return out, err
}

func (mergeFakePresigner) PresignPut(context.Context, string, string, int64, time.Duration) (blob.PresignedURL, error) {
	return blob.PresignedURL{}, errors.New("not needed")
}

var _ blob.Presigner = mergeFakePresigner{}

func newTestMergeActorWithStore(t *testing.T, actorID string, slotMgr *fakeSlotManager, disp *fakeMergeWorkerDispatcher, cfg *fakeConfigResolver, notifier *fakeRunMergeNotifier, rem *fakeReminderScheduler, store blob.Store) (*merge.MergeActor, *memoryStateManager) {
	t.Helper()
	sm := newMemoryStateManager()
	a := merge.NewMergeActor(merge.Options{
		ConfigResolver:    cfg,
		SlotManager:       slotMgr,
		WorkerDispatcher:  disp,
		RunNotifier:       notifier,
		ReminderScheduler: rem,
		SlotRetryInterval: 50 * time.Millisecond,
		BlobStore:         store,
	})
	a.SetID(actorID)
	a.SetStateManager(sm)
	return a, sm
}

func mergePresignTestReq(runID, planBlobKey string) *merge.EnqueueCandidateReq {
	return &merge.EnqueueCandidateReq{
		RunID:           runID,
		MergeNodeAddr:   "merge.int",
		MergeEpoch:      1,
		SourceNodeAddr:  "worker.a",
		SourceEpoch:     1,
		RepoURL:         "https://example.com/org/repo.git",
		BasedSource:     "main",
		BaseSHA:         sha1,
		CandidateBranch: "sofa/work/" + runID + "/a",
		Sandbox:         sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
		PlanBlobKey:     planBlobKey,
		PlanSHA256:      sha3,
	}
}

func TestMergeActor_DispatchPopulatesPresignedGetURLs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	actorID, err := merge.MergeActorID("https://example.com/org/repo.git", git.WorkBranchName("run-merge-presign", "merge.int"))
	require.NoError(t, err)
	disp := &fakeMergeWorkerDispatcher{}
	a, _ := newTestMergeActorWithStore(t, actorID, newFakeSlotManager(2), disp, &fakeConfigResolver{}, &fakeRunMergeNotifier{}, &fakeReminderScheduler{}, mergeFakePresigner{})

	planKey := "runs/run-merge-presign/plan/plan.sofaplan"
	resp, err := a.EnqueueCandidate(ctx, mergePresignTestReq("run-merge-presign", planKey))
	require.NoError(t, err)
	require.True(t, resp.Accepted)

	started := disp.Started()
	require.Len(t, started, 1)
	require.Contains(t, started[0].Req.PresignedGetURLs, planKey)
	assert.Contains(t, started[0].Req.PresignedGetURLs[planKey], planKey)
}

func TestMergeActor_DispatchWithoutPresignerKeepsURLMapEmpty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	actorID, err := merge.MergeActorID("https://example.com/org/repo.git", git.WorkBranchName("run-merge-local", "merge.int"))
	require.NoError(t, err)
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	disp := &fakeMergeWorkerDispatcher{}
	a, _ := newTestMergeActorWithStore(t, actorID, newFakeSlotManager(2), disp, &fakeConfigResolver{}, &fakeRunMergeNotifier{}, &fakeReminderScheduler{}, store)

	planKey := "runs/run-merge-local/plan/plan.sofaplan"
	resp, err := a.EnqueueCandidate(ctx, mergePresignTestReq("run-merge-local", planKey))
	require.NoError(t, err)
	require.True(t, resp.Accepted)

	started := disp.Started()
	require.Len(t, started, 1)
	assert.Empty(t, started[0].Req.PresignedGetURLs,
		"a non-Presigner store must leave the map empty without failing dispatch")
}

func TestMergeActor_CandidateTicketCarriesMergeStrategy(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		strategy string
		want     string
	}{
		{name: "explicit rebase", strategy: "rebase", want: "rebase"},
		{name: "merge commit", strategy: "merge", want: "merge"},
		{name: "squash", strategy: "squash", want: "squash"},
		{name: "omitted defaults to rebase", strategy: "", want: "rebase"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			runID := "run-strategy-" + strings.ReplaceAll(tc.name, " ", "-")
			actorID, err := merge.MergeActorID("https://example.com/org/repo.git", git.WorkBranchName(runID, "merge.int"))
			require.NoError(t, err)
			disp := &fakeMergeWorkerDispatcher{}
			a, _ := newTestMergeActor(t, actorID, newFakeSlotManager(2), disp, &fakeConfigResolver{}, &fakeRunMergeNotifier{}, &fakeReminderScheduler{})

			req := mergePresignTestReq(runID, "runs/"+runID+"/plan/plan.sofaplan")
			req.PlanBlobKey = ""
			req.PlanSHA256 = ""
			req.Strategy = tc.strategy
			resp, err := a.EnqueueCandidate(ctx, req)
			require.NoError(t, err)
			require.True(t, resp.Accepted)

			assert.Equal(t, tc.want, resp.Ticket.Strategy, "normalized strategy must persist on the queued ticket")

			started := disp.Started()
			require.Len(t, started, 1)
			assert.Equal(t, tc.want, started[0].Req.Strategy, "dispatch must forward the persisted strategy")
		})
	}
}

// TestMergeActor_ClaimRequestsHostCapabilityForHostSandbox pins the claim wire contract for the
// merge path: a host sandbox ticket must ask the registry for a host-capable worker and drop the
// container platform arch restriction, while a container ticket keeps both unchanged.
func TestMergeActor_ClaimRequestsHostCapabilityForHostSandbox(t *testing.T) {
	cases := []struct {
		name             string
		sandbox          sandboxspec.SandboxConfig
		wantHost         bool
		wantRequiredArch string
	}{
		{
			name:             "host sandbox claims host capability without a container arch",
			sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime},
			wantHost:         true,
			wantRequiredArch: "",
		},
		{
			name:             "container sandbox does not claim host capability",
			sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
			wantHost:         false,
			wantRequiredArch: "linux/arm64",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			actorID, err := merge.MergeActorID("https://example.com/org/repo.git", git.WorkBranchName("run-claim", "merge.int"))
			require.NoError(t, err)

			slots := newFakeSlotManager(2)
			disp := &fakeMergeWorkerDispatcher{}
			a, _ := newTestMergeActor(t, actorID, slots, disp, &fakeConfigResolver{}, &fakeRunMergeNotifier{}, &fakeReminderScheduler{})

			resp, err := a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
				RunID:           "run-claim",
				MergeNodeAddr:   "merge.int",
				MergeEpoch:      1,
				SourceNodeAddr:  "worker.a",
				SourceEpoch:     1,
				RepoURL:         "https://example.com/org/repo.git",
				BasedSource:     "main",
				BaseSHA:         sha1,
				CandidateBranch: "sofa/work/run-claim/a",
				RequiredArch:    "linux/arm64",
				Sandbox:         tc.sandbox,
			})
			require.NoError(t, err)
			require.True(t, resp.Accepted)

			claims := slots.Claims()
			require.Len(t, claims, 1)
			assert.Equal(t, tc.wantHost, claims[0].RequireHostSandbox)
			assert.Equal(t, tc.wantRequiredArch, claims[0].RequiredArch)
		})
	}
}

// TestMergeClaimPropagatesRunIDNodeAddrAndResourceDemand pins the slice-066 merge demand contract.
func TestMergeClaimPropagatesRunIDNodeAddrAndResourceDemand(t *testing.T) {
	ctx := context.Background()
	actorID, err := merge.MergeActorID("https://example.com/org/repo.git", git.WorkBranchName("run-demand", "merge.int"))
	require.NoError(t, err)

	slots := newFakeSlotManager(2)
	a, _ := newTestMergeActor(t, actorID, slots, &fakeMergeWorkerDispatcher{}, &fakeConfigResolver{}, &fakeRunMergeNotifier{}, &fakeReminderScheduler{})

	resp, err := a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
		RunID:           "run-demand",
		MergeNodeAddr:   "merge.int",
		MergeEpoch:      1,
		SourceNodeAddr:  "worker.a",
		SourceEpoch:     1,
		RepoURL:         "https://example.com/org/repo.git",
		BasedSource:     "main",
		BaseSHA:         sha1,
		CandidateBranch: "sofa/work/run-demand/a",
		RequiredArch:    "linux/amd64",
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "podman",
			Image:   "alpine:latest",
			Network: "none",
			Resources: &sandboxspec.ResourcesSpec{
				CPUs:   "1",
				Memory: "1GiB",
				Devices: []sandboxspec.DeviceSpec{
					{Name: "gpu", Count: 2},
				},
			},
			ContainerNesting: &sandboxspec.ContainerNestingSpec{
				Resources: &sandboxspec.ResourcesSpec{CPUs: "2", Memory: "2GiB"},
			},
			Constraints: []sandboxspec.ConstraintSpec{
				{Attribute: "meta.pool", Operator: "=", Value: "gpu-ci"},
			},
			Affinities: []sandboxspec.AffinitySpec{
				{Attribute: "zone", Operator: "=", Value: "a", Weight: 5},
			},
		},
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted)

	claims := slots.Claims()
	require.Len(t, claims, 1)
	claim := claims[0]
	assert.Equal(t, "run-demand", claim.RunID)
	assert.Equal(t, "merge.int", claim.NodeAddr)
	assert.Equal(t, "linux/amd64", claim.RequiredArch)
	assert.Equal(t, int64(3000), claim.MilliCPU)
	assert.Equal(t, uint64(3<<30), claim.MemoryBytes)
	require.Len(t, claim.RequestedDevices, 1)
	assert.Equal(t, "gpu", claim.RequestedDevices[0].Name)
	assert.Equal(t, 2, claim.RequestedDevices[0].Count)
	require.Len(t, claim.Constraints, 1)
	assert.Equal(t, "meta.pool", claim.Constraints[0].LTarget)
	assert.Equal(t, "gpu-ci", claim.Constraints[0].RTarget)
	require.Len(t, claim.Affinities, 1)
	assert.Equal(t, "zone", claim.Affinities[0].LTarget)
	assert.Equal(t, 5, claim.Affinities[0].Weight)
}

// TestMergeClaimAppliesSandboxFloorBeforeNesting pins the blueprint §3.1 aggregation order on the
// merge dispatch surface: each MAIN dimension resolves to its explicit value or the wontonsched
// floor FIRST, and only explicitly declared container-nesting resources are added on top.
func TestMergeClaimAppliesSandboxFloorBeforeNesting(t *testing.T) {
	tests := []struct {
		name        string
		resources   *sandboxspec.ResourcesSpec
		nesting     *sandboxspec.ResourcesSpec
		wantMilli   int64
		wantMemoryB uint64
	}{
		{
			name:        "nothing declared charges the floor",
			wantMilli:   500,
			wantMemoryB: 1 << 30,
		},
		{
			name:        "nesting only adds to the main floor",
			nesting:     &sandboxspec.ResourcesSpec{CPUs: "2", Memory: "4g"},
			wantMilli:   2500,
			wantMemoryB: 5 << 30,
		},
		{
			name:        "explicit cpu with omitted memory still floors memory",
			resources:   &sandboxspec.ResourcesSpec{CPUs: "1"},
			wantMilli:   1000,
			wantMemoryB: 1 << 30,
		},
		{
			name:        "explicit memory with omitted cpu still floors cpu",
			resources:   &sandboxspec.ResourcesSpec{Memory: "2GiB"},
			wantMilli:   500,
			wantMemoryB: 2 << 30,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			actorID, err := merge.MergeActorID("https://example.com/org/repo.git", git.WorkBranchName("run-floor", "merge.int"))
			require.NoError(t, err)

			slots := newFakeSlotManager(2)
			a, _ := newTestMergeActor(t, actorID, slots, &fakeMergeWorkerDispatcher{}, &fakeConfigResolver{}, &fakeRunMergeNotifier{}, &fakeReminderScheduler{})

			cfg := sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"}
			cfg.Resources = tc.resources
			if tc.nesting != nil {
				cfg.ContainerNesting = &sandboxspec.ContainerNestingSpec{Resources: tc.nesting}
			}

			resp, err := a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
				RunID:           "run-floor",
				MergeNodeAddr:   "merge.int",
				MergeEpoch:      1,
				SourceNodeAddr:  "worker.a",
				SourceEpoch:     1,
				RepoURL:         "https://example.com/org/repo.git",
				BasedSource:     "main",
				BaseSHA:         sha1,
				CandidateBranch: "sofa/work/run-floor/a",
				RequiredArch:    "linux/amd64",
				Sandbox:         cfg,
			})
			require.NoError(t, err)
			require.True(t, resp.Accepted)

			claims := slots.Claims()
			require.Len(t, claims, 1)
			assert.Equal(t, tc.wantMilli, claims[0].MilliCPU, "milli-CPU demand")
			assert.Equal(t, tc.wantMemoryB, claims[0].MemoryBytes, "memory demand")
		})
	}
}

// TestMergeCancelByRunReleasesQueuedTicketClaim pins QC-007: a queued ticket owns a registry
// PENDING claim, so cancelling it must release that claim instead of letting the cancelled head
// deny capacity until the pending TTL expires.
func TestMergeCancelByRunReleasesQueuedTicketClaim(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	actorID, err := merge.MergeActorID("https://example.com/repo.git", "integration")
	require.NoError(t, err)

	slots := newFakeSlotManager(0)
	disp := &fakeMergeWorkerDispatcher{}
	a, _ := newTestMergeActor(t, actorID, slots, disp, &fakeConfigResolver{}, &fakeRunMergeNotifier{}, &fakeReminderScheduler{})

	enq, err := a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
		RunID:           "run-cancel-claim",
		MergeNodeAddr:   "merge.int",
		MergeEpoch:      1,
		SourceNodeAddr:  "worker.w1",
		SourceEpoch:     1,
		RepoURL:         "https://example.com/repo.git",
		CandidateBranch: "sofa/work/run-cancel-claim/w1",
		Sandbox:         sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
	})
	require.NoError(t, err)
	require.True(t, enq.Accepted)
	assert.Empty(t, disp.Started(), "a saturated cluster must leave the ticket queued")

	claims := slots.Claims()
	require.Len(t, claims, 1)
	pendingKey := claims[0].LeaseKey
	require.NotEmpty(t, pendingKey, "the queued attempt must claim a registry pending key")

	cancelResp, err := a.CancelByRun(ctx, &merge.CancelByRunReq{
		RunID:         "run-cancel-claim",
		MergeNodeAddr: "merge.int",
		Reason:        "operator cancelled the run",
	})
	require.NoError(t, err)
	require.Equal(t, 1, cancelResp.CancelledPending)
	assert.False(t, cancelResp.CancelledInFlight)

	slots.mu.Lock()
	releases := slices.Clone(slots.releases)
	slots.mu.Unlock()
	require.Len(t, releases, 1, "cancelling a queued ticket must release its pending claim")
	assert.Equal(t, pendingKey, releases[0].LeaseKey)
	assert.Empty(t, releases[0].LeaseID, "a queued ticket never owned a lease")

	state, err := a.GetState(ctx, &merge.GetMergeStateReq{})
	require.NoError(t, err)
	assert.Empty(t, state.Queue)
	assert.Nil(t, state.InFlight)
	assert.Empty(t, disp.Started(), "a cancelled ticket must never dispatch the worker")
}

// TestMergeDispatchForwardsGrantedDevicesToWorker pins QC-009's handoff boundary for the merge
// path: the device IDs the registry granted must reach the worker dispatch payload.
func TestMergeDispatchForwardsGrantedDevicesToWorker(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	actorID, err := merge.MergeActorID("https://example.com/repo.git", "integration")
	require.NoError(t, err)

	slots := newFakeSlotManager(1)
	slots.devices = []string{"GPU-1", "GPU-3"}
	disp := &fakeMergeWorkerDispatcher{}
	a, _ := newTestMergeActor(t, actorID, slots, disp, &fakeConfigResolver{}, &fakeRunMergeNotifier{}, &fakeReminderScheduler{})

	enq, err := a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
		RunID:           "run-gpu-merge",
		MergeNodeAddr:   "merge.int",
		MergeEpoch:      1,
		SourceNodeAddr:  "worker.w1",
		SourceEpoch:     1,
		RepoURL:         "https://example.com/repo.git",
		CandidateBranch: "sofa/work/run-gpu-merge/w1",
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "podman",
			Image:   "alpine:latest",
			Network: "none",
			Resources: &sandboxspec.ResourcesSpec{
				CPUs:    "1",
				Memory:  "1GiB",
				Devices: []sandboxspec.DeviceSpec{{Name: "gpu", Count: 2}},
			},
		},
	})
	require.NoError(t, err)
	require.True(t, enq.Accepted)

	claims := slots.Claims()
	require.Len(t, claims, 1)
	require.Len(t, claims[0].RequestedDevices, 1)
	assert.Equal(t, "gpu", claims[0].RequestedDevices[0].Name)
	assert.Equal(t, 2, claims[0].RequestedDevices[0].Count)

	started := disp.Started()
	require.Len(t, started, 1)
	assert.Equal(t, []string{"GPU-1", "GPU-3"}, started[0].Req.AllocatedDevices,
		"the merge worker must receive exactly the device IDs the registry granted")
}

// TestMergeClaimChargesNestingOnlyDemandOnTopOfFloor pins QC-001 through the merge caller: a
// sandbox that declares ONLY container-nesting resources must be charged the main floor plus the
// explicit nesting, and an omitted main dimension must independently fall back to its floor.
func TestMergeClaimChargesNestingOnlyDemandOnTopOfFloor(t *testing.T) {
	t.Parallel()
	const gib = 1024 * 1024 * 1024

	cases := []struct {
		name       string
		resources  *sandboxspec.ResourcesSpec
		nesting    *sandboxspec.ResourcesSpec
		wantMilli  int64
		wantMemory uint64
	}{
		{
			name:       "nesting only",
			nesting:    &sandboxspec.ResourcesSpec{CPUs: "2", Memory: "4g"},
			wantMilli:  2500,
			wantMemory: 5 * gib,
		},
		{
			name:       "main cpus only, nesting memory only",
			resources:  &sandboxspec.ResourcesSpec{CPUs: "1"},
			nesting:    &sandboxspec.ResourcesSpec{Memory: "4g"},
			wantMilli:  1000,
			wantMemory: 5 * gib,
		},
		{
			name:       "main memory only, nesting cpus only",
			resources:  &sandboxspec.ResourcesSpec{Memory: "2g"},
			nesting:    &sandboxspec.ResourcesSpec{CPUs: "2"},
			wantMilli:  2500,
			wantMemory: 2 * gib,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			actorID, err := merge.MergeActorID("https://example.com/repo.git", "integration")
			require.NoError(t, err)

			slots := newFakeSlotManager(1)
			disp := &fakeMergeWorkerDispatcher{}
			a, _ := newTestMergeActor(t, actorID, slots, disp, &fakeConfigResolver{}, &fakeRunMergeNotifier{}, &fakeReminderScheduler{})

			_, err = a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
				RunID:           "run-merge-nesting",
				MergeNodeAddr:   "merge.int",
				MergeEpoch:      1,
				SourceNodeAddr:  "worker.w1",
				SourceEpoch:     1,
				RepoURL:         "https://example.com/repo.git",
				CandidateBranch: "sofa/work/run-merge-nesting/w1",
				Sandbox: sandboxspec.SandboxConfig{
					Runtime:          "podman",
					Image:            "alpine:latest",
					Network:          "none",
					Resources:        tc.resources,
					ContainerNesting: &sandboxspec.ContainerNestingSpec{Runtime: "podman", Resources: tc.nesting},
				},
			})
			require.NoError(t, err)

			claims := slots.Claims()
			require.Len(t, claims, 1)
			assert.Equal(t, tc.wantMilli, claims[0].MilliCPU)
			assert.Equal(t, tc.wantMemory, claims[0].MemoryBytes)
		})
	}
}

// persistedMergePendingReleaseKeys reads retained claim keys from the actor's persisted state.
func persistedMergePendingReleaseKeys(t *testing.T, sm *memoryStateManager) []string {
	t.Helper()
	var doc struct {
		PendingReleaseKeys []string `json:"pending_release_keys"`
	}
	require.NoError(t, sm.Get(context.Background(), "merge_actor_v1", &doc))
	return doc.PendingReleaseKeys
}

// TestMergeCancelByRunRetriesQueuedTicketClaimRelease pins QC-007's durability half for the merge
// path: a cancelled queued ticket must have its pending claim released even when the registry write
// fails transiently, and an unconfirmed key must be retained and retried by a later dispatch.
func TestMergeCancelByRunRetriesQueuedTicketClaimRelease(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	actorID, err := merge.MergeActorID("https://example.com/repo.git", "integration")
	require.NoError(t, err)

	slots := newFakeSlotManager(0)
	disp := &fakeMergeWorkerDispatcher{}
	a, sm := newTestMergeActor(t, actorID, slots, disp, &fakeConfigResolver{}, &fakeRunMergeNotifier{}, &fakeReminderScheduler{})

	enq, err := a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
		RunID:           "run-merge-retry",
		MergeNodeAddr:   "merge.int",
		MergeEpoch:      1,
		SourceNodeAddr:  "worker.w1",
		SourceEpoch:     1,
		RepoURL:         "https://example.com/repo.git",
		CandidateBranch: "sofa/work/run-merge-retry/w1",
		Sandbox:         sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
	})
	require.NoError(t, err)
	require.True(t, enq.Accepted)
	pendingKey := slots.Claims()[0].LeaseKey
	require.NotEmpty(t, pendingKey)

	slots.mu.Lock()
	slots.releaseErrs = []error{errors.New("registry write unavailable")}
	slots.mu.Unlock()

	_, err = a.CancelByRun(ctx, &merge.CancelByRunReq{RunID: "run-merge-retry", MergeNodeAddr: "merge.int"})
	require.NoError(t, err)

	attempts := 0
	for _, call := range slots.releaseCallsSnapshot() {
		if call.LeaseKey == pendingKey {
			attempts++
		}
	}
	assert.Equal(t, 2, attempts, "a failed release must be retried, not dropped")
	assert.Empty(t, persistedMergePendingReleaseKeys(t, sm),
		"a release that eventually succeeded must not be retained for a later sweep")
}

// TestMergeRetainsAndFlushesQueuedTicketClaimRelease proves an unconfirmed cancel release is
// retained in persisted state and retired by the next dispatch flush.
func TestMergeRetainsAndFlushesQueuedTicketClaimRelease(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	actorID, err := merge.MergeActorID("https://example.com/repo.git", "integration")
	require.NoError(t, err)

	slots := newFakeSlotManager(0)
	disp := &fakeMergeWorkerDispatcher{}
	a, sm := newTestMergeActor(t, actorID, slots, disp, &fakeConfigResolver{}, &fakeRunMergeNotifier{}, &fakeReminderScheduler{})

	_, err = a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
		RunID:           "run-merge-retain",
		MergeNodeAddr:   "merge.int",
		MergeEpoch:      1,
		SourceNodeAddr:  "worker.w1",
		SourceEpoch:     1,
		RepoURL:         "https://example.com/repo.git",
		CandidateBranch: "sofa/work/run-merge-retain/w1",
		Sandbox:         sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
	})
	require.NoError(t, err)
	pendingKey := slots.Claims()[0].LeaseKey

	slots.mu.Lock()
	// CancelByRun retries three times and then retries again through the dispatch flush, so the
	// registry has to fail every attempt before the key is retained.
	slots.releaseErrs = []error{
		errors.New("registry write unavailable"),
		errors.New("registry write unavailable"),
		errors.New("registry write unavailable"),
		errors.New("registry write unavailable"),
		errors.New("registry write unavailable"),
		errors.New("registry write unavailable"),
	}
	slots.mu.Unlock()

	_, err = a.CancelByRun(ctx, &merge.CancelByRunReq{RunID: "run-merge-retain", MergeNodeAddr: "merge.int"})
	require.NoError(t, err)
	assert.Equal(t, []string{pendingKey}, persistedMergePendingReleaseKeys(t, sm),
		"an unconfirmed release must be retained so a later dispatch can retry it")

	// The registry recovers: the next dispatch flush retires the retained key.
	_, err = a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
		RunID:           "run-merge-retain",
		MergeNodeAddr:   "merge.int",
		MergeEpoch:      1,
		SourceNodeAddr:  "worker.w2",
		SourceEpoch:     1,
		RepoURL:         "https://example.com/repo.git",
		CandidateBranch: "sofa/work/run-merge-retain/w2",
		Sandbox:         sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
	})
	require.NoError(t, err)

	assert.Empty(t, persistedMergePendingReleaseKeys(t, sm),
		"the dispatch flush must retire a retained claim key once the registry recovers")
}

// TestMergeCancelDuringInFlightClaimReleasesLatePendingClaim pins QC-007's merge race: when
// CancelByRun lands while ClaimSlot is in flight, the pending claim the registry created is
// released instead of leaked.
func TestMergeCancelDuringInFlightClaimReleasesLatePendingClaim(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	actorID, err := merge.MergeActorID("https://example.com/repo.git", "integration")
	require.NoError(t, err)

	slots := newFakeSlotManager(0)
	disp := &fakeMergeWorkerDispatcher{}
	a, sm := newTestMergeActor(t, actorID, slots, disp, &fakeConfigResolver{}, &fakeRunMergeNotifier{}, &fakeReminderScheduler{})
	slots.mu.Lock()
	slots.beforeClaim = func() {
		_, cancelErr := a.CancelByRun(ctx, &merge.CancelByRunReq{RunID: "run-merge-race", MergeNodeAddr: "merge.int", Reason: "operator cancel"})
		require.NoError(t, cancelErr)
	}
	slots.mu.Unlock()

	_, err = a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
		RunID:           "run-merge-race",
		MergeNodeAddr:   "merge.int",
		MergeEpoch:      1,
		SourceNodeAddr:  "worker.w1",
		SourceEpoch:     1,
		RepoURL:         "https://example.com/repo.git",
		CandidateBranch: "sofa/work/run-merge-race/w1",
		Sandbox:         sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
	})
	require.NoError(t, err)

	pendingKey := slots.Claims()[0].LeaseKey
	require.NotEmpty(t, pendingKey)
	// The cancellation ran while the claim was in flight, so its own release could only have been a
	// no-op: what matters is that the registry holds no pending claim afterwards.
	assert.Empty(t, slots.livePendingClaims(),
		"the pending claim created by the in-flight ClaimSlot must be released: %+v", slots.releaseCallsSnapshot())

	state, err := a.GetState(ctx, &merge.GetMergeStateReq{})
	require.NoError(t, err)
	assert.Empty(t, state.Queue)
	assert.Nil(t, state.InFlight)
	assert.Empty(t, disp.Started(), "a cancelled ticket must never dispatch the worker")
	assert.Empty(t, persistedMergePendingReleaseKeys(t, sm))
}

// TestMergeUsesRegistryRetryHintForPendingClaim pins QC-013: a queued merge ticket must schedule
// its retry from the registry's advertised hint, clamped inside the pending-claim TTL, instead of
// the actor's own configured interval.
func TestMergeUsesRegistryRetryHintForPendingClaim(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	actorID, err := merge.MergeActorID("https://example.com/repo.git", "integration")
	require.NoError(t, err)

	slots := newFakeSlotManager(0)
	disp := &fakeMergeWorkerDispatcher{}
	rem := &fakeReminderScheduler{}
	a, _ := newTestMergeActor(t, actorID, slots, disp, &fakeConfigResolver{}, &fakeRunMergeNotifier{}, rem)

	_, err = a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
		RunID:           "run-merge-hint",
		MergeNodeAddr:   "merge.int",
		MergeEpoch:      1,
		SourceNodeAddr:  "worker.w1",
		SourceEpoch:     1,
		RepoURL:         "https://example.com/repo.git",
		CandidateBranch: "sofa/work/run-merge-hint/w1",
		Sandbox:         sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
	})
	require.NoError(t, err)

	rem.mu.Lock()
	delays := slices.Clone(rem.delays)
	periods := slices.Clone(rem.periods)
	rem.mu.Unlock()
	require.Len(t, delays, 1, "a queued merge ticket must schedule a slot retry reminder")
	assert.Equal(t, registry.DefaultClaimRetryInterval, delays[0],
		"the reminder must follow the registry hint, not the local 50ms test cadence")
	assert.Equal(t, registry.DefaultClaimRetryInterval, periods[0])
	assert.LessOrEqual(t, periods[0], registry.DefaultClaimRetryInterval,
		"the renewal cadence must stay strictly inside the pending-claim TTL")
	assert.Empty(t, disp.Started())
}

// TestMergeDispatchOwnershipHeldAcrossCancelledClaim pins QC-016: a pending claim that comes back
// for a ticket cancelled while ClaimSlot was in flight must not surrender dispatch ownership.
// Giving the flag up mid-loop let a queued-slot reminder start a second loop, claim the next
// ticket first and commit it; the original loop then saw IN_FLIGHT for that ticket and released
// the lease the winner was actively using.
func TestMergeDispatchOwnershipHeldAcrossCancelledClaim(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	actorID, err := merge.MergeActorID("https://example.com/repo.git", "integration")
	require.NoError(t, err)

	// No free capacity, so the first ticket's claim comes back Pending.
	slots := newFakeSlotManager(0)
	disp := &fakeMergeWorkerDispatcher{}
	a, _ := newTestMergeActor(t, actorID, slots, disp, &fakeConfigResolver{}, &fakeRunMergeNotifier{}, &fakeReminderScheduler{})

	enqueue := func(runID, sourceNode, candidate string) {
		t.Helper()
		_, enqErr := a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
			RunID:           runID,
			MergeNodeAddr:   "merge.int",
			MergeEpoch:      1,
			SourceNodeAddr:  sourceNode,
			SourceEpoch:     1,
			RepoURL:         "https://example.com/repo.git",
			CandidateBranch: candidate,
			Sandbox:         sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
		})
		require.NoError(t, enqErr)
	}

	var (
		claims    int
		reentered bool
	)
	slots.mu.Lock()
	slots.beforeClaim = func() {
		claims++
		switch claims {
		case 1:
			// While the first claim is in flight the head ticket is cancelled and a second ticket
			// is queued behind it.
			enqueue("run-owner-b", "worker.w2", "sofa/work/run-owner-b/w2")
			_, cancelErr := a.CancelByRun(ctx, &merge.CancelByRunReq{
				RunID:         "run-owner-a",
				MergeNodeAddr: "merge.int",
				Reason:        "operator cancel",
			})
			require.NoError(t, cancelErr)
		case 2:
			if reentered {
				return
			}
			reentered = true
			// A queued-slot reminder tick now sees free capacity. It must not start a competing
			// dispatch loop while the outer loop still owns dispatch.
			slots.setCapacity(1)
			a.ReminderCall(merge.DefaultSlotRetryReminderName, nil, "", "")
		}
	}
	slots.mu.Unlock()

	enqueue("run-owner-a", "worker.w1", "sofa/work/run-owner-a/w1")

	require.True(t, reentered, "the second claim must be attempted after the cancelled head was skipped")
	state, err := a.GetState(ctx, &merge.GetMergeStateReq{})
	require.NoError(t, err)
	require.NotNil(t, state.InFlight, "the surviving ticket must be dispatched by the owning loop")
	assert.Equal(t, "run-owner-b", state.InFlight.RunID)
	assert.Empty(t, state.Queue)

	active := slots.activeLeasesSnapshot()
	require.Len(t, active, 1, "the winning ticket's lease must stay active, got %+v", active)
	var winner registry.SlotLease
	for _, lease := range active {
		winner = lease
	}
	for _, call := range slots.releaseCallsSnapshot() {
		assert.NotEqual(t, winner.LeaseID, call.LeaseID,
			"the lease the winner is running on must never be released by a losing loop")
	}
	require.Len(t, disp.Started(), 1)
}

// TestMergeIdleCancelledQueueReleasesRetainedClaim pins QC-017 for the merge path: after every
// immediate release attempt fails the claim key is retained, and the actor-owned sweep retires it
// while the queue stays cancelled and empty - no new ticket, reminder hint or dispatch is supplied.
func TestMergeIdleCancelledQueueReleasesRetainedClaim(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	actorID, err := merge.MergeActorID("https://example.com/repo.git", "integration")
	require.NoError(t, err)

	slots := newFakeSlotManager(0)
	disp := &fakeMergeWorkerDispatcher{}
	rem := &fakeReminderScheduler{}
	a, sm := newTestMergeActor(t, actorID, slots, disp, &fakeConfigResolver{}, &fakeRunMergeNotifier{}, rem)

	_, err = a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
		RunID:           "run-merge-idle",
		MergeNodeAddr:   "merge.int",
		MergeEpoch:      1,
		SourceNodeAddr:  "worker.w1",
		SourceEpoch:     1,
		RepoURL:         "https://example.com/repo.git",
		CandidateBranch: "sofa/work/run-merge-idle/w1",
		Sandbox:         sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
	})
	require.NoError(t, err)
	pendingKey := slots.Claims()[0].LeaseKey
	require.NotEmpty(t, pendingKey)
	require.Equal(t, []string{pendingKey}, slots.livePendingClaims())

	outage := make([]error, 0, 8)
	for range 8 {
		outage = append(outage, errors.New("registry write unavailable"))
	}
	slots.mu.Lock()
	slots.releaseErrs = outage
	slots.mu.Unlock()

	_, err = a.CancelByRun(ctx, &merge.CancelByRunReq{RunID: "run-merge-idle", MergeNodeAddr: "merge.int"})
	require.NoError(t, err)
	require.Equal(t, []string{pendingKey}, persistedMergePendingReleaseKeys(t, sm),
		"a release that fails every immediate attempt must be retained")
	require.Equal(t, []string{pendingKey}, slots.livePendingClaims(),
		"the cancelled claim is still held by the registry while the release is unconfirmed")
	require.Equal(t, 1, rem.registeredCount(merge.DefaultClaimReleaseRetryReminderName),
		"the actor must arm its own release sweep; the queued-slot reminder is not enough")
	due := rem.delaysFor(merge.DefaultClaimReleaseRetryReminderName)
	require.Len(t, due, 1)
	assert.Less(t, due[0], registry.DefaultPendingClaimTTL,
		"the sweep must run well before the pending claim would expire")

	// The actor stays idle: the queue is cancelled and empty, and nothing new is enqueued.
	state, err := a.GetState(ctx, &merge.GetMergeStateReq{})
	require.NoError(t, err)
	require.Empty(t, state.Queue)
	require.Nil(t, state.InFlight)

	// The registry recovers; only the armed sweep runs.
	slots.mu.Lock()
	slots.releaseErrs = nil
	slots.mu.Unlock()

	a.ReminderCall(merge.DefaultClaimReleaseRetryReminderName, nil, "", "")

	assert.Empty(t, persistedMergePendingReleaseKeys(t, sm),
		"the idle sweep must retire the retained claim key")
	assert.Empty(t, slots.livePendingClaims(),
		"the cancelled claim must be gone from the registry long before its TTL")
	assert.Equal(t, 1, rem.unregisteredCount(merge.DefaultClaimReleaseRetryReminderName),
		"the sweep must disarm itself once nothing is retained")
	assert.Empty(t, disp.Started(), "a cancelled ticket must never dispatch the worker")
}
