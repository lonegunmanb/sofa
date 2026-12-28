package server

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/require"
)

func stageTime295c(offset int) time.Time {
	return time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC).Add(time.Duration(offset) * time.Second)
}

func stageEvent295c(t *testing.T, id string, offset int, payload client.TaskStageEvent) task.TaskEvent {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	return task.TaskEvent{
		TaskID: id, Generation: 1, Attempt: 1, LeaseID: "lease-1", EventID: fmt.Sprintf("event-%d", offset),
		Type: client.TaskEventStage, Payload: raw, CreatedAt: stageTime295c(offset),
	}
}

func TestTaskStageAggregatorOrderedTimeline(t *testing.T) {
	a := NewTaskStageAggregator(0, 0)
	const id = "timeline"
	missing, found := a.Snapshot(id, 0)
	require.False(t, found)
	require.Equal(t, client.TaskStageSnapshot{}, missing)
	require.Nil(t, a.SnapshotJSON(id, 0))

	for i, payload := range []client.TaskStageEvent{
		{StageID: "build:v1.0_linux-amd64", Status: client.StageStatusRunning, StartedAt: stageTime295c(-1), Summary: "initial", Metrics: map[string]float64{"old": 1}},
		{StageID: "verify", Status: client.StageStatusRunning, Summary: "keep", Metrics: map[string]float64{"checks": 3}},
		{StageID: "build:v1.0_linux-amd64", Status: client.StageStatusSucceeded, StartedAt: stageTime295c(2), FinishedAt: stageTime295c(2), Summary: "finished", Metrics: map[string]float64{"total": 2}},
		{StageID: "build:v1.0_linux-amd64", Iteration: 1, Status: client.StageStatusSkipped},
		{StageID: "verify", Status: client.StageStatusFailed, FinishedAt: stageTime295c(4), Metrics: map[string]float64{"": 9}},
	} {
		a.Observe(stageEvent295c(t, id, i, payload))
	}
	want := client.TaskStageSnapshot{
		TaskID: id, Generation: 1, Attempt: 1, CurrentStage: "build:v1.0_linux-amd64", UpdatedAt: stageTime295c(4),
		Stages: []client.TaskStageEntry{
			{StageID: "build:v1.0_linux-amd64", Status: client.StageStatusSucceeded, Summary: "finished", StartedAt: stageTime295c(-1), FinishedAt: stageTime295c(2), UpdatedAt: stageTime295c(2), Metrics: map[string]float64{"total": 2}},
			{StageID: "verify", Status: client.StageStatusFailed, Summary: "keep", StartedAt: stageTime295c(1), FinishedAt: stageTime295c(4), UpdatedAt: stageTime295c(4), Metrics: map[string]float64{"checks": 3}},
			{StageID: "build:v1.0_linux-amd64", Iteration: 1, Status: client.StageStatusSkipped, StartedAt: stageTime295c(3), UpdatedAt: stageTime295c(3)},
		},
	}
	got, found := a.Snapshot(id, 1)
	require.True(t, found)
	require.Equal(t, want, got)
	latest, found := a.Snapshot(id, 0)
	require.True(t, found)
	require.Equal(t, want, latest)
	var wire client.TaskStageSnapshot
	require.NoError(t, json.Unmarshal(a.SnapshotJSON(id, 1), &wire))
	require.Equal(t, want, wire)
	wrong, found := a.Snapshot(id, 2)
	require.False(t, found)
	require.Equal(t, client.TaskStageSnapshot{}, wrong)
	require.Nil(t, a.SnapshotJSON(id, 2))
}

func TestTaskStageAggregatorAdversarial(t *testing.T) {
	// Probe 1: concurrent snapshot reads, event writes, and topology reads.
	// Probe 2: stage/iteration collisions and full task and stage quotas.
	// Probe 3: retained event log and HTTP JSON provide independent oracles; the projection is in memory.
	// Probe 4: malformed payloads, duplicate IDs, and stale attempt/generation/lease replay.
	// Probe 5: production Server.New defaults, EmitTaskEvent, and the actual GET route.
	t.Run("retry fence", func(t *testing.T) { testStageFence295c(t, 1, 2) })
	t.Run("generation fence", func(t *testing.T) { testStageFence295c(t, 2, 1) })
	t.Run("non-stage task quota", testStageTaskQuota295c)
	t.Run("stage quota", testStageEntryQuota295c)
	t.Run("invalid payloads", testStageInvalidPayload295c)
	t.Run("snapshot copy", testStageSnapshotCopy295c)
	t.Run("emit malformed payload", testStageEmitMalformed295c)
	t.Run("topology", testStageTopology295c)
}

