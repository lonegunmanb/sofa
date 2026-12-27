package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	taskdomain "github.com/lonegunmanb/sofa/nib/actor/task/domain"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/sched"
	"github.com/lonegunmanb/sofa/nib/worker"
)

const maxJSONBodyBytes = 4 << 20

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) requireTaskClient(w http.ResponseWriter) bool {
	if s.cfg.Tasks == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "TASK_SERVICE_UNAVAILABLE", "task actor client is not configured")
		return false
	}
	return true
}

func (s *Server) requireRegistryClient(w http.ResponseWriter) bool {
	if s.cfg.Registry == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "REGISTRY_SERVICE_UNAVAILABLE", "process registry client is not configured")
		return false
	}
	return true
}

func (s *Server) handleSubmitTask(w http.ResponseWriter, r *http.Request) {
	var req task.SubmitTaskReq
	if !decodeJSONBody(w, r, &req, maxJSONBodyBytes) {
		return
	}
	if !s.requireMutateRole(w, r) {
		return
	}
	if !s.requireNamespace(w, r, req.Spec.Owner.Namespace) {
		return
	}
	if !s.requireTaskClient(w) {
		return
	}
	if len(req.Spec.DependsOn) > 0 {
		s.submitDependentTask(w, r, &req)
		return
	}
	if err := validateTaskSecretRefs(req.Spec.SecretRefs); err != nil {
		writeAPIError(w, http.StatusUnprocessableEntity, "INVALID_SECRET_REF", "task secret_refs are invalid")
		return
	}
	resp, err := s.cfg.Tasks.SubmitTask(r.Context(), &req)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "TASK_SERVICE_ERROR", err.Error())
		return
	}
	if resp == nil {
		writeAPIError(w, http.StatusBadGateway, "TASK_SERVICE_ERROR", "task actor returned no response")
		return
	}
	if !resp.Accepted {
		writeAPIError(w, http.StatusConflict, "TASK_REJECTED", reasonOrDefault(resp.Reason, "task submission rejected"))
		return
	}
	if s.cfg.Dispatcher != nil {
		if err := s.cfg.Dispatcher.EnsureQueuedDurable(r.Context(), resp.TaskID, resp.Generation); err != nil {
			writeAPIError(w, http.StatusBadGateway, "TASK_SERVICE_ERROR", err.Error())
			return
		}
	}
	s.publishTaskEvent("task_submitted", map[string]any{
		"task_id":    resp.TaskID,
		"generation": resp.Generation,
		"status":     resp.Status,
	})
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleGetTask(w http.ResponseWriter, r *http.Request) {
	if !s.requireTaskClient(w) {
		return
	}
	taskID := strings.TrimSpace(chi.URLParam(r, "task_id"))
	if taskID == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_TASK_ID", "task_id is required")
		return
	}
	generation, err := parseUintQuery(r, "generation")
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_INPUT", "generation must be a non-negative integer")
		return
	}
	resp, err := s.cfg.Tasks.GetTask(r.Context(), &task.GetTaskReq{TaskID: taskID, Generation: generation})
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "TASK_SERVICE_ERROR", err.Error())
		return
	}
	if resp == nil || !resp.Found {
		writeAPIError(w, http.StatusNotFound, "TASK_NOT_FOUND", "task not found")
		return
	}
	if !s.requireNamespace(w, r, resp.Spec.Owner.Namespace) {
		return
	}
	if err := validateTaskSecretRefs(resp.Spec.SecretRefs); err != nil {
		writeAPIError(w, http.StatusBadGateway, "TASK_STATE_INVALID", "task state contains invalid secret_refs")
		return
	}
	if s.cfg.Dispatcher != nil &&
		(resp.Status == model.TaskStatusQueued || resp.Status == model.TaskStatusClaiming) {
		s.cfg.Dispatcher.TrackTask(taskID, resp.Generation)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handlePauseTask(w http.ResponseWriter, r *http.Request) {
	if !s.requireMutateRole(w, r) {
		return
	}
	if !s.requireTaskClient(w) {
		return
	}
	var req task.PauseTaskReq
	if !decodeOptionalJSONBody(w, r, &req, maxJSONBodyBytes) {
		return
	}
	req.TaskID = strings.TrimSpace(chi.URLParam(r, "task_id"))
	if req.TaskID == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_TASK_ID", "task_id is required")
		return
	}
	snap, ok := s.prepareControlSnapshot(r.Context(), w, req.TaskID, &req.Generation, &req.ControlVersion)
	if !ok {
		return
	}
	if !s.requireTaskSnapshotNamespace(w, r, snap) {
		return
	}
	if snap != nil && snap.Status == clientTaskStatusDecisionAnswered {
		writeAPIError(w, http.StatusConflict, "CONTROL_REJECTED", "answered task cannot pause; resume or cancel instead")
		return
	}
	if snap != nil && snap.Status.IsTerminal() {
		writeAPIError(w, http.StatusConflict, "CONTROL_REJECTED", "terminal task cannot pause")
		return
	}
	replay := isPauseReplay(&req, snap)
	if snap != nil && !replay && req.ControlVersion <= snap.ControlVersion {
		writeAPIError(w, http.StatusConflict, "CONTROL_VERSION_STALE", "control_version must strictly increase")
		return
	}
	if snap != nil && !replay {
		if err := s.forwardWorkerPause(r.Context(), req.TaskID, snap); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				writeAPIError(w, http.StatusGatewayTimeout, "WORKER_PAUSE_TIMEOUT", err.Error())
			} else {
				writeAPIError(w, http.StatusBadGateway, "WORKER_PAUSE_FAILED", err.Error())
			}
			return
		}
	}
	resp, err := s.cfg.Tasks.PauseTask(r.Context(), &req)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "TASK_SERVICE_ERROR", err.Error())
		return
	}
	if resp == nil {
		writeAPIError(w, http.StatusBadGateway, "TASK_SERVICE_ERROR", "task actor returned no response")
		return
	}
	if !resp.Accepted {
		writeAPIError(w, http.StatusConflict, "CONTROL_REJECTED", reasonOrDefault(resp.Reason, "pause rejected"))
		return
	}
	s.wakeDispatcher()
	s.publishTaskEvent("task_paused", map[string]any{"task_id": req.TaskID, "generation": req.Generation, "status": resp.Status})
	writeJSON(w, http.StatusOK, resp)
}

// wakeDispatcher nudges the dispatcher after a task control action that may
// have released a worker slot.
func (s *Server) wakeDispatcher() {
	if s != nil && s.cfg.Dispatcher != nil {
		s.cfg.Dispatcher.Wake()
	}
}

