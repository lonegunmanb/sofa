package run_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	nibserver "github.com/lonegunmanb/sofa/nib/server"
	"github.com/lonegunmanb/sofa/nib/worker"
)

type issue139HandlerSwap struct {
	mu   sync.RWMutex
	next http.Handler
}

func (s *issue139HandlerSwap) set(next http.Handler) {
	s.mu.Lock()
	s.next = next
	s.mu.Unlock()
}

func (s *issue139HandlerSwap) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	next := s.next
	s.mu.RUnlock()
	next.ServeHTTP(w, r)
}

type issue139NibRegistry struct {
	mu            sync.Mutex
	maxConcurrent int
	leases        map[string]registry.SlotLease
	pending       map[string]registry.PendingClaim
	nextLease     int
	claimAttempts int
	now           func() time.Time
}

func newIssue139NibRegistry(maxConcurrent int) *issue139NibRegistry {
	return &issue139NibRegistry{
		maxConcurrent: maxConcurrent,
		leases:        make(map[string]registry.SlotLease),
		pending:       make(map[string]registry.PendingClaim),
		now:           realNibNow,
	}
}

func (r *issue139NibRegistry) ClaimSlot(_ context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.claimAttempts++
	if lease, ok := r.leases[req.LeaseKey]; ok {
		return &registry.ClaimSlotResp{
			Granted: true, LeaseID: lease.LeaseID, LeaseKey: lease.LeaseKey,
			ProcessID: lease.ProcessID, AppID: lease.AppID,
		}, nil
	}
	if len(r.leases) < r.maxConcurrent {
		delete(r.pending, req.LeaseKey)
		r.nextLease++
		leaseID := fmt.Sprintf("issue139-lease-%d", r.nextLease)
		lease := registry.SlotLease{
			LeaseID:        leaseID,
			LeaseKey:       req.LeaseKey,
			ProcessID:      "proc-issue139",
			AppID:          "app-issue139",
			OwnerActorType: req.OwnerActorType,
			OwnerActorID:   req.OwnerActorID,
			OwnerNamespace: req.OwnerNamespace,
			OwnerKind:      req.OwnerKind,
			RunID:          req.RunID,
			NodeAddr:       req.NodeAddr,
			ClaimIssuedAt:  r.now(),
			AcquiredAt:     r.now(),
		}
		r.leases[req.LeaseKey] = lease
		return &registry.ClaimSlotResp{
			Granted: true, LeaseID: leaseID, LeaseKey: req.LeaseKey,
			ProcessID: lease.ProcessID, AppID: lease.AppID,
		}, nil
	}
	r.pending[req.LeaseKey] = registry.PendingClaim{
		LeaseKey:       req.LeaseKey,
		OwnerActorType: req.OwnerActorType,
		OwnerActorID:   req.OwnerActorID,
		OwnerNamespace: req.OwnerNamespace,
		OwnerKind:      req.OwnerKind,
		RunID:          req.RunID,
		NodeAddr:       req.NodeAddr,
		Executor:       req.Executor,
		TaskKind:       req.TaskKind,
		IssuedAt:       req.IssuedAt,
		RequestedAt:    r.now(),
	}
	return &registry.ClaimSlotResp{Pending: true, RetryAfter: time.Second}, nil
}

func (r *issue139NibRegistry) ReleaseSlot(_ context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, lease := range r.leases {
		if (req.LeaseID != "" && lease.LeaseID == req.LeaseID) ||
			(req.LeaseKey != "" && lease.LeaseKey == req.LeaseKey) {
			delete(r.leases, key)
			return &registry.ReleaseSlotResp{Released: true}, nil
		}
	}
	if req.LeaseKey != "" {
		delete(r.pending, req.LeaseKey)
	}
	return &registry.ReleaseSlotResp{Released: false}, nil
}

func (r *issue139NibRegistry) ReportSuspect(context.Context, *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	return &registry.ReportSuspectResp{Status: registry.StatusHealthy}, nil
}

