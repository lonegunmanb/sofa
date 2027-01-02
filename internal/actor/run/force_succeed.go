package run

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	gitx "github.com/lonegunmanb/sofa/internal/git/substrate"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/brand"
	nibcheckpoint "github.com/lonegunmanb/sofa/nib/checkpoint"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"github.com/lonegunmanb/sofa/nib/session"
)

// forceSucceedCheckpoint carries the validated latest checkpoint and its promoted commit SHA.
type forceSucceedCheckpoint struct {
	Ref                resumeCheckpointRef
	Record             checkpoint.CheckpointRecord
	CommitSHA          string
	GatekeeperVerified bool
	Artifacts          []artifact.PublishedArtifact
	ArtifactGeneration uint64
	ArtifactAttempt    uint64
}

type forceSucceedNodePrior struct {
	runID                string
	addr                 string
	taskID               string
	generation           uint64
	status               NodeStatus
	errMessage           string
	runStatus            RunStatus
	inheritedSeq         uint64
	inheritedDigest      string
	inheritedBlobKey     string
	lineage              []resumeCheckpointCandidate
	artifacts            []artifact.Artifact
	pendingCheckpointSHA string
	pendingArtifacts     []artifact.PublishedArtifact
}

func (p forceSucceedNodePrior) asResumePrior() resumeFailedNodePrior {
	return resumeFailedNodePrior{
		taskID:           p.taskID,
		generation:       p.generation,
		status:           p.status,
		errMessage:       p.errMessage,
		inheritedSeq:     p.inheritedSeq,
		inheritedDigest:  p.inheritedDigest,
		inheritedBlobKey: p.inheritedBlobKey,
	}
}

// lineageCandidatesFromRecord converts the run-persisted checkpoint lineages back into ordered
// candidates, newest first, so force-succeed still works after the nib terminal receipt expires.
func lineageCandidatesFromRecord(rec *nodeStateRecord) []resumeCheckpointCandidate {
	if rec == nil || len(rec.LineageCheckpoints) == 0 {
		return nil
	}
	refs := append([]task.CheckpointRef(nil), rec.LineageCheckpoints...)
	sort.SliceStable(refs, func(i, j int) bool { return refs[i].Seq > refs[j].Seq })
	out := make([]resumeCheckpointCandidate, 0, len(refs))
	seen := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		digest := strings.TrimSpace(ref.OutcomeDigest)
		blobKey := strings.TrimSpace(ref.BlobKey)
		if digest == "" || blobKey == "" {
			continue
		}
		key := blobKey + "|" + digest
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, resumeCheckpointCandidate{
			Seq: ref.Seq, Digest: digest, BlobKey: blobKey,
			Generation: ref.Generation, Attempt: ref.Attempt,
		})
	}
	return out
}

func appendUniqueCheckpointCandidates(dst []resumeCheckpointCandidate, extra []resumeCheckpointCandidate) []resumeCheckpointCandidate {
	if len(extra) == 0 {
		return dst
	}
	seen := make(map[string]struct{}, len(dst)+len(extra))
	for _, c := range dst {
		seen[strings.TrimSpace(c.BlobKey)+"|"+strings.TrimSpace(c.Digest)] = struct{}{}
	}
	for _, c := range extra {
		key := strings.TrimSpace(c.BlobKey) + "|" + strings.TrimSpace(c.Digest)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		dst = append(dst, c)
	}
	return dst
}

func (p forceSucceedNodePrior) inheritedCandidates() []resumeCheckpointCandidate {
	if p.inheritedSeq == 0 && strings.TrimSpace(p.inheritedBlobKey) == "" {
		return nil
	}
	digest := strings.TrimSpace(p.inheritedDigest)
	blobKey := strings.TrimSpace(p.inheritedBlobKey)
	if digest == "" || blobKey == "" {
		return nil
	}
	return []resumeCheckpointCandidate{{Seq: p.inheritedSeq, Digest: digest, BlobKey: blobKey}}
}

// ForceSucceedNode force-accepts one FAILED worker node's latest persisted checkpoint commit and
// promotes it to the shared work branch so downstream nodes wake and consume it transparently.
func (a *RunActor) ForceSucceedNode(ctx context.Context, req *ForceSucceedNodeReq) (*ForceSucceedNodeResp, error) {
	a.settleExpiredCommittingDivergeAdmissions(ctx)
	addr, reason, allow, source, badResp := parseForceSucceedNodeReq(req)
	if badResp != nil {
		return badResp, nil
	}
	if pausedResp, err := a.systemPausedForceSucceedResp(ctx, addr); err != nil || pausedResp != nil {
		return pausedResp, err
	}
	expectedSHA := strings.TrimSpace(req.ExpectedCheckpointSHA)
	prior, earlyResp, err := a.loadForceSucceedNodePrior(ctx, addr, expectedSHA)
	if err != nil {
		return nil, err
	}
	if earlyResp == nil && req.ExpectedGeneration != 0 && req.ExpectedGeneration != prior.generation {
		expected, actual := req.ExpectedGeneration, prior.generation
		return &ForceSucceedNodeResp{
			Succeeded:          false,
			RunID:              prior.runID,
			NodeAddr:           addr,
			Status:             prior.status,
			RunStatus:          prior.runStatus,
			ErrorCode:          ErrCodeConflict,
			StableCode:         ErrCodeStaleGeneration,
			ErrorMessage:       fmt.Sprintf("stale node generation: expected %d, actual %d", expected, actual),
			ErrorMeta:          &ErrorMeta{RunID: prior.runID, NodeAddr: addr, ExpectedGeneration: &expected, ActualGeneration: &actual, ActualStatus: string(prior.status)},
			AwakenedDownstream: []string{},
		}, nil
	}
	if earlyResp != nil {
		return a.replyForceSucceedReplay(ctx, addr, earlyResp), nil
	}
	cp, badResp, err := a.validateForceSucceedCheckpoint(ctx, prior, addr, allow, expectedSHA)
	if err != nil || badResp != nil {
		return badResp, err
	}
	cur, recSnap, priorStatus, priorErr, awakened, pending, idemResp, badResp, err := a.prepareForceSucceedNode(ctx, addr, prior, cp, expectedSHA, reason, source)
	if err != nil || badResp != nil {
		return badResp, err
	}
	if idemResp != nil {
		return a.replyForceSucceedReplay(ctx, addr, idemResp), nil
	}
	if !pending {
		a.syncOperatorAndEvents(ctx, cur)
		a.publishNodeStateEvent(ctx, cur.RunID, recSnap, recSnap.Status, priorStatus, priorErr, recSnap.ErrorMessage)
		a.publishNodeForceAcceptedEvent(ctx, cur.RunID, recSnap, cp, reason, source, priorStatus)
		return forceSucceedConfirmedResp(cur, addr, recSnap, cp, awakened), nil
	}
	return a.finishForceSucceedNode(ctx, cur, addr, recSnap, cp)
}

