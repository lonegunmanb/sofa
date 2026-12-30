package worker

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/dapr/go-sdk/service/common"
	"github.com/go-chi/chi/v5"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/llmproxy"
	"github.com/lonegunmanb/sofa/nib/turnrt"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	domain "github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

const maxControlBodyBytes = 4 << 20

var errInvalidTaskID = errors.New("task_id is required")

// Handler returns the Dapr service-invocation mux for this worker.
func (w *TaskWorker) Handler() http.Handler {
	return w.Mux()
}

// Mux returns the unauthenticated Dapr service-invocation router.
func (w *TaskWorker) Mux() *chi.Mux {
	return w.MuxWithAppToken("")
}

type workerRouteHook func(*chi.Mux)

// RegisterRoutes adds a host-supplied route registrar to every router built by Mux/MuxWithAppToken.
func (w *TaskWorker) RegisterRoutes(hook func(*chi.Mux)) {
	if w == nil || hook == nil {
		return
	}
	w.mu.Lock()
	w.routeHooks = append(w.routeHooks, hook)
	w.mu.Unlock()
}

// HasRouteHooks reports whether host route registrars were added to this worker.
func (w *TaskWorker) HasRouteHooks() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.routeHooks) > 0
}

// MuxWithAppToken returns the worker router that requires the Dapr
// app-api-token header when appToken is non-empty.
func (w *TaskWorker) MuxWithAppToken(appToken string) *chi.Mux {
	mux := chi.NewRouter()
	if token := strings.TrimSpace(appToken); token != "" {
		mux.Use(workerAppTokenMiddleware(token))
	}
	mux.Post("/ping", w.handlePing)
	mux.Post("/start_task", w.handleStartTask)
	mux.Post("/abort_task", w.handleAbortTask)
	mux.Post("/emergency_stop", w.handleEmergencyStop)
	mux.Post("/pause_task", w.handlePauseTask)
	mux.Post("/enqueue_decision", w.handleEnqueueDecision)
	mux.Post("/interact_task", w.handleInteractTask)
	w.mu.Lock()
	hooks := append([]workerRouteHook(nil), w.routeHooks...)
	w.mu.Unlock()
	for _, hook := range hooks {
		if hook != nil {
			hook(mux)
		}
	}
	return mux
}

