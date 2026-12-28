package run_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	issue185Producer = "worker.w1"
	issue185Consumer = "worker.w2"
	issue185Repo     = "https://github.com/example/sofa.git"
	issue185Report   = "verified checkpoint report\n"
)

// Probe 1: force-succeed wakes the HCL import consumer; DeleteRun is exercised below.
// Probe 2: producer and reader have distinct attempt namespaces for the same artifact ID.
// Probe 3: raw persisted artifact index, independent blob store, and a cold actor activation.
// Probe 4: N/A (the regression covers successful acceptance followed by a failed cross-attempt read).
// Probe 5: real task payload codec, attempt-scoped executor, ZIP restore, and filesystem extraction.
func TestIssue185ForceSucceedArtifactImportAdversarial(t *testing.T) {
	for _, tc := range []struct {
		name                string
		cold                bool
		generation, attempt uint64
	}{
		{name: "direct_blob_g1_a1", generation: 1, attempt: 1},
		{name: "cold_archive_g2_a3", cold: true, generation: 2, attempt: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, fake, reads, newActor := issue185StartArtifactRun(t)
			if tc.generation > 1 {
				failIssue157Node(t, h, fake, issue185Producer, "first generation failed")
				resp, err := h.runActor.RerunNode(h.ctx, &run.RerunNodeReq{NodeAddr: issue185Producer})
				require.NoError(t, err)
				require.True(t, resp.Accepted, resp.ErrorMessage)
			}
			producer := issue185SubmittedWorker(t, h, fake, issue185Producer, tc.generation)
			issue185Checkpoint(t, h, fake, producer, tc.attempt)
			failIssue157Node(t, h, fake, issue185Producer, "QC exhausted")
			if tc.cold {
				h.runActor = newActor()
				h.runClient = run.NewDirectRunClient(h.runActor)
			}
			planKey, ok := loadPersistedRunStateMap(t, h.runSM)["plan_blob_key"].(string)
			require.True(t, ok)
			require.NotEmpty(t, planKey)
			planReads := reads.count(planKey)
			issue185AcceptCheckpoint(t, h)
			if tc.cold {
				require.Greater(t, reads.count(planKey), planReads, "force-succeed must load the cold plan archive")
			}
			issue185CheckArtifactImport(t, h, fake, tc.generation, tc.attempt)
		})
	}
}

func issue185StartArtifactRun(t *testing.T) (*runHarness, *issue157NibClient, *issue185BlobReads, func() *run.RunActor) {
	t.Helper()
	fake := newIssue157NibClient()
	store, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	reads := &issue185BlobReads{Store: store, reads: make(map[string]int)}
	var options run.RunOptions
	h := newRunHarnessTunedWithDeps(t, "run-185-artifact", &sharedRunDeps{blobStore: store, gitAdapter: newFakeGitAdapter()}, func(opts *run.RunOptions) {
		opts.BlobStore = reads
		opts.NodeController = nil
		opts.NibBridge = run.NewNibTaskBridge(fake, time.Now)
		options = *opts
	})
	plan := strings.Replace(issue158ArtifactPlan, "runtime = \"podman\"\n  image   = \"ghcr.io/example/go:1.27\"", `runtime = "host"`, 1)
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, store, h.runID, map[string]string{"main.sofa.hcl": plan})
	resp, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{RunID: h.runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256})
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.ErrorMessage)
	return h, fake, reads, func() *run.RunActor {
		options.BundleCacheRoot = filepath.Join(t.TempDir(), "cold-bundles")
		actor := run.NewRunActor(options)
		actor.SetID(h.runID)
		actor.SetStateManager(h.runSM)
		return actor
	}
}

