package run

import (
	"context"
	"errors"
	"fmt"
	"github.com/lonegunmanb/sofa/internal/git"
	"strings"

	"github.com/dapr/go-sdk/actor"
)

// ErrStalePublicationCandidate reports a publication request whose modeled
// predecessor no longer matches the candidate the orchestrator holds.
var ErrStalePublicationCandidate = errors.New("publication: stale candidate")

// PublicationCandidate is one node version handed to the publication boundary.
// It contains credential *key names* only, never resolved secret material.
type PublicationCandidate struct {
	RunID        string
	Node         string
	RepoURL      string
	WorkBranch   string
	CandidateSHA string
	BaseSHA      string
	Epoch        uint64
	Auth         git.AuthConfig
}

// PublicationResult reports the outcome of one publication attempt.
type PublicationResult struct {
	Confirmed          bool
	ConfirmedSHA       string
	MergeReleased      bool
	DownstreamReleased bool
	Stale              bool
}

// PublicationController is the narrow production boundary RunActor uses to
// drive one node's generated Publication state machine.
type PublicationController interface {
	Ensure(ctx context.Context, cand PublicationCandidate) (PublicationResult, error)
}

// PublicationControllerFactory constructs a controller bound to one scoped
// state-manager prefix. RunActor supplies its own state manager so publication
// state survives an actor restart with the Run.
type PublicationControllerFactory func(sm actor.StateManagerContext, scope string) (PublicationController, error)

// publicationPendingRecord is the durable request used to retry a publication
// after a crash or an unreadable remote. It contains credential *key names*
// only, never resolved secret material.
type publicationPendingRecord struct {
	RepoURL      string  `json:"repo_url"`
	WorkBranch   string  `json:"work_branch"`
	CandidateSHA string  `json:"candidate_sha"`
	BaseSHA      string  `json:"base_sha,omitempty"`
	Epoch        uint64  `json:"epoch"`
	TokenRef     *string `json:"token_ref,omitempty"`
	SSHKeyRef    *string `json:"ssh_key_ref,omitempty"`
}

// PublicationNotification is the durable release callback payload. CommitSHA is
// the exact version the Publication state machine confirmed.
type PublicationNotification struct {
	RunID      string `json:"run_id"`
	NodeAddr   string `json:"node_addr"`
	Version    string `json:"version,omitempty"`
	CommitSHA  string `json:"commit_sha,omitempty"`
	WorkBranch string `json:"work_branch,omitempty"`
}

// PublicationReleaseResp reports whether a release callback changed state.
type PublicationReleaseResp struct {
	Accepted     bool      `json:"accepted"`
	Duplicate    bool      `json:"duplicate"`
	RunStatus    RunStatus `json:"run_status"`
	ErrorCode    string    `json:"error_code,omitempty"`
	ErrorMessage string    `json:"error_message,omitempty"`
}

func (a *RunActor) publicationEnabled() bool {
	return a != nil && a.opts.PublicationFactory != nil
}

func publicationEligibleRecord(rec *nodeStateRecord) bool {
	if rec == nil || strings.TrimSpace(rec.CommitSHA) == "" || strings.TrimSpace(rec.WorkBranch) == "" {
		return false
	}
	switch rec.Kind {
	case "worker", "dynamic_worker", "serialized_worker":
		return true
	}
	return false
}

// publicationReleasedForDownstream reports whether a successful worker-like
// record may satisfy a downstream dependency. A pending or unconfirmed
// publication keeps the record closed even though its NodeActor reported
// SUCCEEDED.
func publicationReleasedForDownstream(st *persistedRunState, rec *nodeStateRecord) bool {
	if st == nil || !st.PublicationRequired || !publicationEligibleRecord(rec) {
		return true
	}
	if rec.AfterChainUnverified || rec.AfterChainCandidatePending {
		return false
	}
	if rec.PublicationPending == nil && rec.PublicationConfirmedSHA == "" {
		return true
	}
	return rec.PublicationDownstreamReleased &&
		rec.PublicationConfirmedSHA != "" &&
		rec.PublicationConfirmedSHA == rec.CommitSHA
}

