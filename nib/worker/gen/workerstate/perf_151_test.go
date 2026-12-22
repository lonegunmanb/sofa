package workerstate

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"testing"

	domain "github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain"
)

const perf151LedgerSize = 4096

var (
	perf151PingSink         *domain.CheckPingResp
	perf151ReserveSink      *domain.BeginReserveResp
	perf151PauseSink        *domain.ControlResp
	perf151PauseHandoffSink domain.PauseHandoffResult
)

func seedPerf151Actor(tb testing.TB, ledgerLimit int) *TaskWorkerActor {
	tb.Helper()
	actor, err := NewMachine("uuid-p1", 1, ledgerLimit)
	if err != nil {
		tb.Fatalf("NewMachine: %v", err)
	}
	tb.Cleanup(actor.Close)
	ctx := context.Background()
	for i := 0; i < ledgerLimit; i++ {
		resp, err := actor.OnBeginReserve(ctx, perf151ReserveReq(i))
		if err != nil {
			tb.Fatalf("seed reserve %d: %v", i, err)
		}
		if resp.Outcome != domain.ReserveAccepted {
			tb.Fatalf("seed reserve %d outcome = %q", i, resp.Outcome)
		}
		commit, err := actor.OnCommitLaunch(ctx, &domain.CommitLaunchReq{ProcessID: "uuid-p1", Key: resp.Key})
		if err != nil {
			tb.Fatalf("seed commit %d: %v", i, err)
		}
		if commit.Outcome != domain.CommitAccepted {
			tb.Fatalf("seed commit %d outcome = %q", i, commit.Outcome)
		}
		settle, err := actor.OnSettleActive(ctx, &domain.SettleActiveReq{ProcessID: "uuid-p1", Key: resp.Key})
		if err != nil {
			tb.Fatalf("seed settle %d: %v", i, err)
		}
		if settle.Outcome != domain.SettleCompleted {
			tb.Fatalf("seed settle %d outcome = %q", i, settle.Outcome)
		}
	}
	return actor
}

func perf151ReserveReq(i int) *domain.BeginReserveReq {
	return &domain.BeginReserveReq{
		ProcessID:         "uuid-p1",
		LeaseID:           fmt.Sprintf("perf-lease-%d", i),
		TaskID:            fmt.Sprintf("perf-task-%d", i),
		Generation:        1,
		Attempt:           uint64(i + 1),
		ExecutorSupported: true,
	}
}

func runPerf151ReserveCommitSettle(tb testing.TB, actor *TaskWorkerActor, i int) {
	tb.Helper()
	runPerf151CompletionCycle(tb, actor, perf151LedgerSize+i)
}

func runPerf151CompletionCycle(tb testing.TB, actor *TaskWorkerActor, idx int) {
	tb.Helper()
	ctx := context.Background()
	resp, err := actor.OnBeginReserve(ctx, perf151ReserveReq(idx))
	if err != nil {
		tb.Fatalf("reserve %d: %v", idx, err)
	}
	if resp.Outcome != domain.ReserveAccepted {
		tb.Fatalf("reserve %d outcome = %q", idx, resp.Outcome)
	}
	perf151ReserveSink = resp
	commit, err := actor.OnCommitLaunch(ctx, &domain.CommitLaunchReq{ProcessID: "uuid-p1", Key: resp.Key})
	if err != nil {
		tb.Fatalf("commit %d: %v", idx, err)
	}
	if commit.Outcome != domain.CommitAccepted {
		tb.Fatalf("commit %d outcome = %q", idx, commit.Outcome)
	}
	settle, err := actor.OnSettleActive(ctx, &domain.SettleActiveReq{ProcessID: "uuid-p1", Key: resp.Key})
	if err != nil {
		tb.Fatalf("settle %d: %v", idx, err)
	}
	if settle.Outcome != domain.SettleCompleted {
		tb.Fatalf("settle %d outcome = %q", idx, settle.Outcome)
	}
}

