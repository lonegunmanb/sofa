package registry_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dapr/go-sdk/actor"
	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/protocol"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

var _ actor.StateManagerContext = (*memoryStateManager)(nil)

type fakeProber struct {
	mu      sync.Mutex
	errByID map[string]error
	calls   []string
}

func (p *fakeProber) Ping(_ context.Context, appID, processID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, processID+"@"+appID)
	if err, ok := p.errByID[processID]; ok {
		return err
	}
	return nil
}

func (p *fakeProber) setErr(processID string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.errByID == nil {
		p.errByID = make(map[string]error)
	}
	if err == nil {
		delete(p.errByID, processID)
	} else {
		p.errByID[processID] = err
	}
}

type deadNoticeCall struct {
	OwnerActorType string
	OwnerActorID   string
	Notice         registry.WorkerDeadNotification
}

type fakeDeadNotifier struct {
	mu    sync.Mutex
	calls []deadNoticeCall
}

func (n *fakeDeadNotifier) NotifyWorkerDead(_ context.Context, ownerActorType, ownerActorID string, notice registry.WorkerDeadNotification) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls = append(n.calls, deadNoticeCall{
		OwnerActorType: ownerActorType,
		OwnerActorID:   ownerActorID,
		Notice:         notice,
	})
	return nil
}

func (n *fakeDeadNotifier) Calls() []deadNoticeCall {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]deadNoticeCall, len(n.calls))
	copy(out, n.calls)
	return out
}

type fakeReminderScheduler struct {
	mu    sync.Mutex
	calls int
}

func (r *fakeReminderScheduler) EnsureProbeReminder(_ context.Context, _, _, _ string, _, _ time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	return nil
}

func newTestActor(
	t *testing.T,
	clock func() time.Time,
	prober registry.Prober,
	notifier registry.DeadNotifier,
	sched registry.ReminderScheduler,
) (*genregistry.ProcessRegistryActor, *memoryStateManager) {
	t.Helper()
	sm := newMemoryStateManager()
	a := genregistry.NewProcessRegistryActor(genregistry.Options{
		Prober:            prober,
		DeadNotifier:      notifier,
		ReminderScheduler: sched,
		Clock:             clock,
		SuspectTimeout:    15 * time.Second,
		ProbeInterval:     3 * time.Second,
		DeadThreshold:     3,
	})
	a.SetID(registry.GlobalActorID)
	a.SetStateManager(sm)
	return a, sm
}

func TestProcessRegistryActor_LeastLoadArchAndSaturation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	assert.Equal(t, "ProcessRegistryActor", registry.ActorType)
	assert.Equal(t, "global", registry.GlobalActorID)
	assert.Equal(t, 10, registry.DefaultWorkerMaxConcurrency)
	assert.Equal(t, 2, registry.DefaultDevMaxConcurrency)

	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	sched := &fakeReminderScheduler{}
	a, _ := newTestActor(t, func() time.Time { return now }, &fakeProber{}, &fakeDeadNotifier{}, sched)

	// Register w1 (max=10) first and load it with 5 active slots.
	reg1, err := a.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:      "p1",
		AppID:          "sofa-worker-p1",
		MaxConcurrency: registry.DefaultWorkerMaxConcurrency,
		Arch:           "linux/amd64",
	})
	require.NoError(t, err)
	assert.True(t, reg1.Registered)
	assert.Equal(t, registry.StatusHealthy, reg1.Status)
	assert.GreaterOrEqual(t, sched.calls, 1)

	for i := range 5 {
		cl, cerr := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
			LeaseKey:       fmt.Sprintf("pre-p1-%d", i),
			OwnerActorType: "NodeActor",
			OwnerActorID:   fmt.Sprintf("n%d", i),
			RequiredArch:   "linux/amd64",
		})
		require.NoError(t, cerr)
		require.True(t, cl.Granted)
		assert.Equal(t, "p1", cl.ProcessID)
	}

	// Register w2 (max=10) and allocate 1 slot to it -> 1/10 vs 5/10.
	_, err = a.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:      "p2",
		AppID:          "sofa-worker-p2",
		MaxConcurrency: 10,
		Arch:           "linux/amd64",
	})
	require.NoError(t, err)

	cl2, err := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "first-p2",
		OwnerActorType: "NodeActor",
		OwnerActorID:   "n-p2-1",
		RequiredArch:   "linux/amd64",
	})
	require.NoError(t, err)
	require.True(t, cl2.Granted)
	assert.Equal(t, "p2", cl2.ProcessID)

	// Next ClaimSlot must still choose p2 (active=1/10) over p1 (active=5/10).
	cl3, err := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "second-p2",
		OwnerActorType: "NodeActor",
		OwnerActorID:   "n-p2-2",
		RequiredArch:   "linux/amd64",
	})
	require.NoError(t, err)
	require.True(t, cl3.Granted)
	assert.Equal(t, "p2", cl3.ProcessID)

	// Register arm64 worker p3 (max=2) -> RequiredArch "linux/arm64" selects p3 exclusively.
	_, err = a.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:      "p3-arm",
		AppID:          "sofa-worker-p3",
		MaxConcurrency: registry.DefaultDevMaxConcurrency,
		Arch:           "linux/arm64",
	})
	require.NoError(t, err)

	arm1, err := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "arm-1",
		OwnerActorType: "NodeActor",
		OwnerActorID:   "n-arm-1",
		RequiredArch:   "linux/arm64",
	})
	require.NoError(t, err)
	require.True(t, arm1.Granted)
	assert.Equal(t, "p3-arm", arm1.ProcessID)

	// Unsupported arch returns Granted: false without error.
	winClaim, err := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "win-1",
		OwnerActorType: "NodeActor",
		OwnerActorID:   "n-win",
		RequiredArch:   "windows/amd64",
	})
	require.NoError(t, err)
	assert.False(t, winClaim.Granted)

	// Fill remaining arm64 slot, then verify saturation returns Granted: false.
	arm2, err := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "arm-2",
		OwnerActorType: "NodeActor",
		OwnerActorID:   "n-arm-2",
		RequiredArch:   "linux/arm64",
	})
	require.NoError(t, err)
	require.True(t, arm2.Granted)

	armFull, err := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "arm-3",
		OwnerActorType: "NodeActor",
		OwnerActorID:   "n-arm-3",
		RequiredArch:   "linux/arm64",
	})
	require.NoError(t, err)
	assert.False(t, armFull.Granted)

	// Heterogeneous capacity ratio check: p-big (max=10, active=4 -> 40%) vs p-small (max=2, active=1 -> 50%).
	// Release one slot from p3-arm so it is 1/2 (50%), and register p4-arm (max=10) with 4/10 (40%).
	rel, err := a.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseID: arm1.LeaseID})
	require.NoError(t, err)
	assert.True(t, rel.Released)

	_, err = a.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:      "p4-arm",
		AppID:          "sofa-worker-p4",
		MaxConcurrency: 10,
		Arch:           "linux/arm64",
	})
	require.NoError(t, err)
	for i := range 4 {
		c, cerr := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
			LeaseKey:       fmt.Sprintf("pre-p4-%d", i),
			OwnerActorType: "NodeActor",
			OwnerActorID:   fmt.Sprintf("n-p4-%d", i),
			RequiredArch:   "linux/arm64",
		})
		require.NoError(t, cerr)
		require.True(t, c.Granted)
		assert.Equal(t, "p4-arm", c.ProcessID)
	}
	// Now p4-arm is 4/10 (40%) and p3-arm is 1/2 (50%). Next claim must select p4-arm!
	ratioClaim, err := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "arm-ratio-check",
		OwnerActorType: "NodeActor",
		OwnerActorID:   "n-ratio",
		RequiredArch:   "linux/arm64",
	})
	require.NoError(t, err)
	require.True(t, ratioClaim.Granted)
	assert.Equal(t, "p4-arm", ratioClaim.ProcessID)
}

func TestProcessRegistryActor_IdempotentClaimAndRelease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	a, _ := newTestActor(t, func() time.Time { return now }, &fakeProber{}, &fakeDeadNotifier{}, &fakeReminderScheduler{})

	_, err := a.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:      "p1",
		AppID:          "sofa-worker-p1",
		MaxConcurrency: 2,
		Arch:           "linux/amd64",
	})
	require.NoError(t, err)

	c1, err := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "run-1/worker.a/e1",
		OwnerActorType: "NodeActor",
		OwnerActorID:   "run-1__worker-a",
	})
	require.NoError(t, err)
	require.True(t, c1.Granted)
	require.NotEmpty(t, c1.LeaseID)

	// Duplicate ClaimSlot with same LeaseKey must return the exact same LeaseID without consuming a 2nd slot.
	c1Dup, err := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "run-1/worker.a/e1",
		OwnerActorType: "NodeActor",
		OwnerActorID:   "run-1__worker-a",
	})
	require.NoError(t, err)
	assert.True(t, c1Dup.Granted)
	assert.Equal(t, c1.LeaseID, c1Dup.LeaseID)
	assert.Equal(t, c1.ProcessID, c1Dup.ProcessID)
	assert.Equal(t, c1.AppID, c1Dup.AppID)

	list, err := a.ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, list.Processes, 1)
	assert.Equal(t, 1, list.Processes[0].ActiveSlots)

	// ReleaseSlot is idempotent.
	r1, err := a.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseID: c1.LeaseID})
	require.NoError(t, err)
	assert.True(t, r1.Released)

	r2, err := a.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseID: c1.LeaseID})
	require.NoError(t, err)
	assert.False(t, r2.Released)

	r3, err := a.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseKey: "run-1/worker.a/e1"})
	require.NoError(t, err)
	assert.False(t, r3.Released)

	listAfter, err := a.ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	assert.Equal(t, 0, listAfter.Processes[0].ActiveSlots)
}