func (s *Server) handleEnqueueTaskDecision(w http.ResponseWriter, r *http.Request) {
	if !s.requireMutateRole(w, r) {
		return
	}
	if !s.requireTaskClient(w) {
		return
	}
	var req worker.EnqueueDecisionReq
	if !decodeOptionalJSONBody(w, r, &req, maxJSONBodyBytes) {
		return
	}
	req.TaskID = strings.TrimSpace(chi.URLParam(r, "task_id"))
	if req.TaskID == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_TASK_ID", "task_id is required")
		return
	}
	snap, err := s.controlSnapshot(r.Context(), req.TaskID, req.Generation)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "TASK_SERVICE_ERROR", err.Error())
		return
	}
	if !s.requireTaskSnapshotNamespace(w, r, snap) {
		return
	}
	if snap == nil {
		writeAPIError(w, http.StatusNotFound, "TASK_NOT_FOUND", "task not found")
		return
	}
	req.Generation = snap.Generation
	req.Attempt = snap.Attempt
	targetReq, appID, err := s.workerControlTarget(r.Context(), req.TaskID, snap)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "WORKER_DECISION_FAILED", err.Error())
		return
	}
	if targetReq == nil || appID == "" {
		writeJSON(w, http.StatusOK, worker.EnqueueDecisionResp{
			Accepted: true, Found: false, Reason: "no active worker lease",
		})
		return
	}
	req.ProcessID = targetReq.ProcessID
	if strings.TrimSpace(req.LeaseID) == "" {
		req.LeaseID = targetReq.LeaseID
	}
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
	defer cancel()
	resp, err := s.cfg.Workers.EnqueueDecision(callCtx, appID, &req)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "WORKER_DECISION_FAILED", err.Error())
		return
	}
	if resp == nil {
		writeAPIError(w, http.StatusBadGateway, "WORKER_DECISION_FAILED", "worker returned no response")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func isPauseReplay(req *task.PauseTaskReq, snap *task.GetTaskResp) bool {
	if req == nil || snap == nil {
		return false
	}
	if !snap.ManualPaused {
		return false
	}
	if req.Generation != snap.Generation || req.ControlVersion != snap.ControlVersion {
		return false
	}
	return snap.Status == model.TaskStatusPausing || snap.Status == model.TaskStatusPaused
}

func (s *Server) handleResumeTask(w http.ResponseWriter, r *http.Request) {
	if !s.requireMutateRole(w, r) {
		return
	}
	if !s.requireTaskClient(w) {
		return
	}
	var req task.ResumeTaskReq
	if !decodeOptionalJSONBody(w, r, &req, maxJSONBodyBytes) {
		return
	}
	req.TaskID = strings.TrimSpace(chi.URLParam(r, "task_id"))
	if req.TaskID == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_TASK_ID", "task_id is required")
		return
	}
	snap, ok := s.fetchTaskSnapshot(w, r.Context(), req.TaskID, req.Generation)
	if !ok {
		return
	}
	if !s.requireNamespace(w, r, snap.Spec.Owner.Namespace) {
		return
	}
	if req.Generation == 0 {
		req.Generation = snap.Generation
	}
	needsDecision := taskdomain.RequiresDecisionIDForResume(snap.Status, snap.PendingDecisionID, snap.DecisionAnswer)
	if needsDecision && (req.DecisionID == "" || req.DecisionID != snap.PendingDecisionID) {
		writeAPIError(w, http.StatusConflict, "DECISION_ID_MISMATCH", "decision_id must match the pending decision answer")
		return
	}
	if req.ControlVersion == 0 {
		req.ControlVersion = snap.ControlVersion + 1
	}
	if s.isResumeReplay(&req, snap) {
		// The original fenced request already committed with this control
		// version. Repair/confirm durable dispatch registration when it is
		// still queued, but never replay an attempt that already advanced.
		s.completeResumeAcceptance(w, r, &req, snap.Status)
		return
	}
	if req.ControlVersion <= snap.ControlVersion {
		writeAPIError(w, http.StatusConflict, "CONTROL_VERSION_STALE", "control_version must strictly increase")
		return
	}
	resp, err := s.cfg.Tasks.ResumeTask(r.Context(), &req)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "TASK_SERVICE_ERROR", err.Error())
		return
	}
	if resp == nil {
		writeAPIError(w, http.StatusBadGateway, "TASK_SERVICE_ERROR", "task actor returned no response")
		return
	}
	if !resp.Accepted {
		writeAPIError(w, http.StatusConflict, "RESUME_REJECTED", reasonOrDefault(resp.Reason, "resume rejected"))
		return
	}
	if req.Source != task.PauseSourceEvacuation && s.cfg.Dispatcher != nil {
		s.cfg.Dispatcher.ClearEvacuationIntent(r.Context(), req.TaskID)
	}
	s.recordResumeCommit(&req)
	s.completeResumeAcceptance(w, r, &req, resp.Status)
}

func (s *Server) completeResumeAcceptance(
	w http.ResponseWriter,
	r *http.Request,
	req *task.ResumeTaskReq,
	status model.TaskStatus,
) {
	if status == model.TaskStatusQueued || status == model.TaskStatusClaiming {
		if s.cfg.Dispatcher != nil {
			if err := s.cfg.Dispatcher.EnsureQueuedDurable(r.Context(), req.TaskID, req.Generation); err != nil {
				writeAPIError(w, http.StatusBadGateway, "TASK_SERVICE_ERROR", err.Error())
				return
			}
		}
		s.publishTaskEvent("task_resumed", map[string]any{"task_id": req.TaskID, "generation": req.Generation, "status": status})
	}
	writeJSON(w, http.StatusOK, &task.ResumeTaskResp{Accepted: true, Status: status})
}

