package run

import (
	"context"
	"fmt"
	"github.com/lonegunmanb/sofa/internal/git"
	"strings"
	"time"

	"slices"

	"github.com/lonegunmanb/sofa/internal/git/substrate"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/artifact"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"golang.org/x/sync/errgroup"
)

// Work promotion Git operations. They are separate from the base-anchor op because their durable
// intent lives in the ref-keyed WorkPromotions record, not in the node's BaseAnchor* fields.
const (
	// GitOpResolveWorkCandidate resolves the attempt-scoped candidate branch pushed by a nib
	// worker so the shared work ref can be promoted to its exact commit.
	GitOpResolveWorkCandidate GitOpKind = "RESOLVE_WORK_CANDIDATE"
	// GitOpPublishWorkPromotion pushes the authoritative commit of a node to its shared work ref.
	GitOpPublishWorkPromotion GitOpKind = "PUBLISH_WORK_PROMOTION"
	// GitOpReconcileWorkPromotion resolves the remote tip of a shared work ref so a lost callback,
	// timeout or restart converges the local promotion ledger before the next push.
	GitOpReconcileWorkPromotion GitOpKind = "RECONCILE_WORK_PROMOTION"
	// GitOpPublishAfterChainCandidate pins an after-chain's final external pair under a distinct
	// managed candidate ref so downstream merges can fetch the exact commit even if the upstream
	// branch advances before dispatch.
	GitOpPublishAfterChainCandidate GitOpKind = "PUBLISH_AFTER_CHAIN_CANDIDATE"
)

// workPromotionRecord is the durable, ref-scoped state machine of one shared work ref. It is keyed
// by (normalized repo URL, target ref), never by node epoch.
type workPromotionRecord struct {
	RepoURL       string    `json:"repo_url"`
	TargetRef     string    `json:"target_ref"`
	DesiredSHA    string    `json:"desired_sha,omitempty"`
	InFlightSHA   string    `json:"in_flight_sha,omitempty"`
	PromotedSHA   string    `json:"promoted_sha,omitempty"`
	CandidateRef  string    `json:"candidate_ref,omitempty"`
	CandidateSHA  string    `json:"candidate_sha,omitempty"`
	InFlightEpoch uint64    `json:"in_flight_epoch,omitempty"`
	StartedAt     time.Time `json:"started_at,omitzero"`
	LastError     string    `json:"last_error,omitempty"`
}

// workPromotionKey scopes a promotion to exactly one remote ref.
func workPromotionKey(repoURL, targetRef string) string {
	return gitx.NormalizeRepoURL(repoURL) + "\x00" + strings.TrimPrefix(targetRef, "refs/heads/")
}

// workPromotionRetryError marks a transient candidate-resolution or promotion failure. The
// synchronous reconcile path keeps the node's promotion intent and the run RUNNING so a later
// reconcile can retry instead of latching the run FAILED.
type workPromotionRetryError struct {
	err error
}

func (e *workPromotionRetryError) Error() string { return e.err.Error() }

func (e *workPromotionRetryError) Unwrap() error { return e.err }

func canonicalBranchName(branch string) string {
	return strings.TrimPrefix(strings.TrimSpace(branch), "refs/heads/")
}

func isWorkPromotionKind(kind GitOpKind) bool {
	return kind == GitOpPublishWorkPromotion || kind == GitOpReconcileWorkPromotion
}

// isRetryableWorkGitKind reports Git operations whose failure keeps the node non-terminal so the
// next reconciliation can retry instead of failing the run.
func isRetryableWorkGitKind(kind GitOpKind) bool {
	return isWorkPromotionKind(kind) || kind == GitOpResolveWorkCandidate ||
		kind == GitOpPublishAfterChainCandidate
}

// isForceAcceptAllowedGitKind reports Git operations that may advance while a terminal run still
// carries a pending force-accept.
func isForceAcceptAllowedGitKind(kind GitOpKind) bool {
	return isWorkPromotionKind(kind) || kind == GitOpPublishAfterChainCandidate
}

// forceAcceptCandidateRef returns the epoch-scoped candidate ref a pending force-accept must
// publish alongside its shared work ref. Non-force-accept nodes have no companion candidate.
func forceAcceptCandidateRef(st *persistedRunState, rec *nodeStateRecord) string {
	if rec == nil || !rec.ForceAcceptPending {
		return ""
	}
	if ref := canonicalBranchName(rec.CandidateBranch); gitx.IsCandidateBranch(runBranchNamespaces, ref) {
		return ref
	}
	if st == nil {
		return ""
	}
	ref := gitx.CandidateBranchName(runBranchNamespaces, st.RunID, rec.CanonicalAddress, forceAcceptCandidateEpoch(rec))
	if gitx.IsCandidateBranch(runBranchNamespaces, ref) {
		return ref
	}
	return ""
}

// forceAcceptCandidateConfirmed reports whether the promotion record already confirmed the exact
// current-epoch candidate ref at the accepted commit. A shared-ref match alone is not enough: a
// same-SHA rerun bumps the epoch and must still publish its own candidate ref.
func forceAcceptCandidateConfirmed(rec *nodeStateRecord, promo workPromotionRecord, candidateRef, desired string) bool {
	if rec == nil || !rec.ForceAcceptPending {
		return true
	}
	if candidateRef == "" || !gitx.IsValidCommitSHA(desired) {
		return false
	}
	return canonicalBranchName(promo.CandidateRef) == candidateRef &&
		strings.EqualFold(strings.TrimSpace(promo.CandidateSHA), desired)
}

// afterChainCandidateRef derives the distinct managed candidate ref that pins an after-chain's
// final external commit. It lives under the candidate namespace so DeleteRun reclaims it and is
// deliberately distinct from the checkpoint's epoch candidate ref.
func afterChainCandidateRef(st *persistedRunState, rec *nodeStateRecord, sha string) string {
	if st == nil || rec == nil || !gitx.IsValidCommitSHA(sha) {
		return ""
	}
	base := gitx.CandidateBranchName(runBranchNamespaces, st.RunID, rec.CanonicalAddress, forceAcceptCandidateEpoch(rec))
	short := sha
	if len(short) > 12 {
		short = short[:12]
	}
	ref := base + "-after-" + short
	if !gitx.IsCandidateBranch(runBranchNamespaces, ref) {
		return ""
	}
	return ref
}

// afterChainMergeCandidateReady reports whether an after-chain's final pair may feed a downstream
// merge: an unverified tool echo or an unconfirmed pinned candidate must stay closed.
func afterChainMergeCandidateReady(rec *nodeStateRecord) bool {
	if rec == nil {
		return false
	}
	return !rec.AfterChainUnverified && !rec.AfterChainCandidatePending
}

// hasPendingMergeNode reports whether the run still owns a merge node that has not succeeded.
func hasPendingMergeNode(st *persistedRunState) bool {
	if st == nil {
		return false
	}
	for _, rec := range st.Nodes {
		if rec != nil && rec.Kind == "merge" && rec.Status != StatusSucceeded {
			return true
		}
	}
	return false
}

// isSerializedSliceRecord reports whether rec is one materialized slice of a rolling
// serialized_worker chain, whose published pair becomes the next slice's dispatch baseline.
func isSerializedSliceRecord(st *persistedRunState, rec *nodeStateRecord) bool {
	if st == nil || rec == nil || rec.ParentDynamicAddr == "" {
		return false
	}
	parent := st.Nodes[rec.ParentDynamicAddr]
	return parent != nil && parent.Kind == "serialized_worker"
}

