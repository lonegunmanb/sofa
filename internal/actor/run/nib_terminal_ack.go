package run

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	gitx "github.com/lonegunmanb/sofa/internal/git/substrate"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibartifact "github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/model"
)

const (
	nibResultUnknownPrefix  = "RESULT_UNKNOWN:"
	nibRunTerminalPinPrefix = "sofa.run.terminal:"
)

// ErrNibArtifactPinnerMissing fails closed when a terminal receipt carries artifacts
// but no sofa-owned pin boundary is configured to protect them before ACK.
var ErrNibArtifactPinnerMissing = fmt.Errorf("run: artifact pinner is required for terminal artifacts")

// RunArtifactPinner is the sofa-owned artifact pin boundary used before ACKing nib terminal
// receipts. It mirrors task.ArtifactPinner so tests can implement a minimal recording fake.
type RunArtifactPinner interface {
	PinArtifacts(ctx context.Context, pin task.ArtifactPin) error
	UnpinArtifacts(ctx context.Context, holder string) error
}

// pinStoreArtifactPinner adapts the shared nib artifact pin registry to the RunActor
// terminal-adoption boundary using upper control-plane (business) pins.
type pinStoreArtifactPinner struct {
	store nibartifact.PinStore
}

func (p pinStoreArtifactPinner) PinArtifacts(ctx context.Context, pin task.ArtifactPin) error {
	if p.store == nil {
		return ErrNibArtifactPinnerMissing
	}
	keys := make([]string, 0, len(pin.Refs))
	for _, ref := range pin.Refs {
		if key := strings.TrimSpace(ref.BlobKey); key != "" {
			keys = append(keys, key)
		}
	}
	return p.store.Pin(ctx, nibartifact.Pin{
		Holder:     pin.Holder,
		Scope:      nibartifact.PinScopeBusiness,
		TaskID:     pin.TaskID,
		Generation: pin.Generation,
		BlobKeys:   keys,
		CreatedAt:  pin.PinnedAt,
	})
}

func (p pinStoreArtifactPinner) UnpinArtifacts(ctx context.Context, holder string) error {
	if p.store == nil {
		return ErrNibArtifactPinnerMissing
	}
	return p.store.Unpin(ctx, holder)
}

// NewRunArtifactPinner returns the production sofa-owned terminal pin boundary backed by store.
func NewRunArtifactPinner(store nibartifact.PinStore) RunArtifactPinner {
	if store == nil {
		return nil
	}
	return pinStoreArtifactPinner{store: store}
}

// nibResultHorizon is the safe cutoff inside nib's unacknowledged terminal receipt retention.
func nibResultHorizon() time.Duration {
	return task.UnackedTerminalRetention - 2*task.MaxClockSkew
}

// nibResultUnknownAt reports whether a missing nib task must fail closed as RESULT_UNKNOWN.
func nibResultUnknownAt(issuedAt, occurredAt time.Time) bool {
	if issuedAt.IsZero() || occurredAt.IsZero() || !occurredAt.After(issuedAt) {
		return false
	}
	return occurredAt.Sub(issuedAt) >= nibResultHorizon()
}

// nibResultUnknownMessage renders the deterministic RESULT_UNKNOWN failure message.
func nibResultUnknownMessage(reason string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nibResultUnknownPrefix + " task result is no longer knowable"
	}
	return nibResultUnknownPrefix + " " + reason
}

// nibRunTerminalPinHolder returns the deterministic sofa-owned artifact pin holder.
func nibRunTerminalPinHolder(runID, nodeAddr, taskID string, generation uint64) string {
	return fmt.Sprintf("%s%s:%s:%s:%d", nibRunTerminalPinPrefix, strings.TrimSpace(runID),
		strings.TrimSpace(nodeAddr), strings.TrimSpace(taskID), generation)
}

// nibMissingTaskDecision distinguishes safe reauthorization from fail-closed RESULT_UNKNOWN.
type nibMissingTaskDecision int

const (
	nibMissingTaskReauthorize nibMissingTaskDecision = iota
	nibMissingTaskResultUnknown
)

