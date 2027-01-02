package run

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lonegunmanb/sofa/nib/protocol"
)

const (
	// divergeAdmissionStateKey stores pending diverge admission reservations separately from the
	// run state so Begin/Commit/Release never advance the run's optimistic Revision.
	divergeAdmissionStateKey = "diverge_admissions_v1"
	// divergeAbandonedStateKey stores durable child-owned abandonment tombstones. A child writes a
	// tombstone only when its Run state has not been installed, so a delayed StartRun can never
	// admit from a source snapshot that has already been unfrozen by authoritative settlement.
	divergeAbandonedStateKey = "diverge_abandoned_v1"
	// divergeAdmissionTTL bounds an unreleased reservation. Expired reserved records are pruned by
	// Begin/Commit/control operations; an expired committing record is never pruned by clock and is
	// only resolved through the authoritative child RunActor outcome check, so a lost release can
	// never wedge a source RunActor or let a delayed child admit after the source advanced.
	divergeAdmissionTTL = 10 * time.Minute

	divergeAdmissionPhaseReserved   = "reserved"
	divergeAdmissionPhaseCommitting = "committing"
)

type divergeAdmissionRecord struct {
	Token                  string    `json:"token"`
	NodeAddr               string    `json:"node_addr,omitempty"`
	TargetRunID            string    `json:"target_run_id,omitempty"`
	ChildRunID             string    `json:"child_run_id,omitempty"`
	Phase                  string    `json:"phase,omitempty"`
	ExpectedStatus         string    `json:"expected_status,omitempty"`
	ExpectedGeneration     uint64    `json:"expected_generation,omitempty"`
	ExpectedControlVersion uint64    `json:"expected_control_version,omitempty"`
	ExpectedRevision       uint64    `json:"expected_revision,omitempty"`
	CreatedAt              time.Time `json:"created_at,omitzero"`
	ExpiresAt              time.Time `json:"expires_at,omitzero"`
}

type persistedDivergeAdmissions struct {
	Reservations map[string]divergeAdmissionRecord `json:"reservations,omitempty"`
}

type persistedDivergeAbandoned struct {
	Tokens map[string]time.Time `json:"tokens,omitempty"`
}

func (a *RunActor) loadDivergeAdmissionsLocked(ctx context.Context) (persistedDivergeAdmissions, error) {
	out := persistedDivergeAdmissions{Reservations: make(map[string]divergeAdmissionRecord)}
	sm := a.GetStateManager()
	if sm == nil {
		return out, nil
	}
	ok, err := sm.Contains(ctx, divergeAdmissionStateKey)
	if err != nil {
		return out, fmt.Errorf("run: check diverge admissions: %w", err)
	}
	if !ok {
		return out, nil
	}
	if err := sm.Get(ctx, divergeAdmissionStateKey, &out); err != nil {
		return out, fmt.Errorf("run: load diverge admissions: %w", err)
	}
	if out.Reservations == nil {
		out.Reservations = make(map[string]divergeAdmissionRecord)
	}
	return out, nil
}

func (a *RunActor) saveDivergeAdmissionsLocked(ctx context.Context, records persistedDivergeAdmissions) error {
	sm := a.GetStateManager()
	if sm == nil {
		return nil
	}
	if len(records.Reservations) == 0 {
		if err := sm.Remove(ctx, divergeAdmissionStateKey); err != nil {
			return fmt.Errorf("run: remove diverge admissions: %w", err)
		}
		if err := sm.Save(ctx); err != nil {
			sm.Flush(ctx)
			a.divergeFenceLoaded.Store(false)
			return fmt.Errorf("run: save diverge admissions: %w", err)
		}
		a.divergeFenceLoaded.Store(true)
		a.divergeFenceActive.Store(false)
		return nil
	}
	if err := sm.Set(ctx, divergeAdmissionStateKey, records); err != nil {
		return fmt.Errorf("run: stage diverge admissions: %w", err)
	}
	if err := sm.Save(ctx); err != nil {
		sm.Flush(ctx)
		a.divergeFenceLoaded.Store(false)
		return fmt.Errorf("run: save diverge admissions: %w", err)
	}
	a.divergeFenceLoaded.Store(true)
	a.divergeFenceActive.Store(hasCommittingDivergeAdmission(records))
	return nil
}