func issue185SubmittedWorker(t *testing.T, h *runHarness, fake *issue157NibClient, addr string, generation uint64) model.TaskSpec {
	t.Helper()
	_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "issue185 dispatch"})
	require.NoError(t, err)
	for _, spec := range fake.submissions() {
		payload, err := runner.DecodeSofaWorkerTaskPayload(spec.Payload)
		require.NoError(t, err)
		if payload.NodeAddr == addr && (generation == 0 || spec.Generation == generation) {
			return spec
		}
	}
	t.Fatalf("no dispatched task for %s generation %d", addr, generation)
	return model.TaskSpec{}
}

func issue185Checkpoint(t *testing.T, h *runHarness, fake *issue157NibClient, producer model.TaskSpec, attempt uint64) {
	t.Helper()
	const seq = uint64(4)
	scope := fmt.Sprintf("g%d-a%d", producer.Generation, attempt)
	staging := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(staging, "report.txt"), []byte(issue185Report), 0o600))
	snapshot, err := artifact.NewService(h.blobStore, artifact.ServiceOptions{}).SnapshotStagingDir(
		h.ctx, fmt.Sprintf("%s/runs/%s/checkpoints/%s/seq-4/artifacts.zip", scope, h.runID, issue185Producer), staging)
	require.NoError(t, err)
	require.NotNil(t, snapshot)
	key := fmt.Sprintf("%s/%s/checkpoints/%d.json", producer.TaskID, scope, seq)
	digest, key := putIssue157CheckpointRecord(t, h, key, checkpoint.CheckpointRecord{
		Seq: seq, Epoch: producer.Generation, Status: checkpoint.StatusComplete,
		Branch:   git.CheckpointBranchName(h.runID, issue185Producer, producer.Generation),
		FinalSHA: issue158FinalSHA, ArtifactsSnapshot: snapshot,
	})
	fake.setCheckpoint(producer.TaskID, issue157Checkpoint{seq: seq, digest: digest, blobKey: key})
	fake.setCheckpointHistory(producer.TaskID, task.CheckpointRef{
		Seq: seq, Generation: producer.Generation, Attempt: attempt, BlobKey: key, OutcomeDigest: digest,
	})
	issue158PutVerifiedMarker(t, h, key, seq, issue158FinalSHA)
}

func issue185AcceptCheckpoint(t *testing.T, h *runHarness) {
	t.Helper()
	resp, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{NodeAddr: issue185Producer, Reason: issue158Reason})
	require.NoError(t, err)
	require.True(t, resp.Succeeded, resp.ErrorMessage)
	require.True(t, resp.ForceAccepted)
}

