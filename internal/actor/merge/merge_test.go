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
	"testing/synctest"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/actor/registry"
	"github.com/lonegunmanb/sofa/internal/actor/relay"
	"github.com/lonegunmanb/sofa/internal/actorrt"
	"github.com/lonegunmanb/sofa/internal/blob"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/protocol"
	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	daprclient "github.com/dapr/go-sdk/client"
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
	mu       sync.Mutex
	capacity int
	active   map[string]registry.SlotLease
	suspects []registry.ReportSuspectReq
	releases []registry.ReleaseSlotReq
	claims   []registry.ClaimSlotReq
	seq      int
	nextPID  string
	nextApp  string
}

func newFakeSlotManager(capacity int) *fakeSlotManager {
	return &fakeSlotManager{
		capacity: capacity,
		active:   make(map[string]registry.SlotLease),
		nextPID:  "proc-1",
		nextApp:  "sofa-worker-proc-1",
	}
}

func (m *fakeSlotManager) ClaimSlot(_ context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.claims = append(m.claims, *req)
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
		return &registry.ClaimSlotResp{
			Granted: false,
			Reason:  "no healthy worker with available capacity",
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
	}
	m.active[lid] = lease
	return &registry.ClaimSlotResp{
		Granted:   true,
		LeaseID:   lease.LeaseID,
		LeaseKey:  lease.LeaseKey,
		ProcessID: lease.ProcessID,
		AppID:     lease.AppID,
	}, nil
}

func (m *fakeSlotManager) ReleaseSlot(_ context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.releases = append(m.releases, *req)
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
}

func (r *fakeReminderScheduler) RegisterSlotRetryReminder(_ context.Context, actorType, actorID, reminderName string, _, _ time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.registered = append(r.registered, actorType+"/"+actorID+"/"+reminderName)
	return nil
}

func (r *fakeReminderScheduler) UnregisterSlotRetryReminder(_ context.Context, actorType, actorID, reminderName string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unregistered = append(r.unregistered, actorType+"/"+actorID+"/"+reminderName)
	return nil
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

// =============================================================================
// Issue #16 — MergeActor stamps the authoritative target tip on (re)delivery.
// =============================================================================

// persistedMergeStateKey mirrors the unexported MergeActor state key so a test can stage outbox rows
// that the frozen enqueue, report, and failure paths would not naturally produce.
const persistedMergeStateKey = actorrt.KeyActorEnvelope

// seedPersistedMergeState stages a raw domain blob inside the persisted envelope. A staged
// "pending_acks" list is lifted into envelope outbox rows, exactly where the actor persists
// them, so a test can seed a durable acknowledgement the frozen paths would not naturally
// produce without ever writing one into the domain blob. The control projection is left empty
// on purpose: every reader under test re-derives it from the domain blob.
func seedPersistedMergeState(t *testing.T, sm *memoryStateManager, state map[string]any) {
	t.Helper()
	envelope := map[string]any{"domain": state}
	if raw, ok := state["pending_acks"]; ok {
		delete(state, "pending_acks")
		notices, ok := raw.([]any)
		require.True(t, ok, "pending_acks must be a list")
		rows := make([]any, 0, len(notices))
		for _, notice := range notices {
			entry, ok := notice.(map[string]any)
			require.True(t, ok, "each pending ack must be an object")
			requestID, _ := entry["request_id"].(string)
			rows = append(rows, map[string]any{
				"message_id":        "merge-to-run:" + requestID,
				"boundary":          string(protocol.BoundaryMergeToRun),
				"sender_actor_type": merge.ActorType,
				"target_actor_type": "RunActor",
				"target_actor_id":   entry["run_id"],
				"target_method":     "OnMergeCandidateResult",
				"payload":           entry,
				"created_at":        entry["occurred_at"],
			})
		}
		envelope["outbox"] = rows
	}
	data, err := json.Marshal(envelope)
	require.NoError(t, err)
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.persisted[persistedMergeStateKey] = data
}

// loadPersistedEnvelopeMap decodes the whole persisted envelope so a test can assert on the
// outbox rows that ship atomically with the control and domain parts.
func loadPersistedEnvelopeMap(t *testing.T, sm *memoryStateManager) map[string]any {
	t.Helper()
	sm.mu.Lock()
	raw := append([]byte(nil), sm.persisted[persistedMergeStateKey]...)
	sm.mu.Unlock()
	require.NotEmpty(t, raw, "the merge actor state must be persisted")
	var envelope map[string]any
	require.NoError(t, json.Unmarshal(raw, &envelope))
	return envelope
}

func loadPersistedMergeStateMap(t *testing.T, sm *memoryStateManager) map[string]any {
	t.Helper()
	envelope := loadPersistedEnvelopeMap(t, sm)
	domainState, ok := envelope["domain"].(map[string]any)
	require.True(t, ok, "the persisted envelope must carry the domain blob")
	return domainState
}

// persistedOutboxNotices decodes the durable outbox rows back into notifications.
func persistedOutboxNotices(t *testing.T, sm *memoryStateManager) []map[string]any {
	t.Helper()
	envelope := loadPersistedEnvelopeMap(t, sm)
	raw, ok := envelope["outbox"]
	if !ok {
		return nil
	}
	rows, ok := raw.([]any)
	require.True(t, ok, "outbox must decode as a JSON array")
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		entry, ok := row.(map[string]any)
		require.True(t, ok, "each outbox row must be an object")
		payload, ok := entry["payload"].(map[string]any)
		require.True(t, ok, "each outbox row must carry a notice payload")
		out = append(out, payload)
	}
	return out
}

func stagedAckMergeState(runID, latestTip string) map[string]any {
	target := git.WorkBranchName(runID, "merge.int")
	return map[string]any{
		"repo_url":            "https://example.com/org/repo.git",
		"target_branch":       target,
		"latest_target_sha":   latestTip,
		"latest_target_epoch": 1,
		"pending_acks": []any{map[string]any{
			"request_id":       "req-staged",
			"run_id":           runID,
			"merge_node_addr":  "merge.int",
			"merge_epoch":      1,
			"source_node_addr": "worker.a",
			"source_epoch":     1,
			"candidate_branch": git.WorkBranchName(runID, "worker.a"),
			"target_branch":    target,
			"result": map[string]any{
				"Status":          string(runner.MergeStatusSucceeded),
				"TargetBranch":    target,
				"LatestTargetSHA": "",
				"MergedCommitSHA": "shaOld",
			},
			"occurred_at": "2026-12-05T00:00:00Z",
		}},
	}
}

func TestMergeActor_FlushPendingAcksStampsLatestTargetSHA(t *testing.T) {
	t.Parallel()
	runID := "run-ack-stamp"
	actorID, err := merge.MergeActorID("https://example.com/org/repo.git", git.WorkBranchName(runID, "merge.int"))
	require.NoError(t, err)

	notifier := &fakeRunMergeNotifier{}
	a, sm := newTestMergeActor(t, actorID, newFakeSlotManager(1), &fakeMergeWorkerDispatcher{}, &fakeConfigResolver{}, notifier, &fakeReminderScheduler{})
	seedPersistedMergeState(t, sm, stagedAckMergeState(runID, "shaNew"))

	a.ReminderCall(merge.DefaultAckRetryReminderName, nil, merge.DefaultAckRetryReminderName, "5s")

	delivered := notifier.Notifications()
	require.Len(t, delivered, 1)
	assert.Equal(t, "shaNew", delivered[0].Result.LatestTargetSHA,
		"the producer must stamp the persisted authoritative tip before delivery")
	assert.Equal(t, "req-staged", delivered[0].RequestID,
		"stamping must not rewrite the outbox clear key")
	assert.Equal(t, "shaOld", delivered[0].Result.MergedCommitSHA,
		"the candidate's own merge commit must stay untouched")
}

func TestMergeActor_FlushPendingAcksClearsOnAccepted(t *testing.T) {
	t.Parallel()
	runID := "run-ack-clear"
	actorID, err := merge.MergeActorID("https://example.com/org/repo.git", git.WorkBranchName(runID, "merge.int"))
	require.NoError(t, err)

	notifier := &fakeRunMergeNotifier{}
	rem := &fakeReminderScheduler{}
	a, sm := newTestMergeActor(t, actorID, newFakeSlotManager(1), &fakeMergeWorkerDispatcher{}, &fakeConfigResolver{}, notifier, rem)
	seedPersistedMergeState(t, sm, stagedAckMergeState(runID, "shaNew"))

	a.ReminderCall(merge.DefaultAckRetryReminderName, nil, merge.DefaultAckRetryReminderName, "5s")

	assert.Equal(t, 0, ackCount(t, sm),
		"an accepted acknowledgement must clear the outbox row by request id")
	assert.Contains(t, rem.unregistered, merge.ActorType+"/"+actorID+"/"+merge.DefaultAckRetryReminderName,
		"an empty outbox must unregister the ack retry reminder")
}