func parseForceSucceedNodeReq(req *ForceSucceedNodeReq) (string, string, bool, session.CallerSource, *ForceSucceedNodeResp) {
	if req == nil || strings.TrimSpace(req.NodeAddr) == "" {
		return "", "", false, session.CallerSource{}, &ForceSucceedNodeResp{
			ErrorCode: ErrCodeInvalidInput, ErrorMessage: "node_addr is required", AwakenedDownstream: []string{},
		}
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		return "", "", false, session.CallerSource{}, &ForceSucceedNodeResp{
			ErrorCode: ErrCodeInvalidInput, ErrorMessage: "reason is required", AwakenedDownstream: []string{},
		}
	}
	source := req.Source.Normalize()
	if source.Kind == "" {
		source = session.CallerSource{Kind: session.CallerKindHuman}
	}
	return strings.TrimSpace(req.NodeAddr), reason, req.AllowUnverifiedGatekeeper, source, nil
}

func (a *RunActor) systemPausedForceSucceedResp(ctx context.Context, addr string) (*ForceSucceedNodeResp, error) {
	gateResp, gateErr := a.systemPauseGate(ctx)
	if gateErr != nil {
		return nil, gateErr
	}
	if gateResp == nil || !gateResp.Paused {
		return nil, nil
	}
	status := RunStatus("")
	a.mu.Lock()
	if cur, ok, err := a.loadStateLocked(ctx); err == nil && ok {
		status = cur.Status
	}
	a.mu.Unlock()
	return &ForceSucceedNodeResp{
		Succeeded:          false,
		RunID:              a.ID(),
		NodeAddr:           addr,
		AwakenedDownstream: []string{},
		RunStatus:          status,
		ErrorCode:          ErrCodeSystemPaused,
		ErrorMessage:       "system is globally paused; resume the system before force-succeeding nodes",
	}, nil
}

func (a *RunActor) loadForceSucceedNodePrior(ctx context.Context, addr, expectedSHA string) (forceSucceedNodePrior, *ForceSucceedNodeResp, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return forceSucceedNodePrior{}, nil, err
	}
	if !exists {
		return forceSucceedNodePrior{}, &ForceSucceedNodeResp{
			ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found", AwakenedDownstream: []string{},
		}, nil
	}
	if badResp := forceSucceedStateConflictResp(st.Status); badResp != nil {
		badResp.RunID = st.RunID
		return forceSucceedNodePrior{}, badResp, nil
	}
	rec, idemResp, badResp := forceSucceedPrecheckNode(st, addr, expectedSHA, "", 0, false)
	if idemResp != nil {
		return forceSucceedNodePrior{}, idemResp, nil
	}
	if badResp != nil {
		return forceSucceedNodePrior{}, badResp, nil
	}
	return forceSucceedNodePrior{
		runID:                st.RunID,
		addr:                 addr,
		taskID:               rec.TaskID,
		generation:           nibNodeGeneration(rec),
		status:               rec.Status,
		errMessage:           rec.ErrorMessage,
		runStatus:            st.Status,
		inheritedSeq:         rec.inheritedCheckpointSourceSeq(),
		inheritedDigest:      rec.InheritedCheckpointDigest,
		inheritedBlobKey:     rec.InheritedCheckpointBlobKey,
		lineage:              lineageCandidatesFromRecord(rec),
		artifacts:            slices.Clone(rec.WorkerArtifacts),
		pendingCheckpointSHA: rec.ForceAcceptCheckpointSHA,
		pendingArtifacts:     slices.Clone(rec.ForceAcceptPendingArtifacts),
	}, nil, nil
}

// forceSucceedPrecheckNode validates node existence, idempotency, and guard rails. When
// checkTaskIdentity is true it also rejects a node whose nib identity changed since validation.
func forceSucceedPrecheckNode(st persistedRunState, addr, expectedSHA, taskID string, generation uint64, checkTaskIdentity bool) (*nodeStateRecord, *ForceSucceedNodeResp, *ForceSucceedNodeResp) {
	rec, ok := st.Nodes[addr]
	if !ok {
		return nil, nil, &ForceSucceedNodeResp{
			RunID: st.RunID, NodeAddr: addr, RunStatus: st.Status,
			ErrorCode: ErrCodeNotFound, ErrorMessage: fmt.Sprintf("node %q not found", addr),
			AwakenedDownstream: []string{},
		}
	}
	if rec.Status == StatusSucceeded {
		if !rec.ForceAcceptPending {
			return rec, forceSucceedIdempotentResp(st, addr, rec), nil
		}
	} else if badResp := forceSucceedNodeGuardResp(addr, rec, st.Status, st.ManualPaused); badResp != nil {
		badResp.RunID = st.RunID
		return nil, nil, badResp
	}
	if checkTaskIdentity && (rec.TaskID != taskID || nibNodeGeneration(rec) != generation) {
		expected, actual := generation, nibNodeGeneration(rec)
		return nil, nil, &ForceSucceedNodeResp{
			RunID: st.RunID, NodeAddr: addr, Status: rec.Status, RunStatus: st.Status,
			ErrorCode: ErrCodeConflict, StableCode: ErrCodeStaleGeneration,
			ErrorMessage: "node state changed while preparing force-succeed",
			ErrorMeta: &ErrorMeta{
				RunID: st.RunID, NodeAddr: addr,
				ExpectedGeneration: &expected, ActualGeneration: &actual,
				ActualStatus: string(rec.Status),
			},
			AwakenedDownstream: []string{},
		}
	}
	// The first acceptance owns the checkpoint and metadata until promotion settles
	// or a rerun invalidates the execution. A retry does not validate or publish again.
	if rec.ForceAcceptPending {
		cp := forceSucceedCheckpoint{
			Ref:       resumeCheckpointRef{Seq: rec.ForceAcceptCheckpointSeq},
			CommitSHA: rec.ForceAcceptCheckpointSHA, GatekeeperVerified: rec.ForceAcceptGatekeeperVerified,
		}
		prior := forceSucceedNodePrior{status: rec.Status, runStatus: st.Status}
		if badResp := forceSucceedExpectedSHAConflictResp(st.RunID, addr, prior, cp, expectedSHA); badResp != nil {
			return nil, nil, badResp
		}
		return rec, forceSucceedPendingResp(st, addr, rec, cp, st.RunID), nil
	}
	return rec, nil, nil
}