func classifyNibMissingTask(issuedAt, now time.Time) nibMissingTaskDecision {
	if nibResultUnknownAt(issuedAt, now) {
		return nibMissingTaskResultUnknown
	}
	return nibMissingTaskReauthorize
}

// nibTaskMissing reports an authoritative absence from nib (HTTP 404 or Found=false).
func nibTaskMissing(resp *task.GetTaskResp, err error) bool {
	if isNibTaskNotFound(err) {
		return true
	}
	return err == nil && resp != nil && !resp.Found
}

// nibTerminalAdoption is the pure input of the three-step terminal adoption sequence.
type nibTerminalAdoption struct {
	RunID         string
	NodeAddr      string
	TaskID        string
	Generation    uint64
	Attempt       uint64
	Status        model.TaskStatus
	OutcomeDigest string
	ArtifactRefs  []model.ArtifactRef
	FinishedAt    time.Time
	FailureReport string
	PinRequired   bool
	// CheckpointRefs carries the lineage-scoped checkpoint references observed on the live task
	// snapshot so they are persisted on the run before the terminal receipt is released.
	CheckpointRefs []task.CheckpointRef
}

type nibTerminalPersistFunc func(context.Context, nibTerminalAdoption) error
type nibTerminalAckFunc func(context.Context, string, uint64, time.Time) (*task.AckTaskTerminalResp, error)

type nibTerminalAdoptionKey struct {
	canonAddr  string
	taskID     string
	generation uint64
}

// withNibTerminalAdoption serializes terminal adoption and ACK for one task identity.
// Duplicate notifications wait for the in-flight owner and then re-enter the normal
// idempotency checks, so a settled receipt is observed without a second side effect.
func (a *RunActor) withNibTerminalAdoption(
	ctx context.Context,
	check nibTerminalCheck,
	fn func() (bool, error),
) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	key := nibTerminalAdoptionKey{
		canonAddr:  check.canonAddr,
		taskID:     check.taskID,
		generation: check.generation,
	}
	for {
		done := make(chan struct{})
		actual, loaded := a.nibTerminalAdoptions.LoadOrStore(key, done)
		if loaded {
			select {
			case <-actual.(chan struct{}):
				continue
			case <-ctx.Done():
				return false, ctx.Err()
			}
		}
		return a.runNibTerminalAdoption(key, done, fn)
	}
}

func (a *RunActor) runNibTerminalAdoption(
	key nibTerminalAdoptionKey,
	done chan struct{},
	fn func() (bool, error),
) (bool, error) {
	defer func() {
		a.nibTerminalAdoptions.Delete(key)
		close(done)
	}()
	return fn()
}

// nibTerminalAdopter enforces Iron Rule 6: pin artifacts, persist upper state, then ACK.
type nibTerminalAdopter struct {
	pinner  RunArtifactPinner
	persist nibTerminalPersistFunc
	ack     nibTerminalAckFunc
	clock   func() time.Time
}

func (d *nibTerminalAdopter) now() time.Time {
	if d != nil && d.clock != nil {
		return d.clock().UTC()
	}
	return time.Now().UTC()
}

// Adopt runs pin -> persist -> ACK and stops before the next step on any failure.
func (d *nibTerminalAdopter) Adopt(ctx context.Context, a nibTerminalAdoption) error {
	if err := d.pinArtifacts(ctx, a); err != nil {
		return err
	}
	if d.persist != nil {
		if err := d.persist(ctx, a); err != nil {
			return fmt.Errorf("run: persist nib terminal adoption: %w", err)
		}
	}
	return d.ackTerminal(ctx, a)
}

func (d *nibTerminalAdopter) pinArtifacts(ctx context.Context, a nibTerminalAdoption) error {
	if !a.PinRequired || len(a.ArtifactRefs) == 0 {
		return nil
	}
	if d.pinner == nil {
		return ErrNibArtifactPinnerMissing
	}
	pin := task.ArtifactPin{
		Holder:     nibRunTerminalPinHolder(a.RunID, a.NodeAddr, a.TaskID, a.Generation),
		TaskID:     a.TaskID,
		Generation: a.Generation,
		Refs:       slices.Clone(a.ArtifactRefs),
		PinnedAt:   d.now(),
	}
	if err := d.pinner.PinArtifacts(ctx, pin); err != nil {
		return fmt.Errorf("run: pin nib terminal artifacts: %w", err)
	}
	return nil
}