// publicationReleasedForMerge reports whether a successful worker-like record
// may become a Merge candidate.
func publicationReleasedForMerge(st *persistedRunState, rec *nodeStateRecord) bool {
	if st == nil || !st.PublicationRequired || !publicationEligibleRecord(rec) {
		return true
	}
	if !afterChainMergeCandidateReady(rec) {
		return false
	}
	if rec.AfterChainCandidateConfirmed && strings.TrimSpace(rec.AfterChainCandidateSHA) != "" {
		return rec.PublicationDownstreamReleased && rec.PublicationMergeReleased &&
			rec.PublicationConfirmedSHA == rec.AfterChainCandidateSHA
	}
	return publicationReleasedForDownstream(st, rec) && rec.PublicationMergeReleased
}

func (a *RunActor) armPublicationForSuccess(st *persistedRunState, rec *nodeStateRecord) bool {
	if !a.publicationEnabled() || !publicationEligibleRecord(rec) {
		return false
	}
	if rec.AfterChainCandidatePending || rec.AfterChainUnverified {
		return false
	}
	if rec.PublicationPending != nil && rec.PublicationPending.CandidateSHA == rec.CommitSHA {
		return false
	}
	if rec.PublicationConfirmedSHA == rec.CommitSHA &&
		rec.PublicationMergeReleased && rec.PublicationDownstreamReleased {
		return false
	}
	tokenRef, sshKeyRef := findSourceCredentialRefs(st, rec.RepoURL)
	rec.PublicationPending = &publicationPendingRecord{
		RepoURL:      rec.RepoURL,
		WorkBranch:   rec.WorkBranch,
		CandidateSHA: rec.CommitSHA,
		BaseSHA:      rec.BaseSHA,
		Epoch:        rec.CurrentEpoch,
		TokenRef:     tokenRef,
		SSHKeyRef:    sshKeyRef,
	}
	if rec.PublicationConfirmedSHA != rec.CommitSHA {
		rec.PublicationConfirmedSHA = ""
		rec.PublicationMergeReleased = false
		rec.PublicationDownstreamReleased = false
	}
	return true
}

// advancePendingPublications drives every durable pending publication outside
// the actor lock. Each eligible candidate is attempted at most once per pass in
// deterministic round-robin order so a soft unconfirmed remote never starves
// healthy siblings, while still being retried on subsequent reconcile passes.
func (a *RunActor) advancePendingPublications(ctx context.Context) {
	if !a.publicationEnabled() {
		return
	}
	attempted := make(map[string]struct{})
	for attempt := 0; attempt < 16; attempt++ {
		st, addr, pending, sm, ok := a.nextPendingPublicationLocked(ctx, attempted)
		if !ok {
			return
		}
		attempted[addr] = struct{}{}

		ctrl, ferr := a.opts.PublicationFactory(sm, "publication:"+addr)
		var res PublicationResult
		if ferr == nil {
			res, ferr = ctrl.Ensure(ctx, PublicationCandidate{
				RunID:        st.RunID,
				Node:         addr,
				RepoURL:      pending.RepoURL,
				WorkBranch:   pending.WorkBranch,
				CandidateSHA: pending.CandidateSHA,
				BaseSHA:      pending.BaseSHA,
				Epoch:        pending.Epoch,
				Auth:         git.AuthConfig{TokenRef: pending.TokenRef, SSHKeyRef: pending.SSHKeyRef},
			})
		}

		if !a.recordPublicationAttemptLocked(ctx, addr, pending, res, ferr) {
			return
		}
	}
}

// nextPendingPublicationLocked picks the next durable pending publication not yet
// attempted in this pass and the state manager the controller must be bound to.
// It takes and releases a.mu itself.
func (a *RunActor) nextPendingPublicationLocked(ctx context.Context, attempted map[string]struct{}) (persistedRunState, string, *publicationPendingRecord, actor.StateManagerContext, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		return persistedRunState{}, "", nil, nil, false
	}
	addr, pending := nextPendingPublication(&st, attempted, a.pubCursor)
	sm := a.GetStateManager()
	if pending == nil || sm == nil {
		return persistedRunState{}, "", nil, nil, false
	}
	a.pubCursor = addr
	return st, addr, pending, sm, true
}

