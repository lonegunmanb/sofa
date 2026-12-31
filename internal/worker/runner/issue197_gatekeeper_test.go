package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/session"
	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/stretchr/testify/require"
)

func TestIssue197_QCRoundCarriesCheckedHeadWithoutSidecar(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := newRecordingCheckpointStore()
	base, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{InitialEpoch: 1, OwnerNode: issue171Node})
	require.NoError(t, err)
	cp := NewAttemptScopedControlPlane(base, issue171Run, issue171Node, "task", 1, 1, nil, store, nil)
	gitAdapter := &issue197HeadGit{roundDisciplineGitAdapter: roundDisciplineGitAdapter{headSHAs: []string{issue171SHA}}}
	blobs, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	r, err := NewWorkerRunner(WorkerRunnerDeps{ControlPlane: cp, GitAdapter: gitAdapter, BlobStore: blobs})
	require.NoError(t, err)
	st := &runState{runner: r, req: NodeExecutionRequest{Epoch: 1}, roots: runRoots{workspaceDir: t.TempDir()}}
	_, _, err = r.handleGatekeeperResult(ctx, st, nil, nil, nil, issue197Tree)
	require.NoError(t, err)
	require.Empty(t, store.markers, "the frozen commit has no checkpoint yet")
	// The next Work turn clears the transient tested tree before its first checkpoint.
	st.gatekeeperVerifiedTree = ""
	for i, sha := range []string{issue171SHA, strings.Repeat("b", 40)} {
		seq, err := cp.BeginCheckpoint(ctx, 1, "sofa/ckpt/run-171/worker.w1/e1/round", sha, session.DiaryInput{Completed: []string{"next round"}})
		require.NoError(t, err)
		require.NoError(t, cp.CompleteCheckpoint(ctx, 1, seq, sha, nil))
		var wire struct {
			Verification *checkpoint.GatekeeperVerification `json:"gatekeeper_verification"`
		}
		require.NoError(t, json.Unmarshal(store.blobs[store.lastKey], &wire))
		if i == 0 {
			require.NotNil(t, wire.Verification)
			require.Equal(t, issue197Tree, wire.Verification.TreeSHA)
			require.Equal(t, issue171SHA, wire.Verification.CheckpointSHA)
		} else {
			require.Nil(t, wire.Verification, "equal tree alone does not transfer a prior commit's credential")
		}
	}
}

const issue197Tree = "cccccccccccccccccccccccccccccccccccccccc"

type issue197HeadGit struct{ roundDisciplineGitAdapter }

func (g *issue197HeadGit) WorktreeTreeSHA(context.Context, string) (string, error) {
	return issue197Tree, nil
}
func (g *issue197HeadGit) CommitTreeSHA(context.Context, string, string) (string, error) {
	return issue197Tree, nil
}

var _ git.TreeHasher = (*issue197HeadGit)(nil)

func TestIssue197_ResumeMirrorsGatekeeperEvidenceForExactCommit(t *testing.T) {
	t.Parallel()
	t.Run("legacy_sidecar", func(t *testing.T) { issue197CheckResume(t, false) })
	t.Run("embedded_only", func(t *testing.T) { issue197CheckResume(t, true) })
}

func issue197CheckResume(t *testing.T, embedded bool) {
	t.Helper()
	f := newIssue171Fixture(t)
	actor, req, snapshot := issue197DecisionPauseAndResume(t, f, embedded)
	result := f.runScenario(t, actor, req, issue197MirrorResumedCheckpoints)
	require.NoError(t, result.err)
	require.Equal(t, f.readRecord(t, snapshot).Seq, result.restoredSeq)

	history := f.get(t, actor).CheckpointHistory
	require.Len(t, history, 3)
	same, changed := history[1], history[2]
	require.Greater(t, same.Seq, f.readRecord(t, same).Seq, "actor and diary ordinals must differ")
	reader, _, err := f.store.Get(t.Context(), checkpoint.GatekeeperMarkerKey(same.BlobKey), "")
	require.NoError(t, err, "resumed checkpoint on the same commit needs its own sidecar")
	data, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.True(t, checkpoint.GatekeeperVerificationMatches(data, same.Seq, issue171SHA))
	marker, ok := checkpoint.DecodeGatekeeperVerification(data)
	require.True(t, ok)
	require.Equal(t, issue197Tree, marker.TreeSHA)
	_, _, err = f.store.Get(t.Context(), checkpoint.GatekeeperMarkerKey(changed.BlobKey), "")
	require.ErrorIs(t, err, blob.ErrNotFound, "a new commit must not inherit the pass")
}