func (a *RunActor) loadDivergeAbandonedLocked(ctx context.Context) (persistedDivergeAbandoned, error) {
	out := persistedDivergeAbandoned{Tokens: make(map[string]time.Time)}
	sm := a.GetStateManager()
	if sm == nil {
		return out, errors.New("run: state manager not initialized")
	}
	ok, err := sm.Contains(ctx, divergeAbandonedStateKey)
	if err != nil {
		return out, fmt.Errorf("run: check diverge abandoned tombstones: %w", err)
	}
	if !ok {
		return out, nil
	}
	if err := sm.Get(ctx, divergeAbandonedStateKey, &out); err != nil {
		return out, fmt.Errorf("run: load diverge abandoned tombstones: %w", err)
	}
	if out.Tokens == nil {
		out.Tokens = make(map[string]time.Time)
	}
	return out, nil
}

func (a *RunActor) saveDivergeAbandonedLocked(ctx context.Context, records persistedDivergeAbandoned) error {
	sm := a.GetStateManager()
	if sm == nil {
		return errors.New("run: state manager not initialized")
	}
	if err := sm.Set(ctx, divergeAbandonedStateKey, records); err != nil {
		return fmt.Errorf("run: stage diverge abandoned tombstones: %w", err)
	}
	if err := sm.Save(ctx); err != nil {
		sm.Flush(ctx)
		return fmt.Errorf("run: save diverge abandoned tombstones: %w", err)
	}
	return nil
}

func (a *RunActor) divergeAdmissionAbandonedLocked(ctx context.Context, token string) (bool, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return false, nil
	}
	records, err := a.loadDivergeAbandonedLocked(ctx)
	if err != nil {
		return false, err
	}
	_, ok := records.Tokens[token]
	return ok, nil
}

func divergeAdmissionToken(req *StartRunReq) string {
	if req == nil || req.DivergeAdmission == nil {
		return ""
	}
	return strings.TrimSpace(req.DivergeAdmission.Token)
}

func divergeAdmissionAbandonedResp(runID string) *StartRunResp {
	return &StartRunResp{
		Accepted:     false,
		RunID:        runID,
		Status:       RunStatusFailed,
		ErrorCode:    ErrCodeConflict,
		StableCode:   ErrCodeInvalidState,
		ErrorMessage: "diverge admission was abandoned by the child run",
		ErrorMeta:    &ErrorMeta{RunID: runID, Retryable: retryablePtr(false)},
	}
}

// rejectAbandonedDivergeAdmission returns a non-retryable conflict when a previous settlement
// durably abandoned this child token. It runs before the remote source Commit so a delayed retry
// cannot resurrect a token that the source has already settled and unfrozen.
func (a *RunActor) rejectAbandonedDivergeAdmission(ctx context.Context, runID string, req *StartRunReq) (*StartRunResp, error) {
	token := divergeAdmissionToken(req)
	if token == "" {
		return nil, nil
	}
	a.mu.Lock()
	abandoned, err := a.divergeAdmissionAbandonedLocked(ctx, token)
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if !abandoned {
		return nil, nil
	}
	return divergeAdmissionAbandonedResp(runID), nil
}