func runPerf151PauseCycle(tb testing.TB, actor *TaskWorkerActor, idx int) {
	tb.Helper()
	ctx := context.Background()
	req := perf151ReserveReq(idx)
	resp, err := actor.OnBeginReserve(ctx, req)
	if err != nil {
		tb.Fatalf("pause reserve %d: %v", idx, err)
	}
	if resp.Outcome != domain.ReserveAccepted {
		tb.Fatalf("pause reserve %d outcome = %q", idx, resp.Outcome)
	}
	commit, err := actor.OnCommitLaunch(ctx, &domain.CommitLaunchReq{ProcessID: "uuid-p1", Key: resp.Key})
	if err != nil {
		tb.Fatalf("pause commit %d: %v", idx, err)
	}
	if commit.Outcome != domain.CommitAccepted {
		tb.Fatalf("pause commit %d outcome = %q", idx, commit.Outcome)
	}
	paused, err := actor.OnRequestPause(ctx, &domain.ControlReq{
		ProcessID: "uuid-p1", LeaseID: req.LeaseID, TaskID: req.TaskID, Generation: req.Generation, Attempt: req.Attempt,
	})
	if err != nil {
		tb.Fatalf("pause request %d: %v", idx, err)
	}
	if paused.Outcome != domain.ControlMatched {
		tb.Fatalf("pause request %d outcome = %q", idx, paused.Outcome)
	}
	checkpoint, err := actor.OnRecordPauseCheckpoint(ctx, &domain.RecordPauseCheckpointReq{
		ProcessID: "uuid-p1", Key: resp.Key, PauseEpoch: paused.PauseEpoch, Accepted: true,
	})
	if err != nil {
		tb.Fatalf("pause checkpoint %d: %v", idx, err)
	}
	if checkpoint.Outcome != domain.CheckpointRecorded {
		tb.Fatalf("pause checkpoint %d outcome = %q", idx, checkpoint.Outcome)
	}
	settle, err := actor.OnSettleActive(ctx, &domain.SettleActiveReq{ProcessID: "uuid-p1", Key: resp.Key})
	if err != nil {
		tb.Fatalf("pause settle %d: %v", idx, err)
	}
	if settle.Outcome != domain.SettleCompleted || settle.Handoff == nil || !settle.Handoff.Accepted {
		tb.Fatalf("pause settle %d outcome=%q handoff=%+v", idx, settle.Outcome, settle.Handoff)
	}
}

func seedPerf151PauseActor(tb testing.TB, ledgerLimit int) *TaskWorkerActor {
	tb.Helper()
	actor, err := NewMachine("uuid-p1", 1, ledgerLimit)
	if err != nil {
		tb.Fatalf("NewMachine: %v", err)
	}
	tb.Cleanup(actor.Close)
	for i := 0; i < ledgerLimit; i++ {
		runPerf151PauseCycle(tb, actor, i)
	}
	return actor
}

func runPerf151FailedPauseCycle(tb testing.TB, actor *TaskWorkerActor, idx int) {
	tb.Helper()
	ctx := context.Background()
	req := perf151ReserveReq(idx)
	resp, err := actor.OnBeginReserve(ctx, req)
	if err != nil {
		tb.Fatalf("failed pause reserve %d: %v", idx, err)
	}
	if resp.Outcome != domain.ReserveAccepted {
		tb.Fatalf("failed pause reserve %d outcome = %q", idx, resp.Outcome)
	}
	commit, err := actor.OnCommitLaunch(ctx, &domain.CommitLaunchReq{ProcessID: "uuid-p1", Key: resp.Key})
	if err != nil {
		tb.Fatalf("failed pause commit %d: %v", idx, err)
	}
	if commit.Outcome != domain.CommitAccepted {
		tb.Fatalf("failed pause commit %d outcome = %q", idx, commit.Outcome)
	}
	paused, err := actor.OnRequestPause(ctx, &domain.ControlReq{
		ProcessID: "uuid-p1", LeaseID: req.LeaseID, TaskID: req.TaskID, Generation: req.Generation, Attempt: req.Attempt,
	})
	if err != nil {
		tb.Fatalf("failed pause request %d: %v", idx, err)
	}
	if paused.Outcome != domain.ControlMatched {
		tb.Fatalf("failed pause request %d outcome = %q", idx, paused.Outcome)
	}
	checkpoint, err := actor.OnRecordPauseCheckpoint(ctx, &domain.RecordPauseCheckpointReq{
		ProcessID: "uuid-p1", Key: resp.Key, PauseEpoch: paused.PauseEpoch, Accepted: false,
		ErrReason: "checkpoint failed",
	})
	if err != nil {
		tb.Fatalf("failed checkpoint %d: %v", idx, err)
	}
	if checkpoint.Outcome != domain.CheckpointRecorded {
		tb.Fatalf("failed checkpoint %d outcome = %q", idx, checkpoint.Outcome)
	}
	settle, err := actor.OnSettleActive(ctx, &domain.SettleActiveReq{ProcessID: "uuid-p1", Key: resp.Key})
	if err != nil {
		tb.Fatalf("failed pause settle %d: %v", idx, err)
	}
	if settle.Outcome != domain.SettleSuppressed || settle.Handoff == nil || settle.Handoff.Accepted || settle.Handoff.HTTPStatus != domain.HTTPStatusBadGateway {
		tb.Fatalf("failed pause settle %d outcome=%q handoff=%+v", idx, settle.Outcome, settle.Handoff)
	}
}

func seedPerf151FailedPauseActor(tb testing.TB, ledgerLimit int) *TaskWorkerActor {
	tb.Helper()
	actor, err := NewMachine("uuid-p1", 1, ledgerLimit)
	if err != nil {
		tb.Fatalf("NewMachine: %v", err)
	}
	tb.Cleanup(actor.Close)
	for i := 0; i < ledgerLimit; i++ {
		runPerf151FailedPauseCycle(tb, actor, i)
	}
	return actor
}