// confirmAfterChainCandidatePin records that the pinned candidate ref now serves the exact final
// commit. It adopts the managed ref as the merge candidate and supersedes any checkpoint
// publication state so a confirmed checkpoint SHA no longer gates downstream release.
func confirmAfterChainCandidatePin(st *persistedRunState, rec *nodeStateRecord, pinnedRef, sha string) {
	if rec == nil {
		return
	}
	pinnedRef = canonicalBranchName(pinnedRef)
	sha = strings.TrimSpace(sha)
	if pinnedRef == "" || !gitx.IsValidCommitSHA(sha) {
		return
	}
	rec.AfterChainCandidateRef = pinnedRef
	rec.AfterChainCandidateSHA = sha
	rec.AfterChainCandidatePending = false
	rec.AfterChainCandidateConfirmed = true
	rec.AfterChainUnverified = false
	rec.AfterChainUnverifiedBranch = ""
	rec.AfterChainUnverifiedSHA = ""
	switch rec.Kind {
	case "worker", "dynamic_worker", "serialized_worker":
		rec.CandidateBranch = pinnedRef
	}
	if (st != nil && st.PublicationRequired) || rec.PublicationPending != nil ||
		strings.TrimSpace(rec.PublicationConfirmedSHA) != "" {
		rec.PublicationPending = nil
		rec.PublicationConfirmedSHA = sha
		rec.PublicationMergeReleased = true
		rec.PublicationDownstreamReleased = true
	}
}

// workPromotionRef returns the shared ref a record promotes to. A serialized coordinator mirrors
// its last slice's pair, so the ref comes from the record itself; a plain worker derives it from
// its canonical address.
func workPromotionRef(st *persistedRunState, rec *nodeStateRecord) string {
	if rec == nil {
		return ""
	}
	if strings.TrimSpace(rec.WorkBranch) != "" {
		return rec.WorkBranch
	}
	if st == nil {
		return ""
	}
	return gitx.WorkBranchName(runBranchNamespaces, st.RunID, rec.CanonicalAddress)
}

// workPromotionPublished reports whether rec's authoritative commit is confirmed on its shared
// work ref. Nodes that never publish a shared commit (merge nodes, empty rolling chains) are true.
func pendingWorkPromotionPublished(st *persistedRunState, rec *nodeStateRecord) bool {
	desired := strings.TrimSpace(rec.CommitSHA)
	if !gitx.IsValidCommitSHA(desired) {
		return false
	}
	if strings.TrimSpace(rec.ExternalMergedSHA) != "" && rec.Kind == "worker" {
		return true
	}
	ref := workPromotionRef(st, rec)
	repo := strings.TrimSpace(rec.RepoURL)
	if ref == "" || repo == "" || !strings.HasPrefix(canonicalBranchName(ref), "sofa/work/") {
		return false
	}
	promo, ok := st.WorkPromotions[workPromotionKey(repo, ref)]
	if !ok || promo.PromotedSHA != desired || promo.InFlightSHA != "" {
		return false
	}
	return forceAcceptCandidateConfirmed(rec, promo, forceAcceptCandidateRef(st, rec), desired)
}

func workPromotionPublished(st *persistedRunState, rec *nodeStateRecord) bool {
	if st == nil || rec == nil {
		return true
	}
	if rec.Kind == "worker" || rec.Kind == "dynamic_worker" || rec.Kind == "serialized_worker" {
		if rec.AfterChainCandidatePending {
			return false
		}
		if rec.AfterChainCandidateConfirmed && strings.TrimSpace(rec.AfterChainCandidateSHA) != "" {
			return true
		}
	}
	if rec.WorkPromotionPending {
		return pendingWorkPromotionPublished(st, rec)
	}
	if strings.TrimSpace(rec.CommitSHA) == "" {
		return true
	}
	switch rec.Kind {
	case "worker", "serialized_worker":
	default:
		return true
	}
	if rec.Kind == "serialized_worker" && (!rec.DynamicExpanded || len(rec.DynamicKeys) == 0) {
		return true
	}
	if strings.TrimSpace(rec.ExternalMergedSHA) != "" {
		// A confirmed external merge published the commit upstream; that supersedes local promotion.
		return true
	}
	ref := workPromotionRef(st, rec)
	repo := strings.TrimSpace(rec.RepoURL)
	if ref == "" || repo == "" {
		return true
	}
	if !strings.HasPrefix(canonicalBranchName(ref), "sofa/work/") {
		// A legacy/external outcome that names a plain upstream branch has no shared work ref to
		// promote; its commit is already the branch tip.
		return true
	}
	promo, ok := st.WorkPromotions[workPromotionKey(repo, ref)]
	if !ok {
		return false
	}
	return promo.PromotedSHA == rec.CommitSHA && promo.InFlightSHA == ""
}

// promotionCapableGit is the narrow Git surface the dispatcher needs for work promotion. It is
// intentionally not part of git.GitAdapter so unrelated host-only fakes keep compiling.
type promotionCapableGit interface {
	AnchorBranchAtCommit(ctx context.Context, repoURL, commitSHA, targetBranch, expectedOldSHA string, auth git.AuthConfig) error
	BranchContainsSHA(ctx context.Context, repoURL, remoteBranch, targetSHA string, auth git.AuthConfig) (string, bool, error)
}

// workPromotionAction is one synchronous publication executed after the actor lock is released.
type workPromotionAction struct {
	repoURL        string
	targetRef      string
	sha            string
	expectedOldSHA string
	candidateRef   string
	tokenRef       *string
	sshKeyRef      *string
}

// workCandidateResolveAction resolves one nib worker's attempt-scoped candidate branch to its
// exact commit in legacy (nil dispatcher) mode.
type workCandidateResolveAction struct {
	repoURL      string
	candidateRef string
	nodeAddr     string
	tokenRef     *string
	sshKeyRef    *string
}

// planWorkPromotionsLocked advances every shared-work-ref promotion state machine by at most one
// step. In async mode the Git call is queued through the dispatcher; otherwise it is appended to
// res.promotions for the caller to execute after the lock is released.
func (a *RunActor) planWorkPromotionsLocked(st *persistedRunState, res *reconcilePlanResult) error {
	if st == nil || res == nil {
		return nil
	}
	canons := make([]string, 0, len(st.Nodes))
	for canon := range st.Nodes {
		canons = append(canons, canon)
	}
	slices.Sort(canons)
	now := a.opts.Clock()
	async := a.opts.TaskDispatcher != nil
	for _, canon := range canons {
		rec := st.Nodes[canon]
		if rec == nil || (rec.Kind != "worker" && !rec.WorkPromotionPending) {
			continue
		}
		if err := a.planOneWorkPromotionLocked(st, rec, now, async, res); err != nil {
			return err
		}
	}
	return nil
}

// planAfterChainCandidatePinsLocked pins each pending after-chain final pair under its distinct
// managed candidate ref. Async mode queues a create-only Git task; legacy mode records a
// synchronous action executed after the actor lock is released.
func (a *RunActor) planAfterChainCandidatePinsLocked(st *persistedRunState, res *reconcilePlanResult) error {
	if st == nil || res == nil {
		return nil
	}
	canons := make([]string, 0, len(st.Nodes))
	for canon := range st.Nodes {
		canons = append(canons, canon)
	}
	slices.Sort(canons)
	async := a.opts.TaskDispatcher != nil
	for _, canon := range canons {
		rec := st.Nodes[canon]
		if rec == nil || !rec.AfterChainCandidatePending || rec.AfterChainCandidateConfirmed {
			continue
		}
		pinnedRef := canonicalBranchName(rec.AfterChainCandidateRef)
		pinnedSHA := strings.TrimSpace(rec.AfterChainCandidateSHA)
		if pinnedRef == "" || !gitx.IsValidCommitSHA(pinnedSHA) {
			continue
		}
		repoURL := strings.TrimSpace(rec.RepoURL)
		if repoURL == "" {
			confirmAfterChainCandidatePin(st, rec, pinnedRef, pinnedSHA)
			res.mutated = true
			continue
		}
		if async {
			if op := rec.PendingGitOp; op != nil && op.Kind == GitOpPublishAfterChainCandidate &&
				op.RepoURL == repoURL && op.Ref == pinnedRef && op.BaseSHA == pinnedSHA &&
				gitOpLeaseLive(a.opts.Clock(), op.StartedAt) {
				continue
			}
		}
		ledger, err := restoreLedger(st.Ledger)
		if err != nil {
			return err
		}
		if err := registerWorkPromotionLedger(ledger, rec, repoURL, pinnedRef, pinnedSHA); err != nil {
			return fmt.Errorf("register after-chain candidate %q: %w", pinnedRef, err)
		}
		st.Ledger = ledger.Snapshot()
		res.mutated = true
		tokenRef, sshKeyRef := findSourceCredentialRefs(st, repoURL)
		if async {
			a.queueGitTaskRefLocked(st, rec, GitOpPublishAfterChainCandidate, repoURL, pinnedRef,
				pinnedSHA, "", "", tokenRef, sshKeyRef, res)
			continue
		}
		res.afterChainCandidatePins = append(res.afterChainCandidatePins, workPromotionAction{
			repoURL: repoURL, targetRef: pinnedRef, sha: pinnedSHA, expectedOldSHA: "",
			tokenRef: tokenRef, sshKeyRef: sshKeyRef,
		})
	}
	return nil
}