func ackCount(t *testing.T, sm *memoryStateManager) int {
	t.Helper()
	return len(persistedOutboxNotices(t, sm))
}

// TestMergeActor_FlushPendingAcksPreservesPaddedLatestTargetSHA pins the producer side of the
// verbatim-tip contract: whitespace in the persisted SHA is used only to decide whether the tip is
// blank, never stripped from the delivered field. Trimming here would make the producer and the
// consumer disagree about the authoritative tip and regress the verbatim-success invariant.
func TestMergeActor_FlushPendingAcksPreservesPaddedLatestTargetSHA(t *testing.T) {
	t.Parallel()
	runID := "run-ack-padded"
	actorID, err := merge.MergeActorID("https://example.com/org/repo.git", git.WorkBranchName(runID, "merge.int"))
	require.NoError(t, err)

	paddedTip := " " + sha2 + "  "
	notifier := &fakeRunMergeNotifier{}
	a, sm := newTestMergeActor(t, actorID, newFakeSlotManager(1), &fakeMergeWorkerDispatcher{}, &fakeConfigResolver{}, notifier, &fakeReminderScheduler{})
	seedPersistedMergeState(t, sm, stagedAckMergeState(runID, paddedTip))

	a.ReminderCall(merge.DefaultAckRetryReminderName, nil, merge.DefaultAckRetryReminderName, "5s")

	delivered := notifier.Notifications()
	require.Len(t, delivered, 1)
	assert.Equal(t, paddedTip, delivered[0].Result.LatestTargetSHA,
		"the delivered tip must be byte-for-byte identical to the persisted authoritative SHA")
	assert.Equal(t, "req-staged", delivered[0].RequestID,
		"stamping must not rewrite the outbox clear key")
}

// stagedTwoAckMergeState stages two durable outbox rows with distinct request ids so a test can
// prove that clearing is request-id scoped and that stamping never rewrites the durable payload.
func stagedTwoAckMergeState(runID, latestTip string) map[string]any {
	target := git.WorkBranchName(runID, "merge.int")
	row := func(requestID string) map[string]any {
		return map[string]any{
			"request_id":       requestID,
			"run_id":           runID,
			"merge_node_addr":  "merge.int",
			"merge_epoch":      1,
			"source_node_addr": "worker.a",
			"source_epoch":     1,
			"candidate_branch": git.WorkBranchName(runID, "worker.a"),
			"target_branch":    target,
			"result": map[string]any{
				"Status":          string(runner.MergeStatusSucceeded),
				"TargetBranch":    target,
				"LatestTargetSHA": "",
				"MergedCommitSHA": "shaOld",
			},
			"occurred_at": "2026-12-05T00:00:00Z",
		}
	}
	return map[string]any{
		"repo_url":            "https://example.com/org/repo.git",
		"target_branch":       target,
		"latest_target_sha":   latestTip,
		"latest_target_epoch": 1,
		"pending_acks":        []any{row("req-a"), row("req-b")},
	}
}

// TestMergeActor_FlushPendingAcksClearsOnlyAcknowledgedRequestID pins producer obligations 3 and 4:
// an accepted acknowledgement clears exactly its own request id, and a retryable acknowledgement
// leaves the durable row byte-for-byte unchanged even though the delivered copy was stamped.
func TestMergeActor_FlushPendingAcksClearsOnlyAcknowledgedRequestID(t *testing.T) {
	t.Parallel()
	runID := "run-ack-scoped"
	actorID, err := merge.MergeActorID("https://example.com/org/repo.git", git.WorkBranchName(runID, "merge.int"))
	require.NoError(t, err)

	notifier := &fakeRunMergeNotifier{}
	notifier.resultFn = func(notice merge.MergeCandidateNotification) (*merge.MergeAckResult, error) {
		if notice.RequestID == "req-b" {
			return nil, errors.New("run actor unavailable")
		}
		return &merge.MergeAckResult{Accepted: true}, nil
	}
	rem := &fakeReminderScheduler{}
	a, sm := newTestMergeActor(t, actorID, newFakeSlotManager(1), &fakeMergeWorkerDispatcher{}, &fakeConfigResolver{}, notifier, rem)
	seedPersistedMergeState(t, sm, stagedTwoAckMergeState(runID, "shaNew"))

	a.ReminderCall(merge.DefaultAckRetryReminderName, nil, merge.DefaultAckRetryReminderName, "5s")

	require.Equal(t, 1, ackCount(t, sm), "only the acknowledged request id may leave the outbox")
	state := loadPersistedMergeStateMap(t, sm)
	remaining := persistedOutboxNotices(t, sm)[0]
	assert.Equal(t, "req-b", remaining["request_id"],
		"the retryable row must be the one that survives")
	durableTip, _ := remaining["result"].(map[string]any)["latest_target_sha"].(string)
	assert.Equal(t, "", durableTip,
		"stamping the delivered copy must never rewrite the durable outbox row")
	assert.Equal(t, "shaNew", state["latest_target_sha"],
		"the persisted authoritative tip must be untouched by delivery")
	reminderKey := merge.ActorType + "/" + actorID + "/" + merge.DefaultAckRetryReminderName
	assert.Contains(t, rem.registered, reminderKey,
		"a retryable acknowledgement must keep the ack retry reminder registered")
	assert.NotContains(t, rem.unregistered, reminderKey,
		"the ack retry reminder must survive while a durable row is still pending")

	notifier.resultFn = func(merge.MergeCandidateNotification) (*merge.MergeAckResult, error) {
		return &merge.MergeAckResult{Accepted: true}, nil
	}
	a.ReminderCall(merge.DefaultAckRetryReminderName, nil, merge.DefaultAckRetryReminderName, "5s")

	assert.Equal(t, 0, ackCount(t, sm),
		"redelivery acceptance must drain the remaining row")
	assert.Contains(t, rem.unregistered, reminderKey,
		"the ack retry reminder must be unregistered once the outbox empties")
}

// stagedCorruptEnvelope writes a raw envelope with the given outbox rows and returns the exact
// bytes so a test can prove the store was never rewritten.
func stagedCorruptEnvelope(t *testing.T, sm *memoryStateManager, outbox []any) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"domain": map[string]any{
			"repo_url":            "https://example.com/org/repo.git",
			"target_branch":       git.WorkBranchName("run-corrupt", "merge.int"),
			"latest_target_sha":   "shaNew",
			"latest_target_epoch": 1,
		},
		"outbox": outbox,
	})
	require.NoError(t, err)
	sm.mu.Lock()
	sm.persisted[persistedMergeStateKey] = raw
	sm.mu.Unlock()
	return raw
}

func stagedEnvelopeBytes(t *testing.T, sm *memoryStateManager) []byte {
	t.Helper()
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return append([]byte(nil), sm.persisted[persistedMergeStateKey]...)
}