func runPerf151FailedPauseReplay(tb testing.TB, actor *TaskWorkerActor, idx int) {
	tb.Helper()
	ctx := context.Background()
	req := perf151ReserveReq(idx)
	resp, err := actor.OnBeginReserve(ctx, req)
	if err != nil {
		tb.Fatalf("replay reserve %d: %v", idx, err)
	}
	if resp.Outcome != domain.ReserveAccepted {
		tb.Fatalf("replay reserve %d outcome = %q", idx, resp.Outcome)
	}
	commit, err := actor.OnCommitLaunch(ctx, &domain.CommitLaunchReq{ProcessID: "uuid-p1", Key: resp.Key})
	if err != nil {
		tb.Fatalf("replay commit %d: %v", idx, err)
	}
	if commit.Outcome != domain.CommitAccepted {
		tb.Fatalf("replay commit %d outcome = %q", idx, commit.Outcome)
	}
	paused, err := actor.OnRequestPause(ctx, &domain.ControlReq{
		ProcessID: "uuid-p1", LeaseID: req.LeaseID, TaskID: req.TaskID, Generation: req.Generation, Attempt: req.Attempt,
	})
	if err != nil {
		tb.Fatalf("replay pause request %d: %v", idx, err)
	}
	if paused.Outcome != domain.ControlMatched {
		tb.Fatalf("replay pause request %d outcome = %q", idx, paused.Outcome)
	}
	checkpoint, err := actor.OnRecordPauseCheckpoint(ctx, &domain.RecordPauseCheckpointReq{
		ProcessID: "uuid-p1", Key: resp.Key, PauseEpoch: paused.PauseEpoch, Accepted: false,
		ErrReason: "checkpoint failed",
	})
	if err != nil {
		tb.Fatalf("replay failed checkpoint %d: %v", idx, err)
	}
	if checkpoint.Outcome != domain.CheckpointRecorded {
		tb.Fatalf("replay failed checkpoint %d outcome = %q", idx, checkpoint.Outcome)
	}
	settle, err := actor.OnSettleActive(ctx, &domain.SettleActiveReq{ProcessID: "uuid-p1", Key: resp.Key})
	if err != nil {
		tb.Fatalf("replay settle %d: %v", idx, err)
	}
	if settle.Outcome != domain.SettleSuppressed || settle.Handoff == nil || settle.Handoff.Accepted || settle.Handoff.HTTPStatus != domain.HTTPStatusBadGateway {
		tb.Fatalf("replay settle %d outcome=%q handoff=%+v", idx, settle.Outcome, settle.Handoff)
	}
}

func replay151ExpectedOrder(limit int, targets []int) []int {
	order := make([]int, limit)
	for i := range order {
		order[i] = i
	}
	for _, target := range targets {
		idx := slices.Index(order, target)
		if idx <= 0 {
			panic(fmt.Sprintf("replay target %d is not a retained non-head key (idx=%d)", target, idx))
		}
		order = append(append(order[:idx:idx], order[idx+1:]...), target)
	}
	return order
}

func BenchmarkWorkerState_CheckPing_4096(b *testing.B) {
	actor := seedPerf151Actor(b, perf151LedgerSize)
	ctx := context.Background()
	req := &domain.CheckPingReq{ProcessID: "uuid-p1"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp, err := actor.OnCheckPing(ctx, req)
		if err != nil {
			b.Fatalf("check ping: %v", err)
		}
		perf151PingSink = resp
	}
}

func BenchmarkWorkerState_ReserveCommitSettle_4096(b *testing.B) {
	actor := seedPerf151Actor(b, perf151LedgerSize)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		runPerf151ReserveCommitSettle(b, actor, i)
	}
}

func BenchmarkWorkerState_ReservePauseSettle_4096(b *testing.B) {
	actor := seedPerf151PauseActor(b, perf151LedgerSize)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		runPerf151PauseCycle(b, actor, perf151LedgerSize+i)
	}
}

func BenchmarkWorkerState_ReplayFailedPause_4096(b *testing.B) {
	actor := seedPerf151FailedPauseActor(b, perf151LedgerSize)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		target := 1 + (i % (perf151LedgerSize - 1))
		runPerf151FailedPauseReplay(b, actor, target)
	}
}

func totalAllocBytesPerOp(runs int, fn func(i int)) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for i := 0; i < runs; i++ {
		fn(i)
	}
	runtime.ReadMemStats(&after)
	if after.TotalAlloc <= before.TotalAlloc {
		return 0
	}
	return (after.TotalAlloc - before.TotalAlloc) / uint64(runs)
}

