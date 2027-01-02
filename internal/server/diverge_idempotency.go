package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/session"
)

const (
	// divergeOperationPollInterval bounds how quickly a concurrent duplicate notices that the
	// winning request committed its durable operation record.
	divergeOperationPollInterval = 10 * time.Millisecond
	// divergeOperationLeaseSeconds is the durable reservation lease. It is longer than the commit
	// timeout so a healthy in-flight clone is never stolen, while a crashed owner is recoverable.
	divergeOperationLeaseSeconds = 600
)

type divergeOperationIdentity struct {
	identity             string
	requestedTargetRunID string
	hasIdentity          bool
}

// resolveDivergeOperationIdentity merges the Idempotency-Key header, the optional JSON
// idempotency_key and the deterministic target_run_id into one durable operation identity.
func resolveDivergeOperationIdentity(headerKey string, body run.DivergeRunRequest) (divergeOperationIdentity, *apiError) {
	header := strings.TrimSpace(headerKey)
	bodyKey := strings.TrimSpace(body.IdempotencyKey)
	if header != "" && bodyKey != "" && header != bodyKey {
		return divergeOperationIdentity{}, &apiError{
			Status: http.StatusBadRequest,
			Payload: restErrorPayload("Idempotency-Key header and idempotency_key body must match",
				restErrorOptions{Code: run.ErrCodeConfigConflict, Retryable: boolPtr(false)}),
		}
	}
	key := header
	if key == "" {
		key = bodyKey
	}
	targetRunID := strings.TrimSpace(body.TargetRunID)
	if targetRunID != "" {
		if err := validateDivergeTargetRunID(targetRunID); err != nil {
			return divergeOperationIdentity{}, &apiError{
				Status: http.StatusBadRequest,
				Payload: restErrorPayload(err.Error(),
					restErrorOptions{Code: run.ErrCodeInvalidInput, Retryable: boolPtr(false)}),
			}
		}
	}
	switch {
	case key != "":
		return divergeOperationIdentity{
			identity:             "key:" + key,
			requestedTargetRunID: targetRunID,
			hasIdentity:          true,
		}, nil
	case targetRunID != "":
		return divergeOperationIdentity{
			identity:             "target:" + targetRunID,
			requestedTargetRunID: targetRunID,
			hasIdentity:          true,
		}, nil
	default:
		return divergeOperationIdentity{}, nil
	}
}

func validateDivergeTargetRunID(runID string) error {
	if runID == "" {
		return errors.New("target_run_id is required when provided")
	}
	if len(runID) > 128 {
		return fmt.Errorf("target_run_id %q is too long (max 128 characters)", runID)
	}
	for i, r := range runID {
		valid := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '-' || r == '_' || r == '.'
		if !valid || (i == 0 && (r == '-' || r == '_' || r == '.')) {
			return fmt.Errorf("target_run_id %q contains invalid characters", runID)
		}
	}
	if strings.Contains(runID, "..") {
		return fmt.Errorf("target_run_id %q contains invalid path segments", runID)
	}
	return nil
}

type divergeRawFingerprintInput struct {
	SourceRunID            string            `json:"source_run_id"`
	NodeAddr               string            `json:"node_addr"`
	Namespace              string            `json:"namespace"`
	BaseMode               string            `json:"base_mode"`
	OverrideMode           string            `json:"override_mode"`
	InlineHCL              string            `json:"inline_hcl"`
	OverrideFile           string            `json:"override_file"`
	Overrides              map[string]string `json:"overrides,omitempty"`
	Envs                   map[string]string `json:"envs,omitempty"`
	Secrets                map[string]string `json:"secrets,omitempty"`
	ExpectedStatus         string            `json:"expected_status"`
	ExpectedGeneration     uint64            `json:"expected_generation"`
	ExpectedControlVersion uint64            `json:"expected_control_version"`
	ExpectedRevision       uint64            `json:"expected_revision"`
	RequestedTargetRunID   string            `json:"requested_target_run_id"`
}