// TestMergeActor_CorruptOutboxRowFailsClosed pins QC-002: a malformed durable acknowledgement
// row must surface as an error and must never be silently rewritten out of the outbox.
func TestMergeActor_CorruptOutboxRowFailsClosed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		row  map[string]any
	}{
		{
			name: "empty payload",
			row: map[string]any{
				"message_id": "merge-to-run:req-corrupt",
				"boundary":   string(protocol.BoundaryMergeToRun),
			},
		},
		{
			name: "foreign boundary",
			row: map[string]any{
				"message_id": "merge-to-run:req-corrupt",
				"boundary":   string(protocol.BoundaryNodeToRun),
				"payload":    map[string]any{"request_id": "req-corrupt"},
			},
		},
		{
			name: "undecodable payload",
			row: map[string]any{
				"message_id": "merge-to-run:req-corrupt",
				"boundary":   string(protocol.BoundaryMergeToRun),
				"payload":    "not-an-object",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runID := "run-corrupt"
			actorID, err := merge.MergeActorID("https://example.com/org/repo.git", git.WorkBranchName(runID, "merge.int"))
			require.NoError(t, err)

			notifier := &fakeRunMergeNotifier{}
			rem := &fakeReminderScheduler{}
			a, sm := newTestMergeActor(t, actorID, newFakeSlotManager(1), &fakeMergeWorkerDispatcher{}, &fakeConfigResolver{}, notifier, rem)
			raw := stagedCorruptEnvelope(t, sm, []any{tc.row})

			a.ReminderCall(merge.DefaultAckRetryReminderName, nil, merge.DefaultAckRetryReminderName, "5s")

			assert.Empty(t, notifier.Notifications(),
				"a corrupt durable row must never be delivered as if it were valid")
			assert.Equal(t, raw, stagedEnvelopeBytes(t, sm),
				"the corrupt durable row must survive byte-identically; no rewrite may erase it")
			reminderKey := merge.ActorType + "/" + actorID + "/" + merge.DefaultAckRetryReminderName
			assert.Contains(t, rem.registered, reminderKey,
				"the retry timer must stay armed so the corruption keeps being reported")

			_, rpcErr := a.EnqueueCandidate(context.Background(), &merge.EnqueueCandidateReq{
				RunID:               runID,
				MergeNodeAddr:       "merge.int",
				MergeEpoch:          1,
				SourceNodeAddr:      "worker.a",
				SourceEpoch:         1,
				RepoURL:             "https://example.com/org/repo.git",
				BasedSource:         "main",
				BaseSHA:             "0123456789abcdef0123456789abcdef01234567",
				BranchPreRegistered: true,
				CandidateBranch:     "sofa/work/" + runID + "/a",
				Sandbox:             sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
			})
			require.Error(t, rpcErr, "an RPC must surface the corrupt durable row")
			require.ErrorIs(t, rpcErr, merge.ErrCorruptMergeOutbox)
			assert.Equal(t, raw, stagedEnvelopeBytes(t, sm),
				"a failing RPC must not rewrite the outbox either")
		})
	}
}

// TestMergeActor_EmptyOutboxIsNotCorrupt keeps the fail-closed rule total: a cold start and a
// legitimately drained outbox must both load without error.
func TestMergeActor_EmptyOutboxIsNotCorrupt(t *testing.T) {
	t.Parallel()
	runID := "run-empty-outbox"
	actorID, err := merge.MergeActorID("https://example.com/org/repo.git", git.WorkBranchName(runID, "merge.int"))
	require.NoError(t, err)

	notifier := &fakeRunMergeNotifier{}
	rem := &fakeReminderScheduler{}
	a, sm := newTestMergeActor(t, actorID, newFakeSlotManager(1), &fakeMergeWorkerDispatcher{}, &fakeConfigResolver{}, notifier, rem)
	seedPersistedMergeState(t, sm, map[string]any{
		"repo_url":      "https://example.com/org/repo.git",
		"target_branch": git.WorkBranchName(runID, "merge.int"),
	})

	a.ReminderCall(merge.DefaultAckRetryReminderName, nil, merge.DefaultAckRetryReminderName, "5s")

	assert.Empty(t, notifier.Notifications())
	assert.Contains(t, rem.unregistered, merge.ActorType+"/"+actorID+"/"+merge.DefaultAckRetryReminderName,
		"an empty outbox is a normal idle state, not a corruption")
}

// --- Slice 107 async outbox / fast-intake rig ---------------------------------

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

type mergeRigInvoker struct {
	mergeActor *merge.MergeActor
	runHandler func(ctx context.Context, notice merge.MergeCandidateNotification) (*merge.MergeAckResult, error)
}

func (i *mergeRigInvoker) InvokeActor(ctx context.Context, actorType, actorID, method string, payload []byte) ([]byte, error) {
	switch actorType {
	case merge.ActorType:
		switch method {
		case "AckOutbox":
			var req protocol.AckOutboxReq
			if err := json.Unmarshal(payload, &req); err != nil {
				return nil, err
			}
			resp, err := i.mergeActor.AckOutbox(ctx, &req)
			if err != nil {
				return nil, err
			}
			return json.Marshal(resp)
		case "TryDispatch":
			var req merge.TryDispatchReq
			if len(payload) > 0 {
				if err := json.Unmarshal(payload, &req); err != nil {
					return nil, err
				}
			}
			resp, err := i.mergeActor.TryDispatch(ctx, &req)
			if err != nil {
				return nil, err
			}
			return json.Marshal(resp)
		case "EnqueueCandidate":
			var req merge.EnqueueCandidateReq
			if err := json.Unmarshal(payload, &req); err != nil {
				return nil, err
			}
			resp, err := i.mergeActor.EnqueueCandidate(ctx, &req)
			if err != nil {
				return nil, err
			}
			return json.Marshal(resp)
		case "ReportCandidateResult":
			var report daemon.MergeOutcomeReport
			if err := json.Unmarshal(payload, &report); err != nil {
				return nil, err
			}
			resp, err := i.mergeActor.ReportCandidateResult(ctx, &report)
			if err != nil {
				return nil, err
			}
			return json.Marshal(resp)
		case "GetState":
			resp, err := i.mergeActor.GetState(ctx, &merge.GetMergeStateReq{})
			if err != nil {
				return nil, err
			}
			return json.Marshal(resp)
		}
	case "RunActor":
		switch method {
		case "OnMergeCandidateResult":
			var notice merge.MergeCandidateNotification
			if err := json.Unmarshal(payload, &notice); err != nil {
				return nil, err
			}
			resp, err := i.runHandler(ctx, notice)
			if err != nil {
				return nil, err
			}
			return json.Marshal(resp)
		case "RegisterManagedBranch":
			return []byte(`{}`), nil
		}
	}
	return nil, fmt.Errorf("unexpected relay invocation %s/%s/%s", actorType, actorID, method)
}

// blockingSlotManager holds every ClaimSlot on a test-controlled gate instead of sleeping. Intake
// must never wait for slot allocation, so keeping the gate closed for the whole call proves
// non-blocking behaviour deterministically: a blocking implementation can only time out, while the
// gate removes any dependency on wall-clock jitter under CPU contention.
//
// Only Release opens the gate. A gated claim deliberately ignores context cancellation, because a
// fake that returns on ctx.Done() would let an intake path that allocates a slot inline "pass" by
// giving up on its own short deadline while the test gate is still held.
type blockingSlotManager struct {
	inner *fakeSlotManager

	mu       sync.Mutex
	gate     chan struct{}
	release  *sync.Once
	armed    bool
	claiming int
}

func newBlockingSlotManager(slots int) *blockingSlotManager {
	return &blockingSlotManager{inner: newFakeSlotManager(slots)}
}

// Arm installs a fresh closed gate. Every ClaimSlot started while armed waits for Release.
func (s *blockingSlotManager) Arm() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.armed {
		return
	}
	s.gate = make(chan struct{})
	s.release = &sync.Once{}
	s.armed = true
}

// Release opens the current gate. It is idempotent so both the happy path and a failure-safe
// t.Cleanup can call it without double-closing the channel.
func (s *blockingSlotManager) Release() {
	s.mu.Lock()
	gate, once := s.gate, s.release
	s.armed = false
	s.mu.Unlock()
	if gate == nil || once == nil {
		return
	}
	once.Do(func() { close(gate) })
}

// Armed reports whether claims are still held by the gate.
func (s *blockingSlotManager) Armed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.armed
}

// BlockedClaims counts the claims that arrived while the gate was closed.
func (s *blockingSlotManager) BlockedClaims() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.claiming
}

func (s *blockingSlotManager) ClaimSlot(ctx context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
	s.mu.Lock()
	gate, armed := s.gate, s.armed
	if armed {
		s.claiming++
	}
	s.mu.Unlock()
	if armed {
		<-gate
	}
	return s.inner.ClaimSlot(ctx, req)
}

func (s *blockingSlotManager) ReleaseSlot(ctx context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	return s.inner.ReleaseSlot(ctx, req)
}

func (s *blockingSlotManager) ReportSuspect(ctx context.Context, req *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	return s.inner.ReportSuspect(ctx, req)
}

// intakeDeadline bounds how long an intake RPC may take while the slot manager is gated. It is a
// liveness bound only: non-blocking intake returns in microseconds, so the generous budget cannot
// fail because of scheduler pressure, while a blocking implementation hangs until it expires.
const intakeDeadline = 30 * time.Second

// requireIntakeReturnsWhileSlotManagerBlocked runs an intake RPC with the slot manager gated and
// fails unless it returns before the gate is released. The gate is released by a t.Cleanup registered
// here, so an aborted test can never leave a dispatch parked on the gate and wedge the relay drain.
func requireIntakeReturnsWhileSlotManagerBlocked(t *testing.T, slots *blockingSlotManager, label string, call func() error) {
	t.Helper()
	slots.Arm()
	t.Cleanup(slots.Release)
	done := make(chan error, 1)
	go func() {
		done <- call()
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(intakeDeadline):
		slots.Release()
		t.Fatalf("%s blocked on slot allocation while the slot manager gate was held", label)
	}
	require.True(t, slots.Armed(), "%s must return before the blocked slot manager is released", label)
}