func (d *nibTerminalAdopter) ackTerminal(ctx context.Context, a nibTerminalAdoption) error {
	if d.ack == nil {
		return ErrNibTaskClientMissing
	}
	resp, err := d.ack(ctx, a.TaskID, a.Generation, d.now())
	if err != nil {
		return fmt.Errorf("run: ack nib terminal %s: %w", a.TaskID, err)
	}
	if resp == nil || !resp.Accepted {
		reason := "empty AckTaskTerminal response"
		if resp != nil && strings.TrimSpace(resp.Reason) != "" {
			reason = resp.Reason
		}
		return fmt.Errorf("run: ack nib terminal %s rejected: %s", a.TaskID, reason)
	}
	return nil
}

// nibTerminalCheck is one out-of-lock GetTask observation planned during reconcile.
type nibTerminalCheck struct {
	canonAddr  string
	taskID     string
	generation uint64
	issuedAt   time.Time
}

// planNibTerminalChecksLocked schedules GetTask observations for active nib tasks.
func (a *RunActor) planNibTerminalChecksLocked(st *persistedRunState, res *reconcilePlanResult) {
	if st == nil || res == nil || st.ManualPaused {
		return
	}
	canons := make([]string, 0, len(st.Nodes))
	for canon := range st.Nodes {
		canons = append(canons, canon)
	}
	sort.Strings(canons)
	for _, canon := range canons {
		rec := st.Nodes[canon]
		if rec == nil || strings.TrimSpace(rec.TaskID) == "" || rec.ResultUnknown {
			continue
		}
		if !nibTerminalCheckStatus(rec) {
			continue
		}
		res.nibTerminalChecks = append(res.nibTerminalChecks, nibTerminalCheck{
			canonAddr:  canon,
			taskID:     rec.TaskID,
			generation: nibNodeGeneration(rec),
			issuedAt:   rec.IssuedAt,
		})
	}
}

func nibTerminalCheckStatus(rec *nodeStateRecord) bool {
	if rec == nil {
		return false
	}
	switch rec.Status {
	case StatusQueuedSlot, StatusRunning:
		return true
	case StatusPending:
		return rec.SubmitUnconfirmed || rec.ResumeInFlight || rec.TerminalAckPending
	case StatusSucceeded, StatusFailed:
		return rec.TerminalAckPending || rec.TerminalAdoptedGen != nibNodeGeneration(rec)
	default:
		return rec.TerminalAckPending
	}
}

// nibRetryPendingAck re-sends only the final ACK step after a crash past persistence.
func (a *RunActor) nibRetryPendingAck(ctx context.Context, bridge *NibTaskBridge, check nibTerminalCheck) (bool, error) {
	return a.withNibTerminalAdoption(ctx, check, func() (bool, error) {
		return a.nibRetryPendingAckLocked(ctx, bridge, check)
	})
}

func (a *RunActor) nibRetryPendingAckLocked(ctx context.Context, bridge *NibTaskBridge, check nibTerminalCheck) (bool, error) {
	a.mu.Lock()
	cur, ok, err := a.loadStateLocked(ctx)
	if err != nil || !ok {
		a.mu.Unlock()
		return false, err
	}
	rec := cur.Nodes[check.canonAddr]
	pending := rec != nil && rec.TaskID == check.taskID && nibNodeGeneration(rec) == check.generation &&
		rec.TerminalAckPending && rec.TerminalAdoptedGen == check.generation
	a.mu.Unlock()
	if !pending {
		return false, nil
	}
	adopter := a.nibTerminalAdopter(bridge)
	adoption := nibTerminalAdoption{RunID: cur.RunID, NodeAddr: check.canonAddr, TaskID: check.taskID, Generation: check.generation}
	if err := adopter.ackTerminal(ctx, adoption); err != nil {
		return true, err
	}
	return true, a.markNibTerminalAcked(ctx, check.taskID, check.generation)
}