func TestWorkerState151_AllocationCeilings(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 4096-entry allocation ceiling test in short mode")
	}
	const (
		pingBytesCeiling   = 256 * 1024
		pingAllocsCeiling  = 64
		cycleBytesCeiling  = 1024 * 1024
		cycleAllocsCeiling = 512
		measureRuns        = 8
	)

	t.Run("OnCheckPing", func(t *testing.T) {
		actor := seedPerf151Actor(t, perf151LedgerSize)
		ctx := context.Background()
		req := &domain.CheckPingReq{ProcessID: "uuid-p1"}
		call := func() {
			resp, err := actor.OnCheckPing(ctx, req)
			if err != nil {
				t.Fatalf("check ping: %v", err)
			}
			perf151PingSink = resp
		}
		allocs := testing.AllocsPerRun(measureRuns, call)
		if allocs > pingAllocsCeiling {
			t.Fatalf("OnCheckPing allocations = %.1f/op, want <= %d", allocs, pingAllocsCeiling)
		}
		bytesPerOp := totalAllocBytesPerOp(measureRuns, func(int) { call() })
		if bytesPerOp > pingBytesCeiling {
			t.Fatalf("OnCheckPing bytes = %d B/op, want <= %d B/op", bytesPerOp, pingBytesCeiling)
		}
		t.Logf("OnCheckPing allocs=%.1f/op bytes=%d B/op", allocs, bytesPerOp)
	})

	t.Run("ReserveCommitSettle", func(t *testing.T) {
		actor := seedPerf151Actor(t, perf151LedgerSize)
		var next int
		call := func() {
			runPerf151ReserveCommitSettle(t, actor, next)
			next++
		}
		allocs := testing.AllocsPerRun(measureRuns, call)
		if allocs > cycleAllocsCeiling {
			t.Fatalf("reserve/commit/settle allocations = %.1f/op, want <= %d", allocs, cycleAllocsCeiling)
		}
		bytesPerOp := totalAllocBytesPerOp(measureRuns, func(int) { call() })
		if bytesPerOp > cycleBytesCeiling {
			t.Fatalf("reserve/commit/settle bytes = %d B/op, want <= %d B/op", bytesPerOp, cycleBytesCeiling)
		}
		t.Logf("reserve/commit/settle allocs=%.1f/op bytes=%d B/op", allocs, bytesPerOp)
	})
}

func TestWorkerState151_SaturatedCompletionPreservesOldestFirst(t *testing.T) {
	const limit = 4
	actor := seedPerf151Actor(t, limit)
	runPerf151CompletionCycle(t, actor, limit)
	ctrl, dom := actor.Snapshot()
	want := []string{"lease:perf-lease-1", "lease:perf-lease-2", "lease:perf-lease-3", "lease:perf-lease-4"}
	if len(ctrl.CompletedOrder) != limit {
		t.Fatalf("CompletedOrder len = %d, want %d (%v)", len(ctrl.CompletedOrder), limit, ctrl.CompletedOrder)
	}
	for i, key := range want {
		if ctrl.CompletedOrder[i] != key {
			t.Fatalf("CompletedOrder[%d] = %q, want %q (%v)", i, ctrl.CompletedOrder[i], key, ctrl.CompletedOrder)
		}
	}
	retained := dom.Completed.RetainedKeys()
	if len(retained) != limit {
		t.Fatalf("RetainedKeys len = %d, want %d (%v)", len(retained), limit, retained)
	}
	for i, key := range want {
		if retained[i] != key {
			t.Fatalf("RetainedKeys[%d] = %q, want %q (%v)", i, retained[i], key, retained)
		}
	}
	if dom.Completed.Matches("uuid-p1", "perf-lease-0", domain.AttemptIdentity{TaskID: "perf-task-0", Generation: 1, Attempt: 1}) {
		t.Fatalf("evicted oldest completion still matched")
	}
	if !dom.Completed.Matches("uuid-p1", "perf-lease-1", domain.AttemptIdentity{TaskID: "perf-task-1", Generation: 1, Attempt: 2}) {
		t.Fatalf("retained oldest completion no longer matched")
	}
	if !dom.Completed.Matches("uuid-p1", "perf-lease-4", domain.AttemptIdentity{TaskID: "perf-task-4", Generation: 1, Attempt: 5}) {
		t.Fatalf("newest completion not matched")
	}
}

func TestWorkerState151_SaturatedPauseLedgerPreservesOldestFirstAndLookup(t *testing.T) {
	const limit = 3
	actor := seedPerf151PauseActor(t, limit)
	runPerf151PauseCycle(t, actor, limit)
	runPerf151PauseCycle(t, actor, limit+1)
	_, dom := actor.Snapshot()
	if len(dom.PauseHandoffs.Entries) != limit {
		t.Fatalf("pause entries len = %d, want %d (%v)", len(dom.PauseHandoffs.Entries), limit, dom.PauseHandoffs.Entries)
	}
	for i, offset := range []int{2, 3, 4} {
		entry := dom.PauseHandoffs.Entries[i]
		wantLease := fmt.Sprintf("perf-lease-%d", offset)
		if entry.Key.LeaseID != wantLease || !entry.Result.Accepted || entry.Result.HTTPStatus != domain.HTTPStatusOK {
			t.Fatalf("entry[%d] = %+v, want lease %q accepted", i, entry, wantLease)
		}
	}
	ctx := context.Background()
	for idx := 0; idx <= 4; idx++ {
		req := perf151ReserveReq(idx)
		resp, err := actor.OnRequestPause(ctx, &domain.ControlReq{
			ProcessID: "uuid-p1", LeaseID: req.LeaseID, TaskID: req.TaskID, Generation: req.Generation, Attempt: req.Attempt,
		})
		if err != nil {
			t.Fatalf("lookup pause %d: %v", idx, err)
		}
		want := domain.ControlNotFound
		if idx >= 2 {
			want = domain.ControlRetained
		}
		if resp.Outcome != want {
			t.Fatalf("pause lookup %d outcome = %q, want %q", idx, resp.Outcome, want)
		}
		if want == domain.ControlRetained {
			if resp.Retained == nil || !resp.Retained.Accepted || resp.Retained.HTTPStatus != domain.HTTPStatusOK {
				t.Fatalf("pause lookup %d retained = %+v", idx, resp.Retained)
			}
		}
	}
}