// SettleDivergeAdmission is the authoritative child-actor outcome check for an expired committing
// source fence. Serialized under the child turn lock a.mu with StartRun:
//   - if Run state is already installed, the child was admitted;
//   - otherwise it durably records an abandoned tombstone before answering abandoned, so any
//     delayed StartRun for the same token is guaranteed to fail closed.
func (a *RunActor) SettleDivergeAdmission(ctx context.Context, req *DivergeAdmissionSettleReq) (*DivergeAdmissionSettleResp, error) {
	token := ""
	if req != nil {
		token = strings.TrimSpace(req.Token)
	}
	if token == "" {
		return &DivergeAdmissionSettleResp{
			ErrorCode:    ErrCodeInvalidInput,
			ErrorMessage: "diverge admission token is required",
		}, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	if exists {
		runID := strings.TrimSpace(st.RunID)
		if runID == "" {
			runID = a.runIDFallback("")
		}
		return &DivergeAdmissionSettleResp{
			Settled: true,
			Outcome: DivergeAdmissionOutcomeAdmitted,
			RunID:   runID,
		}, nil
	}
	records, err := a.loadDivergeAbandonedLocked(ctx)
	if err != nil {
		return nil, err
	}
	if _, ok := records.Tokens[token]; !ok {
		records.Tokens[token] = a.opts.Clock()
		if err := a.saveDivergeAbandonedLocked(ctx, records); err != nil {
			return nil, err
		}
	}
	return &DivergeAdmissionSettleResp{
		Settled: true,
		Outcome: DivergeAdmissionOutcomeAbandoned,
		RunID:   a.runIDFallback(""),
	}, nil
}

// settleChildDivergeAdmission resolves the child RunActor for targetRunID through the configured
// override or the production Dapr RunActor client.
func (a *RunActor) settleChildDivergeAdmission(ctx context.Context, targetRunID, token string) (*DivergeAdmissionSettleResp, error) {
	if a.opts.DivergeAdmissionSettler != nil {
		return a.opts.DivergeAdmissionSettler(ctx, targetRunID, token)
	}
	if a.opts.ClientProvider == nil {
		return nil, errors.New("run: diverge admission settlement client is not configured")
	}
	client := a.opts.ClientProvider()
	if client == nil {
		return nil, errors.New("run: dapr client unavailable")
	}
	return NewRunClientStub(targetRunID, client).SettleDivergeAdmission(ctx, &DivergeAdmissionSettleReq{
		Token:       token,
		SourceRunID: a.runIDFallback(""),
	})
}

// settleExpiredCommittingDivergeAdmissions resolves expired committing fences through the
// authoritative child RunActor. Caller must NOT hold a.mu. A committing reservation is deleted
// only after the child answers admitted or abandoned; any transport error, nil client, missing
// target run id, or unknown outcome leaves the fence active (fail closed).
func (a *RunActor) settleExpiredCommittingDivergeAdmissions(ctx context.Context) {
	if a.divergeFenceLoaded.Load() && !a.divergeFenceActive.Load() {
		return
	}
	a.mu.Lock()
	records, err := a.loadDivergeAdmissionsLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return
	}
	now := a.opts.Clock()
	pruned := pruneDivergeAdmissions(&records, now)
	candidates := expiredCommittingDivergeAdmissions(records, now)
	if pruned {
		_ = a.saveDivergeAdmissionsLocked(ctx, records)
	} else {
		a.divergeFenceLoaded.Store(true)
		a.divergeFenceActive.Store(hasCommittingDivergeAdmission(records))
	}
	a.mu.Unlock()
	if len(candidates) == 0 {
		return
	}
	settled := make([]string, 0, len(candidates))
	for _, rec := range candidates {
		targetRunID := divergeAdmissionTargetRunID(rec)
		if targetRunID == "" {
			continue
		}
		settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), protocol.DefaultFastActorRPCTimeout)
		resp, settleErr := a.settleChildDivergeAdmission(settleCtx, targetRunID, rec.Token)
		cancel()
		if settleErr != nil || resp == nil || !resp.Settled {
			continue
		}
		switch strings.TrimSpace(resp.Outcome) {
		case DivergeAdmissionOutcomeAdmitted, DivergeAdmissionOutcomeAbandoned:
			settled = append(settled, rec.Token)
		}
	}
	if len(settled) == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	records, err = a.loadDivergeAdmissionsLocked(ctx)
	if err != nil {
		return
	}
	removed := false
	for _, token := range settled {
		rec, ok := records.Reservations[token]
		if !ok || rec.Phase != divergeAdmissionPhaseCommitting {
			continue
		}
		delete(records.Reservations, token)
		removed = true
	}
	if removed {
		_ = a.saveDivergeAdmissionsLocked(ctx, records)
	}
}

// divergeSourceDeletingResp returns a non-retryable INVALID_STATE response when the source Run is
// already deleting or deleted, because a run being torn down cannot admit a diverged child.
func divergeSourceDeletingResp(st persistedRunState, addr string, check *ControlPreconditionResp) *DivergeAdmissionResp {
	if st.Status != RunStatusDeleting && st.Status != RunStatusDeleted {
		return nil
	}
	resp := &DivergeAdmissionResp{
		Accepted:     false,
		RunID:        st.RunID,
		NodeAddr:     addr,
		RunStatus:    st.Status,
		Revision:     st.Revision,
		ErrorCode:    ErrCodeConflict,
		StableCode:   ErrCodeInvalidState,
		ErrorMessage: fmt.Sprintf("cannot diverge run in state %s", st.Status),
		ErrorMeta: &ErrorMeta{
			RunID:        st.RunID,
			ActualStatus: string(st.Status),
			Retryable:    retryablePtr(false),
		},
	}
	if check != nil {
		resp.Status = check.Status
		resp.Generation = check.Generation
		resp.ControlVersion = check.ControlVersion
	}
	return resp
}

// hasCommittingDivergeAdmission reports whether any reservation is in the committing phase, which
// freezes every source state write until the child admission decision settles authoritatively.
func hasCommittingDivergeAdmission(records persistedDivergeAdmissions) bool {
	for _, rec := range records.Reservations {
		if rec.Phase == divergeAdmissionPhaseCommitting {
			return true
		}
	}
	return false
}

func divergeAdmissionExpired(rec divergeAdmissionRecord, now time.Time) bool {
	return !rec.ExpiresAt.IsZero() && !now.Before(rec.ExpiresAt)
}