func workerAppTokenMiddleware(expected string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got := r.Header.Get(common.APITokenKey)
			if subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
				http.Error(w, "unauthorized dapr-api-token", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func (w *TaskWorker) handleEnqueueDecision(wr http.ResponseWriter, r *http.Request) {
	var req EnqueueDecisionReq
	if !decodeJSON(wr, r, &req) {
		return
	}
	req.TaskID = strings.TrimSpace(req.TaskID)
	if req.TaskID == "" {
		writeError(wr, http.StatusBadRequest, "INVALID_TASK_ID", "task_id is required")
		return
	}
	w.mu.Lock()
	if w.stopping || w.stateMachine == nil {
		w.mu.Unlock()
		writeError(wr, http.StatusServiceUnavailable, "WORKER_STOPPING", "worker is stopping")
		return
	}
	resp, err := w.stateMachine.OnCheckDecisionTarget(context.Background(), &domain.DecisionTargetReq{ //nolint:tmgocheck // in-memory actor serialized atomically with w.active under w.mu
		ProcessID:  req.ProcessID,
		LeaseID:    req.LeaseID,
		TaskID:     req.TaskID,
		Generation: req.Generation,
		Attempt:    req.Attempt,
	})
	if err != nil || resp == nil {
		w.mu.Unlock()
		writeError(wr, http.StatusServiceUnavailable, "WORKER_STOPPING", "worker is stopping")
		return
	}
	if resp.Outcome == domain.ControlStaleProcess {
		w.mu.Unlock()
		writeError(wr, http.StatusConflict, "STALE_PROCESS", "process_id does not match")
		return
	}
	if resp.Outcome == domain.ControlMatched {
		if act := w.active[resp.MatchedKey]; act != nil {
			act.enqueueDecision(req.Decision)
		}
		pid := resp.ProcessID
		w.mu.Unlock()
		writeJSON(wr, http.StatusOK, EnqueueDecisionResp{Accepted: true, Found: true, ProcessID: pid})
		return
	}
	pid := resp.ProcessID
	w.mu.Unlock()
	writeJSON(wr, http.StatusOK, EnqueueDecisionResp{
		Accepted: false, Found: false, ProcessID: pid, Reason: "no matching active attempt",
	})
}

func (w *TaskWorker) handlePing(wr http.ResponseWriter, r *http.Request) {
	var req registry.PingRequest
	if !decodeOptionalJSON(wr, r, &req) {
		return
	}
	w.mu.Lock()
	if w.stopping || w.stateMachine == nil {
		w.mu.Unlock()
		writeError(wr, http.StatusServiceUnavailable, "WORKER_STOPPING", "worker is stopping")
		return
	}
	resp, err := w.stateMachine.OnCheckPing(context.Background(), &domain.CheckPingReq{ProcessID: req.ProcessID}) //nolint:tmgocheck // in-memory actor serialized atomically with w.active under w.mu
	if err != nil || resp == nil {
		w.mu.Unlock()
		writeError(wr, http.StatusServiceUnavailable, "WORKER_STOPPING", "worker is stopping")
		return
	}
	pid := resp.ProcessID
	active := resp.ActiveCount
	outcome := resp.Outcome
	w.mu.Unlock()
	if outcome == domain.ControlStaleProcess {
		writeError(wr, http.StatusConflict, "STALE_PROCESS", "process_id does not match")
		return
	}
	writeJSON(wr, http.StatusOK, registry.PingResponse{
		OK: true, ProcessID: pid, AppID: w.AppID(), ActiveTasks: active,
	})
}

func (w *TaskWorker) handleStartTask(wr http.ResponseWriter, r *http.Request) {
	var req StartTaskReq
	if !decodeJSON(wr, r, &req) {
		return
	}
	req.TaskID = strings.TrimSpace(req.TaskID)
	if req.TaskID == "" {
		req.TaskID = strings.TrimSpace(req.Spec.TaskID)
	}
	handle, duplicate, err := w.beginStartReserve(req)
	if err != nil {
		writeReserveError(wr, err)
		return
	}
	if duplicate != nil {
		writeJSON(wr, http.StatusOK, *duplicate)
		return
	}
	resolved, err := w.resolveSecrets(r.Context(), req)
	if err != nil {
		w.rollbackStartReserve(req.ProcessID, handle.key, handle, nil, nil, nil)
		writeReserveError(wr, err)
		return
	}
	if admitErr := w.checkReservationAdmitting(handle); admitErr != nil {
		w.rollbackStartReserve(req.ProcessID, handle.key, handle, resolved, nil, nil)
		writeReserveError(wr, admitErr)
		return
	}
	if req.Spec.ExecutorRef != nil {
		acquireCtx, cancelAcquire := versionedAcquireContext(r.Context(), handle)
		exec, release, acquireErr := w.acquireVersionedExecutor(acquireCtx, req)
		cancelAcquire()
		if acquireErr != nil {
			if admitErr := w.checkReservationAdmitting(handle); admitErr != nil {
				acquireErr = admitErr
			}
			w.rollbackStartReserve(req.ProcessID, handle.key, handle, resolved, nil, nil)
			writeReserveError(wr, acquireErr)
			return
		}
		if attachErr := w.attachReservedExecutor(handle, exec, release); attachErr != nil {
			w.rollbackStartReserve(req.ProcessID, handle.key, handle, resolved, nil, nil)
			writeReserveError(wr, attachErr)
			return
		}
	}
	proxyAttempt, err := w.startLLMProxy(r.Context(), req)
	if err != nil {
		if admitErr := w.checkReservationAdmitting(handle); admitErr != nil {
			err = admitErr
		}
		w.rollbackStartReserve(req.ProcessID, handle.key, handle, resolved, nil, nil)
		writeReserveError(wr, err)
		return
	}
	sandboxMgr, err := w.admitTaskSandbox(handle, resolved, proxyAttempt)
	if err != nil {
		w.rollbackStartReserve(req.ProcessID, handle.key, handle, resolved, proxyAttempt, nil)
		writeReserveError(wr, err)
		return
	}
	resp, status, err := w.commitStartLaunch(req.ProcessID, handle, resolved, proxyAttempt, sandboxMgr)
	if err != nil {
		writeReserveError(wr, err)
		return
	}
	writeJSON(wr, status, resp)
}

func (w *TaskWorker) admitTaskSandbox(handle *activeTask, resolved *secrets.ResolvedSecrets, proxyAttempt *llmproxy.Attempt) (*taskSandboxManager, error) {
	if w.opts.SandboxEngine == nil {
		return nil, nil
	}
	if err := w.checkReservationAdmitting(handle); err != nil {
		return nil, err
	}
	return w.prepareTaskSandbox(handle, resolved, proxyAttempt)
}

func (w *TaskWorker) acquireVersionedExecutor(ctx context.Context, req StartTaskReq) (executor.TaskExecutor, func(), error) {
	if req.Spec.ExecutorRef == nil {
		return nil, nil, nil
	}
	if w.opts.VersionedExecutors == nil {
		return nil, nil, ErrUnsupportedExecutor
	}
	return w.opts.VersionedExecutors.Acquire(ctx, req.Spec.Owner.Namespace, req.Spec.ExecutorRef)
}

func versionedAcquireContext(reqCtx context.Context, handle *activeTask) (context.Context, context.CancelFunc) {
	if reqCtx == nil {
		reqCtx = context.Background()
	}
	ctx, cancel := context.WithCancel(reqCtx)
	if handle == nil || handle.ctx == nil {
		return ctx, cancel
	}
	stop := context.AfterFunc(handle.ctx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

func (w *TaskWorker) attachReservedExecutor(handle *activeTask, exec executor.TaskExecutor, release func()) error {
	selected := exec
	if lookup, ok := exec.(interface {
		Lookup(string) (executor.TaskExecutor, bool)
	}); ok && handle != nil {
		impl, found := lookup.Lookup(handle.assign.Spec.Executor)
		if !found {
			if release != nil {
				release()
			}
			return ErrUnsupportedExecutor
		}
		selected = impl
	}
	w.mu.Lock()
	if handle != nil && w.active[handle.key] == handle && handle.phase == domain.PhaseReserving &&
		!handle.aborted && (handle.ctx == nil || handle.ctx.Err() == nil) {
		handle.exec = selected
		handle.execRelease = release
		w.mu.Unlock()
		return nil
	}
	w.mu.Unlock()
	if release != nil {
		release()
	}
	return ErrStaleProcess
}

func (w *TaskWorker) beginStartReserve(req StartTaskReq) (*activeTask, *StartTaskResp, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopping || w.stateMachine == nil || (w.runCtx != nil && w.runCtx.Err() != nil) {
		return nil, nil, turnrt.ErrClosed
	}
	if w.estopActive {
		return nil, nil, ErrEmergencyStop
	}
	if w.draining {
		return nil, nil, ErrWorkerDraining
	}
	var resolvedExec executor.TaskExecutor
	execOK := false
	if req.Spec.ExecutorRef != nil {
		if w.opts.VersionedExecutors != nil && w.opts.VersionedExecutors.CanAdmit(req.Spec.ExecutorRef) == nil {
			execOK = true
		}
	} else {
		resolvedExec, execOK = w.executors.Lookup(req.Spec.Executor)
	}
	resp, err := w.stateMachine.OnBeginReserve(context.Background(), &domain.BeginReserveReq{ //nolint:tmgocheck // in-memory actor serialized atomically with w.active under w.mu
		ProcessID:         req.ProcessID,
		LeaseID:           req.LeaseID,
		TaskID:            req.TaskID,
		Generation:        req.Generation,
		Attempt:           req.Attempt,
		ExecutorSupported: execOK,
	})
	if err != nil || resp == nil {
		if err == nil {
			err = turnrt.ErrClosed
		}
		return nil, nil, err
	}
	switch resp.Outcome {
	case domain.ReserveAccepted:
		ctx, cancel := context.WithCancel(w.epochCtx)
		handle := &activeTask{
			key:              resp.Key,
			phase:            domain.PhaseReserving,
			ctx:              ctx,
			assign:           assignedTaskFromReq(req, resp.ProcessID, w.appID),
			cancel:           cancel,
			done:             make(chan struct{}),
			pauseCh:          make(chan struct{}),
			exec:             resolvedExec,
			allocatedDevices: slices.Clone(req.AllocatedDevices),
		}
		w.active[resp.Key] = handle
		return handle, nil, nil
	case domain.ReserveDuplicate:
		return nil, &StartTaskResp{Accepted: true, Duplicate: true, ProcessID: resp.ProcessID}, nil
	case domain.ReserveStaleProcess:
		return nil, nil, ErrStaleProcess
	case domain.ReserveCapacityFull:
		return nil, nil, ErrWorkerCapacity
	case domain.ReserveUnsupportedExecutor:
		return nil, nil, ErrUnsupportedExecutor
	case domain.ReserveInvalidInput:
		return nil, nil, errInvalidTaskID
	case domain.ReserveDraining:
		return nil, nil, ErrWorkerDraining
	default:
		return nil, nil, errors.New("nib worker: unexpected begin reserve outcome")
	}
}

func (w *TaskWorker) checkReservationAdmitting(handle *activeTask) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopping || w.stateMachine == nil || (w.runCtx != nil && w.runCtx.Err() != nil) {
		return turnrt.ErrClosed
	}
	if handle == nil || w.active[handle.key] != handle || handle.phase != domain.PhaseReserving {
		return ErrStaleProcess
	}
	return nil
}

func (w *TaskWorker) rollbackStartReserve(pid, key string, handle *activeTask, resolved *secrets.ResolvedSecrets, proxyAttempt *llmproxy.Attempt, sandboxMgr *taskSandboxManager) {
	if handle != nil {
		handle.releaseExec()
	}
	w.mu.Lock()
	if handle != nil && w.active[key] == handle && handle.phase == domain.PhaseReserving && w.stateMachine != nil {
		_, _ = w.stateMachine.OnRollbackReserve(context.Background(), &domain.RollbackReserveReq{ProcessID: pid, Key: key}) //nolint:tmgocheck // in-memory actor serialized atomically with w.active under w.mu
	}
	if handle != nil && w.active[key] == handle {
		delete(w.active, key)
		w.notifyDrainedLocked()
	}
	w.mu.Unlock()
	cleanupReservedHandle(handle, resolved, proxyAttempt, sandboxMgr)
}

func cleanupReservedHandle(handle *activeTask, resolved *secrets.ResolvedSecrets, proxyAttempt *llmproxy.Attempt, sandboxMgr *taskSandboxManager) {
	if handle != nil {
		handle.releaseExec()
		handle.closeDone()
		if handle.cancel != nil {
			handle.cancel()
		}
	}
	closeSandboxManager(sandboxMgr)
	if resolved != nil {
		resolved.Clear()
	}
	if proxyAttempt != nil {
		_ = proxyAttempt.Close()
	}
}

func (w *TaskWorker) rollbackStoppingLaunchLocked(pid string, handle *activeTask) {
	if handle == nil {
		return
	}
	if w.active[handle.key] == handle && handle.phase == domain.PhaseReserving && w.stateMachine != nil {
		_, _ = w.stateMachine.OnRollbackReserve(context.Background(), &domain.RollbackReserveReq{ProcessID: pid, Key: handle.key})
	}
	if w.active[handle.key] == handle {
		delete(w.active, handle.key)
		w.notifyDrainedLocked()
	}
}

func (w *TaskWorker) fenceCommittedLaunchLocked(pid string, handle *activeTask) {
	if handle == nil || w.active[handle.key] != handle {
		return
	}
	if w.stateMachine != nil {
		_, _ = w.stateMachine.OnSettleActive(context.Background(), &domain.SettleActiveReq{
			ProcessID: pid, Key: handle.key, MarkFenced: true,
		})
	}
	delete(w.active, handle.key)
	w.notifyDrainedLocked()
}

func (w *TaskWorker) commitStartLaunch(pid string, handle *activeTask, resolved *secrets.ResolvedSecrets, proxyAttempt *llmproxy.Attempt, sandboxMgr *taskSandboxManager) (StartTaskResp, int, error) {
	w.mu.Lock()
	if w.stopping || w.stateMachine == nil || (w.runCtx != nil && w.runCtx.Err() != nil) {
		w.rollbackStoppingLaunchLocked(pid, handle)
		w.mu.Unlock()
		cleanupReservedHandle(handle, resolved, proxyAttempt, sandboxMgr)
		return StartTaskResp{}, http.StatusServiceUnavailable, turnrt.ErrClosed
	}
	if handle == nil || w.active[handle.key] != handle || handle.phase != domain.PhaseReserving {
		if handle != nil && w.active[handle.key] == handle {
			delete(w.active, handle.key)
			w.notifyDrainedLocked()
		}
		w.mu.Unlock()
		cleanupReservedHandle(handle, resolved, proxyAttempt, sandboxMgr)
		return StartTaskResp{}, http.StatusConflict, ErrStaleProcess
	}
	resp, err := w.stateMachine.OnCommitLaunch(context.Background(), &domain.CommitLaunchReq{ //nolint:tmgocheck // in-memory actor serialized atomically with w.active under w.mu
		ProcessID: pid, Key: handle.key,
	})
	if err != nil || resp == nil || resp.Outcome == domain.CommitFenced || resp.Outcome == domain.CommitMissing {
		if w.active[handle.key] == handle {
			delete(w.active, handle.key)
			w.notifyDrainedLocked()
		}
		w.mu.Unlock()
		cleanupReservedHandle(handle, resolved, proxyAttempt, sandboxMgr)
		if errors.Is(err, turnrt.ErrClosed) {
			return StartTaskResp{}, http.StatusServiceUnavailable, err
		}
		return StartTaskResp{}, http.StatusConflict, ErrStaleProcess
	}
	processID := resp.ProcessID
	if resp.Outcome == domain.CommitAborted {
		if w.active[handle.key] == handle {
			delete(w.active, handle.key)
			w.notifyDrainedLocked()
		}
		w.mu.Unlock()
		cleanupReservedHandle(handle, resolved, proxyAttempt, sandboxMgr)
		return StartTaskResp{Accepted: true, ProcessID: processID}, http.StatusOK, nil
	}
	if w.active[handle.key] != handle || handle.phase != domain.PhaseReserving {
		w.fenceCommittedLaunchLocked(pid, handle)
		w.mu.Unlock()
		cleanupReservedHandle(handle, resolved, proxyAttempt, sandboxMgr)
		return StartTaskResp{}, http.StatusConflict, ErrStaleProcess
	}
	var previousProxy *llmproxy.Attempt
	if proxyAttempt != nil && w.llmProxy != nil {
		previousProxy, err = w.llmProxy.PublishAttempt(proxyAttempt)
		if err != nil {
			w.fenceCommittedLaunchLocked(pid, handle)
			w.mu.Unlock()
			cleanupReservedHandle(handle, resolved, proxyAttempt, sandboxMgr)
			return StartTaskResp{}, http.StatusInternalServerError, fmt.Errorf("nib worker: start llm proxy: %w", err)
		}
	}
	handle.secrets = resolved
	handle.proxy = proxyAttempt
	handle.sandboxes = sandboxMgr
	handle.phase = domain.PhaseRunning
	w.mu.Unlock()
	if previousProxy != nil {
		_ = previousProxy.Revoke()
	}
	go w.runTask(handle)
	return StartTaskResp{Accepted: true, ProcessID: processID}, http.StatusOK, nil
}

func (w *TaskWorker) handleEmergencyStop(wr http.ResponseWriter, r *http.Request) {
	var req EmergencyStopReq
	if !decodeOptionalJSON(wr, r, &req) {
		return
	}
	writeJSON(wr, http.StatusOK, w.EmergencyStop(r.Context(), req))
}

func (w *TaskWorker) handleAbortTask(wr http.ResponseWriter, r *http.Request) {
	var req ControlTaskReq
	if !decodeJSON(wr, r, &req) {
		return
	}
	w.mu.Lock()
	if w.stopping || w.stateMachine == nil {
		w.mu.Unlock()
		writeError(wr, http.StatusServiceUnavailable, "WORKER_STOPPING", "worker is stopping")
		return
	}
	resp, err := w.stateMachine.OnRequestAbort(context.Background(), &domain.ControlReq{ //nolint:tmgocheck // in-memory actor serialized atomically with w.active under w.mu
		ProcessID:  req.ProcessID,
		LeaseID:    req.LeaseID,
		TaskID:     req.TaskID,
		Generation: req.Generation,
		Attempt:    req.Attempt,
	})
	if err != nil || resp == nil {
		w.mu.Unlock()
		writeError(wr, http.StatusServiceUnavailable, "WORKER_STOPPING", "worker is stopping")
		return
	}
	if resp.Outcome == domain.ControlStaleProcess {
		w.mu.Unlock()
		writeError(wr, http.StatusConflict, "STALE_PROCESS", "process_id does not match")
		return
	}
	processID := resp.ProcessID
	if resp.Outcome != domain.ControlMatched {
		w.mu.Unlock()
		writeJSON(wr, http.StatusOK, ControlTaskResp{Accepted: true, Found: false, ProcessID: processID})
		return
	}
	act := w.active[resp.MatchedKey]
	var proxy *llmproxy.Attempt
	if act != nil {
		act.aborted = true
		proxy = act.proxy
	}
	w.mu.Unlock()
	if proxy != nil {
		_ = proxy.Revoke()
	}
	if act != nil && act.cancel != nil {
		act.cancel()
	}
	if act != nil {
		act.cancelInteracts()
	}
	writeJSON(wr, http.StatusOK, ControlTaskResp{Accepted: true, Found: true, ProcessID: processID})
}

type pauseRequestState struct {
	outcome   domain.ControlOutcome
	processID string
	target    *activeTask
	assign    executor.AssignedTask
	retained  domain.PauseHandoffResult
}

func (w *TaskWorker) requestPauseState(req ControlTaskReq) (pauseRequestState, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopping || w.stateMachine == nil {
		return pauseRequestState{}, turnrt.ErrClosed
	}
	resp, err := w.stateMachine.OnRequestPause(context.Background(), &domain.ControlReq{ //nolint:tmgocheck // in-memory actor serialized atomically with w.active under w.mu
		ProcessID:  req.ProcessID,
		LeaseID:    req.LeaseID,
		TaskID:     req.TaskID,
		Generation: req.Generation,
		Attempt:    req.Attempt,
	})
	if err != nil {
		return pauseRequestState{}, err
	}
	if resp == nil {
		return pauseRequestState{}, turnrt.ErrClosed
	}
	state := pauseRequestState{outcome: resp.Outcome, processID: resp.ProcessID}
	if resp.Outcome == domain.ControlRetained && resp.Retained != nil {
		state.retained = *resp.Retained
	}
	if resp.Outcome == domain.ControlMatched {
		if act := w.active[resp.MatchedKey]; act != nil {
			act.paused = true
			act.pauseEpoch = resp.PauseEpoch
			act.pauseOnce.Do(func() { close(act.pauseCh) })
			state.target = act
			state.assign = act.assign
		}
	}
	return state, nil
}

func (w *TaskWorker) handlePauseTask(wr http.ResponseWriter, r *http.Request) {
	var req ControlTaskReq
	if !decodeJSON(wr, r, &req) {
		return
	}
	state, err := w.requestPauseState(req)
	if err != nil {
		writeStateMachineError(wr, err)
		return
	}
	switch state.outcome {
	case domain.ControlStaleProcess:
		writeError(wr, http.StatusConflict, "STALE_PROCESS", "process_id does not match")
	case domain.ControlRetained:
		writePauseHandoffResponse(wr, state.retained, state.processID)
	case domain.ControlMatched:
		w.awaitPauseHandoff(wr, r, state)
	default:
		writeJSON(wr, http.StatusOK, ControlTaskResp{Accepted: true, Found: false, ProcessID: state.processID})
	}
}

func (w *TaskWorker) awaitPauseHandoff(wr http.ResponseWriter, r *http.Request, state pauseRequestState) {
	if state.target == nil {
		writeJSON(wr, http.StatusOK, ControlTaskResp{Accepted: true, Found: false, ProcessID: state.processID})
		return
	}
	if !waitForActiveDone(r.Context(), state.target) {
		writeJSON(wr, http.StatusGatewayTimeout, ControlTaskResp{
			Accepted:  false,
			Found:     true,
			ProcessID: state.processID,
			Reason:    "pause checkpoint handoff did not complete before the request deadline",
		})
		return
	}
	result, resultPID, ok := w.lookupPauseHandoff(state.assign)
	if !ok {
		writeJSON(wr, http.StatusGatewayTimeout, ControlTaskResp{
			Accepted:  false,
			Found:     true,
			ProcessID: resultPID,
			Reason:    "pause checkpoint handoff was not confirmed",
		})
		return
	}
	writePauseHandoffResponse(wr, result, resultPID)
}

func (w *TaskWorker) lookupPauseHandoff(assign executor.AssignedTask) (domain.PauseHandoffResult, string, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stateMachine == nil {
		return domain.PauseHandoffResult{}, w.processID, false
	}
	key := domain.PauseHandoffKey{
		ProcessID:  assign.ProcessID,
		LeaseID:    assign.LeaseID,
		TaskID:     assign.TaskID,
		Generation: assign.Generation,
		Attempt:    assign.Attempt,
	}
	return w.stateMachine.LookupPauseHandoff(key)
}

func writePauseHandoffResponse(wr http.ResponseWriter, result domain.PauseHandoffResult, processID string) {
	writeJSON(wr, result.NormalizedStatus(), ControlTaskResp{
		Accepted:  result.Accepted,
		Found:     true,
		ProcessID: processID,
		Reason:    result.NormalizedReason(),
	})
}

func writeStateMachineError(wr http.ResponseWriter, err error) {
	if errors.Is(err, turnrt.ErrClosed) {
		writeError(wr, http.StatusServiceUnavailable, "WORKER_STOPPING", "worker is stopping")
		return
	}
	msg := "worker state machine unavailable"
	if err != nil {
		msg = err.Error()
	}
	writeError(wr, http.StatusInternalServerError, "INTERNAL", msg)
}

func waitForActiveDone(ctx context.Context, act *activeTask) bool {
	if act == nil || act.done == nil {
		return true
	}
	select {
	case <-act.done:
		return true
	case <-ctx.Done():
		select {
		case <-act.done:
			return true
		default:
			return false
		}
	}
}

func (w *TaskWorker) resolveSecrets(ctx context.Context, req StartTaskReq) (*secrets.ResolvedSecrets, error) {
	resolved, err := w.opts.SecretResolver.Resolve(ctx, req.Spec.Owner, req.Spec.SecretRefs)
	if err == nil {
		if resolved == nil {
			return secrets.NewEmpty(), nil
		}
		return resolved, nil
	}
	var resolveErr *secrets.ResolveError
	if errors.As(err, &resolveErr) {
		return nil, resolveErr
	}
	return nil, &secrets.ResolveError{Code: secrets.CodeResolutionFailed, Reason: "secret resolution failed"}
}

func assignedTaskFromReq(req StartTaskReq, processID, appID string) executor.AssignedTask {
	return executor.AssignedTask{
		TaskID:            req.TaskID,
		Spec:              req.Spec,
		Generation:        req.Generation,
		Attempt:           req.Attempt,
		LeaseID:           req.LeaseID,
		LeaseKey:          req.LeaseKey,
		ProcessID:         processID,
		AppID:             appID,
		CheckpointSeq:     req.CheckpointSeq,
		CheckpointDigest:  req.CheckpointDigest,
		CheckpointBlobKey: req.CheckpointBlobKey,
		DecisionAnswer:    append(json.RawMessage(nil), req.DecisionAnswer...),
		LastAttemptReason: req.LastAttemptReason,
	}
}

func writeReserveError(wr http.ResponseWriter, err error) {
	var resolveErr *secrets.ResolveError
	if errors.As(err, &resolveErr) {
		writeResolveError(wr, resolveErr)
		return
	}
	switch {
	case errors.Is(err, turnrt.ErrClosed):
		writeError(wr, http.StatusServiceUnavailable, "WORKER_STOPPING", "worker is stopping")
	case errors.Is(err, errInvalidTaskID):
		writeError(wr, http.StatusBadRequest, "INVALID_INPUT", "task_id is required")
	case errors.Is(err, ErrStaleProcess):
		writeError(wr, http.StatusConflict, "STALE_PROCESS", "process_id does not match")
	case errors.Is(err, ErrWorkerCapacity):
		writeError(wr, http.StatusConflict, "CAPACITY_EXHAUSTED", err.Error())
	case errors.Is(err, ErrUnsupportedExecutor):
		writeError(wr, http.StatusUnprocessableEntity, "UNSUPPORTED_EXECUTOR", err.Error())
	case errors.Is(err, ErrVersionedExecutorUnavailable):
		writeError(wr, http.StatusUnprocessableEntity, "UNSUPPORTED_EXECUTOR", err.Error())
	case errors.Is(err, ErrEmergencyStop):
		writeError(wr, http.StatusConflict, "EMERGENCY_STOP", err.Error())
	case errors.Is(err, ErrWorkerDraining):
		writeError(wr, http.StatusServiceUnavailable, "WORKER_DRAINING", err.Error())
	case errors.Is(err, executor.ErrSandboxPermissionDenied):
		writeError(wr, http.StatusForbidden, "SANDBOX_PERMISSION_DENIED", err.Error())
	case errors.Is(err, executor.ErrSandboxInvalidArgument):
		writeError(wr, http.StatusBadRequest, "SANDBOX_INVALID_ARGUMENT", err.Error())
	default:
		writeError(wr, http.StatusInternalServerError, "INTERNAL", err.Error())
	}
}

func writeResolveError(wr http.ResponseWriter, err *secrets.ResolveError) {
	writeError(wr, secretErrorStatus(err.Code), string(err.Code), err.Error())
}

func secretErrorStatus(code secrets.ErrorCode) int {
	switch code {
	case secrets.CodeInvalidOwner, secrets.CodeOwnerUnauthorized, secrets.CodeScopeUnauthorized:
		return http.StatusForbidden
	case secrets.CodeInvalidRef, secrets.CodeSourceMissing, secrets.CodeSourceEmpty:
		return http.StatusUnprocessableEntity
	default:
		return http.StatusInternalServerError
	}
}

func decodeSingleJSONStream(body io.Reader, dst any, optional bool) error {
	decoder := json.NewDecoder(body)
	if err := decoder.Decode(dst); err != nil {
		if optional && errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err != nil {
			return err
		}
		return errors.New("trailing JSON data")
	}
	return nil
}

func decodeJSON(wr http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(wr, r.Body, maxControlBodyBytes)
	if err := decodeSingleJSONStream(r.Body, dst, false); err != nil {
		writeError(wr, http.StatusBadRequest, "INVALID_INPUT", "invalid JSON body")
		return false
	}
	return true
}

func decodeOptionalJSON(wr http.ResponseWriter, r *http.Request, dst any) bool {
	if r.Body == nil {
		return true
	}
	r.Body = http.MaxBytesReader(wr, r.Body, maxControlBodyBytes)
	if err := decodeSingleJSONStream(r.Body, dst, true); err != nil {
		writeError(wr, http.StatusBadRequest, "INVALID_INPUT", "invalid JSON body")
		return false
	}
	return true
}

func writeJSON(wr http.ResponseWriter, status int, body any) {
	wr.Header().Set("Content-Type", "application/json")
	wr.WriteHeader(status)
	_ = json.NewEncoder(wr).Encode(body)
}

func writeError(wr http.ResponseWriter, status int, code, message string) {
	writeJSON(wr, status, map[string]string{"code": code, "message": message})
}