func TestWorkerState151_SaturatedSteadyStateAllocationsDoNotScale(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping saturated ledger steady-state scaling test in short mode")
	}
	const (
		smallLimit  = 64
		largeLimit  = 4096
		measureRuns = 128
	)
	measure := func(t *testing.T, seed func(testing.TB, int) *TaskWorkerActor, cycle func(testing.TB, *TaskWorkerActor, int), limit int) (float64, uint64) {
		t.Helper()
		actor := seed(t, limit)
		next := limit
		call := func() {
			cycle(t, actor, next)
			next++
		}
		allocs := testing.AllocsPerRun(measureRuns, call)
		bytesPerOp := totalAllocBytesPerOp(measureRuns, func(int) { call() })
		return allocs, bytesPerOp
	}
	assertFlat := func(t *testing.T, label string, smallAllocs, largeAllocs float64, smallBytes, largeBytes uint64) {
		t.Helper()
		t.Logf("%s saturated steady state: small allocs=%.1f bytes=%d B/op; large allocs=%.1f bytes=%d B/op",
			label, smallAllocs, smallBytes, largeAllocs, largeBytes)
		allocsLimit := smallAllocs*2 + 16
		bytesLimit := smallBytes*3 + 8192
		if largeAllocs > allocsLimit {
			t.Fatalf("%s allocs/op scaled with ledger size: small=%.1f large=%.1f want <= %.1f", label, smallAllocs, largeAllocs, allocsLimit)
		}
		if largeBytes > bytesLimit {
			t.Fatalf("%s bytes/op scaled with ledger size: small=%d large=%d want <= %d", label, smallBytes, largeBytes, bytesLimit)
		}
	}
	t.Run("Completed", func(t *testing.T) {
		smallAllocs, smallBytes := measure(t, seedPerf151Actor, runPerf151CompletionCycle, smallLimit)
		largeAllocs, largeBytes := measure(t, seedPerf151Actor, runPerf151CompletionCycle, largeLimit)
		assertFlat(t, "completed", smallAllocs, largeAllocs, smallBytes, largeBytes)
	})
	t.Run("PauseFIFO", func(t *testing.T) {
		smallAllocs, smallBytes := measure(t, seedPerf151PauseActor, runPerf151PauseCycle, smallLimit)
		largeAllocs, largeBytes := measure(t, seedPerf151PauseActor, runPerf151PauseCycle, largeLimit)
		assertFlat(t, "pause", smallAllocs, largeAllocs, smallBytes, largeBytes)
	})
}

func TestWorkerState151_CommitLaunchRemovesRetainedNonHeadPauseHandoff(t *testing.T) {
	const limit = 4
	actor := seedPerf151FailedPauseActor(t, limit)
	ctx := context.Background()
	req := perf151ReserveReq(1)
	resp, err := actor.OnBeginReserve(ctx, req)
	if err != nil {
		t.Fatalf("reserve replay: %v", err)
	}
	if resp.Outcome != domain.ReserveAccepted {
		t.Fatalf("reserve replay outcome = %q", resp.Outcome)
	}
	commit, err := actor.OnCommitLaunch(ctx, &domain.CommitLaunchReq{ProcessID: "uuid-p1", Key: resp.Key})
	if err != nil {
		t.Fatalf("commit replay: %v", err)
	}
	if commit.Outcome != domain.CommitAccepted {
		t.Fatalf("commit replay outcome = %q", commit.Outcome)
	}
	_, dom := actor.Snapshot()
	if len(dom.PauseHandoffs.Entries) != limit-1 {
		t.Fatalf("pause entries len = %d, want %d (%+v)", len(dom.PauseHandoffs.Entries), limit-1, dom.PauseHandoffs.Entries)
	}
	for i, wantIdx := range []int{0, 2, 3} {
		got := dom.PauseHandoffs.Entries[i]
		wantLease := fmt.Sprintf("perf-lease-%d", wantIdx)
		if got.Key.LeaseID != wantLease || got.Result.Accepted {
			t.Fatalf("entry[%d] = %+v, want failed handoff for %q", i, got, wantLease)
		}
	}
	removedKey := domain.PauseHandoffKey{
		ProcessID: "uuid-p1", LeaseID: req.LeaseID, TaskID: req.TaskID, Generation: req.Generation, Attempt: req.Attempt,
	}
	if _, ok := dom.PauseHandoffs.Lookup(removedKey); ok {
		t.Fatalf("replayed non-head handoff %+v was not removed", removedKey)
	}
	fuzzyRemoved := removedKey
	fuzzyRemoved.Attempt = 0
	if _, ok := dom.PauseHandoffs.Lookup(fuzzyRemoved); ok {
		t.Fatalf("removed handoff %+v remained fuzzily lookupable", fuzzyRemoved)
	}
}

