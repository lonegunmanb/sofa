package registry_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func restartHandwrittenRegistry(t *testing.T, clock func() time.Time, sm *memoryStateManager) *registry.ProcessRegistryActor {
	t.Helper()
	a := registry.NewProcessRegistryActor(registry.Options{
		Prober:            &fakeProber{},
		DeadNotifier:      &fakeDeadNotifier{},
		ReminderScheduler: &fakeReminderScheduler{},
		Clock:             clock,
	})
	a.SetID(registry.GlobalActorID)
	a.SetStateManager(sm)
	return a
}

func TestHandwrittenClosedClaimRejectsReplayAfterCollection(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		release func(t *testing.T, actor *registry.ProcessRegistryActor, granted *registry.ClaimSlotResp)
	}{
		{
			name: "release_by_lease_id",
			release: func(t *testing.T, actor *registry.ProcessRegistryActor, granted *registry.ClaimSlotResp) {
				t.Helper()
				_, err := actor.ReleaseSlot(context.Background(), &registry.ReleaseSlotReq{LeaseID: granted.LeaseID})
				require.NoError(t, err)
			},
		},
		{
			name: "release_by_lease_key",
			release: func(t *testing.T, actor *registry.ProcessRegistryActor, granted *registry.ClaimSlotResp) {
				t.Helper()
				_, err := actor.ReleaseSlot(context.Background(), &registry.ReleaseSlotReq{LeaseKey: granted.LeaseKey})
				require.NoError(t, err)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			now := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
			clock := func() time.Time { return now }
			a, sm := newTestActor(t, clock, &fakeProber{}, &fakeDeadNotifier{}, &fakeReminderScheduler{})
			_, err := a.RegisterProcess(context.Background(), &registry.RegisterProcessReq{
				ProcessID:              "w1",
				AppID:                  "sofa-worker-w1",
				MaxConcurrency:         1,
				AllocatableMilliCPU:    2000,
				AllocatableMemoryBytes: 2 << 30,
				SupportedExecutors:     []string{"sofa"},
			})
			require.NoError(t, err)

			req := registry.ClaimSlotReq{
				LeaseKey:       "run-gc/node.a/e1",
				OwnerActorType: registry.ActorType,
				OwnerActorID:   "run-test::node.a",
				MilliCPU:       1000,
				MemoryBytes:    1 << 30,
				Executor:       "sofa",
			}
			granted, err := a.ClaimSlot(context.Background(), &req)
			require.NoError(t, err)
			require.True(t, granted.Granted, "%+v", granted)
			tc.release(t, a, granted)

			replay, err := a.ClaimSlot(context.Background(), &req)
			require.NoError(t, err)
			assert.False(t, replay.Granted, "a live tombstone must reject the replay")

			now = now.Add(registry.ClosedClaimTTL + 2*time.Second)
			a.ReminderCall("", nil, "", "")
			restarted := restartHandwrittenRegistry(t, clock, sm)
			replay, err = restarted.ClaimSlot(context.Background(), &req)
			require.NoError(t, err)
			assert.False(t, replay.Granted, "the issuance fence must reject the collected claim replay")
		})
	}
}

func TestHandwrittenLegacyZeroIssuedAtReplayAfterRetentionIsRejected(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	a, _ := newTestActor(t, clock, &fakeProber{}, &fakeDeadNotifier{}, &fakeReminderScheduler{})
	_, err := a.RegisterProcess(context.Background(), &registry.RegisterProcessReq{
		ProcessID:              "w1",
		AppID:                  "sofa-worker-w1",
		MaxConcurrency:         1,
		AllocatableMilliCPU:    2000,
		AllocatableMemoryBytes: 2 << 30,
	})
	require.NoError(t, err)
	req := registry.ClaimSlotReq{
		LeaseKey:       "run-hand-legacy/node.a/e1/c1",
		OwnerActorType: registry.ActorType,
		OwnerActorID:   "run-test::node.a",
		MilliCPU:       1000,
		MemoryBytes:    1 << 30,
	}
	granted, err := a.ClaimSlot(context.Background(), &req)
	require.NoError(t, err)
	require.True(t, granted.Granted, "%+v", granted)
	_, err = a.ReleaseSlot(context.Background(), &registry.ReleaseSlotReq{LeaseID: granted.LeaseID})
	require.NoError(t, err)

	now = now.Add(registry.ClaimIssuanceRetention + registry.ClosedClaimTTL + time.Hour)
	_, err = a.ListProcesses(context.Background(), &registry.ListProcessesReq{})
	require.NoError(t, err)
	replay, err := a.ClaimSlot(context.Background(), &req)
	require.NoError(t, err)
	require.NotNil(t, replay)
	assert.False(t, replay.Granted,
		"a zero-IssuedAt legacy witness must never be pruned back into a fresh admission")
}

