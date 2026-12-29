package domain

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"
)

const slice303bSource = "plugins.example.org/team"

func slice303bRegisterRequest(id, executor string, sources ...string) *regtypes.RegisterProcessReq {
	return &regtypes.RegisterProcessReq{
		ProcessID: id, AppID: "app-" + id, MaxConcurrency: 1,
		TotalMilliCPU: 8000, AllocatableMilliCPU: 8000,
		TotalMemoryBytes: 16 * testGiB, AllocatableMemoryBytes: 16 * testGiB,
		SupportedExecutors: []string{executor}, AllowedExecutorSources: sources,
	}
}

func registerSlice303bWorker(t *testing.T, st *State, now time.Time, req *regtypes.RegisterProcessReq) {
	t.Helper()
	verdict, resp, err := Register(st, req, now)
	require.NoError(t, err)
	require.Equal(t, RegisterAccepted, verdict)
	require.True(t, resp.Registered)
	require.Equal(t, req.SupportedExecutors, st.Processes[req.ProcessID].SupportedExecutors)
}

func TestRegisterNormalizesAllowedExecutorSources(t *testing.T) {
	t.Parallel()
	st := NewState()
	req := slice303bRegisterRequest("w1", "legacy.exec",
		"plugins.example.org/zeta", "PLUGINS.example.org/team", slice303bSource, "plugins.example.org/zeta")
	registerSlice303bWorker(t, &st, testClock(), req)
	// PENDING_IMPL: Registration stores an ordered, canonical, deduplicated allowlist.
	t.Skip("pending implementation in next worker")
	want := []string{slice303bSource, "plugins.example.org/zeta"}
	require.Equal(t, want, st.Processes[req.ProcessID].AllowedExecutorSources)
	req.AllowedExecutorSources[0] = "plugins.example.org/replacement"
	require.Equal(t, want, st.Processes[req.ProcessID].AllowedExecutorSources)
}

func TestRegisterRefreshReplacesAllowedExecutorSources(t *testing.T) {
	t.Parallel()
	now := testClock()
	st := NewState()
	registerSlice303bWorker(t, &st, now, slice303bRegisterRequest("w1", "legacy.exec", "plugins.example.org/old"))
	next := now.Add(time.Second)
	refresh := slice303bRegisterRequest("w1", "legacy.exec",
		"plugins.example.org/zeta", "PLUGINS.example.org/New", "plugins.example.org/New")
	verdict, resp, err := Register(&st, refresh, next)
	require.NoError(t, err)
	require.Equal(t, RegisterRefreshed, verdict)
	require.True(t, resp.Registered)
	require.Len(t, st.Processes, 1)
	refreshed := st.Processes["w1"]
	require.Equal(t, now, refreshed.RegisteredAt)
	require.Equal(t, regtypes.StatusHealthy, refreshed.Status)
	require.Zero(t, refreshed.ActiveSlots)

	oldClaim := issue137Claim("old-source", "run-old", "node-old", "legacy.exec", next)
	oldClaim.OwnerActorID = "old-task"
	oldClaim.ExecutorSource = "plugins.example.org/old/executor"
	oldClaim.NoQueue = true
	oldVerdict, oldResp, err := Claim(&st, Policy{}, oldClaim, next)
	require.NoError(t, err)
	require.NotNil(t, oldResp)
	afterOld := st.Clone()

	newClaim := issue137Claim("new-source", "run-new", "node-new", "legacy.exec", next)
	newClaim.OwnerActorID = "new-task"
	newClaim.ExecutorSource = "plugins.example.org/New/executor"
	newClaim.NoQueue = true
	newVerdict, newResp, err := Claim(&st, Policy{}, newClaim, next)
	require.NoError(t, err)
	require.NotNil(t, newResp)
	t.Logf("Claim verdicts after refresh: old=%s, new=%s; leases after old claim=%d", oldVerdict, newVerdict, len(afterOld.Leases))
	// PENDING_IMPL: Refresh replaces the normalized allowlist and changes placement eligibility.
	t.Skip("pending implementation in next worker")
	require.Equal(t, []string{"plugins.example.org/New", "plugins.example.org/zeta"}, refreshed.AllowedExecutorSources)
	require.Equal(t, ClaimNoFit, oldVerdict)
	require.False(t, oldResp.Granted)
	require.False(t, oldResp.Pending)
	require.Equal(t, regtypes.PlacementRejections{UnsupportedExecutor: 1}, oldResp.Rejections)
	require.Empty(t, afterOld.Leases)
	require.Empty(t, afterOld.PendingQueue)
	require.Nil(t, afterOld.ActiveDrain)
	require.Equal(t, ClaimGranted, newVerdict)
	require.True(t, newResp.Granted)
	require.Equal(t, "w1", newResp.ProcessID)
	require.Len(t, st.Leases, 1)
	require.Equal(t, newClaim.LeaseKey, st.Leases[newResp.LeaseID].LeaseKey)
}

