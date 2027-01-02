package run

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	// divergeOperationStateKey stores durable idempotent diverge operation records separately from
	// the Run index so an operation reservation never advances any Run revision.
	divergeOperationStateKey = "diverge_operations_v1"
	// divergeOperationLeaseTTL bounds how long an in-flight reservation is considered owned by its
	// caller. After a crash, a retry may atomically take over an expired reservation and reconcile
	// against the deterministic target Run ID.
	divergeOperationLeaseTTL = 10 * time.Minute
)

type persistedDivergeOperations struct {
	Operations map[string]DivergeOperationRecord `json:"operations,omitempty"`
}

func (a *OperatorActor) loadDivergeOperationsLocked(ctx context.Context) (persistedDivergeOperations, error) {
	out := persistedDivergeOperations{Operations: make(map[string]DivergeOperationRecord)}
	sm := a.GetStateManager()
	if sm == nil {
		return out, errors.New("operator: state manager not initialized")
	}
	ok, err := sm.Contains(ctx, divergeOperationStateKey)
	if err != nil {
		return out, fmt.Errorf("operator: check diverge operations: %w", err)
	}
	if !ok {
		return out, nil
	}
	if err := sm.Get(ctx, divergeOperationStateKey, &out); err != nil {
		return out, fmt.Errorf("operator: load diverge operations: %w", err)
	}
	if out.Operations == nil {
		out.Operations = make(map[string]DivergeOperationRecord)
	}
	return out, nil
}

func (a *OperatorActor) saveDivergeOperationsLocked(ctx context.Context, records persistedDivergeOperations) error {
	sm := a.GetStateManager()
	if sm == nil {
		return errors.New("operator: state manager not initialized")
	}
	if err := sm.Set(ctx, divergeOperationStateKey, records); err != nil {
		return fmt.Errorf("operator: stage diverge operations: %w", err)
	}
	if err := sm.Save(ctx); err != nil {
		sm.Flush(ctx)
		return fmt.Errorf("operator: save diverge operations: %w", err)
	}
	return nil
}

func divergeOperationConflict(record DivergeOperationRecord, format string, args ...any) *ReserveDivergeOperationResp {
	rec := record
	return &ReserveDivergeOperationResp{
		Conflict:     true,
		TargetRunID:  record.TargetRunID,
		Record:       &rec,
		ErrorCode:    ErrCodeIdempotencyConflict,
		StableCode:   ErrCodeIdempotencyConflict,
		ErrorMessage: fmt.Sprintf(format, args...),
	}
}

func divergeOperationLeaseTTLFor(req *ReserveDivergeOperationReq) time.Duration {
	if req != nil && req.LeaseSeconds > 0 {
		return time.Duration(req.LeaseSeconds) * time.Second
	}
	return divergeOperationLeaseTTL
}