// TestBlockingSlotManagerGateOnlyReturnsOnRelease is the control for the intake test above: it pins
// that a gated claim cannot be talked out of the gate by a short derived deadline. Without this a
// best-effort inline claim that swallowed its own timeout would make the intake assertions vacuous.
//
// It runs on synctest's virtual clock so that nothing depends on wall-clock scheduling: `synctest.Wait`
// only returns once the claim is durably parked on the gate, and advancing virtual time past the
// derived deadline is an observed fact, not an assumed elapsed duration.
func TestBlockingSlotManagerGateOnlyReturnsOnRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slots := newBlockingSlotManager(1)
		slots.Arm()
		// Failure-safe: an aborted check must not leave the claim goroutine parked on the gate, or the
		// bubble would deadlock during teardown instead of reporting the assertion.
		defer slots.Release()

		shortCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		returned := make(chan error, 1)
		go func() {
			_, err := slots.ClaimSlot(shortCtx, &registry.ClaimSlotReq{})
			returned <- err
		}()

		// Virtual time does not advance while a bubble goroutine is runnable, so this proves the claim
		// reached the gate instead of racing the scheduler for a fixed sampling window.
		synctest.Wait()
		require.Equal(t, 1, slots.BlockedClaims(), "the gated claim must be parked inside ClaimSlot")

		// Advance virtual time far past the 50ms derived deadline. The deadline timer fires while every
		// goroutine is parked, so a claim that returned on ctx.Done() has recorded its return before the
		// Wait below completes.
		time.Sleep(200 * time.Millisecond)
		synctest.Wait()
		require.ErrorIs(t, shortCtx.Err(), context.DeadlineExceeded, "the derived deadline must have fired")
		select {
		case err := <-returned:
			t.Fatalf("a gated claim must return only after Release, but it returned once its derived deadline expired: %v", err)
		default:
		}
		require.Equal(t, 1, slots.BlockedClaims(), "the claim must stay parked after its deadline expired")
		require.True(t, slots.Armed(), "the gate must still be held while the claim is outstanding")

		slots.Release()
		synctest.Wait()
		select {
		case err := <-returned:
			require.NoError(t, err)
		default:
			t.Fatal("the claim must complete once the gate is released")
		}
	})
}

func newAsyncMergeActorRig(t *testing.T, actorID string, slotMgr merge.SlotManager, disp *fakeMergeWorkerDispatcher, notifier *fakeRunMergeNotifier, rem *fakeReminderScheduler) (*merge.MergeActor, *memoryStateManager, *relay.InMemoryBus, *mergeRigInvoker, relay.ActorInvoker) {
	t.Helper()
	sm := newMemoryStateManager()
	invoker := &mergeRigInvoker{}
	locked := relay.NewTurnLockedInvoker(invoker)
	bus, err := relay.NewInMemoryBus(locked, relay.WithPublishTimeout(2*time.Second))
	require.NoError(t, err)
	t.Cleanup(bus.Close)

	a := merge.NewMergeActor(merge.Options{
		ConfigResolver:    &fakeConfigResolver{},
		SlotManager:       slotMgr,
		WorkerDispatcher:  disp,
		RunNotifier:       notifier,
		ReminderScheduler: rem,
		SlotRetryInterval: 50 * time.Millisecond,
		RelayPublisher:    bus,
	})
	a.SetID(actorID)
	a.SetStateManager(sm)
	invoker.mergeActor = a
	invoker.runHandler = func(context.Context, merge.MergeCandidateNotification) (*merge.MergeAckResult, error) {
		return &merge.MergeAckResult{Accepted: true}, nil
	}
	return a, sm, bus, invoker, locked
}

func invokeMergeMethod(t *testing.T, invoker relay.ActorInvoker, actorID, method string, payload any, reply any) {
	t.Helper()
	var raw []byte
	if payload != nil {
		var err error
		raw, err = json.Marshal(payload)
		require.NoError(t, err)
	}
	out, err := invoker.InvokeActor(context.Background(), merge.ActorType, actorID, method, raw)
	require.NoError(t, err)
	if reply != nil {
		require.NoError(t, json.Unmarshal(out, reply))
	}
}

func TestMergeActor_AsyncOutboxSettlesViaTurnLockedRelayWithoutDeadlock(t *testing.T) {
	ctx := context.Background()
	runID := "run-async-settle"
	actorID, err := merge.MergeActorID("https://example.com/org/repo.git", git.WorkBranchName(runID, "merge.int"))
	require.NoError(t, err)

	slots := newFakeSlotManager(2)
	disp := &fakeMergeWorkerDispatcher{}
	notifier := &fakeRunMergeNotifier{}
	rem := &fakeReminderScheduler{}
	a, _, bus, invoker, locked := newAsyncMergeActorRig(t, actorID, slots, disp, notifier, rem)

	var reverseCalls int
	invoker.runHandler = func(ctx context.Context, notice merge.MergeCandidateNotification) (*merge.MergeAckResult, error) {
		// Reverse call into the merge actor from the target's handler. With a synchronous
		// in-turn delivery this blocks on the merge turn lock for the full RPC timeout.
		var state merge.GetMergeStateResp
		invokeMergeMethod(t, locked, actorID, "GetState", nil, &state)
		if state.LatestTargetSHA != sha2 {
			return nil, fmt.Errorf("expected latest target sha %s, got %q", sha2, state.LatestTargetSHA)
		}
		reverseCalls++
		return &merge.MergeAckResult{Accepted: true}, nil
	}

	var enqResp merge.EnqueueCandidateResp
	invokeMergeMethod(t, locked, actorID, "EnqueueCandidate", &merge.EnqueueCandidateReq{
		RunID:               runID,
		MergeNodeAddr:       "merge.int",
		MergeEpoch:          1,
		SourceNodeAddr:      "worker.a",
		SourceEpoch:         1,
		RepoURL:             "https://example.com/org/repo.git",
		BasedSource:         "main",
		BaseSHA:             sha1,
		BranchPreRegistered: true,
		CandidateBranch:     "sofa/work/" + runID + "/a",
		Sandbox:             sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
	}, &enqResp)
	require.True(t, enqResp.Accepted)

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	require.NoError(t, bus.WaitIdle(waitCtx))
	cancel()

	started := disp.Started()
	require.Len(t, started, 1)
	req := started[0].Req

	start := time.Now()
	invokeMergeMethod(t, locked, actorID, "ReportCandidateResult", &daemon.MergeOutcomeReport{
		RequestID:       req.RequestID,
		RunID:           runID,
		MergeNodeAddr:   "merge.int",
		Epoch:           1,
		CandidateBranch: req.CandidateBranch,
		LeaseID:         req.LeaseID,
		ProcessID:       req.ProcessID,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusSucceeded,
			TargetBranch:    git.WorkBranchName(runID, "merge.int"),
			LatestTargetSHA: sha2,
			MergedCommitSHA: sha2,
		},
	}, nil)
	waitCtx, cancel = context.WithTimeout(ctx, 5*time.Second)
	require.NoError(t, bus.WaitIdle(waitCtx))
	cancel()
	settle := time.Since(start)
	require.Less(t, settle, 30*time.Millisecond,
		"the async outbox must settle through the turn-locked relay in under 30ms, took %s", settle)
	assert.Equal(t, 1, reverseCalls, "the RunActor stub must observe exactly one delivery")

	ackResp, err := a.AckOutbox(ctx, &protocol.AckOutboxReq{MessageID: "merge-to-run:unknown", Verdict: protocol.AckAccepted})
	require.NoError(t, err)
	assert.False(t, ackResp.Cleared)
	assert.True(t, ackResp.Empty, "an accepted delivery must leave the durable outbox empty")
	assert.Contains(t, rem.unregistered, merge.ActorType+"/"+actorID+"/"+merge.DefaultAckRetryReminderName,
		"the ack retry reminder must be unregistered once the outbox settles")
}