func TestWorkerState151_SaturatedFailedCheckpointReplayDoesNotScale(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping saturated failed-checkpoint replay scaling test in short mode")
	}
	const (
		smallLimit  = 64
		largeLimit  = 4096
		measureRuns = 128
		replayCount = 96
	)
	measure := func(t *testing.T, limit int) (float64, uint64, *TaskWorkerActor, []int) {
		t.Helper()
		actor := seedPerf151FailedPauseActor(t, limit)
		next := 0
		call := func() {
			target := 1 + (next % (limit - 1))
			next++
			runPerf151FailedPauseReplay(t, actor, target)
		}
		allocs := testing.AllocsPerRun(measureRuns, call)
		bytesPerOp := totalAllocBytesPerOp(measureRuns, func(int) { call() })
		targets := make([]int, next)
		for i := range targets {
			targets[i] = 1 + (i % (limit - 1))
		}
		return allocs, bytesPerOp, actor, targets
	}
	verifyOrder := func(t *testing.T, actor *TaskWorkerActor, limit int, targets []int) {
		t.Helper()
		_, dom := actor.Snapshot()
		wantOrder := replay151ExpectedOrder(limit, targets)
		if len(dom.PauseHandoffs.Entries) != limit {
			t.Fatalf("pause entries len = %d, want %d", len(dom.PauseHandoffs.Entries), limit)
		}
		for i, entry := range dom.PauseHandoffs.Entries {
			wantLease := fmt.Sprintf("perf-lease-%d", wantOrder[i])
			if entry.Key.LeaseID != wantLease || entry.Result.Accepted || entry.Result.HTTPStatus != domain.HTTPStatusBadGateway {
				t.Fatalf("entry[%d] = %+v, want failed handoff for %q", i, entry, wantLease)
			}
		}
		samples := []int{wantOrder[0], wantOrder[len(wantOrder)/2], wantOrder[len(wantOrder)-1]}
		for _, idx := range samples {
			key := domain.PauseHandoffKey{
				ProcessID: "uuid-p1", LeaseID: fmt.Sprintf("perf-lease-%d", idx),
				TaskID: fmt.Sprintf("perf-task-%d", idx), Generation: 1, Attempt: uint64(idx + 1),
			}
			res, ok := dom.PauseHandoffs.Lookup(key)
			if !ok || res.Accepted || res.HTTPStatus != domain.HTTPStatusBadGateway {
				t.Fatalf("exact lookup %d = (%+v,%v), want failed handoff", idx, res, ok)
			}
			fuzzy := key
			fuzzy.Attempt = 0
			res, ok = dom.PauseHandoffs.Lookup(fuzzy)
			if !ok || res.Accepted || res.HTTPStatus != domain.HTTPStatusBadGateway {
				t.Fatalf("fuzzy lookup %d = (%+v,%v), want failed handoff", idx, res, ok)
			}
		}
		missing := domain.PauseHandoffKey{
			ProcessID: "uuid-p1", LeaseID: "perf-lease-missing", TaskID: "perf-task-missing", Generation: 1, Attempt: 1,
		}
		if _, ok := dom.PauseHandoffs.Lookup(missing); ok {
			t.Fatalf("missing key unexpectedly retained")
		}
	}
	t.Run("ReplayAllocationScaling", func(t *testing.T) {
		smallAllocs, smallBytes, smallActor, smallTargets := measure(t, smallLimit)
		largeAllocs, largeBytes, largeActor, largeTargets := measure(t, largeLimit)
		t.Logf("failed-checkpoint replay scaling: small allocs=%.1f bytes=%d B/op; large allocs=%.1f bytes=%d B/op",
			smallAllocs, smallBytes, largeAllocs, largeBytes)
		allocsLimit := smallAllocs*2 + 16
		bytesLimit := smallBytes*3 + 8192
		if largeAllocs > allocsLimit {
			t.Fatalf("replay allocs/op scaled with ledger size: small=%.1f large=%.1f want <= %.1f", smallAllocs, largeAllocs, allocsLimit)
		}
		if largeBytes > bytesLimit {
			t.Fatalf("replay bytes/op scaled with ledger size: small=%d large=%d want <= %d", smallBytes, largeBytes, bytesLimit)
		}
		verifyOrder(t, smallActor, smallLimit, smallTargets)
		verifyOrder(t, largeActor, largeLimit, largeTargets)
	})
	t.Run("RetainedOrderAfterReplay", func(t *testing.T) {
		actor := seedPerf151FailedPauseActor(t, smallLimit)
		targets := make([]int, 0, replayCount)
		for i := 0; i < replayCount; i++ {
			target := 1 + (i % (smallLimit - 1))
			targets = append(targets, target)
			runPerf151FailedPauseReplay(t, actor, target)
		}
		verifyOrder(t, actor, smallLimit, targets)
		ctx := context.Background()
		for _, idx := range []int{0, 1, smallLimit / 2, smallLimit - 1} {
			req := perf151ReserveReq(idx)
			resp, err := actor.OnRequestPause(ctx, &domain.ControlReq{
				ProcessID: "uuid-p1", LeaseID: req.LeaseID, TaskID: req.TaskID, Generation: req.Generation, Attempt: req.Attempt,
			})
			if err != nil {
				t.Fatalf("retained pause request %d: %v", idx, err)
			}
			if resp.Outcome != domain.ControlRetained || resp.Retained == nil || resp.Retained.Accepted || resp.Retained.HTTPStatus != domain.HTTPStatusBadGateway {
				t.Fatalf("retained pause request %d outcome=%q retained=%+v", idx, resp.Outcome, resp.Retained)
			}
		}
	})
}