func (r *issue139NibRegistry) ListProcesses(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	leases := make([]registry.SlotLease, 0, len(r.leases))
	for _, lease := range r.leases {
		leases = append(leases, lease)
	}
	sort.Slice(leases, func(i, j int) bool { return leases[i].LeaseKey < leases[j].LeaseKey })
	pending := make([]registry.PendingClaim, 0, len(r.pending))
	for _, claim := range r.pending {
		pending = append(pending, claim)
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].LeaseKey < pending[j].LeaseKey })
	return &registry.ListProcessesResp{
		Processes: []registry.ProcessRecord{{
			ProcessID:      "proc-issue139",
			AppID:          "app-issue139",
			MaxConcurrency: r.maxConcurrent,
			ActiveSlots:    len(r.leases),
			Status:         registry.StatusHealthy,
		}},
		Leases:       leases,
		PendingQueue: pending,
	}, nil
}

func (r *issue139NibRegistry) UpdateTaints(_ context.Context, req *registry.UpdateTaintsReq) (*registry.UpdateTaintsResp, error) {
	return &registry.UpdateTaintsResp{ProcessID: req.ProcessID, Taints: req.Taints, Tainted: len(req.Taints) > 0, Updated: true}, nil
}

func (r *issue139NibRegistry) activeLeaseCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.leases)
}

func (r *issue139NibRegistry) hasPending(taskID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, claim := range r.pending {
		if claim.OwnerActorID == taskID {
			return true
		}
	}
	return false
}

func (r *issue139NibRegistry) attempts() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.claimAttempts
}

type issue139WorkerInvoker struct {
	store *domainTaskStore
	reg   *issue139NibRegistry
	now   func() time.Time

	mu      sync.Mutex
	starts  []string
	taskA   string
	startA  chan struct{}
	startB  chan struct{}
	doneA   chan struct{}
	doneB   chan struct{}
	holdA   chan struct{}
	holdB   chan struct{}
	onceA   sync.Once
	onceB   sync.Once
	finishA sync.Once
	finishB sync.Once
}

func (w *issue139WorkerInvoker) StartTask(ctx context.Context, appID string, req *worker.StartTaskReq) (*worker.StartTaskResp, error) {
	w.mu.Lock()
	w.starts = append(w.starts, req.TaskID)
	w.mu.Unlock()
	if _, err := w.store.StartExecution(ctx, &task.StartExecutionReq{
		TaskID: req.TaskID, Generation: req.Generation, Attempt: req.Attempt, LeaseID: req.LeaseID,
	}); err != nil {
		return &worker.StartTaskResp{Accepted: false, Reason: err.Error()}, nil
	}
	if req.TaskID == w.taskA {
		w.onceA.Do(func() { close(w.startA) })
		go w.finish(req, &w.holdA, &w.doneA, &w.finishA)
	} else {
		w.onceB.Do(func() { close(w.startB) })
		go w.finish(req, &w.holdB, &w.doneB, &w.finishB)
	}
	return &worker.StartTaskResp{Accepted: true, ProcessID: req.ProcessID}, nil
}

func (w *issue139WorkerInvoker) finish(req *worker.StartTaskReq, hold *chan struct{}, done *chan struct{}, once *sync.Once) {
	select {
	case <-*hold:
	case <-time.After(10 * time.Second):
	}
	_, _ = w.store.CompleteTask(context.Background(), &task.CompleteTaskReq{
		TaskID: req.TaskID, Generation: req.Generation, Attempt: req.Attempt, LeaseID: req.LeaseID,
		Status: model.TaskStatusSucceeded, OutcomeDigest: "sha-issue139", FinishedAt: w.now(),
	})
	_, _ = w.reg.ReleaseSlot(context.Background(), &registry.ReleaseSlotReq{
		LeaseID: req.LeaseID, LeaseKey: req.LeaseKey,
	})
	once.Do(func() { close(*done) })
}

func (w *issue139WorkerInvoker) PauseTask(context.Context, string, *worker.ControlTaskReq) (*worker.ControlTaskResp, error) {
	return &worker.ControlTaskResp{Accepted: true, Found: true}, nil
}

func (w *issue139WorkerInvoker) AbortTask(context.Context, string, *worker.ControlTaskReq) (*worker.ControlTaskResp, error) {
	return &worker.ControlTaskResp{Accepted: true, Found: true}, nil
}