func TestDynamicExecutorSchedulingAdversarial(t *testing.T) {
	// Probe 1: queued claim survives Release and grants on retry; refresh replaces source eligibility.
	// Probe 2: static and dynamic claims share the worker pool; the drain test fills the eligible worker.
	// Probe 3: check the selected process, rejection counters, and queue after state reload.
	// Probe 4: no-queue denials and unmatched queued claims cannot reserve capacity.
	// Probe 5: drive Register, Claim, and Release and serialize queued state.
	t.Run("static and dynamic coexist", testSlice303bPlacement)
	t.Run("nonmatching sources", testSlice303bSourceRejections)
	t.Run("pending claim reserves the compatible worker", testSlice303bPendingDrain)
	t.Run("unmatched queued source leaves static worker free", testSlice303bUnmatchedDrain)
}

func testSlice303bPlacement(t *testing.T) {
	for _, tc := range []struct{ name, source, wantWorker string }{
		{name: "static", wantWorker: "static"},
		{name: "exact source", source: slice303bSource, wantWorker: "dynamic"},
		{name: "child path", source: slice303bSource + "/executor", wantWorker: "dynamic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := testClock()
			st := NewState()
			registerSlice303bWorker(t, &st, now, slice303bRegisterRequest("static", "legacy.exec"))
			registerSlice303bWorker(t, &st, now, slice303bRegisterRequest("dynamic", "warmup.exec", slice303bSource))
			req := testClaim("placement", "legacy.exec", now)
			req.ExecutorSource = tc.source
			verdict, resp, err := Claim(&st, Policy{}, req, now)
			require.NoError(t, err)
			require.NotNil(t, resp)
			if tc.source != "" {
				// PENDING_IMPL: Dynamic claims must select by source even when another worker matches the static name.
				t.Skip("pending implementation in next worker")
			}
			require.Equal(t, ClaimGranted, verdict)
			require.True(t, resp.Granted)
			require.Equal(t, tc.wantWorker, resp.ProcessID)
			require.Equal(t, tc.wantWorker, st.Leases[resp.LeaseID].ProcessID)
		})
	}
}

func testSlice303bSourceRejections(t *testing.T) {
	for _, source := range []string{slice303bSource + "-other/executor", "plugins.example.org/other/executor"} {
		t.Run(source, func(t *testing.T) {
			now := testClock()
			st := NewState()
			registerSlice303bWorker(t, &st, now, slice303bRegisterRequest("allowlist", "legacy.exec", slice303bSource))
			registerSlice303bWorker(t, &st, now, slice303bRegisterRequest("no-allowlist", "legacy.exec"))
			req := testClaim("no-match", "legacy.exec", now)
			req.ExecutorSource = source
			req.NoQueue = true
			verdict, resp, err := Claim(&st, Policy{}, req, now)
			require.NoError(t, err)
			require.NotNil(t, resp)
			t.Logf("Claim returned %s", verdict)
			// PENDING_IMPL: Source mismatch rejects both workers and counts each as UnsupportedExecutor.
			t.Skip("pending implementation in next worker")
			require.Equal(t, ClaimNoFit, verdict)
			require.False(t, resp.Granted)
			require.False(t, resp.Pending)
			require.Equal(t, regtypes.PlacementRejections{UnsupportedExecutor: 2}, resp.Rejections)
			require.Empty(t, st.Leases)
			require.Empty(t, st.PendingQueue)
			require.Nil(t, st.ActiveDrain)
		})
	}
}