func forceSucceedStateConflictResp(status RunStatus) *ForceSucceedNodeResp {
	if status != RunStatusDeleting && status != RunStatusDeleted {
		return nil
	}
	return &ForceSucceedNodeResp{
		RunStatus:          status,
		ErrorCode:          ErrCodeConflict,
		StableCode:         ErrCodeInvalidState,
		ErrorMessage:       fmt.Sprintf("cannot force-succeed a node of a run in state %s", status),
		ErrorMeta:          &ErrorMeta{ActualStatus: string(status)},
		AwakenedDownstream: []string{},
	}
}

func forceSucceedIdempotentResp(st persistedRunState, addr string, rec *nodeStateRecord) *ForceSucceedNodeResp {
	return &ForceSucceedNodeResp{
		Succeeded:          true,
		ForceAccepted:      rec.ForceAccepted,
		AlreadySucceeded:   true,
		RunID:              st.RunID,
		NodeAddr:           addr,
		Status:             rec.Status,
		WorkBranch:         rec.WorkBranch,
		CommitSHA:          rec.CommitSHA,
		AwakenedDownstream: []string{},
		RunStatus:          st.Status,
		CheckpointSeq:      rec.ForceAcceptCheckpointSeq,
		CheckpointSHA:      rec.ForceAcceptCheckpointSHA,
		GatekeeperVerified: rec.ForceAcceptGatekeeperVerified,
	}
}

func forceSucceedNodeGuardResp(addr string, rec *nodeStateRecord, runStatus RunStatus, manualPaused bool) *ForceSucceedNodeResp {
	if rec == nil {
		return &ForceSucceedNodeResp{
			RunStatus: runStatus, ErrorCode: ErrCodeNotFound,
			ErrorMessage: fmt.Sprintf("node %q not found", addr), AwakenedDownstream: []string{},
		}
	}
	if manualPaused {
		return &ForceSucceedNodeResp{
			RunStatus: runStatus, Status: rec.Status, ErrorCode: ErrCodeConflict,
			StableCode:         ErrCodeInvalidState,
			ErrorMessage:       "run is manually paused; resume it before force-succeeding a failed node",
			ErrorMeta:          &ErrorMeta{NodeAddr: addr, ActualStatus: string(rec.Status)},
			AwakenedDownstream: []string{},
		}
	}
	if rec.Status != StatusFailed {
		return &ForceSucceedNodeResp{
			RunStatus: runStatus, Status: rec.Status, ErrorCode: ErrCodeConflict,
			StableCode:         ErrCodeInvalidState,
			ErrorMessage:       fmt.Sprintf("node %s is %s, only FAILED nodes can be force-succeeded", addr, rec.Status),
			ErrorMeta:          &ErrorMeta{NodeAddr: addr, ActualStatus: string(rec.Status), ExpectedStatus: string(StatusFailed)},
			AwakenedDownstream: []string{},
		}
	}
	if !isResumableWorkerKind(rec.Kind) {
		return &ForceSucceedNodeResp{
			RunStatus: runStatus, Status: rec.Status, ErrorCode: ErrCodeConflict,
			StableCode:         ErrCodeInvalidState,
			ErrorMessage:       fmt.Sprintf("node %s of kind %s is not a worker node", addr, rec.Kind),
			ErrorMeta:          &ErrorMeta{NodeAddr: addr, ActualStatus: string(rec.Status)},
			AwakenedDownstream: []string{},
		}
	}
	if failedAfterStep := forceSucceedFailedAfterStep(rec); failedAfterStep != "" {
		return &ForceSucceedNodeResp{
			RunStatus: runStatus, Status: rec.Status, ErrorCode: ErrCodeConflict,
			StableCode: ErrCodeInvalidState,
			ErrorMessage: fmt.Sprintf(
				"node %s failed in its after chain (%s), not in the worker phase; "+
					"force-succeed only accepts failed worker work and cannot resolve a failed after step; "+
					"retry or rerun the failed after step instead",
				addr, failedAfterStep),
			ErrorMeta:          &ErrorMeta{NodeAddr: addr, ActualStatus: string(rec.Status)},
			AwakenedDownstream: []string{},
		}
	}
	return nil
}

// forceSucceedFailedAfterStep returns the failed after-chain step address, if the host's FAILED
// status was caused by an after step rather than the worker's own work.
func forceSucceedFailedAfterStep(rec *nodeStateRecord) string {
	if rec == nil {
		return ""
	}
	for _, step := range rec.AfterSteps {
		if step.Status == StatusFailed {
			return step.Address
		}
	}
	if strings.HasPrefix(strings.TrimSpace(rec.ErrorMessage), "after step ") {
		return "failed after step"
	}
	return ""
}

// forceSucceedCheckpointCandidates merges the live nib task snapshot (when still retained) with
// the run-persisted lineage references so force-succeed survives normal terminal receipt expiry.
// A genuine nib 404 is authoritative absence, not a transient lookup failure.
func (a *RunActor) forceSucceedCheckpointCandidates(
	ctx context.Context,
	prior forceSucceedNodePrior,
) ([]resumeCheckpointCandidate, *task.GetTaskResp, error) {
	var candidates []resumeCheckpointCandidate
	var snapshot *task.GetTaskResp
	if bridge := a.nibBridge(); bridge != nil && strings.TrimSpace(prior.taskID) != "" {
		resp, err := bridge.GetTask(ctx, prior.taskID, prior.generation)
		if err != nil {
			if !isNibTaskNotFound(err) {
				return nil, nil, fmt.Errorf("%w: task lookup failed: %w", ErrForceSucceedLookupTransient, err)
			}
		} else if resp != nil && resp.Found {
			snapshot = resp
			candidates = resumeCheckpointCandidates(resp, prior.asResumePrior())
		}
	}
	candidates = appendUniqueCheckpointCandidates(candidates, prior.inheritedCandidates())
	candidates = appendUniqueCheckpointCandidates(candidates, prior.lineage)
	return candidates, snapshot, nil
}