func (a *RunActor) nibTerminalAdopter(bridge *NibTaskBridge) *nibTerminalAdopter {
	return &nibTerminalAdopter{
		pinner:  a.opts.ArtifactPinner,
		persist: a.persistNibTerminalAdoption,
		ack:     bridge.AckTaskTerminal,
		clock:   a.nibClock,
	}
}

func (a *RunActor) nibClock() time.Time {
	if a.opts.Clock != nil {
		return a.opts.Clock().UTC()
	}
	return time.Now().UTC()
}

// reconcileNibTerminalCheck performs one GetTask observation and adopts/reauthorizes as needed.
func (a *RunActor) reconcileNibTerminalCheck(ctx context.Context, bridge *NibTaskBridge, check nibTerminalCheck) (bool, error) {
	if retried, err := a.nibRetryPendingAck(ctx, bridge, check); retried || err != nil {
		return retried, err
	}
	resp, err := bridge.GetTask(ctx, check.taskID, check.generation)
	if nibTaskMissing(resp, err) {
		return a.handleNibTaskMissing(ctx, check)
	}
	if err == nil && resp != nil && resp.Terminal != nil {
		return a.adoptNibTerminalReceipt(ctx, bridge, check, resp)
	}
	return false, nil
}

// applyNibTerminalChecks runs the planned out-of-lock terminal observations in plan order.
func (a *RunActor) applyNibTerminalChecks(ctx context.Context, checks []nibTerminalCheck) error {
	bridge := a.nibBridge()
	if bridge == nil {
		return nil
	}
	for _, check := range checks {
		changed, err := a.reconcileNibTerminalCheck(ctx, bridge, check)
		if err != nil {
			return err
		}
		if changed {
			a.mu.Lock()
			a.reconcileWake = true
			a.mu.Unlock()
		}
	}
	return nil
}

func (a *RunActor) handleNibTaskMissing(ctx context.Context, check nibTerminalCheck) (bool, error) {
	if classifyNibMissingTask(check.issuedAt, a.nibClock()) == nibMissingTaskResultUnknown {
		return true, a.markNibResultUnknown(ctx, check, "task missing after the seven-day retention window")
	}
	return true, a.resetNibTaskForReauthorize(ctx, check)
}

func (a *RunActor) markNibResultUnknown(ctx context.Context, check nibTerminalCheck, reason string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok, err := a.loadStateLocked(ctx)
	if err != nil || !ok {
		return err
	}
	rec := cur.Nodes[check.canonAddr]
	if rec == nil || rec.TaskID != check.taskID || nibNodeGeneration(rec) != check.generation {
		return nil
	}
	msg := nibResultUnknownMessage(reason)
	rec.Status = StatusFailed
	rec.ResultUnknown = true
	rec.ErrorMessage = msg
	rec.SubmitUnconfirmed = false
	rec.ResumeInFlight = false
	rec.TerminalAckPending = false
	if !isDivergeCandidateRecord(rec) && !cur.ManualPaused && cur.Status == RunStatusRunning {
		cur.Status = RunStatusFailed
		cur.ErrorMessage = fmt.Sprintf("node %s failed: %s", check.canonAddr, msg)
	}
	return a.saveStateLocked(ctx, cur)
}

func (a *RunActor) resetNibTaskForReauthorize(ctx context.Context, check nibTerminalCheck) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok, err := a.loadStateLocked(ctx)
	if err != nil || !ok {
		return err
	}
	rec := cur.Nodes[check.canonAddr]
	if rec == nil || rec.TaskID != check.taskID || nibNodeGeneration(rec) != check.generation ||
		rec.TerminalAckPending || rec.ResultUnknown {
		return nil
	}
	rec.Status = StatusPending
	rec.SubmitUnconfirmed = false
	rec.ResumeInFlight = false
	rec.ReauthorizedAt = a.nibClock()
	rec.ErrorMessage = ""
	if isDivergeCandidateRecord(rec) {
		resetDivergeParentForRedispatchLocked(&cur, rec)
	}
	a.reconcileWake = true
	return a.saveStateLocked(ctx, cur)
}

