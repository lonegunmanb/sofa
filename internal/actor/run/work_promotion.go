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
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"golang.org/x/sync/errgroup"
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
		if rec == nil || !isNibWorkPromotionKind(rec) {
			continue
		}
		if err := a.planOneWorkPromotionLocked(st, rec, now, async, res); err != nil {
			return err
		}
		if rec.WorkPromotionPending && workPromotionPublished(st, rec) {
			rec.WorkPromotionPending = false
			rec.Status = node.StatusSucceeded
			rec.ErrorMessage = ""
			res.mutated = true
		}
	}
	return nil
}

// planOneWorkPromotionLocked advances at most one step of a single worker's promotion.
func (a *RunActor) planOneWorkPromotionLocked(st *persistedRunState, rec *nodeStateRecord, now time.Time, async bool, res *reconcilePlanResult) error {
	// A host whose own work finished keeps RUNNING while its after chain drains; its work
	// commit must still be promoted so those steps (and downstream consumers) can start.
	workDone := rec.Status == node.StatusSucceeded ||
		rec.WorkPromotionPending ||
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
	if promo.LastError != "" && now.Sub(promo.StartedAt) < gitOpInFlightGrace {
		st.WorkPromotions[key] = promo
		return nil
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
			if recordErr := a.recordWorkPromotionError(ctx, rec.repoURL, rec.targetRef, "", err, false); recordErr != nil {
				return recordErr
			}
			continue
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
			if recordErr := a.recordWorkPromotionError(ctx, act.repoURL, act.targetRef, act.sha, err, true); recordErr != nil {
				return recordErr
			}
			continue
		}
		if err := a.foldWorkPromotionSuccess(ctx, act.repoURL, act.targetRef, act.sha); err != nil {
			return err
		}
	}
	return nil
}

// recordWorkPromotionError records a failed ref promotion without failing the run. The next
// reconcile re-plans from the durable ref-scoped record instead of losing the desired commit.
func (a *RunActor) recordWorkPromotionError(ctx context.Context, repoURL, targetRef, sha string, promoErr error, clearInFlight bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		return err
	}
	key := workPromotionKey(repoURL, targetRef)
	promo, ok := st.WorkPromotions[key]
	if !ok {
		promo = workPromotionRecord{RepoURL: repoURL, TargetRef: targetRef}
	}
	promo.RepoURL = repoURL
	promo.TargetRef = targetRef
	promo.LastError = promoErr.Error()
	promo.StartedAt = a.workPromotionNow()
	if clearInFlight && (sha == "" || promo.InFlightSHA == sha) {
		promo.InFlightSHA = ""
	}
	st.WorkPromotions[key] = promo
	if err := a.saveStateLocked(ctx, st); err != nil {
		return err
	}
	a.reconcileWake = true
	return nil
}

func (a *RunActor) workPromotionNow() time.Time {
	if a != nil && a.opts.Clock != nil {
		return a.opts.Clock().UTC()
	}
	return time.Now().UTC()
}

func isNibWorkPromotionKind(rec *nodeStateRecord) bool {
	return rec != nil && (rec.Kind == "worker" || rec.Kind == "serialized_worker")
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
		Status:           node.StatusPending,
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
		if parent == nil || parent.Status == node.StatusSucceeded || parent.Status == node.StatusFailed {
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
	case node.StatusFailed:
		return true
	case node.StatusSucceeded:
		return strings.TrimSpace(rec.CommitSHA) != ""
	default:
		return false
	}
}

func divergeCandidateTaskStatus(rec *nodeStateRecord) model.TaskStatus {
	if rec != nil && rec.Status == node.StatusSucceeded {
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
	parent.Status = node.StatusSucceeded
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
	parent.Status = node.StatusFailed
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
			if parent != nil && parent.Status == node.StatusFailed {
				parent.Status = node.StatusPending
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