func issue185CheckArtifactImport(t *testing.T, h *runHarness, fake *issue157NibClient, generation, attempt uint64) {
	t.Helper()
	summary := qcNodeSummary(t, h, issue185Producer)
	require.Len(t, summary.Artifacts, 1)
	art := summary.Artifacts[0]
	var persisted map[string]artifact.PublishedArtifact
	require.NoError(t, json.Unmarshal([]byte(toJSONString(t, loadPersistedRunStateMap(t, h.runSM)["published_artifacts"])), &persisted))
	require.Contains(t, persisted, art.ID)
	require.Equal(t, art.BlobKey, persisted[art.ID].BlobKey)
	rawKey := fmt.Sprintf("runs/%s/artifacts/%s.zip", h.runID, art.ID)
	consumer := issue185SubmittedWorker(t, h, fake, issue185Consumer, 0)
	payload, err := runner.DecodeSofaWorkerTaskPayload(consumer.Payload)
	require.NoError(t, err)
	require.Len(t, payload.Imports, 1)
	require.Len(t, payload.Imports[0].Sources, 1)
	require.Equal(t, art, payload.Imports[0].Sources[0].Artifact)

	const readerAttempt = uint64(7)
	workerReads := &issue185BlobReads{Store: h.blobStore, reads: make(map[string]int)}
	launch := &issue185ImportObserver{}
	exec := &runner.SofaWorkerExecutor{BlobStore: workerReads, GitAdapter: newIssue157WorkerGitAdapter(shaBase),
		SandboxEngine: issue157SandboxEngine{}, SessionLauncher: launch}
	outcome, runErr := exec.Execute(h.ctx, nibworker.AssignedTask{
		TaskID: consumer.TaskID, Spec: consumer, Generation: consumer.Generation, Attempt: readerAttempt,
		LeaseID: "issue185-import-lease", LeaseKey: "issue185-import-lease-key",
	}, issue185ImportRuntime{})
	if art.BlobKey == rawKey {
		_, err := h.blobStore.Stat(h.ctx, rawKey)
		require.NoError(t, err, "the bytes were published, but in the wrong namespace")
		readerKey := fmt.Sprintf("g%d-a%d/%s", consumer.Generation, readerAttempt, rawKey)
		require.Positive(t, workerReads.count(readerKey), "executor must attempt the reader-scoped key")
		require.Equal(t, model.TaskStatusFailed, outcome.Status)
		require.ErrorContains(t, runErr, "blob: not found")
		require.Empty(t, launch.contents)
	}

	wantKey := fmt.Sprintf("g%d-a%d/%s", generation, attempt, rawKey)
	assert.Equal(t, wantKey, persisted[art.ID].BlobKey)
	_, err = h.blobStore.Stat(h.ctx, wantKey)
	assert.NoError(t, err)
	assert.Positive(t, workerReads.count(wantKey), "executor must read the producer-scoped key")
	assert.ErrorIs(t, runErr, errIssue185ImportObserved, "the worker must reach session launch after staging its imports")
	assert.Equal(t, issue185Report, launch.contents)
}

// This fixture stops at session launch, before a worker needs runtime services.
type issue185ImportRuntime struct{}

func (issue185ImportRuntime) Sandboxes() nibworker.SandboxManager    { return nil }
func (issue185ImportRuntime) LLMProxy() nibworker.LLMProxyManager    { return nil }
func (issue185ImportRuntime) Artifacts() nibworker.ArtifactStore     { return nil }
func (issue185ImportRuntime) Checkpoints() nibworker.CheckpointStore { return nil }
func (issue185ImportRuntime) Events() nibworker.EventSink            { return nil }
func (issue185ImportRuntime) Decisions() nibworker.DecisionClient    { return nil }
func (issue185ImportRuntime) PauseRequested() <-chan struct{}        { return nil }

var errIssue185ImportObserved = errors.New("stop fixture after successful import staging")

type issue185ImportObserver struct{ contents string }

func (s *issue185ImportObserver) Launch(_ context.Context, req runner.SessionLaunchRequest) (runner.SessionHandle, error) {
	data, err := os.ReadFile(filepath.Join(req.MountLayout.ImportsDir, "report.txt"))
	if err != nil {
		return nil, err
	}
	s.contents = string(data)
	return nil, errIssue185ImportObserved
}

type issue185BlobReads struct {
	blob.Store
	mu    sync.Mutex
	reads map[string]int
}

func (s *issue185BlobReads) Get(ctx context.Context, key, digest string) (io.ReadCloser, blob.ObjectMeta, error) {
	s.mu.Lock()
	s.reads[key]++
	s.mu.Unlock()
	return s.Store.Get(ctx, key, digest)
}

func (s *issue185BlobReads) count(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads[key]
}

func (s *issue185BlobReads) List(ctx context.Context, prefix string) ([]string, error) {
	lister, ok := s.Store.(blob.KeyLister)
	if !ok {
		return nil, blob.ErrUnsupportedOperation
	}
	return lister.List(ctx, prefix)
}