func (s *Server) handleCancelTask(w http.ResponseWriter, r *http.Request) {
	if !s.requireMutateRole(w, r) {
		return
	}
	if !s.requireTaskClient(w) {
		return
	}
	var req task.CancelTaskReq
	if !decodeOptionalJSONBody(w, r, &req, maxJSONBodyBytes) {
		return
	}
	req.TaskID = strings.TrimSpace(chi.URLParam(r, "task_id"))
	if req.TaskID == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_TASK_ID", "task_id is required")
		return
	}
	snap, ok := s.prepareControlSnapshot(r.Context(), w, req.TaskID, &req.Generation, &req.ControlVersion)
	if !ok {
		return
	}
	if !s.requireTaskSnapshotNamespace(w, r, snap) {
		return
	}
	resp, err := s.cfg.Tasks.CancelTask(r.Context(), &req)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "TASK_SERVICE_ERROR", err.Error())
		return
	}
	if resp == nil {
		writeAPIError(w, http.StatusBadGateway, "TASK_SERVICE_ERROR", "task actor returned no response")
		return
	}
	if !resp.Accepted {
		writeAPIError(w, http.StatusConflict, "CONTROL_REJECTED", reasonOrDefault(resp.Reason, "cancel rejected"))
		return
	}
	abortReq, abortAppID := cancelAbortTargetFromResp(req.TaskID, resp)
	if abortReq == nil || strings.TrimSpace(abortAppID) == "" {
		fallbackReq, fallbackAppID := s.bestEffortWorkerControlTarget(r.Context(), req.TaskID, snap)
		abortReq, abortAppID = mergeCancelTarget(req.TaskID, resp, fallbackReq, fallbackAppID)
	}
	s.forwardWorkerAbortTarget(r.Context(), abortAppID, abortReq)
	s.wakeDispatcher()
	s.publishTaskEvent("task_canceled", map[string]any{"task_id": req.TaskID, "generation": req.Generation, "status": resp.Status})
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAckTask(w http.ResponseWriter, r *http.Request) {
	if !s.requireMutateRole(w, r) {
		return
	}
	if !s.requireTaskClient(w) {
		return
	}
	var req task.AckTaskTerminalReq
	if !decodeOptionalJSONBody(w, r, &req, maxJSONBodyBytes) {
		return
	}
	req.TaskID = strings.TrimSpace(chi.URLParam(r, "task_id"))
	if req.TaskID == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_TASK_ID", "task_id is required")
		return
	}
	if req.AckedAt.IsZero() {
		req.AckedAt = s.now()
	}
	snap, err := s.controlSnapshot(r.Context(), req.TaskID, req.Generation)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "TASK_SERVICE_ERROR", err.Error())
		return
	}
	if !s.requireTaskSnapshotNamespace(w, r, snap) {
		return
	}
	resp, err := s.cfg.Tasks.AckTaskTerminal(r.Context(), &req)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "TASK_SERVICE_ERROR", err.Error())
		return
	}
	if resp == nil {
		writeAPIError(w, http.StatusBadGateway, "TASK_SERVICE_ERROR", "task actor returned no response")
		return
	}
	if !resp.Accepted {
		writeAPIError(w, http.StatusConflict, "ACK_REJECTED", reasonOrDefault(resp.Reason, "ack rejected"))
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) prepareControlSnapshot(
	ctx context.Context,
	w http.ResponseWriter,
	taskID string,
	generation, controlVersion *uint64,
) (*task.GetTaskResp, bool) {
	snap, err := s.controlSnapshot(ctx, taskID, *generation)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "TASK_SERVICE_ERROR", err.Error())
		return nil, false
	}
	if *controlVersion != 0 {
		if snap != nil && *generation == 0 {
			*generation = snap.Generation
		}
		return snap, true
	}
	if snap == nil {
		*controlVersion = 1
		return nil, true
	}
	if *generation == 0 {
		*generation = snap.Generation
	}
	*controlVersion = snap.ControlVersion + 1
	return snap, true
}

func (s *Server) controlSnapshot(ctx context.Context, taskID string, generation uint64) (*task.GetTaskResp, error) {
	snap, err := s.cfg.Tasks.GetTask(ctx, &task.GetTaskReq{TaskID: taskID, Generation: generation})
	if err != nil {
		return nil, err
	}
	if snap == nil || !snap.Found {
		return nil, nil
	}
	return snap, nil
}

func (s *Server) workerControlTarget(
	ctx context.Context,
	taskID string,
	snap *task.GetTaskResp,
) (*worker.ControlTaskReq, string, error) {
	if snap == nil || (strings.TrimSpace(snap.LeaseID) == "" && strings.TrimSpace(snap.LeaseKey) == "") {
		return nil, "", nil
	}
	if s.cfg.Workers == nil || s.cfg.Registry == nil {
		return nil, "", errors.New("worker control is unavailable for an active lease")
	}
	list, err := s.cfg.Registry.ListProcesses(ctx, &registry.ListProcessesReq{})
	if err != nil {
		return nil, "", fmt.Errorf("list worker leases: %w", err)
	}
	if list == nil {
		return nil, "", errors.New("worker registry returned no leases")
	}
	lease := findTaskLease(list.Leases, snap.LeaseID, snap.LeaseKey, taskID)
	if lease == nil || strings.TrimSpace(lease.AppID) == "" {
		return nil, "", nil
	}
	req := &worker.ControlTaskReq{
		TaskID:     taskID,
		Generation: snap.Generation,
		Attempt:    snap.Attempt,
		LeaseID:    firstNonEmpty(snap.LeaseID, lease.LeaseID),
		ProcessID:  lease.ProcessID,
	}
	return req, lease.AppID, nil
}

func (s *Server) forwardWorkerPause(ctx context.Context, taskID string, snap *task.GetTaskResp) error {
	req, appID, err := s.workerControlTarget(ctx, taskID, snap)
	if err != nil || req == nil {
		return err
	}
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	resp, err := s.cfg.Workers.PauseTask(callCtx, appID, req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(callCtx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("worker pause timed out: %w", context.DeadlineExceeded)
		}
		return fmt.Errorf("worker pause failed: %w", err)
	}
	if resp == nil {
		return errors.New("worker pause returned no response")
	}
	if !resp.Accepted {
		return fmt.Errorf("worker pause rejected: %s", reasonOrDefault(resp.Reason, "not accepted"))
	}
	return nil
}

// cancelAbortTargetFromResp builds the abort target from the authoritative
// assignment reported by the cancel transition. The cancel commit path never
// consults the registry for a production actor that reports this assignment.
func cancelAbortTargetFromResp(taskID string, resp *task.CancelTaskResp) (*worker.ControlTaskReq, string) {
	if resp == nil || strings.TrimSpace(resp.CanceledLeaseID) == "" {
		return nil, ""
	}
	req := &worker.ControlTaskReq{
		TaskID:     taskID,
		Generation: resp.CanceledGeneration,
		Attempt:    resp.CanceledAttempt,
		LeaseID:    resp.CanceledLeaseID,
		ProcessID:  resp.CanceledProcessID,
	}
	return req, strings.TrimSpace(resp.CanceledAppID)
}

// cancelSnapshotTarget builds a fenced abort target from the pre-cancel GetTask
// snapshot. The production actor releases the registry lease before returning,
// so this snapshot is the only durable source for a legacy client reply.
func cancelSnapshotTarget(taskID string, snap *task.GetTaskResp) (*worker.ControlTaskReq, string) {
	if snap == nil {
		return nil, ""
	}
	leaseID := strings.TrimSpace(snap.LeaseID)
	appID := strings.TrimSpace(snap.AppID)
	if leaseID == "" || appID == "" {
		return nil, ""
	}
	req := &worker.ControlTaskReq{
		TaskID:     taskID,
		Generation: snap.Generation,
		Attempt:    snap.Attempt,
		LeaseID:    leaseID,
		ProcessID:  strings.TrimSpace(snap.ProcessID),
	}
	return req, appID
}