func TestMergeActor_RetryRefreshesLatestTargetSHAOnlyForMatchingMergeEpoch(t *testing.T) {
	ctx := context.Background()
	runID := "run-async-epoch"
	actorID, err := merge.MergeActorID("https://example.com/org/repo.git", git.WorkBranchName(runID, "merge.int"))
	require.NoError(t, err)

	slots := newFakeSlotManager(2)
	disp := &fakeMergeWorkerDispatcher{}
	notifier := &fakeRunMergeNotifier{}
	rem := &fakeReminderScheduler{}
	publisher := &recordingRelayPublisher{}
	sm := newMemoryStateManager()
	a := merge.NewMergeActor(merge.Options{
		ConfigResolver:    &fakeConfigResolver{},
		SlotManager:       slots,
		WorkerDispatcher:  disp,
		RunNotifier:       notifier,
		ReminderScheduler: rem,
		SlotRetryInterval: 50 * time.Millisecond,
		RelayPublisher:    publisher,
	})
	a.SetID(actorID)
	a.SetStateManager(sm)

	enqueue := func(source string, mergeEpoch uint64) {
		t.Helper()
		resp, eErr := a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
			RunID:               runID,
			MergeNodeAddr:       "merge.int",
			MergeEpoch:          mergeEpoch,
			SourceNodeAddr:      source,
			SourceEpoch:         1,
			RepoURL:             "https://example.com/org/repo.git",
			BasedSource:         "main",
			BaseSHA:             sha1,
			BranchPreRegistered: true,
			CandidateBranch:     "sofa/work/" + runID + "/" + strings.TrimPrefix(source, "worker."),
			Sandbox:             sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
		})
		require.NoError(t, eErr)
		require.True(t, resp.Accepted)
		_, dErr := a.TryDispatch(ctx, &merge.TryDispatchReq{})
		require.NoError(t, dErr)
	}
	startedFor := func(source string) daemon.RunMergeCandidateRequest {
		t.Helper()
		for _, call := range disp.Started() {
			if call.Req.CandidateBranch == "sofa/work/"+runID+"/"+strings.TrimPrefix(source, "worker.") {
				return call.Req
			}
		}
		require.FailNow(t, "expected a dispatched ticket", "source %s", source)
		return daemon.RunMergeCandidateRequest{}
	}
	reportSuccess := func(req daemon.RunMergeCandidateRequest, mergeEpoch uint64, tip string) {
		t.Helper()
		resp, rErr := a.ReportCandidateResult(ctx, &daemon.MergeOutcomeReport{
			RequestID:       req.RequestID,
			RunID:           runID,
			MergeNodeAddr:   "merge.int",
			Epoch:           mergeEpoch,
			CandidateBranch: req.CandidateBranch,
			LeaseID:         req.LeaseID,
			ProcessID:       req.ProcessID,
			Result: runner.MergeCandidateResult{
				Status:          runner.MergeStatusSucceeded,
				TargetBranch:    git.WorkBranchName(runID, "merge.int"),
				LatestTargetSHA: tip,
				MergedCommitSHA: tip,
			},
		})
		require.NoError(t, rErr)
		require.True(t, resp.Accepted)
	}

	// t1 succeeds at MergeEpoch 1 with sha2 and stays at the head of the outbox.
	enqueue("worker.t1", 1)
	reportSuccess(startedFor("worker.t1"), 1, sha2)
	sent := publisher.Outbox()
	require.Len(t, sent, 1)
	var first merge.MergeCandidateNotification
	require.NoError(t, json.Unmarshal(sent[0].Payload, &first))
	require.Equal(t, "t1", first.SourceNodeAddr[len(first.SourceNodeAddr)-2:])
	assert.Equal(t, sha2, first.Result.LatestTargetSHA)
	require.NotEmpty(t, first.RequestID)

	// t2 succeeds in the same MergeEpoch: the unacknowledged t1 head is refreshed to sha3.
	enqueue("worker.t2", 1)
	reportSuccess(startedFor("worker.t2"), 1, sha3)
	sent = publisher.Outbox()
	require.Len(t, sent, 2)
	var sameEpoch merge.MergeCandidateNotification
	require.NoError(t, json.Unmarshal(sent[1].Payload, &sameEpoch))
	assert.Equal(t, first.RequestID, sameEpoch.RequestID, "the head must still be the t1 ticket")
	assert.Equal(t, uint64(1), sameEpoch.MergeEpoch)
	assert.Equal(t, sha3, sameEpoch.Result.LatestTargetSHA,
		"a same-epoch retry must carry the newest authoritative tip")

	// Bump the merge node to MergeEpoch 2 with sha4: the late epoch-1 head keeps its own tip.
	enqueue("worker.t3", 2)
	reportSuccess(startedFor("worker.t3"), 2, sha4)
	sent = publisher.Outbox()
	require.Len(t, sent, 3)
	var staleEpoch merge.MergeCandidateNotification
	require.NoError(t, json.Unmarshal(sent[2].Payload, &staleEpoch))
	assert.Equal(t, first.RequestID, staleEpoch.RequestID)
	assert.Equal(t, uint64(1), staleEpoch.MergeEpoch)
	assert.Equal(t, sha2, staleEpoch.Result.LatestTargetSHA,
		"an epoch-1 notice must never be refreshed with an epoch-2 tip")

	state, err := a.GetState(ctx, &merge.GetMergeStateReq{})
	require.NoError(t, err)
	assert.Equal(t, sha4, state.LatestTargetSHA)
}

