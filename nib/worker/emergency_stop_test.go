package worker

import (
	"context"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/llmproxy"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTaskWorker_EmergencyStopHarnessFirstAndNonBlocking(t *testing.T) {
	ready := make(chan struct{})
	releaseExec := make(chan struct{})
	var releaseOnce sync.Once
	unblockExec := func() { releaseOnce.Do(func() { close(releaseExec) }) }
	t.Cleanup(unblockExec)

	cleanupStarted := make(chan struct{})
	releaseCleanup := make(chan struct{})
	var cleanupOnce sync.Once
	unblockCleanup := func() { cleanupOnce.Do(func() { close(releaseCleanup) }) }
	t.Cleanup(unblockCleanup)
	cleanupDone := make(chan struct{})

	var mu sync.Mutex
	events := make([]string, 0, 4)
	record := func(ev string) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	exec := testExec(func(_ context.Context, _ executor.AssignedTask, _ executor.Runtime) (executor.Outcome, error) {
		close(ready)
		<-releaseExec
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	tasks := &fakeTasks{}
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, tasks, exec, func(opts *Options) {
		opts.EmergencyHarnessKiller = func(context.Context) int {
			record("harness")
			return 1
		}
		opts.EmergencyWorkloadCleanup = func(ctx context.Context) int {
			record("cleanup")
			close(cleanupStarted)
			select {
			case <-releaseCleanup:
			case <-ctx.Done():
			}
			close(cleanupDone)
			return 1
		}
	})

	rec := postJSON(t, w.Handler(), "/start_task", startTaskRequest("proc-1", "task-estop", "lease-estop"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	select {
	case <-ready:
	case <-time.After(3 * time.Second):
		t.Fatal("task did not start")
	}

	started := time.Now()
	resp := w.EmergencyStop(t.Context(), EmergencyStopReq{Reason: "runaway tokens"})
	elapsed := time.Since(started)

	assert.Less(t, elapsed, 300*time.Millisecond, "E-Stop must not wait for slow container cleanup")
	assert.True(t, resp.Accepted)
	assert.Equal(t, 1, resp.KilledLeases)
	assert.Equal(t, 1, resp.KilledHarness)
	assert.Contains(t, resp.KilledTaskIDs, "task-estop")
	assert.Zero(t, w.ActiveTasks(), "active slots must drop to zero immediately")

	mu.Lock()
	first := events[0]
	mu.Unlock()
	assert.Equal(t, "harness", first, "harness kill must precede workload cleanup")

	select {
	case <-cleanupStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("async cleanup never started")
	}
	select {
	case <-cleanupDone:
		t.Fatal("E-Stop returned only after cleanup completed; cleanup must run asynchronously")
	default:
	}

	unblockExec()
	w.Stop()
	assert.Zero(t, tasks.completeCount(), "E-Stop must never settle/complete the task")
	tasks.mu.Lock()
	checkpointCount := len(tasks.checkpoints)
	tasks.mu.Unlock()
	assert.Zero(t, checkpointCount, "E-Stop must never persist a checkpoint")

	unblockCleanup()
	select {
	case <-cleanupDone:
	case <-time.After(3 * time.Second):
		t.Fatal("cleanup did not finish after release")
	}
}

func TestTaskWorker_EmergencyStopRevokesActiveLLMProxy(t *testing.T) {
	socketRoot := shortWorkerLLMProxySocketRoot(t)
	ready := make(chan workerLLMProxyRun, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)

	exec := testExec(func(_ context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		attempt, ok := rt.LLMProxy().(*llmproxy.Attempt)
		if !ok || attempt == nil {
			return executor.Outcome{}, assert.AnError
		}
		ready <- workerLLMProxyRun{attempt: attempt, token: attempt.VirtualToken()}
		<-release
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	upstreams := []llmproxy.Upstream{{
		Host:       workerLLMProxyUpstream,
		BaseURL:    "https://" + workerLLMProxyUpstream,
		SecretName: "llm",
	}}
	w, tasks := newWorkerLLMProxyTestWorker(t, exec, upstreams, socketRoot, 1)

	rec := postJSON(t, w.Handler(), "/start_task", workerLLMProxyStartRequest("task-llm-estop", "lease-llm-estop", 1))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	run := awaitWorkerLLMProxyValue(t, ready)

	started := time.Now()
	resp := w.EmergencyStop(t.Context(), EmergencyStopReq{Reason: "runaway"})
	elapsed := time.Since(started)
	assert.Less(t, elapsed, 300*time.Millisecond)
	assert.True(t, resp.Accepted)
	assert.Empty(t, run.attempt.VirtualToken(), "E-Stop must immediately revoke the active LLM proxy token")
	_, statErr := os.Stat(run.attempt.SocketPath())
	assert.True(t, os.IsNotExist(statErr), "E-Stop must immediately close the LLM proxy listener, got err=%v", statErr)

	require.Eventually(t, func() bool {
		_, statErr := os.Stat(run.attempt.SocketPath())
		return os.IsNotExist(statErr)
	}, 3*time.Second, 10*time.Millisecond)

	unblock()
	assert.Zero(t, tasks.completeCount())
}

func TestTaskWorker_HeartbeatEmergencyStopSelfCleansOnceAndResets(t *testing.T) {
	var killerCalls atomic.Int64
	var cleanupCalls atomic.Int64
	reg := &fakeRegistry{
		heartbeat: func(call int, _ *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
			switch call {
			case 0:
				return &registry.HeartbeatResp{Status: registry.StatusHealthy, EmergencyStop: true, EmergencyStopReason: "estop"}, nil
			case 1:
				return &registry.HeartbeatResp{Status: registry.StatusHealthy, EmergencyStop: true}, nil
			case 2:
				return &registry.HeartbeatResp{Status: registry.StatusHealthy, EmergencyStop: false}, nil
			default:
				return &registry.HeartbeatResp{Status: registry.StatusHealthy, EmergencyStop: true, EmergencyStopReason: "estop-2"}, nil
			}
		},
	}
	exec := testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	w := newTestWorkerWithOptions(t, reg, &fakeTasks{}, exec, func(opts *Options) {
		opts.EmergencyHarnessKiller = func(context.Context) int {
			killerCalls.Add(1)
			return 0
		}
		opts.EmergencyWorkloadCleanup = func(context.Context) int {
			cleanupCalls.Add(1)
			return 0
		}
	})

	for i := 0; i < 4; i++ {
		require.NoError(t, w.heartbeatOnce(t.Context()))
	}
	assert.Equal(t, int64(2), killerCalls.Load(), "heartbeat E-Stop must self-clean once per latch transition")
	require.Eventually(t, func() bool {
		return cleanupCalls.Load() == 2
	}, 2*time.Second, 10*time.Millisecond)
}

func TestTaskWorker_EmergencyStopRejectsQueuedStartTaskAndOneShotAdmission(t *testing.T) {
	exec := testExec(func(_ context.Context, _ executor.AssignedTask, _ executor.Runtime) (executor.Outcome, error) {
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	tasks := &fakeTasks{}
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, tasks, exec, func(opts *Options) {
		opts.EmergencyHarnessKiller = func(context.Context) int { return 0 }
	})

	resp := w.EmergencyStop(t.Context(), EmergencyStopReq{Reason: "operator stop", Generation: 7})
	require.True(t, resp.Accepted)
	require.Equal(t, uint64(7), resp.Generation)
	require.True(t, w.EmergencyStopActive())

	rec := postJSON(t, w.Handler(), "/start_task", startTaskRequest("proc-1", "task-after-estop", "lease-after-estop"))
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "EMERGENCY_STOP")
	assert.Zero(t, w.ActiveTasks(), "a queued start_task must not claim a slot while E-Stop is active")

	_, _, err := w.BeginOneShotWorkload(t.Context())
	require.ErrorIs(t, err, ErrEmergencyStop, "one-shot action/trap admission must be fenced while E-Stop is active")
}

func TestTaskWorker_EmergencyStopCancelsOneShotOnlyAfterHarnessKill(t *testing.T) {
	killerEntered := make(chan struct{})
	releaseKiller := make(chan struct{})
	var releaseOnce sync.Once
	unblockKiller := func() { releaseOnce.Do(func() { close(releaseKiller) }) }
	t.Cleanup(unblockKiller)

	exec := testExec(func(_ context.Context, _ executor.AssignedTask, _ executor.Runtime) (executor.Outcome, error) {
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, exec, func(opts *Options) {
		opts.EmergencyHarnessKiller = func(context.Context) int {
			close(killerEntered)
			<-releaseKiller
			return 1
		}
	})

	workCtx, release, err := w.BeginOneShotWorkload(t.Context())
	require.NoError(t, err)
	defer release()

	done := make(chan EmergencyStopResp, 1)
	go func() { done <- w.EmergencyStop(t.Context(), EmergencyStopReq{Reason: "stop", Generation: 3}) }()
	select {
	case <-killerEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("harness killer was not invoked")
	}
	select {
	case <-workCtx.Done():
		t.Fatal("one-shot workload cancellation must not be woken before the harness tree kill returns")
	default:
	}
	unblockKiller()
	select {
	case resp := <-done:
		assert.True(t, resp.Accepted)
		assert.Equal(t, 1, resp.KilledHarness)
	case <-time.After(3 * time.Second):
		t.Fatal("EmergencyStop did not return")
	}
	select {
	case <-workCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("one-shot workload context was not cancelled after the harness kill")
	}
}

func TestTaskWorker_EmergencyStopDuplicateGenerationIsIdempotentAndResumeResetsCache(t *testing.T) {
	ready := make(chan struct{})
	releaseExec := make(chan struct{})
	var releaseOnce sync.Once
	unblockExec := func() { releaseOnce.Do(func() { close(releaseExec) }) }
	t.Cleanup(unblockExec)

	var killerCalls atomic.Int64
	var cleanupCalls atomic.Int64
	cleanupDone := make(chan struct{}, 4)
	exec := testExec(func(_ context.Context, _ executor.AssignedTask, _ executor.Runtime) (executor.Outcome, error) {
		close(ready)
		<-releaseExec
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, exec, func(opts *Options) {
		opts.EmergencyHarnessKiller = func(context.Context) int {
			killerCalls.Add(1)
			return 1
		}
		opts.EmergencyWorkloadCleanup = func(context.Context) int {
			cleanupCalls.Add(1)
			cleanupDone <- struct{}{}
			return 1
		}
	})

	rec := postJSON(t, w.Handler(), "/start_task", startTaskRequest("proc-1", "task-dup", "lease-dup"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	select {
	case <-ready:
	case <-time.After(3 * time.Second):
		t.Fatal("task did not start")
	}

	first := w.EmergencyStop(t.Context(), EmergencyStopReq{Reason: "first", Generation: 7})
	require.True(t, first.Accepted)
	require.Equal(t, uint64(7), first.Generation)
	require.Equal(t, 1, first.KilledLeases)
	require.Equal(t, []string{"task-dup"}, first.KilledTaskIDs)
	require.Equal(t, 1, first.KilledHarness)
	select {
	case <-cleanupDone:
	case <-time.After(2 * time.Second):
		t.Fatal("first cleanup never ran")
	}

	duplicate := w.EmergencyStop(t.Context(), EmergencyStopReq{Reason: "retry", Generation: 7})
	assert.Equal(t, first, duplicate, "a duplicate same-generation E-Stop must return the cached confirmation without re-running work")
	assert.Equal(t, int64(1), killerCalls.Load())
	assert.Equal(t, int64(1), cleanupCalls.Load())

	stale := w.EmergencyStop(t.Context(), EmergencyStopReq{Reason: "late stale", Generation: 5})
	assert.True(t, stale.Stale)
	assert.Equal(t, uint64(7), stale.Generation)

	require.NoError(t, w.applyHeartbeatResponse(t.Context(), &registry.HeartbeatResp{
		Status:                  registry.StatusHealthy,
		EmergencyStop:           false,
		EmergencyStopGeneration: 8,
	}))
	assert.False(t, w.EmergencyStopActive(), "a Resume heartbeat at the newer generation must clear the admission fence")

	fresh := w.EmergencyStop(t.Context(), EmergencyStopReq{Reason: "second", Generation: 8})
	require.True(t, fresh.Accepted)
	assert.False(t, fresh.Stale)
	assert.Equal(t, uint64(8), fresh.Generation)
	select {
	case <-cleanupDone:
	case <-time.After(2 * time.Second):
		t.Fatal("fresh-generation cleanup never ran")
	}
	assert.Equal(t, int64(2), killerCalls.Load())
	assert.Equal(t, int64(2), cleanupCalls.Load())
	unblockExec()
	w.Stop()
}

func TestTaskWorker_EmergencyStopDelayedCleanupNeverRemovesResumedResources(t *testing.T) {
	cleanupStarted := make(chan struct{})
	releaseCleanup := make(chan struct{})
	var releaseOnce sync.Once
	unblockCleanup := func() { releaseOnce.Do(func() { close(releaseCleanup) }) }
	t.Cleanup(unblockCleanup)
	cleanupDone := make(chan struct{})

	var mu sync.Mutex
	owned := map[string]uint64{"old-only": 1, "reused-name": 1}
	var planCalls atomic.Int64
	var fallbackCalls atomic.Int64

	w := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	}), func(opts *Options) {
		opts.EmergencyHarnessKiller = func(context.Context) int { return 0 }
		opts.EmergencyWorkloadCleanup = func(context.Context) int {
			fallbackCalls.Add(1)
			return 0
		}
		opts.EmergencyWorkloadCleanupPlan = func() func(context.Context) int {
			planCalls.Add(1)
			mu.Lock()
			captured := make(map[string]uint64, len(owned))
			for name, seq := range owned {
				captured[name] = seq
			}
			mu.Unlock()
			return func(context.Context) int {
				close(cleanupStarted)
				<-releaseCleanup
				removed := 0
				for name, seq := range captured {
					mu.Lock()
					if owned[name] == seq {
						delete(owned, name)
						removed++
					}
					mu.Unlock()
				}
				close(cleanupDone)
				return removed
			}
		}
	})

	resp := w.EmergencyStop(t.Context(), EmergencyStopReq{Reason: "first", Generation: 7})
	require.True(t, resp.Accepted)
	select {
	case <-cleanupStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("generation-scoped cleanup plan did not start")
	}

	// Simulate Resume observing a clear heartbeat and allocating new resources while phase two
	// is still blocked on the old runtime teardown. The recreated container reuses a name but
	// gets a newer ownership sequence.
	require.NoError(t, w.applyHeartbeatResponse(t.Context(), &registry.HeartbeatResp{
		Status:                  registry.StatusHealthy,
		EmergencyStop:           false,
		EmergencyStopGeneration: 8,
	}))
	assert.False(t, w.EmergencyStopActive())
	func() {
		mu.Lock()
		defer mu.Unlock()
		owned["reused-name"] = 2
		owned["fresh-only"] = 1
	}()

	workCtx, release, err := w.BeginOneShotWorkload(t.Context())
	require.NoError(t, err, "resumed worker must admit fresh work while old cleanup is still draining")
	require.NoError(t, workCtx.Err())
	release()

	unblockCleanup()
	select {
	case <-cleanupDone:
	case <-time.After(3 * time.Second):
		t.Fatal("delayed cleanup did not finish")
	}

	mu.Lock()
	defer mu.Unlock()
	assert.NotContains(t, owned, "old-only", "captured old handles must be removed")
	assert.Equal(t, uint64(2), owned["reused-name"], "a same-name resource recreated after Resume must survive stale cleanup")
	assert.Equal(t, uint64(1), owned["fresh-only"], "a fresh resource created after Resume must survive stale cleanup")
	assert.Equal(t, int64(1), planCalls.Load(), "E-Stop must snapshot and run the cleanup plan once, without duplicate global sweeps")
	assert.Equal(t, int64(0), fallbackCalls.Load(), "a provided generation-scoped plan must not fall back to a global cleanup sweep")
}