// bestEffortWorkerControlTarget resolves a legacy worker target after the
// cancel has already committed. It uses a detached bounded context so a slow
// registry read or an expiring request deadline cannot undo the cancellation.
func (s *Server) bestEffortWorkerControlTarget(
	ctx context.Context,
	taskID string,
	snap *task.GetTaskResp,
) (*worker.ControlTaskReq, string) {
	snapReq, snapAppID := cancelSnapshotTarget(taskID, snap)
	if snapReq != nil && strings.TrimSpace(snapReq.ProcessID) != "" {
		return snapReq, snapAppID
	}
	lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	req, appID, err := s.workerControlTarget(lookupCtx, taskID, snap)
	if err != nil || req == nil {
		return snapReq, snapAppID
	}
	if snapReq != nil && req.LeaseID == snapReq.LeaseID {
		if req.ProcessID == "" {
			req.ProcessID = snapReq.ProcessID
		}
		if req.Generation == 0 {
			req.Generation = snapReq.Generation
		}
		if req.Attempt == 0 {
			req.Attempt = snapReq.Attempt
		}
		if appID == "" {
			appID = snapAppID
		}
	}
	return req, appID
}

// mergeCancelTarget prefers the fenced assignment observed by the authoritative
// cancel transition over the pre-cancel snapshot, which can predate BindLease
// and worker StartExecution. The snapshot target remains a fallback for task
// clients that do not report the canceled assignment.
func mergeCancelTarget(
	taskID string,
	resp *task.CancelTaskResp,
	snapReq *worker.ControlTaskReq,
	snapAppID string,
) (*worker.ControlTaskReq, string) {
	if resp == nil || strings.TrimSpace(resp.CanceledLeaseID) == "" {
		return snapReq, snapAppID
	}
	req := &worker.ControlTaskReq{
		TaskID:     taskID,
		Generation: resp.CanceledGeneration,
		Attempt:    resp.CanceledAttempt,
		LeaseID:    resp.CanceledLeaseID,
		ProcessID:  resp.CanceledProcessID,
	}
	appID := resp.CanceledAppID
	if snapReq != nil && snapReq.LeaseID == req.LeaseID {
		if req.ProcessID == "" {
			req.ProcessID = snapReq.ProcessID
		}
		if appID == "" {
			appID = snapAppID
		}
	}
	return req, appID
}

func (s *Server) forwardWorkerAbortTarget(
	ctx context.Context, appID string, req *worker.ControlTaskReq,
) {
	if req == nil || strings.TrimSpace(appID) == "" || s.cfg.Workers == nil {
		return
	}
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	_, _ = s.cfg.Workers.AbortTask(callCtx, appID, req)
}

func findTaskLease(leases []registry.SlotLease, leaseID, leaseKey, taskID string) *registry.SlotLease {
	for index := range leases {
		lease := leases[index]
		if leaseID != "" && lease.LeaseID == leaseID {
			return &lease
		}
	}
	for index := range leases {
		lease := leases[index]
		if leaseKey == "" || lease.LeaseKey != leaseKey {
			continue
		}
		if lease.OwnerActorID == "" || lease.OwnerActorID == taskID {
			return &lease
		}
	}
	return nil
}

func (s *Server) fetchTaskSnapshot(w http.ResponseWriter, ctx context.Context, taskID string, generation uint64) (*task.GetTaskResp, bool) {
	snap, err := s.cfg.Tasks.GetTask(ctx, &task.GetTaskReq{TaskID: taskID, Generation: generation})
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "TASK_SERVICE_ERROR", err.Error())
		return nil, false
	}
	if snap == nil || !snap.Found {
		writeAPIError(w, http.StatusNotFound, "TASK_NOT_FOUND", "task not found")
		return nil, false
	}
	return snap, true
}

const clientTaskStatusDecisionAnswered = "DECISION_ANSWERED"

func (s *Server) handleListWorkers(w http.ResponseWriter, r *http.Request) {
	if _, ok := parseRequestQuery(w, r); !ok {
		return
	}
	if !s.requireRegistryClient(w) {
		return
	}
	includeDead, err := parseBoolQuery(r, "include_dead")
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_INPUT", "include_dead must be a boolean")
		return
	}
	resp, err := s.cfg.Registry.ListProcesses(r.Context(), &registry.ListProcessesReq{})
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "REGISTRY_SERVICE_ERROR", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, buildWorkersResponse(resp, includeDead))
}

func buildWorkersResponse(resp *registry.ListProcessesResp, includeDead bool) client.WorkersResponse {
	out := client.WorkersResponse{
		Workers:       make([]client.WorkerView, 0),
		PendingClaims: make([]client.WorkerPendingClaimView, 0),
	}
	if resp == nil {
		return out
	}
	leasesByProcess := groupWorkerLeases(resp.Leases)
	if resp.ActiveDrain != nil {
		out.ActiveDrain = workerActiveDrainView(resp.ActiveDrain)
	}
	for _, proc := range resp.Processes {
		if !includeDead && proc.Status == registry.StatusDead {
			continue
		}
		leases := sortedWorkerLeases(leasesByProcess[proc.ProcessID])
		out.Workers = append(out.Workers, buildWorkerView(proc, leases, resp.ActiveDrain))
	}
	sort.SliceStable(out.Workers, func(i, j int) bool {
		return out.Workers[i].ProcessID < out.Workers[j].ProcessID
	})
	out.PendingQueueDepth = len(resp.PendingQueue)
	for i := range resp.PendingQueue {
		out.PendingClaims = append(out.PendingClaims, workerPendingClaimView(&resp.PendingQueue[i]))
	}
	return out
}

func buildWorkerView(
	proc registry.ProcessRecord,
	leases []registry.SlotLease,
	drain *registry.DrainReservation,
) client.WorkerView {
	view := workerViewFromRecord(proc)
	view.ActiveLeases = make([]client.WorkerLeaseView, 0, len(leases))
	for _, lease := range leases {
		view.UsedMilliCPU += lease.MilliCPU
		view.UsedMemoryBytes += lease.MemoryBytes
		view.ActiveLeases = append(view.ActiveLeases, workerLeaseView(lease))
	}
	if drain != nil && drain.TargetProcessID == proc.ProcessID {
		view.ReservedForDrain = workerReservedForDrain(drain)
	}
	return view
}

func groupWorkerLeases(leases []registry.SlotLease) map[string][]registry.SlotLease {
	grouped := make(map[string][]registry.SlotLease, len(leases))
	for _, lease := range leases {
		grouped[lease.ProcessID] = append(grouped[lease.ProcessID], lease)
	}
	return grouped
}

func sortedWorkerLeases(leases []registry.SlotLease) []registry.SlotLease {
	sort.SliceStable(leases, func(i, j int) bool {
		if leases[i].AcquiredAt.Equal(leases[j].AcquiredAt) {
			return leases[i].LeaseKey < leases[j].LeaseKey
		}
		return leases[i].AcquiredAt.Before(leases[j].AcquiredAt)
	})
	return leases
}

func workerLeaseView(lease registry.SlotLease) client.WorkerLeaseView {
	return client.WorkerLeaseView{
		LeaseKey:    lease.LeaseKey,
		RunID:       lease.RunID,
		NodeAddr:    lease.NodeAddr,
		MilliCPU:    lease.MilliCPU,
		MemoryBytes: lease.MemoryBytes,
		DeviceIDs:   append([]string(nil), lease.DeviceIDs...),
	}
}

