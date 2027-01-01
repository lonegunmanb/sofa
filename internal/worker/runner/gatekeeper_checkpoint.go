package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

// A scoped store may authorize a checkpoint JSON object but deny its adjacent
// sidecar. Bind the evidence to the local sequence inside the digested mirror;
// legacy readers continue to decode the ordinary checkpoint fields.
type checkpointMirror struct {
	checkpoint.CheckpointRecord
	Verification *checkpoint.GatekeeperVerification `json:"gatekeeper_verification,omitempty"`
}

func encodeCheckpointMirror(record checkpoint.CheckpointRecord, tree string) ([]byte, error) {
	mirror := checkpointMirror{CheckpointRecord: record}
	sha := checkpointRecordCommitSHA(record)
	if tree != "" {
		mirror.Verification = &checkpoint.GatekeeperVerification{
			Version: 1, Verified: true, CheckpointSeq: record.Seq, CheckpointSHA: sha, TreeSHA: tree, Epoch: record.Epoch,
		}
	}
	return json.Marshal(mirror)
}

// GatekeeperTreeFromMirror extracts evidence from a digest-validated checkpoint.
// A missing, malformed, or transplanted credential never authorizes promotion.
func GatekeeperTreeFromMirror(data []byte, record checkpoint.CheckpointRecord) string {
	var wire struct {
		Verification json.RawMessage `json:"gatekeeper_verification"`
	}
	if json.Unmarshal(data, &wire) != nil || len(wire.Verification) == 0 {
		return ""
	}
	marker, ok := checkpoint.DecodeGatekeeperVerification(wire.Verification)
	if !ok || marker.CheckpointSeq != record.Seq || marker.Epoch != record.Epoch ||
		!strings.EqualFold(strings.TrimSpace(marker.CheckpointSHA), checkpointRecordCommitSHA(record)) {
		return ""
	}
	return strings.TrimSpace(marker.TreeSHA)
}

// rememberGatekeeperCommit requires c.mu, or exclusive access during construction.
func (c *attemptScopedControlPlane) rememberGatekeeperCommit(sha, tree string) {
	if c.verifiedCommitTrees == nil {
		c.verifiedCommitTrees = make(map[string]string)
	}
	c.verifiedCommitTrees[sha] = strings.TrimSpace(tree)
}

// Restore evidence from the validated checkpoint, falling back to the
// sidecar for mirrors written before embedded evidence was supported.
func (c *attemptScopedControlPlane) restoreAssignedGatekeeperVerification(
	ctx context.Context, store executor.ArtifactStore, task executor.AssignedTask, record checkpoint.CheckpointRecord, tree string,
) {
	sha, _, ok := checkpoint.ValidatePromotableRecord(record)
	if !ok {
		return
	}
	if tree != "" {
		c.rememberGatekeeperCommit(sha, tree)
		return
	}
	reader, _, err := store.Get(ctx, checkpoint.GatekeeperMarkerKey(task.CheckpointBlobKey), "")
	if err != nil {
		return
	}
	defer func() { _ = reader.Close() }()
	const maxMarkerBytes = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(reader, maxMarkerBytes+1))
	if err != nil || len(raw) > maxMarkerBytes {
		return
	}
	marker, ok := checkpoint.DecodeGatekeeperVerification(raw)
	if !ok || !strings.EqualFold(strings.TrimSpace(marker.CheckpointSHA), sha) {
		return
	}
	// A live assignment carries the actor sequence; an inherited resume can
	// carry the local diary sequence instead.
	if marker.CheckpointSeq == task.CheckpointSeq || marker.CheckpointSeq == record.Seq {
		c.rememberGatekeeperCommit(sha, marker.TreeSHA)
	}
}

// The assignment may remain the latest checkpoint if Work completes without
// saving. Track it for proof refresh without counting it as a new mirror.
func (c *attemptScopedControlPlane) seedAssignedCheckpointMirror(task executor.AssignedTask, record checkpoint.CheckpointRecord) {
	sha, _, valid := checkpoint.ValidatePromotableRecord(record)
	if !valid || c.checkpoints == nil {
		return
	}
	c.lastMirroredSeq = record.Seq
	c.mirrored = map[uint64]mirroredCheckpointIdentity{
		record.Seq: {actorSeq: task.CheckpointSeq, blobKey: task.CheckpointBlobKey, verified: c.verifiedCommitTrees[sha] != ""},
	}
}