// planPendingForceAcceptPromotionsLocked advances only the promotion state machines of nodes
// awaiting force-accept confirmation. While the run is terminal, unrelated workers must not be
// promoted or finalized.
func (a *RunActor) planPendingForceAcceptPromotionsLocked(st *persistedRunState, res *reconcilePlanResult) error {
	if st == nil || res == nil {
		return nil
	}
	canons := make([]string, 0, len(st.Nodes))
	for canon := range st.Nodes {
		canons = append(canons, canon)
	}
	slices.Sort(canons)
	now := a.opts.Clock()
	async := a.opts.TaskDispatcher != nil
	for _, canon := range canons {
		rec := st.Nodes[canon]
		if rec == nil || !rec.ForceAcceptPending || !rec.WorkPromotionPending {
			continue
		}
		if err := a.planOneWorkPromotionLocked(st, rec, now, async, res); err != nil {
			return err
		}
	}
	return nil
}

// planOneWorkPromotionLocked advances at most one step of a single worker's promotion.
func (a *RunActor) planOneWorkPromotionLocked(st *persistedRunState, rec *nodeStateRecord, now time.Time, async bool, res *reconcilePlanResult) error {
	// A host whose own work finished keeps RUNNING while its after chain drains; its work
	// commit must still be promoted so those steps (and downstream consumers) can start.
	workDone := rec.WorkPromotionPending || rec.Status == StatusSucceeded ||
		(rec.Status == StatusRunning && rec.AfterChainArmed)
	if !workDone {
		return nil
	}
	desired := strings.TrimSpace(rec.CommitSHA)
	repoURL := strings.TrimSpace(rec.RepoURL)
	targetRef := workPromotionRef(st, rec)
	if rec.WorkPromotionPending && desired == "" {
		return a.planWorkCandidateResolveLocked(st, rec, repoURL, strings.TrimSpace(rec.CandidateBranch), async, res)
	}
	if desired == "" || repoURL == "" || !gitx.IsValidCommitSHA(desired) {
		return nil
	}
	if targetRef == "" || !strings.HasPrefix(canonicalBranchName(targetRef), "sofa/work/") {
		// Only the managed shared work ref is promoted. An external/merge after-step branch is
		// already published upstream and must never be rewritten here.
		return nil
	}
	if st.WorkPromotions == nil {
		st.WorkPromotions = make(map[string]workPromotionRecord)
	}
	key := workPromotionKey(repoURL, targetRef)
	promo, ok := st.WorkPromotions[key]
	if !ok {
		promo = workPromotionRecord{RepoURL: repoURL, TargetRef: targetRef}
	}
	promo.RepoURL = repoURL
	promo.TargetRef = targetRef
	if promo.DesiredSHA != desired {
		promo.DesiredSHA = desired
		res.mutated = true
	}
	candidateRef := forceAcceptCandidateRef(st, rec)
	if promo.PromotedSHA == desired && promo.InFlightSHA == "" &&
		forceAcceptCandidateConfirmed(rec, promo, candidateRef, desired) {
		st.WorkPromotions[key] = promo
		return nil
	}
	if promo.InFlightSHA != "" {
		return a.reconcileInFlightPromotionLocked(st, rec, promo, key, repoURL, targetRef, now, async, res)
	}
	return a.launchWorkPromotionLocked(st, rec, promo, key, repoURL, targetRef, desired, now, async, res)
}

// planWorkCandidateResolveLocked resolves the attempt-scoped candidate branch before the shared
// work ref may be promoted. Async mode suspends the node on GitOpResolveWorkCandidate; legacy mode
// records a synchronous action for execution after the actor lock is released.
func (a *RunActor) planWorkCandidateResolveLocked(
	st *persistedRunState,
	rec *nodeStateRecord,
	repoURL, candidateRef string,
	async bool,
	res *reconcilePlanResult,
) error {
	if repoURL == "" || candidateRef == "" {
		return nil
	}
	tokenRef, sshKeyRef := findSourceCredentialRefs(st, repoURL)
	if async {
		a.queueGitTaskLocked(st, rec, GitOpResolveWorkCandidate, repoURL, candidateRef, "", "", tokenRef, sshKeyRef, res)
		return nil
	}
	res.workCandidateResolves = append(res.workCandidateResolves, workCandidateResolveAction{
		repoURL: repoURL, candidateRef: candidateRef, nodeAddr: rec.CanonicalAddress,
		tokenRef: tokenRef, sshKeyRef: sshKeyRef,
	})
	return nil
}

// finalizeWorkPromotionPendingLocked releases nodes whose shared work ref now serves their exact
// commit. It runs before scope planning so dependents unblock in the same pass only after the
// promotion barrier has confirmed the remote tip.
func (a *RunActor) finalizeWorkPromotionPendingLocked(
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	res *reconcilePlanResult,
	onlyForceAccept bool,
) error {
	if st == nil || res == nil {
		return nil
	}
	canons := make([]string, 0, len(st.Nodes))
	for canon := range st.Nodes {
		canons = append(canons, canon)
	}
	slices.Sort(canons)
	for _, canon := range canons {
		rec := st.Nodes[canon]
		if rec == nil || !rec.WorkPromotionPending || !workPromotionPublished(st, rec) {
			continue
		}
		if onlyForceAccept && !rec.ForceAcceptPending {
			continue
		}
		if rec.Kind == "merge" && !mergePromotionReadyForFinalize(rec) {
			continue
		}
		priorStatus := rec.Status
		priorErr := rec.ErrorMessage
		rec.WorkPromotionPending = false
		if rec.ForceAcceptPending {
			a.finalizeForceAcceptedNodeLocked(st, loaded, rec, priorStatus, priorErr, res)
			continue
		}
		rec.ErrorMessage = ""
		hasChain, err := a.resolveAfterChainLocked(st, loaded, rec)
		if err != nil {
			return err
		}
		if hasChain {
			rec.Status = StatusRunning
		} else {
			rec.Status = StatusSucceeded
		}
		if rec.ParentDynamicAddr != "" {
			if dynRec := st.Nodes[rec.ParentDynamicAddr]; dynRec != nil {
				updateDynamicAggregateStatus(st, dynRec)
			}
		}
		if rec.Kind == "worker" {
			_ = a.armPublicationForSuccess(st, rec)
		}
		res.mutated = true
	}
	return nil
}