func (a *RunActor) validateForceSucceedCheckpoint(ctx context.Context, prior forceSucceedNodePrior, addr string, allowUnverified bool, expectedSHA string) (forceSucceedCheckpoint, *ForceSucceedNodeResp, error) {
	noCheckpoint := func(cause string) *ForceSucceedNodeResp {
		msg := fmt.Sprintf("node %s has no valid checkpoint to force-succeed from", addr)
		if cause != "" {
			msg += ": " + cause
		}
		return &ForceSucceedNodeResp{
			RunStatus: prior.runStatus, Status: prior.status, NodeAddr: addr,
			ErrorCode: ErrCodeNoCheckpoint, StableCode: ErrCodeCheckpointUnavailable,
			ErrorMessage: msg, ErrorMeta: &ErrorMeta{NodeAddr: addr, ActualStatus: string(prior.status)},
			AwakenedDownstream: []string{},
		}
	}
	if a.opts.BlobStore == nil {
		return forceSucceedCheckpoint{}, noCheckpoint("blob store is not configured"), nil
	}
	candidates, snapshot, err := a.forceSucceedCheckpointCandidates(ctx, prior)
	if err != nil {
		return forceSucceedCheckpoint{}, nil, err
	}
	if len(candidates) == 0 {
		if snapshot == nil {
			return forceSucceedCheckpoint{}, noCheckpoint("node has no persisted nib task or checkpoint reference"), nil
		}
		return forceSucceedCheckpoint{}, noCheckpoint("no checkpoint reference recorded"), nil
	}
	lastCause := ""
	for i, candidate := range candidates {
		cp, valid, cause, badResp, readErr := a.forceSucceedCandidateCheckpoint(ctx, candidate, candidates[i+1:], addr, prior, allowUnverified)
		if readErr != nil {
			return forceSucceedCheckpoint{}, nil, readErr
		}
		if badResp != nil {
			return forceSucceedCheckpoint{}, badResp, nil
		}
		if valid {
			if conflict := forceSucceedExpectedSHAConflictResp(a.ID(), addr, prior, cp, expectedSHA); conflict != nil {
				return forceSucceedCheckpoint{}, conflict, nil
			}
			cp, artResp, artErr := a.forceSucceedPublishCheckpointArtifacts(ctx, prior, cp)
			if artErr != nil {
				return forceSucceedCheckpoint{}, nil, artErr
			}
			if artResp != nil {
				return forceSucceedCheckpoint{}, artResp, nil
			}
			return cp, nil, nil
		}
		lastCause = cause
	}
	return forceSucceedCheckpoint{}, noCheckpoint(lastCause), nil
}

// forceSucceedExpectedSHAConflictResp refuses to promote a checkpoint other than the identity the
// operator confirmed in the UI, so a changed selection surfaces as a conflict.
func forceSucceedExpectedSHAConflictResp(runID, addr string, prior forceSucceedNodePrior, cp forceSucceedCheckpoint, expectedSHA string) *ForceSucceedNodeResp {
	expected := strings.TrimSpace(expectedSHA)
	if expected == "" || strings.EqualFold(expected, cp.CommitSHA) {
		return nil
	}
	return &ForceSucceedNodeResp{
		RunID: runID, NodeAddr: addr, Status: prior.status, RunStatus: prior.runStatus,
		CheckpointSeq: cp.Ref.Seq, CheckpointSHA: cp.CommitSHA, GatekeeperVerified: cp.GatekeeperVerified,
		ErrorCode:  ErrCodeConflict,
		StableCode: ErrCodeStaleGeneration,
		ErrorMeta: &ErrorMeta{
			RunID: runID, NodeAddr: addr, ActualStatus: string(prior.status),
		},
		ErrorMessage: fmt.Sprintf(
			"checkpoint selection changed since confirmation: expected commit %s but node %s now selects %s (seq %d); refresh and confirm the current checkpoint",
			expected, addr, cp.CommitSHA, cp.Ref.Seq),
		AwakenedDownstream: []string{},
	}
}

func (a *RunActor) forceSucceedCandidateCheckpoint(
	ctx context.Context,
	candidate resumeCheckpointCandidate,
	older []resumeCheckpointCandidate,
	addr string,
	prior forceSucceedNodePrior,
	allowUnverified bool,
) (forceSucceedCheckpoint, bool, string, *ForceSucceedNodeResp, error) {
	ref, record, valid, cause, readErr := decodeResumeCheckpointCandidate(ctx, a.opts.BlobStore, candidate)
	if readErr != nil {
		return forceSucceedCheckpoint{}, false, "", nil, fmt.Errorf("%w: %w", ErrForceSucceedLookupTransient, readErr)
	}
	if !valid {
		return forceSucceedCheckpoint{}, false, cause, nil, nil
	}
	sha, cause, ok := checkpoint.ValidatePromotableRecord(record)
	if !ok {
		return forceSucceedCheckpoint{}, false, cause, nil, nil
	}
	tree, proofErr := a.findCheckpointGatekeeperProof(ctx, ref, older, sha)
	verified := tree != ""
	if !verified && !allowUnverified {
		if proofErr != nil {
			return forceSucceedCheckpoint{}, false, "", nil, fmt.Errorf("%w: %w", ErrForceSucceedLookupTransient, proofErr)
		}
		return forceSucceedCheckpoint{}, false, "", &ForceSucceedNodeResp{
			RunID: a.ID(), NodeAddr: addr, Status: prior.status, RunStatus: prior.runStatus,
			CheckpointSeq: ref.Seq, CheckpointSHA: sha, GatekeeperVerified: false,
			ErrorCode: ErrCodeGatekeeperUnverified,
			ErrorMessage: fmt.Sprintf(
				"checkpoint %s (seq %d, commit %s) for node %s has not passed gatekeeper verification; "+
					"force-accepting unverified work risks handing off broken changes downstream; "+
					"pass allow_unverified_gatekeeper=true to override explicitly",
				ref.BlobKey, ref.Seq, sha, addr),
			AwakenedDownstream: []string{},
		}, nil
	}
	scope := resolveArtifactAttemptScope(ref.Generation, ref.Attempt, ref.BlobKey, record.Epoch)
	return forceSucceedCheckpoint{
		Ref: ref, Record: record, CommitSHA: sha, GatekeeperVerified: verified,
		ArtifactGeneration: scope.generation, ArtifactAttempt: scope.attempt,
	}, true, "", nil, nil
}