func testStageFence295c(t *testing.T, generation, attempt uint64) {
	a := NewTaskStageAggregator(2, 4)
	const id = "restart"
	old := stageEvent295c(t, id, 0, client.TaskStageEvent{StageID: "orphan", Status: client.StageStatusRunning})
	a.Observe(old)
	before, hadOld := a.Snapshot(id, 1)

	started := task.TaskEvent{TaskID: id, Generation: generation, Attempt: attempt, LeaseID: "new-lease", Type: task.TaskEventTaskStarted, CreatedAt: stageTime295c(1)}
	a.Observe(started)
	cleared, foundCleared := a.Snapshot(id, 0)
	clearedJSON := a.SnapshotJSON(id, generation)

	old.CreatedAt = stageTime295c(2)
	a.Observe(old)
	current := stageEvent295c(t, id, 3, client.TaskStageEvent{StageID: "fresh", Status: client.StageStatusRunning})
	current.Generation, current.Attempt, current.LeaseID = generation, attempt, "new-lease"
	wrongLease := old
	wrongLease.Generation, wrongLease.Attempt = generation, attempt
	a.Observe(wrongLease)
	fenced, hadGhost := a.Snapshot(id, 0)
	a.Observe(current)
	require.True(t, hadOld)
	require.Equal(t, "orphan", before.CurrentStage)
	require.False(t, foundCleared)
	require.Equal(t, client.TaskStageSnapshot{}, cleared)
	require.Nil(t, clearedJSON)
	require.False(t, hadGhost)
	require.Equal(t, client.TaskStageSnapshot{}, fenced)
	got, found := a.Snapshot(id, 0)
	require.True(t, found)
	require.Equal(t, generation, got.Generation)
	require.Equal(t, attempt, got.Attempt)
	require.Equal(t, "fresh", got.CurrentStage)
	require.Len(t, got.Stages, 1)
	require.Equal(t, "fresh", got.Stages[0].StageID)
}

func testStageTaskQuota295c(t *testing.T) {
	a := NewTaskStageAggregator(1, 4)
	first := stageEvent295c(t, "first", 0, client.TaskStageEvent{StageID: "build", Status: client.StageStatusRunning})
	a.Observe(first)
	for _, id := range []string{"worker-a", "worker-b", "worker-c"} {
		// Even a stage-shaped payload is irrelevant when its type is not a stage.
		noise := first
		noise.TaskID, noise.Type = id, task.TaskEventTaskStarted
		a.Observe(noise)
	}
	retained, hadFirst := a.Snapshot(first.TaskID, 1)
	a.Observe(stageEvent295c(t, "second", 1, client.TaskStageEvent{StageID: "build", Status: client.StageStatusSucceeded}))
	require.True(t, hadFirst)
	require.Equal(t, first.TaskID, retained.TaskID)
	require.Len(t, retained.Stages, 1)
	require.Nil(t, a.SnapshotJSON(first.TaskID, 1))
	second, found := a.Snapshot("second", 1)
	require.True(t, found)
	require.Len(t, second.Stages, 1)
	require.Equal(t, client.StageStatusSucceeded, second.Stages[0].Status)
}

func testStageEntryQuota295c(t *testing.T) {
	a := NewTaskStageAggregator(1, 2)
	const id = "bounded"
	a.Observe(stageEvent295c(t, id, 0, client.TaskStageEvent{StageID: "old-running", Status: client.StageStatusRunning}))
	a.Observe(stageEvent295c(t, id, 1, client.TaskStageEvent{StageID: "retained", Status: client.StageStatusSucceeded}))
	before, hadBefore := a.Snapshot(id, 1)
	a.Observe(stageEvent295c(t, id, 2, client.TaskStageEvent{StageID: "tail", Status: client.StageStatusFailed}))
	require.True(t, hadBefore)
	require.Equal(t, "old-running", before.CurrentStage)
	got, found := a.Snapshot(id, 1)
	require.True(t, found)
	require.Equal(t, "tail", got.CurrentStage)
	require.Len(t, got.Stages, 2)
	require.Equal(t, "retained", got.Stages[0].StageID)
	require.Equal(t, "tail", got.Stages[1].StageID)
}

