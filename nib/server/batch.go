package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/depgate"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
)

type batchHTTPError struct {
	status        int
	code          string
	message       string
	cyclePath     []string
	unknownTaskID string
}

func (e *batchHTTPError) Error() string { return e.message }

type validatedBatch struct {
	namespace string
	specs     []model.TaskSpec
	issuedAt  time.Time
	deadline  time.Time
}

func (s *Server) handleSubmitTasks(w http.ResponseWriter, r *http.Request) {
	if !s.requireMutateRole(w, r) {
		return
	}
	if !s.requireTaskClient(w) {
		return
	}
	if s.cfg.DepGate == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "DEPGATE_SERVICE_UNAVAILABLE", "dependency gate client is not configured")
		return
	}
	if _, ok := s.cfg.Tasks.(TaskDepsClient); !ok {
		writeAPIError(w, http.StatusServiceUnavailable, "DEPGATE_SERVICE_UNAVAILABLE", "task client does not support dependency transitions")
		return
	}
	var req client.SubmitTasksRequest
	if !decodeJSONBody(w, r, &req, maxJSONBodyBytes) {
		return
	}
	batch, err := s.validateBatchRequest(&req)
	if err != nil {
		writeBatchError(w, err)
		return
	}
	if !s.requireNamespace(w, r, batch.namespace) {
		return
	}
	known, err := s.resolveKnownUpstreams(r.Context(), batch)
	if err != nil {
		writeBatchError(w, err)
		return
	}
	regResp, err := s.registerBatch(r.Context(), batch, known)
	if err != nil {
		writeBatchError(w, err)
		return
	}
	results, err := s.submitBatchTasks(r.Context(), batch)
	if err != nil {
		writeBatchError(w, err)
		return
	}
	probeIDs := batchUpstreamProbeIDs(regResp.UpstreamToProbe, batch.specs)
	submittedIDs := make([]string, 0, len(batch.specs))
	for _, spec := range batch.specs {
		submittedIDs = append(submittedIDs, spec.TaskID)
	}
	statuses, err := s.probeAndApplyUpstreams(r.Context(), batch.namespace, probeIDs, submittedIDs)
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "BATCH_PARTIAL_RETRYABLE", err.Error())
		return
	}
	for i := range results {
		if status, exists := statuses[results[i].TaskID]; exists {
			results[i].Status = status
		}
	}
	if err := s.refreshBatchWaitingStatuses(r.Context(), results); err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "BATCH_PARTIAL_RETRYABLE", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, client.SubmitTasksResponse{Tasks: results})
}