// finalizeForceAcceptedNodeLocked completes a pending force-accept only after the shared work ref
// serves the accepted checkpoint commit. The recovered artifacts are indexed with the same
// contract as a normal QC success so downstream consumers see the publication before release.
func (a *RunActor) finalizeForceAcceptedNodeLocked(
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	rec *nodeStateRecord,
	priorStatus NodeStatus,
	priorErr string,
	res *reconcilePlanResult,
) {
	artifacts := slices.Clone(rec.ForceAcceptPendingArtifacts)
	if len(artifacts) > 0 && st.PublishedArtifacts == nil {
		st.PublishedArtifacts = make(map[string]artifact.PublishedArtifact, len(artifacts))
	}
	rec.ForceAcceptPending = false
	rec.ForceAcceptPendingArtifacts = nil
	rec.ForceAcceptAwakenedDownstream = forceSucceedDownstreamPending(loaded, st, rec.CanonicalAddress)
	a.applyForceSucceedOutcomeLocked(st, loaded, rec, rec.WorkBranch, rec.CommitSHA, rec.CanonicalAddress, artifacts)
	if rec.Status != StatusFailed && st.Status == RunStatusFailed && !st.ManualPaused {
		st.Status = RunStatusRunning
		st.ErrorMessage = ""
		res.statusChanged = true
	}
	res.forceFinalized = append(res.forceFinalized, forceSucceedFinalizedNotice{
		rec: snapshotNodeState(rec), priorStatus: priorStatus, priorErr: priorErr,
	})
	res.mutated = true
}

// mergePromotionReadyForFinalize prevents an intermediate merged candidate from completing a
// multi-source merge node before every expected source track has reached MERGED.
func mergePromotionReadyForFinalize(rec *nodeStateRecord) bool {
	if rec == nil || !rec.SourcesKnown || len(rec.ExpectedSources) == 0 {
		return false
	}
	if len(rec.MergeCandidates) < len(rec.ExpectedSources) {
		return false
	}
	for _, track := range rec.MergeCandidates {
		if track.State != protocol.MergeTrackMerged {
			return false
		}
	}
	return true
}

// reconcileInFlightPromotionLocked handles a promotion whose push callback has not arrived.
func (a *RunActor) reconcileInFlightPromotionLocked(
	st *persistedRunState,
	rec *nodeStateRecord,
	promo workPromotionRecord,
	key, repoURL, targetRef string,
	now time.Time,
	async bool,
	res *reconcilePlanResult,
) error {
	if gitOpLeaseLive(now, promo.StartedAt) {
		st.WorkPromotions[key] = promo
		return nil
	}
	// The push callback was lost (crash, timeout, restart). Reconcile the remote tip
	// against the ledger before any new promotion of this ref may launch.
	candidateRef := forceAcceptCandidateRef(st, rec)
	if candidateRef != "" {
		if canonicalBranchName(promo.CandidateRef) != candidateRef {
			promo.CandidateSHA = ""
		}
		promo.CandidateRef = candidateRef
	}
	tokenRef, sshKeyRef := findSourceCredentialRefs(st, repoURL)
	if async {
		if a.queueGitTaskRefLocked(st, rec, GitOpReconcileWorkPromotion, repoURL, targetRef,
			promo.InFlightSHA, "", candidateRef, tokenRef, sshKeyRef, res) {
			promo.StartedAt = now
			if op := rec.PendingGitOp; op != nil && op.Kind == GitOpReconcileWorkPromotion && !op.StartedAt.IsZero() {
				promo.StartedAt = op.StartedAt
			}
			st.WorkPromotions[key] = promo
			res.mutated = true
		}
		return nil
	}
	// Synchronous mode reconciles inline below (after the lock) through the same action.
	promo.StartedAt = now
	st.WorkPromotions[key] = promo
	res.promotionReconciles = append(res.promotionReconciles, workPromotionReconcileAction{
		repoURL: repoURL, targetRef: targetRef, inFlightSHA: promo.InFlightSHA,
		candidateRef: candidateRef, tokenRef: tokenRef, sshKeyRef: sshKeyRef,
	})
	res.mutated = true
	return nil
}

// launchWorkPromotionLocked registers the shared ref in the ledger and queues the push.
func (a *RunActor) launchWorkPromotionLocked(
	st *persistedRunState,
	rec *nodeStateRecord,
	promo workPromotionRecord,
	key, repoURL, targetRef, desired string,
	now time.Time,
	async bool,
	res *reconcilePlanResult,
) error {
	// Register the shared branch in the Run ledger before the push authorises it. The ledger's
	// BaseSHA is only the registration *intent*: after a reconciled lost callback the remote tip
	// is authoritative, so the lease comes from the promotion record, never from a ledger entry
	// that a previous pass wrote before its push.
	ledger, err := restoreLedger(st.Ledger)
	if err != nil {
		return err
	}
	expectedOld := strings.TrimSpace(promo.PromotedSHA)
	if err := registerWorkPromotionLedger(ledger, rec, repoURL, targetRef, desired); err != nil {
		return fmt.Errorf("register work promotion %q: %w", targetRef, err)
	}
	// A force-accepted worker publishes its epoch candidate ref in the same push so downstream
	// merge nodes can fetch the exact candidate matching the promoted commit.
	candidateRef := forceAcceptCandidateRef(st, rec)
	if candidateRef != "" {
		if err := registerWorkPromotionLedger(ledger, rec, repoURL, candidateRef, desired); err != nil {
			return fmt.Errorf("register force-accept candidate %q: %w", candidateRef, err)
		}
	}
	st.Ledger = ledger.Snapshot()
	promo.InFlightSHA = desired
	promo.InFlightEpoch = rec.CurrentEpoch
	if candidateRef != "" {
		promo.CandidateRef = candidateRef
		promo.CandidateSHA = ""
	}
	promo.StartedAt = now
	promo.LastError = ""
	st.WorkPromotions[key] = promo
	res.mutated = true

	tokenRef, sshKeyRef := findSourceCredentialRefs(st, repoURL)
	if async {
		a.queueGitTaskRefLocked(st, rec, GitOpPublishWorkPromotion, repoURL, targetRef, desired,
			expectedOld, candidateRef, tokenRef, sshKeyRef, res)
		if op := rec.PendingGitOp; op != nil && op.Kind == GitOpPublishWorkPromotion &&
			op.RepoURL == repoURL && op.Ref == targetRef && !op.StartedAt.IsZero() {
			promo.StartedAt = op.StartedAt
			st.WorkPromotions[key] = promo
		}
		return nil
	}
	res.promotions = append(res.promotions, workPromotionAction{
		repoURL: repoURL, targetRef: targetRef, sha: desired, expectedOldSHA: expectedOld,
		candidateRef: candidateRef, tokenRef: tokenRef, sshKeyRef: sshKeyRef,
	})
	return nil
}

// registerWorkPromotionLedger records the shared ref before its push. Workers own KindWorkBranch;
// merge nodes keep the KindMergeBranch registration created by registerMergeBranchLocked so the
// merge node's own idempotent ledger check remains consistent. Force-accepted epoch candidate refs
// are registered as KindCandidateBranch so DeleteRun reclaims them.
func registerWorkPromotionLedger(ledger *gitx.Ledger, rec *nodeStateRecord, repoURL, targetRef, desired string) error {
	if gitx.IsCandidateBranch(runBranchNamespaces, canonicalBranchName(targetRef)) {
		baseSHA := nonEmptyString(strings.TrimSpace(rec.BaseSHA), desired)
		return ledger.Register(repoURL, targetRef, baseSHA, gitx.KindCandidateBranch, rec.CanonicalAddress, forceAcceptCandidateEpoch(rec))
	}
	epoch := rec.CurrentEpoch
	if epoch == 0 {
		epoch = 1
	}
	if existing, exists := ledger.Lookup(repoURL, targetRef); exists && epoch <= existing.Epoch {
		epoch = existing.Epoch + 1
	}
	if rec.Kind == "merge" {
		baseSHA := nonEmptyString(strings.TrimSpace(rec.BaseSHA), desired)
		mergeEpoch := rec.MergeEpoch
		if mergeEpoch == 0 {
			mergeEpoch = 1
		}
		return ledger.Register(repoURL, targetRef, baseSHA, gitx.KindMergeBranch, rec.CanonicalAddress, mergeEpoch)
	}
	return ledger.Register(repoURL, targetRef, desired, gitx.KindWorkBranch, rec.CanonicalAddress, epoch)
}

