package runner_test

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/session"
	runner "github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/zclconf/go-cty/cty"
)

// countingBlobStore counts artifact publications under the run artifact prefix so approve_e2 tests
// can prove a failed restore publishes nothing.
type countingBlobStore struct {
	blob.Store
	mu           sync.Mutex
	artifactPuts int
}

func (c *countingBlobStore) Put(ctx context.Context, key string, r io.Reader, expectedSHA256 string) (blob.ObjectMeta, error) {
	if strings.HasPrefix(key, "runs/"+resumeRunID+"/artifacts/") {
		c.mu.Lock()
		c.artifactPuts++
		c.mu.Unlock()
	}
	return c.Store.Put(ctx, key, r, expectedSHA256)
}

func (c *countingBlobStore) artifactPutCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.artifactPuts
}

type seededCheckpointPair struct {
	cp      *runner.LocalNodeControlPlane
	git     *hostFakeGitAdapter
	local   *blob.LocalStore
	store   *countingBlobStore
	seq1    checkpoint.CheckpointRecord
	seq2    checkpoint.CheckpointRecord
	newBlob string
}

func seedArbitrationPauseCheckpoints(t *testing.T, ctx context.Context) seededCheckpointPair {
	t.Helper()
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	local, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	store := &countingBlobStore{Store: local}
	artSvc := artifact.NewService(store, artifact.ServiceOptions{})
	fakeGit := &hostFakeGitAdapter{fakeGitAdapter: newFakeGitAdapter(shaBase)}

	mgr, err := checkpoint.NewManager(checkpoint.ManagerConfig{
		RunID:       resumeRunID,
		NodeAddr:    resumeNodeAddr,
		RepoURL:     resumeRepoURL,
		StateStore:  cp,
		GitAdapter:  fakeGit,
		BlobStore:   store,
		ArtifactSvc: artSvc,
	})
	require.NoError(t, err)

	oldArtifacts := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(oldArtifacts, "report.json"), []byte(`{"generation":"old"}`), 0o600))
	fakeGit.nextCommitSHAs = []string{shaCkpt1}
	seq1, err := mgr.SaveCheckpoint(ctx, 1, t.TempDir(), oldArtifacts, nil, session.DiaryInput{
		Completed: []string{"old e2 work"},
	})
	require.NoError(t, err)
	require.Equal(t, uint64(1), seq1.Seq)
	require.NotNil(t, seq1.ArtifactsSnapshot)

	newArtifacts := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(newArtifacts, "report.json"), []byte(`{"generation":"new"}`), 0o600))
	fakeGit.nextCommitSHAs = []string{shaCkpt2}
	_, err = mgr.SaveCheckpoint(ctx, 1, t.TempDir(), newArtifacts, nil, session.DiaryInput{
		Completed: []string{"arbitration pause e2 work"},
	})
	require.NoError(t, err)
	persisted, err := cp.ListCheckpoints(ctx)
	require.NoError(t, err)
	require.Len(t, persisted, 2)
	seq2 := persisted[0]
	seq1 = persisted[1]
	require.Equal(t, uint64(2), seq2.Seq)
	require.Equal(t, uint64(1), seq1.Seq)
	require.Equal(t, shaBase, seq1.BaseSHA, "the checkpoint branch base must stay pinned")
	require.Equal(t, shaBase, seq2.BaseSHA, "Seq 2 stays on the same pinned base as Seq 1")
	require.NotNil(t, seq1.ArtifactsSnapshot)
	require.NotNil(t, seq2.ArtifactsSnapshot)
	require.NotEqual(t, seq1.FinalSHA, seq2.FinalSHA)

	return seededCheckpointPair{
		cp:      cp,
		git:     fakeGit,
		local:   local,
		store:   store,
		seq1:    seq1,
		seq2:    seq2,
		newBlob: seq2.ArtifactsSnapshot.Key,
	}
}

func approveE2Worker() workerspec.Config {
	return workerspec.Config{
		Sandbox:      baseSandboxRef("host"),
		Harness:      baseHarnessRef("copilot"),
		Model:        "gpt-5",
		SystemPrompt: cty.StringVal("sys"),
		Prompt:       cty.StringVal("implement the feature"),
	}
}