func batchUpstreamProbeIDs(probe []string, specs []model.TaskSpec) []string {
	seen := make(map[string]struct{}, len(probe))
	ids := make([]string, 0, len(probe))
	for _, id := range probe {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	for _, spec := range specs {
		for _, dep := range spec.DependsOn {
			if dep.TaskID == "" {
				continue
			}
			if _, ok := seen[dep.TaskID]; ok {
				continue
			}
			seen[dep.TaskID] = struct{}{}
			ids = append(ids, dep.TaskID)
		}
	}
	return ids
}

func (s *Server) refreshBatchWaitingStatuses(ctx context.Context, results []task.SubmitTaskResp) error {
	for i := range results {
		if results[i].Status != model.TaskStatusWaitingDeps {
			continue
		}
		resp, err := s.cfg.Tasks.GetTask(ctx, &task.GetTaskReq{
			TaskID:     results[i].TaskID,
			Generation: results[i].Generation,
		})
		if err != nil {
			return err
		}
		if resp != nil && resp.Found && resp.Status != "" {
			results[i].Status = resp.Status
		}
	}
	return nil
}

func (s *Server) registerBatch(
	ctx context.Context,
	batch *validatedBatch,
	known []depgate.UpstreamSnapshot,
) (*depgate.RegisterBatchResp, error) {
	regResp, err := s.cfg.DepGate.RegisterBatch(ctx, &depgate.RegisterBatchReq{
		Namespace:      batch.namespace,
		Tasks:          batchTaskNodes(batch.specs),
		KnownUpstreams: known,
		RegisteredAt:   s.now(),
	})
	if err != nil {
		return nil, &batchHTTPError{status: http.StatusBadGateway, code: "DEPGATE_SERVICE_ERROR", message: err.Error()}
	}
	if regResp == nil {
		return nil, &batchHTTPError{status: http.StatusBadGateway, code: "DEPGATE_SERVICE_ERROR", message: "dependency gate returned no response"}
	}
	if !regResp.Accepted {
		return nil, registerRejection(regResp)
	}
	return regResp, nil
}

func registerRejection(regResp *depgate.RegisterBatchResp) *batchHTTPError {
	switch regResp.ErrorCode {
	case depgate.ErrorCodeCycle:
		return &batchHTTPError{
			status:    http.StatusBadRequest,
			code:      depgate.ErrorCodeCycle,
			message:   "task dependency cycle detected",
			cyclePath: regResp.CyclePath,
		}
	case depgate.ErrorCodeUnknownDep:
		return &batchHTTPError{
			status:        http.StatusBadRequest,
			code:          depgate.ErrorCodeUnknownDep,
			message:       "task dependency is unknown or outside the namespace",
			unknownTaskID: regResp.UnknownTaskID,
		}
	default:
		return &batchHTTPError{
			status:  http.StatusBadRequest,
			code:    "INVALID_ARGUMENT",
			message: reasonOrDefault(regResp.Reason, "dependency registration rejected"),
		}
	}
}

func (s *Server) validateBatchRequest(req *client.SubmitTasksRequest) (*validatedBatch, error) {
	if req == nil || len(req.Tasks) < 1 || len(req.Tasks) > depgate.MaxBatchTasks {
		return nil, &batchHTTPError{
			status:  http.StatusBadRequest,
			code:    "INVALID_ARGUMENT",
			message: "tasks count is outside the allowed range",
		}
	}
	namespace := ""
	seen := make(map[string]struct{}, len(req.Tasks))
	for i, spec := range req.Tasks {
		taskNamespace, err := validateBatchTaskSpec(spec, seen)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(taskNamespace) == "" {
			return nil, &batchHTTPError{
				status:  http.StatusBadRequest,
				code:    "INVALID_ARGUMENT",
				message: "task namespace is required",
			}
		}
		if i == 0 {
			namespace = taskNamespace
			continue
		}
		if taskNamespace != namespace {
			return nil, &batchHTTPError{
				status:  http.StatusBadRequest,
				code:    "MIXED_NAMESPACE",
				message: "all tasks in a batch must belong to one namespace",
			}
		}
	}
	issuedAt, deadline, err := s.normalizeSubmitWindow(req.IssuedAt, req.SubmitDeadline)
	if err != nil {
		return nil, &batchHTTPError{status: http.StatusBadRequest, code: "INVALID_ARGUMENT", message: err.Error()}
	}
	return &validatedBatch{
		namespace: namespace,
		specs:     req.Tasks,
		issuedAt:  issuedAt,
		deadline:  deadline,
	}, nil
}

func validateBatchTaskSpec(spec model.TaskSpec, seen map[string]struct{}) (string, error) {
	if err := validateTaskSecretRefs(spec.SecretRefs); err != nil {
		return "", &batchHTTPError{
			status:  http.StatusUnprocessableEntity,
			code:    "INVALID_SECRET_REF",
			message: "task secret_refs are invalid",
		}
	}
	if err := spec.Validate(); err != nil {
		return "", &batchHTTPError{status: http.StatusBadRequest, code: "INVALID_ARGUMENT", message: err.Error()}
	}
	if spec.Owner.Namespace != strings.TrimSpace(spec.Owner.Namespace) {
		return "", &batchHTTPError{
			status:  http.StatusBadRequest,
			code:    "INVALID_ARGUMENT",
			message: "task namespace must not have surrounding whitespace",
		}
	}
	if spec.TaskID != model.TaskID(spec.Owner, spec.Generation) {
		return "", &batchHTTPError{
			status:  http.StatusBadRequest,
			code:    "INVALID_ARGUMENT",
			message: "task_id does not match deterministic identity",
		}
	}
	if _, duplicate := seen[spec.TaskID]; duplicate {
		return "", &batchHTTPError{status: http.StatusBadRequest, code: "INVALID_ARGUMENT", message: "duplicate task_id in batch"}
	}
	seen[spec.TaskID] = struct{}{}
	return spec.Owner.Namespace, nil
}

func (s *Server) resolveKnownUpstreams(
	ctx context.Context,
	batch *validatedBatch,
) ([]depgate.UpstreamSnapshot, error) {
	inBatch := make(map[string]struct{}, len(batch.specs))
	for _, spec := range batch.specs {
		inBatch[spec.TaskID] = struct{}{}
	}
	seen := make(map[string]struct{})
	known := make([]depgate.UpstreamSnapshot, 0)
	for _, spec := range batch.specs {
		for _, dep := range spec.DependsOn {
			if _, internal := inBatch[dep.TaskID]; internal {
				continue
			}
			if _, duplicate := seen[dep.TaskID]; duplicate {
				continue
			}
			seen[dep.TaskID] = struct{}{}
			snapshot, err := s.resolveExternalUpstream(ctx, batch.namespace, dep.TaskID)
			if err != nil {
				return nil, err
			}
			known = append(known, s.snapshotsWithReadinessWitness(batch.namespace, snapshot)...)
		}
	}
	return known, nil
}

func (s *Server) resolveExternalUpstream(
	ctx context.Context,
	namespace, taskID string,
) (depgate.UpstreamSnapshot, error) {
	resp, err := s.cfg.Tasks.GetTask(ctx, &task.GetTaskReq{TaskID: taskID})
	if err != nil {
		return depgate.UpstreamSnapshot{}, &batchHTTPError{
			status:  http.StatusBadGateway,
			code:    "TASK_SERVICE_ERROR",
			message: err.Error(),
		}
	}
	if resp == nil || !resp.Found || resp.Spec.Owner.Namespace != namespace {
		return depgate.UpstreamSnapshot{}, &batchHTTPError{
			status:        http.StatusBadRequest,
			code:          depgate.ErrorCodeUnknownDep,
			message:       "task dependency is unknown or outside the namespace",
			unknownTaskID: taskID,
		}
	}
	return upstreamSnapshotFromTask(resp, taskID), nil
}

func batchTaskNodes(specs []model.TaskSpec) []depgate.BatchTaskNode {
	nodes := make([]depgate.BatchTaskNode, 0, len(specs))
	for _, spec := range specs {
		nodes = append(nodes, depgate.BatchTaskNode{
			TaskID:     spec.TaskID,
			Generation: spec.Generation,
			DependsOn:  spec.DependsOn,
		})
	}
	return nodes
}

func batchSubmitOrder(specs []model.TaskSpec) []int {
	order := make([]int, 0, len(specs))
	for i, spec := range specs {
		if len(spec.DependsOn) > 0 {
			order = append(order, i)
		}
	}
	for i, spec := range specs {
		if len(spec.DependsOn) == 0 {
			order = append(order, i)
		}
	}
	return order
}

func (s *Server) submitBatchTasks(
	ctx context.Context,
	batch *validatedBatch,
) ([]task.SubmitTaskResp, error) {
	results := make([]task.SubmitTaskResp, len(batch.specs))
	for _, index := range batchSubmitOrder(batch.specs) {
		resp, err := s.submitBatchTask(ctx, batch.specs[index], batch.issuedAt, batch.deadline)
		if err != nil {
			return nil, err
		}
		results[index] = *resp
	}
	return results, nil
}

func (s *Server) submitBatchTask(
	ctx context.Context,
	spec model.TaskSpec,
	issuedAt, deadline time.Time,
) (*task.SubmitTaskResp, error) {
	resp, err := s.cfg.Tasks.SubmitTask(ctx, &task.SubmitTaskReq{
		Spec:           spec,
		IssuedAt:       issuedAt,
		SubmitDeadline: deadline,
	})
	if err != nil {
		return nil, &batchHTTPError{
			status:  http.StatusServiceUnavailable,
			code:    "BATCH_PARTIAL_RETRYABLE",
			message: err.Error(),
		}
	}
	if resp == nil {
		return nil, &batchHTTPError{
			status:  http.StatusServiceUnavailable,
			code:    "BATCH_PARTIAL_RETRYABLE",
			message: "task actor returned no response",
		}
	}
	if !resp.Accepted {
		return nil, &batchHTTPError{
			status:  http.StatusConflict,
			code:    "TASK_REJECTED",
			message: reasonOrDefault(resp.Reason, "task submission rejected"),
		}
	}
	if len(spec.DependsOn) == 0 && s.cfg.Dispatcher != nil {
		if err := s.cfg.Dispatcher.EnsureQueuedDurable(ctx, resp.TaskID, resp.Generation); err != nil {
			return nil, &batchHTTPError{
				status:  http.StatusServiceUnavailable,
				code:    "BATCH_PARTIAL_RETRYABLE",
				message: err.Error(),
			}
		}
	}
	return resp, nil
}

func writeBatchError(w http.ResponseWriter, err error) {
	var httpErr *batchHTTPError
	if !errors.As(err, &httpErr) {
		writeAPIError(w, http.StatusBadGateway, "TASK_SERVICE_ERROR", err.Error())
		return
	}
	body := map[string]any{"code": httpErr.code, "message": httpErr.message}
	if httpErr.code == depgate.ErrorCodeCycle {
		body["cycle_path"] = httpErr.cyclePath
	}
	if httpErr.code == depgate.ErrorCodeUnknownDep {
		body["unknown_task_id"] = httpErr.unknownTaskID
	}
	writeJSON(w, httpErr.status, body)
}

func (s *Server) resolveSingleUpstreams(
	ctx context.Context,
	namespace string,
	deps []model.TaskDependency,
) ([]depgate.UpstreamSnapshot, error) {
	seen := make(map[string]struct{}, len(deps))
	known := make([]depgate.UpstreamSnapshot, 0, len(deps))
	for _, dep := range deps {
		if _, duplicate := seen[dep.TaskID]; duplicate {
			continue
		}
		seen[dep.TaskID] = struct{}{}
		snapshot, err := s.resolveExternalUpstream(ctx, namespace, dep.TaskID)
		if err != nil {
			return nil, err
		}
		known = append(known, s.snapshotsWithReadinessWitness(namespace, snapshot)...)
	}
	return known, nil
}

func (s *Server) submitDependentTask(w http.ResponseWriter, r *http.Request, req *task.SubmitTaskReq) {
	namespace, err := s.prepareDependentSubmit(req)
	if err != nil {
		writeDependentPrepareError(w, err)
		return
	}
	regResp, err := s.registerSingleDependency(r.Context(), req, namespace)
	if err != nil {
		writeBatchError(w, err)
		return
	}
	resp, err := s.cfg.Tasks.SubmitTask(r.Context(), req)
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
	if err := s.reconcileDependentSubmit(r.Context(), resp, namespace, regResp, req.Spec.DependsOn); err != nil {
		writeDependencyProbeError(w, err)
		return
	}
	s.publishTaskEvent(namespace, "task_submitted", map[string]any{
		"task_id":    resp.TaskID,
		"generation": resp.Generation,
		"status":     resp.Status,
	})
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) prepareDependentSubmit(req *task.SubmitTaskReq) (string, error) {
	if err := validateTaskSecretRefs(req.Spec.SecretRefs); err != nil {
		return "", errInvalidTaskSecretRef
	}
	if err := req.Spec.Validate(); err != nil {
		return "", err
	}
	if req.Spec.Owner.Namespace != strings.TrimSpace(req.Spec.Owner.Namespace) {
		return "", errors.New("task namespace must not have surrounding whitespace")
	}
	if req.Spec.TaskID != model.TaskID(req.Spec.Owner, req.Spec.Generation) {
		return "", errors.New("task_id does not match deterministic identity")
	}
	issuedAt, deadline, err := s.normalizeSubmitWindow(req.IssuedAt, req.SubmitDeadline)
	if err != nil {
		return "", err
	}
	req.IssuedAt, req.SubmitDeadline = issuedAt, deadline
	if s.cfg.DepGate == nil {
		return "", errDepGateUnavailable
	}
	if _, ok := s.cfg.Tasks.(TaskDepsClient); !ok {
		return "", errDepGateUnavailable
	}
	return req.Spec.Owner.Namespace, nil
}

var errDepGateUnavailable = errors.New("dependency gate is unavailable")
var errInvalidTaskSecretRef = errors.New("task secret_refs are invalid")

func writeDependentPrepareError(w http.ResponseWriter, err error) {
	if errors.Is(err, errDepGateUnavailable) {
		writeAPIError(w, http.StatusServiceUnavailable, "DEPGATE_SERVICE_UNAVAILABLE", err.Error())
		return
	}
	if errors.Is(err, errInvalidTaskSecretRef) {
		writeAPIError(w, http.StatusUnprocessableEntity, "INVALID_SECRET_REF", err.Error())
		return
	}
	writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
}

func (s *Server) registerSingleDependency(
	ctx context.Context,
	req *task.SubmitTaskReq,
	namespace string,
) (*depgate.RegisterBatchResp, error) {
	known, err := s.resolveSingleUpstreams(ctx, namespace, req.Spec.DependsOn)
	if err != nil {
		return nil, err
	}
	return s.registerBatch(ctx, &validatedBatch{
		namespace: namespace,
		specs:     []model.TaskSpec{req.Spec},
	}, known)
}

func (s *Server) reconcileDependentSubmit(
	ctx context.Context,
	resp *task.SubmitTaskResp,
	namespace string,
	regResp *depgate.RegisterBatchResp,
	deps []model.TaskDependency,
) error {
	if resp.Status == model.TaskStatusWaitingDeps {
		probeIDs := singleUpstreamProbeIDs(regResp.UpstreamToProbe, deps)
		statuses, err := s.probeAndApplyUpstreams(ctx, namespace, probeIDs, []string{resp.TaskID})
		if err != nil {
			return err
		}
		if status, exists := statuses[resp.TaskID]; exists {
			resp.Status = status
		}
		if resp.Status == model.TaskStatusWaitingDeps {
			snapshot, err := s.cfg.Tasks.GetTask(ctx, &task.GetTaskReq{
				TaskID:     resp.TaskID,
				Generation: resp.Generation,
			})
			if err != nil {
				return err
			}
			if snapshot != nil && snapshot.Found && snapshot.Status != "" {
				resp.Status = snapshot.Status
			}
		}
		return nil
	}
	if s.cfg.Dispatcher == nil {
		return nil
	}
	return s.cfg.Dispatcher.EnsureQueuedDurable(ctx, resp.TaskID, resp.Generation)
}

func singleUpstreamProbeIDs(probe []string, deps []model.TaskDependency) []string {
	seen := make(map[string]struct{}, len(probe)+len(deps))
	ids := make([]string, 0, len(probe)+len(deps))
	for _, id := range probe {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	for _, dep := range deps {
		if dep.TaskID == "" {
			continue
		}
		if _, ok := seen[dep.TaskID]; ok {
			continue
		}
		seen[dep.TaskID] = struct{}{}
		ids = append(ids, dep.TaskID)
	}
	return ids
}

func writeDependencyProbeError(w http.ResponseWriter, err error) {
	if errors.Is(err, errUpstreamNotFound) {
		writeAPIError(w, http.StatusBadRequest, depgate.ErrorCodeUnknownDep, "task dependency is unknown or outside the namespace")
		return
	}
	writeAPIError(w, http.StatusBadGateway, "TASK_SERVICE_ERROR", err.Error())
}