// recordPublicationAttemptLocked folds one attempt outcome into the durable state and reports
// whether the caller may continue with another pending publication.
func (a *RunActor) recordPublicationAttemptLocked(ctx context.Context, addr string, pending *publicationPendingRecord, res PublicationResult, ferr error) bool {
	a.mu.Lock()
	cur, ok, loadErr := a.loadStateLocked(ctx)
	if loadErr != nil || !ok {
		a.mu.Unlock()
		return false
	}
	rec := cur.Nodes[addr]
	changed := false
	if rec != nil && rec.PublicationPending != nil &&
		rec.PublicationPending.CandidateSHA == pending.CandidateSHA {
		switch {
		case ferr != nil && errors.Is(ferr, ErrStalePublicationCandidate):
			if rec.CommitSHA != pending.CandidateSHA {
				rec.PublicationPending = nil
				changed = true
			}
		case ferr != nil:
			rec.Status = StatusFailed
			rec.ErrorMessage = fmt.Sprintf("publication: %v", ferr)
			cur.Status = RunStatusFailed
			cur.ErrorMessage = fmt.Sprintf("node %s publication: %v", addr, ferr)
			changed = true
		case res.Confirmed && res.ConfirmedSHA == pending.CandidateSHA:
			rec.PublicationConfirmedSHA = res.ConfirmedSHA
			rec.PublicationMergeReleased = rec.PublicationMergeReleased || res.MergeReleased
			rec.PublicationDownstreamReleased = rec.PublicationDownstreamReleased || res.DownstreamReleased
			if rec.PublicationMergeReleased && rec.PublicationDownstreamReleased {
				rec.PublicationPending = nil
			}
			changed = true
		}
	}
	if changed {
		if saveErr := a.saveStateLocked(ctx, cur); saveErr != nil {
			a.mu.Unlock()
			return false
		}
	}
	a.mu.Unlock()
	return ferr == nil
}

func nextPendingPublication(st *persistedRunState, attempted map[string]struct{}, cursor string) (string, *publicationPendingRecord) {
	if st == nil {
		return "", nil
	}
	keys := sortedMapKeys(st.Nodes)
	eligible := func(addr string) (*publicationPendingRecord, bool) {
		if _, tried := attempted[addr]; tried {
			return nil, false
		}
		rec := st.Nodes[addr]
		if rec != nil && rec.PublicationPending != nil && !rec.AfterChainUnverified && workPromotionPublished(st, rec) {
			return rec.PublicationPending, true
		}
		return nil, false
	}
	for _, addr := range keys {
		if cursor != "" && addr <= cursor {
			continue
		}
		if pending, ok := eligible(addr); ok {
			return addr, pending
		}
	}
	for _, addr := range keys {
		if cursor != "" && addr > cursor {
			break
		}
		if pending, ok := eligible(addr); ok {
			return addr, pending
		}
	}
	return "", nil
}