func divergeRawRequestFingerprint(runID, nodeAddr string, body run.DivergeRunRequest) string {
	input := divergeRawFingerprintInput{
		SourceRunID:            strings.TrimSpace(runID),
		NodeAddr:               strings.TrimSpace(nodeAddr),
		Namespace:              strings.TrimSpace(body.Namespace),
		BaseMode:               strings.ToLower(strings.TrimSpace(body.BaseMode)),
		OverrideMode:           strings.ToLower(strings.TrimSpace(body.OverrideMode)),
		InlineHCL:              body.InlineHCL,
		OverrideFile:           strings.TrimSpace(body.OverrideFile),
		Overrides:              cloneStringMap(body.Overrides),
		Envs:                   cloneStringMap(body.Envs),
		Secrets:                cloneStringMap(body.Secrets),
		ExpectedStatus:         strings.ToUpper(strings.TrimSpace(body.ExpectedStatus)),
		ExpectedGeneration:     body.ExpectedGeneration,
		ExpectedControlVersion: body.ExpectedControlVersion,
		ExpectedRevision:       body.ExpectedRevision,
		RequestedTargetRunID:   strings.TrimSpace(body.TargetRunID),
	}
	return sha256CanonicalJSON(input)
}

type divergeCanonicalFingerprintInput struct {
	RawRequestFingerprint string                     `json:"raw_request_fingerprint"`
	SourceRunID           string                     `json:"source_run_id"`
	NodeAddr              string                     `json:"node_addr"`
	Namespace             string                     `json:"namespace"`
	BaseMode              string                     `json:"base_mode"`
	OverrideMode          string                     `json:"override_mode"`
	InlineHCL             string                     `json:"inline_hcl"`
	OverrideFile          string                     `json:"override_file"`
	Overrides             map[string]string          `json:"overrides,omitempty"`
	EffectiveHCL          map[string]string          `json:"effective_hcl,omitempty"`
	Envs                  map[string]string          `json:"envs,omitempty"`
	Secrets               map[string]string          `json:"secrets,omitempty"`
	Preconditions         run.ControlPreconditionReq `json:"preconditions"`
	RequestedTargetRunID  string                     `json:"requested_target_run_id,omitempty"`
}

// divergeCanonicalRequestFingerprint hashes the effective diverge request after overlay
// resolution. It deliberately excludes mutable source projections (such as the current work-head
// SHA) so a retry after the source advances still replays the exact same committed Run.
func divergeCanonicalRequestFingerprint(
	runID string,
	target *divergeTarget,
	targetNS string,
	body run.DivergeRunRequest,
	rawFingerprint string,
	base *divergeBaseTarget,
	overlays *divergeOverlaySet,
	preflight *divergePreflight,
) string {
	input := divergeCanonicalFingerprintInput{
		RawRequestFingerprint: rawFingerprint,
		SourceRunID:           strings.TrimSpace(runID),
		Namespace:             targetNS,
		InlineHCL:             body.InlineHCL,
		OverrideFile:          strings.TrimSpace(body.OverrideFile),
		Overrides:             cloneStringMap(body.Overrides),
		Envs:                  cloneStringMap(body.Envs),
		Secrets:               cloneStringMap(body.Secrets),
		Preconditions:         divergePreconditions(target.targetAddr, body),
		RequestedTargetRunID:  strings.TrimSpace(body.TargetRunID),
	}
	input.Preconditions.ExpectedStatus = strings.ToUpper(strings.TrimSpace(input.Preconditions.ExpectedStatus))
	if target != nil {
		input.NodeAddr = target.targetAddr
	}
	if base != nil {
		input.BaseMode = base.baseMode
		input.OverrideMode = string(base.overrideMode)
	}
	if overlays != nil {
		input.Overrides = cloneStringMap(overlays.overlays)
	}
	if preflight != nil {
		input.EffectiveHCL = cloneStringMap(preflight.merged)
	}
	return sha256CanonicalJSON(input)
}