// Persist a checked checkpoint, then park the real TaskActor on a decision card.
// Submit the answer on a cold actor and hand the resulting attempt to the worker.
func issue197DecisionPauseAndResume(t *testing.T, f issue171Fixture, embedded bool) (*gentask.TaskActor, worker.StartTaskReq, task.CheckpointRef) {
	t.Helper()
	ctx := t.Context()
	state := actorrt.NewMemStateManager()
	actor := f.submitTo(t, 1, NodeExecutionRequest{}, state)
	req := f.bind(t, actor, f.get(t, actor), 1)
	started, err := actor.StartExecution(ctx, &task.StartExecutionReq{
		TaskID: req.TaskID, Generation: req.Generation, Attempt: req.Attempt, LeaseID: req.LeaseID,
	})
	require.NoError(t, err)
	require.True(t, started.Accepted, started.Reason)
	issue197SeedCheckedCheckpoint(t, f, actor, req, embedded)

	const decisionID = "continue-qc"
	waiting, err := actor.WaitHuman(ctx, &task.WaitHumanReq{TaskID: req.TaskID, Generation: 1, DecisionID: decisionID})
	require.NoError(t, err)
	require.True(t, waiting.Accepted, waiting.Reason)
	if current := f.get(t, actor); current.Status != model.TaskStatusWaitingHuman {
		released, releaseErr := actor.ConfirmRelease(ctx, &task.ConfirmReleaseReq{
			TaskID: req.TaskID, Generation: 1, LeaseID: req.LeaseID, LeaseKey: req.LeaseKey, Closed: true, ConfirmedAt: f.now,
		})
		require.NoError(t, releaseErr)
		require.Equal(t, model.TaskStatusWaitingHuman, released.Status)
	}
	actor = f.newActor(req.TaskID, state)
	paused := f.get(t, actor)
	require.Equal(t, model.TaskStatusWaitingHuman, paused.Status)
	require.Len(t, paused.CheckpointHistory, 1)
	answered, err := actor.SubmitDecision(ctx, &task.SubmitDecisionReq{
		TaskID: req.TaskID, Generation: 1, DecisionID: decisionID,
		Answer: json.RawMessage(`"continue with the same frozen commit"`), AnsweredAt: f.now,
	})
	require.NoError(t, err)
	require.True(t, answered.Accepted, answered.Reason)
	resumed, err := actor.ResumeTask(ctx, &task.ResumeTaskReq{
		TaskID: req.TaskID, Generation: 1, ControlVersion: 1, DecisionID: decisionID, ResumedAt: f.now,
	})
	require.NoError(t, err)
	require.True(t, resumed.Accepted, resumed.Reason)
	current := f.get(t, actor)
	require.EqualValues(t, 2, current.Attempt)
	resumedReq := f.bind(t, actor, current, current.Attempt)
	resumedReq.DecisionAnswer = current.DecisionAnswer
	require.NotEmpty(t, resumedReq.DecisionAnswer)
	return actor, resumedReq, paused.CheckpointHistory[0]
}