func TestProcessRegistryActor_ThreeStateLivenessRecoveryAndDeadNotification(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var mu sync.Mutex
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(d)
	}

	prober := &fakeProber{}
	notifier := &fakeDeadNotifier{}
	a, sm := newTestActor(t, clock, prober, notifier, &fakeReminderScheduler{})

	_, err := a.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:      "p1",
		AppID:          "sofa-worker-p1",
		MaxConcurrency: 4,
		Arch:           "linux/amd64",
	})
	require.NoError(t, err)

	_, err = a.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:      "p2",
		AppID:          "sofa-worker-p2",
		MaxConcurrency: 4,
		Arch:           "linux/amd64",
	})
	require.NoError(t, err)

	// Give p1 two leases owned by NodeActor and MergeActor.
	l1, err := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "run-1/worker.step1/e1",
		OwnerActorType: "NodeActor",
		OwnerActorID:   "run-1__step1",
	})
	require.NoError(t, err)
	require.True(t, l1.Granted)
	require.Equal(t, "p1", l1.ProcessID)

	// Claim another on p2 so p1 and p2 are tied (1/4 vs 1/4), then verify ReportSuspect/timeout isolates p1.
	l2, err := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "run-1/worker.step2/e1",
		OwnerActorType: "NodeActor",
		OwnerActorID:   "run-1__step2",
	})
	require.NoError(t, err)
	require.True(t, l2.Granted)
	require.Equal(t, "p2", l2.ProcessID)

	l3, err := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "run-1/merge.int/e1",
		OwnerActorType: "MergeActor",
		OwnerActorID:   "merge-hash-1",
	})
	require.NoError(t, err)
	require.True(t, l3.Granted)
	require.Equal(t, "p1", l3.ProcessID)

	// Advance 10s, p2 heartbeats, p1 does not. Advance another 6s -> p1 silent for 16s (> 15s SuspectTimeout).
	advance(10 * time.Second)
	hb2, err := a.Heartbeat(ctx, &registry.HeartbeatReq{ProcessID: "p2"})
	require.NoError(t, err)
	assert.Equal(t, registry.StatusHealthy, hb2.Status)
	assert.False(t, hb2.FenceRequired)

	advance(6 * time.Second)

	// ReminderCall moves p1 to SUSPECT and probes it; prober succeeds -> recovers immediately to HEALTHY.
	savesBefore := sm.SaveCount()
	a.ReminderCall(registry.DefaultReminderName, nil, "3s", "3s")
	assert.Greater(t, sm.SaveCount(), savesBefore, "ReminderCall MUST explicitly call StateManager.Save")

	list1, err := a.ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	byID := map[string]registry.ProcessRecord{}
	for _, p := range list1.Processes {
		byID[p.ProcessID] = p
	}
	assert.Equal(t, registry.StatusHealthy, byID["p1"].Status)
	assert.Equal(t, 2, byID["p1"].ActiveSlots)
	assert.Empty(t, notifier.Calls())

	// Now explicitly mark p1 SUSPECT via ReportSuspect and make p1's ping fail.
	rep, err := a.ReportSuspect(ctx, &registry.ReportSuspectReq{ProcessID: "p1", Reason: "rpc timeout"})
	require.NoError(t, err)
	assert.Equal(t, registry.StatusSuspect, rep.Status)

	// While SUSPECT, new ClaimSlot MUST skip p1 and allocate on p2.
	newSlot, err := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "run-2/worker.x/e1",
		OwnerActorType: "NodeActor",
		OwnerActorID:   "run-2__x",
	})
	require.NoError(t, err)
	require.True(t, newSlot.Granted)
	assert.Equal(t, "p2", newSlot.ProcessID)

	// Existing leases on p1 are preserved while SUSPECT (idempotent ClaimSlot returns p1's existing lease).
	idemSuspect, err := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "run-1/worker.step1/e1",
		OwnerActorType: "NodeActor",
		OwnerActorID:   "run-1__step1",
	})
	require.NoError(t, err)
	assert.Equal(t, l1.LeaseID, idemSuspect.LeaseID)
	assert.Equal(t, "p1", idemSuspect.ProcessID)

	// Fail ping 2 times -> still SUSPECT, no OnWorkerDead yet.
	prober.setErr("p1", errors.New("connection refused"))
	a.ReminderCall(registry.DefaultReminderName, nil, "3s", "3s")
	a.ReminderCall(registry.DefaultReminderName, nil, "3s", "3s")
	assert.Empty(t, notifier.Calls())

	// Keep p2 alive before 3rd reminder.
	_, err = a.Heartbeat(ctx, &registry.HeartbeatReq{ProcessID: "p2"})
	require.NoError(t, err)

	// 3rd failed probe reaches DeadThreshold (3) -> p1 becomes DEAD, leases purged, OnWorkerDead fired for both owners!
	savesBeforeDead := sm.SaveCount()
	a.ReminderCall(registry.DefaultReminderName, nil, "3s", "3s")
	assert.Greater(t, sm.SaveCount(), savesBeforeDead, "ReminderCall MUST explicitly persist DEAD state")

	// Reload via fresh actor on same StateManagerContext to prove persisted state (not just memory) was saved!
	reloaded, _ := newTestActor(t, clock, prober, notifier, &fakeReminderScheduler{})
	reloaded.SetStateManager(sm)

	listDead, err := reloaded.ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	byID = map[string]registry.ProcessRecord{}
	for _, p := range listDead.Processes {
		byID[p.ProcessID] = p
	}
	assert.Equal(t, registry.StatusDead, byID["p1"].Status)
	assert.Equal(t, 0, byID["p1"].ActiveSlots)

	deadCalls := notifier.Calls()
	require.Len(t, deadCalls, 2)
	assert.ElementsMatch(t, []deadNoticeCall{
		{
			OwnerActorType: "NodeActor",
			OwnerActorID:   "run-1__step1",
			Notice: registry.WorkerDeadNotification{
				LeaseID:   l1.LeaseID,
				LeaseKey:  l1.LeaseKey,
				ProcessID: "p1",
				AppID:     "sofa-worker-p1",
				Reason:    "probe threshold exceeded (3): connection refused",
			},
		},
		{
			OwnerActorType: "MergeActor",
			OwnerActorID:   "merge-hash-1",
			Notice: registry.WorkerDeadNotification{
				LeaseID:   l3.LeaseID,
				LeaseKey:  l3.LeaseKey,
				ProcessID: "p1",
				AppID:     "sofa-worker-p1",
				Reason:    "probe threshold exceeded (3): connection refused",
			},
		},
	}, deadCalls)

	// Heartbeat from DEAD p1 or unknown process MUST return StatusDead + FenceRequired: true and NEVER resurrect.
	hbDead, err := reloaded.Heartbeat(ctx, &registry.HeartbeatReq{ProcessID: "p1"})
	require.NoError(t, err)
	assert.Equal(t, registry.StatusDead, hbDead.Status)
	assert.True(t, hbDead.FenceRequired)

	hbUnknown, err := reloaded.Heartbeat(ctx, &registry.HeartbeatReq{ProcessID: "never-registered"})
	require.NoError(t, err)
	assert.Equal(t, registry.StatusDead, hbUnknown.Status)
	assert.True(t, hbUnknown.FenceRequired)

	// Re-registering the DEAD ProcessID must fail (must rotate ProcessID).
	_, err = reloaded.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID: "p1",
		AppID:     "sofa-worker-p1",
	})
	require.Error(t, err)

	// Re-claiming previously dead LeaseKey now allocates a fresh slot on healthy p2!
	reclaim, err := reloaded.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "run-1/worker.step1/e1",
		OwnerActorType: "NodeActor",
		OwnerActorID:   "run-1__step1",
	})
	require.NoError(t, err)
	require.True(t, reclaim.Granted)
	assert.Equal(t, "p2", reclaim.ProcessID)
	assert.NotEqual(t, l1.LeaseID, reclaim.LeaseID)
}

func reloadRegistryActor(sm *memoryStateManager) *genregistry.ProcessRegistryActor {
	a := genregistry.NewProcessRegistryActor(genregistry.Options{
		Clock:          time.Now,
		SuspectTimeout: 15 * time.Second,
		ProbeInterval:  3 * time.Second,
		DeadThreshold:  3,
	})
	a.SetID(registry.GlobalActorID)
	a.SetStateManager(sm)
	return a
}

func TestRegisterProcessStoresCapacityAndAttributes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	actor, sm := newTestActor(t, time.Now, &fakeProber{}, &fakeDeadNotifier{}, nil)

	req := &registry.RegisterProcessReq{
		ProcessID:              "proc-capacity",
		AppID:                  "app-capacity",
		MaxConcurrency:         4,
		Arch:                   "amd64",
		TotalMilliCPU:          16000,
		AllocatableMilliCPU:    15000,
		TotalMemoryBytes:       64 << 30,
		AllocatableMemoryBytes: 63 << 30,
		Attributes:             map[string]string{"os": "linux", "meta.pool": "gpu-ci"},
	}
	_, err := actor.RegisterProcess(ctx, req)
	require.NoError(t, err)

	resp, err := reloadRegistryActor(sm).ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, resp.Processes, 1)
	got := resp.Processes[0]
	assert.Equal(t, int64(16000), got.TotalMilliCPU)
	assert.Equal(t, int64(15000), got.AllocatableMilliCPU)
	assert.Equal(t, uint64(64<<30), got.TotalMemoryBytes)
	assert.Equal(t, uint64(63<<30), got.AllocatableMemoryBytes)
	assert.Equal(t, map[string]string{"os": "linux", "meta.pool": "gpu-ci"}, got.Attributes)

	req.Attributes["meta.pool"] = "mutated-after-register"
	resp, err = reloadRegistryActor(sm).ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	assert.Equal(t, "gpu-ci", resp.Processes[0].Attributes["meta.pool"], "registry must clone attributes on write")

	_, err = actor.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:              "proc-capacity",
		AppID:                  "app-capacity",
		MaxConcurrency:         8,
		Arch:                   "arm64",
		TotalMilliCPU:          8000,
		AllocatableMilliCPU:    7000,
		TotalMemoryBytes:       32 << 30,
		AllocatableMemoryBytes: 31 << 30,
		Attributes:             map[string]string{"os": "linux", "meta.pool": "cpu-ci"},
	})
	require.NoError(t, err)

	resp, err = reloadRegistryActor(sm).ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	got = resp.Processes[0]
	assert.Equal(t, int64(8000), got.TotalMilliCPU)
	assert.Equal(t, int64(7000), got.AllocatableMilliCPU)
	assert.Equal(t, uint64(32<<30), got.TotalMemoryBytes)
	assert.Equal(t, uint64(31<<30), got.AllocatableMemoryBytes)
	assert.Equal(t, "cpu-ci", got.Attributes["meta.pool"])
	assert.Equal(t, 8, got.MaxConcurrency)
	assert.Equal(t, "arm64", got.Arch)
}

func TestRegistryCapacityWireNames(t *testing.T) {
	t.Parallel()

	req := registry.RegisterProcessReq{
		ProcessID:              "proc-wire",
		AppID:                  "app-wire",
		TotalMilliCPU:          16000,
		AllocatableMilliCPU:    15000,
		TotalMemoryBytes:       64 << 30,
		AllocatableMemoryBytes: 63 << 30,
		Attributes:             map[string]string{"meta.pool": "gpu-ci"},
	}
	rawReq, err := json.Marshal(req)
	require.NoError(t, err)
	var reqKeys map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rawReq, &reqKeys))
	for _, key := range []string{
		"total_milli_cpu", "allocatable_milli_cpu",
		"total_memory_bytes", "allocatable_memory_bytes", "attributes",
	} {
		_, ok := reqKeys[key]
		assert.True(t, ok, "RegisterProcessReq JSON must use the frozen wire name %q: %s", key, rawReq)
	}

	rec := registry.ProcessRecord{
		ProcessID:              "proc-wire",
		AppID:                  "app-wire",
		TotalMilliCPU:          16000,
		AllocatableMilliCPU:    15000,
		TotalMemoryBytes:       64 << 30,
		AllocatableMemoryBytes: 63 << 30,
		Attributes:             map[string]string{"meta.pool": "gpu-ci"},
	}
	rawRec, err := json.Marshal(rec)
	require.NoError(t, err)
	var recKeys map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rawRec, &recKeys))
	for _, key := range []string{
		"total_milli_cpu", "allocatable_milli_cpu",
		"total_memory_bytes", "allocatable_memory_bytes", "attributes",
	} {
		_, ok := recKeys[key]
		assert.True(t, ok, "ProcessRecord JSON must use the frozen wire name %q: %s", key, rawRec)
	}

	// attributes is omitempty: a record without attributes must not emit the key.
	noAttrs, err := json.Marshal(registry.ProcessRecord{ProcessID: "p", AppID: "a"})
	require.NoError(t, err)
	var noAttrsKeys map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(noAttrs, &noAttrsKeys))
	_, present := noAttrsKeys["attributes"]
	assert.False(t, present, "attributes must be omitted when nil: %s", noAttrs)

	// Slice 066: the scheduler decision payload keeps the same frozen snake_case wire names.
	claimRaw, err := json.Marshal(registry.ClaimSlotResp{
		Granted:         false,
		Pending:         true,
		RetryAfter:      registry.DefaultPendingClaimTTL,
		Rejections:      registry.PlacementRejections{CPUMemory: 2, ActiveDrain: 1},
		PendingQueueLen: 1,
	})
	require.NoError(t, err)
	var claimKeys map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(claimRaw, &claimKeys))
	for _, key := range []string{"pending", "retry_after", "rejections", "pending_queue_len"} {
		_, ok := claimKeys[key]
		assert.True(t, ok, "ClaimSlotResp JSON must use the frozen wire name %q: %s", key, claimRaw)
	}
	var rejectionKeys map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(claimKeys["rejections"], &rejectionKeys))
	for _, key := range []string{"cpu_memory", "active_drain"} {
		_, ok := rejectionKeys[key]
		assert.True(t, ok, "PlacementRejections JSON must use the frozen wire name %q: %s", key, claimRaw)
	}
	assert.JSONEq(t, "2", string(rejectionKeys["cpu_memory"]))
	_, zeroPresent := rejectionKeys["device"]
	assert.False(t, zeroPresent, "zero counters are omitted per the blueprint: %s", claimRaw)

	listRaw, err := json.Marshal(registry.ListProcessesResp{
		Processes:    []registry.ProcessRecord{},
		PendingQueue: []registry.PendingClaim{{LeaseKey: "run-1/node.a/e1"}},
		ActiveDrain:  &registry.DrainReservation{LeaseKey: "run-1/node.a/e1", TargetProcessID: "proc-1"},
	})
	require.NoError(t, err)
	var listKeys map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(listRaw, &listKeys))
	for _, key := range []string{"pending_queue", "active_drain"} {
		_, ok := listKeys[key]
		assert.True(t, ok, "ListProcessesResp JSON must use the frozen wire name %q: %s", key, listRaw)
	}
}

func TestRegistryReadsLegacyRecordWithoutCapacityFields(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, sm := newTestActor(t, time.Now, &fakeProber{}, &fakeDeadNotifier{}, nil)

	// Seed a payload that predates slice 062: no capacity keys and no attributes.
	legacy := []byte(`{"domain":{"processes":{"proc-legacy":{"process_id":"proc-legacy","app_id":"app-legacy","max_concurrency":2,"active_slots":0,"arch":"amd64","status":"HEALTHY","registered_at":"2026-01-01T00:00:00Z","last_heartbeat_at":"2026-01-01T00:00:00Z","consecutive_failures":0}}}}`)
	sm.mu.Lock()
	sm.persisted["sofa:actor:envelope"] = legacy
	sm.mu.Unlock()

	resp, err := reloadRegistryActor(sm).ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, resp.Processes, 1)
	got := resp.Processes[0]
	assert.Equal(t, "proc-legacy", got.ProcessID)
	assert.Equal(t, int64(0), got.TotalMilliCPU)
	assert.Equal(t, int64(0), got.AllocatableMilliCPU)
	assert.Equal(t, uint64(0), got.TotalMemoryBytes)
	assert.Equal(t, uint64(0), got.AllocatableMemoryBytes)
	assert.Empty(t, got.Attributes)
}