func workerReservedForDrain(drain *registry.DrainReservation) *client.WorkerReservedForDrain {
	if drain == nil {
		return nil
	}
	return &client.WorkerReservedForDrain{
		LeaseKey:          drain.LeaseKey,
		RunID:             drain.RunID,
		NodeAddr:          drain.NodeAddr,
		MilliCPU:          drain.MilliCPU,
		MemoryBytes:       drain.MemoryBytes,
		RequestedGPUCount: requestedWorkerDeviceCount(drain.RequestedDevices),
	}
}

func workerActiveDrainView(drain *registry.DrainReservation) *client.WorkerActiveDrainView {
	if drain == nil {
		return nil
	}
	return &client.WorkerActiveDrainView{
		LeaseKey:          drain.LeaseKey,
		RunID:             drain.RunID,
		NodeAddr:          drain.NodeAddr,
		TargetProcessID:   drain.TargetProcessID,
		MilliCPU:          drain.MilliCPU,
		MemoryBytes:       drain.MemoryBytes,
		RequestedGPUCount: requestedWorkerDeviceCount(drain.RequestedDevices),
		ReservedAt:        drain.ReservedAt,
	}
}

func workerPendingClaimView(claim *registry.PendingClaim) client.WorkerPendingClaimView {
	return client.WorkerPendingClaimView{
		LeaseKey:           claim.LeaseKey,
		RunID:              claim.RunID,
		NodeAddr:           claim.NodeAddr,
		MilliCPU:           claim.MilliCPU,
		MemoryBytes:        claim.MemoryBytes,
		RequestedGPUCount:  requestedWorkerDeviceCount(claim.RequestedDevices),
		RequiredArch:       claim.RequiredArch,
		RequireHostSandbox: claim.RequireHostSandbox,
		RequestedAt:        claim.RequestedAt,
		Attempts:           claim.Attempts,
		LastRejections: client.WorkerPlacementRejections{
			UnhealthyOrDead: claim.LastRejections.UnhealthyOrDead,
			HostDisabled:    claim.LastRejections.HostDisabled,
			Constraint:      claim.LastRejections.Constraint,
			CPUMemory:       claim.LastRejections.CPUMemory,
			Device:          claim.LastRejections.Device,
			ActiveDrain:     claim.LastRejections.ActiveDrain,
			Tainted:         claim.LastRejections.Tainted,
		},
	}
}

func requestedWorkerDeviceCount(devices []sched.RequestedDevice) int {
	total := 0
	for _, device := range devices {
		if device.Count > 0 {
			total += device.Count
		}
	}
	return total
}

func workerViewFromRecord(proc registry.ProcessRecord) client.WorkerView {
	return client.WorkerView{
		ProcessID:              proc.ProcessID,
		AppID:                  proc.AppID,
		Status:                 string(proc.Status),
		ActiveSlots:            proc.ActiveSlots,
		MaxConcurrency:         proc.MaxConcurrency,
		Arch:                   proc.Arch,
		TotalMilliCPU:          proc.TotalMilliCPU,
		AllocatableMilliCPU:    proc.AllocatableMilliCPU,
		TotalMemoryBytes:       proc.TotalMemoryBytes,
		AllocatableMemoryBytes: proc.AllocatableMemoryBytes,
		Attributes:             cloneStringMap(proc.Attributes),
		Devices:                append([]sched.NodeDeviceGroup(nil), proc.Devices...),
		AllowHostSandbox:       proc.AllowHostSandbox,
		SupportedExecutors:     append([]string(nil), proc.SupportedExecutors...),
		Taints:                 append([]string(nil), proc.Taints...),
		RegisteredAt:           proc.RegisteredAt,
		LastHeartbeatAt:        proc.LastHeartbeatAt,
	}
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func (s *Server) handleUpdateWorkerTaints(w http.ResponseWriter, r *http.Request) {
	if !s.requireRegistryClient(w) {
		return
	}
	processID := strings.TrimSpace(chi.URLParam(r, "process_id"))
	if processID == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_WORKER_ID", "process_id is required")
		return
	}
	var req client.UpdateWorkerTaintsRequest
	if !decodeJSONBody(w, r, &req, maxJSONBodyBytes) {
		return
	}
	mode := req.Mode
	if mode == "" {
		mode = registry.TaintUpdateModeSet
		if r.Method == http.MethodPatch {
			mode = registry.TaintUpdateModeAdd
		}
	}
	resp, err := s.cfg.Registry.UpdateTaints(r.Context(), &registry.UpdateTaintsReq{
		ProcessID: processID,
		Mode:      mode,
		Taints:    req.Taints,
		Add:       req.Add,
		Remove:    req.Remove,
	})
	if err != nil {
		writeRegistryError(w, err)
		return
	}
	if resp == nil {
		writeAPIError(w, http.StatusNotFound, "WORKER_NOT_FOUND", "worker not found")
		return
	}
	writeJSON(w, http.StatusOK, client.WorkerTaintsResponse{
		ProcessID: resp.ProcessID,
		Taints:    resp.Taints,
		Tainted:   resp.Tainted,
		Updated:   resp.Updated,
	})
}

func writeRegistryError(w http.ResponseWriter, err error) {
	message := err.Error()
	lower := strings.ToLower(message)
	switch {
	case errors.Is(err, registry.ErrWorkerNotFound) || strings.Contains(lower, "worker not found"):
		writeAPIError(w, http.StatusNotFound, "WORKER_NOT_FOUND", "worker not found")
	case errors.Is(err, registry.ErrWorkerDead) || strings.Contains(lower, "worker is dead"):
		writeAPIError(w, http.StatusConflict, "WORKER_DEAD", "worker is DEAD")
	case strings.Contains(lower, "taint") || strings.Contains(lower, "invalid"):
		writeAPIError(w, http.StatusBadRequest, "INVALID_TAINT", message)
	default:
		writeAPIError(w, http.StatusBadGateway, "REGISTRY_SERVICE_ERROR", message)
	}
}

type autoResumeBlocker interface {
	SetAutoResumeBlocked(context.Context, *registry.SetAutoResumeBlockedReq) (*registry.SetAutoResumeBlockedResp, error)
}

func (s *Server) handleSetAutoResumeBlocked(w http.ResponseWriter, r *http.Request) {
	if !s.requireGlobalAdmin(w, r) {
		return
	}
	if !s.requireRegistryClient(w) {
		return
	}
	// An omitted or null boolean must never be interpreted as an explicit
	// resume request, so decode into *bool and reject anything that is not
	// exactly one JSON object carrying a non-null boolean.
	var payload struct {
		Blocked *bool  `json:"blocked"`
		Reason  string `json:"reason,omitempty"`
	}
	if !decodeSingleJSONObject(w, r, &payload, maxJSONBodyBytes) {
		return
	}
	if payload.Blocked == nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_INPUT", "blocked boolean is required")
		return
	}
	req := registry.SetAutoResumeBlockedReq{Blocked: *payload.Blocked, Reason: payload.Reason}
	client, ok := s.cfg.Registry.(autoResumeBlocker)
	if !ok {
		writeAPIError(w, http.StatusServiceUnavailable, "REGISTRY_SERVICE_UNAVAILABLE", "registry client does not support auto-resume block")
		return
	}
	resp, err := client.SetAutoResumeBlocked(r.Context(), &req)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "REGISTRY_SERVICE_ERROR", err.Error())
		return
	}
	if resp == nil {
		writeAPIError(w, http.StatusBadGateway, "REGISTRY_SERVICE_ERROR", "registry actor returned no response")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"blocked": resp.Blocked})
}