func divergeAdmissionTargetRunID(rec divergeAdmissionRecord) string {
	if target := strings.TrimSpace(rec.TargetRunID); target != "" {
		return target
	}
	return strings.TrimSpace(rec.ChildRunID)
}

// expiredCommittingDivergeAdmissions returns the committing reservations whose lease has elapsed.
// Expiry only makes a committing reservation eligible for authoritative child settlement; it is
// never a license to prune it based on wall-clock time alone.
func expiredCommittingDivergeAdmissions(records persistedDivergeAdmissions, now time.Time) []divergeAdmissionRecord {
	out := make([]divergeAdmissionRecord, 0)
	for _, rec := range records.Reservations {
		if rec.Phase == divergeAdmissionPhaseCommitting && divergeAdmissionExpired(rec, now) {
			out = append(out, rec)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Token < out[j].Token })
	return out
}

func pruneDivergeAdmissions(records *persistedDivergeAdmissions, now time.Time) bool {
	if records == nil || len(records.Reservations) == 0 {
		return false
	}
	changed := false
	for token, rec := range records.Reservations {
		// Only uncommitted reservations are safe to expire purely by clock. A committing record
		// must be settled by the authoritative child RunActor so a delayed child can never admit
		// after the source has already unfrozen and advanced.
		if rec.Phase == divergeAdmissionPhaseReserved && divergeAdmissionExpired(rec, now) {
			delete(records.Reservations, token)
			changed = true
		}
	}
	return changed
}

// divergeAdmissionFenceActiveLocked reports whether a committed diverge admission fence currently
// freezes this source RunActor. Caller holds a.mu.
func (a *RunActor) divergeAdmissionFenceActiveLocked(ctx context.Context) (bool, error) {
	if a.divergeFenceLoaded.Load() {
		return a.divergeFenceActive.Load(), nil
	}
	records, err := a.loadDivergeAdmissionsLocked(ctx)
	if err != nil {
		return false, err
	}
	changed := pruneDivergeAdmissions(&records, a.opts.Clock())
	active := hasCommittingDivergeAdmission(records)
	if changed {
		if saveErr := a.saveDivergeAdmissionsLocked(ctx, records); saveErr != nil && !active {
			return false, saveErr
		}
	} else {
		a.divergeFenceLoaded.Store(true)
		a.divergeFenceActive.Store(active)
	}
	return active, nil
}

// divergeAdmissionFenceMetaLocked returns retryable conflict metadata when a committed diverge
// admission fence blocks a source control operation. A nil meta means no fence is active.
func (a *RunActor) divergeAdmissionFenceMetaLocked(ctx context.Context, st persistedRunState) (*ErrorMeta, error) {
	active, err := a.divergeAdmissionFenceActiveLocked(ctx)
	if err != nil || !active {
		return nil, err
	}
	return &ErrorMeta{
		RunID:        st.RunID,
		ActualStatus: string(st.Status),
		Retryable:    retryablePtr(true),
	}, nil
}

const divergeAdmissionFenceMessage = "a diverged child admission is in progress; retry the control operation"

// reconcileDivergeFenceConflict acquires a.mu and reports a retryable conflict when a committing
// diverge admission fence freezes this RunActor. In-flight reconcile passes call it before
// publishing promotions or dispatching side effects so the source cannot move after Commit.
// A nil response with nil error means no committing fence is active.
func (a *RunActor) reconcileDivergeFenceConflict(ctx context.Context, st persistedRunState) (*ReconcileResp, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	active, err := a.divergeAdmissionFenceActiveLocked(ctx)
	if err != nil || !active {
		return nil, err
	}
	return &ReconcileResp{
		RunID:        st.RunID,
		Status:       st.Status,
		ErrorCode:    ErrCodeConflict,
		ErrorMessage: divergeAdmissionFenceMessage,
	}, nil
}

func divergeAdmissionFenceError(meta *ErrorMeta) *CodedError {
	value := ErrorMeta{}
	if meta != nil {
		value = *meta
	}
	return NewRunCodedError(
		ErrCodeInvalidState,
		ErrCodeConflict,
		true,
		value,
		fmt.Errorf("%w: %s", ErrRunConflict, divergeAdmissionFenceMessage),
	)
}