func sampleDeviceGroups() []wontonsched.NodeDeviceGroup {
	return []wontonsched.NodeDeviceGroup{
		{
			Vendor:     "nvidia",
			Type:       "gpu",
			Model:      "NVIDIA GeForce RTX 4090",
			Attributes: map[string]string{"memory": "25757220864", "is_mig": "false"},
			Instances:  []wontonsched.DeviceInstance{{ID: "GPU-11111111", Healthy: true}},
		},
		{
			Vendor:     "nvidia",
			Type:       "gpu",
			Model:      "NVIDIA A100-SXM4-80GB",
			Attributes: map[string]string{"memory": "10737418240", "is_mig": "true"},
			Instances: []wontonsched.DeviceInstance{
				{ID: "MIG-aaaaaaaa", Healthy: true},
				{ID: "MIG-bbbbbbbb", Healthy: false, HealthDesc: "Unknown Error"},
			},
		},
	}
}

func TestRegisterProcessPersistsDeviceGroups(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	actor, sm := newTestActor(t, time.Now, &fakeProber{}, &fakeDeadNotifier{}, nil)

	req := &registry.RegisterProcessReq{
		ProcessID: "proc-devices",
		AppID:     "app-devices",
		Devices:   sampleDeviceGroups(),
	}
	_, err := actor.RegisterProcess(ctx, req)
	require.NoError(t, err)

	resp, err := reloadRegistryActor(sm).ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, resp.Processes, 1)
	got := resp.Processes[0].Devices
	require.Len(t, got, 2)

	assert.Equal(t, "nvidia", got[0].Vendor)
	assert.Equal(t, "gpu", got[0].Type)
	assert.Equal(t, "NVIDIA GeForce RTX 4090", got[0].Model)
	assert.Equal(t, "25757220864", got[0].Attributes["memory"])
	assert.Equal(t, "false", got[0].Attributes["is_mig"])
	require.Len(t, got[0].Instances, 1)
	assert.Equal(t, "GPU-11111111", got[0].Instances[0].ID)
	assert.True(t, got[0].Instances[0].Healthy)

	assert.Equal(t, "NVIDIA A100-SXM4-80GB", got[1].Model)
	assert.Equal(t, "true", got[1].Attributes["is_mig"])
	require.Len(t, got[1].Instances, 2)
	assert.True(t, got[1].Instances[0].Healthy)
	assert.False(t, got[1].Instances[1].Healthy)
	assert.Equal(t, "Unknown Error", got[1].Instances[1].HealthDesc)

	raw, err := json.Marshal(resp.Processes[0])
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"devices"`)
	assert.Contains(t, string(raw), `"healthy":false`)
	assert.Contains(t, string(raw), `"health_desc":"Unknown Error"`)
}

func TestRegisterProcessOmitsDevicesWhenAbsent(t *testing.T) {
	t.Parallel()
	raw, err := json.Marshal(registry.ProcessRecord{ProcessID: "p", AppID: "a"})
	require.NoError(t, err)
	assert.NotContains(t, string(raw), `"devices"`)
}

func TestRegisterProcessIsolatesDeviceGroups(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sm := newAliasingStateManager()
	actor := newAliasingRegistryActor(sm)

	req := &registry.RegisterProcessReq{
		ProcessID: "proc-devices-alias",
		AppID:     "app-devices-alias",
		Devices:   sampleDeviceGroups(),
	}
	_, err := actor.RegisterProcess(ctx, req)
	require.NoError(t, err)

	req.Devices[0].Attributes["memory"] = "mutated-after-register"
	req.Devices[0].Instances[0].ID = "GPU-mutated"
	req.Devices[1].Instances[1].HealthDesc = "mutated"
	req.Devices[1].Instances = append(req.Devices[1].Instances, wontonsched.DeviceInstance{ID: "MIG-appended", Healthy: true})
	req.Devices[0].Vendor = "mutated"

	resp, err := newAliasingRegistryActor(sm).ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, resp.Processes, 1)
	got := resp.Processes[0].Devices
	require.Len(t, got, 2)
	assert.Equal(t, "nvidia", got[0].Vendor, "registry must clone devices on write")
	assert.Equal(t, "25757220864", got[0].Attributes["memory"], "registry must deep-clone device attribute maps on write")
	assert.Equal(t, "GPU-11111111", got[0].Instances[0].ID, "registry must deep-clone device instances on write")
	assert.Equal(t, "Unknown Error", got[1].Instances[1].HealthDesc)
	require.Len(t, got[1].Instances, 2)

	got[0].Attributes["memory"] = "mutated-snapshot"
	got[0].Instances[0].Healthy = false
	resp, err = newAliasingRegistryActor(sm).ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	got = resp.Processes[0].Devices
	assert.Equal(t, "25757220864", got[0].Attributes["memory"], "registry must clone devices on read")
	assert.True(t, got[0].Instances[0].Healthy, "registry must clone device instances on read")

	// The update path must isolate just like the create path.
	req.Devices = sampleDeviceGroups()
	req.Devices[0].Model = "NVIDIA L4"
	_, err = actor.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID: "proc-devices-alias",
		AppID:     "app-devices-alias",
		Devices:   req.Devices,
	})
	require.NoError(t, err)
	req.Devices[0].Model = "mutated-after-update"

	resp, err = newAliasingRegistryActor(sm).ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, resp.Processes, 1)
	require.Len(t, resp.Processes[0].Devices, 2)
	assert.Equal(t, "NVIDIA L4", resp.Processes[0].Devices[0].Model)
}

func TestRegistryReadsLegacyRecordWithoutDevices(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, sm := newTestActor(t, time.Now, &fakeProber{}, &fakeDeadNotifier{}, nil)

	legacy := []byte(`{"domain":{"processes":{"proc-legacy-gpu":{"process_id":"proc-legacy-gpu","app_id":"app-legacy-gpu","max_concurrency":2,"active_slots":0,"arch":"amd64","status":"HEALTHY","registered_at":"2026-01-01T00:00:00Z","last_heartbeat_at":"2026-01-01T00:00:00Z","consecutive_failures":0}}}}`)
	sm.mu.Lock()
	sm.persisted["sofa:actor:envelope"] = legacy
	sm.mu.Unlock()

	resp, err := reloadRegistryActor(sm).ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, resp.Processes, 1)
	assert.Empty(t, resp.Processes[0].Devices)
}

// aliasingStateManager persists state by reference so clone-on-write and clone-on-read
// guarantees are observable; the JSON-backed memoryStateManager would hide aliasing bugs.
type aliasingStateManager struct {
	mu        sync.Mutex
	persisted map[string]reflect.Value
	staged    map[string]reflect.Value
}

func newAliasingStateManager() *aliasingStateManager {
	return &aliasingStateManager{
		persisted: make(map[string]reflect.Value),
		staged:    make(map[string]reflect.Value),
	}
}

func (m *aliasingStateManager) Add(_ context.Context, stateName string, value any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.staged[stateName] = reflect.ValueOf(value)
	return nil
}

func (m *aliasingStateManager) Get(_ context.Context, stateName string, reply any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	value, ok := m.staged[stateName]
	if !ok {
		value, ok = m.persisted[stateName]
	}
	if !ok {
		return fmt.Errorf("state %q not found", stateName)
	}
	target := reflect.ValueOf(reply)
	if target.Kind() != reflect.Pointer || target.IsNil() {
		return fmt.Errorf("reply for state %q must be a non-nil pointer", stateName)
	}
	if target.Elem().Type() != value.Type() {
		return fmt.Errorf("state %q expects %s, got %s", stateName, value.Type(), target.Elem().Type())
	}
	if value.IsZero() {
		return nil
	}
	target.Elem().Set(value)
	return nil
}

func (m *aliasingStateManager) Set(_ context.Context, stateName string, value any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.staged[stateName] = reflect.ValueOf(value)
	return nil
}

func (m *aliasingStateManager) SetWithTTL(ctx context.Context, stateName string, value any, _ time.Duration) error {
	return m.Set(ctx, stateName, value)
}

func (m *aliasingStateManager) Remove(_ context.Context, stateName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.staged, stateName)
	delete(m.persisted, stateName)
	return nil
}

func (m *aliasingStateManager) Contains(_ context.Context, stateName string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.staged[stateName]; ok {
		return true, nil
	}
	_, ok := m.persisted[stateName]
	return ok, nil
}

func (m *aliasingStateManager) Save(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for name, value := range m.staged {
		m.persisted[name] = value
	}
	m.staged = make(map[string]reflect.Value)
	return nil
}

func (m *aliasingStateManager) Flush(_ context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.staged = make(map[string]reflect.Value)
}

var _ actor.StateManagerContext = (*aliasingStateManager)(nil)

func newAliasingRegistryActor(sm *aliasingStateManager) *genregistry.ProcessRegistryActor {
	a := genregistry.NewProcessRegistryActor(genregistry.Options{
		Clock:          time.Now,
		SuspectTimeout: 15 * time.Second,
		ProbeInterval:  3 * time.Second,
		DeadThreshold:  3,
	})
	a.SetID(registry.GlobalActorID)
	a.SetStateManager(sm)
	return a
}

// heartbeatDeviceGroups is a two-card host snapshot used by the device-health heartbeat tests.
func heartbeatDeviceGroups() []wontonsched.NodeDeviceGroup {
	return []wontonsched.NodeDeviceGroup{
		{
			Vendor:     "nvidia",
			Type:       "gpu",
			Model:      "NVIDIA L4",
			Attributes: map[string]string{"memory": "25757220864", "is_mig": "false"},
			Instances:  []wontonsched.DeviceInstance{{ID: "GPU-card-1", Healthy: true}},
		},
		{
			Vendor:     "nvidia",
			Type:       "gpu",
			Model:      "NVIDIA L4",
			Attributes: map[string]string{"memory": "25757220864", "is_mig": "false"},
			Instances:  []wontonsched.DeviceInstance{{ID: "GPU-card-2", Healthy: true}},
		},
	}
}

func TestHeartbeatMergesDeviceHealthInPlace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	actor, sm := newTestActor(t, time.Now, &fakeProber{}, &fakeDeadNotifier{}, nil)

	_, err := actor.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID: "proc-hb-devices",
		AppID:     "app-hb-devices",
		Devices:   heartbeatDeviceGroups(),
	})
	require.NoError(t, err)

	reported := heartbeatDeviceGroups()
	reported[1].Instances[0] = wontonsched.DeviceInstance{
		ID:         "GPU-card-2",
		Healthy:    false,
		HealthDesc: "Unknown Error",
	}
	resp, err := actor.Heartbeat(ctx, &registry.HeartbeatReq{
		ProcessID: "proc-hb-devices",
		Devices:   reported,
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, registry.StatusHealthy, resp.Status)
	assert.False(t, resp.FenceRequired)

	// Mutating the caller's slice after the heartbeat must not touch persisted state.
	reported[0].Instances[0].Healthy = false
	reported[1].Instances[0].HealthDesc = "mutated"
	reported[0].Attributes["memory"] = "mutated"

	list, err := reloadRegistryActor(sm).ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, list.Processes, 1)
	got := list.Processes[0]
	assert.Equal(t, registry.StatusHealthy, got.Status, "device health must never mark a live process DEAD")
	require.Len(t, got.Devices, 2)

	assert.Equal(t, "GPU-card-1", got.Devices[0].Instances[0].ID)
	assert.True(t, got.Devices[0].Instances[0].Healthy, "a card reported healthy must stay healthy")
	assert.Equal(t, "25757220864", got.Devices[0].Attributes["memory"])
	assert.Equal(t, "false", got.Devices[0].Attributes["is_mig"])

	assert.Equal(t, "GPU-card-2", got.Devices[1].Instances[0].ID)
	assert.False(t, got.Devices[1].Instances[0].Healthy, "a card reported unhealthy must flip to false")
	assert.Equal(t, "Unknown Error", got.Devices[1].Instances[0].HealthDesc, "health_desc must come from the heartbeat report")
}

func TestHeartbeatDeviceMergePreservesLease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	actor, sm := newTestActor(t, time.Now, &fakeProber{}, &fakeDeadNotifier{}, nil)

	_, err := actor.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:      "proc-hb-lease",
		AppID:          "app-hb-lease",
		MaxConcurrency: 4,
		Arch:           "linux/amd64",
		Devices:        heartbeatDeviceGroups(),
	})
	require.NoError(t, err)

	claim, err := actor.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "node-lease-1",
		OwnerActorType: "NodeActor",
		OwnerActorID:   "node-1",
		RequiredArch:   "linux/amd64",
	})
	require.NoError(t, err)
	require.True(t, claim.Granted)
	require.Equal(t, "proc-hb-lease", claim.ProcessID)

	reported := heartbeatDeviceGroups()
	for i := range reported {
		reported[i].Instances[0] = wontonsched.DeviceInstance{ID: reported[i].Instances[0].ID, Healthy: false, HealthDesc: "GPU is lost"}
	}
	_, err = actor.Heartbeat(ctx, &registry.HeartbeatReq{ProcessID: "proc-hb-lease", ActiveTasks: 1, Devices: reported})
	require.NoError(t, err)

	list, err := reloadRegistryActor(sm).ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, list.Leases, 1, "an unhealthy GPU must never revoke an active lease")
	assert.Equal(t, "node-lease-1", list.Leases[0].LeaseKey)
	assert.Equal(t, "proc-hb-lease", list.Leases[0].ProcessID)
	require.Len(t, list.Processes, 1)
	assert.Equal(t, registry.StatusHealthy, list.Processes[0].Status)
	assert.Equal(t, 1, list.Processes[0].ActiveSlots)
}

func TestHeartbeatAbsentDevicesLeaveCachedHealth(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	actor, sm := newTestActor(t, time.Now, &fakeProber{}, &fakeDeadNotifier{}, nil)

	_, err := actor.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID: "proc-hb-absent",
		AppID:     "app-hb-absent",
		Devices:   heartbeatDeviceGroups(),
	})
	require.NoError(t, err)

	degraded := heartbeatDeviceGroups()
	degraded[1].Instances[0] = wontonsched.DeviceInstance{ID: "GPU-card-2", Healthy: false, HealthDesc: "Unknown Error"}
	_, err = actor.Heartbeat(ctx, &registry.HeartbeatReq{ProcessID: "proc-hb-absent", Devices: degraded})
	require.NoError(t, err)

	// A heartbeat without devices must not resurrect or clear cached health.
	_, err = actor.Heartbeat(ctx, &registry.HeartbeatReq{ProcessID: "proc-hb-absent"})
	require.NoError(t, err)

	// A heartbeat reporting only card 1 must leave card 2 untouched.
	_, err = actor.Heartbeat(ctx, &registry.HeartbeatReq{ProcessID: "proc-hb-absent", Devices: degraded[:1]})
	require.NoError(t, err)

	list, err := reloadRegistryActor(sm).ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, list.Processes, 1)
	got := list.Processes[0].Devices
	require.Len(t, got, 2, "an absent group must not be dropped from the record")
	assert.True(t, got[0].Instances[0].Healthy)
	assert.False(t, got[1].Instances[0].Healthy)
	assert.Equal(t, "Unknown Error", got[1].Instances[0].HealthDesc)
}

func TestHeartbeatReqDevicesJSONRoundTrip(t *testing.T) {
	t.Parallel()

	req := registry.HeartbeatReq{ProcessID: "proc-json", ActiveTasks: 2, Devices: sampleDeviceGroups()}
	raw, err := json.Marshal(req)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"devices"`)
	assert.Contains(t, string(raw), `"healthy":false`)
	assert.Contains(t, string(raw), `"health_desc":"Unknown Error"`)

	var decoded registry.HeartbeatReq
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Len(t, decoded.Devices, 2)
	assert.Equal(t, "MIG-bbbbbbbb", decoded.Devices[1].Instances[1].ID)
	assert.False(t, decoded.Devices[1].Instances[1].Healthy)

	empty, err := json.Marshal(registry.HeartbeatReq{ProcessID: "proc-json"})
	require.NoError(t, err)
	assert.NotContains(t, string(empty), `"devices"`)
}