func (a *RunActor) adoptNibTerminalReceipt(ctx context.Context, bridge *NibTaskBridge, check nibTerminalCheck, resp *task.GetTaskResp) (bool, error) {
	return a.withNibTerminalAdoption(ctx, check, func() (bool, error) {
		return a.adoptNibTerminalReceiptLocked(ctx, bridge, check, resp)
	})
}

func (a *RunActor) adoptNibTerminalReceiptLocked(ctx context.Context, bridge *NibTaskBridge, check nibTerminalCheck, resp *task.GetTaskResp) (bool, error) {
	receipt := resp.Terminal
	if receipt == nil || receipt.TaskID != check.taskID || receipt.Generation != check.generation {
		return false, nil
	}
	rec := a.nodeSnapshot(check.canonAddr)
	if rec == nil || rec.TaskID != check.taskID || nibNodeGeneration(rec) != check.generation || rec.ResultUnknown {
		return false, nil
	}
	if rec.TerminalAdoptedGen == check.generation && !rec.TerminalAckPending {
		return false, nil
	}
	if rec.TerminalAckPending && rec.TerminalAdoptedGen == check.generation {
		if err := a.nibTerminalAdopter(bridge).ackTerminal(ctx, nibTerminalAdoption{
			TaskID: check.taskID, Generation: check.generation,
		}); err != nil {
			return false, err
		}
		return true, a.markNibTerminalAcked(ctx, check.taskID, check.generation)
	}
	adoption := nibTerminalAdoption{
		RunID: a.ID(), NodeAddr: check.canonAddr, TaskID: check.taskID,
		Generation: check.generation, Attempt: resp.Attempt, Status: receipt.Status,
		OutcomeDigest: receipt.OutcomeDigest, ArtifactRefs: slices.Clone(receipt.ArtifactRefs),
		FinishedAt: receipt.FinishedAt, FailureReport: nibTerminalFailureReport(receipt, resp.Reason),
		PinRequired:    len(receipt.ArtifactRefs) > 0,
		CheckpointRefs: lineageCheckpointRefsFromTask(resp),
	}
	if err := a.nibTerminalAdopter(bridge).Adopt(ctx, adoption); err != nil {
		return true, err
	}
	return true, a.markNibTerminalAcked(ctx, check.taskID, check.generation)
}

func nibTerminalFailureReport(receipt *task.TerminalReceipt, reason string) string {
	if receipt != nil {
		if message := strings.TrimSpace(receipt.ErrorMessage); message != "" {
			return message
		}
	}
	return strings.TrimSpace(reason)
}

func (a *RunActor) nodeSnapshot(canon string) *nodeStateRecord {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok, _ := a.loadStateLocked(context.Background())
	if !ok || cur.Nodes[canon] == nil {
		return nil
	}
	cp := *cur.Nodes[canon]
	return &cp
}

// persistNibTerminalAdoption atomically records the adopted terminal result before ACK.
func (a *RunActor) persistNibTerminalAdoption(ctx context.Context, ad nibTerminalAdoption) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok, err := a.loadStateLocked(ctx)
	if err != nil || !ok {
		return err
	}
	rec := cur.Nodes[ad.NodeAddr]
	if rec == nil || rec.TaskID != ad.TaskID || nibNodeGeneration(rec) != ad.Generation {
		return nil
	}
	applyNibTerminalAdoptionLocked(&cur, rec, ad)
	return a.saveStateLocked(ctx, cur)
}