// checkControlPreconditionsLocked evaluates optional optimistic preconditions against the
// authoritative state supplied by the caller. Caller holds a.mu.
func checkControlPreconditionsLocked(st persistedRunState, addr string, req *ControlPreconditionReq) *ControlPreconditionResp {
	if req == nil {
		req = &ControlPreconditionReq{}
	}
	resp := &ControlPreconditionResp{
		RunID:     st.RunID,
		NodeAddr:  addr,
		RunStatus: st.Status,
		Revision:  st.Revision,
	}
	if addr != "" {
		rec, ok := st.Nodes[addr]
		if !ok {
			resp.ErrorCode = ErrCodeNotFound
			resp.ErrorMessage = fmt.Sprintf("node %q not found", addr)
			return resp
		}
		resp.Status = rec.Status
		resp.Generation = nibNodeGeneration(rec)
		resp.ControlVersion = rec.ControlVersion
		if badResp := controlPreconditionNodeResp(addr, rec, st, req, resp); badResp != nil {
			return badResp
		}
		resp.Accepted = true
		return resp
	}
	if req.ExpectedRevision != 0 && req.ExpectedRevision != st.Revision {
		expected, actual := req.ExpectedRevision, st.Revision
		resp.ErrorCode = ErrCodeConflict
		resp.StableCode = ErrCodeStaleGeneration
		resp.ErrorMessage = fmt.Sprintf("stale run revision: expected %d, actual %d", expected, actual)
		resp.ErrorMeta = &ErrorMeta{
			RunID:            st.RunID,
			ExpectedRevision: &expected,
			ActualRevision:   &actual,
			ActualStatus:     string(st.Status),
			Retryable:        retryablePtr(false),
		}
		return resp
	}
	expectedStatus := normalizeExpectedStatus(req.ExpectedStatus)
	if expectedStatus != "" && !strings.EqualFold(expectedStatus, string(st.Status)) {
		resp.ErrorCode = ErrCodeConflict
		resp.StableCode = ErrCodeInvalidState
		resp.ErrorMessage = fmt.Sprintf("unexpected run status: expected %s, actual %s", expectedStatus, st.Status)
		resp.ErrorMeta = &ErrorMeta{
			RunID:          st.RunID,
			ExpectedStatus: expectedStatus,
			ActualStatus:   string(st.Status),
			Retryable:      retryablePtr(false),
		}
		return resp
	}
	resp.Accepted = true
	return resp
}

// BeginDivergeAdmission validates optional source preconditions atomically under the RunActor
// lock and persists an admission reservation. The reservation itself does not block unrelated
// control operations yet; CommitDivergeAdmission re-validates and freezes the source immediately
// before the diverged child is admitted.
func (a *RunActor) BeginDivergeAdmission(ctx context.Context, req *DivergeAdmissionReq) (*DivergeAdmissionResp, error) {
	if req == nil {
		req = &DivergeAdmissionReq{}
	}
	// An expired committing fence is only resolved by the authoritative child RunActor. Attempt
	// settlement outside a.mu so a later Begin can never prune a committing record by wall clock.
	a.settleExpiredCommittingDivergeAdmissions(ctx)
	addr := strings.TrimSpace(req.NodeAddr)
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	if !exists {
		return &DivergeAdmissionResp{
			Accepted:     false,
			NodeAddr:     addr,
			ErrorCode:    ErrCodeNotFound,
			ErrorMessage: "run not found",
		}, nil
	}
	check := checkControlPreconditionsLocked(st, addr, &ControlPreconditionReq{
		NodeAddr:               addr,
		ExpectedStatus:         req.ExpectedStatus,
		ExpectedGeneration:     req.ExpectedGeneration,
		ExpectedControlVersion: req.ExpectedControlVersion,
		ExpectedRevision:       req.ExpectedRevision,
	})
	resp := &DivergeAdmissionResp{
		Accepted:       check.Accepted,
		RunID:          st.RunID,
		NodeAddr:       addr,
		RunStatus:      st.Status,
		Status:         check.Status,
		Revision:       st.Revision,
		Generation:     check.Generation,
		ControlVersion: check.ControlVersion,
		ErrorCode:      check.ErrorCode,
		StableCode:     check.StableCode,
		ErrorMessage:   check.ErrorMessage,
		ErrorMeta:      check.ErrorMeta,
	}
	if !check.Accepted {
		return resp, nil
	}
	if unavailable := divergeSourceDeletingResp(st, addr, check); unavailable != nil {
		return unavailable, nil
	}
	records, err := a.loadDivergeAdmissionsLocked(ctx)
	if err != nil {
		return nil, err
	}
	now := a.opts.Clock()
	pruned := pruneDivergeAdmissions(&records, now)
	childRunID := strings.TrimSpace(req.ChildRunID)
	for token, rec := range records.Reservations {
		if childRunID == "" || divergeAdmissionTargetRunID(rec) != childRunID {
			continue
		}
		if rec.Phase == divergeAdmissionPhaseCommitting {
			if pruned {
				if saveErr := a.saveDivergeAdmissionsLocked(ctx, records); saveErr != nil {
					return nil, saveErr
				}
			}
			return &DivergeAdmissionResp{
				Accepted:       false,
				RunID:          st.RunID,
				NodeAddr:       addr,
				RunStatus:      st.Status,
				Status:         check.Status,
				Revision:       st.Revision,
				Generation:     check.Generation,
				ControlVersion: check.ControlVersion,
				ErrorCode:      ErrCodeConflict,
				StableCode:     ErrCodeInvalidState,
				ErrorMessage:   "diverge admission for this child is already committing",
				ErrorMeta:      &ErrorMeta{RunID: st.RunID, Retryable: retryablePtr(true)},
			}, nil
		}
		delete(records.Reservations, token)
	}
	token := uuid.NewString()
	records.Reservations[token] = divergeAdmissionRecord{
		Token:                  token,
		NodeAddr:               addr,
		TargetRunID:            childRunID,
		ChildRunID:             childRunID,
		Phase:                  divergeAdmissionPhaseReserved,
		ExpectedStatus:         normalizeExpectedStatus(req.ExpectedStatus),
		ExpectedGeneration:     req.ExpectedGeneration,
		ExpectedControlVersion: req.ExpectedControlVersion,
		ExpectedRevision:       req.ExpectedRevision,
		CreatedAt:              now,
		ExpiresAt:              now.Add(divergeAdmissionTTL),
	}
	if err := a.saveDivergeAdmissionsLocked(ctx, records); err != nil {
		return nil, err
	}
	resp.Token = token
	return resp, nil
}