// Older lineage can prove the selected commit but cannot replace the selected
// checkpoint. An unreadable witness is inconclusive unless another one proves it.
func (a *RunActor) findCheckpointGatekeeperProof(ctx context.Context, ref resumeCheckpointRef, older []resumeCheckpointCandidate, sha string) (string, error) {
	tree, firstErr := a.checkpointGatekeeperTree(ctx, ref, sha)
	if tree != "" {
		return tree, nil
	}
	for _, candidate := range older {
		olderRef, record, valid, _, err := decodeResumeCheckpointCandidate(ctx, a.opts.BlobStore, candidate)
		if valid {
			commit, _, ok := checkpoint.ValidatePromotableRecord(record)
			if ok && strings.EqualFold(commit, sha) {
				tree, err = a.checkpointGatekeeperTree(ctx, olderRef, sha)
				if tree != "" {
					return tree, nil
				}
			}
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return "", firstErr
}

func (a *RunActor) checkpointGatekeeperTree(ctx context.Context, ref resumeCheckpointRef, sha string) (string, error) {
	if ref.gatekeeperTree != "" {
		return ref.gatekeeperTree, nil
	}
	if a.opts.BlobStore == nil || ref.BlobKey == "" || sha == "" {
		return "", nil
	}
	key := checkpoint.GatekeeperMarkerKey(ref.BlobKey)
	marker, err := readCheckpointGatekeeperMarker(ctx, a.opts.BlobStore, key)
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) || errors.Is(err, blob.ErrDigestMismatch) || errors.Is(err, blob.ErrInvalidKey) {
			return "", nil
		}
		return "", fmt.Errorf("read gatekeeper proof %s: %w", key, err)
	}
	if (marker.CheckpointSeq == ref.actorSeq || marker.CheckpointSeq == ref.Seq) &&
		strings.EqualFold(strings.TrimSpace(marker.CheckpointSHA), sha) {
		return strings.TrimSpace(marker.TreeSHA), nil
	}
	return "", nil
}

func readCheckpointGatekeeperMarker(ctx context.Context, store blob.Store, key string) (checkpoint.GatekeeperVerification, error) {
	reader, _, err := store.Get(ctx, key, "")
	if err != nil {
		return checkpoint.GatekeeperVerification{}, err
	}
	defer func() { _ = reader.Close() }()
	const maxMarkerBytes = 64 << 10
	data, err := io.ReadAll(io.LimitReader(reader, maxMarkerBytes+1))
	if err != nil || len(data) > maxMarkerBytes {
		return checkpoint.GatekeeperVerification{}, err
	}
	marker, _ := checkpoint.DecodeGatekeeperVerification(data)
	return marker, nil
}

func (a *RunActor) prepareForceSucceedNode(
	ctx context.Context,
	addr string,
	prior forceSucceedNodePrior,
	cp forceSucceedCheckpoint,
	expectedSHA, reason string,
	source session.CallerSource,
) (persistedRunState, *nodeStateRecord, NodeStatus, string, []string, bool, *ForceSucceedNodeResp, *ForceSucceedNodeResp, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, exists, err := a.loadStateLocked(ctx)
	if err != nil {
		return persistedRunState{}, nil, "", "", nil, false, nil, nil, err
	}
	if !exists {
		return persistedRunState{}, nil, "", "", nil, false, nil, &ForceSucceedNodeResp{
			ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found", AwakenedDownstream: []string{},
		}, nil
	}
	if badResp := forceSucceedStateConflictResp(cur.Status); badResp != nil {
		badResp.RunID = cur.RunID
		return persistedRunState{}, nil, "", "", nil, false, nil, badResp, nil
	}
	if fenceMeta, fenceErr := a.divergeAdmissionFenceMetaLocked(ctx, cur); fenceErr != nil {
		return persistedRunState{}, nil, "", "", nil, false, nil, nil, fenceErr
	} else if fenceMeta != nil {
		return persistedRunState{}, nil, "", "", nil, false, nil, &ForceSucceedNodeResp{
			Succeeded:          false,
			RunID:              cur.RunID,
			NodeAddr:           addr,
			Status:             prior.status,
			RunStatus:          cur.Status,
			ErrorCode:          ErrCodeConflict,
			StableCode:         ErrCodeInvalidState,
			ErrorMessage:       divergeAdmissionFenceMessage,
			ErrorMeta:          fenceMeta,
			AwakenedDownstream: []string{},
		}, nil
	}
	if paused, pauseErr := a.durableGlobalPauseActive(ctx); pauseErr != nil {
		return persistedRunState{}, nil, "", "", nil, false, nil, nil, pauseErr
	} else if paused {
		return persistedRunState{}, nil, "", "", nil, false, nil, &ForceSucceedNodeResp{
			Succeeded: false, RunID: cur.RunID, NodeAddr: addr, Status: prior.status,
			RunStatus: cur.Status, ErrorCode: ErrCodeSystemPaused,
			ErrorMessage:       "system is globally paused; resume the system before force-succeeding nodes",
			AwakenedDownstream: []string{},
		}, nil
	}
	if _, idem, badResp := forceSucceedPrecheckNode(cur, addr, expectedSHA, prior.taskID, prior.generation, true); idem != nil || badResp != nil {
		return persistedRunState{}, nil, "", "", nil, false, idem, badResp, nil
	}
	loaded, stateErr, gone, loadErr := a.loadArchiveForNodeEventLocked(ctx, &cur)
	if loadErr != nil {
		return persistedRunState{}, nil, "", "", nil, false, nil, nil, loadErr
	}
	if stateErr != nil || gone {
		return persistedRunState{}, nil, "", "", nil, false, nil, &ForceSucceedNodeResp{
			RunID: cur.RunID, NodeAddr: addr, ErrorCode: ErrCodeNotFound, ErrorMessage: "run not found",
			AwakenedDownstream: []string{},
		}, nil
	}
	rec, idem, badResp := forceSucceedPrecheckNode(cur, addr, expectedSHA, prior.taskID, prior.generation, true)
	if idem != nil || badResp != nil {
		return persistedRunState{}, nil, "", "", nil, false, idem, badResp, nil
	}
	priorStatus := rec.Status
	priorErr := rec.ErrorMessage
	shared := gitx.WorkBranchName(runBranchNamespaces, cur.RunID, rec.CanonicalAddress)
	candidate := gitx.CandidateBranchName(runBranchNamespaces, cur.RunID, rec.CanonicalAddress, forceAcceptCandidateEpoch(rec))
	convergeNodeLeftWaitingHumanLocked(&cur, rec, a.opts.Clock(), false)
	applyForceSucceedRecordLocked(rec, cp, reason, source, shared, candidate, a.opts.Clock().UTC().Format(time.RFC3339))
	rec.ForceAcceptPending = true
	rec.ForceAcceptArtifactsSnapshot = nibcheckpoint.CloneObjectMeta(cp.Record.ArtifactsSnapshot)
	rec.ForceAcceptPendingArtifacts = slices.Clone(cp.Artifacts)
	promotionRequired := strings.TrimSpace(rec.RepoURL) != ""
	awakened := []string{}
	if !promotionRequired {
		rec.WorkPromotionPending = false
		rec.ForceAcceptPending = false
		rec.ForceAcceptPendingArtifacts = nil
		if cur.Status == RunStatusFailed && !cur.ManualPaused {
			cur.Status = RunStatusRunning
			cur.ErrorMessage = ""
		}
		a.applyForceSucceedOutcomeLocked(&cur, loaded, rec, shared, cp.CommitSHA, addr, cp.Artifacts)
		awakened = forceSucceedDownstreamPending(loaded, &cur, rec.CanonicalAddress)
		rec.ForceAcceptAwakenedDownstream = slices.Clone(awakened)
	}
	if err := a.saveStateLockedPtr(ctx, &cur); err != nil {
		return persistedRunState{}, nil, "", "", nil, false, nil, nil, err
	}
	return cur, snapshotNodeState(rec), priorStatus, priorErr, awakened, promotionRequired, nil, nil, nil
}