// A save can turn the tested dirty worktree into its first commit. Carry the
// live proof only through that save; it does not outlive the current Work turn.
type checkpointTestedTreeKey struct{}

type checkpointTestedTree struct {
	tree      string
	workspace string
	hasher    git.TreeHasher
}

func (proof checkpointTestedTree) matches(ctx context.Context, sha string) bool {
	if proof.hasher == nil || !git.IsValidCommitSHA(proof.tree) || !git.IsValidCommitSHA(sha) {
		return false
	}
	tree, err := proof.hasher.CommitTreeSHA(ctx, proof.workspace, sha)
	return err == nil && strings.EqualFold(strings.TrimSpace(tree), proof.tree)
}

func (c *attemptScopedControlPlane) checkpointMirrorTree(ctx context.Context, record checkpoint.CheckpointRecord) string {
	sha := checkpointRecordCommitSHA(record)
	c.mu.Lock()
	tree := c.verifiedCommitTrees[sha]
	c.mu.Unlock()
	if tree != "" {
		return tree
	}
	proof, ok := ctx.Value(checkpointTestedTreeKey{}).(checkpointTestedTree)
	if ok && record.Status == checkpoint.StatusComplete && proof.matches(ctx, sha) {
		return proof.tree
	}
	return ""
}

func (s *runState) testedTreeProof(tree string) checkpointTestedTree {
	adapter := withEphemeralExclusions(s.runner.deps.GitAdapter, s.req.Worker.EphemeralWritablePaths)
	return checkpointTestedTree{tree: strings.TrimSpace(tree), workspace: s.roots.workspaceDir, hasher: treeHasherFor(adapter)}
}

func attemptControlPlane(cp NodeControlPlane) *attemptScopedControlPlane {
	if scrubbed, ok := cp.(*scrubbingNodeControlPlane); ok {
		cp = scrubbed.NodeControlPlane
	}
	scoped, _ := cp.(*attemptScopedControlPlane)
	return scoped
}

// A pass can precede the first checkpoint. Remember the frozen HEAD only when
// its committed tree is the exact tree the gatekeeper tested.
func (r *WorkerRunner) rememberGatekeeperHead(ctx context.Context, st *runState, testedTree string) {
	cp := attemptControlPlane(r.deps.ControlPlane)
	if cp == nil || st.roots.workspaceDir == "" || !git.IsValidCommitSHA(testedTree) {
		return
	}
	sha, err := r.deps.GitAdapter.HeadSHA(ctx, st.roots.workspaceDir)
	if err != nil || !st.testedTreeProof(testedTree).matches(ctx, sha) {
		return
	}
	cp.mu.Lock()
	cp.rememberGatekeeperCommit(strings.TrimSpace(sha), testedTree)
	cp.mu.Unlock()
}

// A pass after the latest checkpoint may be followed immediately by terminal
// QC. Refresh that same record through the fenced JSON path while its tested
// tree is still known. Older records must never displace the selected mirror.
func (r *WorkerRunner) persistLatestCheckpointGatekeeperPass(ctx context.Context, st *runState, testedTree string) error {
	cp := attemptControlPlane(r.deps.ControlPlane)
	if cp == nil || !git.IsValidCommitSHA(testedTree) {
		return nil
	}
	cp.mu.Lock()
	seq := cp.lastMirroredSeq
	alreadyVerified := cp.mirrored[seq].verified
	cp.mu.Unlock()
	if seq == 0 || alreadyVerified {
		return nil
	}
	records, err := cp.ListCheckpoints(ctx)
	if err != nil {
		return fmt.Errorf("list checkpoints for gatekeeper proof: %w", err)
	}
	record, ok := findCheckpointRecord(records, seq)
	if !ok {
		return fmt.Errorf("latest mirrored checkpoint %d is missing", seq)
	}
	proof := st.testedTreeProof(testedTree)
	if record.Status != checkpoint.StatusComplete || !proof.matches(ctx, checkpointRecordCommitSHA(record)) {
		return nil
	}
	return cp.mirrorCheckpoint(context.WithValue(ctx, checkpointTestedTreeKey{}, proof), seq)
}