// TestHeartbeatIgnoresMismatchedVendorReport pins the identity rule: a heartbeat may only update
// a cached card it actually identifies. A report from another vendor must never overwrite a
// cached NVIDIA card even when it reuses the same instance ID.
func TestHeartbeatIgnoresMismatchedVendorReport(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	actor, sm := newTestActor(t, time.Now, &fakeProber{}, &fakeDeadNotifier{}, nil)

	_, err := actor.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID: "proc-hb-vendor",
		AppID:     "app-hb-vendor",
		Devices:   heartbeatDeviceGroups(),
	})
	require.NoError(t, err)

	foreign := []wontonsched.NodeDeviceGroup{{
		Vendor:     "amd",
		Type:       "gpu",
		Model:      "AMD MI300X",
		Attributes: map[string]string{"memory": "206158430208", "is_mig": "false"},
		Instances:  []wontonsched.DeviceInstance{{ID: "GPU-card-1", Healthy: false, HealthDesc: "amdgpu: lost"}},
	}}
	_, err = actor.Heartbeat(ctx, &registry.HeartbeatReq{ProcessID: "proc-hb-vendor", Devices: foreign})
	require.NoError(t, err)

	list, err := reloadRegistryActor(sm).ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, list.Processes, 1)
	got := list.Processes[0]
	require.Len(t, got.Devices, 2, "an unmatched report must never add or drop groups")
	assert.Equal(t, "nvidia", got.Devices[0].Vendor)
	assert.Equal(t, "nvidia", got.Devices[1].Vendor)
	assert.True(t, got.Devices[0].Instances[0].Healthy, "a foreign-vendor report must not overwrite a card")
	assert.Empty(t, got.Devices[0].Instances[0].HealthDesc)
	assert.True(t, got.Devices[1].Instances[0].Healthy)
}

// TestHeartbeatAppliesChangedProbeMetadataForKnownInstance covers the other half of the identity
// rule: the probe may rename a group while reporting an unhealthy card, and the update must
// still land because the instance ID and vendor match.
func TestHeartbeatAppliesChangedProbeMetadataForKnownInstance(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	actor, sm := newTestActor(t, time.Now, &fakeProber{}, &fakeDeadNotifier{}, nil)

	_, err := actor.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID: "proc-hb-rename",
		AppID:     "app-hb-rename",
		Devices:   heartbeatDeviceGroups(),
	})
	require.NoError(t, err)

	reported := heartbeatDeviceGroups()
	// The driver now reports a different model/memory for the failing card, so the cached
	// identity key no longer matches.
	reported[1].Model = "NVIDIA L4 (degraded)"
	reported[1].Attributes["memory"] = "0"
	reported[1].Instances[0] = wontonsched.DeviceInstance{
		ID:         "GPU-card-2",
		Healthy:    false,
		HealthDesc: "GPU is lost",
	}
	_, err = actor.Heartbeat(ctx, &registry.HeartbeatReq{ProcessID: "proc-hb-rename", Devices: reported})
	require.NoError(t, err)

	list, err := reloadRegistryActor(sm).ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	got := list.Processes[0].Devices
	require.Len(t, got, 2)
	assert.True(t, got[0].Instances[0].Healthy, "card 1 stays healthy")
	assert.False(t, got[1].Instances[0].Healthy, "the known instance must still receive the health update")
	assert.Equal(t, "GPU is lost", got[1].Instances[0].HealthDesc)
	assert.Equal(t, "NVIDIA L4", got[1].Model, "the registry keeps its own registered metadata")
	assert.Equal(t, "25757220864", got[1].Attributes["memory"])
}

// TestHeartbeatTwoCardHealthWithActiveLease is the end-to-end registry guarantee: a live
// two-card heartbeat that flips one card must persist the new health while leaving the other
// card, the active lease and the process status untouched.
func TestHeartbeatTwoCardHealthWithActiveLease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	actor, sm := newTestActor(t, time.Now, &fakeProber{}, &fakeDeadNotifier{}, nil)

	_, err := actor.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:      "proc-hb-e2e",
		AppID:          "app-hb-e2e",
		MaxConcurrency: 4,
		Arch:           "linux/amd64",
		Devices:        heartbeatDeviceGroups(),
	})
	require.NoError(t, err)

	claim, err := actor.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "node-lease-e2e",
		OwnerActorType: "NodeActor",
		OwnerActorID:   "node-e2e",
		RequiredArch:   "linux/amd64",
	})
	require.NoError(t, err)
	require.True(t, claim.Granted)

	// Live heartbeat: card 2 turned unhealthy and the probe renamed its group; card 1 is
	// healthy and still reported.
	reported := heartbeatDeviceGroups()
	reported[1].Model = "NVIDIA L4"
	reported[1].Attributes["memory"] = "0"
	reported[1].Instances[0] = wontonsched.DeviceInstance{
		ID:         "GPU-card-2",
		Healthy:    false,
		HealthDesc: "Unknown Error",
	}
	_, err = actor.Heartbeat(ctx, &registry.HeartbeatReq{
		ProcessID:   "proc-hb-e2e",
		ActiveTasks: 2,
		Devices:     reported,
	})
	require.NoError(t, err)

	list, err := reloadRegistryActor(sm).ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, list.Processes, 1)
	proc := list.Processes[0]
	assert.Equal(t, registry.StatusHealthy, proc.Status, "device health never marks a live process DEAD")
	require.Len(t, proc.Devices, 2)
	assert.True(t, proc.Devices[0].Instances[0].Healthy, "card 1 stays healthy")
	assert.Equal(t, "GPU-card-1", proc.Devices[0].Instances[0].ID)
	assert.False(t, proc.Devices[1].Instances[0].Healthy, "card 2 flips to unhealthy")
	assert.Equal(t, "Unknown Error", proc.Devices[1].Instances[0].HealthDesc)
	assert.Equal(t, 1, proc.ActiveSlots, "the heartbeat must not disturb the claimed slot")

	require.Len(t, list.Leases, 1, "an active lease must survive the device-health heartbeat")
	assert.Equal(t, "node-lease-e2e", list.Leases[0].LeaseKey)
	assert.Equal(t, "proc-hb-e2e", list.Leases[0].ProcessID)
}

// Slice 061: the host-sandbox capability must round-trip through actor state so it survives
// failover, and a refresh must overwrite it with the worker's current options.
func TestRegisterProcessPersistsHostSandboxCapability(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	actor, sm := newTestActor(t, time.Now, &fakeProber{}, &fakeDeadNotifier{}, nil)

	_, err := actor.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:        "proc-host-capable",
		AppID:            "app-host-capable",
		MaxConcurrency:   4,
		Arch:             "darwin/arm64",
		AllowHostSandbox: true,
	})
	require.NoError(t, err)

	list, err := reloadRegistryActor(sm).ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, list.Processes, 1)
	assert.True(t, list.Processes[0].AllowHostSandbox, "registration must persist the capability advertisement")

	// A worker restarted without the flag must lose the capability on refresh.
	_, err = actor.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:        "proc-host-capable",
		AppID:            "app-host-capable",
		MaxConcurrency:   4,
		Arch:             "darwin/arm64",
		AllowHostSandbox: false,
	})
	require.NoError(t, err)

	list, err = reloadRegistryActor(sm).ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, list.Processes, 1)
	assert.False(t, list.Processes[0].AllowHostSandbox, "the latest registration is authoritative")
}

// Slice 061: a RequireHostSandbox claim must never fall back to a container-only worker,
// even when that worker is the least loaded (or the only) candidate.
func TestClaimSlotRequireHostSandboxSelectsOnlyCapableWorker(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	a, _ := newTestActor(t, func() time.Time { return now }, &fakeProber{}, &fakeDeadNotifier{}, nil)

	// Load the host-capable worker while it is the only registered worker, so the load is
	// deterministic; the container-only worker is registered afterwards and is unambiguously
	// less loaded (0/10 versus 5/10) while the capable worker still has a free slot.
	_, err := a.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:        "host-capable",
		AppID:            "app-host-capable",
		MaxConcurrency:   10,
		Arch:             "linux/amd64",
		AllowHostSandbox: true,
	})
	require.NoError(t, err)
	for i := range 5 {
		resp, cerr := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
			LeaseKey:       fmt.Sprintf("load-capable-%d", i),
			OwnerActorType: "NodeActor",
			OwnerActorID:   fmt.Sprintf("filler-%d", i),
			RequiredArch:   "linux/amd64",
		})
		require.NoError(t, cerr)
		require.True(t, resp.Granted)
		require.Equal(t, "host-capable", resp.ProcessID)
	}
	_, err = a.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:        "container-only",
		AppID:            "app-container-only",
		MaxConcurrency:   10,
		Arch:             "linux/amd64",
		AllowHostSandbox: false,
	})
	require.NoError(t, err)

	// A host claim must skip the idle container-only worker.
	hostClaim, err := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:           "run/run-1/node/worker.dev/epoch/1",
		OwnerActorType:     "NodeActor",
		OwnerActorID:       "run-1:worker.dev",
		RequiredArch:       "",
		RequireHostSandbox: true,
	})
	require.NoError(t, err)
	require.True(t, hostClaim.Granted)
	assert.Equal(t, "host-capable", hostClaim.ProcessID, "host claims must never land on a container-only worker")

	// A non-host claim still prefers the least loaded worker, capability irrelevant.
	plainClaim, err := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "run/run-1/node/worker.container/epoch/1",
		OwnerActorType: "NodeActor",
		OwnerActorID:   "run-1:worker.container",
		RequiredArch:   "linux/amd64",
	})
	require.NoError(t, err)
	require.True(t, plainClaim.Granted)
	assert.Equal(t, "container-only", plainClaim.ProcessID, "non-host claims keep the pre-slice least-loaded behaviour")
}