func TestHandwrittenExpiredStrangerDoesNotPersist(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	a, sm := newTestActor(t, func() time.Time { return now }, &fakeProber{}, &fakeDeadNotifier{}, &fakeReminderScheduler{})
	_, err := a.RegisterProcess(context.Background(), &registry.RegisterProcessReq{
		ProcessID:              "w1",
		AppID:                  "sofa-worker-w1",
		MaxConcurrency:         1,
		AllocatableMilliCPU:    1000,
		AllocatableMemoryBytes: 1 << 30,
	})
	require.NoError(t, err)
	before := sm.SaveCount()

	resp, err := a.ClaimSlot(context.Background(), &registry.ClaimSlotReq{
		LeaseKey:       "never-seen/stranger/e1",
		OwnerActorType: registry.ActorType,
		OwnerActorID:   "run-test::node.a",
		MilliCPU:       1000,
		MemoryBytes:    1 << 30,
		IssuedAt:       now.Add(-3 * time.Minute),
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.False(t, resp.Granted)
	assert.Equal(t, before, sm.SaveCount(), "a stale first admission must not write actor state")
}

func TestHandwrittenLeaseReuseRejectsWithdrawnExecutor(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	a, _ := newTestActor(t, func() time.Time { return now }, &fakeProber{}, &fakeDeadNotifier{}, &fakeReminderScheduler{})
	register := func(executors ...string) {
		t.Helper()
		_, err := a.RegisterProcess(context.Background(), &registry.RegisterProcessReq{
			ProcessID:              "w1",
			AppID:                  "sofa-worker-w1",
			MaxConcurrency:         1,
			AllocatableMilliCPU:    2000,
			AllocatableMemoryBytes: 2 << 30,
			SupportedExecutors:     executors,
		})
		require.NoError(t, err)
	}
	register("sofa")

	req := registry.ClaimSlotReq{
		LeaseKey:       "run-exec/node.a/e1",
		OwnerActorType: registry.ActorType,
		OwnerActorID:   "run-test::node.a",
		MilliCPU:       1000,
		MemoryBytes:    1 << 30,
		Executor:       "sofa",
	}
	granted, err := a.ClaimSlot(context.Background(), &req)
	require.NoError(t, err)
	require.True(t, granted.Granted, "%+v", granted)

	register("r42")
	projection, err := a.ListProcesses(context.Background(), &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, projection.Processes, 1)
	require.Equal(t, []string{"r42"}, projection.Processes[0].SupportedExecutors)
	replay, err := a.ClaimSlot(context.Background(), &req)
	require.NoError(t, err)
	require.NotNil(t, replay)
	assert.False(t, replay.Granted, "a lease for a withdrawn executor must not be reused")
}

func TestHandwrittenStaleLeaseIDDoesNotCloseLiveLease(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	a, _ := newTestActor(t, func() time.Time { return now }, &fakeProber{}, &fakeDeadNotifier{}, &fakeReminderScheduler{})
	_, err := a.RegisterProcess(context.Background(), &registry.RegisterProcessReq{
		ProcessID:              "w1",
		AppID:                  "sofa-worker-w1",
		MaxConcurrency:         1,
		AllocatableMilliCPU:    2000,
		AllocatableMemoryBytes: 2 << 30,
	})
	require.NoError(t, err)
	req := registry.ClaimSlotReq{
		LeaseKey:       "run-stale/node.a/e1",
		OwnerActorType: registry.ActorType,
		OwnerActorID:   "run-test::node.a",
		MilliCPU:       1000,
		MemoryBytes:    1 << 30,
	}
	granted, err := a.ClaimSlot(context.Background(), &req)
	require.NoError(t, err)
	require.True(t, granted.Granted, "%+v", granted)

	_, err = a.ReleaseSlot(context.Background(), &registry.ReleaseSlotReq{
		LeaseID:  "stale-lease-id",
		LeaseKey: granted.LeaseKey,
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, registry.ErrLeaseIDMismatch), "got %v", err)

	replay, err := a.ClaimSlot(context.Background(), &req)
	require.NoError(t, err)
	require.True(t, replay.Granted)
	assert.Equal(t, granted.LeaseID, replay.LeaseID, "the live lease must remain intact")
}

func TestHandwrittenExplicitRejectionRetriesWithFreshKey(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	a, _ := newTestActor(t, func() time.Time { return now }, &fakeProber{}, &fakeDeadNotifier{}, &fakeReminderScheduler{})
	for _, id := range []string{"w1", "w2"} {
		_, err := a.RegisterProcess(context.Background(), &registry.RegisterProcessReq{
			ProcessID:              id,
			AppID:                  "sofa-worker-" + id,
			MaxConcurrency:         1,
			AllocatableMilliCPU:    2000,
			AllocatableMemoryBytes: 2 << 30,
		})
		require.NoError(t, err)
	}
	req := registry.ClaimSlotReq{
		LeaseKey:       "run-reject/node.a/e1/c1",
		OwnerActorType: registry.ActorType,
		OwnerActorID:   "run-test::node.a",
		MilliCPU:       1000,
		MemoryBytes:    1 << 30,
	}
	first, err := a.ClaimSlot(context.Background(), &req)
	require.NoError(t, err)
	require.True(t, first.Granted, "%+v", first)
	require.Equal(t, "w1", first.ProcessID)

	_, err = a.ReportSuspect(context.Background(), &registry.ReportSuspectReq{
		ProcessID: first.ProcessID,
		Reason:    "worker rejected start_node",
	})
	require.NoError(t, err)
	released, err := a.ReleaseSlot(context.Background(), &registry.ReleaseSlotReq{
		LeaseID:  first.LeaseID,
		LeaseKey: first.LeaseKey,
	})
	require.NoError(t, err)
	require.True(t, released.Released)

	replay, err := a.ClaimSlot(context.Background(), &req)
	require.NoError(t, err)
	require.False(t, replay.Granted, "the tombstoned acquisition must never be replayed")

	fresh := req
	fresh.LeaseKey = "run-reject/node.a/e1/c2"
	retry, err := a.ClaimSlot(context.Background(), &fresh)
	require.NoError(t, err)
	require.True(t, retry.Granted, "a fresh claim sequence must be granted: %+v", retry)
	assert.Equal(t, "w2", retry.ProcessID)
}