// OnPublicationConfirmed records the Merge-release half of one confirmed
// publication. A duplicate callback is a durable no-op.
func (a *RunActor) OnPublicationConfirmed(ctx context.Context, req *PublicationNotification) (*PublicationReleaseResp, error) {
	if req == nil {
		return &PublicationReleaseResp{Accepted: false, ErrorCode: ErrCodeInvalidInput, ErrorMessage: "notification is nil"}, nil
	}
	a.settleExpiredCommittingDivergeAdmissions(ctx)
	a.mu.Lock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if !exists {
		a.mu.Unlock()
		return &PublicationReleaseResp{Accepted: false, ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found"}, nil
	}
	if active, fenceErr := a.divergeAdmissionFenceActiveLocked(ctx); fenceErr != nil {
		a.mu.Unlock()
		return nil, fenceErr
	} else if active {
		status := st.Status
		a.mu.Unlock()
		return &PublicationReleaseResp{
			Accepted:     false,
			RunStatus:    status,
			ErrorCode:    ErrCodeConflict,
			ErrorMessage: divergeAdmissionFenceMessage,
		}, nil
	}
	rec := st.Nodes[req.NodeAddr]
	if rec == nil {
		a.mu.Unlock()
		return &PublicationReleaseResp{Accepted: false, RunStatus: st.Status, ErrorCode: ErrCodeNotFound, ErrorMessage: "node not found"}, nil
	}
	sha := a.confirmedPublicationSHA(req, rec)
	if sha == "" || (rec.CommitSHA != "" && rec.CommitSHA != sha) {
		status := st.Status
		a.mu.Unlock()
		return &PublicationReleaseResp{Accepted: false, RunStatus: status, ErrorCode: ErrCodeConflict, ErrorMessage: "publication callback does not match the node commit"}, nil
	}
	if rec.PublicationMergeReleased {
		status := st.Status
		a.mu.Unlock()
		return &PublicationReleaseResp{Accepted: true, Duplicate: true, RunStatus: status}, nil
	}
	rec.PublicationMergeReleased = true
	rec.PublicationConfirmedSHA = sha
	if err := a.saveStateLocked(ctx, st); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	status := st.Status
	a.mu.Unlock()
	a.requestPublicationReconcile(ctx, "publication_confirmed")
	return &PublicationReleaseResp{Accepted: true, RunStatus: status}, nil
}

// OnPublicationReleased records the downstream-release half of one confirmed
// publication. A duplicate callback is a durable no-op.
func (a *RunActor) OnPublicationReleased(ctx context.Context, req *PublicationNotification) (*PublicationReleaseResp, error) {
	if req == nil {
		return &PublicationReleaseResp{Accepted: false, ErrorCode: ErrCodeInvalidInput, ErrorMessage: "notification is nil"}, nil
	}
	a.settleExpiredCommittingDivergeAdmissions(ctx)
	a.mu.Lock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if !exists {
		a.mu.Unlock()
		return &PublicationReleaseResp{Accepted: false, ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found"}, nil
	}
	if active, fenceErr := a.divergeAdmissionFenceActiveLocked(ctx); fenceErr != nil {
		a.mu.Unlock()
		return nil, fenceErr
	} else if active {
		status := st.Status
		a.mu.Unlock()
		return &PublicationReleaseResp{
			Accepted:     false,
			RunStatus:    status,
			ErrorCode:    ErrCodeConflict,
			ErrorMessage: divergeAdmissionFenceMessage,
		}, nil
	}
	rec := st.Nodes[req.NodeAddr]
	if rec == nil {
		a.mu.Unlock()
		return &PublicationReleaseResp{Accepted: false, RunStatus: st.Status, ErrorCode: ErrCodeNotFound, ErrorMessage: "node not found"}, nil
	}
	sha := a.confirmedPublicationSHA(req, rec)
	if sha == "" || (rec.CommitSHA != "" && rec.CommitSHA != sha) {
		status := st.Status
		a.mu.Unlock()
		return &PublicationReleaseResp{Accepted: false, RunStatus: status, ErrorCode: ErrCodeConflict, ErrorMessage: "publication callback does not match the node commit"}, nil
	}
	if rec.PublicationDownstreamReleased {
		status := st.Status
		a.mu.Unlock()
		return &PublicationReleaseResp{Accepted: true, Duplicate: true, RunStatus: status}, nil
	}
	rec.PublicationDownstreamReleased = true
	rec.PublicationConfirmedSHA = sha
	if rec.PublicationMergeReleased {
		rec.PublicationPending = nil
	}
	if err := a.saveStateLocked(ctx, st); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	status := st.Status
	a.mu.Unlock()
	a.requestPublicationReconcile(ctx, "publication_released")
	return &PublicationReleaseResp{Accepted: true, RunStatus: status}, nil
}

func (a *RunActor) confirmedPublicationSHA(req *PublicationNotification, rec *nodeStateRecord) string {
	if req == nil || rec == nil {
		return ""
	}
	sha := strings.TrimSpace(req.CommitSHA)
	if sha == "" && rec.PublicationPending != nil {
		sha = rec.PublicationPending.CandidateSHA
	}
	if sha == "" {
		sha = rec.PublicationConfirmedSHA
	}
	return sha
}

func (a *RunActor) requestPublicationReconcile(ctx context.Context, reason string) {
	if a.isAsyncMode() {
		a.wakeReconcileAsync(ctx, reason)
		return
	}
	if a.reconciling {
		return
	}
	_, _ = a.Reconcile(ctx, &ReconcileReq{Reason: reason})
}

// publicationCandidateSHA is the exact commit Merge must integrate. A confirmed
// publication is authoritative; otherwise (publication disabled) the node's own
// commit is used.
func publicationCandidateSHA(rec *nodeStateRecord) string {
	if rec == nil {
		return ""
	}
	if rec.AfterChainCandidateConfirmed && strings.TrimSpace(rec.AfterChainCandidateSHA) != "" {
		return rec.AfterChainCandidateSHA
	}
	if rec.PublicationConfirmedSHA != "" {
		return rec.PublicationConfirmedSHA
	}
	return rec.CommitSHA
}