// CommitDivergeAdmission re-validates the reserved preconditions under the RunActor lock and
// transitions the reservation into the committing phase. While committing, source control
// operations are rejected with a retryable conflict so the source cannot advance between this
// authoritative check and the child StartRun decision. ReleaseDivergeAdmission always unfreezes it.
func (a *RunActor) CommitDivergeAdmission(ctx context.Context, req *DivergeAdmissionReq) (*DivergeAdmissionResp, error) {
	if req == nil || strings.TrimSpace(req.Token) == "" {
		return &DivergeAdmissionResp{
			Accepted:     false,
			ErrorCode:    ErrCodeInvalidInput,
			ErrorMessage: "diverge admission token is required",
		}, nil
	}
	token := strings.TrimSpace(req.Token)
	childRunID := strings.TrimSpace(req.ChildRunID)
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	if !exists {
		return &DivergeAdmissionResp{
			Accepted:     false,
			ErrorCode:    ErrCodeNotFound,
			ErrorMessage: "run not found",
		}, nil
	}
	records, err := a.loadDivergeAdmissionsLocked(ctx)
	if err != nil {
		return nil, err
	}
	now := a.opts.Clock()
	changed := pruneDivergeAdmissions(&records, now)
	rec, ok := records.Reservations[token]
	recTarget := divergeAdmissionTargetRunID(rec)
	if !ok || (childRunID != "" && recTarget != "" && recTarget != childRunID) {
		if changed {
			if saveErr := a.saveDivergeAdmissionsLocked(ctx, records); saveErr != nil {
				return nil, saveErr
			}
		}
		return &DivergeAdmissionResp{
			Accepted:     false,
			RunID:        st.RunID,
			NodeAddr:     strings.TrimSpace(req.NodeAddr),
			ErrorCode:    ErrCodeConflict,
			StableCode:   ErrCodeInvalidState,
			ErrorMessage: "diverge admission reservation is missing or expired",
			ErrorMeta:    &ErrorMeta{RunID: st.RunID, Retryable: retryablePtr(true)},
		}, nil
	}
	check := checkControlPreconditionsLocked(st, rec.NodeAddr, &ControlPreconditionReq{
		NodeAddr:               rec.NodeAddr,
		ExpectedStatus:         rec.ExpectedStatus,
		ExpectedGeneration:     rec.ExpectedGeneration,
		ExpectedControlVersion: rec.ExpectedControlVersion,
		ExpectedRevision:       rec.ExpectedRevision,
	})
	if !check.Accepted {
		delete(records.Reservations, token)
		if saveErr := a.saveDivergeAdmissionsLocked(ctx, records); saveErr != nil {
			return nil, saveErr
		}
		return &DivergeAdmissionResp{
			Accepted:       false,
			RunID:          st.RunID,
			NodeAddr:       rec.NodeAddr,
			RunStatus:      st.Status,
			Status:         check.Status,
			Revision:       st.Revision,
			Generation:     check.Generation,
			ControlVersion: check.ControlVersion,
			ErrorCode:      check.ErrorCode,
			StableCode:     check.StableCode,
			ErrorMessage:   check.ErrorMessage,
			ErrorMeta:      check.ErrorMeta,
		}, nil
	}
	if unavailable := divergeSourceDeletingResp(st, rec.NodeAddr, check); unavailable != nil {
		delete(records.Reservations, token)
		if saveErr := a.saveDivergeAdmissionsLocked(ctx, records); saveErr != nil {
			return nil, saveErr
		}
		return unavailable, nil
	}
	rec.Phase = divergeAdmissionPhaseCommitting
	rec.ExpiresAt = now.Add(divergeAdmissionTTL)
	if childRunID != "" {
		rec.ChildRunID = childRunID
		rec.TargetRunID = childRunID
	} else if strings.TrimSpace(rec.TargetRunID) == "" {
		rec.TargetRunID = strings.TrimSpace(rec.ChildRunID)
	}
	records.Reservations[token] = rec
	if err := a.saveDivergeAdmissionsLocked(ctx, records); err != nil {
		return nil, err
	}
	return &DivergeAdmissionResp{
		Accepted:       true,
		Token:          token,
		RunID:          st.RunID,
		NodeAddr:       rec.NodeAddr,
		RunStatus:      st.Status,
		Status:         check.Status,
		Revision:       st.Revision,
		Generation:     check.Generation,
		ControlVersion: check.ControlVersion,
	}, nil
}