func issue197SeedCheckedCheckpoint(t *testing.T, f issue171Fixture, actor *gentask.TaskActor, req worker.StartTaskReq, embedded bool) {
	t.Helper()
	ctx := t.Context()
	const localSeq, actorSeq = 7, 8
	record := checkpoint.CheckpointRecord{
		Seq: localSeq, Epoch: 1, Status: checkpoint.StatusComplete, FinalSHA: issue171SHA,
		Branch: "sofa/ckpt/run-171/worker.w1/e1/g1-a1/issue197", Diary: session.DiaryInput{Completed: []string{"first QC round"}},
	}
	wire := checkpointMirror{CheckpointRecord: record}
	if embedded {
		wire.Verification = &checkpoint.GatekeeperVerification{
			Version: 1, Verified: true, CheckpointSeq: localSeq, CheckpointSHA: issue171SHA, TreeSHA: issue197Tree, Epoch: 1,
		}
	}
	data, err := json.Marshal(wire)
	require.NoError(t, err)
	key := "g1-a1/runs/run-171/checkpoints/worker-w1/seq-000007.json"
	meta, err := f.store.Put(ctx, key, strings.NewReader(string(data)), "")
	require.NoError(t, err)
	cp, err := actor.Checkpoint(ctx, &task.CheckpointReq{
		TaskID: req.TaskID, Generation: 1, Attempt: 1, LeaseID: req.LeaseID,
		CheckpointSeq: actorSeq, OutcomeDigest: meta.SHA256, BlobKey: meta.Key, SavedAt: f.now,
	})
	require.NoError(t, err)
	require.True(t, cp.Accepted, cp.Reason)
	if embedded {
		return
	}
	marker, err := checkpoint.EncodeGatekeeperVerification(checkpoint.GatekeeperVerification{
		Verified: true, CheckpointSeq: actorSeq, CheckpointSHA: issue171SHA, TreeSHA: issue197Tree, Epoch: 1,
	})
	require.NoError(t, err)
	_, err = f.store.Put(ctx, checkpoint.GatekeeperMarkerKey(meta.Key), strings.NewReader(string(marker)), "")
	require.NoError(t, err)
}

func issue197MirrorResumedCheckpoints(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) issue171Result {
	payload, err := DecodeSofaWorkerTaskPayload(assigned.Spec.Payload)
	if err != nil {
		return issue171Result{err: err}
	}
	scope := newAttemptScope(assigned.Generation, assigned.Attempt).withOwnership(payload.RunID, payload.NodeAddr)
	bundle, err := (&SofaWorkerExecutor{}).prepareRun(ctx, assigned, payload, rt, scope)
	if err != nil {
		return issue171Result{err: err}
	}
	if bundle.cleanup != nil {
		defer bundle.cleanup()
	}
	defer bundle.flushEventStream()
	result := issue171Result{restoredSeq: bundle.request.RequiredCheckpointSeq}
	for index, sha := range []string{issue171SHA, strings.Repeat("b", 40)} {
		branch := fmt.Sprintf("sofa/ckpt/%s/%s/e%d/issue197-%d", payload.RunID, payload.NodeAddr, payload.Epoch, index)
		seq, beginErr := bundle.controlPlane.BeginCheckpoint(ctx, payload.Epoch, branch, sha, session.DiaryInput{Completed: []string{"resumed QC"}})
		if beginErr != nil {
			result.err = beginErr
			return result
		}
		if result.err = bundle.controlPlane.CompleteCheckpoint(ctx, payload.Epoch, seq, sha, nil); result.err != nil {
			return result
		}
	}
	return result
}