func (s *Server) handleListDecisions(w http.ResponseWriter, r *http.Request) {
	if _, ok := parseRequestQuery(w, r); !ok {
		return
	}
	store := s.cfg.Decisions
	if store == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "DECISION_STORE_UNAVAILABLE", "decision store is not configured")
		return
	}
	principal := principalFromContext(r.Context())
	if principal == nil {
		writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
		return
	}
	filter := parseDecisionFilter(r)
	if filter.OwnerNamespace != "" && !principal.AllowsNamespace(filter.OwnerNamespace) {
		writeAPIError(w, http.StatusForbidden, "FORBIDDEN_NAMESPACE", "principal cannot access the requested namespace")
		return
	}
	items, err := store.List(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "DECISION_STORE_ERROR", err.Error())
		return
	}
	items = filterDecisions(items, filter)
	items = filterDecisionsForPrincipal(items, principal)
	if items == nil {
		items = []client.Decision{}
	}
	writeJSON(w, http.StatusOK, client.ListDecisionsResponse{Decisions: items})
}

type decisionHTTPResult struct {
	status  int
	code    string
	message string
	body    any
}

func decisionFailure(status int, code, message string) *decisionHTTPResult {
	return &decisionHTTPResult{status: status, code: code, message: message}
}

func decisionSuccess(body any) decisionHTTPResult {
	return decisionHTTPResult{status: http.StatusOK, body: body}
}

func (r decisionHTTPResult) write(w http.ResponseWriter) {
	if r.code != "" {
		writeAPIError(w, r.status, r.code, r.message)
		return
	}
	writeJSON(w, r.status, r.body)
}

func decisionNamespaceFailure(r *http.Request, ns string) *decisionHTTPResult {
	if denial := checkNamespaceAccess(r, ns); denial != nil {
		return decisionFailure(denial.status, denial.code, denial.message)
	}
	return nil
}

func (s *Server) handleCreateDecision(w http.ResponseWriter, r *http.Request) {
	if !s.requireMutateRole(w, r) {
		return
	}
	store := s.cfg.Decisions
	if store == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "DECISION_STORE_UNAVAILABLE", "decision store is not configured")
		return
	}
	var req client.CreateDecisionRequest
	if !decodeJSONBody(w, r, &req, maxJSONBodyBytes) {
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	req.TaskID = strings.TrimSpace(req.TaskID)
	req.Prompt = strings.TrimSpace(req.Prompt)
	if req.ID == "" {
		req.ID = newDecisionID()
	}
	linkedResolved, ok := s.authorizeDecisionCreateNamespace(w, r, &req)
	if !ok {
		return
	}
	s.createDecisionOwned(r, store, req, linkedResolved).write(w)
}

func (s *Server) createDecisionOwned(
	r *http.Request,
	store DecisionStore,
	req client.CreateDecisionRequest,
	linkedResolved bool,
) decisionHTTPResult {
	unlock := s.decisionGuard.lock(req.ID)
	defer unlock()
	existing, exists, err := store.Get(r.Context(), req.ID)
	if err != nil {
		return *decisionFailure(http.StatusInternalServerError, "DECISION_STORE_ERROR", err.Error())
	}
	if exists {
		return rejectExistingDecision(r, existing)
	}
	if req.TaskID == "" {
		if err := req.OwnerRef.Validate(); err != nil {
			return *decisionFailure(http.StatusBadRequest, "INVALID_OWNER", err.Error())
		}
	} else if failure := s.parkLinkedTask(r.Context(), &req, linkedResolved); failure != nil {
		return *failure
	}
	decision := client.Decision{
		ID: req.ID, OwnerRef: req.OwnerRef, TaskID: req.TaskID, Generation: req.Generation,
		Status: DecisionStatusPending, Prompt: req.Prompt,
		Metadata:  append(json.RawMessage(nil), req.Metadata...),
		CreatedAt: s.now(),
	}
	if err := store.Save(r.Context(), decision); err != nil {
		return *decisionFailure(http.StatusInternalServerError, "DECISION_STORE_ERROR", err.Error())
	}
	s.publishTaskEvent("decision_created", map[string]any{
		"decision_id": decision.ID,
		"owner_ref":   decision.OwnerRef,
		"task_id":     decision.TaskID,
		"generation":  decision.Generation,
	})
	return decisionSuccess(decision)
}

// rejectExistingDecision authorizes the stored decision owner before revealing
// a duplicate so scoped principals cannot probe foreign decision IDs.
func rejectExistingDecision(r *http.Request, existing client.Decision) decisionHTTPResult {
	if failure := decisionNamespaceFailure(r, existing.OwnerRef.Namespace); failure != nil {
		return *failure
	}
	return *decisionFailure(http.StatusConflict, "DECISION_ALREADY_EXISTS", "decision already exists")
}

func (s *Server) authorizeDecisionCreateNamespace(
	w http.ResponseWriter,
	r *http.Request,
	req *client.CreateDecisionRequest,
) (bool, bool) {
	principal := principalFromContext(r.Context())
	if principal == nil {
		writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
		return false, false
	}
	if req.TaskID == "" {
		return false, s.requireNamespace(w, r, req.OwnerRef.Namespace)
	}
	if principal.IsWildcard() {
		return false, true
	}
	if !s.requireTaskClient(w) {
		return false, false
	}
	snap, err := s.cfg.Tasks.GetTask(r.Context(), &task.GetTaskReq{TaskID: req.TaskID, Generation: req.Generation})
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "TASK_SERVICE_ERROR", err.Error())
		return false, false
	}
	if snap == nil || !snap.Found {
		writeAPIError(w, http.StatusNotFound, "TASK_NOT_FOUND", "task not found")
		return false, false
	}
	if !s.requireNamespace(w, r, snap.Spec.Owner.Namespace) {
		return false, false
	}
	if req.OwnerRef.Namespace != "" {
		if !s.requireNamespace(w, r, req.OwnerRef.Namespace) {
			return false, false
		}
		if req.OwnerRef.Namespace != snap.Spec.Owner.Namespace {
			writeAPIError(w, http.StatusConflict, "DECISION_CONFLICT", "owner_ref namespace does not match the linked task")
			return false, false
		}
	}
	if req.Generation == 0 {
		req.Generation = snap.Generation
	}
	if req.OwnerRef.Validate() != nil {
		req.OwnerRef = snap.Spec.Owner
	}
	return true, true
}