func applyForceSucceedRecordLocked(rec *nodeStateRecord, cp forceSucceedCheckpoint, reason string, source session.CallerSource, shared, candidate, acceptedAt string) {
	rec.ForceAccepted = true
	rec.ForceAcceptReason = reason
	rec.ForceAcceptSource = source
	rec.ForceAcceptCheckpointSeq = cp.Ref.Seq
	rec.ForceAcceptCheckpointSHA = cp.CommitSHA
	rec.ForceAcceptGatekeeperVerified = cp.GatekeeperVerified
	rec.ForceAcceptedAt = acceptedAt
	rec.CandidateBranch = candidate
	rec.WorkBranch = shared
	rec.CommitSHA = cp.CommitSHA
	rec.WorkPromotionPending = true
	rec.PublicationPending = nil
	rec.PublicationConfirmedSHA = ""
	rec.PublicationMergeReleased = false
	rec.PublicationDownstreamReleased = false
}

// forceAcceptCandidateEpoch returns the positive epoch used to name the candidate ref a
// force-accepted worker publishes so downstream merge nodes can fetch it.
func forceAcceptCandidateEpoch(rec *nodeStateRecord) uint64 {
	if rec == nil || rec.CurrentEpoch == 0 {
		return 1
	}
	return rec.CurrentEpoch
}

func (a *RunActor) applyForceSucceedOutcomeLocked(st *persistedRunState, loaded *plan.LoadedArchive, rec *nodeStateRecord, shared, commitSHA, addr string, artifacts []artifact.PublishedArtifact) {
	notice := &NodeEventNotification{
		RunID:    st.RunID,
		NodeAddr: addr,
		Epoch:    nibNodeGeneration(rec),
		Status:   StatusSucceeded,
		Outcome: &runner.NodeOutcome{
			Status:     runner.StatusSucceeded,
			WorkBranch: shared,
			CommitSHA:  commitSHA,
			Artifacts:  slices.Clone(artifacts),
		},
	}
	a.applyNodeSucceededEventLocked(st, loaded, rec, notice)
}

func forceSucceedDownstreamPending(loaded *plan.LoadedArchive, st *persistedRunState, startCanon string) []string {
	if loaded == nil || loaded.Plan == nil || st == nil {
		return []string{}
	}
	downstream := collectDownstreamNodes(loaded.Plan, st, startCanon)
	out := make([]string, 0, len(downstream))
	for _, canon := range downstream {
		rec := st.Nodes[canon]
		if rec != nil && rec.Status == StatusPending {
			out = append(out, canon)
		}
	}
	sort.Strings(out)
	return out
}