func TestClaimSlotRequireHostSandboxDeniedWithoutCapableWorker(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a, _ := newTestActor(t, time.Now, &fakeProber{}, &fakeDeadNotifier{}, nil)

	_, err := a.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:      "container-only-1",
		AppID:          "app-1",
		MaxConcurrency: 8,
		Arch:           "linux/amd64",
	})
	require.NoError(t, err)
	_, err = a.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:      "container-only-2",
		AppID:          "app-2",
		MaxConcurrency: 8,
		Arch:           "linux/amd64",
	})
	require.NoError(t, err)

	resp, err := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:           "run/run-2/node/worker.dev/epoch/1",
		OwnerActorType:     "NodeActor",
		OwnerActorID:       "run-2:worker.dev",
		RequireHostSandbox: true,
	})
	require.NoError(t, err)
	assert.False(t, resp.Granted, "no capable worker ⇒ the claim must queue instead of running on a container-only worker")
	assert.Empty(t, resp.LeaseID)
	assert.Empty(t, resp.ProcessID)
	assert.Contains(t, resp.Reason, "host sandbox", "the reason must tell the operator the host capability is missing")

	// Nothing was allocated as a side effect.
	list, err := a.ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, list.Leases, 0, "a denied claim must not create a lease")
	for _, proc := range list.Processes {
		assert.Equal(t, 0, proc.ActiveSlots, "a denied claim must not consume a slot")
	}
}

// TestClaimSlotRequireHostSandboxRejectsIdempotentLeaseOnWithdrawnCapability pins QC-001: the
// idempotent LeaseKey reuse path must apply the SAME host-capability predicate as fresh
// allocation. A lease granted to a capable worker must be returned unchanged while the worker
// still advertises the capability, but once the capability is withdrawn a RequireHostSandbox
// claim for that same LeaseKey must fail closed instead of handing the lease back.
func TestClaimSlotRequireHostSandboxRejectsIdempotentLeaseOnWithdrawnCapability(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a, _ := newTestActor(t, time.Now, &fakeProber{}, &fakeDeadNotifier{}, nil)

	const processID = "w1"
	register := func(allowHost bool) {
		t.Helper()
		_, err := a.RegisterProcess(ctx, &registry.RegisterProcessReq{
			ProcessID:        processID,
			AppID:            "app-w1",
			MaxConcurrency:   8,
			Arch:             "linux/amd64",
			AllowHostSandbox: allowHost,
		})
		require.NoError(t, err)
	}

	const leaseKey = "run-1/worker.dev/e1"
	hostClaim := func() (*registry.ClaimSlotResp, error) {
		return a.ClaimSlot(ctx, &registry.ClaimSlotReq{
			LeaseKey:           leaseKey,
			OwnerActorType:     "NodeActor",
			OwnerActorID:       "run-1:worker.dev",
			RequireHostSandbox: true,
		})
	}

	register(true)

	first, err := hostClaim()
	require.NoError(t, err)
	require.True(t, first.Granted)
	require.Equal(t, processID, first.ProcessID)

	// Idempotency for a still-capable worker must be byte-identical: same lease, still granted.
	repeat, err := hostClaim()
	require.NoError(t, err)
	require.True(t, repeat.Granted, "a still-capable worker must stay idempotently granted")
	assert.Equal(t, first.LeaseID, repeat.LeaseID)
	assert.Equal(t, processID, repeat.ProcessID)

	// Withdraw the capability through a re-registration of the SAME process (same ProcessID).
	register(false)

	denied, err := hostClaim()
	require.NoError(t, err)
	require.False(t, denied.Granted, "a host claim must never reuse a lease held by a non-capable worker")
	assert.Equal(t, "no healthy worker allows host sandbox execution (requires --allow-host-sandbox)", denied.Reason)
	assert.Empty(t, denied.LeaseID)

	// The lease must NOT be stolen or deleted: the worker may still be executing the task, so
	// releasing it here would risk double execution. A non-host claim on the same key therefore
	// still resolves to the original lease.
	plain, err := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       leaseKey,
		OwnerActorType: "NodeActor",
		OwnerActorID:   "run-1:worker.dev",
	})
	require.NoError(t, err)
	require.True(t, plain.Granted, "a fail-closed host denial must leave the existing lease intact")
	assert.Equal(t, first.LeaseID, plain.LeaseID, "the original lease must survive the denial")
	assert.Equal(t, processID, plain.ProcessID)

	list, err := a.ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, list.Leases, 1, "a denied reuse must not create a second lease")
}

// fakeRelayPublisher is a table-free relay.Publisher stub that records outbox envelopes.
type fakeRelayPublisher struct {
	mu     sync.Mutex
	fail   bool
	outbox []protocol.OutboxEnvelope
	wakes  []protocol.WakeEnvelope
}

func (p *fakeRelayPublisher) PublishOutbox(_ context.Context, env protocol.OutboxEnvelope) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail {
		return errors.New("relay: target unavailable")
	}
	p.outbox = append(p.outbox, env)
	return nil
}

func (p *fakeRelayPublisher) PublishWake(_ context.Context, wake protocol.WakeEnvelope) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.wakes = append(p.wakes, wake)
	return nil
}

func (p *fakeRelayPublisher) setFail(fail bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fail = fail
}

func (p *fakeRelayPublisher) Envelopes() []protocol.OutboxEnvelope {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]protocol.OutboxEnvelope, len(p.outbox))
	copy(out, p.outbox)
	return out
}