func TestMergeActor_AsyncAllIntakePathsReturnWithoutBlockingOnSlowSlotManager(t *testing.T) {
	ctx := context.Background()
	runID := "run-async-fast"
	actorID, err := merge.MergeActorID("https://example.com/org/repo.git", git.WorkBranchName(runID, "merge.int"))
	require.NoError(t, err)

	slots := newBlockingSlotManager(2)
	disp := &fakeMergeWorkerDispatcher{}
	notifier := &fakeRunMergeNotifier{}
	rem := &fakeReminderScheduler{}
	a, _, bus, _, _ := newAsyncMergeActorRig(t, actorID, slots, disp, notifier, rem)

	enqueueReq := func(run string, source string) *merge.EnqueueCandidateReq {
		return &merge.EnqueueCandidateReq{
			RunID:               run,
			MergeNodeAddr:       "merge.int",
			MergeEpoch:          1,
			SourceNodeAddr:      source,
			SourceEpoch:         1,
			RepoURL:             "https://example.com/org/repo.git",
			BasedSource:         "main",
			BaseSHA:             sha1,
			BranchPreRegistered: true,
			CandidateBranch:     "sofa/work/" + run + "/" + source,
			Sandbox:             sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
		}
	}
	waitIdle := func() {
		t.Helper()
		wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		require.NoError(t, bus.WaitIdle(wctx))
	}
	inFlightReq := func() daemon.RunMergeCandidateRequest {
		t.Helper()
		state, sErr := a.GetState(ctx, &merge.GetMergeStateReq{})
		require.NoError(t, sErr)
		require.NotNil(t, state.InFlight)
		started := disp.Started()
		require.NotEmpty(t, started)
		return started[len(started)-1].Req
	}

	// waitForGatedClaim proves the wake really reached ClaimSlot and was held by the gate, so the
	// released slot manager below is not merely uncontended.
	waitForGatedClaim := func(label string, before int) {
		t.Helper()
		require.Eventually(t, func() bool { return slots.BlockedClaims() > before }, 30*time.Second, 5*time.Millisecond,
			"%s must reach ClaimSlot, which the gate holds", label)
	}

	// EnqueueCandidate: the gate stays closed for the whole call, and the wake must reach ClaimSlot
	// while the call is still outstanding. A blocking intake cannot pass either assertion.
	requireIntakeReturnsWhileSlotManagerBlocked(t, slots, "EnqueueCandidate", func() error {
		_, enqErr := a.EnqueueCandidate(ctx, enqueueReq(runID, "a"))
		return enqErr
	})
	waitForGatedClaim("EnqueueCandidate", 0)
	slots.Release()
	waitIdle()

	first := inFlightReq()

	// Queue a distinct successor before reporting. With an empty queue a dropped wake is
	// invisible, because there is nothing left for the wake to dispatch.
	requireIntakeReturnsWhileSlotManagerBlocked(t, slots, "the second EnqueueCandidate", func() error {
		_, enqErr := a.EnqueueCandidate(ctx, enqueueReq(runID, "b"))
		return enqErr
	})
	slots.Release()
	waitIdle()
	require.Empty(t, dispatchFor(disp, "sofa/work/"+runID+"/b"),
		"the successor must wait while the first ticket is still in flight")

	blockedBeforeReport := slots.BlockedClaims()
	requireIntakeReturnsWhileSlotManagerBlocked(t, slots, "ReportCandidateResult", func() error {
		_, repErr := a.ReportCandidateResult(ctx, &daemon.MergeOutcomeReport{
			RequestID:       first.RequestID,
			RunID:           runID,
			MergeNodeAddr:   "merge.int",
			Epoch:           1,
			CandidateBranch: first.CandidateBranch,
			LeaseID:         first.LeaseID,
			ProcessID:       first.ProcessID,
			Result: runner.MergeCandidateResult{
				Status:        runner.MergeStatusReworkSource,
				TargetBranch:  first.CandidateBranch,
				FailureReport: "rework pending",
			},
		})
		return repErr
	})
	waitForGatedClaim("ReportCandidateResult", blockedBeforeReport)
	slots.Release()
	waitIdle()

	dispatchedSuccessor := dispatchFor(disp, "sofa/work/"+runID+"/b")
	require.NotEmpty(t, dispatchedSuccessor.RequestID,
		"the report wake must dispatch the queued successor")
	assert.NotEqual(t, first.RequestID, dispatchedSuccessor.RequestID)

	second := inFlightReq()
	require.Equal(t, dispatchedSuccessor.RequestID, second.RequestID)

	startedBeforeDead := len(disp.Started())
	blockedBeforeDead := slots.BlockedClaims()
	var deadResp *merge.OnWorkerDeadResp
	requireIntakeReturnsWhileSlotManagerBlocked(t, slots, "OnWorkerDead", func() error {
		resp, deadErr := a.OnWorkerDead(ctx, &registry.WorkerDeadNotification{
			LeaseID:   second.LeaseID,
			Reason:    "worker heartbeat lost",
			ProcessID: second.ProcessID,
		})
		deadResp = resp
		return deadErr
	})
	require.NotNil(t, deadResp)
	require.True(t, deadResp.Handled)
	waitForGatedClaim("OnWorkerDead", blockedBeforeDead)
	slots.Release()
	waitIdle()

	startedAfterDead := disp.Started()
	require.Greater(t, len(startedAfterDead), startedBeforeDead,
		"the worker-dead wake must start a fresh dispatch attempt")
	assert.Equal(t, second.RequestID, startedAfterDead[len(startedAfterDead)-1].Req.RequestID)

	third := inFlightReq()
	// CancelByRun removes every ticket of the cancelled run, so the observable successor must
	// belong to a different run; otherwise the queue is empty and the wake cannot be verified.
	const otherRunID = "run-async-fast-other"
	_, err = a.EnqueueCandidate(ctx, enqueueReq(otherRunID, "c"))
	require.NoError(t, err)
	waitIdle()
	require.Empty(t, dispatchFor(disp, "sofa/work/"+otherRunID+"/c"),
		"the cross-run successor must wait while the cancelled run is still in flight")

	startedBeforeCancel := len(disp.Started())
	blockedBeforeCancel := slots.BlockedClaims()
	var cancelResp *merge.CancelByRunResp
	requireIntakeReturnsWhileSlotManagerBlocked(t, slots, "CancelByRun", func() error {
		resp, cancelErr := a.CancelByRun(ctx, &merge.CancelByRunReq{RunID: runID, Reason: "test cancel"})
		cancelResp = resp
		return cancelErr
	})
	require.NotNil(t, cancelResp)
	require.True(t, cancelResp.CancelledInFlight)
	waitForGatedClaim("CancelByRun", blockedBeforeCancel)
	slots.Release()
	waitIdle()

	assert.Equal(t, third.RequestID, cancelResp.InFlightRequestID)
	require.Greater(t, len(disp.Started()), startedBeforeCancel,
		"the cancel wake must dispatch the surviving successor")
	require.NotEmpty(t, dispatchFor(disp, "sofa/work/"+otherRunID+"/c"))

	assert.Positive(t, slots.BlockedClaims(),
		"the gated slot manager must have held at least one dispatch, otherwise the test proves nothing")

	// The slot manager did confirm a dispatched ticket for every enqueue.
	branches := map[string]bool{}
	for _, call := range disp.Started() {
		branches[call.Req.CandidateBranch] = true
	}
	assert.True(t, branches["sofa/work/"+runID+"/a"], "the first ticket must eventually dispatch")
	assert.True(t, branches["sofa/work/"+runID+"/b"], "the second ticket must eventually dispatch")
	assert.Greater(t, slotsStarted(disp), 3)
}

func slotsStarted(disp *fakeMergeWorkerDispatcher) int {
	return len(disp.Started())
}

func dispatchFor(disp *fakeMergeWorkerDispatcher, branch string) daemon.RunMergeCandidateRequest {
	for _, call := range disp.Started() {
		if call.Req.CandidateBranch == branch {
			return call.Req
		}
	}
	return daemon.RunMergeCandidateRequest{}
}

func TestMergeActor_AsyncModeRejectsUnpreRegisteredBranchAndNeverCallsRunActor(t *testing.T) {
	ctx := context.Background()
	runID := "run-async-pre-reg"
	actorID, err := merge.MergeActorID("https://example.com/org/repo.git", git.WorkBranchName(runID, "merge.int"))
	require.NoError(t, err)

	slots := newFakeSlotManager(2)
	disp := &fakeMergeWorkerDispatcher{}
	notifier := &fakeRunMergeNotifier{}
	rem := &fakeReminderScheduler{}
	publisher := &recordingRelayPublisher{}
	sm := newMemoryStateManager()
	a := merge.NewMergeActor(merge.Options{
		ConfigResolver:    &fakeConfigResolver{},
		SlotManager:       slots,
		WorkerDispatcher:  disp,
		RunNotifier:       notifier,
		ReminderScheduler: rem,
		RelayPublisher:    publisher,
	})
	a.SetID(actorID)
	a.SetStateManager(sm)

	_, err = a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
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
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, merge.ErrInvalidTarget)

	state, stErr := a.GetState(ctx, &merge.GetMergeStateReq{})
	require.NoError(t, stErr)
	assert.Empty(t, state.Queue, "an unprepared async enqueue must never be queued")
	assert.Empty(t, state.History)
	assert.Nil(t, state.InFlight)
	assert.Empty(t, notifier.Branches(), "no branch may be registered for a rejected enqueue")
	assert.Empty(t, disp.Started())
	assert.Empty(t, publisher.Outbox())
}

func pendingAckRequestIDs(t *testing.T, sm *memoryStateManager) []string {
	t.Helper()
	notices := persistedOutboxNotices(t, sm)
	ids := make([]string, 0, len(notices))
	for _, notice := range notices {
		id, _ := notice["request_id"].(string)
		ids = append(ids, id)
	}
	return ids
}

func TestMergeActor_ProviderOnlyReminderDeliversAndSettlesAck(t *testing.T) {
	// server_cmd.go ships MergeActor with a ClientProvider and (until slice 112 wires the relay
	// bus) no RelayPublisher. That configuration must still deliver and settle merge results,
	// otherwise every merge result is stranded behind an outbox nothing ever drains.
	ctx := context.Background()
	runID := "run-provider-only"
	actorID, err := merge.MergeActorID("https://example.com/org/repo.git", git.WorkBranchName(runID, "merge.int"))
	require.NoError(t, err)

	slots := newFakeSlotManager(2)
	disp := &fakeMergeWorkerDispatcher{}
	notifier := &fakeRunMergeNotifier{}
	rem := &fakeReminderScheduler{}
	sm := newMemoryStateManager()
	a := merge.NewMergeActor(merge.Options{
		ClientProvider:    func() daprclient.Client { return nil },
		ConfigResolver:    &fakeConfigResolver{},
		SlotManager:       slots,
		WorkerDispatcher:  disp,
		RunNotifier:       notifier,
		ReminderScheduler: rem,
		SlotRetryInterval: 50 * time.Millisecond,
	})
	a.SetID(actorID)
	a.SetStateManager(sm)

	_, err = a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
		RunID:               runID,
		MergeNodeAddr:       "merge.int",
		MergeEpoch:          1,
		SourceNodeAddr:      "worker.a",
		SourceEpoch:         1,
		RepoURL:             "https://example.com/org/repo.git",
		BasedSource:         "main",
		BaseSHA:             sha1,
		BranchPreRegistered: true,
		CandidateBranch:     "sofa/work/" + runID + "/a",
		Sandbox:             sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
	})
	require.NoError(t, err)
	_, err = a.TryDispatch(ctx, &merge.TryDispatchReq{})
	require.NoError(t, err)
	started := disp.Started()
	require.Len(t, started, 1)

	_, err = a.ReportCandidateResult(ctx, &daemon.MergeOutcomeReport{
		RequestID:       started[0].Req.RequestID,
		RunID:           runID,
		MergeNodeAddr:   "merge.int",
		Epoch:           1,
		CandidateBranch: started[0].Req.CandidateBranch,
		LeaseID:         started[0].Req.LeaseID,
		ProcessID:       started[0].Req.ProcessID,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusSucceeded,
			TargetBranch:    git.WorkBranchName(runID, "merge.int"),
			LatestTargetSHA: sha2,
			MergedCommitSHA: sha2,
		},
	})
	require.NoError(t, err)

	assert.Empty(t, notifier.Notifications(), "intake must not deliver inline without a relay publisher")
	require.Equal(t, []string{started[0].Req.RequestID}, pendingAckRequestIDs(t, sm),
		"the durable acknowledgement must be queued and awaited")

	a.ReminderCall(merge.DefaultAckRetryReminderName, nil, "", "")

	notices := notifier.Notifications()
	require.Len(t, notices, 1, "the reminder turn must deliver the durable head")
	assert.Equal(t, started[0].Req.RequestID, notices[0].RequestID)
	assert.Equal(t, sha2, notices[0].Result.LatestTargetSHA)
	assert.Empty(t, pendingAckRequestIDs(t, sm), "a settled acknowledgement must clear the durable row")
	assert.Contains(t, rem.unregistered, merge.ActorType+"/"+actorID+"/"+merge.DefaultAckRetryReminderName)
}