func runApproveE2Directive(t *testing.T, cp *runner.LocalNodeControlPlane, fakeGit *hostFakeGitAdapter, store blob.Store, worker workerspec.Config, directive *runner.ArbitrationResumeDirective, baseSHA string) (runner.NodeOutcome, error) {
	t.Helper()
	artSvc := artifact.NewService(store, artifact.ServiceOptions{})
	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      fakeGit,
		BlobStore:       store,
		ArtifactSvc:     artSvc,
		SandboxEngine:   &mockSandboxEngine{},
		SessionLauncher: newDuoLauncher(map[string]duoPhaseScript{}),
	})
	require.NoError(t, err)
	return r.Run(context.Background(), runner.NodeExecutionRequest{
		RunID:                resumeRunID,
		NodeAddr:             resumeNodeAddr,
		Epoch:                2,
		RepoURL:              resumeRepoURL,
		BasedSource:          "main",
		BaseSHA:              baseSHA,
		Sandboxes:            hostSandboxes(),
		Harnesses:            hostHarnesses(),
		ModelProviders:       testProviders(),
		TempRoot:             t.TempDir(),
		Worker:               worker,
		ArbitrationDirective: directive,
		ArbitrationCompleted: true,
	})
}

// TestCheckpointRecoveryControlFallsBackWhenSeq2ArtifactMissing pins the control group: ordinary
// crash recovery still uses RecoverLatestAligned and falls back to Seq 1 when Seq 2 lost its blob.
func TestCheckpointRecoveryControlFallsBackWhenSeq2ArtifactMissing(t *testing.T) {
	ctx := context.Background()
	seeded := seedArbitrationPauseCheckpoints(t, ctx)
	require.NoError(t, seeded.local.Delete(ctx, seeded.newBlob))
	require.NoError(t, seeded.cp.AdvanceEpoch(2))

	mgr, err := checkpoint.NewManager(checkpoint.ManagerConfig{
		RunID:       resumeRunID,
		NodeAddr:    resumeNodeAddr,
		RepoURL:     resumeRepoURL,
		StateStore:  seeded.cp,
		GitAdapter:  seeded.git,
		BlobStore:   seeded.store,
		ArtifactSvc: artifact.NewService(seeded.store, artifact.ServiceOptions{}),
	})
	require.NoError(t, err)

	restoredArtifacts := t.TempDir()
	res, err := mgr.RecoverLatestAligned(ctx, 2, t.TempDir(), restoredArtifacts)
	require.NoError(t, err)
	require.Equal(t, uint64(1), res.Record.Seq, "ordinary recovery must fall back to Seq 1")
	body, err := os.ReadFile(filepath.Join(restoredArtifacts, "report.json"))
	require.NoError(t, err)
	assert.JSONEq(t, `{"generation":"old"}`, string(body))
}

// TestWorkerRunnerApproveE2RejectsMissingSeq2ArtifactWithoutPublishing pins the experiment group:
// an approve_e2 directive bound to Seq 2 must fail before any artifact publication or branch push.
func TestWorkerRunnerApproveE2RejectsMissingSeq2ArtifactWithoutPublishing(t *testing.T) {
	ctx := context.Background()
	seeded := seedArbitrationPauseCheckpoints(t, ctx)
	require.NoError(t, seeded.local.Delete(ctx, seeded.newBlob))
	require.NoError(t, seeded.cp.AdvanceEpoch(2))

	worker := approveE2Worker()
	worker.Artifacts = map[string]workerspec.Artifact{
		"report": {
			Name:        "report",
			Type:        "file",
			Path:        "report.json",
			Description: "approved e2 report",
			Required:    true,
			NonEmpty:    true,
		},
	}
	outcome, err := runApproveE2Directive(t, seeded.cp, seeded.git, seeded.store, worker, &runner.ArbitrationResumeDirective{
		Action:          runner.ArbitrationDirectiveApproveE2,
		TriggerRound:    2,
		CheckpointSeq:   seeded.seq2.Seq,
		FinalSHA:        seeded.seq2.FinalSHA,
		HasArtifacts:    true,
		ArtifactsSHA256: seeded.seq2.ArtifactsSnapshot.SHA256,
		ResultJSON:      json.RawMessage(`{"approved":true}`),
	}, shaBase)
	require.Error(t, err)
	require.Equal(t, runner.StatusFailed, outcome.Status)
	assert.Empty(t, seeded.git.pushedCommits, "a failed exact restore must never push the work branch")
	assert.Zero(t, seeded.store.artifactPutCount(), "a failed exact restore must publish zero artifacts")
}