func (s *Server) parkLinkedTask(
	ctx context.Context,
	req *client.CreateDecisionRequest,
	linkedResolved bool,
) *decisionHTTPResult {
	if s.cfg.Tasks == nil {
		return decisionFailure(http.StatusServiceUnavailable, "TASK_SERVICE_UNAVAILABLE", "task actor client is not configured")
	}
	if !linkedResolved {
		if err := s.fillLinkedDecisionMetadata(ctx, req); err != nil {
			return decisionFailure(http.StatusBadGateway, "TASK_SERVICE_ERROR", err.Error())
		}
	}
	resp, err := s.cfg.Tasks.WaitHuman(ctx, &task.WaitHumanReq{
		TaskID: req.TaskID, Generation: req.Generation, DecisionID: req.ID,
	})
	if err != nil {
		return decisionFailure(http.StatusBadGateway, "TASK_SERVICE_ERROR", err.Error())
	}
	if resp == nil || !resp.Accepted {
		return decisionFailure(http.StatusConflict, "DECISION_REJECTED", reasonOrDefault(reasonOfWait(resp), "task cannot wait for a human decision"))
	}
	return nil
}

func (s *Server) fillLinkedDecisionMetadata(ctx context.Context, req *client.CreateDecisionRequest) error {
	if req.Generation != 0 && req.OwnerRef.Validate() == nil {
		return nil
	}
	snap, err := s.cfg.Tasks.GetTask(ctx, &task.GetTaskReq{TaskID: req.TaskID, Generation: req.Generation})
	if err != nil {
		return err
	}
	if snap == nil || !snap.Found {
		return nil
	}
	if req.Generation == 0 {
		req.Generation = snap.Generation
	}
	if req.OwnerRef.Validate() != nil {
		req.OwnerRef = snap.Spec.Owner
	}
	return nil
}

func reasonOfWait(resp *task.WaitHumanResp) string {
	if resp == nil {
		return ""
	}
	return resp.Reason
}

func (s *Server) handleAnswerDecision(w http.ResponseWriter, r *http.Request) {
	if !s.requireMutateRole(w, r) {
		return
	}
	store := s.cfg.Decisions
	if store == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "DECISION_STORE_UNAVAILABLE", "decision store is not configured")
		return
	}
	decisionID := strings.TrimSpace(chi.URLParam(r, "id"))
	if decisionID == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_DECISION_ID", "decision id is required")
		return
	}
	var req client.AnswerDecisionRequest
	if !decodeJSONBody(w, r, &req, maxJSONBodyBytes) {
		return
	}
	req.TaskID = strings.TrimSpace(req.TaskID)
	if len(bytes.TrimSpace(req.Answer)) == 0 || !json.Valid(req.Answer) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ANSWER", "answer must be valid JSON")
		return
	}
	s.answerDecisionOwned(r, store, decisionID, req).write(w)
}

func (s *Server) answerDecisionOwned(
	r *http.Request,
	store DecisionStore,
	decisionID string,
	req client.AnswerDecisionRequest,
) decisionHTTPResult {
	unlock := s.decisionGuard.lock(decisionID)
	defer unlock()
	existing, exists, err := store.Get(r.Context(), decisionID)
	if err != nil {
		return *decisionFailure(http.StatusInternalServerError, "DECISION_STORE_ERROR", err.Error())
	}
	if failure := s.authorizeAnswerDecisionNamespace(r, &req, existing, exists); failure != nil {
		return *failure
	}
	if exists {
		if conflictErr := validateAnswerConflict(existing, req); conflictErr != nil {
			return *decisionFailure(http.StatusConflict, "DECISION_CONFLICT", conflictErr.Error())
		}
	}
	if exists && existing.Status == DecisionStatusAnswered {
		if decisionsEqualAnswer(existing.Answer, req.Answer) {
			return decisionSuccess(client.AnswerDecisionResponse{Accepted: true, Decision: existing})
		}
		return *decisionFailure(http.StatusConflict, "DECISION_ALREADY_ANSWERED", "decision has already been answered")
	}
	if failure := s.answerLinkedTask(r.Context(), decisionID, &req, existing, exists); failure != nil {
		return *failure
	}
	saved, err := persistDecisionAnswer(store, r.Context(), decisionID, existing, exists, req, s.now())
	if err != nil {
		return *decisionFailure(http.StatusInternalServerError, "DECISION_STORE_ERROR", err.Error())
	}
	s.publishTaskEvent("decision_answered", map[string]any{
		"decision_id": decisionID,
		"owner_ref":   saved.OwnerRef,
		"task_id":     saved.TaskID,
		"generation":  saved.Generation,
	})
	return decisionSuccess(client.AnswerDecisionResponse{Accepted: true, Decision: saved})
}

