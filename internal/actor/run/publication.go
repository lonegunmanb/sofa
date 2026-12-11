package run

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/dapr/go-sdk/actor"

	"github.com/lonegunmanb/sofa/internal/actor/gen/publication"
	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/git"
)

// PublicationController is the narrow production boundary RunActor uses to
// drive one node's generated Publication state machine.
type PublicationController interface {
	Ensure(ctx context.Context, cand publication.Candidate) (publication.Result, error)
}

// PublicationControllerFactory constructs a controller bound to one scoped
// state-manager prefix. RunActor supplies its own state manager so publication
// state survives an actor restart with the Run.
type PublicationControllerFactory func(sm actor.StateManagerContext, scope string) (PublicationController, error)

// NewPublicationControllerFactory wires the production adapter to one Git
// boundary. The worker pushes its squashed work branch before reporting
// success, so the controller verifies the remote instead of pushing again.
func NewPublicationControllerFactory(gitAdapter git.Adapter) PublicationControllerFactory {
	return func(sm actor.StateManagerContext, scope string) (PublicationController, error) {
		return publication.NewController(publication.ControllerOptions{
			Git:          gitAdapter,
			StateManager: publication.ScopedStateManager(sm, scope),
			ActorID:      "n1",
		})
	}
}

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
	return publicationReleasedForDownstream(st, rec) && rec.PublicationMergeReleased
}

func (a *RunActor) armPublicationForSuccess(st *persistedRunState, rec *nodeStateRecord) bool {
	if !a.publicationEnabled() || !publicationEligibleRecord(rec) {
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
// the actor lock. A transient unreadable/unknown outcome leaves the record
// pending for the next reconcile pass.
func (a *RunActor) advancePendingPublications(ctx context.Context) {
	if !a.publicationEnabled() {
		return
	}
	for attempt := 0; attempt < 16; attempt++ {
		a.mu.Lock()
		st, exists, err := a.loadStateLocked(ctx)
		if err != nil || !exists {
			a.mu.Unlock()
			return
		}
		addr, pending := nextPendingPublication(&st)
		sm := a.GetStateManager()
		a.mu.Unlock()
		if pending == nil || sm == nil {
			return
		}

		ctrl, ferr := a.opts.PublicationFactory(sm, "publication:"+addr)
		var res publication.Result
		if ferr == nil {
			res, ferr = ctrl.Ensure(ctx, publication.Candidate{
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

		a.mu.Lock()
		cur, ok, loadErr := a.loadStateLocked(ctx)
		if loadErr != nil || !ok {
			a.mu.Unlock()
			return
		}
		rec := cur.Nodes[addr]
		changed := false
		if rec != nil && rec.PublicationPending != nil &&
			rec.PublicationPending.CandidateSHA == pending.CandidateSHA {
			switch {
			case ferr != nil && errors.Is(ferr, publication.ErrStaleCandidate):
				if rec.CommitSHA != pending.CandidateSHA {
					rec.PublicationPending = nil
					changed = true
				}
			case ferr != nil:
				rec.Status = node.StatusFailed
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
				return
			}
		}
		a.mu.Unlock()
		if ferr != nil || !res.Confirmed {
			return
		}
	}
}

func nextPendingPublication(st *persistedRunState) (string, *publicationPendingRecord) {
	if st == nil {
		return "", nil
	}
	for addr, rec := range st.Nodes {
		if rec != nil && rec.PublicationPending != nil && workPromotionPublished(st, rec) {
			return addr, rec.PublicationPending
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
	if rec.PublicationConfirmedSHA != "" {
		return rec.PublicationConfirmedSHA
	}
	return rec.CommitSHA
}