// ReserveDivergeOperation atomically claims an operation identity. OperatorActor is the singleton
// serialization point for all server replicas, so two concurrent duplicate submissions can never
// both receive Reserved=true for the same identity.
func (a *OperatorActor) ReserveDivergeOperation(ctx context.Context, req *ReserveDivergeOperationReq) (*ReserveDivergeOperationResp, error) {
	if req == nil {
		req = &ReserveDivergeOperationReq{}
	}
	identity := strings.TrimSpace(req.OperationIdentity)
	if identity == "" {
		return &ReserveDivergeOperationResp{
			ErrorCode:    ErrCodeInvalidInput,
			ErrorMessage: "operation_identity is required",
		}, nil
	}
	fingerprint := strings.TrimSpace(req.RequestFingerprint)
	if fingerprint == "" {
		return &ReserveDivergeOperationResp{
			ErrorCode:    ErrCodeInvalidInput,
			ErrorMessage: "request_fingerprint is required",
		}, nil
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	records, err := a.loadDivergeOperationsLocked(ctx)
	if err != nil {
		return nil, err
	}
	now := a.opts.Clock()
	if existing, ok := records.Operations[identity]; ok {
		return a.reserveExistingDivergeOperationLocked(ctx, records, identity, existing, req, fingerprint, now)
	}
	return a.reserveNewDivergeOperationLocked(ctx, records, identity, req, fingerprint, now)
}

func (a *OperatorActor) reserveExistingDivergeOperationLocked(
	ctx context.Context,
	records persistedDivergeOperations,
	identity string,
	existing DivergeOperationRecord,
	req *ReserveDivergeOperationReq,
	fingerprint string,
	now time.Time,
) (*ReserveDivergeOperationResp, error) {
	if existing.RequestFingerprint != fingerprint {
		return divergeOperationConflict(existing,
			"operation %q was already used with a different request fingerprint", identity), nil
	}
	switch existing.Phase {
	case DivergeOperationPhaseCommitted:
		rec := existing
		return &ReserveDivergeOperationResp{
			Replayed:    true,
			TargetRunID: existing.TargetRunID,
			Record:      &rec,
		}, nil
	case DivergeOperationPhaseReserved:
		if existing.OwnerToken != "" && existing.LeaseExpiresAt.After(now) {
			rec := existing
			return &ReserveDivergeOperationResp{
				InProgress:  true,
				TargetRunID: existing.TargetRunID,
				Record:      &rec,
			}, nil
		}
	}
	requestedTargetRunID := strings.TrimSpace(req.TargetRunID)
	// A failed attempt or an expired reservation is re-claimed with the same deterministic
	// target Run ID so reconciliation can reuse already-created blobs, secrets and Git refs.
	if requestedTargetRunID != "" && existing.TargetRunID != "" && requestedTargetRunID != existing.TargetRunID {
		return divergeOperationConflict(existing,
			"operation %q is bound to target run %q, not %q", identity, existing.TargetRunID, requestedTargetRunID), nil
	}
	owner := uuid.NewString()
	existing.Phase = DivergeOperationPhaseReserved
	existing.OwnerToken = owner
	existing.ErrorCode = ""
	existing.ErrorMessage = ""
	existing.UpdatedAt = now
	existing.LeaseExpiresAt = now.Add(divergeOperationLeaseTTLFor(req))
	records.Operations[identity] = existing
	if err := a.saveDivergeOperationsLocked(ctx, records); err != nil {
		return nil, err
	}
	rec := existing
	return &ReserveDivergeOperationResp{
		Reserved:    true,
		Takeover:    true,
		OwnerToken:  owner,
		TargetRunID: existing.TargetRunID,
		Record:      &rec,
	}, nil
}

func (a *OperatorActor) reserveNewDivergeOperationLocked(
	ctx context.Context,
	records persistedDivergeOperations,
	identity string,
	req *ReserveDivergeOperationReq,
	fingerprint string,
	now time.Time,
) (*ReserveDivergeOperationResp, error) {
	targetRunID := strings.TrimSpace(req.TargetRunID)
	if targetRunID == "" {
		targetRunID = "run-" + uuid.NewString()
	}
	identities := make([]string, 0, len(records.Operations))
	for otherIdentity := range records.Operations {
		identities = append(identities, otherIdentity)
	}
	slices.Sort(identities)
	for _, otherIdentity := range identities {
		rec := records.Operations[otherIdentity]
		if otherIdentity != identity && rec.TargetRunID == targetRunID {
			return divergeOperationConflict(rec,
				"target run %q is already owned by operation %q", targetRunID, otherIdentity), nil
		}
	}
	owner := uuid.NewString()
	rec := DivergeOperationRecord{
		OperationIdentity:     identity,
		RequestFingerprint:    fingerprint,
		RawRequestFingerprint: strings.TrimSpace(req.RawRequestFingerprint),
		SourceRunID:           strings.TrimSpace(req.SourceRunID),
		NodeAddr:              strings.TrimSpace(req.NodeAddr),
		TargetRunID:           targetRunID,
		Phase:                 DivergeOperationPhaseReserved,
		OwnerToken:            owner,
		CreatedAt:             now,
		UpdatedAt:             now,
		LeaseExpiresAt:        now.Add(divergeOperationLeaseTTLFor(req)),
	}
	records.Operations[identity] = rec
	if err := a.saveDivergeOperationsLocked(ctx, records); err != nil {
		return nil, err
	}
	recCopy := rec
	return &ReserveDivergeOperationResp{
		Reserved:    true,
		OwnerToken:  owner,
		TargetRunID: targetRunID,
		Record:      &recCopy,
	}, nil
}

// CompleteDivergeOperation durably records the exact Run returned for an operation identity. It is
// idempotent: repeating the completion for an already-committed record returns the stored record.
func (a *OperatorActor) CompleteDivergeOperation(ctx context.Context, req *CompleteDivergeOperationReq) (*CompleteDivergeOperationResp, error) {
	if req == nil {
		req = &CompleteDivergeOperationReq{}
	}
	identity := strings.TrimSpace(req.OperationIdentity)
	if identity == "" || req.Result == nil {
		return &CompleteDivergeOperationResp{
			ErrorCode:    ErrCodeInvalidInput,
			ErrorMessage: "operation_identity and result are required",
		}, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	records, err := a.loadDivergeOperationsLocked(ctx)
	if err != nil {
		return nil, err
	}
	existing, ok := records.Operations[identity]
	if !ok {
		return &CompleteDivergeOperationResp{
			ErrorCode:    ErrCodeNotFound,
			ErrorMessage: fmt.Sprintf("diverge operation %q not found", identity),
		}, nil
	}
	if existing.Phase == DivergeOperationPhaseCommitted {
		rec := existing
		return &CompleteDivergeOperationResp{OK: true, Record: &rec}, nil
	}
	if token := strings.TrimSpace(req.OwnerToken); token != "" && existing.OwnerToken != "" && token != existing.OwnerToken {
		rec := existing
		return &CompleteDivergeOperationResp{
			Record:       &rec,
			ErrorCode:    ErrCodeConflict,
			ErrorMessage: "diverge operation reservation was superseded",
		}, nil
	}
	result := *req.Result
	if strings.TrimSpace(result.RunID) == "" {
		result.RunID = existing.TargetRunID
	}
	if result.RunID != existing.TargetRunID {
		rec := existing
		return &CompleteDivergeOperationResp{
			Record:       &rec,
			ErrorCode:    ErrCodeConflict,
			ErrorMessage: fmt.Sprintf("result run %q does not match reserved target run %q", result.RunID, existing.TargetRunID),
		}, nil
	}
	now := a.opts.Clock()
	existing.Phase = DivergeOperationPhaseCommitted
	existing.Result = &result
	existing.ErrorCode = ""
	existing.ErrorMessage = ""
	existing.UpdatedAt = now
	existing.LeaseExpiresAt = time.Time{}
	records.Operations[identity] = existing
	if err := a.saveDivergeOperationsLocked(ctx, records); err != nil {
		return nil, err
	}
	rec := existing
	return &CompleteDivergeOperationResp{OK: true, Record: &rec}, nil
}

// FailDivergeOperation records a definitive failure. The operation identity and target Run ID are
// retained so a later retry with the same fingerprint can re-claim and reconcile the same Run.
func (a *OperatorActor) FailDivergeOperation(ctx context.Context, req *FailDivergeOperationReq) (*FailDivergeOperationResp, error) {
	if req == nil {
		req = &FailDivergeOperationReq{}
	}
	identity := strings.TrimSpace(req.OperationIdentity)
	if identity == "" {
		return &FailDivergeOperationResp{
			ErrorCode:    ErrCodeInvalidInput,
			ErrorMessage: "operation_identity is required",
		}, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	records, err := a.loadDivergeOperationsLocked(ctx)
	if err != nil {
		return nil, err
	}
	existing, ok := records.Operations[identity]
	if !ok {
		return &FailDivergeOperationResp{
			ErrorCode:    ErrCodeNotFound,
			ErrorMessage: fmt.Sprintf("diverge operation %q not found", identity),
		}, nil
	}
	if existing.Phase == DivergeOperationPhaseCommitted {
		rec := existing
		return &FailDivergeOperationResp{OK: true, Record: &rec}, nil
	}
	if token := strings.TrimSpace(req.OwnerToken); token != "" && existing.OwnerToken != "" && token != existing.OwnerToken {
		rec := existing
		return &FailDivergeOperationResp{
			Record:       &rec,
			ErrorCode:    ErrCodeConflict,
			ErrorMessage: "diverge operation reservation was superseded",
		}, nil
	}
	now := a.opts.Clock()
	existing.Phase = DivergeOperationPhaseFailed
	existing.ErrorCode = strings.TrimSpace(req.ErrorCode)
	existing.ErrorMessage = strings.TrimSpace(req.ErrorMessage)
	existing.OwnerToken = ""
	existing.UpdatedAt = now
	existing.LeaseExpiresAt = time.Time{}
	records.Operations[identity] = existing
	if err := a.saveDivergeOperationsLocked(ctx, records); err != nil {
		return nil, err
	}
	rec := existing
	return &FailDivergeOperationResp{OK: true, Record: &rec}, nil
}

// GetDivergeOperation returns one durable operation record, if present.
func (a *OperatorActor) GetDivergeOperation(ctx context.Context, req *GetDivergeOperationReq) (*GetDivergeOperationResp, error) {
	if req == nil {
		req = &GetDivergeOperationReq{}
	}
	identity := strings.TrimSpace(req.OperationIdentity)
	if identity == "" {
		return &GetDivergeOperationResp{}, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	records, err := a.loadDivergeOperationsLocked(ctx)
	if err != nil {
		return nil, err
	}
	rec, ok := records.Operations[identity]
	if !ok {
		return &GetDivergeOperationResp{}, nil
	}
	recCopy := rec
	return &GetDivergeOperationResp{Found: true, Record: &recCopy}, nil
}