// lineageCheckpointRefsFromTask captures the task snapshot's newest-first deduplicated
// checkpoint lineage so it survives normal nib terminal retention expiry on the run.
func lineageCheckpointRefsFromTask(resp *task.GetTaskResp) []task.CheckpointRef {
	if resp == nil {
		return nil
	}
	refs := make([]task.CheckpointRef, 0, len(resp.CheckpointHistory)+1)
	if resp.CheckpointSeq != 0 || strings.TrimSpace(resp.CheckpointBlobKey) != "" {
		refs = append(refs, task.CheckpointRef{
			Seq: resp.CheckpointSeq, BlobKey: resp.CheckpointBlobKey, OutcomeDigest: resp.CheckpointDigest,
		})
	}
	refs = append(refs, resp.CheckpointHistory...)
	sort.SliceStable(refs, func(i, j int) bool { return refs[i].Seq > refs[j].Seq })
	seen := make(map[string]struct{}, len(refs))
	out := refs[:0]
	for _, ref := range refs {
		if strings.TrimSpace(ref.BlobKey) == "" && strings.TrimSpace(ref.OutcomeDigest) == "" {
			continue
		}
		key := ref.BlobKey + "|" + ref.OutcomeDigest
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, ref)
	}
	return out
}

func applyNibTerminalAdoptionLocked(cur *persistedRunState, rec *nodeStateRecord, ad nibTerminalAdoption) {
	if len(ad.CheckpointRefs) > 0 {
		rec.LineageCheckpoints = append([]task.CheckpointRef(nil), ad.CheckpointRefs...)
	}
	if rec.ForceAccepted && (rec.Status == StatusSucceeded || rec.ForceAcceptPending) {
		// An operator force-accepted this node's checkpoint; a late failed task terminal receipt
		// must never undo that decision or clear the pending work-ref promotion confirmation.
		rec.ResultUnknown = false
		rec.SubmitUnconfirmed = false
		rec.ResumeInFlight = false
		rec.TerminalAdoptedGen = ad.Generation
		rec.TerminalAckPending = true
		rec.TerminalFinishedAt = ad.FinishedAt
		rec.TerminalOutcomeDigest = ad.OutcomeDigest
		return
	}
	rec.ResultUnknown = false
	rec.TerminalAckPending = true
	rec.TerminalAdoptedGen = ad.Generation
	rec.TerminalFinishedAt = ad.FinishedAt
	rec.TerminalOutcomeDigest = ad.OutcomeDigest
	rec.SubmitUnconfirmed = false
	rec.ResumeInFlight = false
	rec.WorkPromotionPending = false
	if len(ad.ArtifactRefs) > 0 {
		rec.TerminalArtifactPin = nibRunTerminalPinHolder(cur.RunID, ad.NodeAddr, ad.TaskID, ad.Generation)
		published := PublishedArtifactsFromRefs(ad.ArtifactRefs)
		if len(published) > 0 {
			if len(rec.Artifacts) == 0 {
				rec.Artifacts = published
			}
			if cur.PublishedArtifacts == nil {
				cur.PublishedArtifacts = make(map[string]nibartifact.PublishedArtifact, len(published))
			}
			for _, art := range published {
				cur.PublishedArtifacts[art.ID] = art
			}
		}
	}
	switch ad.Status {
	case model.TaskStatusSucceeded:
		if shouldGateNibWorkPromotion(rec, ad) {
			candidate := gitx.CandidateBranchName(runBranchNamespaces, cur.RunID, rec.CanonicalAddress, rec.CurrentEpoch)
			rec.CandidateBranch = runner.AttemptScopedBranch(candidate, ad.Generation, ad.Attempt)
			rec.WorkBranch = gitx.WorkBranchName(runBranchNamespaces, cur.RunID, rec.CanonicalAddress)
			rec.CommitSHA = ""
			rec.WorkPromotionPending = true
			rec.Status = StatusRunning
		} else {
			rec.Status = StatusSucceeded
		}
		rec.ErrorMessage = ""
	case model.TaskStatusCanceled:
		rec.Status = StatusFailed
		rec.ErrorMessage = "nib task canceled"
	default:
		rec.Status = StatusFailed
		rec.ErrorMessage = strings.TrimSpace(ad.FailureReport)
		if rec.ErrorMessage == "" {
			rec.ErrorMessage = "nib task failed"
		}
	}
	if rec.Status == StatusFailed && !isDivergeCandidateRecord(rec) &&
		!cur.ManualPaused && cur.Status == RunStatusRunning {
		cur.Status = RunStatusFailed
		cur.ErrorMessage = fmt.Sprintf("node %s failed: %s", ad.NodeAddr, rec.ErrorMessage)
	}
}