func testStageInvalidPayload295c(t *testing.T) {
	for _, tc := range []struct{ name, id, status, raw string }{
		{name: "malformed JSON", raw: "{"},
		{name: "wrong JSON shape", raw: "[]"},
		{name: "empty stage ID"},
		{name: "padded stage ID", id: " spaced "},
		{name: "non-ASCII stage ID", id: "编译"},
		{name: "oversize stage ID", id: strings.Repeat("x", 65)},
		{name: "disallowed stage ID character", id: "build/sub"},
		{name: "unknown status", id: "keep", status: "running"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := NewTaskStageAggregator(1, 4)
			first := stageEvent295c(t, "invalid", 0, client.TaskStageEvent{StageID: "keep", Status: client.StageStatusRunning})
			a.Observe(first)
			status := tc.status
			if status == "" {
				status = client.StageStatusRunning
			}
			bad := stageEvent295c(t, first.TaskID, 1, client.TaskStageEvent{StageID: tc.id, Status: status})
			if tc.raw != "" {
				bad.Payload = json.RawMessage(tc.raw)
			}
			a.Observe(bad)
			got, found := a.Snapshot(first.TaskID, 1)
			require.True(t, found)
			require.Equal(t, "keep", got.CurrentStage)
			require.Equal(t, first.CreatedAt, got.UpdatedAt)
			require.Equal(t, []client.TaskStageEntry{{StageID: "keep", Status: client.StageStatusRunning, StartedAt: first.CreatedAt, UpdatedAt: first.CreatedAt}}, got.Stages)
		})
	}
}

func TestTaskStageAggregatorSummaryUTF8(t *testing.T) {
	a := NewTaskStageAggregator(1, 4)
	prefix := strings.Repeat("阶", 170) + "a" // 511 bytes; the next rune cannot fit.
	ev := stageEvent295c(t, "summary", 0, client.TaskStageEvent{StageID: "build", Status: client.StageStatusRunning, Summary: prefix + "段tail"})
	a.Observe(ev)
	snap, found := a.Snapshot(ev.TaskID, 1)
	require.True(t, found)
	require.Len(t, snap.Stages, 1)
	summary := snap.Stages[0].Summary
	require.True(t, utf8.ValidString(summary))
	require.LessOrEqual(t, len(summary), 512)
	require.Equal(t, prefix, summary)
}

func TestSanitizeStageMetrics(t *testing.T) {
	validBoundary := strings.Repeat("阶", 21) + "x" // 64 bytes.
	invalid := map[string]float64{
		"": 100, string([]byte{255}): 100, strings.Repeat("阶", 22): 100,
		"!nan": math.NaN(), "!negative-inf": math.Inf(-1), "!positive-inf": math.Inf(1),
	}
	t.Run("filter and keep byte boundary", func(t *testing.T) {
		none := sanitizeStageMetrics(invalid)
		input := map[string]float64{validBoundary: 2, "with space": -1, "zero": 0}
		for k, v := range invalid {
			input[k] = v
		}
		got := sanitizeStageMetrics(input)
		require.Nil(t, none)
		require.Nil(t, sanitizeStageMetrics(nil))
		require.Equal(t, map[string]float64{validBoundary: 2, "with space": -1, "zero": 0}, got)
	})
	t.Run("first sixteen lexical keys", func(t *testing.T) {
		input, want := map[string]float64{}, map[string]float64{}
		for i := 21; i >= 0; i-- {
			key := fmt.Sprintf("metric-%02d", i)
			input[key] = float64(i)
			if i < 16 {
				want[key] = float64(i)
			}
		}
		input["!invalid-first"] = math.NaN()
		got := sanitizeStageMetrics(input)
		require.Equal(t, want, got)
		for range 24 {
			require.Equal(t, want, sanitizeStageMetrics(input))
		}
	})
}

