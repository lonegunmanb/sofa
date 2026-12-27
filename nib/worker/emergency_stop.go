package worker

import (
	"context"
	"sort"
	"time"

	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/turnrt"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	domain "github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain"
)

const (
	emergencyHarnessKillTimeout = 2 * time.Second
	emergencyCleanupTimeout     = 10 * time.Second
)

// EmergencyStop implements the worker-side harness-first E-Stop:
// Priority #1 revokes/closes LLM proxy sessions and force-kills Agent Harness
// process trees synchronously without waiting for containers or blocking I/O;
// Priority #2 cleans up workload containers/helpers asynchronously.
func (w *TaskWorker) EmergencyStop(ctx context.Context, req EmergencyStopReq) EmergencyStopResp {
	if w == nil {
		return EmergencyStopResp{}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	w.estopMu.Lock()
	defer w.estopMu.Unlock()
	if cached, ok := w.repeatOrStaleEmergencyStop(req.Generation); ok {
		return cached
	}
	resp := EmergencyStopResp{Accepted: true, ProcessID: w.ProcessID()}
	snaps, taskIDs, oneShotCancels, generation, stale := w.fenceActiveForEmergencyStop(req.Generation)
	if stale {
		// A stale E-Stop command (arriving after a newer Resume transition) must never re-fence
		// the worker or kill fresh work admitted after the resume.
		return EmergencyStopResp{
			Accepted:   true,
			Stale:      true,
			ProcessID:  w.ProcessID(),
			Generation: generation,
		}
	}
	sort.Strings(taskIDs)
	resp.KilledTaskIDs = taskIDs
	resp.KilledLeases = len(snaps)
	resp.KilledHarness = w.killLLMProxyAndHarness(ctx, snaps)
	// Capture exact resource handles before cancellation can let ordinary teardown mutate the
	// engine/sidecar ledgers. Only these generation-scoped handles may be removed in phase two.
	workloadPlan, sidecarPlan := w.captureEmergencyCleanupPlan()
	// One-shot action/probe executors and task contexts are cancelled only after the harness
	// tree kill and cleanup snapshot; cancellation is non-blocking and wakes ordinary teardown.
	w.cancelStoppedWork(snaps, oneShotCancels)
	// E-Stop removes handles from w.active before their executors settle, so the
	// ordinary settle path can no longer observe the last-handle removal. Wake
	// any drain waiter here, after the synchronous kill/cancel sequence.
	w.mu.Lock()
	w.notifyDrainedLocked()
	w.mu.Unlock()
	resp.Generation = generation
	w.storeEmergencyStopResponse(resp)

	// Priority #2: workload containers/helpers are force-cleaned off the kill path.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), emergencyCleanupTimeout)
	go func() {
		defer cancel()
		w.runEmergencyCleanup(cleanupCtx, workloadPlan, sidecarPlan, snaps)
	}()
	return resp
}

func (w *TaskWorker) repeatOrStaleEmergencyStop(generation uint64) (EmergencyStopResp, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if generation != 0 && generation < w.estopGeneration {
		return EmergencyStopResp{
			Accepted:   true,
			Stale:      true,
			ProcessID:  w.processID,
			Generation: w.estopGeneration,
		}, true
	}
	if !w.estopAck.valid || !w.estopActive {
		return EmergencyStopResp{}, false
	}
	if generation == 0 && w.estopAck.generation == w.estopGeneration {
		return cloneEmergencyStopResp(w.estopAck.resp), true
	}
	if generation != 0 && generation == w.estopAck.generation {
		return cloneEmergencyStopResp(w.estopAck.resp), true
	}
	return EmergencyStopResp{}, false
}

func (w *TaskWorker) storeEmergencyStopResponse(resp EmergencyStopResp) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.estopAck = emergencyStopAckCache{
		valid:      true,
		generation: resp.Generation,
		resp:       cloneEmergencyStopResp(resp),
	}
}

func cloneEmergencyStopResp(resp EmergencyStopResp) EmergencyStopResp {
	resp.KilledTaskIDs = append([]string(nil), resp.KilledTaskIDs...)
	return resp
}

// BeginOneShotWorkload admits an execute_action/poll_trap request under the durable E-Stop
// fence and returns a context cancelled when an E-Stop arrives. The caller must invoke release.
func (w *TaskWorker) BeginOneShotWorkload(ctx context.Context) (context.Context, func(), error) {
	if w == nil {
		return nil, nil, ErrEmergencyStop
	}
	if ctx == nil {
		ctx = context.Background()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopping || (w.runCtx != nil && w.runCtx.Err() != nil) {
		return nil, nil, turnrt.ErrClosed
	}
	if w.estopActive {
		return nil, nil, ErrEmergencyStop
	}
	w.oneShotSeq++
	id := w.oneShotSeq
	workCtx, cancel := context.WithCancel(ctx)
	if w.oneShots == nil {
		w.oneShots = make(map[uint64]context.CancelFunc)
	}
	w.oneShots[id] = cancel
	release := func() {
		w.mu.Lock()
		delete(w.oneShots, id)
		w.mu.Unlock()
		cancel()
	}
	return workCtx, release, nil
}

// EmergencyStopActive reports whether the worker's durable E-Stop admission fence is latched.
func (w *TaskWorker) EmergencyStopActive() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.estopActive
}