// shouldGateNibWorkPromotion reports whether a nib-backed worker success must wait for its
// attempt-scoped candidate branch to be resolved and promoted onto the shared sofa/work ref.
// Attempt 0 is reserved for legacy node fakes and diverge candidates own a separate promotion path.
func shouldGateNibWorkPromotion(rec *nodeStateRecord, ad nibTerminalAdoption) bool {
	if rec == nil || rec.Kind != "worker" || isDivergeCandidateRecord(rec) || ad.Attempt == 0 {
		return false
	}
	return strings.TrimSpace(rec.RepoURL) != "" && strings.TrimSpace(rec.CanonicalAddress) != ""
}

// PublishedArtifactsFromRefs maps terminal receipt artifact references onto sofa's
// persisted published-artifact projection.
func PublishedArtifactsFromRefs(refs []model.ArtifactRef) []nibartifact.PublishedArtifact {
	out := make([]nibartifact.PublishedArtifact, 0, len(refs))
	for _, ref := range refs {
		name := strings.TrimSpace(ref.Name)
		blobKey := strings.TrimSpace(ref.BlobKey)
		if name == "" && blobKey == "" {
			continue
		}
		if name == "" {
			name = blobKey
		}
		out = append(out, nibartifact.PublishedArtifact{
			ID: name, Name: name, Type: ref.Type, RelPath: ref.RelPath,
			BlobKey: blobKey, SHA256: ref.Digest, SizeBytes: ref.SizeBytes,
		})
	}
	return out
}

func (a *RunActor) markNibTerminalAcked(ctx context.Context, taskID string, generation uint64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok, err := a.loadStateLocked(ctx)
	if err != nil || !ok {
		return err
	}
	for _, rec := range cur.Nodes {
		if rec != nil && rec.TaskID == taskID && nibNodeGeneration(rec) == generation &&
			rec.TerminalAdoptedGen == generation {
			rec.TerminalAckPending = false
		}
	}
	return a.saveStateLocked(ctx, cur)
}

// reauthorizeNibWorker submits one deterministic identity with a fresh issuance window.
func (b *NibTaskBridge) reauthorizeNibWorker(
	ctx context.Context,
	generation, epoch uint64,
	req *StartOrResumeReq,
	candidateID string,
) (*task.SubmitTaskResp, string, error) {
	spec, err := b.buildWorkerTaskSpec(generation, epoch, req, candidateID)
	if err != nil {
		return nil, "", err
	}
	issuedAt := b.clock().UTC()
	resp, err := b.ReauthorizeSubmit(ctx, spec, issuedAt)
	if err != nil {
		return nil, spec.TaskID, err
	}
	return resp, spec.TaskID, nil
}

// advanceNibTaskGenerationForRework moves a node onto a fresh deterministic nib identity.
// QC/arbitration/fallback/rework always increments Generation by exactly one and discards
// every generation-scoped control, issuance and terminal-adoption marker.
func advanceNibTaskGenerationForRework(rec *nodeStateRecord) {
	if rec == nil {
		return
	}
	rec.TaskID = ""
	rec.Generation = nibNodeGeneration(rec) + 1
	rec.ControlVersion = 0
	rec.IssuedAt = time.Time{}
	rec.ResultUnknown = false
	rec.TerminalAckPending = false
	rec.TerminalAdoptedGen = 0
	rec.TerminalFinishedAt = time.Time{}
	rec.TerminalOutcomeDigest = ""
	rec.TerminalArtifactPin = ""
	rec.ReauthorizedAt = time.Time{}
	rec.PendingDecisionID = ""
	rec.DecisionAnswered = false
	rec.SubmitUnconfirmed = false
	rec.ResumeInFlight = false
	rec.NibPaused = false
	rec.WorkPromotionPending = false
}

// bumpNibTaskGenerationIfOwned advances only records that have already entered nib.
func bumpNibTaskGenerationIfOwned(rec *nodeStateRecord) {
	if rec == nil {
		return
	}
	if rec.TaskID != "" || rec.Generation != 0 || !rec.IssuedAt.IsZero() {
		advanceNibTaskGenerationForRework(rec)
	}
}