func testStageSnapshotCopy295c(t *testing.T) {
	a := NewTaskStageAggregator(1, 4)
	first := stageEvent295c(t, "isolation", 0, client.TaskStageEvent{StageID: "build", Status: client.StageStatusRunning, Metrics: map[string]float64{"count": 1}})
	a.Observe(first)
	caller, found := a.Snapshot(first.TaskID, 1)
	require.True(t, found)
	require.Len(t, caller.Stages, 1)
	require.Contains(t, caller.Stages[0].Metrics, "count")
	caller.Stages[0].Metrics["count"] = -1
	caller.Stages[0].StageID = "caller-owned"
	raw := a.SnapshotJSON(first.TaskID, 1)
	require.True(t, json.Valid(raw))
	raw[0] = '!'
	fresh, found := a.Snapshot(first.TaskID, 1)
	require.True(t, found)
	require.Len(t, fresh.Stages, 1)
	require.Equal(t, "build", fresh.Stages[0].StageID)
	require.Equal(t, map[string]float64{"count": 1}, fresh.Stages[0].Metrics)
	require.True(t, json.Valid(a.SnapshotJSON(first.TaskID, 1)))

	update := stageEvent295c(t, first.TaskID, 1, client.TaskStageEvent{StageID: "build", Status: client.StageStatusSucceeded, Metrics: map[string]float64{"count": 2}})
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 32 {
			a.Observe(update)
		}
	})
	t.Cleanup(wg.Wait)
	for range 32 {
		decoded, ok := a.Snapshot(first.TaskID, 1)
		require.True(t, ok)
		require.Len(t, decoded.Stages, 1)
		decoded.Stages[0].Metrics["count"] = -2
		require.True(t, json.Valid(a.SnapshotJSON(first.TaskID, 1)))
	}
	wg.Wait()
	final, found := a.Snapshot(first.TaskID, 1)
	require.True(t, found)
	require.Len(t, final.Stages, 1)
	require.Equal(t, map[string]float64{"count": 2}, final.Stages[0].Metrics)
	require.Equal(t, map[string]float64{"count": 1}, fresh.Stages[0].Metrics, "a later write must not mutate a retained snapshot")
}

type stageActorClient295c struct{ *gentask.TaskActor }

func (c stageActorClient295c) WorkerDead(ctx context.Context, _ string, req *task.WorkerDeadReq) (*task.WorkerDeadResp, error) {
	return c.OnWorkerDead(ctx, req)
}

func newStageServer295c(t *testing.T) (*Server, string, string) {
	t.Helper()
	clock := func() time.Time { return stageTime295c(0) }
	run := model.RunRef{RunID: "stage-run-295c"}
	owner := model.OwnerRef{Namespace: "test", Kind: "workflow", ID: run.RunID, SubID: "build"}
	id := model.TaskID(owner, 1)
	actor := gentask.NewTaskActor(gentask.Options{Clock: clock, ReminderScheduler: journalReminder293c{}})
	actor.SetID(id)
	actor.SetStateManager(actorrt.NewMemStateManager())
	tasks := stageActorClient295c{actor}
	srv, err := New(Config{PublicAddr: "127.0.0.1:0", DevMode: true, Clock: clock, Tasks: tasks})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })

	submitted, err := tasks.SubmitTask(t.Context(), &task.SubmitTaskReq{
		Spec:     model.TaskSpec{TaskID: id, Owner: owner, Executor: "test.executor", Generation: 1, Run: &run, Payload: json.RawMessage(`{}`)},
		IssuedAt: clock(), SubmitDeadline: clock().Add(time.Minute),
	})
	require.NoError(t, err)
	require.True(t, submitted.Accepted, submitted.Reason)
	bound, err := tasks.BindLease(t.Context(), &task.BindLeaseReq{
		TaskID: id, Generation: 1, Attempt: 1, LeaseID: "lease-1", LeaseKey: "stage-lease-key", ProcessID: "worker-1", AppID: "worker",
	})
	require.NoError(t, err)
	require.True(t, bound.Accepted)
	started, err := tasks.StartExecution(t.Context(), &task.StartExecutionReq{TaskID: id, Generation: 1, Attempt: 1, LeaseID: "lease-1"})
	require.NoError(t, err)
	require.True(t, started.Accepted)
	require.Equal(t, model.TaskStatusRunning, started.Status)
	_, err = srv.Runs().AttachTasks(t.Context(), run, owner.Namespace, []string{id})
	require.NoError(t, err)
	return srv, id, "/api/v1/runs/" + run.RunID + "/topology"
}

func stageTopologyNode295c(t *testing.T, srv *Server, path, id string) client.TopologyNode {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.PublicHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var topology client.RunTopologyResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &topology))
	require.Len(t, topology.Nodes, 1)
	node := topology.Nodes[0]
	require.False(t, node.Planned)
	require.Equal(t, id, node.TaskID)
	require.Equal(t, uint64(1), node.Generation)
	require.Equal(t, uint64(1), node.Attempt)
	return node
}