func TestWorkerState151_SaturatedPauseLookupFuzzyFormsAndExactMiss(t *testing.T) {
	const limit = perf151LedgerSize
	actor := seedPerf151PauseActor(t, limit)
	ctx := context.Background()
	assertRetained := func(t *testing.T, label string, req *domain.ControlReq) {
		t.Helper()
		resp, err := actor.OnRequestPause(ctx, req)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if resp.Outcome != domain.ControlRetained || resp.Retained == nil || !resp.Retained.Accepted || resp.Retained.HTTPStatus != domain.HTTPStatusOK {
			t.Fatalf("%s outcome=%q retained=%+v, want retained accepted", label, resp.Outcome, resp.Retained)
		}
	}
	assertMissing := func(t *testing.T, label string, req *domain.ControlReq) {
		t.Helper()
		resp, err := actor.OnRequestPause(ctx, req)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if resp.Outcome != domain.ControlNotFound || resp.Retained != nil {
			t.Fatalf("%s outcome=%q retained=%+v, want not found", label, resp.Outcome, resp.Retained)
		}
	}
	for _, idx := range []int{0, limit / 2, limit - 1} {
		req := perf151ReserveReq(idx)
		assertRetained(t, fmt.Sprintf("lease fence hit %d", idx), &domain.ControlReq{
			ProcessID: "uuid-p1", LeaseID: req.LeaseID, TaskID: req.TaskID, Generation: req.Generation,
		})
		assertRetained(t, fmt.Sprintf("attempt fence hit %d", idx), &domain.ControlReq{
			ProcessID: "uuid-p1", TaskID: req.TaskID, Generation: req.Generation, Attempt: req.Attempt,
		})
		assertRetained(t, fmt.Sprintf("exact hit %d", idx), &domain.ControlReq{
			ProcessID: "uuid-p1", LeaseID: req.LeaseID, TaskID: req.TaskID, Generation: req.Generation, Attempt: req.Attempt,
		})
		assertMissing(t, fmt.Sprintf("exact miss %d", idx), &domain.ControlReq{
			ProcessID: "uuid-p1", LeaseID: req.LeaseID, TaskID: req.TaskID, Generation: req.Generation, Attempt: req.Attempt + 100000,
		})
	}
	assertMissing(t, "lease fence miss", &domain.ControlReq{
		ProcessID: "uuid-p1", LeaseID: "perf-lease-missing", TaskID: "perf-task-missing", Generation: 1,
	})
	assertMissing(t, "attempt fence miss", &domain.ControlReq{
		ProcessID: "uuid-p1", TaskID: "perf-task-missing", Generation: 1, Attempt: 7,
	})
	assertMissing(t, "exact miss without fences", &domain.ControlReq{
		ProcessID: "uuid-p1", LeaseID: "perf-lease-missing", TaskID: "perf-task-missing", Generation: 1,
	})
	_, dom := actor.Snapshot()
	if len(dom.PauseHandoffs.Entries) != limit {
		t.Fatalf("read-only pause lookups changed retained entries: len=%d want %d", len(dom.PauseHandoffs.Entries), limit)
	}
}

func BenchmarkWorkerState_PauseLookup_ExactMiss(b *testing.B) {
	benchmarkPerf151PauseLookup(b, func(size int) *domain.ControlReq {
		return &domain.ControlReq{
			ProcessID: "uuid-p1", LeaseID: "perf-lease-missing", TaskID: "perf-task-missing", Generation: 1, Attempt: 7,
		}
	}, domain.ControlNotFound)
}

func BenchmarkWorkerState_PauseLookup_PartialFenceLeaseHit(b *testing.B) {
	benchmarkPerf151PauseLookup(b, func(size int) *domain.ControlReq {
		idx := size / 2
		return &domain.ControlReq{
			ProcessID:  "uuid-p1",
			LeaseID:    fmt.Sprintf("perf-lease-%d", idx),
			TaskID:     fmt.Sprintf("perf-task-%d", idx),
			Generation: 1,
		}
	}, domain.ControlRetained)
}

