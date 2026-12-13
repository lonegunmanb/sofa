package run

import (
	"context"
	"fmt"
	"strings"
	"time"

	"slices"

	"github.com/lonegunmanb/sofa/internal/git/substrate"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	nibexecutor "github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

// Work promotion Git operations. They are separate from the base-anchor op because their durable
// intent lives in the ref-keyed WorkPromotions record, not in the node's BaseAnchor* fields.
const (
	// GitOpPublishWorkPromotion pushes the authoritative commit of a node to its shared work ref.
	GitOpPublishWorkPromotion GitOpKind = "PUBLISH_WORK_PROMOTION"
	// GitOpReconcileWorkPromotion resolves the remote tip of a shared work ref so a lost callback,
	// timeout or restart converges the local promotion ledger before the next push.
	GitOpReconcileWorkPromotion GitOpKind = "RECONCILE_WORK_PROMOTION"
)

// workPromotionRecord is the durable, ref-scoped state machine of one shared work ref. It is keyed
// by (normalized repo URL, target ref), never by node epoch.
type workPromotionRecord struct {
	RepoURL       string    `json:"repo_url"`
	TargetRef     string    `json:"target_ref"`
	DesiredSHA    string    `json:"desired_sha,omitempty"`
	InFlightSHA   string    `json:"in_flight_sha,omitempty"`
	PromotedSHA   string    `json:"promoted_sha,omitempty"`
	InFlightEpoch uint64    `json:"in_flight_epoch,omitempty"`
	StartedAt     time.Time `json:"started_at,omitempty"`
	LastError     string    `json:"last_error,omitempty"`
}

// workPromotionKey scopes a promotion to exactly one remote ref.
func workPromotionKey(repoURL, targetRef string) string {
	return gitx.NormalizeRepoURL(repoURL) + "\x00" + strings.TrimPrefix(targetRef, "refs/heads/")
}

func canonicalBranchName(branch string) string {
	return strings.TrimPrefix(strings.TrimSpace(branch), "refs/heads/")
}

func isWorkPromotionKind(kind GitOpKind) bool {
	return kind == GitOpPublishWorkPromotion || kind == GitOpReconcileWorkPromotion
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
func workPromotionPublished(st *persistedRunState, rec *nodeStateRecord) bool {
	if st == nil || rec == nil || strings.TrimSpace(rec.CommitSHA) == "" {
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
// intentionally not part of nibexecutor.GitAdapter so unrelated host-only fakes keep compiling.
type promotionCapableGit interface {
	AnchorBranchAtCommit(ctx context.Context, repoURL, commitSHA, targetBranch, expectedOldSHA string, auth nibexecutor.AuthConfig) error
	BranchContainsSHA(ctx context.Context, repoURL, remoteBranch, targetSHA string, auth nibexecutor.AuthConfig) (string, bool, error)
}

// workPromotionAction is one synchronous publication executed after the actor lock is released.
type workPromotionAction struct {
	repoURL        string
	targetRef      string
	sha            string
	expectedOldSHA string
	tokenRef       *string
	sshKeyRef      *string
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
		if rec == nil || rec.Kind != "worker" {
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
	workDone := rec.Status == node.StatusSucceeded ||
		(rec.Status == node.StatusRunning && rec.AfterChainArmed)
	if !workDone {
		return nil
	}
	desired := strings.TrimSpace(rec.CommitSHA)
	repoURL := strings.TrimSpace(rec.RepoURL)
	if desired == "" || repoURL == "" || !gitx.IsValidCommitSHA(desired) {
		return nil
	}
	targetRef := workPromotionRef(st, rec)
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
	if promo.PromotedSHA == desired && promo.InFlightSHA == "" {
		st.WorkPromotions[key] = promo
		return nil
	}
	if promo.InFlightSHA != "" {
		return a.reconcileInFlightPromotionLocked(st, rec, promo, key, repoURL, targetRef, now, async, res)
	}
	return a.launchWorkPromotionLocked(st, rec, promo, key, repoURL, targetRef, desired, now, async, res)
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
	if now.Sub(promo.StartedAt) < gitOpInFlightGrace {
		st.WorkPromotions[key] = promo
		return nil
	}
	// The push callback was lost (crash, timeout, restart). Reconcile the remote tip
	// against the ledger before any new promotion of this ref may launch.
	if async {
		tokenRef, sshKeyRef := findSourceCredentialRefs(st, repoURL)
		if a.queueGitTaskLocked(st, rec, GitOpReconcileWorkPromotion, repoURL, targetRef,
			promo.InFlightSHA, "", tokenRef, sshKeyRef, res) {
			promo.StartedAt = now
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
	epoch := rec.CurrentEpoch
	if epoch == 0 {
		epoch = 1
	}
	if existing, exists := ledger.Lookup(repoURL, targetRef); exists {
		if expectedOld == "" {
			expectedOld = existing.BaseSHA
		}
		if epoch <= existing.Epoch {
			epoch = existing.Epoch + 1
		}
	}
	if err := ledger.Register(repoURL, targetRef, desired, gitx.KindWorkBranch, rec.CanonicalAddress, epoch); err != nil {
		return fmt.Errorf("register work promotion %q: %w", targetRef, err)
	}
	st.Ledger = ledger.Snapshot()
	promo.InFlightSHA = desired
	promo.InFlightEpoch = rec.CurrentEpoch
	promo.StartedAt = now
	promo.LastError = ""
	st.WorkPromotions[key] = promo
	res.mutated = true

	tokenRef, sshKeyRef := findSourceCredentialRefs(st, repoURL)
	if async {
		a.queueGitTaskLocked(st, rec, GitOpPublishWorkPromotion, repoURL, targetRef, desired,
			expectedOld, tokenRef, sshKeyRef, res)
		return nil
	}
	res.promotions = append(res.promotions, workPromotionAction{
		repoURL: repoURL, targetRef: targetRef, sha: desired, expectedOldSHA: expectedOld,
		tokenRef: tokenRef, sshKeyRef: sshKeyRef,
	})
	return nil
}

// workPromotionReconcileAction is one synchronous ls-remote reconciliation.
type workPromotionReconcileAction struct {
	repoURL     string
	targetRef   string
	inFlightSHA string
}

// publishWorkPromotions executes the synchronous promotion actions and records the confirmed tips.
func (a *RunActor) publishWorkPromotions(ctx context.Context, actions []workPromotionAction, reconciles []workPromotionReconcileAction) error {
	if len(actions) == 0 && len(reconciles) == 0 {
		return nil
	}
	promoter, ok := a.opts.GitAdapter.(promotionCapableGit)
	if !ok {
		return fmt.Errorf("git adapter %T cannot publish work promotions", a.opts.GitAdapter)
	}
	for _, rec := range reconciles {
		stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
		tip, _, err := promoter.BranchContainsSHA(stepCtx, rec.repoURL, rec.targetRef, rec.inFlightSHA, nibexecutor.AuthConfig{})
		cancel()
		if err != nil {
			return fmt.Errorf("reconcile work promotion %s: %w", rec.targetRef, err)
		}
		if err := a.foldWorkPromotionReconcile(ctx, rec.repoURL, rec.targetRef, tip); err != nil {
			return err
		}
	}
	for _, act := range actions {
		auth, err := a.resolveWorkPromotionAuth(ctx, act.tokenRef, act.sshKeyRef)
		if err != nil {
			return err
		}
		stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
		err = promoter.AnchorBranchAtCommit(stepCtx, act.repoURL, act.sha, act.targetRef, act.expectedOldSHA, auth)
		cancel()
		if err != nil {
			return fmt.Errorf("promote %s to %s: %w", act.sha, act.targetRef, err)
		}
		if err := a.foldWorkPromotionSuccess(ctx, act.repoURL, act.targetRef, act.sha); err != nil {
			return err
		}
	}
	return nil
}

func (a *RunActor) resolveWorkPromotionAuth(ctx context.Context, tokenRef, sshKeyRef *string) (nibexecutor.AuthConfig, error) {
	auth := nibexecutor.AuthConfig{TokenRef: tokenRef, SSHKeyRef: sshKeyRef}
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

func (a *RunActor) foldWorkPromotionSuccess(ctx context.Context, repoURL, targetRef, sha string) error {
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
	}
	st.WorkPromotions[key] = promo
	if err := a.saveStateLocked(ctx, st); err != nil {
		return err
	}
	a.reconcileWake = true
	return nil
}

func (a *RunActor) foldWorkPromotionReconcile(ctx context.Context, repoURL, targetRef, tip string) error {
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
	st.WorkPromotions[key] = promo
	if err := a.saveStateLocked(ctx, st); err != nil {
		return err
	}
	a.reconcileWake = true
	return nil
}