func testStageEmitMalformed295c(t *testing.T) {
	for _, tc := range []struct{ name, raw string }{
		{"invalid JSON syntax", "{"},
		{"valid JSON with invalid stage shape", "[]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, id, path := newStageServer295c(t)
			require.Empty(t, stageTopologyNode295c(t, srv, path, id).StageSnapshot)
			bad := stageEvent295c(t, id, 0, client.TaskStageEvent{})
			bad.Payload = json.RawMessage(tc.raw)
			emitErr := srv.EmitTaskEvent(t.Context(), bad)
			rejected := stageTopologyNode295c(t, srv, path, id)
			valid := stageEvent295c(t, id, 1, client.TaskStageEvent{StageID: "after-invalid", Status: client.StageStatusRunning})
			require.NoError(t, srv.EmitTaskEvent(t.Context(), valid))
			logs, found := srv.ListTaskEvents(id, 1, 1)
			require.True(t, found)
			require.Len(t, logs.Events, 1)
			require.Equal(t, valid.EventID, logs.Events[0].EventID)
			projected := stageTopologyNode295c(t, srv, path, id)
			require.NoError(t, emitErr)
			require.Empty(t, rejected.StageSnapshot)
			var got client.TaskStageSnapshot
			require.NoError(t, json.Unmarshal(projected.StageSnapshot, &got))
			require.Equal(t, "after-invalid", got.CurrentStage)
			require.Len(t, got.Stages, 1)
			require.Equal(t, valid.CreatedAt, got.Stages[0].UpdatedAt)
		})
	}
}

func testStageTopology295c(t *testing.T) {
	srv, id, path := newStageServer295c(t)
	require.Empty(t, stageTopologyNode295c(t, srv, path, id).StageSnapshot)
	first := stageEvent295c(t, id, 0, client.TaskStageEvent{StageID: "build", Status: client.StageStatusRunning, Metrics: map[string]float64{"count": 1}})
	// Observe must see the normalized buffer output, including its clock-derived timestamp.
	first.TaskID, first.Type, first.CreatedAt = " "+id+" ", " nib.task.stage ", time.Time{}
	require.NoError(t, srv.EmitTaskEvent(t.Context(), first))
	duplicate := stageEvent295c(t, id, 1, client.TaskStageEvent{StageID: "duplicate", Status: client.StageStatusFailed})
	duplicate.EventID = first.EventID
	require.NoError(t, srv.EmitTaskEvent(t.Context(), duplicate))
	stale := stageEvent295c(t, id, 2, client.TaskStageEvent{StageID: "wrong-lease", Status: client.StageStatusFailed})
	stale.LeaseID = "wrong-lease"
	require.NoError(t, srv.EmitTaskEvent(t.Context(), stale))
	logs, found := srv.ListTaskEvents(id, 1, 0)
	require.True(t, found)
	require.Len(t, logs.Events, 1)
	require.Equal(t, "nib.task.stage", logs.Events[0].Type)
	require.Equal(t, stageTime295c(0), logs.Events[0].CreatedAt)
	node := stageTopologyNode295c(t, srv, path, id)
	expected := client.TaskStageSnapshot{TaskID: id, Generation: 1, Attempt: 1, CurrentStage: "build", UpdatedAt: stageTime295c(0),
		Stages: []client.TaskStageEntry{{StageID: "build", Status: "RUNNING", StartedAt: stageTime295c(0), UpdatedAt: stageTime295c(0), Metrics: map[string]float64{"count": 1}}},
	}
	var retained client.TaskStageSnapshot
	require.NoError(t, json.Unmarshal(node.StageSnapshot, &retained))
	require.Equal(t, expected, retained)
	node.StageSnapshot[0] = '!'
	requireStageTopologyConcurrent295c(t, srv, path, expected)
	require.Equal(t, expected, retained)
}