func (w *issue139WorkerInvoker) EnqueueDecision(context.Context, string, *worker.EnqueueDecisionReq) (*worker.EnqueueDecisionResp, error) {
	return &worker.EnqueueDecisionResp{Accepted: true, Found: true}, nil
}

type issue139RunRestartScenario struct {
	store   *domainTaskStore
	reg     *issue139NibRegistry
	invoker *issue139WorkerInvoker
	swap    *issue139HandlerSwap
	harness *runHarness
	taskA   string
	nodeB   string

	stopDisp1 func()
}

func setupIssue139RunRestartScenario(t *testing.T) *issue139RunRestartScenario {
	t.Helper()
	ctx := context.Background()
	store := newDomainTaskStore()
	reg := newIssue139NibRegistry(1)
	invoker := &issue139WorkerInvoker{
		store: store, reg: reg, now: realNibNow,
		startA: make(chan struct{}), startB: make(chan struct{}),
		doneA: make(chan struct{}), doneB: make(chan struct{}),
		holdA: make(chan struct{}), holdB: make(chan struct{}),
	}
	disp1 := &nibserver.Dispatcher{
		Tasks: store, Registry: reg, Workers: invoker,
		Clock: func() time.Time { return time.Now().UTC() }, Interval: 10 * time.Millisecond,
	}
	srv1, err := nibserver.New(nibserver.Config{
		PublicAddr:     "127.0.0.1:0",
		InternalAddr:   "127.0.0.1:0",
		DevMode:        true,
		Tasks:          store,
		Registry:       reg,
		Workers:        invoker,
		Dispatcher:     disp1,
		BlobSigningKey: []byte("0123456789abcdef0123456789abcdef"),
		Clock:          realNibNow,
	})
	require.NoError(t, err)
	swap := &issue139HandlerSwap{next: srv1.PublicHandler()}
	ts := httptest.NewServer(swap)
	t.Cleanup(ts.Close)
	srv := &realNibTestServer{store: store, gate: &nibGate{next: swap}, ts: ts}
	h := newRealNibRunHarness(t, "run-issue139-restart", srv)

	ownerA := model.OwnerRef{Namespace: "dev", Kind: "sofa.node", ID: "run-issue139-other", SubID: "worker.busy"}
	taskA := model.TaskID(ownerA, 1)
	invoker.taskA = taskA
	submitA, err := store.SubmitTask(ctx, &task.SubmitTaskReq{
		Spec: model.TaskSpec{
			TaskID:     taskA,
			Owner:      ownerA,
			Generation: 1,
			Executor:   "sofa.worker",
			Payload:    json.RawMessage(`{}`),
		},
		IssuedAt:       realNibNow(),
		SubmitDeadline: realNibNow().Add(5 * time.Minute),
	})
	require.NoError(t, err)
	require.True(t, submitA.Accepted, submitA.Reason)
	disp1.TrackTask(taskA, 1)

	dispCtx, cancel := context.WithCancel(ctx)
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		disp1.Run(dispCtx)
	}()
	var stopOnce sync.Once
	stopDisp1 := func() {
		stopOnce.Do(func() {
			cancel()
			<-loopDone
		})
	}
	t.Cleanup(stopDisp1)

	waitNibSignal(t, invoker.startA, "slot-holding task A to start")
	waitNibCondition(t, func() bool {
		return store.snapshot(taskA).Status == model.TaskStatusRunning && reg.activeLeaseCount() == 1
	}, "task A running with an active slot lease")

	startRealNibPlan(t, h, realNibSimplePlan)
	nodeB := qcNodeSummary(t, h, "worker.w1")
	require.Equal(t, run.StatusQueuedSlot, nodeB.Status)
	require.NotEmpty(t, nodeB.TaskID)
	waitNibCondition(t, func() bool {
		return reg.hasPending(nodeB.TaskID) && store.snapshot(nodeB.TaskID).Status == model.TaskStatusQueued
	}, "task B persisted QUEUED in the full registry pending queue")
	require.Equal(t, []string{taskA}, invoker.startsSnapshot())

	return &issue139RunRestartScenario{
		store: store, reg: reg, invoker: invoker, swap: swap,
		harness: h, taskA: taskA, nodeB: nodeB.TaskID, stopDisp1: stopDisp1,
	}
}