// workPromotionReconcileAction is one synchronous ls-remote reconciliation.
type workPromotionReconcileAction struct {
	repoURL      string
	targetRef    string
	inFlightSHA  string
	candidateRef string
	tokenRef     *string
	sshKeyRef    *string
}

func (a *RunActor) reconcileWorkPromotion(ctx context.Context, promoter promotionCapableGit, rec workPromotionReconcileAction) error {
	auth, err := a.resolveWorkPromotionAuth(ctx, rec.tokenRef, rec.sshKeyRef)
	if err != nil {
		// The remote outcome is still uncertain: preserve InFlightSHA so the next pass
		// resolves credentials and retries the probe instead of pushing on a stale lease.
		return a.failWorkPromotion(ctx, rec.repoURL, rec.targetRef, rec.inFlightSHA,
			fmt.Errorf("reconcile work promotion %s: resolve credentials: %w", rec.targetRef, err))
	}
	stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
	tip, _, err := promoter.BranchContainsSHA(stepCtx, rec.repoURL, rec.targetRef, rec.inFlightSHA, auth)
	cancel()
	if err != nil {
		// Preserve InFlightSHA so the next pass probes the remote tip again instead of
		// dropping the only marker and pushing with a stale cached lease.
		return a.failWorkPromotion(ctx, rec.repoURL, rec.targetRef, rec.inFlightSHA,
			fmt.Errorf("reconcile work promotion %s: %w", rec.targetRef, err))
	}
	candidateTip := ""
	if candidate := canonicalBranchName(rec.candidateRef); candidate != "" && candidate != canonicalBranchName(rec.targetRef) {
		candCtx, candCancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
		candidateTip, _, err = promoter.BranchContainsSHA(candCtx, rec.repoURL, candidate, rec.inFlightSHA, auth)
		candCancel()
		if err != nil {
			return a.failWorkPromotion(ctx, rec.repoURL, rec.targetRef, rec.inFlightSHA,
				fmt.Errorf("reconcile force-accept candidate %s: %w", candidate, err))
		}
	}
	return a.foldWorkPromotionReconcile(ctx, rec.repoURL, rec.targetRef, tip, rec.candidateRef, candidateTip)
}

// publishWorkPromotions executes the synchronous promotion actions and records the confirmed tips.
func (a *RunActor) publishWorkPromotions(ctx context.Context, actions []workPromotionAction, reconciles []workPromotionReconcileAction) error {
	if len(actions) == 0 && len(reconciles) == 0 {
		return nil
	}
	promoter, ok := a.opts.GitAdapter.(promotionCapableGit)
	if !ok {
		cause := fmt.Errorf("git adapter %T cannot publish work promotions", a.opts.GitAdapter)
		if len(reconciles) > 0 {
			// The earlier push may already have reached the remote; preserve the in-flight
			// intent so a later configured adapter reconciles the remote tip first.
			return a.failWorkPromotion(ctx, reconciles[0].repoURL, reconciles[0].targetRef, reconciles[0].inFlightSHA, cause)
		}
		return a.failWorkPromotionDefinite(ctx, actions[0].repoURL, actions[0].targetRef, actions[0].sha, cause)
	}
	for _, rec := range reconciles {
		if err := a.reconcileWorkPromotion(ctx, promoter, rec); err != nil {
			return err
		}
	}
	for _, act := range actions {
		auth, err := a.resolveWorkPromotionAuth(ctx, act.tokenRef, act.sshKeyRef)
		if err != nil {
			// No push was attempted, so the cached lease is still authoritative.
			return a.failWorkPromotionDefinite(ctx, act.repoURL, act.targetRef, act.sha, err)
		}
		if act.candidateRef != "" && act.candidateRef != act.targetRef {
			candidateCtx, candidateCancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
			candidateErr := promoter.AnchorBranchAtCommit(candidateCtx, act.repoURL, act.sha, act.candidateRef, "", auth)
			candidateCancel()
			if candidateErr != nil {
				return a.failWorkPromotion(ctx, act.repoURL, act.targetRef, act.sha,
					fmt.Errorf("publish force-accept candidate %s at %s: %w", act.sha, act.candidateRef, candidateErr))
			}
		}
		stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
		err = promoter.AnchorBranchAtCommit(stepCtx, act.repoURL, act.sha, act.targetRef, act.expectedOldSHA, auth)
		cancel()
		if err != nil {
			// A failed push has an uncertain remote outcome; the ref may already have moved.
			// Preserve InFlightSHA so the next pass probes the remote tip before re-pushing.
			return a.failWorkPromotion(ctx, act.repoURL, act.targetRef, act.sha,
				fmt.Errorf("promote %s to %s: %w", act.sha, act.targetRef, err))
		}
		if err := a.foldWorkPromotionSuccess(ctx, act.repoURL, act.targetRef, act.sha, act.candidateRef); err != nil {
			return err
		}
	}
	return nil
}

// failWorkPromotion records a failed push or remote-tip probe as retryable while preserving the
// matching in-flight marker. The remote outcome is uncertain, so the next reconcile must probe
// the remote tip before launching another push.
func (a *RunActor) failWorkPromotion(ctx context.Context, repoURL, targetRef, inFlightSHA string, cause error) error {
	if err := a.recordWorkPromotionFailure(ctx, repoURL, targetRef, inFlightSHA, cause, false); err != nil {
		return err
	}
	return &workPromotionRetryError{err: cause}
}

// failWorkPromotionDefinite clears the matching in-flight marker when no remote write could have
// occurred (for example a missing adapter or credential resolution failure), allowing immediate
// retry with the cached lease.
func (a *RunActor) failWorkPromotionDefinite(ctx context.Context, repoURL, targetRef, inFlightSHA string, cause error) error {
	if err := a.recordWorkPromotionFailure(ctx, repoURL, targetRef, inFlightSHA, cause, true); err != nil {
		return err
	}
	return &workPromotionRetryError{err: cause}
}

// recordWorkPromotionFailure updates only the matching in-flight intent; a newer promotion intent
// that replaced it must not be clobbered by a stale failure. Unless clearInFlight is set, the
// durable marker is preserved so the next pass reconciles the remote tip before retrying.
func (a *RunActor) recordWorkPromotionFailure(ctx context.Context, repoURL, targetRef, inFlightSHA string, cause error, clearInFlight bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		return err
	}
	key := workPromotionKey(repoURL, targetRef)
	promo, ok := st.WorkPromotions[key]
	if !ok || promo.InFlightSHA != inFlightSHA {
		return nil
	}
	if clearInFlight {
		promo.InFlightSHA = ""
	}
	promo.LastError = cause.Error()
	st.WorkPromotions[key] = promo
	return a.saveStateLocked(ctx, st)
}

// publishWorkCandidateResolves resolves every pending nib candidate branch after the actor lock is
// released. Each success feeds the exact candidate commit back into the node so the next pass can
// promote it to the shared work ref.
func (a *RunActor) publishWorkCandidateResolves(ctx context.Context, actions []workCandidateResolveAction) error {
	if len(actions) == 0 {
		return nil
	}
	if a.opts.GitAdapter == nil {
		return &workPromotionRetryError{err: fmt.Errorf("git adapter is not configured")}
	}
	for _, act := range actions {
		auth, err := a.resolveWorkPromotionAuth(ctx, act.tokenRef, act.sshKeyRef)
		if err != nil {
			return &workPromotionRetryError{err: err}
		}
		stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
		sha, resolveErr := a.opts.GitAdapter.ResolveBranchSHA(stepCtx, act.repoURL, act.candidateRef, auth)
		cancel()
		if resolveErr != nil {
			return &workPromotionRetryError{err: fmt.Errorf("resolve work candidate %s: %w", act.candidateRef, resolveErr)}
		}
		sha = strings.TrimSpace(sha)
		if !gitx.IsValidCommitSHA(sha) {
			return &workPromotionRetryError{err: fmt.Errorf("resolve work candidate %s returned invalid commit %q", act.candidateRef, sha)}
		}
		if err := a.foldWorkCandidateResolution(ctx, act.nodeAddr, act.candidateRef, sha); err != nil {
			return err
		}
	}
	return nil
}