func requireStageTopologyConcurrent295c(t *testing.T, srv *Server, path string, before client.TaskStageSnapshot) {
	t.Helper()
	update := stageEvent295c(t, before.TaskID, 3, client.TaskStageEvent{StageID: "build", Status: client.StageStatusSucceeded, Metrics: map[string]float64{"count": 2}, FinishedAt: stageTime295c(3)})
	after := before
	after.UpdatedAt = update.CreatedAt
	after.Stages = []client.TaskStageEntry{{StageID: "build", Status: "SUCCEEDED", StartedAt: stageTime295c(0), FinishedAt: update.CreatedAt, UpdatedAt: update.CreatedAt, Metrics: map[string]float64{"count": 2}}}

	emitResult := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Go(func() { emitResult <- srv.EmitTaskEvent(t.Context(), update) })
	t.Cleanup(wg.Wait)
	for range 16 {
		var got client.TaskStageSnapshot
		node := stageTopologyNode295c(t, srv, path, before.TaskID)
		require.NoError(t, json.Unmarshal(node.StageSnapshot, &got))
		if got.UpdatedAt.Equal(before.UpdatedAt) {
			require.Equal(t, before, got)
		} else {
			require.Equal(t, after, got)
		}
	}
	require.NoError(t, <-emitResult)
	var final client.TaskStageSnapshot
	node := stageTopologyNode295c(t, srv, path, before.TaskID)
	require.NoError(t, json.Unmarshal(node.StageSnapshot, &final))
	require.Equal(t, after, final)
}

func TestTaskStageIngestOrder(t *testing.T) {
	t.Run("delayed stage attempt before retry start", testStageRetryStartIngestOrder295c)
	t.Run("overlapping RUNNING then SUCCEEDED", testStageUpdateIngestOrder295c)
}

func pauseFirstTaskEventAppend295c(srv *Server) (paused <-chan struct{}, release func()) {
	pausedCh := make(chan struct{})
	releaseCh := make(chan struct{})
	var mu sync.Mutex
	claimed := false
	srv.afterTaskEventAppend = func() {
		mu.Lock()
		first := !claimed
		if first {
			claimed = true
		}
		mu.Unlock()
		if !first {
			return
		}
		close(pausedCh)
		<-releaseCh
	}
	var releaseOnce sync.Once
	return pausedCh, func() {
		releaseOnce.Do(func() { close(releaseCh) })
	}
}

func waitForOrTimeout295c(t *testing.T, result <-chan error) (finished bool) {
	t.Helper()
	select {
	case err := <-result:
		require.NoError(t, err)
		return true
	case <-time.After(100 * time.Millisecond):
		return false
	}
}

func testStageRetryStartIngestOrder295c(t *testing.T) {
	srv, id, path := newStageServer295c(t)
	oldStage := stageEvent295c(t, id, 0, client.TaskStageEvent{StageID: "ghost", Status: client.StageStatusRunning})
	retryStart := task.TaskEvent{
		TaskID: id, Generation: 1, Attempt: 2, LeaseID: "lease-2",
		EventID: "retry-start", Type: task.TaskEventTaskStarted, CreatedAt: stageTime295c(1),
	}
	paused, release := pauseFirstTaskEventAppend295c(srv)
	t.Cleanup(release)

	oldResult := make(chan error, 1)
	go func() { oldResult <- srv.EmitTaskEvent(t.Context(), oldStage) }()
	<-paused

	retryResult := make(chan error, 1)
	go func() { retryResult <- srv.EmitTaskEvent(t.Context(), retryStart) }()
	retryFinished := waitForOrTimeout295c(t, retryResult)
	release()
	require.NoError(t, <-oldResult)
	if !retryFinished {
		require.NoError(t, <-retryResult)
	}

	logs, found := srv.ListTaskEvents(id, 1, 0)
	require.True(t, found)
	require.Len(t, logs.Events, 1)
	require.Equal(t, uint64(2), logs.Events[0].Attempt)
	require.Equal(t, task.TaskEventTaskStarted, logs.Events[0].Type)
	require.Empty(t, stageTopologyNode295c(t, srv, path, id).StageSnapshot)

	lateStage := stageEvent295c(t, id, 2, client.TaskStageEvent{StageID: "late", Status: client.StageStatusRunning})
	lateStage.Attempt = 1
	require.NoError(t, srv.EmitTaskEvent(t.Context(), lateStage))
	logs, found = srv.ListTaskEvents(id, 1, 0)
	require.True(t, found)
	require.Len(t, logs.Events, 1)
	require.Empty(t, stageTopologyNode295c(t, srv, path, id).StageSnapshot)
}