// TestWorkerRunnerApproveE2WithoutArtifactsSucceeds proves the HasArtifacts=false branch checks out
// FinalSHA, clears staging and publishes without trying to restore a blob.
func TestWorkerRunnerApproveE2WithoutArtifactsSucceeds(t *testing.T) {
	ctx := context.Background()
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	local, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	store := &countingBlobStore{Store: local}
	fakeGit := &hostFakeGitAdapter{fakeGitAdapter: newFakeGitAdapter(shaBase)}
	mgr, err := checkpoint.NewManager(checkpoint.ManagerConfig{
		RunID:       resumeRunID,
		NodeAddr:    resumeNodeAddr,
		RepoURL:     resumeRepoURL,
		StateStore:  cp,
		GitAdapter:  fakeGit,
		BlobStore:   store,
		ArtifactSvc: artifact.NewService(store, artifact.ServiceOptions{}),
	})
	require.NoError(t, err)
	fakeGit.nextCommitSHAs = []string{shaCkpt1}
	// An empty staging directory yields a nil artifact snapshot, which is exactly the
	// HasArtifacts=false record shape.
	pauseRec, err := mgr.SaveCheckpoint(ctx, 1, t.TempDir(), t.TempDir(), nil, session.DiaryInput{
		Completed: []string{"arbitration pause without artifacts"},
	})
	require.NoError(t, err)
	require.Nil(t, pauseRec.ArtifactsSnapshot)
	require.NoError(t, cp.AdvanceEpoch(2))

	fakeGit.nextCommitSHAs = []string{shaCkpt2}
	outcome, runErr := runApproveE2Directive(t, cp, fakeGit, store, approveE2Worker(), &runner.ArbitrationResumeDirective{
		Action:          runner.ArbitrationDirectiveApproveE2,
		TriggerRound:    2,
		CheckpointSeq:   pauseRec.Seq,
		FinalSHA:        pauseRec.FinalSHA,
		HasArtifacts:    false,
		ArtifactsSHA256: "",
		ResultJSON:      json.RawMessage(`{"approved":true}`),
	}, shaBase)
	require.NoError(t, runErr)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)
	require.NotEmpty(t, fakeGit.pushedCommits, "approve_e2 must still push the work branch")
	assert.Zero(t, store.artifactPutCount(), "no artifacts declared means nothing is published")
}

// TestWorkerRunnerApproveE2RejectsMissingFingerprint covers legacy/corrupt cards whose directive
// has no exact checkpoint fingerprint. The runner must not backfill from the latest checkpoint.
func TestWorkerRunnerApproveE2RejectsMissingFingerprint(t *testing.T) {
	ctx := context.Background()
	seeded := seedArbitrationPauseCheckpoints(t, ctx)
	require.NoError(t, seeded.cp.AdvanceEpoch(2))

	tests := []struct {
		name      string
		directive *runner.ArbitrationResumeDirective
	}{
		{
			name: "zero checkpoint seq",
			directive: &runner.ArbitrationResumeDirective{
				Action:          runner.ArbitrationDirectiveApproveE2,
				FinalSHA:        seeded.seq2.FinalSHA,
				HasArtifacts:    true,
				ArtifactsSHA256: seeded.seq2.ArtifactsSnapshot.SHA256,
			},
		},
		{
			name: "invalid final sha",
			directive: &runner.ArbitrationResumeDirective{
				Action:          runner.ArbitrationDirectiveApproveE2,
				CheckpointSeq:   seeded.seq2.Seq,
				FinalSHA:        "not-a-sha",
				HasArtifacts:    true,
				ArtifactsSHA256: seeded.seq2.ArtifactsSnapshot.SHA256,
			},
		},
		{
			name: "artifact digest without artifacts",
			directive: &runner.ArbitrationResumeDirective{
				Action:          runner.ArbitrationDirectiveApproveE2,
				CheckpointSeq:   seeded.seq1.Seq,
				FinalSHA:        seeded.seq1.FinalSHA,
				HasArtifacts:    false,
				ArtifactsSHA256: seeded.seq1.ArtifactsSnapshot.SHA256,
			},
		},
		{
			name: "artifacts without valid digest",
			directive: &runner.ArbitrationResumeDirective{
				Action:          runner.ArbitrationDirectiveApproveE2,
				CheckpointSeq:   seeded.seq2.Seq,
				FinalSHA:        seeded.seq2.FinalSHA,
				HasArtifacts:    true,
				ArtifactsSHA256: "corrupt",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			outcome, err := runApproveE2Directive(t, seeded.cp, seeded.git, seeded.store, approveE2Worker(), tc.directive, shaBase)
			require.Error(t, err)
			require.Equal(t, runner.StatusFailed, outcome.Status)
			assert.Contains(t, outcome.FailureReason, "fingerprint")
			assert.Empty(t, seeded.git.pushedCommits)
			assert.Zero(t, seeded.store.artifactPutCount())
		})
	}
}