// readPersistedPendingDeadAcks decodes the durability-critical outbox straight from the state store.
func readPersistedPendingDeadAcks(t *testing.T, sm *memoryStateManager) []registry.PendingDeadNotice {
	t.Helper()
	sm.mu.Lock()
	raw, ok := sm.persisted["sofa:actor:envelope"]
	sm.mu.Unlock()
	if !ok {
		return nil
	}
	var doc struct {
		Domain struct {
			PendingDeadAcks []registry.PendingDeadNotice `json:"pending_dead_acks,omitempty"`
		} `json:"domain"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))
	return doc.Domain.PendingDeadAcks
}

func newRelayRegistryActor(
	t *testing.T,
	clock func() time.Time,
	opts genregistry.Options,
	sm *memoryStateManager,
) *genregistry.ProcessRegistryActor {
	t.Helper()
	opts.Clock = clock
	if opts.SuspectTimeout == 0 {
		opts.SuspectTimeout = 15 * time.Second
	}
	if opts.ProbeInterval == 0 {
		opts.ProbeInterval = 3 * time.Second
	}
	if opts.DeadThreshold == 0 {
		opts.DeadThreshold = 3
	}
	a := genregistry.NewProcessRegistryActor(opts)
	a.SetID(registry.GlobalActorID)
	a.SetStateManager(sm)
	return a
}

func TestProcessRegistryActor_DeadWorkerOutboxSurvivesRestartAndSettlesViaAckOutbox(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		defer clockMu.Unlock()
		now = now.Add(d)
	}

	publisher := &fakeRelayPublisher{fail: true}
	prober := &fakeProber{}
	notifier := &fakeDeadNotifier{}
	sm := newMemoryStateManager()
	opts := genregistry.Options{
		Prober:         prober,
		DeadNotifier:   notifier,
		DeadThreshold:  1,
		RelayPublisher: publisher,
	}
	a := newRelayRegistryActor(t, clock, opts, sm)

	_, err := a.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:      "p1",
		AppID:          "sofa-worker-p1",
		MaxConcurrency: 4,
		Arch:           "linux/amd64",
	})
	require.NoError(t, err)

	l1, err := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "run-1/worker.step1/e1",
		OwnerActorType: "NodeActor",
		OwnerActorID:   "run-1__step1",
	})
	require.NoError(t, err)
	require.True(t, l1.Granted)
	require.Equal(t, "p1", l1.ProcessID)

	l2, err := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "run-1/merge.int/e1",
		OwnerActorType: "MergeActor",
		OwnerActorID:   "merge-hash-1",
	})
	require.NoError(t, err)
	require.True(t, l2.Granted)
	require.Equal(t, "p1", l2.ProcessID)

	prober.setErr("p1", errors.New("connection refused"))
	advance(16 * time.Second)
	a.ReminderCall(registry.DefaultReminderName, nil, "3s", "3s")

	require.Eventually(t, func() bool {
		return len(readPersistedPendingDeadAcks(t, sm)) == 2
	}, 2*time.Second, 10*time.Millisecond, "DEAD must atomically persist both lease notices")
	assert.Empty(t, notifier.Calls(), "relay mode must not use the legacy fire-and-forget notifier")

	releaseNotice := registry.WorkerDeadNotification{ProcessID: "p1", LeaseID: l1.LeaseID}
	assert.Equal(t,
		"dead|NodeActor|run-1__step1|p1|"+l1.LeaseID,
		registry.PendingDeadMessageID("NodeActor", "run-1__step1", releaseNotice),
	)

	// The first delivery target was unavailable: rebuild the actor on the SAME StateManager and
	// prove the notices are re-published from persisted state, not from memory.
	publisher.setFail(false)
	rebuilt := newRelayRegistryActor(t, clock, opts, sm)

	seen := map[string]registry.WorkerDeadNotification{}
	require.Eventually(t, func() bool {
		rebuilt.ReminderCall(registry.DefaultReminderName, nil, "3s", "3s")
		for _, env := range publisher.Envelopes() {
			var notice registry.WorkerDeadNotification
			if err := json.Unmarshal(env.Payload, &notice); err != nil {
				continue
			}
			seen[env.MessageID] = notice
			_, ackErr := rebuilt.AckOutbox(ctx, &protocol.AckOutboxReq{
				MessageID: env.MessageID,
				Verdict:   protocol.AckAccepted,
			})
			require.NoError(t, ackErr)
		}
		return len(readPersistedPendingDeadAcks(t, sm)) == 0
	}, 3*time.Second, 20*time.Millisecond, "every persisted notice must be republished and settled")

	require.Len(t, seen, 2)
	assert.Equal(t, l1.LeaseID, seen[fmt.Sprintf("dead|NodeActor|run-1__step1|p1|%s", l1.LeaseID)].LeaseID)
	assert.Equal(t, l2.LeaseID, seen[fmt.Sprintf("dead|MergeActor|merge-hash-1|p1|%s", l2.LeaseID)].LeaseID)

	ack, err := rebuilt.AckOutbox(ctx, &protocol.AckOutboxReq{
		MessageID: "dead|NodeActor|run-1__step1|p1|missing",
		Verdict:   protocol.AckAccepted,
	})
	require.NoError(t, err)
	assert.False(t, ack.Cleared)
	assert.True(t, ack.Empty)
}

func TestProcessRegistryActor_ProbeNoncePreventsDoubleFailureOnOverlappingOrRetriedReport(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		defer clockMu.Unlock()
		now = now.Add(d)
	}

	var captureMu sync.Mutex
	var captured []registry.ProbeTargetSnapshot
	dispatcher := func(targets []registry.ProbeTargetSnapshot) {
		captureMu.Lock()
		defer captureMu.Unlock()
		captured = append(captured, targets...)
	}
	capturedLen := func() int {
		captureMu.Lock()
		defer captureMu.Unlock()
		return len(captured)
	}

	sm := newMemoryStateManager()
	a := newRelayRegistryActor(t, clock, genregistry.Options{
		Prober:          &fakeProber{},
		DeadNotifier:    &fakeDeadNotifier{},
		DeadThreshold:   2,
		ProbeDispatcher: dispatcher,
	}, sm)

	_, err := a.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:      "p1",
		AppID:          "sofa-worker-p1",
		MaxConcurrency: 4,
	})
	require.NoError(t, err)

	advance(16 * time.Second)
	a.ReminderCall(registry.DefaultReminderName, nil, "3s", "3s")
	require.Equal(t, 1, capturedLen(), "first sweep must dispatch the SUSPECT worker")
	captureMu.Lock()
	target := captured[0]
	captureMu.Unlock()
	assert.Equal(t, uint64(1), target.ProbeNonce)

	// A second sweep inside probeInFlightGrace MUST NOT dispatch the same in-flight worker.
	a.ReminderCall(registry.DefaultReminderName, nil, "3s", "3s")
	assert.Equal(t, 1, capturedLen(), "an in-flight probe must not be re-dispatched")

	item := registry.ProbeResultItem{
		ProcessID:           target.ProcessID,
		ProbeNonce:          target.ProbeNonce,
		SnapshotHeartbeated: target.SnapshotHeartbeated,
		Healthy:             false,
		ErrorMessage:        "connection refused",
	}
	first, err := a.ReportProbeResults(ctx, &registry.ReportProbeResultsReq{Results: []registry.ProbeResultItem{item}})
	require.NoError(t, err)
	assert.Equal(t, 0, first.DeadProcesses)

	// Retransmitted identical report: the consumed nonce/in-flight marker must fence it.
	second, err := a.ReportProbeResults(ctx, &registry.ReportProbeResultsReq{Results: []registry.ProbeResultItem{item}})
	require.NoError(t, err)
	assert.Equal(t, 0, second.DeadProcesses, "a retried report must never double-count a failure")

	list, err := a.ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, list.Processes, 1)
	assert.Equal(t, registry.StatusSuspect, list.Processes[0].Status)
	assert.Equal(t, 1, list.Processes[0].ConsecutiveFailures, "exactly one failure is counted")
}

func TestProcessRegistryActor_AsyncProbeDispatcherDoesNotBlockAllocateSlotAndHonorsFreshHeartbeat(t *testing.T) {
	ctx := context.Background()

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		defer clockMu.Unlock()
		now = now.Add(d)
	}

	captured := make(chan []registry.ProbeTargetSnapshot, 1)
	blocked := make(chan struct{})
	var releaseBlocked sync.Once
	releaseProbe := func() { releaseBlocked.Do(func() { close(blocked) }) }
	t.Cleanup(releaseProbe)
	dispatcher := func(targets []registry.ProbeTargetSnapshot) {
		captured <- targets
		<-blocked
	}

	sm := newMemoryStateManager()
	a := newRelayRegistryActor(t, clock, genregistry.Options{
		Prober:          &fakeProber{},
		DeadNotifier:    &fakeDeadNotifier{},
		DeadThreshold:   3,
		ProbeDispatcher: dispatcher,
	}, sm)

	_, err := a.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:      "p1",
		AppID:          "sofa-worker-p1",
		MaxConcurrency: 4,
	})
	require.NoError(t, err)

	advance(16 * time.Second)
	reminderDone := make(chan struct{})
	go func() {
		a.ReminderCall(registry.DefaultReminderName, nil, "3s", "3s")
		close(reminderDone)
	}()

	var targets []registry.ProbeTargetSnapshot
	select {
	case targets = <-captured:
	case <-time.After(2 * time.Second):
		t.Fatal("dispatcher was never invoked")
	}
	require.Len(t, targets, 1)

	// Register a healthy peer AFTER the sweep so allocation has a valid candidate.
	registerDone := make(chan error, 1)
	go func() {
		_, regErr := a.RegisterProcess(ctx, &registry.RegisterProcessReq{
			ProcessID:      "p2",
			AppID:          "sofa-worker-p2",
			MaxConcurrency: 4,
		})
		registerDone <- regErr
	}()
	select {
	case err = <-registerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("RegisterProcess blocked while the network probe was in flight")
	}
	require.NoError(t, err)

	// While the network probe is still in flight, slot allocation must not wait on it.
	select {
	case <-reminderDone:
		t.Fatal("ReminderCall returned before the probe was released")
	default:
	}
	type claimResult struct {
		claim *registry.ClaimSlotResp
		err   error
	}
	claimDone := make(chan claimResult, 1)
	go func() {
		claim, claimErr := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
			LeaseKey:       "run-2/worker.fast/e1",
			OwnerActorType: "NodeActor",
			OwnerActorID:   "run-2__fast",
		})
		claimDone <- claimResult{claim: claim, err: claimErr}
	}()
	var result claimResult
	select {
	case result = <-claimDone:
	case <-time.After(5 * time.Second):
		t.Fatal("ClaimSlot blocked while the network probe was in flight")
	}
	claim, err := result.claim, result.err
	require.NoError(t, err)
	require.True(t, claim.Granted)
	assert.Equal(t, "p2", claim.ProcessID)
	select {
	case <-reminderDone:
		t.Fatal("ClaimSlot waited for the in-flight probe instead of completing while it was held")
	default:
	}

	// A fresh heartbeat during the probe invalidates it.
	hb, err := a.Heartbeat(ctx, &registry.HeartbeatReq{ProcessID: "p1"})
	require.NoError(t, err)
	assert.Equal(t, registry.StatusHealthy, hb.Status)

	late, err := a.ReportProbeResults(ctx, &registry.ReportProbeResultsReq{
		Results: []registry.ProbeResultItem{{
			ProcessID:           "p1",
			ProbeNonce:          targets[0].ProbeNonce,
			SnapshotHeartbeated: targets[0].SnapshotHeartbeated,
			Healthy:             false,
			ErrorMessage:        "late ping timeout",
		}},
	})
	require.NoError(t, err)
	assert.Equal(t, 0, late.DeadProcesses, "a stale failing report must be fenced by the fresh heartbeat")

	releaseProbe()
	select {
	case <-reminderDone:
	case <-time.After(2 * time.Second):
		t.Fatal("ReminderCall did not return after the dispatcher was released")
	}

	list, err := a.ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	byID := map[string]registry.ProcessRecord{}
	for _, p := range list.Processes {
		byID[p.ProcessID] = p
	}
	assert.Equal(t, registry.StatusHealthy, byID["p1"].Status)
	assert.Equal(t, 0, byID["p1"].ConsecutiveFailures)
	assert.NotEqual(t, uint64(0), byID["p1"].ProbeNonce)
}

// deadOutboxFixture is one actor whose single-lease worker was just declared DEAD, leaving exactly one
// durable PendingDeadAcks item behind because the relay publisher is failing.
type deadOutboxFixture struct {
	actor     *genregistry.ProcessRegistryActor
	state     *memoryStateManager
	publisher *fakeRelayPublisher
	messageID string
}

func seedRegistryDeadOutbox(t *testing.T) deadOutboxFixture {
	t.Helper()
	ctx := context.Background()

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	publisher := &fakeRelayPublisher{fail: true}
	prober := &fakeProber{}
	sm := newMemoryStateManager()
	a := newRelayRegistryActor(t, clock, genregistry.Options{
		Prober:         prober,
		DeadThreshold:  1,
		RelayPublisher: publisher,
	}, sm)

	_, err := a.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:      "p1",
		AppID:          "sofa-worker-p1",
		MaxConcurrency: 1,
		Arch:           "linux/amd64",
	})
	require.NoError(t, err)

	lease, err := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "run-1/worker.step1/e1",
		OwnerActorType: "NodeActor",
		OwnerActorID:   "run-1__step1",
	})
	require.NoError(t, err)
	require.True(t, lease.Granted)

	prober.setErr("p1", errors.New("connection refused"))
	clockMu.Lock()
	now = now.Add(16 * time.Second)
	clockMu.Unlock()
	a.ReminderCall(registry.DefaultReminderName, nil, "3s", "3s")

	require.Eventually(t, func() bool {
		return len(readPersistedPendingDeadAcks(t, sm)) == 1
	}, 2*time.Second, 10*time.Millisecond, "the DEAD transition must persist exactly one durable notice")

	persisted := readPersistedPendingDeadAcks(t, sm)
	require.Equal(t, registry.PendingDeadMessageID("NodeActor", "run-1__step1", persisted[0].Notice), persisted[0].MessageID)
	assert.Empty(t, publisher.Envelopes(), "a failing relay publisher must not surface a delivery")

	return deadOutboxFixture{actor: a, state: sm, publisher: publisher, messageID: persisted[0].MessageID}
}

// TestProcessRegistryActor_AckOutboxSettlesEveryVerdict pins the actor-level persistence semantics of
// every ACK verdict on BoundaryRegistryToOwner: settled verdicts delete the durable item, while a
// retryable verdict must leave it in place for the next ReminderCall sweep.
func TestProcessRegistryActor_AckOutboxSettlesEveryVerdict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cases := []struct {
		name        string
		verdict     protocol.AckVerdict
		wantCleared bool
		wantEmpty   bool
	}{
		{"accepted clears the notice", protocol.AckAccepted, true, true},
		{"duplicate no-op clears the notice", protocol.AckDuplicateNoOp, true, true},
		{"stale or deleted clears the notice", protocol.AckStaleOrDeleted, true, true},
		{"retryable retains the notice", protocol.AckRetryableError, false, false},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fixture := seedRegistryDeadOutbox(t)

			resp, err := fixture.actor.AckOutbox(ctx, &protocol.AckOutboxReq{
				MessageID: fixture.messageID,
				Verdict:   tc.verdict,
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantCleared, resp.Cleared, "Cleared for verdict %s", tc.verdict)
			assert.Equal(t, tc.wantEmpty, resp.Empty, "Empty for verdict %s", tc.verdict)

			// The ack settles the durable outbox row; the retired notice ledger is
			// reconciled on the next sweep, which is the only clock of this actor.
			fixture.actor.ReminderCall(registry.DefaultReminderName, nil, "3s", "3s")
			persisted := readPersistedPendingDeadAcks(t, fixture.state)
			if tc.wantCleared {
				assert.Empty(t, persisted, "verdict %s must delete the durable notice", tc.verdict)
			} else {
				require.Len(t, persisted, 1, "verdict %s must retain the durable notice", tc.verdict)
				assert.Equal(t, fixture.messageID, persisted[0].MessageID)
			}
		})
	}
}

// TestProcessRegistryActor_AckOutboxRetryableThenAcceptedSettles proves a retryable verdict is a true
// no-op that still republishes on the next sweep, and that the later settled verdict clears the item.
func TestProcessRegistryActor_AckOutboxRetryableThenAcceptedSettles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	fixture := seedRegistryDeadOutbox(t)

	retryable, err := fixture.actor.AckOutbox(ctx, &protocol.AckOutboxReq{
		MessageID: fixture.messageID,
		Verdict:   protocol.AckRetryableError,
	})
	require.NoError(t, err)
	assert.False(t, retryable.Cleared)
	assert.False(t, retryable.Empty)
	require.Len(t, readPersistedPendingDeadAcks(t, fixture.state), 1)

	// The retained item must be retried by the periodic liveness Reminder once the target recovers.
	fixture.publisher.setFail(false)
	fixture.actor.ReminderCall(registry.DefaultReminderName, nil, "3s", "3s")
	require.Eventually(t, func() bool {
		for _, env := range fixture.publisher.Envelopes() {
			if env.MessageID == fixture.messageID {
				return true
			}
		}
		return false
	}, 2*time.Second, 10*time.Millisecond, "a retained notice must be republished by the next ReminderCall")

	settled, err := fixture.actor.AckOutbox(ctx, &protocol.AckOutboxReq{
		MessageID: fixture.messageID,
		Verdict:   protocol.AckAccepted,
	})
	require.NoError(t, err)
	assert.True(t, settled.Cleared)
	assert.True(t, settled.Empty)
	// A settled row is retired from the durable notice ledger by the next sweep.
	fixture.actor.ReminderCall(registry.DefaultReminderName, nil, "3s", "3s")
	assert.Empty(t, readPersistedPendingDeadAcks(t, fixture.state))
}

// TestProcessRegistryActor_MemHarnessDeadNoticeLoopback proves the actor works on
// the shared in-memory harness without a Dapr client: the durable notice is
// persisted in the envelope, the transformed payload reaches the loopback, and a
// restart replays nothing twice.
func TestProcessRegistryActor_MemHarnessDeadNoticeLoopback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	h := actorrt.NewMemHarness()
	clock := newFakeClock()
	notifier := &fakeDeadNotifier{}
	prober := &fakeProber{}
	a := genregistry.NewProcessRegistryActor(genregistry.Options{
		Prober:         prober,
		DeadNotifier:   notifier,
		Clock:          clock.Now,
		Now:            clock.Now,
		DeadThreshold:  1,
		SuspectTimeout: 15 * time.Second,
		ProbeInterval:  3 * time.Second,
	})
	a.SetID(registry.GlobalActorID)
	a.SetStateManager(h.StateManager())

	_, err := a.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:      "p-harness",
		AppID:          "sofa-worker-harness",
		MaxConcurrency: 1,
	})
	require.NoError(t, err)
	lease, err := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "run-h/worker/e1",
		OwnerActorType: "NodeActor",
		OwnerActorID:   "run-h__worker",
	})
	require.NoError(t, err)
	require.True(t, lease.Granted)

	prober.setErr("p-harness", errors.New("connection refused"))
	clock.Advance(16 * time.Second)
	a.ReminderCall(registry.DefaultReminderName, nil, "3s", "3s")

	calls := notifier.Calls()
	require.Len(t, calls, 1, "the in-process loopback must deliver exactly one OnWorkerDead notice")
	assert.Equal(t, "NodeActor", calls[0].OwnerActorType)
	assert.Equal(t, "run-h__worker", calls[0].OwnerActorID)
	assert.Equal(t, "p-harness", calls[0].Notice.ProcessID)
	assert.NotEmpty(t, calls[0].Notice.Reason)
	assert.Equal(t, "run-h/worker/e1", calls[0].Notice.LeaseKey)

	// The envelope must be the single source of truth for the delivery.
	var raw json.RawMessage
	require.NoError(t, h.StateManager().Get(ctx, actorrt.KeyActorEnvelope, &raw))
	require.NotEmpty(t, raw, "the actor must persist under the actorrt envelope key")
	var env struct {
		Domain struct {
			Processes map[string]struct {
				Status string `json:"status"`
			} `json:"processes"`
			PendingDeadAcks []registry.PendingDeadNotice `json:"pending_dead_acks"`
		} `json:"domain"`
	}
	require.NoError(t, json.Unmarshal(raw, &env))
	assert.Equal(t, string(registry.StatusDead), env.Domain.Processes["p-harness"].Status)
	require.Len(t, env.Domain.PendingDeadAcks, 1, "the notice must stay durable for retries")

	// A restart must not re-notify an already settled notice.
	restarted := genregistry.NewProcessRegistryActor(genregistry.Options{
		Prober:        prober,
		DeadNotifier:  notifier,
		Clock:         clock.Now,
		Now:           clock.Now,
		DeadThreshold: 1,
	})
	restarted.SetID(registry.GlobalActorID)
	restarted.SetStateManager(h.StateManager())
	restarted.ReminderCall(registry.DefaultReminderName, nil, "3s", "3s")
	assert.Len(t, notifier.Calls(), 1, "a restarted instance must not duplicate a delivered notice")
}

// TestProcessRegistryActor_InstancesAreIsolated proves two actor instances that
// share one factory own disjoint durable state: a claim on one instance can never
// consume the other instance's capacity.
func TestProcessRegistryActor_InstancesAreIsolated(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	newInstance := func(id string) (*genregistry.ProcessRegistryActor, *memoryStateManager) {
		a := genregistry.NewProcessRegistryActor(genregistry.Options{
			Prober:        &fakeProber{},
			DeadNotifier:  &fakeDeadNotifier{},
			Clock:         time.Now,
			DeadThreshold: 3,
		})
		sm := newMemoryStateManager()
		a.SetID(id)
		a.SetStateManager(sm)
		return a, sm
	}

	first, firstSM := newInstance("global")
	second, _ := newInstance("global-shadow")

	_, err := first.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:      "p-first",
		AppID:          "sofa-worker-first",
		MaxConcurrency: 1,
	})
	require.NoError(t, err)

	empty, err := second.ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	assert.Empty(t, empty.Processes, "a second instance must start from its own empty state")

	granted, err := second.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "run-i/worker/e1",
		OwnerActorType: "NodeActor",
		OwnerActorID:   "run-i__worker",
	})
	require.NoError(t, err)
	assert.False(t, granted.Granted, "an instance with no workers must never grant a slot")

	own, err := first.ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, own.Processes, 1)
	assert.Equal(t, "p-first", own.Processes[0].ProcessID)
	assert.Empty(t, own.Leases, "a foreign instance's claim must not leak into this instance")
	assert.NotEmpty(t, peekEnvelope(t, firstSM))
}

// TestNewProcessRegistryActor_DefersIdentityUntilSetID pins the Dapr factory
// contract: the constructor runs before the runtime knows the instance id, so no
// turn may depend on an id that has not been bound yet.
func TestNewProcessRegistryActor_DefersIdentityUntilSetID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	a := genregistry.NewProcessRegistryActor(genregistry.Options{
		Prober:       &fakeProber{},
		DeadNotifier: &fakeDeadNotifier{},
		Clock:        time.Now,
	})
	assert.Empty(t, a.ID(), "a freshly factory-built actor has no id yet")

	// Binding the state manager before the id must not fail or fabricate one.
	sm := newMemoryStateManager()
	a.SetStateManager(sm)

	a.SetID(registry.GlobalActorID)
	require.Equal(t, registry.GlobalActorID, a.ID())
	require.Equal(t, "ProcessRegistryActor", a.Type())

	_, err := a.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:      "p-late",
		AppID:          "sofa-worker-late",
		MaxConcurrency: 1,
	})
	require.NoError(t, err)
	list, err := a.ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, list.Processes, 1)
}

// TestProcessRegistryActor_NeverOversubscribesCapacity is the Go-side twin of the
// TLA Inv_NoOversubscription predicate: granted leases can never exceed the
// worker's advertised capacity, however the claims are interleaved.
func TestProcessRegistryActor_NeverOversubscribesCapacity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	a, _ := newTestActor(t, time.Now, &fakeProber{}, &fakeDeadNotifier{}, nil)
	_, err := a.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:      "p-cap",
		AppID:          "sofa-worker-cap",
		MaxConcurrency: 2,
		Arch:           "linux/amd64",
	})
	require.NoError(t, err)

	granted := 0
	for i := 0; i < 5; i++ {
		resp, cerr := a.ClaimSlot(ctx, &registry.ClaimSlotReq{
			LeaseKey:       fmt.Sprintf("run-cap/worker/e%d", i),
			OwnerActorType: "NodeActor",
			OwnerActorID:   fmt.Sprintf("run-cap__worker%d", i),
			RequiredArch:   "linux/amd64",
		})
		require.NoError(t, cerr)
		if resp.Granted {
			granted++
		}
	}
	assert.Equal(t, 2, granted, "capacity must cap granted leases no matter how many claims arrive")

	list, err := a.ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, list.Leases, 2)
	assert.Equal(t, 2, list.Processes[0].ActiveSlots)
}

// peekEnvelope reads the raw actorrt envelope straight out of the state store.
func peekEnvelope(t *testing.T, sm *memoryStateManager) []byte {
	t.Helper()
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return sm.persisted[actorrt.KeyActorEnvelope]
}

// recordingEventPublisher records the best-effort worker lifecycle events a turn publishes after
// the lock is released.
type recordingEventPublisher struct {
	mu      sync.Mutex
	events  []registry.WorkerLifecycleEvent
	pubSubs []string
	topics  []string
	err     error
}

func (p *recordingEventPublisher) PublishWorkerEvent(_ context.Context, pubSubName, topic string, event registry.WorkerLifecycleEvent) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	p.events = append(p.events, event)
	p.pubSubs = append(p.pubSubs, pubSubName)
	p.topics = append(p.topics, topic)
	return nil
}

func (p *recordingEventPublisher) snapshot() []registry.WorkerLifecycleEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]registry.WorkerLifecycleEvent, len(p.events))
	copy(out, p.events)
	return out
}

func (p *recordingEventPublisher) byKind(kind string) []registry.WorkerLifecycleEvent {
	out := make([]registry.WorkerLifecycleEvent, 0, 4)
	for _, event := range p.snapshot() {
		if event.Kind == kind {
			out = append(out, event)
		}
	}
	return out
}

func (p *recordingEventPublisher) topicsSeen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.topics...)
}

func (p *recordingEventPublisher) pubSubNamesSeen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.pubSubs...)
}

func (p *recordingEventPublisher) setErr(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.err = err
}

// TestRegistryEventsTaskStartedOncePerGrant pins the task_started contract: one event per NEW grant,
// published after the save, and never for an idempotent replay of the same lease key.
func TestRegistryEventsTaskStartedOncePerGrant(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "w-1",
		MaxConcurrency:         4,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    8000,
		AllocatableMemoryBytes: 16 * testGiB,
		Attributes:             map[string]string{"hostname": "worker-one"},
	})

	req := registry.ClaimSlotReq{
		LeaseKey:       "run-1/node.a/e1",
		OwnerActorType: registry.ActorType,
		OwnerActorID:   "run-1::node.a",
		RunID:          "run-1",
		NodeAddr:       "node.a",
		MilliCPU:       1000,
		MemoryBytes:    testGiB,
		TaskKind:       registry.TaskKindTrapPoll,
	}
	granted := rig.claim(t, req)
	require.True(t, granted.Granted, "%+v", granted)

	started := rig.events.byKind(registry.WorkerEventTaskStarted)
	require.Len(t, started, 1)
	event := started[0]
	assert.Equal(t, "w-1", event.ProcessID)
	assert.Equal(t, "app-w-1", event.AppID)
	assert.Equal(t, "worker-one", event.Hostname, "hostname must come from the worker attributes")
	assert.Equal(t, granted.LeaseID, event.LeaseID)
	assert.Equal(t, "run-1/node.a/e1", event.LeaseKey)
	assert.Equal(t, registry.TaskKindTrapPoll, event.TaskKind)
	assert.Equal(t, "run-1", event.RunID)
	assert.Equal(t, "node.a", event.NodeAddr)
	assert.Equal(t, 1, event.ActiveSlots)
	assert.Equal(t, 4, event.MaxConcurrency)
	assert.NotZero(t, event.Seq)
	assert.NotEmpty(t, event.EventID)
	assert.False(t, event.Tainted)
	require.NotNil(t, event.Taints, "taints must serialize as an empty list, never null")
	assert.Empty(t, event.Taints)

	raw, err := json.Marshal(event)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"taints":[]`)

	assert.Equal(t, []string{registry.DefaultWorkerEventsTopic}, rig.events.topicsSeen())
	assert.Equal(t, []string{daprhost.PubSubComponentName}, rig.events.pubSubNamesSeen())

	replay := rig.claim(t, req)
	require.True(t, replay.Granted, "%+v", replay)
	assert.Equal(t, granted.LeaseID, replay.LeaseID)
	assert.Len(t, rig.events.byKind(registry.WorkerEventTaskStarted), 1,
		"an idempotent replay must never publish a second task_started")
}