func (s *issue139WorkerInvoker) startsSnapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.starts...)
}

func (s *issue139RunRestartScenario) replaceServer(t *testing.T, disp *nibserver.Dispatcher) {
	t.Helper()
	srv, err := nibserver.New(nibserver.Config{
		PublicAddr:     "127.0.0.1:0",
		InternalAddr:   "127.0.0.1:0",
		DevMode:        true,
		Tasks:          s.store,
		Registry:       s.reg,
		Workers:        s.invoker,
		Dispatcher:     disp,
		BlobSigningKey: []byte("0123456789abcdef0123456789abcdef"),
		Clock:          realNibNow,
	})
	require.NoError(t, err)
	s.swap.set(srv.PublicHandler())
}

func issue139RestartDispatcher(scenario *issue139RunRestartScenario) *nibserver.Dispatcher {
	return &nibserver.Dispatcher{
		Tasks: scenario.store, Registry: scenario.reg, Workers: scenario.invoker,
		Clock: func() time.Time { return time.Now().UTC() }, Interval: 10 * time.Millisecond,
	}
}

func TestIssue139RunActorReconcileGetTaskRehydratesQueuedTaskAfterRestart(t *testing.T) {
	ctx := context.Background()
	s := setupIssue139RunRestartScenario(t)
	s.stopDisp1()

	restarted := issue139RestartDispatcher(s)
	s.replaceServer(t, restarted)
	_, err := s.harness.runActor.Reconcile(ctx, &run.ReconcileReq{Reason: "issue139-dispatcher-restart"})
	require.NoError(t, err)

	close(s.invoker.holdA)
	waitNibSignal(t, s.invoker.doneA, "task A completion")
	waitNibCondition(t, func() bool {
		return s.store.snapshot(s.taskA).Status == model.TaskStatusSucceeded && s.reg.activeLeaseCount() == 0
	}, "task A slot release")

	require.NoError(t, restarted.Step(ctx))
	waitNibSignal(t, s.invoker.startB, "task B dispatch after restart")
	require.Equal(t, model.TaskStatusRunning, s.store.snapshot(s.nodeB).Status,
		"reconcile GetTask must rehydrate the persisted QUEUED task into the restarted dispatcher")

	close(s.invoker.holdB)
	waitNibSignal(t, s.invoker.doneB, "task B completion")
	waitNibCondition(t, func() bool {
		return s.store.snapshot(s.nodeB).Status == model.TaskStatusSucceeded && s.reg.activeLeaseCount() == 0
	}, "task B completion and slot release")
	require.Equal(t, []string{s.taskA, s.nodeB}, s.invoker.startsSnapshot())
}

func TestIssue139RunActorDispatcherRunRehydratesQueuedTaskOnRestart(t *testing.T) {
	ctx := context.Background()
	s := setupIssue139RunRestartScenario(t)
	s.stopDisp1()

	restarted := issue139RestartDispatcher(s)
	s.replaceServer(t, restarted)
	attemptsBefore := s.reg.attempts()
	dispCtx, cancel := context.WithCancel(ctx)
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		restarted.Run(dispCtx)
	}()
	t.Cleanup(func() {
		cancel()
		<-loopDone
	})

	waitNibCondition(t, func() bool {
		return s.reg.attempts() > attemptsBefore
	}, "restarted dispatcher run loop to process rehydrated pending task while slot is full")
	require.Equal(t, model.TaskStatusQueued, s.store.snapshot(s.nodeB).Status)

	close(s.invoker.holdA)
	waitNibSignal(t, s.invoker.doneA, "task A completion")
	waitNibSignal(t, s.invoker.startB, "task B dispatch after restarted dispatcher observes slot release")
	require.Equal(t, model.TaskStatusRunning, s.store.snapshot(s.nodeB).Status)

	close(s.invoker.holdB)
	waitNibSignal(t, s.invoker.doneB, "task B completion")
	waitNibCondition(t, func() bool {
		return s.store.snapshot(s.nodeB).Status == model.TaskStatusSucceeded && s.reg.activeLeaseCount() == 0
	}, "task B completion and slot release")
	require.Equal(t, []string{s.taskA, s.nodeB}, s.invoker.startsSnapshot())
}