func TestIssue185ForceSucceedDeleteRunRefKinds(t *testing.T) {
	h, fake, _, newActor := issue185StartArtifactRun(t)
	producer := issue185SubmittedWorker(t, h, fake, issue185Producer, 1)
	issue185Checkpoint(t, h, fake, producer, 1)
	failIssue157Node(t, h, fake, issue185Producer, "QC exhausted")
	issue185AcceptCheckpoint(t, h)
	h.runActor = newActor()
	h.runClient = run.NewDirectRunClient(h.runActor)
	node := qcNodeSummary(t, h, issue185Producer)
	want := map[string]run.RefKind{
		git.BaseBranchName(h.runID, issue185Producer):                         run.RefKindBase,
		git.WorkBranchName(h.runID, issue185Producer):                         run.RefKindWork,
		git.CandidateBranchName(h.runID, issue185Producer, node.CurrentEpoch): run.RefKindCandidate,
	}
	state, err := h.runActor.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	sibling := git.BaseBranchName("run-185-sibling", issue185Producer)
	require.NoError(t, h.gitAdapter.AnchorBranchAtCommit(h.ctx, issue185Repo, node.BaseSHA, sibling, "", git.AuthConfig{}))
	require.Len(t, node.Artifacts, 1)
	runArtifactKey := node.Artifacts[0].BlobKey
	require.NotEmpty(t, runArtifactKey)
	_, statErr := h.blobStore.Stat(h.ctx, runArtifactKey)
	require.NoError(t, statErr, "force-succeed must have published the run artifact")
	checkpointSnapshotKey := fmt.Sprintf("g1-a1/runs/%s/checkpoints/%s/seq-4/artifacts.zip", h.runID, issue185Producer)
	_, statErr = h.blobStore.Stat(h.ctx, checkpointSnapshotKey)
	require.NoError(t, statErr)
	siblingBlobKey := fmt.Sprintf("g1-a1/runs/run-185-sibling/artifacts/%s.zip", node.Artifacts[0].ID)
	_, statErr = h.blobStore.Put(h.ctx, siblingBlobKey, strings.NewReader("sibling"), "")
	require.NoError(t, statErr)
	before := issue185RemoteRefs(h)
	resp, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{})
	require.NoError(t, err)
	require.True(t, resp.Deleted, resp.ErrorMessage)
	_, statErr = h.blobStore.Stat(h.ctx, runArtifactKey)
	require.ErrorIs(t, statErr, blob.ErrNotFound, "DeleteRun must reclaim the force-succeed artifact ZIP")
	_, statErr = h.blobStore.Stat(h.ctx, checkpointSnapshotKey)
	require.ErrorIs(t, statErr, blob.ErrNotFound, "DeleteRun must reclaim the attempt-scoped checkpoint ZIP")
	_, statErr = h.blobStore.Stat(h.ctx, siblingBlobKey)
	require.NoError(t, statErr, "DeleteRun must leave a sibling run's scoped object")
	after := issue185RemoteRefs(h)
	require.Equal(t, node.BaseSHA, after[sibling], "deletion must leave the other run's anchor")
	got := make(map[string]run.RefKind)
	for _, entry := range state.Ledger.Entries {
		if _, ok := want[entry.Branch]; ok {
			require.Equal(t, issue185Producer, entry.OwnerNode)
			require.True(t, entry.Registered)
			got[entry.Branch] = entry.Kind
		}
	}
	assert.Equal(t, want, got, "base, work and candidate refs must have independent ownership")
	for branch, kind := range want {
		expectedSHA := issue158FinalSHA
		if kind == run.RefKindBase {
			expectedSHA = node.BaseSHA
		}
		assert.Equal(t, expectedSHA, before[branch], "published ref %s", branch)
		assert.NotContains(t, after, branch, "DeleteRun must reclaim its own ref")
	}
}

func issue185RemoteRefs(h *runHarness) map[string]string {
	h.gitAdapter.mu.Lock()
	defer h.gitAdapter.mu.Unlock()
	refs := make(map[string]string)
	for key, sha := range h.gitAdapter.branchSHAs {
		if branch, ok := strings.CutPrefix(key, issue185Repo+"\x00"); ok {
			refs[branch] = sha
		}
	}
	return refs
}