// foldWorkCandidateResolution records the resolved candidate commit if the node still owns the
// same promotion intent. A generation/rerun reset that replaced the candidate makes this a no-op.
func (a *RunActor) foldWorkCandidateResolution(ctx context.Context, nodeAddr, candidateRef, sha string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		return err
	}
	rec := st.Nodes[nodeAddr]
	if rec == nil || !rec.WorkPromotionPending || strings.TrimSpace(rec.CandidateBranch) != strings.TrimSpace(candidateRef) {
		return nil
	}
	rec.CommitSHA = strings.TrimSpace(sha)
	rec.ErrorMessage = ""
	if err := a.saveStateLocked(ctx, st); err != nil {
		return err
	}
	a.reconcileWake = true
	return nil
}

func (a *RunActor) resolveWorkPromotionAuth(ctx context.Context, tokenRef, sshKeyRef *string) (git.AuthConfig, error) {
	auth := git.AuthConfig{TokenRef: tokenRef, SSHKeyRef: sshKeyRef}
	var keys []string
	if tokenRef != nil {
		keys = append(keys, *tokenRef)
	}
	if sshKeyRef != nil {
		keys = append(keys, *sshKeyRef)
	}
	if len(keys) == 0 {
		return auth, nil
	}
	a.mu.Lock()
	st, exists, err := a.loadStateLocked(ctx)
	a.mu.Unlock()
	if err != nil || !exists {
		return auth, err
	}
	return a.resolveGitAuth(ctx, st.RunID, st.Namespace, st.RunOverrides, auth, keys)
}

func (a *RunActor) foldWorkPromotionSuccess(ctx context.Context, repoURL, targetRef, sha, candidateRef string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		return err
	}
	key := workPromotionKey(repoURL, targetRef)
	promo, ok := st.WorkPromotions[key]
	if !ok {
		return nil
	}
	if promo.InFlightSHA == sha {
		promo.PromotedSHA = sha
		promo.InFlightSHA = ""
		promo.LastError = ""
		if candidate := canonicalBranchName(candidateRef); candidate != "" {
			promo.CandidateRef = candidate
			promo.CandidateSHA = sha
		}
	}
	st.WorkPromotions[key] = promo
	if err := a.saveStateLocked(ctx, st); err != nil {
		return err
	}
	a.reconcileWake = true
	return nil
}

func (a *RunActor) foldWorkPromotionReconcile(ctx context.Context, repoURL, targetRef, tip, candidateRef, candidateTip string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		return err
	}
	key := workPromotionKey(repoURL, targetRef)
	promo, ok := st.WorkPromotions[key]
	if !ok {
		return nil
	}
	// The remote tip is the only authoritative fact after a lost callback. Record it verbatim so
	// the next pass either sees the desired commit already promoted or leases exactly that tip.
	promo.PromotedSHA = strings.TrimSpace(tip)
	promo.InFlightSHA = ""
	if candidate := canonicalBranchName(candidateRef); candidate != "" {
		promo.CandidateRef = candidate
		promo.CandidateSHA = strings.TrimSpace(candidateTip)
	}
	st.WorkPromotions[key] = promo
	if err := a.saveStateLocked(ctx, st); err != nil {
		return err
	}
	a.reconcileWake = true
	return nil
}

// publishAfterChainCandidatePins executes the synchronous create-only pins of after-chain final
// pairs. Failures stay retryable so the pending pin is re-planned on the next reconcile.
func (a *RunActor) publishAfterChainCandidatePins(ctx context.Context, actions []workPromotionAction) error {
	if len(actions) == 0 {
		return nil
	}
	promoter, ok := a.opts.GitAdapter.(promotionCapableGit)
	if !ok {
		return &workPromotionRetryError{err: fmt.Errorf(
			"git adapter %T cannot publish after-chain candidates", a.opts.GitAdapter)}
	}
	for _, act := range actions {
		auth, err := a.resolveWorkPromotionAuth(ctx, act.tokenRef, act.sshKeyRef)
		if err != nil {
			return &workPromotionRetryError{err: fmt.Errorf(
				"pin after-chain candidate %s: resolve credentials: %w", act.targetRef, err)}
		}
		stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
		err = promoter.AnchorBranchAtCommit(stepCtx, act.repoURL, act.sha, act.targetRef, "", auth)
		cancel()
		if err != nil {
			return &workPromotionRetryError{err: fmt.Errorf(
				"pin after-chain candidate %s at %s: %w", act.sha, act.targetRef, err)}
		}
		if err := a.foldAfterChainCandidatePin(ctx, act.repoURL, act.targetRef, act.sha); err != nil {
			return err
		}
	}
	return nil
}

// foldAfterChainCandidatePin confirms the matching pending after-chain candidate pin after a
// successful sync publication and wakes the reconciler so downstream merges can dispatch.
func (a *RunActor) foldAfterChainCandidatePin(ctx context.Context, repoURL, pinnedRef, sha string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		return err
	}
	pinnedRef = canonicalBranchName(pinnedRef)
	sha = strings.TrimSpace(sha)
	for _, rec := range st.Nodes {
		if rec == nil || !rec.AfterChainCandidatePending {
			continue
		}
		if strings.TrimSpace(rec.RepoURL) != "" && strings.TrimSpace(rec.RepoURL) != strings.TrimSpace(repoURL) {
			continue
		}
		if canonicalBranchName(rec.AfterChainCandidateRef) != pinnedRef ||
			!strings.EqualFold(strings.TrimSpace(rec.AfterChainCandidateSHA), sha) {
			continue
		}
		confirmAfterChainCandidatePin(&st, rec, pinnedRef, sha)
		if rec.PendingGitOp != nil && rec.PendingGitOp.Kind == GitOpPublishAfterChainCandidate &&
			canonicalBranchName(rec.PendingGitOp.Ref) == pinnedRef {
			rec.PendingGitOp = nil
		}
	}
	if err := a.saveStateLocked(ctx, st); err != nil {
		return err
	}
	a.reconcileWake = true
	return nil
}

// DivergeCandidateSubmission is one independently submitted diverge candidate TaskSpec.
type DivergeCandidateSubmission struct {
	CandidateID string
	Spec        model.TaskSpec
	Resp        *task.SubmitTaskResp
	Err         error
}

// DivergeCandidateResult is the terminal outcome used to pick the best candidate to promote.
type DivergeCandidateResult struct {
	CandidateID string
	Owner       model.OwnerRef
	TaskID      string
	Generation  uint64
	Priority    int32
	Status      model.TaskStatus
	CommitSHA   string
	FinishedAt  time.Time
}

// BuildDivergeCandidateTaskSpec builds one isolated TaskSpec for a diverged candidate branch.
func (b *NibTaskBridge) BuildDivergeCandidateTaskSpec(req NibTaskRequest) (model.TaskSpec, error) {
	if strings.TrimSpace(req.CandidateID) == "" {
		return model.TaskSpec{}, fmt.Errorf("run: diverge candidate id is required")
	}
	return b.BuildTaskSpec(req)
}