func TestIssue197_DurableGatekeeperPassAtCheckpointAdversarial(t *testing.T) {
	// Probe 1: a pass before terminal QC and a pause before cold resume exercise both mirror paths.
	// Probe 2: the proof refresh must use a new object key and keep the original diary ordinal.
	// Probe 3: read the stored JSON and use it as a cold assignment before any new pass.
	// Probe 4: sidecar denial must not authorize an unchecked commit.
	// Probe 5: real Git, checkpoint manager, attempt control plane and the JSON mirror decoder.
	t.Run("pass_after_first_mirror", func(t *testing.T) {
		rig, store, cp := newIssue197ScopedGitRig(t)
		rig.writeWork(t, "checked A\n")
		require.NoError(t, os.WriteFile(filepath.Join(rig.state.roots.artifactsDir, "report.txt"), []byte("A output\n"), 0o600))
		a := rig.saveCheckpoint(t)
		originalKey := store.lastKey
		require.Empty(t, issue197MirrorTree(t, store, originalKey))
		tree := rig.runner.captureGatekeeperTestedTree(rig.ctx, rig.workspace)
		_, action, err := rig.runner.handleGatekeeperResult(rig.ctx, rig.state, nil, nil, nil, tree)
		require.NoError(t, err)
		require.Equal(t, loopNext, action)
		// Finish QC at its budget boundary, with no further Work checkpoint.
		out, action, err := rig.runner.exhaustQC(rig.ctx, rig.state, session.QCResult{Verdict: session.QCVerdict{Summary: "kept blocker"}})
		require.NoError(t, err)
		require.Equal(t, loopReturn, action)
		require.Equal(t, StatusFailed, out.Status)
		latest := store.lastKey
		require.NotEqual(t, originalKey, latest)
		require.Empty(t, issue197MirrorTree(t, store, originalKey), "the old digest still names the original bytes")
		require.Equal(t, tree, issue197MirrorTree(t, store, latest))
		var original, mirror checkpoint.CheckpointRecord
		require.NoError(t, json.Unmarshal(store.blobs[originalKey], &original))
		require.NoError(t, json.Unmarshal(store.blobs[latest], &mirror))
		require.Equal(t, a.Seq, mirror.Seq)
		require.Equal(t, a.FinalSHA, mirror.FinalSHA)
		require.NotNil(t, original.ArtifactsSnapshot)
		require.Equal(t, original.ArtifactsSnapshot, mirror.ArtifactsSnapshot)
		require.Equal(t, uint64(2), cp.completedCount())
		rig.writeWork(t, "unchecked B\n")
		b := rig.saveCheckpoint(t)
		require.NotEqual(t, a.FinalSHA, b.FinalSHA)
		require.Empty(t, issue197MirrorTree(t, store, store.lastKey))
	})
	t.Run("first_commit_at_decision_pause", func(t *testing.T) {
		rig, store, _ := newIssue197ScopedGitRig(t)
		rig.writeWork(t, "checked dirty tree\n")
		tree := rig.runner.captureGatekeeperTestedTree(rig.ctx, rig.workspace)
		head, err := rig.adapter.HeadSHA(rig.ctx, rig.workspace)
		require.NoError(t, err)
		headTree, err := rig.adapter.CommitTreeSHA(rig.ctx, rig.workspace, head)
		require.NoError(t, err)
		require.NotEqual(t, headTree, tree)
		_, _, err = rig.runner.handleGatekeeperResult(rig.ctx, rig.state, nil, nil, nil, tree)
		require.NoError(t, err)
		out, _, err := rig.runner.pauseNegotiationForHuman(rig.ctx, rig.state, &session.PhaseOutcome{
			DecisionRequest: &session.DecisionRequest{Question: "Keep this tree?"},
		})
		require.NoError(t, err)
		require.Equal(t, StatusWaitingHuman, out.Status)
		require.Equal(t, tree, issue197MirrorTree(t, store, store.lastKey))
		issue197ColdMirror(t, store)
	})
}

type issue197NoSidecarStore struct{ *recordingCheckpointStore }

func (*issue197NoSidecarStore) PutMarker(context.Context, string, []byte) error {
	return fmt.Errorf("the scoped store denies sidecars")
}

func newIssue197ScopedGitRig(t *testing.T) (*gatekeeperTreeBindingRig, *issue197NoSidecarStore, *attemptScopedControlPlane) {
	t.Helper()
	rig := newGatekeeperTreeBindingRig(t)
	cp := rig.runner.deps.ControlPlane.(*attemptScopedControlPlane)
	store := &issue197NoSidecarStore{rig.store}
	cp.checkpoints = store
	rig.state.req.RepoURL = runGitForTest(t, rig.workspace, "remote", "get-url", "origin")
	require.NoError(t, rig.runner.initRunEnvironment(rig.ctx, rig.state))
	return rig, store, cp
}

func issue197MirrorTree(t *testing.T, store *issue197NoSidecarStore, key string) string {
	t.Helper()
	raw := store.blobs[key]
	var rec checkpoint.CheckpointRecord
	require.NoError(t, json.Unmarshal(raw, &rec))
	return GatekeeperTreeFromMirror(raw, rec)
}