func (a *RunActor) publishNodeForceAcceptedEvent(ctx context.Context, runID string, rec *nodeStateRecord, cp forceSucceedCheckpoint, reason string, source session.CallerSource, priorStatus NodeStatus) {
	if a.opts.EventPublisher == nil || rec == nil {
		return
	}
	addr := strings.TrimSpace(rec.Address)
	if addr == "" {
		addr = strings.TrimSpace(rec.CanonicalAddress)
	}
	a.projectionMu.Lock()
	defer a.projectionMu.Unlock()
	pubCtx, releaseCtx, ok := a.beginNodeProjectionChecked(
		ctx,
		projectionLeaseEpoch(rec),
		protocol.DefaultRelayPublishTimeout,
		func(st *persistedRunState) bool { return authorizeNodeProjection(st, runID, rec) },
		rec.Address,
		rec.CanonicalAddress,
	)
	if !ok {
		return
	}
	defer releaseCtx()
	payload := map[string]any{
		"kind":                "node_force_accepted",
		"run_id":              runID,
		"node_addr":           addr,
		"block_kind":          rec.Kind,
		"status":              string(rec.Status),
		"prior_status":        string(priorStatus),
		"epoch":               clampUint64ToInt(rec.CurrentEpoch),
		"work_branch":         rec.WorkBranch,
		"commit_sha":          rec.CommitSHA,
		"checkpoint_seq":      clampUint64ToInt(cp.Ref.Seq),
		"checkpoint_sha":      cp.CommitSHA,
		"gatekeeper_verified": cp.GatekeeperVerified,
		"reason":              reason,
		"source":              source,
		"ts":                  runEventTimestamp(a.opts.Clock()),
	}
	if nodeID := strings.TrimSpace(rec.CanonicalAddress); nodeID != "" && nodeID != addr {
		payload["node_id"] = nodeID
	}
	if pubCtx.Err() != nil {
		return
	}
	if err := a.opts.EventPublisher.PublishEvent(pubCtx, a.opts.PubSubName, a.opts.EventsTopic, payload); err != nil { //nolint:tmgocheck // projectionMu intentionally serializes force-accepted events with DeleteRun teardown
		logRunEventPublishFailure("node_force_accepted", runID, err)
	}
}

// replyForceSucceedReplay runs after the state lock has been released. The first
// acceptance may have committed before a reminder or wake reached its destination.
func (a *RunActor) replyForceSucceedReplay(ctx context.Context, addr string, resp *ForceSucceedNodeResp) *ForceSucceedNodeResp {
	if resp.Pending {
		if err := a.redriveForceSucceed(ctx, addr); err != nil {
			resp.ErrorMessage = fmt.Sprintf("force-succeed promotion is pending and retryable: %v", err)
		}
	}
	return resp
}

func (a *RunActor) redriveForceSucceed(ctx context.Context, addr string) error {
	if a.isAsyncMode() {
		a.scheduleAsyncForceSucceed(ctx, addr)
		return nil
	}
	if a.opts.ReminderScheduler != nil && a.ID() != "" {
		_ = a.opts.ReminderScheduler.EnsureReconcileReminder(ctx, RunActorType, a.ID(), a.opts.ReconcileReminder, a.opts.ReconcileInterval, a.opts.ReconcileInterval)
	}
	_, err := a.Reconcile(ctx, &ReconcileReq{Reason: "force-succeed:" + addr})
	return err
}

func (a *RunActor) finishForceSucceedNode(ctx context.Context, st persistedRunState, addr string, rec *nodeStateRecord, cp forceSucceedCheckpoint) (*ForceSucceedNodeResp, error) {
	if err := a.redriveForceSucceed(ctx, addr); err != nil {
		latest, latestRec, _ := a.loadForceSucceedOutcomeState(ctx, addr)
		if latestRec != nil && latestRec.ForceAcceptPending {
			resp := forceSucceedPendingResp(latest, addr, latestRec, cp, a.ID())
			resp.ErrorMessage = fmt.Sprintf("force-succeed promotion is pending and retryable: %v", err)
			return resp, nil
		}
		return nil, err
	}
	if a.isAsyncMode() {
		return forceSucceedPendingResp(st, addr, rec, cp, a.ID()), nil
	}
	latest, latestRec, awakened := a.loadForceSucceedOutcomeState(ctx, addr)
	if latestRec != nil && !latestRec.ForceAcceptPending && !latestRec.WorkPromotionPending &&
		(latestRec.Status == StatusSucceeded || latestRec.Status == StatusRunning) {
		return forceSucceedConfirmedResp(latest, addr, latestRec, cp, awakened), nil
	}
	if latestRec == nil {
		latest = st
		latestRec = rec
	}
	return forceSucceedPendingResp(latest, addr, latestRec, cp, a.ID()), nil
}

func forceSucceedPendingResp(st persistedRunState, addr string, rec *nodeStateRecord, cp forceSucceedCheckpoint, fallbackRunID string) *ForceSucceedNodeResp {
	resp := &ForceSucceedNodeResp{
		Succeeded: false, Pending: true, ForceAccepted: true,
		RunID: st.RunID, NodeAddr: addr, RunStatus: st.Status,
		WorkBranch: rec.WorkBranch, CommitSHA: rec.CommitSHA,
		CheckpointSeq: cp.Ref.Seq, CheckpointSHA: cp.CommitSHA, GatekeeperVerified: cp.GatekeeperVerified,
		AwakenedDownstream: []string{},
	}
	if resp.RunID == "" {
		resp.RunID = fallbackRunID
	}
	if rec != nil {
		resp.Status = rec.Status
		resp.ForceAccepted = rec.ForceAccepted
		resp.WorkBranch = rec.WorkBranch
		resp.CommitSHA = rec.CommitSHA
		if resp.CheckpointSeq == 0 {
			resp.CheckpointSeq = rec.ForceAcceptCheckpointSeq
		}
		if resp.CheckpointSHA == "" {
			resp.CheckpointSHA = rec.ForceAcceptCheckpointSHA
			resp.GatekeeperVerified = rec.ForceAcceptGatekeeperVerified
		}
	} else {
		resp.Status = StatusFailed
	}
	return resp
}

func forceSucceedConfirmedResp(st persistedRunState, addr string, rec *nodeStateRecord, cp forceSucceedCheckpoint, awakened []string) *ForceSucceedNodeResp {
	if awakened == nil {
		awakened = []string{}
	}
	resp := &ForceSucceedNodeResp{
		Succeeded: true, ForceAccepted: true,
		RunID: st.RunID, NodeAddr: addr, Status: rec.Status,
		WorkBranch: rec.WorkBranch, CommitSHA: rec.CommitSHA,
		AwakenedDownstream: awakened, RunStatus: st.Status,
		CheckpointSeq: cp.Ref.Seq, CheckpointSHA: cp.CommitSHA, GatekeeperVerified: cp.GatekeeperVerified,
	}
	if resp.CheckpointSeq == 0 {
		resp.CheckpointSeq = rec.ForceAcceptCheckpointSeq
	}
	if resp.CheckpointSHA == "" {
		resp.CheckpointSHA = rec.ForceAcceptCheckpointSHA
		resp.GatekeeperVerified = rec.ForceAcceptGatekeeperVerified
	}
	return resp
}