// DispatchDivergeCandidates submits every candidate concurrently with its own OwnerRef.SubID.
func (b *NibTaskBridge) DispatchDivergeCandidates(
	ctx context.Context,
	requests []NibTaskRequest,
) ([]DivergeCandidateSubmission, error) {
	if len(requests) == 0 {
		return nil, nil
	}
	specs, err := buildDivergeCandidateSpecs(b, requests)
	if err != nil {
		return nil, err
	}
	submissions := make([]DivergeCandidateSubmission, len(requests))
	var group errgroup.Group
	group.SetLimit(len(requests))
	for i := range requests {
		idx := i
		group.Go(func() error {
			issuedAt := b.clock().UTC()
			resp, submitErr := b.Submit(ctx, specs[idx], nibclient.SubmitTaskOptions{
				IssuedAt: issuedAt, SubmitDeadline: issuedAt.Add(task.MaxSubmitLifetime),
			})
			submissions[idx] = DivergeCandidateSubmission{
				CandidateID: strings.TrimSpace(requests[idx].CandidateID),
				Spec:        specs[idx], Resp: resp, Err: submitErr,
			}
			return nil
		})
	}
	_ = group.Wait()
	for _, submission := range submissions {
		if submission.Err != nil {
			return submissions, submission.Err
		}
	}
	return submissions, nil
}

func buildDivergeCandidateSpecs(b *NibTaskBridge, requests []NibTaskRequest) ([]model.TaskSpec, error) {
	seen := make(map[string]struct{}, len(requests))
	specs := make([]model.TaskSpec, len(requests))
	for i, req := range requests {
		candidateID := strings.TrimSpace(req.CandidateID)
		if candidateID == "" {
			return nil, fmt.Errorf("run: diverge candidate %d is missing candidate id", i)
		}
		if _, duplicate := seen[candidateID]; duplicate {
			return nil, fmt.Errorf("run: duplicate diverge candidate id %q", candidateID)
		}
		seen[candidateID] = struct{}{}
		spec, err := b.BuildDivergeCandidateTaskSpec(req)
		if err != nil {
			return nil, err
		}
		specs[i] = spec
	}
	return specs, nil
}

// SelectBestDivergeCandidate picks the succeeded candidate with the highest generation/priority.
func SelectBestDivergeCandidate(results []DivergeCandidateResult) (DivergeCandidateResult, bool) {
	var best DivergeCandidateResult
	found := false
	for _, result := range results {
		if result.Status != model.TaskStatusSucceeded || strings.TrimSpace(result.CommitSHA) == "" {
			continue
		}
		if !found || divergeCandidateBetter(result, best) {
			best = result
			found = true
		}
	}
	return best, found
}

func divergeCandidateBetter(candidate, current DivergeCandidateResult) bool {
	if candidate.Generation != current.Generation {
		return candidate.Generation > current.Generation
	}
	if candidate.Priority != current.Priority {
		return candidate.Priority > current.Priority
	}
	return candidate.CandidateID < current.CandidateID
}

// ApplyBestDivergePromotion feeds the winning candidate commit into the work promotion record.
func ApplyBestDivergePromotion(
	st *persistedRunState,
	rec *nodeStateRecord,
	results []DivergeCandidateResult,
) (workPromotionRecord, bool) {
	best, ok := SelectBestDivergeCandidate(results)
	if !ok || st == nil || rec == nil {
		return workPromotionRecord{}, false
	}
	repoURL := strings.TrimSpace(rec.RepoURL)
	targetRef := workPromotionRef(st, rec)
	if repoURL == "" || targetRef == "" {
		return workPromotionRecord{}, false
	}
	if st.WorkPromotions == nil {
		st.WorkPromotions = make(map[string]workPromotionRecord)
	}
	key := workPromotionKey(repoURL, targetRef)
	promo, exists := st.WorkPromotions[key]
	if !exists {
		promo = workPromotionRecord{RepoURL: repoURL, TargetRef: targetRef}
	}
	promo.RepoURL = repoURL
	promo.TargetRef = targetRef
	promo.DesiredSHA = strings.TrimSpace(best.CommitSHA)
	promo.LastError = ""
	st.WorkPromotions[key] = promo
	return promo, true
}

const divergeCandidateKind = "diverge_candidate"

func isDivergeCandidateRecord(rec *nodeStateRecord) bool {
	return rec != nil && rec.Kind == divergeCandidateKind
}

func divergeCandidateAddr(parentAddr, candidateID string) string {
	return strings.TrimSpace(parentAddr) + ":diverge:" + strings.TrimSpace(candidateID)
}

// applyDivergeCandidates validates and persists the configured multi-candidate fan-out groups.
func applyDivergeCandidates(st *persistedRunState, candidates []DivergeCandidateSpec) error {
	if st == nil {
		return fmt.Errorf("run: persisted state is nil")
	}
	if len(candidates) == 0 {
		return nil
	}
	if st.DivergeGroups == nil {
		st.DivergeGroups = make(map[string]DivergeGroupState)
	}
	for index, raw := range candidates {
		parentAddr := strings.TrimSpace(raw.NodeAddr)
		candidateID := strings.TrimSpace(raw.CandidateID)
		if parentAddr == "" {
			return fmt.Errorf("run: diverge candidate %d is missing node_addr", index)
		}
		if candidateID == "" {
			return fmt.Errorf("run: diverge candidate %d is missing candidate_id", index)
		}
		parent := st.Nodes[parentAddr]
		if parent == nil {
			return fmt.Errorf("run: diverge node %q not found", parentAddr)
		}
		if parent.Kind != "worker" {
			return fmt.Errorf("run: diverge node %q must be a worker, got %q", parentAddr, parent.Kind)
		}
		parentCanon := strings.TrimSpace(parent.CanonicalAddress)
		if parentCanon == "" {
			parentCanon = parentAddr
		}
		group := st.DivergeGroups[parentCanon]
		group.ParentAddr = parentCanon
		for _, existing := range group.Candidates {
			if strings.TrimSpace(existing.CandidateID) == candidateID {
				return fmt.Errorf("run: duplicate diverge candidate %q for node %q", candidateID, parentCanon)
			}
		}
		group.Candidates = append(group.Candidates, DivergeCandidateSpec{
			NodeAddr: parentCanon, CandidateID: candidateID, Priority: raw.Priority,
		})
		st.DivergeGroups[parentCanon] = group
		ensureDivergeCandidateRecord(st, parent, DivergeCandidateSpec{
			NodeAddr: parentCanon, CandidateID: candidateID, Priority: raw.Priority,
		})
	}
	return nil
}

// ensureDivergeCandidateRecord returns the isolated record for one candidate branch.
func ensureDivergeCandidateRecord(
	st *persistedRunState,
	parent *nodeStateRecord,
	candidate DivergeCandidateSpec,
) *nodeStateRecord {
	if st == nil || parent == nil {
		return nil
	}
	parentCanon := strings.TrimSpace(parent.CanonicalAddress)
	if parentCanon == "" {
		parentCanon = strings.TrimSpace(parent.Address)
	}
	addr := divergeCandidateAddr(parentCanon, candidate.CandidateID)
	if existing := st.Nodes[addr]; existing != nil {
		return existing
	}
	epoch := parent.CurrentEpoch
	if epoch == 0 {
		epoch = 1
	}
	rec := &nodeStateRecord{
		Address:          addr,
		CanonicalAddress: addr,
		Kind:             divergeCandidateKind,
		Status:           StatusPending,
		CurrentEpoch:     epoch,
		RepoURL:          parent.RepoURL,
		BasedSource:      parent.BasedSource,
		BaseSHA:          parent.BaseSHA,
		WorkBranch:       gitx.WorkBranchName(runBranchNamespaces, st.RunID, addr),
	}
	st.Nodes[addr] = rec
	return rec
}