// TestRegistryEventsDrainedOnlyOnPositiveTransitions pins the drained suppression matrix for the
// tasks_completed transition.
func TestRegistryEventsDrainedOnlyOnPositiveTransitions(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "w-1",
		MaxConcurrency:         2,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    2000,
		AllocatableMemoryBytes: 2 * testGiB,
	})

	first := rig.claim(t, registry.ClaimSlotReq{LeaseKey: "run-1/node.a/e1", MilliCPU: 1000, MemoryBytes: testGiB})
	require.True(t, first.Granted, "%+v", first)
	second := rig.claim(t, registry.ClaimSlotReq{LeaseKey: "run-1/node.a/e2", MilliCPU: 1000, MemoryBytes: testGiB})
	require.True(t, second.Granted, "%+v", second)

	rig.updateTaints(t, registry.UpdateTaintsReq{
		ProcessID: "w-1",
		Mode:      registry.TaintUpdateModeSet,
		Taints:    []string{"upgrading"},
	})
	assert.Empty(t, rig.events.byKind(registry.WorkerEventDrained),
		"tainting a worker that still runs tasks must not publish drained")

	rig.release(t, first.LeaseID)
	assert.Empty(t, rig.events.byKind(registry.WorkerEventDrained),
		"a 2 -> 1 release must not publish drained")

	rig.release(t, second.LeaseID)
	drained := rig.events.byKind(registry.WorkerEventDrained)
	require.Len(t, drained, 1, "the 1 -> 0 release must publish exactly one drained")
	assert.Equal(t, "tasks_completed", drained[0].Reason)
	assert.Equal(t, "w-1", drained[0].ProcessID)
	assert.True(t, drained[0].Tainted)
	assert.Equal(t, []string{"upgrading"}, drained[0].Taints)
	assert.Zero(t, drained[0].ActiveSlots)
}

