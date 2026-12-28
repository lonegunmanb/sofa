package server

import (
	"context"
	"errors"
	"net/http"
	"sort"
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
	if !s.requireBatchDependencies(w) {
		return
	}
	var req client.SubmitTasksRequest
	if !decodeJSONBody(w, r, &req, maxJSONBodyBytes) {
		return
	}
	batch, err := s.parseBatchRequest(&req)
	if err != nil {
		writeBatchError(w, err)
		return
	}
	if !s.requireNamespace(w, r, batch.namespace) {
		return
	}
	if err := s.validateBatchRuns(&req, batch); err != nil {
		writeBatchError(w, err)
		return
	}
	if err := validateBatchTaskSpecs(batch.specs); err != nil {
		writeBatchError(w, err)
		return
	}
	if !s.preflightBatchRuns(w, r, batch) {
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
	runErr := s.applyBatchRuns(r.Context(), batch, &req, results)
	if err := s.reconcileBatchSubmission(r.Context(), batch, regResp, results); err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "BATCH_PARTIAL_RETRYABLE", err.Error())
		return
	}
	if runErr != nil {
		s.writeBatchRunStoreError(w, r, runErr)
		return
	}
	writeJSON(w, http.StatusOK, client.SubmitTasksResponse{Tasks: results})
}

func (s *Server) requireBatchDependencies(w http.ResponseWriter) bool {
	if s.cfg.DepGate == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "DEPGATE_SERVICE_UNAVAILABLE", "dependency gate client is not configured")
		return false
	}
	if _, ok := s.cfg.Tasks.(TaskDepsClient); !ok {
		writeAPIError(w, http.StatusServiceUnavailable, "DEPGATE_SERVICE_UNAVAILABLE", "task client does not support dependency transitions")
		return false
	}
	return true
}