func issue197ColdMirror(t *testing.T, store *issue197NoSidecarStore) {
	t.Helper()
	f := newIssue171Fixture(t)
	actor, req := f.submit(t, 1, NodeExecutionRequest{})
	data := store.blobs[store.lastKey]
	var record checkpoint.CheckpointRecord
	require.NoError(t, json.Unmarshal(data, &record))
	meta, err := f.store.Put(t.Context(), store.lastKey, strings.NewReader(string(data)), "")
	require.NoError(t, err)
	req.CheckpointSeq, req.CheckpointBlobKey, req.CheckpointDigest = 2, meta.Key, meta.SHA256
	result := f.runScenario(t, actor, req, func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) issue171Result {
		payload, err := DecodeSofaWorkerTaskPayload(assigned.Spec.Payload)
		if err != nil {
			return issue171Result{err: err}
		}
		scope := newAttemptScope(assigned.Generation, assigned.Attempt).withOwnership(payload.RunID, payload.NodeAddr)
		bundle, err := (&SofaWorkerExecutor{}).prepareRun(ctx, assigned, payload, rt, scope)
		if err != nil {
			return issue171Result{err: err}
		}
		if bundle.cleanup != nil {
			defer bundle.cleanup()
		}
		defer bundle.flushEventStream()
		resumedStore := &issue197NoSidecarStore{newRecordingCheckpointStore()}
		bundle.controlPlane.checkpoints = resumedStore
		branch := fmt.Sprintf("sofa/ckpt/%s/%s/e%d/resume", payload.RunID, payload.NodeAddr, payload.Epoch)
		for i, sha := range []string{record.FinalSHA, strings.Repeat("b", 40)} {
			seq, err := bundle.controlPlane.BeginCheckpoint(ctx, payload.Epoch, branch, sha, session.DiaryInput{Completed: []string{"before gatekeeper"}})
			require.NoError(t, err)
			require.NoError(t, bundle.controlPlane.CompleteCheckpoint(ctx, payload.Epoch, seq, sha, nil))
			want := ""
			if i == 0 {
				want = GatekeeperTreeFromMirror(data, record)
			}
			require.Equal(t, want, issue197MirrorTree(t, resumedStore, resumedStore.lastKey))
		}
		return issue171Result{restoredSeq: bundle.request.RequiredCheckpointSeq}
	})
	require.NoError(t, result.err)
	require.Equal(t, record.Seq, result.restoredSeq)
}

func TestIssue197_StaleAssignmentDoesNotRefreshOverNewerCheckpoint(t *testing.T) {
	f := newIssue171Fixture(t)
	actor, source := f.pauseAndRestartAt(t, 9)
	req := f.resume(t, actor)
	req.CheckpointSeq, req.CheckpointBlobKey, req.CheckpointDigest = source.Seq, source.BlobKey, source.OutcomeDigest
	result := f.runScenario(t, actor, req, func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) issue171Result {
		payload, err := DecodeSofaWorkerTaskPayload(assigned.Spec.Payload)
		if err != nil {
			return issue171Result{err: err}
		}
		scope := newAttemptScope(assigned.Generation, assigned.Attempt).withOwnership(payload.RunID, payload.NodeAddr)
		bundle, err := (&SofaWorkerExecutor{}).prepareRun(ctx, assigned, payload, rt, scope)
		if err != nil {
			return issue171Result{err: err}
		}
		if bundle.cleanup != nil {
			defer bundle.cleanup()
		}
		defer bundle.flushEventStream()
		r := &WorkerRunner{deps: WorkerRunnerDeps{ControlPlane: bundle.controlPlane,
			GitAdapter: &issue197HeadGit{roundDisciplineGitAdapter: roundDisciplineGitAdapter{headSHAs: []string{issue171SHA}}}}}
		st := &runState{runner: r, req: bundle.request, roots: runRoots{workspaceDir: t.TempDir()}}
		_, _, err = r.handleGatekeeperResult(ctx, st, nil, nil, nil, issue197Tree)
		return issue171Result{err: err}
	})
	require.NoError(t, result.err)
	require.EqualValues(t, 9, f.get(t, actor).CheckpointSeq, "gatekeeper must not replace the newer task reference with the recovered older diary")
}