func (a *RunActor) loadForceSucceedOutcomeState(ctx context.Context, addr string) (persistedRunState, *nodeStateRecord, []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists {
		return persistedRunState{}, nil, []string{}
	}
	rec := st.Nodes[addr]
	awakened := []string{}
	if rec != nil {
		awakened = slices.Clone(rec.ForceAcceptAwakenedDownstream)
	}
	if rec != nil && !rec.ForceAcceptPending && (rec.Status == StatusSucceeded || rec.Status == StatusRunning) &&
		len(awakened) == 0 {
		loaded, stateErr, gone, loadErr := a.loadArchiveForNodeEventLocked(ctx, &st)
		if loadErr == nil && stateErr == nil && !gone {
			awakened = forceSucceedDownstreamPending(loaded, &st, rec.CanonicalAddress)
		}
	}
	return st, snapshotNodeState(rec), awakened
}

func (a *RunActor) forceSucceedPublishCheckpointArtifacts(ctx context.Context, prior forceSucceedNodePrior, cp forceSucceedCheckpoint) (forceSucceedCheckpoint, *ForceSucceedNodeResp, error) {
	if len(prior.artifacts) == 0 {
		cp.Artifacts = []artifact.PublishedArtifact{}
		return cp, nil, nil
	}
	if prior.pendingCheckpointSHA == cp.CommitSHA && len(prior.pendingArtifacts) == len(prior.artifacts) && len(prior.pendingArtifacts) > 0 {
		cp.Artifacts = slices.Clone(prior.pendingArtifacts)
		return cp, nil, nil
	}
	refuse := func(cause string) (forceSucceedCheckpoint, *ForceSucceedNodeResp, error) {
		return forceSucceedCheckpoint{}, &ForceSucceedNodeResp{
			RunID: prior.runID, NodeAddr: prior.addr, Status: prior.status, RunStatus: prior.runStatus,
			CheckpointSeq: cp.Ref.Seq, CheckpointSHA: cp.CommitSHA, GatekeeperVerified: cp.GatekeeperVerified,
			ErrorCode: ErrCodeNoCheckpoint,
			ErrorMessage: fmt.Sprintf(
				"node %s checkpoint %s (seq %d) cannot recover its declared worker artifacts: %s; "+
					"restore the declared artifact outputs and create a new checkpoint before force-succeeding",
				prior.addr, cp.CommitSHA, cp.Ref.Seq, cause),
			AwakenedDownstream: []string{},
		}, nil
	}
	if cp.Record.ArtifactsSnapshot != nil && a.opts.BlobStore == nil {
		return refuse("blob store is not configured")
	}
	tmpDir, err := os.MkdirTemp("", "sofa-force-succeed-artifacts-*")
	if err != nil {
		return refuse(fmt.Sprintf("create staging directory: %v", err))
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	var svc *artifact.Service
	scope := resolveArtifactAttemptScope(cp.ArtifactGeneration, cp.ArtifactAttempt, cp.Ref.BlobKey, cp.Record.Epoch)
	if a.opts.BlobStore != nil {
		scopedStore := &artifactAttemptScopedStore{Store: a.opts.BlobStore, scope: scope}
		svc = artifact.NewService(scopedStore, artifact.ServiceOptions{Brand: brand.DefaultSofa()})
	}
	// A nil snapshot means the checkpoint staged no files. Validate an empty directory against
	// the declarations so missing required artifacts fail and absent optional artifacts pass,
	// matching normal QC success.
	if cp.Record.ArtifactsSnapshot != nil {
		if err := svc.RestoreStagingDir(ctx, *cp.Record.ArtifactsSnapshot, tmpDir); err != nil {
			return refuse(fmt.Sprintf("restore artifacts snapshot: %v", err))
		}
	}
	validDecls, issues, err := artifact.Validate(tmpDir, prior.artifacts)
	if err != nil {
		return refuse(fmt.Sprintf("validate artifacts: %v", err))
	}
	if len(issues) > 0 {
		return refuse(formatForceSucceedArtifactIssues(issues))
	}
	sort.Slice(validDecls, func(i, j int) bool { return validDecls[i].Name < validDecls[j].Name })
	if len(validDecls) == 0 {
		cp.Artifacts = []artifact.PublishedArtifact{}
		return cp, nil, nil
	}
	if svc == nil {
		return refuse("blob store is not configured")
	}
	published, err := svc.Publish(ctx, prior.runID, tmpDir, validDecls)
	if err != nil {
		return refuse(fmt.Sprintf("publish artifacts: %v", err))
	}
	for i := range published {
		published[i].BlobKey = scope.scopeKey(published[i].BlobKey)
	}
	cp.Artifacts = published
	return cp, nil, nil
}

func formatForceSucceedArtifactIssues(issues []artifact.Issue) string {
	parts := make([]string, 0, len(issues))
	for _, issue := range issues {
		part := strings.TrimSpace(issue.Message)
		if issue.Code != "" {
			part = issue.Code + ": " + part
		}
		if issue.Path != nil && *issue.Path != "" {
			part += " (" + *issue.Path + ")"
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "; ")
}

func workerArtifactDeclarations(matJSON []byte) []artifact.Artifact {
	cfg, err := decodeNibWorkerConfig(matJSON)
	if err != nil || len(cfg.Artifacts) == 0 {
		return nil
	}
	out := make([]artifact.Artifact, 0, len(cfg.Artifacts))
	for _, decl := range cfg.Artifacts {
		out = append(out, decl)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (a *RunActor) scheduleAsyncForceSucceed(ctx context.Context, addr string) {
	if a.opts.ReminderScheduler != nil && a.ID() != "" {
		reminderCtx, cancelReminder := protocol.NewStepContext(
			context.WithoutCancel(ctx),
			protocol.DefaultFastActorRPCTimeout,
		)
		_ = a.opts.ReminderScheduler.EnsureReconcileReminder(
			reminderCtx,
			RunActorType,
			a.ID(),
			a.opts.ReconcileReminder,
			protocol.DefaultRelayWakeDelay,
			a.opts.ReconcileInterval,
		)
		cancelReminder()
	}
	a.wakeReconcileAsync(context.WithoutCancel(ctx), "force-succeed:"+addr)
}