func (s *Server) authorizeAnswerDecisionNamespace(
	r *http.Request,
	req *client.AnswerDecisionRequest,
	existing client.Decision,
	exists bool,
) *decisionHTTPResult {
	principal := principalFromContext(r.Context())
	if principal == nil {
		return decisionFailure(http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
	}
	if principal.IsWildcard() {
		return nil
	}
	if failure := s.authorizeAnswerStoredScope(r, req, existing, exists); failure != nil {
		return failure
	}
	return s.authorizeAnswerLinkedTask(r, req, existing, exists)
}

func (s *Server) authorizeAnswerStoredScope(
	r *http.Request,
	req *client.AnswerDecisionRequest,
	existing client.Decision,
	exists bool,
) *decisionHTTPResult {
	if !exists {
		return nil
	}
	if failure := decisionNamespaceFailure(r, existing.OwnerRef.Namespace); failure != nil {
		return failure
	}
	if req.OwnerRef != nil && strings.TrimSpace(req.OwnerRef.Namespace) != "" {
		return decisionNamespaceFailure(r, req.OwnerRef.Namespace)
	}
	return nil
}

func (s *Server) authorizeAnswerLinkedTask(
	r *http.Request,
	req *client.AnswerDecisionRequest,
	existing client.Decision,
	exists bool,
) *decisionHTTPResult {
	linkedTaskID := firstNonEmpty(req.TaskID, existing.TaskID)
	if linkedTaskID == "" {
		if exists {
			return nil
		}
		if req.OwnerRef == nil {
			return decisionFailure(http.StatusForbidden, "FORBIDDEN_NAMESPACE", "principal cannot answer a decision outside its namespaces")
		}
		return decisionNamespaceFailure(r, req.OwnerRef.Namespace)
	}
	snap, failure := s.fetchAnswerLinkedTask(r, req, existing, exists, linkedTaskID)
	if failure != nil {
		return failure
	}
	taskNamespace := snap.Spec.Owner.Namespace
	if existing.OwnerRef.Namespace != "" && existing.OwnerRef.Namespace != taskNamespace {
		return decisionFailure(http.StatusConflict, "DECISION_CONFLICT", "decision owner namespace does not match the linked task")
	}
	if req.OwnerRef != nil && req.OwnerRef.Namespace != "" && req.OwnerRef.Namespace != taskNamespace {
		return decisionFailure(http.StatusConflict, "DECISION_CONFLICT", "owner_ref namespace does not match the linked task")
	}
	if !exists && (req.OwnerRef == nil || req.OwnerRef.Validate() != nil) {
		owner := snap.Spec.Owner
		req.OwnerRef = &owner
	}
	return nil
}

func (s *Server) fetchAnswerLinkedTask(
	r *http.Request,
	req *client.AnswerDecisionRequest,
	existing client.Decision,
	exists bool,
	linkedTaskID string,
) (*task.GetTaskResp, *decisionHTTPResult) {
	generation := req.Generation
	if generation == 0 && exists {
		generation = existing.Generation
	}
	if s.cfg.Tasks == nil {
		return nil, decisionFailure(http.StatusServiceUnavailable, "TASK_SERVICE_UNAVAILABLE", "task actor client is not configured")
	}
	snap, err := s.cfg.Tasks.GetTask(r.Context(), &task.GetTaskReq{TaskID: linkedTaskID, Generation: generation})
	if err != nil {
		return nil, decisionFailure(http.StatusBadGateway, "TASK_SERVICE_ERROR", err.Error())
	}
	if snap == nil || !snap.Found {
		return nil, decisionFailure(http.StatusNotFound, "TASK_NOT_FOUND", "task not found")
	}
	if failure := decisionNamespaceFailure(r, snap.Spec.Owner.Namespace); failure != nil {
		return nil, failure
	}
	return snap, nil
}

func (s *Server) answerLinkedTask(
	ctx context.Context,
	decisionID string,
	req *client.AnswerDecisionRequest,
	existing client.Decision,
	exists bool,
) *decisionHTTPResult {
	taskID := firstNonEmpty(req.TaskID, existing.TaskID)
	generation := req.Generation
	if generation == 0 && exists {
		generation = existing.Generation
	}
	if taskID == "" {
		return nil
	}
	if s.cfg.Tasks == nil {
		return decisionFailure(http.StatusServiceUnavailable, "TASK_SERVICE_UNAVAILABLE", "task actor client is not configured")
	}
	resp, err := s.cfg.Tasks.SubmitDecision(ctx, &task.SubmitDecisionReq{
		TaskID:     taskID,
		Generation: generation,
		DecisionID: decisionID,
		Answer:     append(json.RawMessage(nil), req.Answer...),
		AnsweredAt: s.answeredAt(req.AnsweredAt),
	})
	if err != nil {
		return decisionFailure(http.StatusBadGateway, "TASK_SERVICE_ERROR", err.Error())
	}
	if resp == nil || !resp.Accepted {
		return decisionFailure(http.StatusConflict, "DECISION_REJECTED", reasonOrDefault(reasonOf(resp), "decision rejected"))
	}
	return nil
}

func reasonOf(resp *task.SubmitDecisionResp) string {
	if resp == nil {
		return ""
	}
	return resp.Reason
}

func persistDecisionAnswer(
	store DecisionStore,
	ctx context.Context,
	decisionID string,
	existing client.Decision,
	exists bool,
	req client.AnswerDecisionRequest,
	now time.Time,
) (client.Decision, error) {
	saved := existing
	if !exists {
		saved = client.Decision{ID: decisionID, CreatedAt: now}
	}
	saved.ID = decisionID
	if req.OwnerRef != nil && saved.OwnerRef.Validate() != nil {
		saved.OwnerRef = *req.OwnerRef
	}
	if saved.TaskID == "" {
		saved.TaskID = strings.TrimSpace(req.TaskID)
	}
	if saved.Generation == 0 {
		saved.Generation = req.Generation
	}
	saved.Status = DecisionStatusAnswered
	saved.Answer = append(json.RawMessage(nil), req.Answer...)
	saved.AnsweredAt = req.AnsweredAt
	if saved.AnsweredAt.IsZero() {
		saved.AnsweredAt = now
	} else {
		saved.AnsweredAt = saved.AnsweredAt.UTC()
	}
	if err := store.Save(ctx, saved); err != nil {
		return client.Decision{}, err
	}
	return saved, nil
}

func (s *Server) answeredAt(value time.Time) time.Time {
	if value.IsZero() {
		return s.now()
	}
	return value.UTC()
}

func (s *Server) publishTaskEvent(eventType string, payload any) {
	if s.hub == nil {
		return
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	s.hub.Publish(WSEvent{
		Topic:     TopicTaskEvents,
		Type:      eventType,
		Timestamp: s.now(),
		Payload:   raw,
	})
}

func decodeJSONStream(body io.Reader, dst any) (trailing bool, err error) {
	dec := json.NewDecoder(body)
	if err := dec.Decode(dst); err != nil {
		return false, err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return true, err
	}
	return false, nil
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	if r.Body == nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_INPUT", "request body is required")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	if trailing, err := decodeJSONStream(r.Body, dst); err != nil || trailing {
		writeAPIError(w, http.StatusBadRequest, "INVALID_INPUT", "invalid JSON body")
		return false
	}
	return true
}

// decodeSingleJSONObject decodes exactly one JSON value and rejects trailing
// non-whitespace tokens.
func decodeSingleJSONObject(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	if r.Body == nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_INPUT", "request body is required")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	trailing, err := decodeJSONStream(r.Body, dst)
	if trailing {
		writeAPIError(w, http.StatusBadRequest, "INVALID_INPUT", "request body must be a single JSON object")
		return false
	}
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_INPUT", "invalid JSON body")
		return false
	}
	return true
}

func decodeOptionalJSONStream(body io.Reader, dst any) error {
	dec := json.NewDecoder(body)
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err != nil {
			return err
		}
		return errors.New("trailing JSON data")
	}
	return nil
}

func decodeOptionalJSONBody(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	if r.Body == nil {
		return true
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	if err := decodeOptionalJSONStream(r.Body, dst); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_INPUT", "invalid JSON body")
		return false
	}
	return true
}

func parseUintQuery(r *http.Request, name string) (uint64, error) {
	parsedQuery, qErr := queryOrError(r)
	if qErr != nil {
		return 0, qErr
	}
	raw := strings.TrimSpace(parsedQuery.Get(name))
	if raw == "" {
		return 0, nil
	}
	return strconv.ParseUint(raw, 10, 64)
}

func parseBoolQuery(r *http.Request, name string) (bool, error) {
	parsedQuery, qErr := queryOrError(r)
	if qErr != nil {
		return false, qErr
	}
	raw := strings.TrimSpace(parsedQuery.Get(name))
	if raw == "" {
		return false, nil
	}
	return strconv.ParseBool(raw)
}

func reasonOrDefault(reason, fallback string) string {
	if strings.TrimSpace(reason) != "" {
		return reason
	}
	return fallback
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