func testStageUpdateIngestOrder295c(t *testing.T) {
	srv, id, path := newStageServer295c(t)
	running := stageEvent295c(t, id, 0, client.TaskStageEvent{StageID: "build", Status: client.StageStatusRunning})
	succeeded := stageEvent295c(t, id, 1, client.TaskStageEvent{StageID: "build", Status: client.StageStatusSucceeded, FinishedAt: stageTime295c(1)})
	paused, release := pauseFirstTaskEventAppend295c(srv)
	t.Cleanup(release)

	runningResult := make(chan error, 1)
	go func() { runningResult <- srv.EmitTaskEvent(t.Context(), running) }()
	<-paused

	succeededResult := make(chan error, 1)
	go func() { succeededResult <- srv.EmitTaskEvent(t.Context(), succeeded) }()
	succeededFinished := waitForOrTimeout295c(t, succeededResult)
	release()
	require.NoError(t, <-runningResult)
	if !succeededFinished {
		require.NoError(t, <-succeededResult)
	}

	var final client.TaskStageSnapshot
	require.NoError(t, json.Unmarshal(stageTopologyNode295c(t, srv, path, id).StageSnapshot, &final))
	require.Len(t, final.Stages, 1)
	require.Equal(t, "build", final.Stages[0].StageID)
	require.Equal(t, client.StageStatusSucceeded, final.Stages[0].Status)
}

func TestTaskStageInvalidFirstStageDoesNotEvict(t *testing.T) {
	a := NewTaskStageAggregator(1, 4)
	first := stageEvent295c(t, "active", 0, client.TaskStageEvent{StageID: "build", Status: client.StageStatusRunning})
	a.Observe(first)
	before, found := a.Snapshot(first.TaskID, 1)
	require.True(t, found)
	for _, payload := range []json.RawMessage{
		json.RawMessage(`{"stage_id":"verify","status":"running"}`),
		json.RawMessage(`{`),
		json.RawMessage(`{"stage_id":"","status":"RUNNING"}`),
	} {
		bad := stageEvent295c(t, "other", 1, client.TaskStageEvent{})
		bad.Payload = payload
		a.Observe(bad)
		require.Nil(t, a.SnapshotJSON(bad.TaskID, 1))
		a.mu.Lock()
		_, tracked := a.tasks[bad.TaskID]
		a.mu.Unlock()
		require.False(t, tracked, "an invalid first stage must not allocate a bucket")
		after, found := a.Snapshot(first.TaskID, 1)
		require.True(t, found, "an ignored event must not evict another task")
		require.Equal(t, before, after)
	}

	malformed := stageEvent295c(t, first.TaskID, 2, client.TaskStageEvent{})
	malformed.Attempt = 2
	malformed.LeaseID = "lease-2"
	malformed.Payload = json.RawMessage(`{"stage_id":"verify","status":"running"}`)
	a.Observe(malformed)
	_, found = a.Snapshot(first.TaskID, 0)
	require.False(t, found, "a newer attempt must clear stale stages even when its body is invalid")
	require.Nil(t, a.SnapshotJSON(first.TaskID, 1))
}

func TestTaskStageMalformedStagePreservesHistoryJSON(t *testing.T) {
	srv, id, path := newStageServer295c(t)
	bad := stageEvent295c(t, id, 0, client.TaskStageEvent{})
	bad.Payload = json.RawMessage(`{`)
	require.NoError(t, srv.EmitTaskEvent(t.Context(), bad))
	good := stageEvent295c(t, id, 1, client.TaskStageEvent{StageID: "build", Status: client.StageStatusRunning})
	require.NoError(t, srv.EmitTaskEvent(t.Context(), good))

	rec := httptest.NewRecorder()
	srv.PublicHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/tasks/"+id+"/events", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var response task.ListTaskEventsResp
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	require.Len(t, response.Events, 2)
	require.Equal(t, bad.EventID, response.Events[0].EventID)
	require.Nil(t, response.Events[0].Payload)
	require.Equal(t, good.EventID, response.Events[1].EventID)
	require.Equal(t, good.Payload, response.Events[1].Payload)

	var snapshot client.TaskStageSnapshot
	require.NoError(t, json.Unmarshal(stageTopologyNode295c(t, srv, path, id).StageSnapshot, &snapshot))
	require.Len(t, snapshot.Stages, 1)
	require.Equal(t, "build", snapshot.Stages[0].StageID)
}