// TestRegistryEventsTaintedWhileIdleLifecycle pins the tainted_while_idle and taints_cleared matrix.
func TestRegistryEventsTaintedWhileIdleLifecycle(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "w-1",
		MaxConcurrency:         2,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    2000,
		AllocatableMemoryBytes: 2 * testGiB,
	})

	rig.updateTaints(t, registry.UpdateTaintsReq{
		ProcessID: "w-1",
		Mode:      registry.TaintUpdateModeSet,
		Taints:    []string{"upgrading"},
	})
	drained := rig.events.byKind(registry.WorkerEventDrained)
	require.Len(t, drained, 1)
	assert.Equal(t, "tainted_while_idle", drained[0].Reason)
	assert.True(t, drained[0].Tainted)
	assert.Equal(t, []string{"upgrading"}, drained[0].Taints)

	// An idempotent re-set of the same set is a hard suppression.
	rig.updateTaints(t, registry.UpdateTaintsReq{
		ProcessID: "w-1",
		Mode:      registry.TaintUpdateModeSet,
		Taints:    []string{"upgrading"},
	})
	assert.Len(t, rig.events.snapshot(), 1, "an identical re-set must publish nothing")

	// A genuinely NEW taint on an idle worker is another tainted_while_idle.
	rig.updateTaints(t, registry.UpdateTaintsReq{
		ProcessID: "w-1",
		Mode:      registry.TaintUpdateModeAdd,
		Add:       []string{"maint"},
	})
	drained = rig.events.byKind(registry.WorkerEventDrained)
	require.Len(t, drained, 2)
	assert.Equal(t, "tainted_while_idle", drained[1].Reason)
	assert.Equal(t, []string{"maint", "upgrading"}, drained[1].Taints)

	// Removing one taint is neither drained nor taints_cleared.
	rig.updateTaints(t, registry.UpdateTaintsReq{
		ProcessID: "w-1",
		Mode:      registry.TaintUpdateModeRemove,
		Remove:    []string{"maint"},
	})
	assert.Len(t, rig.events.byKind(registry.WorkerEventDrained), 2, "a partial untaint must not drain")
	assert.Empty(t, rig.events.byKind(registry.WorkerEventTaintsCleared))

	// Clearing the whole set publishes exactly one taints_cleared.
	cleared := rig.updateTaints(t, registry.UpdateTaintsReq{
		ProcessID: "w-1",
		Mode:      registry.TaintUpdateModeSet,
		Taints:    []string{},
	})
	assert.False(t, cleared.Tainted)
	assert.Len(t, rig.events.byKind(registry.WorkerEventDrained), 2, "untainting must never drain")
	clearedEvents := rig.events.byKind(registry.WorkerEventTaintsCleared)
	require.Len(t, clearedEvents, 1)
	assert.Equal(t, []string{"upgrading"}, clearedEvents[0].PreviousTaints)
	assert.NotNil(t, clearedEvents[0].Taints)
	assert.Empty(t, clearedEvents[0].Taints)
	assert.False(t, clearedEvents[0].Tainted)
}

// TestRegistryEventsLivenessChangedTransitions pins every liveness_changed transition and the
// drained suppression on the DEAD purge.
func TestRegistryEventsLivenessChangedTransitions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "w-1",
		MaxConcurrency:         4,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    8000,
		AllocatableMemoryBytes: 16 * testGiB,
	})
	for i := 1; i <= 2; i++ {
		resp := rig.claim(t, registry.ClaimSlotReq{
			LeaseKey:    fmt.Sprintf("run-1/node.a/e%d", i),
			MilliCPU:    1000,
			MemoryBytes: testGiB,
		})
		require.True(t, resp.Granted, "%+v", resp)
	}

	liveness := func() []registry.WorkerLifecycleEvent {
		return rig.events.byKind(registry.WorkerEventLivenessChanged)
	}

	// HEALTHY -> SUSPECT.
	_, err := rig.actor.ReportSuspect(ctx, &registry.ReportSuspectReq{ProcessID: "w-1", Reason: "ping timeout"})
	require.NoError(t, err)
	events := liveness()
	require.Len(t, events, 1)
	assert.Equal(t, string(registry.StatusHealthy), events[0].PrevStatus)
	assert.Equal(t, string(registry.StatusSuspect), events[0].Status)

	// SUSPECT -> HEALTHY via a heartbeat.
	hb, err := rig.actor.Heartbeat(ctx, &registry.HeartbeatReq{ProcessID: "w-1"})
	require.NoError(t, err)
	assert.Equal(t, registry.StatusHealthy, hb.Status)
	assert.True(t, hb.TaintsKnown)
	events = liveness()
	require.Len(t, events, 2)
	assert.Equal(t, string(registry.StatusSuspect), events[1].PrevStatus)
	assert.Equal(t, string(registry.StatusHealthy), events[1].Status)

	// A heartbeat on a HEALTHY worker is not a transition.
	_, err = rig.actor.Heartbeat(ctx, &registry.HeartbeatReq{ProcessID: "w-1"})
	require.NoError(t, err)
	assert.Len(t, liveness(), 2, "a healthy heartbeat must not publish liveness_changed")

	// SUSPECT -> HEALTHY via a same-process registration refresh.
	_, err = rig.actor.ReportSuspect(ctx, &registry.ReportSuspectReq{ProcessID: "w-1"})
	require.NoError(t, err)
	require.Len(t, liveness(), 3)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "w-1",
		MaxConcurrency:         4,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    8000,
		AllocatableMemoryBytes: 16 * testGiB,
	})
	events = liveness()
	require.Len(t, events, 4)
	assert.Equal(t, string(registry.StatusSuspect), events[3].PrevStatus)
	assert.Equal(t, string(registry.StatusHealthy), events[3].Status)

	// SUSPECT -> HEALTHY via a successful probe.
	_, err = rig.actor.ReportSuspect(ctx, &registry.ReportSuspectReq{ProcessID: "w-1"})
	require.NoError(t, err)
	require.Len(t, liveness(), 5)
	rig.actor.ReminderCall(registry.DefaultReminderName, nil, "3s", "3s")
	events = liveness()
	require.Len(t, events, 6, "a successful probe must publish a recovery event")
	assert.Equal(t, string(registry.StatusSuspect), events[5].PrevStatus)
	assert.Equal(t, string(registry.StatusHealthy), events[5].Status)

	// SUSPECT -> DEAD purges both leases and publishes exactly one event, never drained.
	// The default DEAD threshold is three consecutive failures, so the reminder is
	// delivered until the worker is retired.
	_, err = rig.actor.ReportSuspect(ctx, &registry.ReportSuspectReq{ProcessID: "w-1"})
	require.NoError(t, err)
	require.Len(t, liveness(), 7)
	rig.probe.setErr("w-1", errors.New("connection refused"))
	for i := 0; i < 3 && rig.process(t, "w-1").Status != registry.StatusDead; i++ {
		rig.clock.Advance(16 * time.Second)
		rig.actor.ReminderCall(registry.DefaultReminderName, nil, "3s", "3s")
	}

	proc := rig.process(t, "w-1")
	require.Equal(t, registry.StatusDead, proc.Status)
	assert.Zero(t, proc.ActiveSlots)

	events = liveness()
	require.Len(t, events, 8, "the DEAD transition must publish exactly one event")
	death := events[7]
	assert.Equal(t, string(registry.StatusSuspect), death.PrevStatus)
	assert.Equal(t, string(registry.StatusDead), death.Status)
	assert.Equal(t, 2, death.PurgedLeases)
	assert.Empty(t, rig.events.byKind(registry.WorkerEventDrained),
		"a DEAD purge must never publish drained")
}

// TestRegistryHeartbeatEchoesAuthoritativeTaints pins the heartbeat taint snapshot contract that
// slice 147 relies on to keep in-memory taints across a rotated re-registration.
func TestRegistryHeartbeatEchoesAuthoritativeTaints(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rig := newSchedulerRigWith(t, func(opts *genregistry.Options) { opts.DeadThreshold = 1 })
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "w-1",
		MaxConcurrency:         2,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    2000,
		AllocatableMemoryBytes: 2 * testGiB,
		Taints:                 []string{"canary", "gpu"},
	})

	healthy, err := rig.actor.Heartbeat(ctx, &registry.HeartbeatReq{ProcessID: "w-1"})
	require.NoError(t, err)
	assert.Equal(t, registry.StatusHealthy, healthy.Status)
	assert.True(t, healthy.TaintsKnown)
	assert.Equal(t, []string{"canary", "gpu"}, healthy.Taints)

	unknown, err := rig.actor.Heartbeat(ctx, &registry.HeartbeatReq{ProcessID: "ghost"})
	require.NoError(t, err)
	assert.False(t, unknown.TaintsKnown, "an unknown process_id must report TaintsKnown=false")
	assert.Empty(t, unknown.Taints)

	rig.probe.setErr("w-1", errors.New("connection refused"))
	rig.clock.Advance(16 * time.Second)
	rig.actor.ReminderCall(registry.DefaultReminderName, nil, "3s", "3s")
	require.Equal(t, registry.StatusDead, rig.process(t, "w-1").Status)

	dead, err := rig.actor.Heartbeat(ctx, &registry.HeartbeatReq{ProcessID: "w-1"})
	require.NoError(t, err)
	assert.Equal(t, registry.StatusDead, dead.Status)
	assert.True(t, dead.FenceRequired)
	assert.True(t, dead.TaintsKnown, "a retained DEAD record must still echo its taint snapshot")
	assert.Equal(t, []string{"canary", "gpu"}, dead.Taints)

	_, err = rig.actor.UpdateTaints(ctx, &registry.UpdateTaintsReq{
		ProcessID: "w-1",
		Mode:      registry.TaintUpdateModeSet,
		Taints:    []string{"maint"},
	})
	require.ErrorIs(t, err, registry.ErrWorkerDead)

	_, err = rig.actor.UpdateTaints(ctx, &registry.UpdateTaintsReq{
		ProcessID: "ghost",
		Mode:      registry.TaintUpdateModeSet,
		Taints:    []string{"maint"},
	})
	require.ErrorIs(t, err, registry.ErrWorkerNotFound)
}

// TestRegistryUpdateTaintsRejectsInvalidRequests pins the validation firewall of the taint RPC.
func TestRegistryUpdateTaintsRejectsInvalidRequests(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{ProcessID: "w-1", MaxConcurrency: 2, Arch: "linux/amd64"})

	longToken := strings.Repeat("x", 129)
	cases := []struct {
		name string
		req  registry.UpdateTaintsReq
	}{
		{name: "unknown mode", req: registry.UpdateTaintsReq{ProcessID: "w-1", Mode: "merge"}},
		{name: "invalid token", req: registry.UpdateTaintsReq{ProcessID: "w-1", Taints: []string{"bad token"}}},
		{name: "token too long", req: registry.UpdateTaintsReq{ProcessID: "w-1", Taints: []string{longToken}}},
		{name: "add and remove overlap", req: registry.UpdateTaintsReq{ProcessID: "w-1", Mode: registry.TaintUpdateModeAdd, Add: []string{"gpu"}, Remove: []string{"gpu"}}},
		{name: "too many taints", req: registry.UpdateTaintsReq{ProcessID: "w-1", Taints: tooManyTaints()}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := rig.actor.UpdateTaints(ctx, &tc.req)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "taint")
			assert.Empty(t, rig.process(t, "w-1").Taints, "a rejected update must not mutate state")
		})
	}
}

func tooManyTaints() []string {
	out := make([]string, 0, 65)
	for i := 0; i < 65; i++ {
		out = append(out, fmt.Sprintf("t%d", i))
	}
	return out
}

// TestRegistryEventPublicationIsBestEffort proves a failing publisher never rolls back the commit.
func TestRegistryEventPublicationIsBestEffort(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.events.setErr(errors.New("pubsub unavailable"))
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "w-1",
		MaxConcurrency:         2,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    2000,
		AllocatableMemoryBytes: 2 * testGiB,
	})

	resp := rig.claim(t, registry.ClaimSlotReq{LeaseKey: "run-1/node.a/e1", MilliCPU: 1000, MemoryBytes: testGiB})
	require.True(t, resp.Granted, "a failing publisher must never fail the claim: %+v", resp)
	assert.Empty(t, rig.events.snapshot())
	assert.Len(t, rig.list(t).Leases, 1, "the committed lease must survive a publish failure")

	rig.events.setErr(nil)
	second := rig.claim(t, registry.ClaimSlotReq{LeaseKey: "run-1/node.a/e2", MilliCPU: 1000, MemoryBytes: testGiB})
	require.True(t, second.Granted, "%+v", second)
	published := rig.events.byKind(registry.WorkerEventTaskStarted)
	require.Len(t, published, 1, "the next turn must publish its own events again")
	assert.Greater(t, published[0].Seq, uint64(0))
}

// TestRegistryCloneIsolatesTaintsAndTolerations proves a domain deep copy never aliases the taint
// and toleration slices the caller keeps, so a QueueListProcesses snapshot cannot poison state.
func TestRegistryCloneIsolatesTaintsAndTolerations(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "w-1",
		MaxConcurrency:         1,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    1000,
		AllocatableMemoryBytes: testGiB,
		Taints:                 []string{"canary"},
	})
	queued := rig.claim(t, registry.ClaimSlotReq{LeaseKey: "run-1/node.a/e1", MilliCPU: 2000, MemoryBytes: testGiB, Tolerations: []string{"canary"}})
	require.True(t, queued.Pending, "%+v", queued)

	snapshot := rig.list(t)
	require.Len(t, snapshot.Processes, 1)
	require.Len(t, snapshot.PendingQueue, 1)
	snapshot.Processes[0].Taints[0] = "mutated"
	snapshot.PendingQueue[0].Tolerations[0] = "mutated"

	fresh := rig.list(t)
	assert.Equal(t, []string{"canary"}, fresh.Processes[0].Taints, "a snapshot must never alias persisted taints")
	assert.Equal(t, []string{"canary"}, fresh.PendingQueue[0].Tolerations,
		"a snapshot must never alias persisted tolerations")
}
