package worker

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/dapr/go-sdk/service/common"
	"github.com/go-chi/chi/v5"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

const maxControlBodyBytes = 4 << 20

// Handler returns the Dapr service-invocation mux for this worker.
func (w *TaskWorker) Handler() http.Handler {
	return w.Mux()
}

// Mux returns the unauthenticated Dapr service-invocation router.
func (w *TaskWorker) Mux() *chi.Mux {
	return w.MuxWithAppToken("")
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
	mux.Post("/pause_task", w.handlePauseTask)
	mux.Post("/sidecar_ask", w.handleSidecarAsk)
	mux.Post("/sidecar_get", w.handleSidecarGet)
	mux.Post("/sidecar_reset", w.handleSidecarReset)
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

func (w *TaskWorker) handlePing(wr http.ResponseWriter, r *http.Request) {
	var req registry.PingRequest
	if !decodeOptionalJSON(wr, r, &req) {
		return
	}
	pid := w.ProcessID()
	if req.ProcessID != "" && req.ProcessID != pid {
		writeError(wr, http.StatusConflict, "STALE_PROCESS", "process_id does not match")
		return
	}
	writeJSON(wr, http.StatusOK, registry.PingResponse{
		OK: true, ProcessID: pid, AppID: w.AppID(), ActiveTasks: w.ActiveTasks(),
	})
}

func (w *TaskWorker) handleStartTask(wr http.ResponseWriter, r *http.Request) {
	var req StartTaskReq
	if !decodeJSON(wr, r, &req) {
		return
	}
	if req.TaskID == "" {
		req.TaskID = req.Spec.TaskID
	}
	key, duplicate, err := w.reserveTask(r.Context(), req)
	if err != nil {
		writeReserveError(wr, err)
		return
	}
	if duplicate {
		writeJSON(wr, http.StatusOK, StartTaskResp{Accepted: true, Duplicate: true, ProcessID: w.ProcessID()})
		return
	}
	act := w.lookupActive(key)
	if act == nil {
		writeError(wr, http.StatusConflict, "TASK_NOT_ACTIVE", "task reservation disappeared")
		return
	}
	go w.runTask(act)
	writeJSON(wr, http.StatusOK, StartTaskResp{Accepted: true, ProcessID: w.ProcessID()})
}

func (w *TaskWorker) handleAbortTask(wr http.ResponseWriter, r *http.Request) {
	var req ControlTaskReq
	if !decodeJSON(wr, r, &req) {
		return
	}
	if req.ProcessID != "" && req.ProcessID != w.ProcessID() {
		writeError(wr, http.StatusConflict, "STALE_PROCESS", "process_id does not match")
		return
	}
	found := w.controlActive(req, func(act *activeTask) {
		act.aborted = true
		act.revokeProxy()
		act.cancel()
	})
	writeJSON(wr, http.StatusOK, ControlTaskResp{Accepted: true, Found: found, ProcessID: w.ProcessID()})
}

func (w *TaskWorker) handlePauseTask(wr http.ResponseWriter, r *http.Request) {
	var req ControlTaskReq
	if !decodeJSON(wr, r, &req) {
		return
	}
	if req.ProcessID != "" && req.ProcessID != w.ProcessID() {
		writeError(wr, http.StatusConflict, "STALE_PROCESS", "process_id does not match")
		return
	}
	if result, ok := w.retainedPauseHandoff(req); ok {
		writePauseHandoffResponse(wr, result, w.ProcessID())
		return
	}
	var target *activeTask
	found := w.controlActive(req, func(act *activeTask) {
		w.markPauseRequestedLocked(act)
		target = act
	})
	if !found || target == nil {
		writeJSON(wr, http.StatusOK, ControlTaskResp{Accepted: true, Found: false, ProcessID: w.ProcessID()})
		return
	}
	if !waitForActiveDone(r.Context(), target) {
		writeJSON(wr, http.StatusGatewayTimeout, ControlTaskResp{
			Accepted:  false,
			Found:     true,
			ProcessID: w.ProcessID(),
			Reason:    "pause checkpoint handoff did not complete before the request deadline",
		})
		return
	}
	result, ok := w.pauseHandoffForAssign(target.assign)
	if !ok {
		writeJSON(wr, http.StatusGatewayTimeout, ControlTaskResp{
			Accepted:  false,
			Found:     true,
			ProcessID: w.ProcessID(),
			Reason:    "pause checkpoint handoff was not confirmed",
		})
		return
	}
	writePauseHandoffResponse(wr, result, w.ProcessID())
}

func (w *TaskWorker) markPauseRequestedLocked(act *activeTask) {
	if act == nil || act.paused {
		return
	}
	act.paused = true
	act.pauseEpoch++
	act.pauseAccepted = false
	act.pauseErr = nil
	act.pauseOnce.Do(func() { close(act.pauseCh) })
}

func (w *TaskWorker) retainedPauseHandoff(req ControlTaskReq) (pauseHandoffResult, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	key := pauseHandoffKeyForControl(req, w.processID)
	return w.pauseHandoffs.lookup(key)
}

func (w *TaskWorker) pauseHandoffForAssign(assign executor.AssignedTask) (pauseHandoffResult, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	key := pauseHandoffKeyForAssign(assign, w.processID)
	return w.pauseHandoffs.lookup(key)
}

func writePauseHandoffResponse(wr http.ResponseWriter, result pauseHandoffResult, processID string) {
	writeJSON(wr, result.httpStatus(), result.response(processID))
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

func (w *TaskWorker) reserveTask(ctx context.Context, req StartTaskReq) (string, bool, error) {
	key, duplicate, err := w.precheckReservation(req)
	if err != nil || duplicate {
		return key, duplicate, err
	}
	resolved, err := w.resolveSecrets(ctx, req)
	if err != nil {
		return "", false, err
	}
	key, duplicate, err = w.commitReservation(req, key, resolved)
	if err != nil || duplicate {
		return key, duplicate, err
	}
	if err := w.attachLLMProxy(ctx, key, req); err != nil {
		return "", false, err
	}
	return key, false, nil
}

func (w *TaskWorker) precheckReservation(req StartTaskReq) (string, bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if req.ProcessID != w.processID {
		return "", false, ErrStaleProcess
	}
	if w.findDuplicateLocked(req) {
		return activeKey(req.LeaseID, req.TaskID), true, nil
	}
	if len(w.active) >= w.opts.Capacity.MaxConcurrency {
		return "", false, ErrWorkerCapacity
	}
	if _, ok := w.executors.Lookup(req.Spec.Executor); !ok {
		return "", false, ErrUnsupportedExecutor
	}
	return activeKey(req.LeaseID, req.TaskID), false, nil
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

func (w *TaskWorker) commitReservation(req StartTaskReq, key string, resolved *secrets.ResolvedSecrets) (string, bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if req.ProcessID != w.processID {
		resolved.Clear()
		return "", false, ErrStaleProcess
	}
	if w.findDuplicateLocked(req) {
		resolved.Clear()
		return key, true, nil
	}
	if len(w.active) >= w.opts.Capacity.MaxConcurrency {
		resolved.Clear()
		return "", false, ErrWorkerCapacity
	}
	if _, ok := w.executors.Lookup(req.Spec.Executor); !ok {
		resolved.Clear()
		return "", false, ErrUnsupportedExecutor
	}
	ctx, cancel := context.WithCancel(w.runCtx)
	assign := assignedTaskFromReq(req, w.processID, w.appID)
	w.pauseHandoffs.remove(pauseHandoffKeyForAssign(assign, w.processID))
	w.active[key] = &activeTask{
		ctx:      ctx,
		assign:   assign,
		cancel:   cancel,
		done:     make(chan struct{}),
		pauseCh:  make(chan struct{}),
		secrets:  resolved,
		sessions: executor.NewSessionRegistry(),
	}
	return key, false, nil
}

func (w *TaskWorker) findDuplicateLocked(req StartTaskReq) bool {
	if w.completed.matches(w.processID, req.LeaseID, attemptIdentityForStart(req)) {
		return true
	}
	for _, act := range w.active {
		if assignmentMatches(act.assign, req) {
			return true
		}
	}
	return false
}

func assignmentMatches(assign executor.AssignedTask, req StartTaskReq) bool {
	if req.LeaseID != "" && assign.LeaseID == req.LeaseID {
		return true
	}
	return assign.TaskID == req.TaskID && assign.Generation == req.Generation &&
		assign.Attempt == req.Attempt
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
	}
}

func activeKey(leaseID, taskID string) string {
	if leaseID != "" {
		return leaseID
	}
	return taskID
}

func (w *TaskWorker) lookupActive(key string) *activeTask {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.active[key]
}

func (w *TaskWorker) controlActive(req ControlTaskReq, apply func(*activeTask)) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for key, act := range w.active {
		if req.LeaseID != "" && act.assign.LeaseID != req.LeaseID {
			continue
		}
		if act.assign.TaskID != req.TaskID || act.assign.Generation != req.Generation {
			continue
		}
		if req.Attempt != 0 && act.assign.Attempt != req.Attempt {
			continue
		}
		apply(act)
		if w.active[key] == act {
			return true
		}
	}
	return false
}

func writeReserveError(wr http.ResponseWriter, err error) {
	var resolveErr *secrets.ResolveError
	if errors.As(err, &resolveErr) {
		writeResolveError(wr, resolveErr)
		return
	}
	switch {
	case errors.Is(err, ErrStaleProcess):
		writeError(wr, http.StatusConflict, "STALE_PROCESS", "process_id does not match")
	case errors.Is(err, ErrWorkerCapacity):
		writeError(wr, http.StatusConflict, "CAPACITY_EXHAUSTED", err.Error())
	case errors.Is(err, ErrUnsupportedExecutor):
		writeError(wr, http.StatusUnprocessableEntity, "UNSUPPORTED_EXECUTOR", err.Error())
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

func (w *TaskWorker) sidecarManager() *SidecarManager {
	if w == nil {
		return nil
	}
	return w.sidecar
}

func (w *TaskWorker) handleSidecarAsk(wr http.ResponseWriter, r *http.Request) {
	var req SidecarAskRequest
	if !decodeJSON(wr, r, &req) {
		return
	}
	if err := validateSidecarIdentity(req.RunID, req.NodeAddr); err != nil {
		writeJSON(wr, http.StatusOK, sidecarAskEnvelope(err))
		return
	}
	manager := w.sidecarManager()
	if manager == nil {
		writeJSON(wr, http.StatusOK, sidecarAskEnvelope(NewSidecarError(SidecarErrorNodeNotRunning, ErrSidecarNodeNotRunning)))
		return
	}
	resp, err := manager.Ask(r.Context(), req)
	if err != nil {
		writeJSON(wr, http.StatusOK, sidecarAskEnvelope(err))
		return
	}
	writeJSON(wr, http.StatusOK, resp)
}

func (w *TaskWorker) handleSidecarGet(wr http.ResponseWriter, r *http.Request) {
	var req SidecarGetRequest
	if !decodeJSON(wr, r, &req) {
		return
	}
	if err := validateSidecarIdentity(req.RunID, req.NodeAddr); err != nil {
		writeJSON(wr, http.StatusOK, sidecarGetEnvelope(err))
		return
	}
	manager := w.sidecarManager()
	if manager == nil {
		writeJSON(wr, http.StatusOK, SidecarGetResponse{Roles: []SidecarSessionStatus{}})
		return
	}
	resp, err := manager.Get(r.Context(), req)
	if err != nil {
		writeJSON(wr, http.StatusOK, sidecarGetEnvelope(err))
		return
	}
	writeJSON(wr, http.StatusOK, resp)
}

func (w *TaskWorker) handleSidecarReset(wr http.ResponseWriter, r *http.Request) {
	var req SidecarResetRequest
	if !decodeJSON(wr, r, &req) {
		return
	}
	if err := validateSidecarIdentity(req.RunID, req.NodeAddr); err != nil {
		writeJSON(wr, http.StatusOK, sidecarResetEnvelope(err))
		return
	}
	manager := w.sidecarManager()
	if manager == nil {
		writeJSON(wr, http.StatusOK, SidecarResetResponse{})
		return
	}
	resp, err := manager.Reset(r.Context(), req)
	if err != nil {
		writeJSON(wr, http.StatusOK, sidecarResetEnvelope(err))
		return
	}
	writeJSON(wr, http.StatusOK, resp)
}

func validateSidecarIdentity(runID, nodeAddr string) error {
	if strings.TrimSpace(runID) == "" || strings.TrimSpace(nodeAddr) == "" {
		return NewSidecarError(SidecarErrorInvalidArgument, ErrSidecarInvalidArgument, "run_id and node_addr are required")
	}
	return nil
}

func sidecarAskEnvelope(err error) SidecarAskResponse {
	code, message := sidecarErrorCode(err)
	return SidecarAskResponse{ErrorCode: code, Error: message}
}

func sidecarGetEnvelope(err error) SidecarGetResponse {
	code, message := sidecarErrorCode(err)
	return SidecarGetResponse{Roles: []SidecarSessionStatus{}, ErrorCode: code, Error: message}
}

func sidecarResetEnvelope(err error) SidecarResetResponse {
	code, message := sidecarErrorCode(err)
	return SidecarResetResponse{ErrorCode: code, Error: message}
}

func decodeJSON(wr http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(wr, r.Body, maxControlBodyBytes)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(dst); err != nil {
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
	err := json.NewDecoder(r.Body).Decode(dst)
	if err == nil || errors.Is(err, io.EOF) {
		return true
	}
	writeError(wr, http.StatusBadRequest, "INVALID_INPUT", "invalid JSON body")
	return false
}

func writeJSON(wr http.ResponseWriter, status int, body any) {
	wr.Header().Set("Content-Type", "application/json")
	wr.WriteHeader(status)
	_ = json.NewEncoder(wr).Encode(body)
}

func writeError(wr http.ResponseWriter, status int, code, message string) {
	writeJSON(wr, status, map[string]string{"code": code, "message": message})
}