func TestTaskStageUnencodableTimestampIgnored(t *testing.T) {
	srv, id, path := newStageServer295c(t)
	first := stageEvent295c(t, id, 0, client.TaskStageEvent{StageID: "build", Status: client.StageStatusRunning})
	require.NoError(t, srv.EmitTaskEvent(t.Context(), first))
	for i, field := range []string{"started_at", "finished_at"} {
		bad := stageEvent295c(t, id, i+1, client.TaskStageEvent{})
		bad.EventID = "unencodable-" + field
		bad.Payload = json.RawMessage(`{"stage_id":"verify","status":"RUNNING","` + field + `":"2026-12-28T12:00:00+24:00"}`)
		require.NoError(t, srv.EmitTaskEvent(t.Context(), bad))
		var after client.TaskStageSnapshot
		require.NoError(t, json.Unmarshal(stageTopologyNode295c(t, srv, path, id).StageSnapshot, &after))
		require.Len(t, after.Stages, 1)
		require.Equal(t, "build", after.Stages[0].StageID)
	}
	good := stageEvent295c(t, id, 3, client.TaskStageEvent{StageID: "verify", Status: client.StageStatusRunning})
	require.NoError(t, srv.EmitTaskEvent(t.Context(), good))
	var final client.TaskStageSnapshot
	require.NoError(t, json.Unmarshal(stageTopologyNode295c(t, srv, path, id).StageSnapshot, &final))
	require.Len(t, final.Stages, 2)
	require.Equal(t, "verify", final.Stages[1].StageID)

	newer := stageEvent295c(t, id, 4, client.TaskStageEvent{})
	newer.Attempt = 2
	newer.LeaseID = "lease-2"
	newer.Payload = json.RawMessage(`{"stage_id":"verify","status":"RUNNING","started_at":"2026-12-28T12:00:00+24:00"}`)
	require.NoError(t, srv.EmitTaskEvent(t.Context(), newer))
	require.Empty(t, stageTopologyNode295c(t, srv, path, id).StageSnapshot)
}

func TestTaskStageMalformedWireUTF8(t *testing.T) {
	t.Run("invalid metric key does not collide", func(t *testing.T) {
		srv, id, path := newStageServer295c(t)
		ev := stageEvent295c(t, id, 0, client.TaskStageEvent{})
		raw := append([]byte(`{"stage_id":"build","status":"RUNNING","metrics":{"`+"\uFFFD"+`":1,"`), 0xff)
		raw = append(raw, []byte(`":99,"count":3}}`)...)
		ev.Payload = raw
		require.NoError(t, srv.EmitTaskEvent(t.Context(), ev))
		var snapshot client.TaskStageSnapshot
		require.NoError(t, json.Unmarshal(stageTopologyNode295c(t, srv, path, id).StageSnapshot, &snapshot))
		require.Len(t, snapshot.Stages, 1)
		require.Equal(t, map[string]float64{"\uFFFD": 1, "count": 3}, snapshot.Stages[0].Metrics)
	})
	t.Run("summary normalizes before truncating", func(t *testing.T) {
		srv, id, path := newStageServer295c(t)
		ev := stageEvent295c(t, id, 0, client.TaskStageEvent{})
		prefix := strings.Repeat("a", 506)
		raw := append([]byte(`{"stage_id":"build","status":"RUNNING","summary":"`+prefix), 0xfe, 0xff)
		raw = append(raw, []byte(`段"}`)...)
		ev.Payload = raw
		require.NoError(t, srv.EmitTaskEvent(t.Context(), ev))
		var snapshot client.TaskStageSnapshot
		require.NoError(t, json.Unmarshal(stageTopologyNode295c(t, srv, path, id).StageSnapshot, &snapshot))
		require.Len(t, snapshot.Stages, 1)
		require.Equal(t, prefix+"\uFFFD段", snapshot.Stages[0].Summary)
		require.Len(t, snapshot.Stages[0].Summary, 512)
	})
	t.Run("escaped strings and nested unknown fields", func(t *testing.T) {
		srv, id, path := newStageServer295c(t)
		ev := stageEvent295c(t, id, 0, client.TaskStageEvent{})
		raw := append([]byte(`{"extra":{"a":[1,{"b":"x\"y"}]},"status":"RUNNING","metrics":{"a":1,"b":2},"summary":"esc \" \\ \u0041 \ud83d\ude00 \n `), 0xff)
		raw = append(raw, []byte(`","stage_id":"build"}`)...)
		ev.Payload = raw
		require.NoError(t, srv.EmitTaskEvent(t.Context(), ev))
		var snapshot client.TaskStageSnapshot
		require.NoError(t, json.Unmarshal(stageTopologyNode295c(t, srv, path, id).StageSnapshot, &snapshot))
		require.Len(t, snapshot.Stages, 1)
		require.Equal(t, "esc \" \\ A 😀 \n \uFFFD", snapshot.Stages[0].Summary)
		require.Equal(t, map[string]float64{"a": 1, "b": 2}, snapshot.Stages[0].Metrics)
	})
}
