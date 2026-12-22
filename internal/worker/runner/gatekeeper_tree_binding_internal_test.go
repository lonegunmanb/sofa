package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/session"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibcheckpoint "github.com/lonegunmanb/sofa/nib/checkpoint"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
)

type recordingCheckpointStore struct {
	mu        sync.Mutex
	blobs     map[string][]byte
	markers   map[string][]byte
	lastKey   string
	nextIndex uint64
}

func newRecordingCheckpointStore() *recordingCheckpointStore {
	return &recordingCheckpointStore{blobs: map[string][]byte{}, markers: map[string][]byte{}}
}

func (s *recordingCheckpointStore) Save(_ context.Context, cp nibworker.Checkpoint) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextIndex++
	s.lastKey = cp.BlobKey
	s.blobs[cp.BlobKey] = append([]byte(nil), cp.Data...)
	return s.nextIndex, nil
}

func (s *recordingCheckpointStore) LastCheckpointBlobKey() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastKey
}

func (s *recordingCheckpointStore) PutMarker(_ context.Context, key string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markers[key] = append([]byte(nil), data...)
	return nil
}

func (s *recordingCheckpointStore) decodedMarkers(t *testing.T) []nibcheckpoint.GatekeeperVerification {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]nibcheckpoint.GatekeeperVerification, 0, len(s.markers))
	for key, data := range s.markers {
		v, ok := nibcheckpoint.DecodeGatekeeperVerification(data)
		require.True(t, ok, "marker %q must decode", key)
		out = append(out, v)
	}
	return out
}

type gatekeeperTreeBindingRig struct {
	ctx       context.Context
	workspace string
	adapter   *git.CLIAdapter
	runner    *WorkerRunner
	state     *runState
	store     *recordingCheckpointStore
}

func newGatekeeperTreeBindingRig(t *testing.T) *gatekeeperTreeBindingRig {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required")
	}
	ctx := context.Background()
	workspace := initGitRepoForDiffTest(t)
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "work.txt"), []byte("base\n"), 0o644))
	runGitForTest(t, workspace, "add", ".")
	runGitForTest(t, workspace, "commit", "-m", "base")

	remote := t.TempDir()
	runGitForTest(t, remote, "init", "--bare")
	runGitForTest(t, workspace, "remote", "add", "origin", remote)
	runGitForTest(t, workspace, "push", "origin", "HEAD")

	adapter := git.NewCLIAdapter(git.CLIAdapterOptions{})
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	cp, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{
		InitialEpoch:        1,
		OwnerNode:           "worker.t1",
		CheckpointStatePath: filepath.Join(t.TempDir(), "checkpoints.json"),
		StatePath:           filepath.Join(t.TempDir(), "state.json"),
	})
	require.NoError(t, err)
	mgr, err := checkpoint.NewManager(checkpoint.ManagerConfig{
		RunID:      "run-1",
		NodeAddr:   "worker.t1",
		RepoURL:    remote,
		StateStore: cp.LocalNodeStateStore,
		GitAdapter: adapter,
		BlobStore:  blobStore,
	})
	require.NoError(t, err)
	store := newRecordingCheckpointStore()
	scoped := NewAttemptScopedControlPlane(cp, "run-1", "worker.t1", "task-1", 1, 1, nil, store, nil)
	runner := &WorkerRunner{deps: WorkerRunnerDeps{ControlPlane: scoped, GitAdapter: adapter, BlobStore: blobStore}}
	state := &runState{
		runner: runner,
		req: NodeExecutionRequest{
			RunID:    "run-1",
			NodeAddr: "worker.t1",
			Epoch:    1,
			Worker:   workerspec.Config{},
		},
		roots:   runRoots{workspaceDir: workspace, artifactsDir: t.TempDir()},
		ckptMgr: mgr,
	}
	state.installCheckpointHelpers(ctx)
	return &gatekeeperTreeBindingRig{
		ctx:       ctx,
		workspace: workspace,
		adapter:   adapter,
		runner:    runner,
		state:     state,
		store:     store,
	}
}

func (r *gatekeeperTreeBindingRig) writeWork(t *testing.T, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(r.workspace, "work.txt"), []byte(content), 0o644))
}

func (r *gatekeeperTreeBindingRig) saveCheckpoint(t *testing.T) checkpoint.CheckpointRecord {
	t.Helper()
	rec, err := r.state.saveCheckpoint(r.ctx, session.DiaryInput{Completed: []string{"done"}, NextSteps: []string{"next"}})
	require.NoError(t, err)
	require.NotZero(t, rec.Seq)
	require.Equal(t, checkpoint.StatusComplete, rec.Status)
	return rec
}