func sha256CanonicalJSON(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		// All fingerprint inputs are plain maps/strings/structs, so encoding can never fail.
		panic(fmt.Sprintf("server: marshal diverge fingerprint: %v", err))
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func (s *Server) divergeOperationBackend() (DivergeOperationBackend, error) {
	if s.cfg.Backend == nil {
		return nil, errors.New("server backend unavailable")
	}
	backend, ok := s.cfg.Backend.(DivergeOperationBackend)
	if !ok {
		return nil, errDivergeOperationUnsupported
	}
	return backend, nil
}

func divergeIdempotencyConflictAPI(record *run.DivergeOperationRecord) *apiError {
	payload := restErrorPayload("idempotency key was already used with a different diverge request",
		restErrorOptions{Code: run.ErrCodeIdempotencyConflict, Retryable: boolPtr(false)})
	if record != nil {
		if record.OperationIdentity != "" {
			payload["operation_identity"] = record.OperationIdentity
		}
		if record.TargetRunID != "" {
			payload["target_run_id"] = record.TargetRunID
		}
	}
	return &apiError{Status: http.StatusConflict, Payload: payload, Cause: run.ErrIdempotencyConflict}
}

func divergeTargetOwnedByOperation(state *run.GetRunStateResp, identity, fingerprint string) bool {
	if state == nil || state.DivergeOperation == nil {
		return false
	}
	identity = strings.TrimSpace(identity)
	fingerprint = strings.TrimSpace(fingerprint)
	if identity == "" || fingerprint == "" {
		return false
	}
	return strings.TrimSpace(state.DivergeOperation.OperationIdentity) == identity &&
		strings.TrimSpace(state.DivergeOperation.RequestFingerprint) == fingerprint
}

func divergeTargetCollisionError(targetRunID, identity string) error {
	msg := fmt.Sprintf("target run %q already exists and is not owned by this diverge operation", targetRunID)
	if strings.TrimSpace(identity) != "" {
		msg = fmt.Sprintf("target run %q already exists and is not owned by diverge operation %q", targetRunID, identity)
	}
	return fmt.Errorf("%w: %s", run.ErrRunConflict, msg)
}

func divergeTargetCollisionAPI(targetRunID, identity string) *apiError {
	err := divergeTargetCollisionError(targetRunID, identity)
	payload := restErrorPayload(err.Error(), restErrorOptions{Code: run.ErrCodeConflict, Retryable: boolPtr(false)})
	if targetRunID != "" {
		payload["target_run_id"] = targetRunID
	}
	if identity != "" {
		payload["operation_identity"] = identity
	}
	return &apiError{Status: http.StatusConflict, Payload: payload, Cause: run.ErrRunConflict}
}

func divergeOperationFailureAPI(record *run.DivergeOperationRecord) *apiError {
	if record == nil {
		return &apiError{
			Status:  http.StatusServiceUnavailable,
			Payload: restErrorPayload("diverge operation failed", restErrorOptions{Retryable: boolPtr(true)}),
		}
	}
	code := strings.TrimSpace(record.ErrorCode)
	status := http.StatusConflict
	switch code {
	case run.ErrCodeConfigConflict, run.ErrCodeInvalidInput:
		status = http.StatusUnprocessableEntity
	case run.ErrCodeNotFound:
		status = http.StatusNotFound
	case run.ErrCodeSystemPaused:
		status = http.StatusConflict
	case "":
		status = http.StatusServiceUnavailable
	}
	msg := strings.TrimSpace(record.ErrorMessage)
	if msg == "" {
		msg = "diverge operation failed"
	}
	retryable := code == "" || code == run.ErrCodeSystemPaused
	return &apiError{
		Status:  status,
		Payload: restErrorPayload(msg, restErrorOptions{Code: code, Retryable: boolPtr(retryable)}),
	}
}

func cloneDivergeResponse(in *run.DivergeRunResponse) *run.DivergeRunResponse {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

func divergeAPIErrorMessage(apiErr *apiError) string {
	if apiErr == nil {
		return ""
	}
	if payload, ok := apiErr.Payload.(map[string]any); ok {
		if msg, ok := payload["error"].(string); ok && strings.TrimSpace(msg) != "" {
			return msg
		}
		if msg, ok := payload["message"].(string); ok && strings.TrimSpace(msg) != "" {
			return msg
		}
	}
	if apiErr.Cause != nil {
		return apiErr.Cause.Error()
	}
	return ""
}

type divergeReplayContext struct {
	canonical string
	target    *divergeTarget
	base      *divergeBaseTarget
	targetNS  string
}

// resolveDivergeReplayContext resolves the effective overlay of an existing operation to verify
// that a replay did not change effective HCL (for example via a changed override_file). A nil
// return means the source projection is no longer resolvable; the caller may still replay the
// durably stored result because the raw request fingerprint already matched.
func (s *Server) resolveDivergeReplayContext(
	ctx context.Context,
	in DivergeInput,
	runID, nodeAddr string,
	body run.DivergeRunRequest,
	rawFingerprint string,
) *divergeReplayContext {
	target, apiErr := s.loadDivergeTarget(ctx, in, runID, nodeAddr, false)
	if apiErr != nil {
		return nil
	}
	base, apiErr := s.resolveDivergeBase(ctx, in, target)
	if apiErr != nil {
		return nil
	}
	overlaySet, preflight, apiErr := s.preflightDivergeRequest(target, body, base.overrideMode)
	if apiErr != nil {
		return nil
	}
	targetNS := divergeTargetNamespace(target.state, body)
	return &divergeReplayContext{
		canonical: divergeCanonicalRequestFingerprint(runID, target, targetNS, body, rawFingerprint, base, overlaySet, preflight),
		target:    target,
		base:      base,
		targetNS:  targetNS,
	}
}

func (s *Server) waitForDivergeOperation(
	ctx context.Context,
	backend DivergeOperationBackend,
	identity string,
	current *run.DivergeOperationRecord,
) (*run.DivergeOperationRecord, error) {
	for {
		if current != nil {
			switch current.Phase {
			case run.DivergeOperationPhaseCommitted, run.DivergeOperationPhaseFailed:
				return current, nil
			}
			if current.LeaseExpiresAt.IsZero() || !current.LeaseExpiresAt.After(time.Now().UTC()) {
				return current, nil
			}
		}
		timer := time.NewTimer(divergeOperationPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		resp, err := backend.GetDivergeOperation(ctx, &run.GetDivergeOperationReq{OperationIdentity: identity})
		if err != nil {
			return nil, err
		}
		if resp == nil || !resp.Found || resp.Record == nil {
			return nil, nil
		}
		current = resp.Record
	}
}

func (s *Server) reconcileExistingDivergeTarget(ctx context.Context, targetRunID string) (*run.GetRunStateResp, error) {
	state, err := s.cfg.Backend.GetRunState(ctx, targetRunID)
	if err != nil {
		return nil, err
	}
	return state, nil
}

func (s *Server) completeDivergeOperation(
	ctx context.Context,
	backend DivergeOperationBackend,
	identity, ownerToken string,
	result *run.DivergeRunResponse,
) error {
	if backend == nil || identity == "" || result == nil {
		return nil
	}
	resp, err := backend.CompleteDivergeOperation(ctx, &run.CompleteDivergeOperationReq{
		OperationIdentity: identity,
		OwnerToken:        ownerToken,
		Result:            result,
	})
	if err != nil {
		return err
	}
	if resp == nil || !resp.OK {
		msg := "complete diverge operation failed"
		if resp != nil && resp.ErrorMessage != "" {
			msg = resp.ErrorMessage
		}
		return errors.New(msg)
	}
	return nil
}

func (s *Server) failDivergeOperation(
	ctx context.Context,
	backend DivergeOperationBackend,
	identity, ownerToken, code, message string,
) {
	if backend == nil || identity == "" {
		return
	}
	failCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), divergeCleanupTimeout)
	defer cancel()
	_, _ = backend.FailDivergeOperation(failCtx, &run.FailDivergeOperationReq{
		OperationIdentity: identity,
		OwnerToken:        ownerToken,
		ErrorCode:         code,
		ErrorMessage:      message,
	})
}

func callerIsMCP(in DivergeInput) bool {
	return in.Caller.Normalize().EffectiveKind() == session.CallerKindMCP
}

func (s *Server) requireDivergeOperationBackend() (DivergeOperationBackend, *apiError) {
	backend, err := s.divergeOperationBackend()
	if err == nil {
		return backend, nil
	}
	retryable := !errors.Is(err, errDivergeOperationUnsupported)
	return nil, &apiError{
		Status: http.StatusServiceUnavailable,
		Payload: restErrorPayload("durable diverge operation store unavailable: "+err.Error(),
			restErrorOptions{Retryable: boolPtr(retryable)}),
		Cause: err,
	}
}

func divergeWaitAPIError(waitErr error) *apiError {
	if errors.Is(waitErr, context.Canceled) || errors.Is(waitErr, context.DeadlineExceeded) {
		return &apiError{
			Status:  http.StatusRequestTimeout,
			Payload: restErrorPayload("diverge request canceled while awaiting idempotent operation", restErrorOptions{Retryable: boolPtr(true)}),
			Cause:   waitErr,
		}
	}
	return &apiError{
		Status:  http.StatusServiceUnavailable,
		Payload: restErrorPayload("unable to await diverge operation: "+waitErr.Error(), restErrorOptions{Retryable: boolPtr(true)}),
		Cause:   waitErr,
	}
}

func (s *Server) replayStoredDivergeResult(
	ctx context.Context,
	in DivergeInput,
	runID, nodeAddr string,
	body run.DivergeRunRequest,
	rawFingerprint string,
	rec *run.DivergeOperationRecord,
) *apiError {
	if rec == nil {
		return nil
	}
	if replayCtx := s.resolveDivergeReplayContext(ctx, in, runID, nodeAddr, body, rawFingerprint); replayCtx != nil &&
		rec.RequestFingerprint != "" && replayCtx.canonical != rec.RequestFingerprint {
		return divergeIdempotencyConflictAPI(rec)
	}
	return nil
}

func (s *Server) divergeReconciledResult(
	ctx context.Context,
	in DivergeInput,
	runID, nodeAddr string,
	body run.DivergeRunRequest,
	rawFingerprint string,
	rec *run.DivergeOperationRecord,
	state *run.GetRunStateResp,
) (*run.DivergeRunResponse, *apiError) {
	result := &run.DivergeRunResponse{
		RunID:            rec.TargetRunID,
		ParentRunID:      runID,
		DivergedFromNode: rec.NodeAddr,
		Namespace:        config.NormalizeNamespace(state.Namespace),
		Status:           state.Status,
	}
	if replayCtx := s.resolveDivergeReplayContext(ctx, in, runID, nodeAddr, body, rawFingerprint); replayCtx != nil {
		if rec.RequestFingerprint != "" && replayCtx.canonical != rec.RequestFingerprint {
			return nil, divergeIdempotencyConflictAPI(rec)
		}
		result.DivergedFromNode = replayCtx.target.targetAddr
		result.BaseMode = replayCtx.base.baseMode
		result.Namespace = replayCtx.targetNS
	}
	return result, nil
}

func (s *Server) reconcileDivergeOperationBeforeLoad(
	ctx context.Context,
	in DivergeInput,
	runID, nodeAddr string,
	body run.DivergeRunRequest,
	rawFingerprint string,
	identity divergeOperationIdentity,
	opBackend DivergeOperationBackend,
) (*run.DivergeRunResponse, bool, *apiError) {
	existing, err := opBackend.GetDivergeOperation(ctx, &run.GetDivergeOperationReq{OperationIdentity: identity.identity})
	if err != nil {
		return nil, false, &apiError{
			Status:  http.StatusServiceUnavailable,
			Payload: restErrorPayload("unable to read durable diverge operation: "+err.Error(), restErrorOptions{Retryable: boolPtr(true)}),
			Cause:   err,
		}
	}
	if existing == nil || !existing.Found || existing.Record == nil {
		return nil, false, nil
	}
	rec := existing.Record
	if rec.RawRequestFingerprint != "" && rec.RawRequestFingerprint != rawFingerprint {
		return nil, true, divergeIdempotencyConflictAPI(rec)
	}
	switch rec.Phase {
	case run.DivergeOperationPhaseCommitted:
		if rec.Result != nil {
			if apiErr := s.replayStoredDivergeResult(ctx, in, runID, nodeAddr, body, rawFingerprint, rec); apiErr != nil {
				return nil, true, apiErr
			}
			return cloneDivergeResponse(rec.Result), true, nil
		}
		if state, stateErr := s.reconcileExistingDivergeTarget(ctx, rec.TargetRunID); stateErr == nil && state != nil {
			if !divergeTargetOwnedByOperation(state, rec.OperationIdentity, rec.RequestFingerprint) {
				return nil, true, divergeTargetCollisionAPI(rec.TargetRunID, rec.OperationIdentity)
			}
			result, apiErr := s.divergeReconciledResult(ctx, in, runID, nodeAddr, body, rawFingerprint, rec, state)
			if apiErr != nil {
				return nil, true, apiErr
			}
			return result, true, nil
		}
	case run.DivergeOperationPhaseReserved:
		return s.reconcileReservedRecordBeforeLoad(ctx, in, runID, nodeAddr, body, rawFingerprint, identity, opBackend, rec)
	}
	return nil, false, nil
}

func (s *Server) reconcileReservedRecordBeforeLoad(
	ctx context.Context,
	in DivergeInput,
	runID, nodeAddr string,
	body run.DivergeRunRequest,
	rawFingerprint string,
	identity divergeOperationIdentity,
	opBackend DivergeOperationBackend,
	rec *run.DivergeOperationRecord,
) (*run.DivergeRunResponse, bool, *apiError) {
	// Reconcile a crash/lost reply where the target Run was already committed even though the
	// operation record was not yet marked committed.
	if rec.TargetRunID != "" {
		if state, stateErr := s.reconcileExistingDivergeTarget(ctx, rec.TargetRunID); stateErr == nil && state != nil {
			if !divergeTargetOwnedByOperation(state, rec.OperationIdentity, rec.RequestFingerprint) {
				s.failDivergeOperation(ctx, opBackend, identity.identity, rec.OwnerToken, run.ErrCodeConflict,
					divergeTargetCollisionError(rec.TargetRunID, rec.OperationIdentity).Error())
				return nil, true, divergeTargetCollisionAPI(rec.TargetRunID, rec.OperationIdentity)
			}
			result, apiErr := s.divergeReconciledResult(ctx, in, runID, nodeAddr, body, rawFingerprint, rec, state)
			if apiErr != nil {
				return nil, true, apiErr
			}
			if completeErr := s.completeDivergeOperation(ctx, opBackend, identity.identity, "", result); completeErr != nil {
				return nil, true, &apiError{
					Status:  http.StatusServiceUnavailable,
					Payload: restErrorPayload("diverge run was reconciled but operation completion was not persisted: "+completeErr.Error(), restErrorOptions{Retryable: boolPtr(true)}),
					Cause:   completeErr,
				}
			}
			return result, true, nil
		}
	}
	if rec.OwnerToken == "" || !rec.LeaseExpiresAt.After(time.Now().UTC()) {
		return nil, false, nil
	}
	// A concurrent duplicate must wait for the in-flight owner instead of re-validating admission
	// preconditions against a source that may have advanced mid-flight.
	record, waitErr := s.waitForDivergeOperation(ctx, opBackend, identity.identity, rec)
	if waitErr != nil {
		return nil, true, divergeWaitAPIError(waitErr)
	}
	if record != nil && record.Phase == run.DivergeOperationPhaseCommitted && record.Result != nil {
		if apiErr := s.replayStoredDivergeResult(ctx, in, runID, nodeAddr, body, rawFingerprint, record); apiErr != nil {
			return nil, true, apiErr
		}
		return cloneDivergeResponse(record.Result), true, nil
	}
	if record != nil && record.Phase == run.DivergeOperationPhaseFailed {
		return nil, true, divergeOperationFailureAPI(record)
	}
	return nil, false, nil
}

type divergeReservationOutcome struct {
	targetRunID string
	ownerToken  string
	result      *run.DivergeRunResponse
}

type divergeReserveDecision struct {
	outcome *divergeReservationOutcome
	retry   bool
}

func (s *Server) reserveDivergeOperation(
	ctx context.Context,
	opBackend DivergeOperationBackend,
	identity divergeOperationIdentity,
	canonicalFingerprint, rawFingerprint, runID string,
	target *divergeTarget,
	base *divergeBaseTarget,
	targetNS string,
) (*divergeReservationOutcome, *apiError) {
	for {
		resp, reserveErr := opBackend.ReserveDivergeOperation(ctx, &run.ReserveDivergeOperationReq{
			OperationIdentity:     identity.identity,
			RequestFingerprint:    canonicalFingerprint,
			RawRequestFingerprint: rawFingerprint,
			SourceRunID:           runID,
			NodeAddr:              target.targetAddr,
			TargetRunID:           identity.requestedTargetRunID,
			LeaseSeconds:          divergeOperationLeaseSeconds,
		})
		if reserveErr != nil {
			return nil, &apiError{
				Status:  http.StatusServiceUnavailable,
				Payload: restErrorPayload("unable to reserve durable diverge operation: "+reserveErr.Error(), restErrorOptions{Retryable: boolPtr(true)}),
				Cause:   reserveErr,
			}
		}
		decision, apiErr := s.handleDivergeReserveResponse(ctx, opBackend, identity, resp, runID, target, base, targetNS)
		if apiErr != nil {
			return nil, apiErr
		}
		if decision.retry {
			continue
		}
		return decision.outcome, nil
	}
}

func (s *Server) handleDivergeReserveResponse(
	ctx context.Context,
	opBackend DivergeOperationBackend,
	identity divergeOperationIdentity,
	resp *run.ReserveDivergeOperationResp,
	runID string,
	target *divergeTarget,
	base *divergeBaseTarget,
	targetNS string,
) (*divergeReserveDecision, *apiError) {
	if resp == nil {
		return nil, &apiError{Status: http.StatusServiceUnavailable, Payload: restErrorPayload("diverge operation reservation returned no decision", restErrorOptions{Retryable: boolPtr(true)})}
	}
	if resp.Conflict || resp.ErrorCode == run.ErrCodeIdempotencyConflict {
		return nil, divergeIdempotencyConflictAPI(resp.Record)
	}
	if resp.ErrorCode != "" {
		return nil, &apiError{
			Status:  http.StatusBadRequest,
			Payload: restErrorPayload(resp.ErrorMessage, restErrorOptions{Code: resp.ErrorCode, Retryable: boolPtr(false)}),
		}
	}
	if resp.Replayed || (resp.Record != nil && resp.Record.Phase == run.DivergeOperationPhaseCommitted) {
		result, apiErr := s.replayCommittedDivergeRecord(ctx, opBackend, resp.Record, runID, target, base, targetNS)
		if apiErr != nil {
			return nil, apiErr
		}
		return &divergeReserveDecision{outcome: &divergeReservationOutcome{targetRunID: result.RunID, result: result}}, nil
	}
	if resp.InProgress {
		return s.handleDivergeReserveInProgress(ctx, opBackend, identity, resp, runID, target, base, targetNS)
	}
	if resp.Reserved {
		outcome, apiErr := s.reconcileReservedDivergeTarget(ctx, opBackend, identity, resp, runID, target, base, targetNS)
		if apiErr != nil {
			return nil, apiErr
		}
		return &divergeReserveDecision{outcome: outcome}, nil
	}
	return nil, &apiError{Status: http.StatusServiceUnavailable, Payload: restErrorPayload("diverge operation reservation returned no decision", restErrorOptions{Retryable: boolPtr(true)})}
}

func (s *Server) handleDivergeReserveInProgress(
	ctx context.Context,
	opBackend DivergeOperationBackend,
	identity divergeOperationIdentity,
	resp *run.ReserveDivergeOperationResp,
	runID string,
	target *divergeTarget,
	base *divergeBaseTarget,
	targetNS string,
) (*divergeReserveDecision, *apiError) {
	record, waitErr := s.waitForDivergeOperation(ctx, opBackend, identity.identity, resp.Record)
	if waitErr != nil {
		return nil, divergeWaitAPIError(waitErr)
	}
	if record != nil && record.Phase == run.DivergeOperationPhaseCommitted {
		result, apiErr := s.replayCommittedDivergeRecord(ctx, opBackend, record, runID, target, base, targetNS)
		if apiErr != nil {
			return nil, apiErr
		}
		return &divergeReserveDecision{outcome: &divergeReservationOutcome{targetRunID: result.RunID, result: result}}, nil
	}
	if record != nil && record.Phase == run.DivergeOperationPhaseFailed {
		return nil, divergeOperationFailureAPI(record)
	}
	return &divergeReserveDecision{retry: true}, nil
}

func (s *Server) reconcileReservedDivergeTarget(
	ctx context.Context,
	opBackend DivergeOperationBackend,
	identity divergeOperationIdentity,
	reservation *run.ReserveDivergeOperationResp,
	runID string,
	target *divergeTarget,
	base *divergeBaseTarget,
	targetNS string,
) (*divergeReservationOutcome, *apiError) {
	newRunID := reservation.TargetRunID
	ownerToken := reservation.OwnerToken
	fingerprint := ""
	if reservation.Record != nil {
		fingerprint = reservation.Record.RequestFingerprint
	}
	// A retry after a lost reply or crash reconciles the deterministic target Run before
	// touching blobs, Git anchors, secrets or StartRun again.
	if state, stateErr := s.reconcileExistingDivergeTarget(ctx, newRunID); stateErr == nil && state != nil {
		if !divergeTargetOwnedByOperation(state, identity.identity, fingerprint) {
			s.failDivergeOperation(ctx, opBackend, identity.identity, ownerToken, run.ErrCodeConflict,
				divergeTargetCollisionError(newRunID, identity.identity).Error())
			return nil, divergeTargetCollisionAPI(newRunID, identity.identity)
		}
		result := &run.DivergeRunResponse{
			RunID:            newRunID,
			ParentRunID:      runID,
			DivergedFromNode: target.targetAddr,
			BaseMode:         base.baseMode,
			Namespace:        targetNS,
			Status:           state.Status,
		}
		if completeErr := s.completeDivergeOperation(ctx, opBackend, identity.identity, ownerToken, result); completeErr != nil {
			s.failDivergeOperation(ctx, opBackend, identity.identity, ownerToken, "", completeErr.Error())
			return nil, &apiError{
				Status:  http.StatusServiceUnavailable,
				Payload: restErrorPayload("diverge run was reconciled but operation completion was not persisted: "+completeErr.Error(), restErrorOptions{Retryable: boolPtr(true)}),
				Cause:   completeErr,
			}
		}
		return &divergeReservationOutcome{targetRunID: newRunID, result: result}, nil
	} else if stateErr != nil && !errors.Is(stateErr, run.ErrRunNotFound) {
		return nil, &apiError{
			Status:  http.StatusServiceUnavailable,
			Payload: restErrorPayload("unable to reconcile existing diverge target: "+stateErr.Error(), restErrorOptions{Retryable: boolPtr(true)}),
			Cause:   stateErr,
		}
	}
	return &divergeReservationOutcome{targetRunID: newRunID, ownerToken: ownerToken}, nil
}