// ReleaseDivergeAdmission removes the reservation and unfreezes the source RunActor. Release is
// idempotent so every success, rejection, timeout, and ambiguous StartRun outcome can defer it.
func (a *RunActor) ReleaseDivergeAdmission(ctx context.Context, req *DivergeAdmissionReq) (*DivergeAdmissionResp, error) {
	if req == nil || strings.TrimSpace(req.Token) == "" {
		return &DivergeAdmissionResp{Accepted: true}, nil
	}
	token := strings.TrimSpace(req.Token)
	childRunID := strings.TrimSpace(req.ChildRunID)
	a.mu.Lock()
	defer a.mu.Unlock()
	records, err := a.loadDivergeAdmissionsLocked(ctx)
	if err != nil {
		return nil, err
	}
	rec, ok := records.Reservations[token]
	if !ok {
		return &DivergeAdmissionResp{Accepted: true, Token: token, RunID: a.ID()}, nil
	}
	recTarget := divergeAdmissionTargetRunID(rec)
	if childRunID != "" && recTarget != "" && recTarget != childRunID {
		return &DivergeAdmissionResp{
			Accepted:     false,
			Token:        token,
			RunID:        a.ID(),
			ErrorCode:    ErrCodeConflict,
			StableCode:   ErrCodeInvalidState,
			ErrorMessage: "diverge admission reservation belongs to a different child run",
			ErrorMeta:    &ErrorMeta{RunID: a.ID(), Retryable: retryablePtr(false)},
		}, nil
	}
	delete(records.Reservations, token)
	if err := a.saveDivergeAdmissionsLocked(ctx, records); err != nil {
		return nil, err
	}
	return &DivergeAdmissionResp{Accepted: true, Token: token, RunID: a.ID()}, nil
}