// copyDivergeParentResolution copies the baseline/anchor resolution computed on the probe record.
func copyDivergeParentResolution(dst, src *nodeStateRecord) {
	if dst == nil || src == nil {
		return
	}
	dst.RepoURL = src.RepoURL
	dst.BasedSource = src.BasedSource
	dst.BaseSHA = src.BaseSHA
	dst.WorkBranch = src.WorkBranch
	dst.CurrentEpoch = src.CurrentEpoch
	dst.BaseAnchorRef = src.BaseAnchorRef
	dst.BaseAnchorSHA = src.BaseAnchorSHA
	dst.BaseAnchorPublished = src.BaseAnchorPublished
	dst.BaseAnchorExpectedOldSHA = src.BaseAnchorExpectedOldSHA
	dst.BasePairPinned = src.BasePairPinned
	dst.PendingGitOp = src.PendingGitOp
}

// divergeCandidateAction builds one isolated candidate dispatch from the prepared parent action.
func (a *RunActor) divergeCandidateAction(
	st *persistedRunState,
	parent *nodeStateRecord,
	candRec *nodeStateRecord,
	spec DivergeCandidateSpec,
	base dispatchNodeAction,
) dispatchNodeAction {
	reqCopy := *base.req
	reqCopy.NodeAddr = candRec.CanonicalAddress
	reqCopy.ProtectedSources = slices.Clone(base.req.ProtectedSources)
	generation := nibNodeGeneration(candRec)
	parentCanon := strings.TrimSpace(parent.CanonicalAddress)
	if parentCanon == "" {
		parentCanon = strings.TrimSpace(parent.Address)
	}
	taskID := model.TaskID(nibDivergeCandidateOwner(st.RunID, parentCanon, spec.CandidateID), generation)
	prepareNibWorkerIdentity(candRec, taskID, generation, a.nibClock())
	action := dispatchNodeAction{
		canonAddr:      candRec.CanonicalAddress,
		taskID:         taskID,
		candidateID:    strings.TrimSpace(spec.CandidateID),
		req:            &reqCopy,
		generation:     generation,
		controlVersion: candRec.ControlVersion,
		epoch:          candRec.CurrentEpoch,
		reauthorize:    !candRec.ReauthorizedAt.IsZero(),
	}
	if prepareNibWorkerResume(candRec, &action) {
		return action
	}
	candRec.SubmitUnconfirmed = true
	return action
}

// reconcileDivergeGroupsLocked settles every Diverge group whose candidates are terminal.
func (a *RunActor) reconcileDivergeGroupsLocked(st *persistedRunState, res *reconcilePlanResult) {
	if st == nil || res == nil || len(st.DivergeGroups) == 0 {
		return
	}
	parents := make([]string, 0, len(st.DivergeGroups))
	for parent := range st.DivergeGroups {
		parents = append(parents, parent)
	}
	slices.Sort(parents)
	for _, parentAddr := range parents {
		group := st.DivergeGroups[parentAddr]
		parent := st.Nodes[parentAddr]
		if parent == nil || parent.Status == StatusSucceeded || parent.Status == StatusFailed {
			continue
		}
		results, settled := collectDivergeResults(st, group)
		if !settled || len(results) == 0 {
			continue
		}
		a.finishDivergeGroupLocked(st, parent, group, results)
		res.mutated = true
	}
}

func collectDivergeResults(st *persistedRunState, group DivergeGroupState) ([]DivergeCandidateResult, bool) {
	results := make([]DivergeCandidateResult, 0, len(group.Candidates))
	for _, spec := range group.Candidates {
		rec := st.Nodes[divergeCandidateAddr(group.ParentAddr, spec.CandidateID)]
		if !divergeCandidateSettled(rec) {
			return nil, false
		}
		results = append(results, DivergeCandidateResult{
			CandidateID: strings.TrimSpace(spec.CandidateID),
			Owner:       nibDivergeCandidateOwner(st.RunID, group.ParentAddr, spec.CandidateID),
			TaskID:      rec.TaskID,
			Generation:  nibNodeGeneration(rec),
			Priority:    spec.Priority,
			Status:      divergeCandidateTaskStatus(rec),
			CommitSHA:   strings.TrimSpace(rec.CommitSHA),
			FinishedAt:  rec.TerminalFinishedAt,
		})
	}
	return results, true
}

func divergeCandidateSettled(rec *nodeStateRecord) bool {
	if rec == nil {
		return false
	}
	if rec.ResultUnknown {
		return true
	}
	generation := nibNodeGeneration(rec)
	if rec.TerminalAdoptedGen != generation || rec.TerminalAckPending {
		return false
	}
	switch rec.Status {
	case StatusFailed:
		return true
	case StatusSucceeded:
		return strings.TrimSpace(rec.CommitSHA) != ""
	default:
		return false
	}
}

func divergeCandidateTaskStatus(rec *nodeStateRecord) model.TaskStatus {
	if rec != nil && rec.Status == StatusSucceeded {
		return model.TaskStatusSucceeded
	}
	return model.TaskStatusFailed
}

func (a *RunActor) finishDivergeGroupLocked(
	st *persistedRunState,
	parent *nodeStateRecord,
	group DivergeGroupState,
	results []DivergeCandidateResult,
) {
	best, ok := SelectBestDivergeCandidate(results)
	if !ok {
		a.markDivergeGroupFailedLocked(st, parent, group)
		return
	}
	winner := st.Nodes[divergeCandidateAddr(group.ParentAddr, best.CandidateID)]
	applyDivergeWinnerLocked(parent, best, winner)
	ApplyBestDivergePromotion(st, parent, results)
	_ = a.armPublicationForSuccess(st, parent)
}

func applyDivergeWinnerLocked(parent *nodeStateRecord, best DivergeCandidateResult, winner *nodeStateRecord) {
	if parent == nil {
		return
	}
	parent.Status = StatusSucceeded
	parent.ErrorMessage = ""
	parent.CommitSHA = strings.TrimSpace(best.CommitSHA)
	if winner == nil {
		return
	}
	if winner.Result != nil {
		result := *winner.Result
		parent.Result = &result
	}
	parent.Artifacts = slices.Clone(winner.Artifacts)
	parent.CandidateBranch = winner.CandidateBranch
}

func (a *RunActor) markDivergeGroupFailedLocked(
	st *persistedRunState,
	parent *nodeStateRecord,
	group DivergeGroupState,
) {
	if st == nil || parent == nil {
		return
	}
	reason := divergeGroupFailureReason(st, group)
	parent.Status = StatusFailed
	parent.ErrorMessage = reason
	if !st.ManualPaused && st.Status == RunStatusRunning {
		st.Status = RunStatusFailed
		st.ErrorMessage = fmt.Sprintf("node %s failed: %s", parent.CanonicalAddress, reason)
	}
}

func divergeGroupFailureReason(st *persistedRunState, group DivergeGroupState) string {
	reasons := make([]string, 0, len(group.Candidates))
	for _, spec := range group.Candidates {
		rec := st.Nodes[divergeCandidateAddr(group.ParentAddr, spec.CandidateID)]
		if rec == nil {
			continue
		}
		message := strings.TrimSpace(rec.ErrorMessage)
		if message == "" {
			message = "produced no committable result"
		}
		reasons = append(reasons, spec.CandidateID+": "+message)
	}
	if len(reasons) == 0 {
		return "all diverge candidates failed"
	}
	return "all diverge candidates failed: " + strings.Join(reasons, "; ")
}

func resetDivergeParentForRedispatchLocked(st *persistedRunState, candidate *nodeStateRecord) {
	if st == nil || candidate == nil {
		return
	}
	for parentAddr, group := range st.DivergeGroups {
		for _, spec := range group.Candidates {
			if divergeCandidateAddr(parentAddr, spec.CandidateID) != candidate.CanonicalAddress {
				continue
			}
			parent := st.Nodes[parentAddr]
			if parent != nil && parent.Status == StatusFailed {
				parent.Status = StatusPending
				parent.ErrorMessage = ""
			}
			if !st.ManualPaused && st.Status == RunStatusFailed {
				st.Status = RunStatusRunning
				st.ErrorMessage = ""
			}
			return
		}
	}
}