func TestWorkerGatekeeperMarkerBindsExactTestedTree(t *testing.T) {
	rig := newGatekeeperTreeBindingRig(t)

	rig.writeWork(t, "tree A\n")
	recA := rig.saveCheckpoint(t)
	assert.Empty(t, rig.store.decodedMarkers(t), "no marker may exist before a gatekeeper pass")

	treeA := rig.runner.captureGatekeeperTestedTree(rig.ctx, rig.workspace)
	require.NotEmpty(t, treeA)
	commitTreeA, err := rig.adapter.CommitTreeSHA(rig.ctx, rig.workspace, checkpointRecordCommitSHA(recA))
	require.NoError(t, err)
	assert.Equal(t, treeA, commitTreeA)

	_, _, err = rig.runner.handleGatekeeperResult(rig.ctx, rig.state, nil, nil, nil, treeA)
	require.NoError(t, err)

	markers := rig.store.decodedMarkers(t)
	require.Len(t, markers, 1)
	assert.Equal(t, recA.Seq, markers[0].CheckpointSeq)
	assert.Equal(t, checkpointRecordCommitSHA(recA), markers[0].CheckpointSHA)
	assert.Equal(t, treeA, markers[0].TreeSHA)

	rig.writeWork(t, "tree B\n")
	recB := rig.saveCheckpoint(t)
	assert.Len(t, rig.store.decodedMarkers(t), 1, "checkpointing a different tree after a pass must not mark it")

	treeB := rig.runner.captureGatekeeperTestedTree(rig.ctx, rig.workspace)
	require.NotEmpty(t, treeB)
	require.NotEqual(t, treeA, treeB)
	_, _, err = rig.runner.handleGatekeeperResult(rig.ctx, rig.state, nil, nil, nil, treeB)
	require.NoError(t, err)

	bySeq := map[uint64]nibcheckpoint.GatekeeperVerification{}
	for _, m := range rig.store.decodedMarkers(t) {
		bySeq[m.CheckpointSeq] = m
	}
	require.Len(t, bySeq, 2)
	assert.Equal(t, treeA, bySeq[recA.Seq].TreeSHA, "prior checkpoint marker must not be rebound to the newer tree")
	assert.Equal(t, treeB, bySeq[recB.Seq].TreeSHA)
	assert.Equal(t, checkpointRecordCommitSHA(recB), bySeq[recB.Seq].CheckpointSHA)
}

func TestWorkerGatekeeperMarkerSkipsUntestedCheckpointTree(t *testing.T) {
	rig := newGatekeeperTreeBindingRig(t)

	rig.writeWork(t, "tree A\n")
	recA := rig.saveCheckpoint(t)
	rig.writeWork(t, "tree B\n")

	treeB := rig.runner.captureGatekeeperTestedTree(rig.ctx, rig.workspace)
	require.NotEmpty(t, treeB)
	_, _, err := rig.runner.handleGatekeeperResult(rig.ctx, rig.state, nil, nil, nil, treeB)
	require.NoError(t, err)
	markers := rig.store.decodedMarkers(t)
	require.Empty(t, markers, "checkpoint A was never tested by the passing gatekeeper and must not be marked")
	for _, m := range markers {
		assert.NotEqual(t, recA.Seq, m.CheckpointSeq)
	}

	recMatch := rig.saveCheckpoint(t)
	markers = rig.store.decodedMarkers(t)
	require.Len(t, markers, 1, "a checkpoint saved after the pass with the tested tree must be marked")
	assert.Equal(t, recMatch.Seq, markers[0].CheckpointSeq)
	assert.Equal(t, treeB, markers[0].TreeSHA)
	assert.Equal(t, checkpointRecordCommitSHA(recMatch), markers[0].CheckpointSHA)

	rig.writeWork(t, "tree C\n")
	recAfter := rig.saveCheckpoint(t)
	for _, m := range rig.store.decodedMarkers(t) {
		assert.NotEqual(t, recAfter.Seq, m.CheckpointSeq, "a later checkpoint with a different tree must not reuse the pass marker")
	}
}

func TestGatekeeperVerificationDecodeFailsClosedWithoutValidTree(t *testing.T) {
	sha := strings.Repeat("a", 40)
	raw, err := nibcheckpoint.EncodeGatekeeperVerification(nibcheckpoint.GatekeeperVerification{
		Version:       1,
		Verified:      true,
		CheckpointSeq: 1,
		CheckpointSHA: sha,
		Epoch:         1,
	})
	require.NoError(t, err)
	_, ok := nibcheckpoint.DecodeGatekeeperVerification(raw)
	assert.False(t, ok, "a marker without a tested tree SHA must be rejected")

	raw, err = nibcheckpoint.EncodeGatekeeperVerification(nibcheckpoint.GatekeeperVerification{
		Version:       1,
		Verified:      true,
		CheckpointSeq: 1,
		CheckpointSHA: sha,
		TreeSHA:       "not-a-sha",
		Epoch:         1,
	})
	require.NoError(t, err)
	_, ok = nibcheckpoint.DecodeGatekeeperVerification(raw)
	assert.False(t, ok, "a marker with an invalid tree SHA must be rejected")
}