// commitStartDivergeAdmission performs the admission-time fence commit inside StartRun, before
// any child state is committed. A stale precondition or unavailable fence produces a definitive
// StartRun rejection so the server cleans staged child state and never starts the child.
func (a *RunActor) commitStartDivergeAdmission(ctx context.Context, req *StartRunReq, runID string) (*StartRunResp, error) {
	if req == nil || req.DivergeAdmission == nil || strings.TrimSpace(req.DivergeAdmission.Token) == "" {
		return nil, nil
	}
	commitReq := req.DivergeAdmission
	if strings.TrimSpace(commitReq.SourceRunID) == "" {
		return &StartRunResp{
			Accepted:     false,
			RunID:        runID,
			Status:       RunStatusFailed,
			ErrorCode:    ErrCodeConflict,
			StableCode:   ErrCodeInvalidState,
			ErrorMessage: "diverge admission fence is missing the source run id",
			ErrorMeta:    &ErrorMeta{RunID: runID, Retryable: retryablePtr(false)},
		}, nil
	}
	var resp *DivergeAdmissionResp
	var err error
	if a.opts.DivergeAdmissionCommitter != nil {
		resp, err = a.opts.DivergeAdmissionCommitter(ctx, commitReq)
	} else if a.opts.ClientProvider != nil {
		if c := a.opts.ClientProvider(); c != nil {
			resp, err = NewRunClientStub(commitReq.SourceRunID, c).CommitDivergeAdmission(ctx, &DivergeAdmissionReq{
				Token:      commitReq.Token,
				ChildRunID: commitReq.ChildRunID,
			})
		} else {
			err = errors.New("run: dapr client unavailable")
		}
	} else {
		err = errors.New("run: diverge admission fence client is not configured")
	}
	if resp == nil {
		if err != nil {
			return &StartRunResp{
				Accepted:     false,
				RunID:        runID,
				Status:       RunStatusFailed,
				ErrorCode:    ErrCodeConflict,
				StableCode:   ErrCodeInvalidState,
				ErrorMessage: fmt.Sprintf("source diverge admission fence unavailable: %v", err),
				ErrorMeta:    &ErrorMeta{RunID: runID, Retryable: retryablePtr(true)},
			}, nil
		}
		return &StartRunResp{
			Accepted:     false,
			RunID:        runID,
			Status:       RunStatusFailed,
			ErrorCode:    ErrCodeConflict,
			StableCode:   ErrCodeInvalidState,
			ErrorMessage: "source diverge admission fence returned no decision",
			ErrorMeta:    &ErrorMeta{RunID: runID, Retryable: retryablePtr(true)},
		}, nil
	}
	if resp.Accepted {
		return nil, nil
	}
	code := resp.ErrorCode
	if strings.TrimSpace(code) == "" {
		code = ErrCodeConflict
	}
	stable := resp.StableCode
	if strings.TrimSpace(stable) == "" {
		stable = ErrCodeInvalidState
	}
	msg := resp.ErrorMessage
	if strings.TrimSpace(msg) == "" {
		msg = "diverge source precondition conflict"
	}
	return &StartRunResp{
		Accepted:     false,
		RunID:        runID,
		Status:       RunStatusFailed,
		ErrorCode:    code,
		StableCode:   stable,
		ErrorMessage: msg,
		ErrorMeta:    resp.ErrorMeta,
	}, nil
}

// releaseStartDivergeAdmission settles the source diverge admission reservation owned by this
// child StartRun. Release is idempotent, so every success, rejection, timeout, and ambiguous
// outcome can call it safely.
func (a *RunActor) releaseStartDivergeAdmission(ctx context.Context, commit *DivergeAdmissionCommit) {
	if commit == nil || strings.TrimSpace(commit.Token) == "" {
		return
	}
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), protocol.DefaultFastActorRPCTimeout)
	defer cancel()
	if a.opts.DivergeAdmissionReleaser != nil {
		_, _ = a.opts.DivergeAdmissionReleaser(releaseCtx, commit)
		return
	}
	if a.opts.ClientProvider == nil {
		return
	}
	client := a.opts.ClientProvider()
	if client == nil {
		return
	}
	_, _ = NewRunClientStub(commit.SourceRunID, client).ReleaseDivergeAdmission(releaseCtx, &DivergeAdmissionReq{
		Token:      commit.Token,
		ChildRunID: commit.ChildRunID,
	})
}

// divergeAdmissionEventFenceResp returns a retryable conflict response when a committing diverge
// admission fence freezes this source RunActor, so a node event callback cannot advance the source
// revision/status/generation before the child's durable admission decision. Caller holds a.mu.
func (a *RunActor) divergeAdmissionEventFenceResp(ctx context.Context, st persistedRunState) (*OnNodeEventResp, error) {
	active, err := a.divergeAdmissionFenceActiveLocked(ctx)
	if err != nil || !active {
		return nil, err
	}
	return &OnNodeEventResp{
		Accepted:     false,
		RunStatus:    st.Status,
		ErrorCode:    ErrCodeConflict,
		ErrorMessage: divergeAdmissionFenceMessage,
	}, nil
}

// trapPollFenceResp returns a retryable conflict when a committing diverge admission fence freezes
// this source RunActor so a trap poll reply cannot advance the source before child admission.
func (a *RunActor) trapPollFenceResp(ctx context.Context) (*TrapPollResultResp, error) {
	a.mu.Lock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if !exists {
		a.mu.Unlock()
		return nil, nil
	}
	active, fenceErr := a.divergeAdmissionFenceActiveLocked(ctx)
	if fenceErr != nil {
		a.mu.Unlock()
		return nil, fenceErr
	}
	if !active {
		a.mu.Unlock()
		return nil, nil
	}
	status := st.Status
	a.mu.Unlock()
	return &TrapPollResultResp{
		Accepted:     false,
		RunStatus:    status,
		ErrorCode:    ErrCodeConflict,
		ErrorMessage: divergeAdmissionFenceMessage,
	}, nil
}