// TestMergeActor_EnvelopeCarriesControlDomainAndOutbox pins MERGE-OUTBOX-ATOMICITY: the
// control projection, the domain blob and the durable acknowledgement rows are written under
// one envelope key, and the domain blob itself carries no acknowledgement rows.
func TestMergeActor_EnvelopeCarriesControlDomainAndOutbox(t *testing.T) {
	ctx := context.Background()
	runID := "run-envelope-outbox"
	actorID, err := merge.MergeActorID("https://example.com/org/repo.git", git.WorkBranchName(runID, "merge.int"))
	require.NoError(t, err)

	slots := newFakeSlotManager(2)
	disp := &fakeMergeWorkerDispatcher{}
	notifier := &fakeRunMergeNotifier{}
	sm := newMemoryStateManager()
	a := merge.NewMergeActor(merge.Options{
		ClientProvider:    func() daprclient.Client { return nil },
		ConfigResolver:    &fakeConfigResolver{},
		SlotManager:       slots,
		WorkerDispatcher:  disp,
		RunNotifier:       notifier,
		ReminderScheduler: &fakeReminderScheduler{},
	})
	a.SetID(actorID)
	a.SetStateManager(sm)

	_, err = a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
		RunID:               runID,
		MergeNodeAddr:       "merge.int",
		MergeEpoch:          1,
		SourceNodeAddr:      "worker.a",
		SourceEpoch:         1,
		RepoURL:             "https://example.com/org/repo.git",
		BasedSource:         "main",
		BaseSHA:             sha1,
		BranchPreRegistered: true,
		CandidateBranch:     "sofa/work/" + runID + "/a",
		Sandbox:             sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
	})
	require.NoError(t, err)
	_, err = a.TryDispatch(ctx, &merge.TryDispatchReq{})
	require.NoError(t, err)
	started := disp.Started()
	require.Len(t, started, 1)

	_, err = a.ReportCandidateResult(ctx, &daemon.MergeOutcomeReport{
		RequestID:       started[0].Req.RequestID,
		RunID:           runID,
		MergeNodeAddr:   "merge.int",
		Epoch:           1,
		CandidateBranch: started[0].Req.CandidateBranch,
		LeaseID:         started[0].Req.LeaseID,
		ProcessID:       started[0].Req.ProcessID,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusSucceeded,
			TargetBranch:    git.WorkBranchName(runID, "merge.int"),
			LatestTargetSHA: sha2,
			MergedCommitSHA: sha2,
		},
	})
	require.NoError(t, err)

	envelope := loadPersistedEnvelopeMap(t, sm)
	domainState := loadPersistedMergeStateMap(t, sm)
	_, hasControl := envelope["control"]
	require.True(t, hasControl, "the control projection must ship in the envelope")
	_, legacyKey := domainState["pending_acks"]
	require.False(t, legacyKey,
		"acknowledgements must not be duplicated into the domain blob; the envelope outbox owns them")

	rows, ok := envelope["outbox"].([]any)
	require.True(t, ok, "the envelope must carry the durable outbox")
	require.Len(t, rows, 1, "the reported candidate must leave exactly one durable row")
	row := rows[0].(map[string]any)
	assert.Equal(t, "merge-to-run:"+started[0].Req.RequestID, row["message_id"],
		"the row identity must stay the deterministic merge-to-run id")
	assert.Equal(t, string(protocol.BoundaryMergeToRun), row["boundary"])
	payload, ok := row["payload"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, started[0].Req.RequestID, payload["request_id"],
		"the row must round-trip the notice through the envelope, not the domain blob")
	control, ok := envelope["control"].(map[string]any)
	require.True(t, ok)
	assert.EqualValues(t, 1, control["outbox_len"],
		"the control projection must describe the outbox that ships in the same envelope")
	assert.Equal(t, "merge-to-run:"+started[0].Req.RequestID, control["outbox_head"])
}

// TestMergeActor_OutboxIsTheOnlyAckSource proves the reload path reads the envelope outbox and
// nothing else: a legacy-shaped domain blob that still carries pending_acks delivers nothing and
// leaves the retry reminder unregistered.
func TestMergeActor_OutboxIsTheOnlyAckSource(t *testing.T) {
	t.Parallel()
	runID := "run-outbox-authoritative"
	actorID, err := merge.MergeActorID("https://example.com/org/repo.git", git.WorkBranchName(runID, "merge.int"))
	require.NoError(t, err)

	notifier := &fakeRunMergeNotifier{}
	rem := &fakeReminderScheduler{}
	a, sm := newTestMergeActor(t, actorID, newFakeSlotManager(1), &fakeMergeWorkerDispatcher{}, &fakeConfigResolver{}, notifier, rem)

	staged := stagedAckMergeState(runID, "shaNew")
	require.Contains(t, staged, "pending_acks", "the fixture must stage a legacy-shaped acknowledgement")
	raw, err := json.Marshal(map[string]any{"domain": staged, "outbox": []any{}})
	require.NoError(t, err)
	sm.mu.Lock()
	sm.persisted[persistedMergeStateKey] = raw
	sm.mu.Unlock()

	a.ReminderCall(merge.DefaultAckRetryReminderName, nil, merge.DefaultAckRetryReminderName, "5s")

	assert.Empty(t, notifier.Notifications(),
		"a domain-blob acknowledgement must never be delivered once the envelope outbox is authoritative")
	assert.Empty(t, pendingAckRequestIDs(t, sm))
}

func TestMergeActor_AckOutboxReArmsRetryTimerForRetryableVerdict(t *testing.T) {
	ctx := context.Background()
	runID := "run-ack-retryable"
	actorID, err := merge.MergeActorID("https://example.com/org/repo.git", git.WorkBranchName(runID, "merge.int"))
	require.NoError(t, err)

	slots := newFakeSlotManager(2)
	disp := &fakeMergeWorkerDispatcher{}
	notifier := &fakeRunMergeNotifier{}
	rem := &fakeReminderScheduler{}
	publisher := &recordingRelayPublisher{}
	sm := newMemoryStateManager()
	a := merge.NewMergeActor(merge.Options{
		ConfigResolver:    &fakeConfigResolver{},
		SlotManager:       slots,
		WorkerDispatcher:  disp,
		RunNotifier:       notifier,
		ReminderScheduler: rem,
		SlotRetryInterval: 50 * time.Millisecond,
		RelayPublisher:    publisher,
	})
	a.SetID(actorID)
	a.SetStateManager(sm)

	_, err = a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
		RunID:               runID,
		MergeNodeAddr:       "merge.int",
		MergeEpoch:          1,
		SourceNodeAddr:      "worker.a",
		SourceEpoch:         1,
		RepoURL:             "https://example.com/org/repo.git",
		BasedSource:         "main",
		BaseSHA:             sha1,
		BranchPreRegistered: true,
		CandidateBranch:     "sofa/work/" + runID + "/a",
		Sandbox:             sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
	})
	require.NoError(t, err)
	_, err = a.TryDispatch(ctx, &merge.TryDispatchReq{})
	require.NoError(t, err)
	started := disp.Started()
	require.Len(t, started, 1)
	_, err = a.ReportCandidateResult(ctx, &daemon.MergeOutcomeReport{
		RequestID:       started[0].Req.RequestID,
		RunID:           runID,
		MergeNodeAddr:   "merge.int",
		Epoch:           1,
		CandidateBranch: started[0].Req.CandidateBranch,
		LeaseID:         started[0].Req.LeaseID,
		ProcessID:       started[0].Req.ProcessID,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusSucceeded,
			TargetBranch:    git.WorkBranchName(runID, "merge.int"),
			LatestTargetSHA: sha2,
			MergedCommitSHA: sha2,
		},
	})
	require.NoError(t, err)

	sent := publisher.Outbox()
	require.Len(t, sent, 1)
	registeredBefore := len(rem.registered)

	resp, err := a.AckOutbox(ctx, &protocol.AckOutboxReq{
		MessageID: sent[0].MessageID,
		Verdict:   protocol.AckRetryableError,
	})
	require.NoError(t, err)
	assert.False(t, resp.Cleared, "a retryable verdict must not clear the durable row")
	assert.False(t, resp.Empty)
	assert.Equal(t, []string{started[0].Req.RequestID}, pendingAckRequestIDs(t, sm),
		"the durable row must survive a retryable verdict")
	assert.Len(t, publisher.Outbox(), 1, "a retryable verdict must not republish the head")

	registered := rem.registered
	require.Greater(t, len(registered), registeredBefore,
		"a retryable verdict must re-arm the ack retry reminder")
	assert.Contains(t, registered[len(registered)-1], merge.DefaultAckRetryReminderName)
}