// applyNibReworkAdvance is the nib-mode equivalent of AdvanceForRework: there is no NodeActor
// to bump an epoch, so sofa advances the source generation and resets it for redispatch.
func (a *RunActor) applyNibReworkAdvance(ctx context.Context, advance mergeReworkAdvanceAction) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok, err := a.loadStateLocked(ctx)
	if err != nil || !ok {
		return false
	}
	if isSerializedMergeSource(&cur, advance.sourceCanon) {
		plan, planned := planSerializedMergeReworkLocked(&cur, advance.mergeCanonAddr, advance.sourceCanon, advance.targetEpoch)
		if !planned || !applySerializedMergeReworkLocked(&cur, plan, plan.expectedEpoch) {
			return false
		}
	} else {
		if advance.mergeCanonAddr != "" && !applyMergeSourceEpochAdvancedLocked(
			&cur,
			advance.mergeCanonAddr,
			advance.sourceCanon,
			advance.targetEpoch,
			advance.targetEpoch,
		) {
			return false
		}
		rec := cur.Nodes[advance.sourceCanon]
		if rec == nil {
			return false
		}
		applyNibReworkSourceResetLocked(rec, advance)
	}
	if err := a.saveStateLocked(ctx, cur); err != nil {
		return false
	}
	a.reconcileWake = true
	return true
}

func applyNibReworkSourceResetLocked(rec *nodeStateRecord, advance mergeReworkAdvanceAction) {
	previousEpoch := rec.CurrentEpoch
	if rec.CurrentEpoch < advance.targetEpoch {
		rec.CurrentEpoch = advance.targetEpoch
	}
	carryWritablePathGrantsAcrossEpoch(rec, previousEpoch, rec.CurrentEpoch)
	if strings.TrimSpace(advance.basedSource) != "" {
		rec.BasedSource = advance.basedSource
	}
	if strings.TrimSpace(advance.baseSHA) != "" {
		rec.BaseSHA = advance.baseSHA
	}
	rec.Status = StatusPending
	rec.Result = nil
	rec.Artifacts = nil
	rec.CommitSHA = ""
	rec.CandidateBranch = ""
	rec.ErrorMessage = ""
	advanceNibTaskGenerationForRework(rec)
}

// ReconcileNibTerminalReceipts runs the production nib terminal receipt observation and
// adoption pass (GetTask -> pin artifacts -> persist upper state -> AckTaskTerminal) for every
// active task correlation in the Run's durable state, and latches SUCCEEDED once every DAG node
// has completed.
func (a *RunActor) ReconcileNibTerminalReceipts(ctx context.Context) error {
	a.settleExpiredCommittingDivergeAdmissions(ctx)
	var (
		cur    persistedRunState
		ok     bool
		err    error
		checks []nibTerminalCheck
	)
	func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		cur, ok, err = a.loadStateLocked(ctx)
		if err == nil && ok {
			active, fenceErr := a.divergeAdmissionFenceActiveLocked(ctx)
			if fenceErr != nil {
				err = fenceErr
			} else if active {
				err = divergeAdmissionFenceError(&ErrorMeta{
					RunID:        cur.RunID,
					ActualStatus: string(cur.Status),
					Retryable:    retryablePtr(true),
				})
			} else {
				var res reconcilePlanResult
				a.planNibTerminalChecksLocked(&cur, &res)
				checks = res.nibTerminalChecks
			}
		}
	}()
	if err != nil || !ok {
		return err
	}
	if len(checks) == 0 {
		return nil
	}
	if err := a.applyNibTerminalChecks(ctx, checks); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok, err = a.loadStateLocked(ctx)
	if err != nil || !ok {
		return err
	}
	if cur.Status == RunStatusRunning && !cur.ManualPaused && allDAGNodesSucceeded(&cur) {
		cur.Status = RunStatusSucceeded
		cur.ErrorMessage = ""
		return a.saveStateLocked(ctx, cur)
	}
	return nil
}