func BenchmarkWorkerState_PauseLookup_PartialFenceAttemptHit(b *testing.B) {
	benchmarkPerf151PauseLookup(b, func(size int) *domain.ControlReq {
		idx := size / 2
		return &domain.ControlReq{
			ProcessID:  "uuid-p1",
			TaskID:     fmt.Sprintf("perf-task-%d", idx),
			Generation: 1,
			Attempt:    uint64(idx + 1),
		}
	}, domain.ControlRetained)
}

func benchmarkPerf151PauseLookup(b *testing.B, reqFor func(size int) *domain.ControlReq, want domain.ControlOutcome) {
	b.Helper()
	for _, size := range []int{64, perf151LedgerSize} {
		b.Run(fmt.Sprintf("size_%d", size), func(b *testing.B) {
			actor := seedPerf151PauseActor(b, size)
			ctx := context.Background()
			req := reqFor(size)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				resp, err := actor.OnRequestPause(ctx, req)
				if err != nil {
					b.Fatalf("pause lookup: %v", err)
				}
				if resp.Outcome != want {
					b.Fatalf("pause lookup outcome = %q, want %q", resp.Outcome, want)
				}
				perf151PauseSink = resp
			}
		})
	}
}

func perf151PauseHandoffKey(limit int) domain.PauseHandoffKey {
	idx := limit / 2
	return domain.PauseHandoffKey{
		ProcessID:  "uuid-p1",
		LeaseID:    fmt.Sprintf("perf-lease-%d", idx),
		TaskID:     fmt.Sprintf("perf-task-%d", idx),
		Generation: 1,
		Attempt:    uint64(idx + 1),
	}
}

// TestWorkerState151_LivePauseLookupDoesNotCloneLedger proves the live pause
// completion lookup uses the narrow read-only actor query instead of cloning
// the full control/domain projections, so its allocations stay flat as the
// retained pause-handoff ledger grows from 64 to 4,096 entries.
func TestWorkerState151_LivePauseLookupDoesNotCloneLedger(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping saturated live pause lookup allocation test in short mode")
	}
	const small = 64
	smallActor := seedPerf151PauseActor(t, small)
	largeActor := seedPerf151PauseActor(t, perf151LedgerSize)

	smallKey := perf151PauseHandoffKey(small)
	largeKey := perf151PauseHandoffKey(perf151LedgerSize)
	verify := func(tb testing.TB, actor *TaskWorkerActor, key domain.PauseHandoffKey) {
		tb.Helper()
		result, processID, ok := actor.LookupPauseHandoff(key)
		if !ok {
			tb.Fatalf("LookupPauseHandoff(%+v) not found", key)
		}
		if !result.Accepted || result.HTTPStatus != domain.HTTPStatusOK {
			tb.Fatalf("LookupPauseHandoff result = %+v, want accepted OK", result)
		}
		if processID != "uuid-p1" {
			tb.Fatalf("LookupPauseHandoff processID = %q, want uuid-p1", processID)
		}
	}
	verify(t, smallActor, smallKey)
	verify(t, largeActor, largeKey)

	smallAllocs := testing.AllocsPerRun(50, func() {
		result, _, _ := smallActor.LookupPauseHandoff(smallKey)
		perf151PauseHandoffSink = result
	})
	largeAllocs := testing.AllocsPerRun(50, func() {
		result, _, _ := largeActor.LookupPauseHandoff(largeKey)
		perf151PauseHandoffSink = result
	})
	smallBytes := totalAllocBytesPerOp(50, func(int) {
		result, _, _ := smallActor.LookupPauseHandoff(smallKey)
		perf151PauseHandoffSink = result
	})
	largeBytes := totalAllocBytesPerOp(50, func(int) {
		result, _, _ := largeActor.LookupPauseHandoff(largeKey)
		perf151PauseHandoffSink = result
	})
	if largeAllocs > smallAllocs*2+16 {
		t.Fatalf("live pause lookup allocs scale with ledger: 64=%v 4096=%v", smallAllocs, largeAllocs)
	}
	if largeBytes > smallBytes*3+8192 {
		t.Fatalf("live pause lookup bytes scale with ledger: 64=%d 4096=%d", smallBytes, largeBytes)
	}
	if largeBytes > 64*1024 {
		t.Fatalf("live pause lookup bytes at 4096 handoffs = %d, want <= 64 KiB (no full snapshot clone)", largeBytes)
	}
}

func BenchmarkWorkerState_LivePauseLookup(b *testing.B) {
	for _, size := range []int{64, perf151LedgerSize} {
		b.Run(fmt.Sprintf("size_%d", size), func(b *testing.B) {
			actor := seedPerf151PauseActor(b, size)
			key := perf151PauseHandoffKey(size)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				result, _, _ := actor.LookupPauseHandoff(key)
				perf151PauseHandoffSink = result
			}
		})
	}
}