func TestMergeActor_AsyncOutboxSettlesMultipleRowsAndHandsOffHead(t *testing.T) {
	ctx := context.Background()
	runID := "run-outbox-multi"
	actorID, err := merge.MergeActorID("https://example.com/org/repo.git", git.WorkBranchName(runID, "merge.int"))
	require.NoError(t, err)

	slots := newFakeSlotManager(2)
	disp := &fakeMergeWorkerDispatcher{}
	notifier := &fakeRunMergeNotifier{}
	rem := &fakeReminderScheduler{}
	publisher := &recordingRelayPublisher{}
	sm := newMemoryStateManager()
	a := merge.NewMergeActor(merge.Options{
		ConfigResolver:    &fakeConfigResolver{},
		SlotManager:       slots,
		WorkerDispatcher:  disp,
		RunNotifier:       notifier,
		ReminderScheduler: rem,
		SlotRetryInterval: 50 * time.Millisecond,
		RelayPublisher:    publisher,
	})
	a.SetID(actorID)
	a.SetStateManager(sm)

	enqueue := func(source string) {
		t.Helper()
		_, eErr := a.EnqueueCandidate(ctx, &merge.EnqueueCandidateReq{
			RunID:               runID,
			MergeNodeAddr:       "merge.int",
			MergeEpoch:          1,
			SourceNodeAddr:      "worker." + source,
			SourceEpoch:         1,
			RepoURL:             "https://example.com/org/repo.git",
			BasedSource:         "main",
			BaseSHA:             sha1,
			BranchPreRegistered: true,
			CandidateBranch:     "sofa/work/" + runID + "/" + source,
			Sandbox:             sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
		})
		require.NoError(t, eErr)
		_, dErr := a.TryDispatch(ctx, &merge.TryDispatchReq{})
		require.NoError(t, dErr)
	}
	inflightFor := func(source string) daemon.RunMergeCandidateRequest {
		t.Helper()
		req := dispatchFor(disp, "sofa/work/"+runID+"/"+source)
		require.NotEmpty(t, req.RequestID, "expected a dispatched ticket for %s", source)
		return req
	}
	reportSuccess := func(req daemon.RunMergeCandidateRequest, tip string) {
		t.Helper()
		_, rErr := a.ReportCandidateResult(ctx, &daemon.MergeOutcomeReport{
			RequestID:       req.RequestID,
			RunID:           runID,
			MergeNodeAddr:   "merge.int",
			Epoch:           1,
			CandidateBranch: req.CandidateBranch,
			LeaseID:         req.LeaseID,
			ProcessID:       req.ProcessID,
			Result: runner.MergeCandidateResult{
				Status:          runner.MergeStatusSucceeded,
				TargetBranch:    git.WorkBranchName(runID, "merge.int"),
				LatestTargetSHA: tip,
				MergedCommitSHA: tip,
			},
		})
		require.NoError(t, rErr)
	}

	// Two succeeding reports before any acknowledgement leave two durable rows.
	enqueue("t1")
	t1 := inflightFor("t1")
	reportSuccess(t1, sha2)
	enqueue("t2")
	t2 := inflightFor("t2")
	reportSuccess(t2, sha3)

	sent := publisher.Outbox()
	require.Len(t, sent, 2)
	headID := sent[0].MessageID
	require.NotEmpty(t, headID)
	assert.Equal(t, headID, sent[1].MessageID, "the republished head must keep its deterministic id")
	var refreshed merge.MergeCandidateNotification
	require.NoError(t, json.Unmarshal(sent[1].Payload, &refreshed))
	assert.Equal(t, t1.RequestID, refreshed.RequestID)
	assert.Equal(t, sha3, refreshed.Result.LatestTargetSHA, "the head must carry the newest tip")
	require.Equal(t, []string{t1.RequestID, t2.RequestID}, pendingAckRequestIDs(t, sm))

	// Retryable: keep both rows, publish nothing.
	resp, err := a.AckOutbox(ctx, &protocol.AckOutboxReq{MessageID: headID, Verdict: protocol.AckRetryableError})
	require.NoError(t, err)
	assert.False(t, resp.Cleared)
	assert.False(t, resp.Empty)
	assert.Len(t, publisher.Outbox(), 2, "a retryable verdict must not republish the head")
	require.Equal(t, []string{t1.RequestID, t2.RequestID}, pendingAckRequestIDs(t, sm))

	// Unknown id: clear nothing, publish nothing.
	resp, err = a.AckOutbox(ctx, &protocol.AckOutboxReq{MessageID: "merge-to-run:unknown", Verdict: protocol.AckAccepted})
	require.NoError(t, err)
	assert.False(t, resp.Cleared)
	assert.False(t, resp.Empty)
	assert.Len(t, publisher.Outbox(), 2)
	require.Equal(t, []string{t1.RequestID, t2.RequestID}, pendingAckRequestIDs(t, sm))

	// Accepting the head removes exactly that row and hands off the new head immediately.
	resp, err = a.AckOutbox(ctx, &protocol.AckOutboxReq{MessageID: headID, Verdict: protocol.AckAccepted})
	require.NoError(t, err)
	assert.True(t, resp.Cleared)
	assert.False(t, resp.Empty)
	require.Equal(t, []string{t2.RequestID}, pendingAckRequestIDs(t, sm),
		"only the acknowledged row may be cleared")
	sent = publisher.Outbox()
	require.Len(t, sent, 3, "settling the head must publish the next head immediately")
	var handoff merge.MergeCandidateNotification
	require.NoError(t, json.Unmarshal(sent[2].Payload, &handoff))
	assert.Equal(t, t2.RequestID, handoff.RequestID)
	tailID := sent[2].MessageID
	require.NotEqual(t, headID, tailID, "each ticket must have its own message id")

	// Replaying the already cleared id is a no-op.
	resp, err = a.AckOutbox(ctx, &protocol.AckOutboxReq{MessageID: headID, Verdict: protocol.AckAccepted})
	require.NoError(t, err)
	assert.False(t, resp.Cleared)
	assert.False(t, resp.Empty)
	assert.Len(t, publisher.Outbox(), 3, "a replayed ack must not publish anything")
	require.Equal(t, []string{t2.RequestID}, pendingAckRequestIDs(t, sm))

	// One reminder replay publishes exactly one head, never the whole queue.
	a.ReminderCall(merge.DefaultAckRetryReminderName, nil, "", "")
	sent = publisher.Outbox()
	require.Len(t, sent, 4, "the reminder must replay a single head")
	var replayed merge.MergeCandidateNotification
	require.NoError(t, json.Unmarshal(sent[3].Payload, &replayed))
	assert.Equal(t, t2.RequestID, replayed.RequestID)

	// Settling the final head empties the outbox and unregisters the retry reminder.
	resp, err = a.AckOutbox(ctx, &protocol.AckOutboxReq{MessageID: tailID, Verdict: protocol.AckAccepted})
	require.NoError(t, err)
	assert.True(t, resp.Cleared)
	assert.True(t, resp.Empty)
	assert.Empty(t, pendingAckRequestIDs(t, sm))
	assert.Len(t, publisher.Outbox(), 4)
	assert.Contains(t, rem.unregistered, merge.ActorType+"/"+actorID+"/"+merge.DefaultAckRetryReminderName)
}