func (s *Server) reconcileBatchSubmission(
	ctx context.Context,
	batch *validatedBatch,
	regResp *depgate.RegisterBatchResp,
	results []task.SubmitTaskResp,
) error {
	probeIDs := batchUpstreamProbeIDs(regResp.UpstreamToProbe, batch.specs)
	submittedIDs := make([]string, 0, len(batch.specs))
	for _, spec := range batch.specs {
		submittedIDs = append(submittedIDs, spec.TaskID)
	}
	statuses, err := s.probeAndApplyUpstreams(ctx, batch.namespace, probeIDs, submittedIDs)
	if err != nil {
		return err
	}
	for i := range results {
		if status, exists := statuses[results[i].TaskID]; exists {
			results[i].Status = status
		}
	}
	return s.refreshBatchWaitingStatuses(ctx, results)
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

func (s *Server) parseBatchRequest(req *client.SubmitTasksRequest) (*validatedBatch, error) {
	if req == nil || len(req.Tasks) < 1 || len(req.Tasks) > depgate.MaxBatchTasks {
		return nil, &batchHTTPError{
			status:  http.StatusBadRequest,
			code:    "INVALID_ARGUMENT",
			message: "tasks count is outside the allowed range",
		}
	}
	namespace, err := batchTaskNamespace(req.Tasks)
	if err != nil {
		return nil, err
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

func batchTaskNamespace(specs []model.TaskSpec) (string, error) {
	namespace := ""
	for i, spec := range specs {
		taskNamespace := spec.Owner.Namespace
		if strings.TrimSpace(taskNamespace) == "" {
			return "", &batchHTTPError{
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
			return "", &batchHTTPError{
				status:  http.StatusBadRequest,
				code:    "MIXED_NAMESPACE",
				message: "all tasks in a batch must belong to one namespace",
			}
		}
	}
	return namespace, nil
}

func (s *Server) validateBatchRuns(req *client.SubmitTasksRequest, batch *validatedBatch) error {
	if req == nil {
		return nil
	}
	hasRunRef := req.Run != nil
	for i := range batch.specs {
		if batch.specs[i].Run == nil {
			continue
		}
		hasRunRef = true
		if err := batch.specs[i].Run.Validate(); err != nil {
			return &batchHTTPError{status: http.StatusBadRequest, code: "INVALID_RUN", message: "run metadata is invalid"}
		}
	}
	if hasRunRef {
		if err := validateRunNamespace(batch.namespace); err != nil {
			return &batchHTTPError{status: http.StatusBadRequest, code: "INVALID_RUN", message: "run metadata is invalid"}
		}
	}
	return s.prepareBatchRunMetadata(req, batch)
}

func validateBatchTaskSpecs(specs []model.TaskSpec) error {
	seen := make(map[string]struct{}, len(specs))
	for _, spec := range specs {
		if err := validateBatchTaskSpec(spec, seen); err != nil {
			return err
		}
	}
	return nil
}

func validateBatchTaskSpec(spec model.TaskSpec, seen map[string]struct{}) error {
	if err := validateTaskSecretRefs(spec.SecretRefs); err != nil {
		return &batchHTTPError{
			status:  http.StatusUnprocessableEntity,
			code:    "INVALID_SECRET_REF",
			message: "task secret_refs are invalid",
		}
	}
	if err := spec.Validate(); err != nil {
		return &batchHTTPError{status: http.StatusBadRequest, code: "INVALID_ARGUMENT", message: err.Error()}
	}
	if spec.Owner.Namespace != strings.TrimSpace(spec.Owner.Namespace) {
		return &batchHTTPError{
			status:  http.StatusBadRequest,
			code:    "INVALID_ARGUMENT",
			message: "task namespace must not have surrounding whitespace",
		}
	}
	if spec.TaskID != model.TaskID(spec.Owner, spec.Generation) {
		return &batchHTTPError{
			status:  http.StatusBadRequest,
			code:    "INVALID_ARGUMENT",
			message: "task_id does not match deterministic identity",
		}
	}
	if _, duplicate := seen[spec.TaskID]; duplicate {
		return &batchHTTPError{status: http.StatusBadRequest, code: "INVALID_ARGUMENT", message: "duplicate task_id in batch"}
	}
	seen[spec.TaskID] = struct{}{}
	return nil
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
	runErr := s.attachAcceptedTaskRun(r.Context(), &req.Spec, resp.TaskID)
	reconcileErr := s.reconcileDependentSubmit(r.Context(), resp, namespace, regResp, req.Spec.DependsOn)
	if reconcileErr == nil {
		s.publishTaskEvent(namespace, "task_submitted", map[string]any{
			"task_id":    resp.TaskID,
			"generation": resp.Generation,
			"status":     resp.Status,
		})
	}
	if runErr != nil {
		s.writeRunStoreError(w, principalFromContext(r.Context()), runErr)
		return
	}
	if reconcileErr != nil {
		writeDependencyProbeError(w, reconcileErr)
		return
	}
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

func (s *Server) prepareBatchRunMetadata(req *client.SubmitTasksRequest, batch *validatedBatch) error {
	if req == nil || req.Run == nil {
		return nil
	}
	if req.Run.Namespace == "" {
		req.Run.Namespace = batch.namespace
	} else if req.Run.Namespace != batch.namespace {
		return &batchHTTPError{status: http.StatusBadRequest, code: "MIXED_NAMESPACE", message: "run namespace must match task namespace"}
	}
	if err := validateUpsertRunRequest(*req.Run); err != nil {
		return &batchHTTPError{status: http.StatusBadRequest, code: "INVALID_RUN", message: "run metadata is invalid"}
	}
	for i := range batch.specs {
		if batch.specs[i].Run != nil && batch.specs[i].Run.RunID != req.Run.RunID {
			return &batchHTTPError{status: http.StatusBadRequest, code: "INVALID_RUN", message: "run metadata is invalid"}
		}
	}
	for i := range batch.specs {
		if batch.specs[i].Run != nil {
			continue
		}
		batch.specs[i].Run = &model.RunRef{
			RunID:       req.Run.RunID,
			Service:     req.Run.Service,
			RunKind:     req.Run.RunKind,
			DisplayName: req.Run.DisplayName,
		}
	}
	return nil
}

// preflightBatchRuns checks Run ownership as a read before task admission. It
// is not an ownership reservation: a concurrent writer in another namespace
// still fails atomically in the later Upsert or AttachTasks call.
func (s *Server) preflightBatchRuns(w http.ResponseWriter, r *http.Request, batch *validatedBatch) bool {
	principal := principalFromContext(r.Context())
	for _, runID := range batchRunIDs(batch.specs) {
		if s.cfg.Runs == nil {
			s.writeRunStoreError(w, principal, nil)
			return false
		}
		existing, found, err := s.cfg.Runs.Get(r.Context(), runID)
		if err != nil {
			s.writeRunStoreError(w, principal, err)
			return false
		}
		if found && existing.Namespace != batch.namespace {
			s.writeRunStoreError(w, principal, ErrRunNamespaceConflict)
			return false
		}
	}
	return true
}

func batchRunIDs(specs []model.TaskSpec) []string {
	seen := make(map[string]struct{}, len(specs))
	ids := make([]string, 0, len(specs))
	for _, spec := range specs {
		if spec.Run == nil || spec.Run.RunID == "" {
			continue
		}
		if _, duplicate := seen[spec.Run.RunID]; duplicate {
			continue
		}
		seen[spec.Run.RunID] = struct{}{}
		ids = append(ids, spec.Run.RunID)
	}
	sort.Strings(ids)
	return ids
}

func (s *Server) applyBatchRuns(
	ctx context.Context,
	batch *validatedBatch,
	req *client.SubmitTasksRequest,
	results []task.SubmitTaskResp,
) error {
	if req != nil && req.Run != nil {
		return s.applyBatchTopLevelRun(ctx, batch, req.Run, results)
	}
	groups := groupBatchRunAttachments(batch.specs)
	if len(groups) == 0 {
		return nil
	}
	if s.cfg.Runs == nil {
		return errRunStoreUnavailable
	}
	for _, group := range groups {
		if _, err := s.cfg.Runs.AttachTasks(ctx, group.ref, batch.namespace, group.taskIDs); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) applyBatchTopLevelRun(
	ctx context.Context,
	batch *validatedBatch,
	run *client.UpsertRunRequest,
	results []task.SubmitTaskResp,
) error {
	if s.cfg.Runs == nil {
		return errRunStoreUnavailable
	}
	if _, err := s.cfg.Runs.Upsert(ctx, *run, true); err != nil {
		return err
	}
	taskIDs := make([]string, 0, len(results))
	for _, result := range results {
		taskIDs = append(taskIDs, result.TaskID)
	}
	ref := model.RunRef{RunID: run.RunID, Service: run.Service, RunKind: run.RunKind, DisplayName: run.DisplayName}
	_, err := s.cfg.Runs.AttachTasks(ctx, ref, batch.namespace, taskIDs)
	return err
}

type batchRunGroup struct {
	ref     model.RunRef
	taskIDs []string
}

func groupBatchRunAttachments(specs []model.TaskSpec) []batchRunGroup {
	byID := make(map[string]*batchRunGroup)
	for _, spec := range specs {
		if spec.Run == nil || spec.Run.RunID == "" {
			continue
		}
		group := byID[spec.Run.RunID]
		if group == nil {
			group = &batchRunGroup{ref: model.RunRef{RunID: spec.Run.RunID}}
			byID[spec.Run.RunID] = group
		}
		if group.ref.Service == "" {
			group.ref.Service = spec.Run.Service
		}
		if group.ref.RunKind == "" {
			group.ref.RunKind = spec.Run.RunKind
		}
		if group.ref.DisplayName == "" {
			group.ref.DisplayName = spec.Run.DisplayName
		}
		group.taskIDs = append(group.taskIDs, spec.TaskID)
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	groups := make([]batchRunGroup, 0, len(ids))
	for _, id := range ids {
		groups = append(groups, *byID[id])
	}
	return groups
}

func (s *Server) writeBatchRunStoreError(w http.ResponseWriter, r *http.Request, err error) {
	principal := principalFromContext(r.Context())
	if s.cfg.Runs == nil || errors.Is(err, ErrInvalidRunRecord) || errors.Is(err, ErrRunPayloadTooLarge) || errors.Is(err, ErrRunNamespaceConflict) {
		s.writeRunStoreError(w, principal, err)
		return
	}
	writeAPIError(w, http.StatusServiceUnavailable, "BATCH_PARTIAL_RETRYABLE", "run membership update failed; retry batch")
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