func (w *TaskWorker) fenceActiveForEmergencyStop(generation uint64) ([]handleStopSnapshot, []string, []context.CancelFunc, uint64, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if generation != 0 && generation < w.estopGeneration {
		return nil, nil, nil, w.estopGeneration, true
	}
	w.estopActive = true
	if generation > w.estopGeneration {
		w.estopGeneration = generation
	}
	cancels := make([]context.CancelFunc, 0, len(w.oneShots))
	for _, cancel := range w.oneShots {
		if cancel != nil {
			cancels = append(cancels, cancel)
		}
	}
	clear(w.oneShots)
	snaps := make([]handleStopSnapshot, 0, len(w.active))
	taskIDs := make([]string, 0, len(w.active))
	for key, act := range w.active {
		if act == nil {
			delete(w.active, key)
			continue
		}
		act.aborted = true
		act.fenced = true
		act.suppressCompletion = true
		if act.assign.TaskID != "" {
			taskIDs = append(taskIDs, act.assign.TaskID)
		}
		if w.stateMachine != nil {
			_, _ = w.stateMachine.OnRequestAbort(context.Background(), &domain.ControlReq{ //nolint:tmgocheck // in-memory actor serialized atomically with w.active under w.mu
				ProcessID:  act.assign.ProcessID,
				LeaseID:    act.assign.LeaseID,
				TaskID:     act.assign.TaskID,
				Generation: act.assign.Generation,
				Attempt:    act.assign.Attempt,
			})
			switch act.phase {
			case domain.PhaseReserving:
				_, _ = w.stateMachine.OnRollbackReserve(context.Background(), &domain.RollbackReserveReq{ //nolint:tmgocheck // in-memory actor serialized atomically with w.active under w.mu
					ProcessID: act.assign.ProcessID,
					Key:       act.key,
				})
			case domain.PhaseRunning:
				_, _ = w.stateMachine.OnSettleActive(context.Background(), &domain.SettleActiveReq{ //nolint:tmgocheck // in-memory actor serialized atomically with w.active under w.mu
					ProcessID:          act.assign.ProcessID,
					Key:                act.key,
					MarkFenced:         true,
					SuppressCompletion: true,
				})
			}
		}
		snaps = append(snaps, handleStopSnapshot{
			act:       act,
			proxy:     act.proxy,
			reserving: act.phase == domain.PhaseReserving,
		})
	}
	clear(w.active)
	return snaps, taskIDs, cancels, w.estopGeneration, false
}

// killLLMProxyAndHarness severs every active LLM proxy token/session before force-killing all
// active Agent Harness process trees; nothing here waits on containers or blocking I/O.
func (w *TaskWorker) killLLMProxyAndHarness(ctx context.Context, snaps []handleStopSnapshot) int {
	for _, snap := range snaps {
		if snap.proxy != nil {
			_ = snap.proxy.Revoke()
			_ = snap.proxy.Close()
		}
	}
	if w.llmProxy != nil {
		_ = w.llmProxy.CloseAllAttempts()
	}
	// Priority #1: kill the Agent Harness process trees while openers and task contexts are
	// still live. Only after the tree kill is requested may we wake task cancellation, which
	// starts ordinary teardown and container removal.
	killer := w.opts.EmergencyHarnessKiller
	if killer == nil {
		killer = harnessruntime.EmergencyKillActiveHarnessProcesses
	}
	killCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), emergencyHarnessKillTimeout)
	killed := killer(killCtx)
	cancel()
	return killed
}

func (w *TaskWorker) cancelStoppedWork(snaps []handleStopSnapshot, oneShotCancels []context.CancelFunc) {
	for _, cancel := range oneShotCancels {
		if cancel != nil {
			cancel()
		}
	}
	for _, snap := range snaps {
		if snap.act.cancel != nil {
			snap.act.cancel()
		}
		snap.act.cancelInteracts()
		if snap.reserving {
			snap.act.closeDone()
		}
	}
}

func (w *TaskWorker) captureEmergencyCleanupPlan() (func(context.Context) int, func()) {
	var workloadPlan func(context.Context) int
	if w.opts.EmergencyWorkloadCleanupPlan != nil {
		workloadPlan = w.opts.EmergencyWorkloadCleanupPlan()
	}
	var sidecarPlan func()
	if w.sidecar != nil {
		sidecarPlan = w.sidecar.SnapshotCleanup()
	}
	return workloadPlan, sidecarPlan
}

func (w *TaskWorker) runEmergencyCleanup(ctx context.Context, workloadPlan func(context.Context) int, sidecarPlan func(), snaps []handleStopSnapshot) {
	if workloadPlan != nil {
		_ = workloadPlan(ctx)
	} else {
		if w.opts.EmergencyWorkloadCleanup != nil {
			_ = w.opts.EmergencyWorkloadCleanup(ctx)
		}
		if cleaner, ok := w.executors.(executor.EmergencyCleaner); ok {
			_ = cleaner.EmergencyCleanup(ctx)
		}
	}
	if sidecarPlan != nil {
		sidecarPlan()
	} else if w.sidecar != nil {
		w.sidecar.CleanupAll()
	}
	for _, snap := range snaps {
		snap.act.closeProxy()
		if sidecarPlan == nil {
			w.cleanupSidecarNode(snap.act)
		}
	}
}