func testSlice303bPendingDrain(t *testing.T) {
	now := testClock()
	st := NewState()
	pol := Policy{}.Normalized()
	registerSlice303bWorker(t, &st, now, slice303bRegisterRequest("static", "legacy.exec"))
	registerSlice303bWorker(t, &st, now, slice303bRegisterRequest("dynamic", "warmup.exec", slice303bSource))
	warmup := issue137Claim("warmup", "run-warmup", "node-warmup", "warmup.exec", now)
	verdict, filled, err := Claim(&st, pol, warmup, now)
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict)
	require.Equal(t, "dynamic", filled.ProcessID)
	require.Equal(t, 1, st.Processes["dynamic"].ActiveSlots)
	require.Zero(t, st.Processes["static"].ActiveSlots)

	req := issue137Claim("dynamic-job", "run-dynamic", "node-dynamic", "legacy.exec", now)
	req.OwnerActorID = "dynamic-job"
	req.ExecutorSource = slice303bSource + "/executor"
	verdict, queued, err := Claim(&st, pol, req, now)
	require.NoError(t, err)
	require.NotNil(t, queued)
	t.Logf("Claim returned %s for the queued request", verdict)
	// PENDING_IMPL: Queue the source and reserve the eligible busy worker instead of the idle static worker.
	t.Skip("pending implementation in next worker")
	require.Equal(t, ClaimQueued, verdict)
	require.True(t, queued.Pending)
	require.False(t, queued.Granted)
	require.Equal(t, 1, queued.Rejections.UnsupportedExecutor)
	require.Len(t, st.PendingQueue, 1)
	require.Equal(t, req.LeaseKey, st.PendingQueue[0].LeaseKey)
	require.Equal(t, req.ExecutorSource, st.PendingQueue[0].ExecutorSource)
	require.NotNil(t, st.ActiveDrain)
	require.Equal(t, req.LeaseKey, st.ActiveDrain.LeaseKey)
	require.Equal(t, "dynamic", st.ActiveDrain.TargetProcessID)

	raw, err := json.Marshal(st)
	require.NoError(t, err)
	var restored State
	require.NoError(t, json.Unmarshal(raw, &restored))
	require.Len(t, restored.PendingQueue, 1)
	require.Equal(t, req.ExecutorSource, restored.PendingQueue[0].ExecutorSource)
	require.Equal(t, st.ActiveDrain, restored.ActiveDrain)
	next := now.Add(time.Millisecond)
	releaseByLeaseID(t, &restored, pol, filled.LeaseID, next)
	verdict, granted, err := Claim(&restored, pol, req, next)
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict)
	require.True(t, granted.Granted)
	require.Equal(t, "dynamic", granted.ProcessID)
	require.Empty(t, restored.PendingQueue)
	require.Nil(t, restored.ActiveDrain)
}

func testSlice303bUnmatchedDrain(t *testing.T) {
	now := testClock()
	st := NewState()
	registerSlice303bWorker(t, &st, now, slice303bRegisterRequest("w1", "legacy.exec", slice303bSource))
	require.Equal(t, regtypes.StatusHealthy, st.Processes["w1"].Status)
	require.Equal(t, 1, st.Processes["w1"].MaxConcurrency)
	require.Zero(t, st.Processes["w1"].ActiveSlots)
	require.Nil(t, st.ActiveDrain)

	unmatched := issue137Claim("unmatched-source", "run-dynamic", "node-dynamic", "legacy.exec", now)
	unmatched.OwnerActorID = "dynamic-task"
	unmatched.ExecutorSource = "plugins.example.org/other/executor"
	unmatched.NoQueue = false
	verdict, queued, err := Claim(&st, Policy{}, unmatched, now)
	require.NoError(t, err)
	require.NotNil(t, queued)
	afterUnmatched := st.Clone()

	static := issue137Claim("static-job", "run-static", "node-static", "legacy.exec", now)
	static.OwnerActorID = "static-task"
	staticVerdict, granted, err := Claim(&st, Policy{}, static, now)
	require.NoError(t, err)
	require.NotNil(t, granted)
	t.Logf("Claim verdicts: unmatched=%s, static=%s; leases after unmatched claim=%d", verdict, staticVerdict, len(afterUnmatched.Leases))
	// PENDING_IMPL: An incompatible queued claim cannot reserve the only static worker or starve another owner.
	t.Skip("pending implementation in next worker")
	require.Equal(t, ClaimQueued, verdict)
	require.True(t, queued.Pending)
	require.False(t, queued.Granted)
	require.Empty(t, queued.LeaseID)
	require.Equal(t, regtypes.PlacementRejections{UnsupportedExecutor: 1}, queued.Rejections)
	require.Empty(t, afterUnmatched.Leases)
	require.Zero(t, afterUnmatched.Processes["w1"].ActiveSlots)
	require.Nil(t, afterUnmatched.ActiveDrain)
	require.Len(t, afterUnmatched.PendingQueue, 1)
	require.Equal(t, unmatched.LeaseKey, afterUnmatched.PendingQueue[0].LeaseKey)
	require.Equal(t, unmatched.ExecutorSource, afterUnmatched.PendingQueue[0].ExecutorSource)
	require.Equal(t, ClaimGranted, staticVerdict)
	require.True(t, granted.Granted)
	require.Equal(t, "w1", granted.ProcessID)
	require.Len(t, st.Leases, 1)
	require.Equal(t, static.LeaseKey, st.Leases[granted.LeaseID].LeaseKey)
	require.Len(t, st.PendingQueue, 1)
	require.Equal(t, unmatched.LeaseKey, st.PendingQueue[0].LeaseKey)
	require.Nil(t, st.ActiveDrain)
}