// TestWorkerRunnerApproveE2RejectsSeqMismatch proves a valid-looking fingerprint pointing at a
// different record's final SHA is rejected without falling back.
func TestWorkerRunnerApproveE2RejectsSeqMismatch(t *testing.T) {
	ctx := context.Background()
	seeded := seedArbitrationPauseCheckpoints(t, ctx)
	require.NoError(t, seeded.cp.AdvanceEpoch(2))

	outcome, err := runApproveE2Directive(t, seeded.cp, seeded.git, seeded.store, approveE2Worker(), &runner.ArbitrationResumeDirective{
		Action:          runner.ArbitrationDirectiveApproveE2,
		CheckpointSeq:   seeded.seq2.Seq,
		FinalSHA:        seeded.seq1.FinalSHA,
		HasArtifacts:    true,
		ArtifactsSHA256: seeded.seq2.ArtifactsSnapshot.SHA256,
	}, shaBase)
	require.Error(t, err)
	require.Equal(t, runner.StatusFailed, outcome.Status)
	assert.Empty(t, seeded.git.pushedCommits)
	assert.Zero(t, seeded.store.artifactPutCount())
}

// TestWorkerRunnerApproveE2SucceedsAfterPauseResumeCheckpoint verifies issue #122:
//  1. A resumed nib attempt that imports a pause checkpoint preserves the original BaseSHA on
//     subsequent checkpoints rather than clearing or overwriting it with the resumed HEAD SHA.
//  2. Even when an existing checkpoint record recorded an intermediate resumed SHA as BaseSHA,
//     approve_e2 succeeds when its remote checkpoint branch descends from req.BaseSHA, while
//     a checkpoint from an unrelated base is still rejected.
func TestWorkerRunnerApproveE2SucceedsAfterPauseResumeCheckpoint(t *testing.T) {
	ctx := context.Background()
	shaPause := strings.Repeat("d", 40)
	shaArb := strings.Repeat("e", 40)
	shaFinal := strings.Repeat("f", 40)
	shaUnrelatedBase := strings.Repeat("9", 40)

	t.Run("imported pause checkpoint preserves original BaseSHA for approve_e2", func(t *testing.T) {
		local, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
		require.NoError(t, err)
		store := &countingBlobStore{Store: local}
		fakeGit := &hostFakeGitAdapter{fakeGitAdapter: newFakeGitAdapter(shaBase)}

		// Attempt 1 pauses at seq 1 (BaseSHA = shaBase, FinalSHA = shaPause).
		cp1, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
		require.NoError(t, err)
		mgr1, err := checkpoint.NewManager(checkpoint.ManagerConfig{
			RunID:       resumeRunID,
			NodeAddr:    resumeNodeAddr,
			RepoURL:     resumeRepoURL,
			StateStore:  cp1,
			GitAdapter:  fakeGit,
			BlobStore:   store,
			ArtifactSvc: artifact.NewService(store, artifact.ServiceOptions{}),
		})
		require.NoError(t, err)
		fakeGit.nextCommitSHAs = []string{shaPause}
		pauseRec, err := mgr1.SaveCheckpoint(ctx, 1, t.TempDir(), t.TempDir(), nil, session.DiaryInput{
			Completed: []string{"cooperative pause checkpoint"},
		})
		require.NoError(t, err)
		require.Equal(t, shaBase, pauseRec.BaseSHA)

		// Attempt 2 starts on a fresh control plane, imports pauseRec, and saves seq 2 at arbitration.
		cp2, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
		require.NoError(t, err)
		require.NoError(t, cp2.ImportCheckpoint(ctx, pauseRec))
		mgr2, err := checkpoint.NewManager(checkpoint.ManagerConfig{
			RunID:       resumeRunID,
			NodeAddr:    resumeNodeAddr,
			RepoURL:     resumeRepoURL,
			StateStore:  cp2,
			GitAdapter:  fakeGit,
			BlobStore:   store,
			ArtifactSvc: artifact.NewService(store, artifact.ServiceOptions{}),
		})
		require.NoError(t, err)
		fakeGit.headSHA = shaPause
		fakeGit.nextCommitSHAs = []string{shaArb}
		arbRec, err := mgr2.SaveCheckpoint(ctx, 1, t.TempDir(), t.TempDir(), nil, session.DiaryInput{
			Completed: []string{"duo_review pause after resume"},
		})
		require.NoError(t, err)
		require.Equal(t, shaBase, arbRec.BaseSHA, "resumed checkpoint must preserve original BaseSHA")
		require.Equal(t, shaPause, arbRec.InitialSHA, "resumed checkpoint InitialSHA tracks resumed HEAD")
		require.NoError(t, cp2.AdvanceEpoch(2))

		fakeGit.nextCommitSHAs = []string{shaFinal}
		outcome, runErr := runApproveE2Directive(t, cp2, fakeGit, store, approveE2Worker(), &runner.ArbitrationResumeDirective{
			Action:        runner.ArbitrationDirectiveApproveE2,
			TriggerRound:  2,
			CheckpointSeq: arbRec.Seq,
			FinalSHA:      arbRec.FinalSHA,
			HasArtifacts:  false,
			ResultJSON:    json.RawMessage(`{"approved":true}`),
		}, shaBase)
		require.NoError(t, runErr)
		require.Equal(t, runner.StatusSucceeded, outcome.Status)
		require.NotEmpty(t, fakeGit.pushedCommits)
	})

	t.Run("legacy paused-base checkpoint accepted when branch descends from current base, rejected otherwise", func(t *testing.T) {
		local, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
		require.NoError(t, err)
		store := &countingBlobStore{Store: local}
		fakeGit := &hostFakeGitAdapter{fakeGitAdapter: newFakeGitAdapter(shaPause)}
		cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
		require.NoError(t, err)
		mgr, err := checkpoint.NewManager(checkpoint.ManagerConfig{
			RunID:       resumeRunID,
			NodeAddr:    resumeNodeAddr,
			RepoURL:     resumeRepoURL,
			StateStore:  cp,
			GitAdapter:  fakeGit,
			BlobStore:   store,
			ArtifactSvc: artifact.NewService(store, artifact.ServiceOptions{}),
		})
		require.NoError(t, err)
		fakeGit.nextCommitSHAs = []string{shaArb}
		arbRec, err := mgr.SaveCheckpoint(ctx, 1, t.TempDir(), t.TempDir(), nil, session.DiaryInput{
			Completed: []string{"legacy resumed checkpoint with paused BaseSHA"},
		})
		require.NoError(t, err)
		require.Equal(t, shaPause, arbRec.BaseSHA)
		require.NoError(t, cp.AdvanceEpoch(2))

		// Unrelated base NOT in checkpoint branch must still be rejected.
		outcome, runErr := runApproveE2Directive(t, cp, fakeGit, store, approveE2Worker(), &runner.ArbitrationResumeDirective{
			Action:        runner.ArbitrationDirectiveApproveE2,
			TriggerRound:  2,
			CheckpointSeq: arbRec.Seq,
			FinalSHA:      arbRec.FinalSHA,
			HasArtifacts:  false,
			ResultJSON:    json.RawMessage(`{"approved":true}`),
		}, shaUnrelatedBase)
		require.Error(t, runErr)
		assert.Contains(t, runErr.Error(), "does not match current base")
		require.Equal(t, runner.StatusFailed, outcome.Status)

		// Original base present as ancestor on the checkpoint branch must succeed.
		fakeGit.branchContains[arbRec.Branch][shaBase] = true
		fakeGit.nextCommitSHAs = []string{shaFinal}
		outcome, runErr = runApproveE2Directive(t, cp, fakeGit, store, approveE2Worker(), &runner.ArbitrationResumeDirective{
			Action:        runner.ArbitrationDirectiveApproveE2,
			TriggerRound:  2,
			CheckpointSeq: arbRec.Seq,
			FinalSHA:      arbRec.FinalSHA,
			HasArtifacts:  false,
			ResultJSON:    json.RawMessage(`{"approved":true}`),
		}, shaBase)
		require.NoError(t, runErr)
		require.Equal(t, runner.StatusSucceeded, outcome.Status)
		require.NotEmpty(t, fakeGit.pushedCommits)
	})
}
