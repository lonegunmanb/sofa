package registry_test

import (
	"context"
	"testing"
	"time"

	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProcessRegistryActor_EmergencyStopLatchPersistsAndPropagatesViaHeartbeat(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	a, sm := newTestActor(t, func() time.Time { return now }, &fakeProber{}, &fakeDeadNotifier{}, &fakeReminderScheduler{})
	_, err := a.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:      "p1",
		AppID:          "sofa-worker-p1",
		MaxConcurrency: registry.DefaultWorkerMaxConcurrency,
		Arch:           "linux/amd64",
	})
	require.NoError(t, err)

	resp, err := a.SetEmergencyStop(ctx, &registry.SetEmergencyStopReq{Enabled: true, Reason: " runaway "})
	require.NoError(t, err)
	assert.True(t, resp.Enabled)
	assert.Equal(t, "runaway", resp.Reason)

	hb, err := a.Heartbeat(ctx, &registry.HeartbeatReq{ProcessID: "p1"})
	require.NoError(t, err)
	assert.True(t, hb.EmergencyStop)
	assert.Equal(t, "runaway", hb.EmergencyStopReason)

	reloaded := genregistry.NewProcessRegistryActor(genregistry.Options{
		Clock:          func() time.Time { return now },
		SuspectTimeout: 15 * time.Second,
		ProbeInterval:  3 * time.Second,
		DeadThreshold:  3,
	})
	reloaded.SetID(registry.GlobalActorID)
	reloaded.SetStateManager(sm)
	hbReloaded, err := reloaded.Heartbeat(ctx, &registry.HeartbeatReq{ProcessID: "p1"})
	require.NoError(t, err)
	assert.True(t, hbReloaded.EmergencyStop, "E-Stop latch must survive actor reload")
	assert.Equal(t, "runaway", hbReloaded.EmergencyStopReason)

	cleared, err := reloaded.SetEmergencyStop(ctx, &registry.SetEmergencyStopReq{Enabled: false})
	require.NoError(t, err)
	assert.False(t, cleared.Enabled)
	assert.Empty(t, cleared.Reason)
	hbAfterClear, err := reloaded.Heartbeat(ctx, &registry.HeartbeatReq{ProcessID: "p1"})
	require.NoError(t, err)
	assert.False(t, hbAfterClear.EmergencyStop)
	assert.Empty(t, hbAfterClear.EmergencyStopReason)
}

func TestProcessRegistryActor_EmergencyStopGenerationFencesLatchAndClaims(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:          "node-a",
		MaxConcurrency:     2,
		SupportedExecutors: []string{"sofa"},
	})

	set, err := rig.actor.SetEmergencyStop(context.Background(), &registry.SetEmergencyStopReq{
		Enabled:    true,
		Reason:     "operator estop",
		Generation: 5,
	})
	require.NoError(t, err)
	assert.True(t, set.Enabled)
	assert.Equal(t, uint64(5), set.Generation)
	assert.False(t, set.Stale)

	idempotent, err := rig.actor.SetEmergencyStop(context.Background(), &registry.SetEmergencyStopReq{
		Enabled:    true,
		Reason:     "operator estop",
		Generation: 5,
	})
	require.NoError(t, err)
	assert.False(t, idempotent.Stale, "an idempotent retry of the same generation and state succeeds")
	assert.True(t, idempotent.Enabled)
	assert.Equal(t, uint64(5), idempotent.Generation)

	conflicting, err := rig.actor.SetEmergencyStop(context.Background(), &registry.SetEmergencyStopReq{
		Enabled:    false,
		Reason:     "",
		Generation: 5,
	})
	require.NoError(t, err)
	assert.True(t, conflicting.Stale, "a same-generation conflicting resume must never reverse the committed E-Stop")
	assert.True(t, conflicting.Enabled)
	assert.Equal(t, uint64(5), conflicting.Generation)

	stale, err := rig.actor.SetEmergencyStop(context.Background(), &registry.SetEmergencyStopReq{
		Enabled:    false,
		Reason:     "",
		Generation: 4,
	})
	require.NoError(t, err)
	assert.True(t, stale.Stale, "a stale generation must be rejected without mutating the latch")
	assert.True(t, stale.Enabled)
	assert.Equal(t, uint64(5), stale.Generation)

	hb, err := rig.actor.Heartbeat(context.Background(), &registry.HeartbeatReq{ProcessID: "node-a"})
	require.NoError(t, err)
	assert.True(t, hb.EmergencyStop)
	assert.Equal(t, uint64(5), hb.EmergencyStopGeneration)

	rejected := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey: "run-1/worker.a/e1",
		Executor: "sofa",
		IssuedAt: rig.clock.Now(),
		MilliCPU: 100,
	})
	assert.False(t, rejected.Granted, "queued claims must be rejected while the global E-Stop latch is active")
	assert.Contains(t, rejected.Reason, "emergency stop")

	cleared, err := rig.actor.SetEmergencyStop(context.Background(), &registry.SetEmergencyStopReq{
		Enabled:    false,
		Generation: 6,
	})
	require.NoError(t, err)
	assert.False(t, cleared.Enabled)
	assert.Equal(t, uint64(6), cleared.Generation)

	granted := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey: "run-1/worker.a/e2",
		Executor: "sofa",
		IssuedAt: rig.clock.Now(),
		MilliCPU: 100,
	})
	assert.True(t, granted.Granted, "claims resume after a newer generation clears the latch")
}
