package run_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
	"github.com/stretchr/testify/require"
)

func TestIssue197_ForceSucceedGatekeeperLineageAdversarial(t *testing.T) {
	// Probe 1: ForceSucceedNode promotes only the selected checkpoint and leaves a rejection FAILED.
	// Probe 2: local and actor checkpoint sequences diverge; evidence must bind to the actor reference.
	// Probe 3: check Git promotion independently of the returned verification flag.
	// Probe 4: corrupt lineage or a mismatched sidecar must leave Git untouched.
	// Probe 5: RunActor reads serialized records and markers through the blob store.
	for _, tc := range []struct {
		name              string
		latest, markerSeq uint64
		newSHA, badDigest bool
		expireTask        bool
		embedded          bool
		verified          bool
	}{
		{name: "embedded_without_sidecar", latest: 9, embedded: true, verified: true},
		{name: "embedded_wrong_sha", latest: 9, embedded: true, newSHA: true},
		{name: "latest_actor_seq", latest: 9, markerSeq: 9, verified: true},
		{name: "same_commit_after_resume", latest: 9, markerSeq: 7, verified: true},
		{name: "persisted_lineage_after_task_expiry", latest: 9, markerSeq: 7, expireTask: true, verified: true},
		{name: "different_commit", latest: 9, markerSeq: 7, newSHA: true},
		{name: "wrong_marker_sequence", latest: 9, markerSeq: 6},
		{name: "corrupt_source_checkpoint", latest: 9, markerSeq: 7, badDigest: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newIssue157NibClient()
			h := startIssue157Run(t, "run-197-"+strings.ReplaceAll(tc.name, "_", "-"), fake)
			const addr = "worker.w1"
			w1 := failIssue157Node(t, h, fake, addr, "QC negotiation exhausted after decision resume")
			sha := issue158FinalSHA
			if tc.newSHA {
				sha = strings.Repeat("b", 40)
			}
			older := issue197PutRecord(t, h, 1, 7, 4, issue158FinalSHA)
			latest := issue197PutRecord(t, h, 2, tc.latest, 5, sha)
			markerKey := older.BlobKey
			if tc.markerSeq == tc.latest {
				markerKey = latest.BlobKey
			}
			if tc.embedded {
				data, err := json.Marshal(struct {
					checkpoint.CheckpointRecord
					Verification checkpoint.GatekeeperVerification `json:"gatekeeper_verification"`
				}{
					CheckpointRecord: checkpoint.CheckpointRecord{Seq: 5, Epoch: 1, Status: checkpoint.StatusComplete, FinalSHA: sha},
					Verification:     checkpoint.GatekeeperVerification{Version: 1, Verified: true, CheckpointSeq: 5, CheckpointSHA: issue158FinalSHA, TreeSHA: issue158TestTreeSHA, Epoch: 1},
				})
				require.NoError(t, err)
				latest.OutcomeDigest, latest.BlobKey = putIssue157RawBlob(t, h, latest.BlobKey, data)
			} else {
				issue158PutVerifiedMarker(t, h, markerKey, tc.markerSeq, issue158FinalSHA)
			}
			if tc.badDigest {
				older.OutcomeDigest = strings.Repeat("b", 64)
			}
			fake.setCheckpoint(w1.TaskID, issue157Checkpoint{seq: latest.Seq, digest: latest.OutcomeDigest, blobKey: latest.BlobKey})
			fake.setCheckpointHistory(w1.TaskID, older, latest)
			if tc.expireTask {
				require.NoError(t, h.runActor.ReconcileNibTerminalReceipts(h.ctx))
				fake.setGetTaskErrFor(w1.TaskID, &nibclient.APIError{Code: "TASK_NOT_FOUND", Message: "task expired"})
			}

			before := len(issue158Anchors(h.gitAdapter))
			resp, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
				NodeAddr: addr, Reason: issue158Reason, ExpectedCheckpointSHA: sha,
			})
			require.NoError(t, err)
			if !tc.verified {
				require.Equal(t, run.ErrCodeGatekeeperUnverified, resp.ErrorCode)
				require.False(t, resp.Succeeded)
				require.Equal(t, run.StatusFailed, qcNodeSummary(t, h, addr).Status)
				require.Len(t, issue158Anchors(h.gitAdapter), before)
				return
			}
			require.True(t, resp.Succeeded, resp.ErrorMessage)
			require.True(t, resp.GatekeeperVerified)
			require.Equal(t, sha, resp.CommitSHA)
			require.EqualValues(t, 5, resp.CheckpointSeq, "keep the newest diary's local sequence")
			anchors := issue158Anchors(h.gitAdapter)
			require.Greater(t, len(anchors), before)
			require.True(t, slices.ContainsFunc(anchors[before:], func(anchor string) bool {
				return strings.HasSuffix(anchor, "\x00"+resp.WorkBranch+"\x00"+sha)
			}), "%v", anchors[before:])
		})
	}
}

func issue197PutRecord(t *testing.T, h *runHarness, attempt, actorSeq, localSeq uint64, sha string) task.CheckpointRef {
	t.Helper()
	key := fmt.Sprintf("g1-a%d/%s", attempt, issue158BlobKey(h.runID, "worker.w1", localSeq))
	digest, key := putIssue157CheckpointRecord(t, h, key, checkpoint.CheckpointRecord{
		Seq: localSeq, Epoch: 1, Status: checkpoint.StatusComplete, Branch: "candidate/worker.w1", FinalSHA: sha,
	})
	return task.CheckpointRef{Seq: actorSeq, OutcomeDigest: digest, BlobKey: key, Generation: 1, Attempt: attempt}
}

type issue197ReadFault struct {
	blob.Store
	key   string
	fired atomic.Bool
}

func (s *issue197ReadFault) Get(ctx context.Context, key, digest string) (io.ReadCloser, blob.ObjectMeta, error) {
	if key == s.key && !s.fired.Swap(true) {
		return nil, blob.ObjectMeta{}, errors.New("temporary object storage timeout")
	}
	return s.Store.Get(ctx, key, digest)
}

func TestIssue197_ForceSucceedRetriesInconclusiveProof(t *testing.T) {
	for _, scenario := range []string{"checkpoint_read", "sidecar_read", "later_witness", "explicit_override"} {
		t.Run(scenario, func(t *testing.T) {
			fault := &issue197ReadFault{}
			fake := newIssue157NibClient()
			h := newRunHarnessTunedWithDeps(t, "run-197-"+scenario, nil, func(opts *run.RunOptions) {
				opts.NodeController = nil
				opts.BlobStore = fault
				opts.NibBridge = run.NewNibTaskBridge(fake, time.Now)
			})
			fault.Store = h.blobStore
			meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{"main.sofa.hcl": issue157ThreeWorkerPlan})
			_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{RunID: h.runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256})
			require.NoError(t, err)
			w1 := failIssue157Node(t, h, fake, "worker.w1", "terminal QC failure")
			latest := issue197PutRecord(t, h, 2, 10, 9, issue158FinalSHA)
			older := issue197PutRecord(t, h, 1, 8, 7, issue158FinalSHA)
			issue158PutVerifiedMarker(t, h, older.BlobKey, older.Seq, issue158FinalSHA)
			fault.key = older.BlobKey
			if scenario == "sidecar_read" {
				fault.key = checkpoint.GatekeeperMarkerKey(older.BlobKey)
			}
			history := []task.CheckpointRef{older, latest}
			if scenario == "later_witness" {
				last := issue197PutRecord(t, h, 1, 6, 5, issue158FinalSHA)
				issue158PutVerifiedMarker(t, h, last.BlobKey, last.Seq, issue158FinalSHA)
				history = append(history, last)
			}
			fake.setCheckpoint(w1.TaskID, issue157Checkpoint{seq: latest.Seq, digest: latest.OutcomeDigest, blobKey: latest.BlobKey})
			fake.setCheckpointHistory(w1.TaskID, history...)
			before := len(issue158Anchors(h.gitAdapter))
			req := &run.ForceSucceedNodeReq{NodeAddr: "worker.w1", Reason: issue158Reason, AllowUnverifiedGatekeeper: scenario == "explicit_override"}
			resp, err := h.runActor.ForceSucceedNode(h.ctx, req)
			if scenario == "checkpoint_read" || scenario == "sidecar_read" {
				require.ErrorIs(t, err, run.ErrForceSucceedLookupTransient)
				require.Nil(t, resp)
				require.Len(t, issue158Anchors(h.gitAdapter), before)
				require.Equal(t, run.StatusFailed, qcNodeSummary(t, h, "worker.w1").Status)
				resp, err = h.runActor.ForceSucceedNode(h.ctx, req)
			}
			require.NoError(t, err)
			require.True(t, fault.fired.Load())
			require.True(t, resp.Succeeded, resp.ErrorMessage)
			require.Equal(t, scenario != "explicit_override", resp.GatekeeperVerified)
			require.EqualValues(t, 9, resp.CheckpointSeq)
			require.Equal(t, issue158FinalSHA, resp.CommitSHA)
			anchors := issue158Anchors(h.gitAdapter)
			require.True(t, slices.ContainsFunc(anchors[before:], func(anchor string) bool {
				return strings.HasSuffix(anchor, "\x00"+resp.WorkBranch+"\x00"+issue158FinalSHA)
			}))
		})
	}
}

// A real TaskWorker should not need permission to fetch the legacy adjacent object.
type issue197ScopedBlobStore struct{ blob.Store }

func (s issue197ScopedBlobStore) Get(ctx context.Context, key, digest string) (io.ReadCloser, blob.ObjectMeta, error) {
	if strings.HasSuffix(key, checkpoint.GatekeeperMarkerSuffix) {
		return nil, blob.ObjectMeta{}, errors.New("scoped store denies sidecar GET")
	}
	return s.Store.Get(ctx, key, digest)
}

func (s issue197ScopedBlobStore) Put(ctx context.Context, key string, r io.Reader, digest string) (blob.ObjectMeta, error) {
	if strings.HasSuffix(key, checkpoint.GatekeeperMarkerSuffix) {
		return blob.ObjectMeta{}, errors.New("scoped store denies sidecar PUT")
	}
	return s.Store.Put(ctx, key, r, digest)
}

type issue197CleanGit struct{ *issue157WorkerGitAdapter }

func (g issue197CleanGit) CommitAllAndPush(ctx context.Context, dir, repo, branch, _ string, auth git.AuthConfig) (string, bool, error) {
	sha, err := g.HeadSHA(ctx, dir)
	if err != nil {
		return "", false, err
	}
	return sha, false, g.PushCommit(ctx, dir, repo, branch, sha, "", auth)
}

func TestIssue197_InheritedActorSequenceSurvivesFreshGeneration(t *testing.T) {
	for _, tc := range []struct {
		name      string
		markerSeq uint64
		markerSHA string
		verified  bool
	}{
		{"matching legacy proof", 8, issue158FinalSHA, true},
		{"wrong source sequence", 9, issue158FinalSHA, false},
		{"wrong source SHA", 8, strings.Repeat("b", 40), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newRealNibTestServer(t)
			h := newRealNibRunHarness(t, "run-197-inherit", srv)
			startRealNibPlan(t, h, issue157RealHostPlan)
			old := issue157WaitSubmittedSpec(t, srv, issue157RealNode, 1)
			adapter := issue197CleanGit{newIssue157WorkerGitAdapter(issue157RealBaseSHA)}
			issue197FailWithLegacyCheckpoint(t, h, srv, old, adapter, tc.markerSeq, tc.markerSHA)
			issue197AdoptFailure(t, h, "old generation")
			resp, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{NodeAddr: issue157RealNode, Message: "continue on the same commit"})
			require.NoError(t, err)
			require.True(t, resp.Accepted, resp.ErrorMessage)
			fresh := issue157WaitSubmittedSpec(t, srv, issue157RealNode, 2)
			payload, err := runner.DecodeSofaWorkerTaskPayload(fresh.Payload)
			require.NoError(t, err)
			require.EqualValues(t, 7, payload.ResumeCheckpointSeq, "Git recovery keeps the diary ordinal")
			wk := issue197NewScopedWorker(t, h, srv, fresh, adapter)
			snapshot := issue157StartWorkerTask(t, srv, wk, fresh, "proc-issue197")
			require.Equal(t, model.TaskStatusFailed, snapshot.Terminal.Status)
			require.Contains(t, snapshot.Terminal.ErrorMessage, "provider failed before gatekeeper")
			require.EqualValues(t, 1, snapshot.CheckpointSeq, "fresh generation starts its own actor watermark")
			mirror, data := issue197ReadMirror(t, h, snapshot.CheckpointBlobKey, snapshot.CheckpointDigest)
			require.EqualValues(t, 8, mirror.Seq)
			require.Equal(t, issue158FinalSHA, mirror.FinalSHA)
			proof := runner.GatekeeperTreeFromMirror(data, mirror)
			if tc.verified {
				require.Equal(t, issue158TestTreeSHA, proof)
			} else {
				require.Empty(t, proof)
			}
			issue197AdoptFailure(t, h, "fresh generation")
			issue197AssertPromotion(t, h, issue158FinalSHA, tc.verified)
		})
	}
}

func issue197FailWithLegacyCheckpoint(t *testing.T, h *runHarness, srv *realNibTestServer, spec model.TaskSpec, adapter issue197CleanGit, markerSeq uint64, markerSHA string) {
	t.Helper()
	ctx := h.ctx
	const leaseID, leaseKey = "lease-issue197-g1", "lease-key-issue197-g1"
	bound, err := srv.store.BindLease(ctx, &task.BindLeaseReq{TaskID: spec.TaskID, Generation: spec.Generation, LeaseID: leaseID, LeaseKey: leaseKey})
	require.NoError(t, err)
	require.True(t, bound.Accepted, bound.Reason)
	started, err := srv.store.StartExecution(ctx, &task.StartExecutionReq{TaskID: spec.TaskID, Generation: spec.Generation, Attempt: bound.Attempt, LeaseID: leaseID})
	require.NoError(t, err)
	require.True(t, started.Accepted, started.Reason)
	branch := "sofa/ckpt/" + h.runID + "/worker.w1/e1/g1-a1"
	key := "g1-a1/" + issue158BlobKey(h.runID, issue157RealNode, 7)
	digest, key := putIssue157CheckpointRecord(t, h, key, checkpoint.CheckpointRecord{
		Seq: 7, Epoch: 1, Status: checkpoint.StatusComplete, Branch: branch, FinalSHA: issue158FinalSHA,
	})
	require.NoError(t, adapter.PushCommit(ctx, "", "", branch, issue158FinalSHA, "", git.AuthConfig{}))
	mirrored, err := srv.store.Checkpoint(ctx, &task.CheckpointReq{
		TaskID: spec.TaskID, Generation: spec.Generation, Attempt: bound.Attempt, LeaseID: leaseID,
		CheckpointSeq: 8, BlobKey: key, OutcomeDigest: digest, SavedAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	require.True(t, mirrored.Accepted, mirrored.Reason)
	issue158PutVerifiedMarker(t, h, key, markerSeq, markerSHA)
	finished, err := srv.store.CompleteTask(ctx, &task.CompleteTaskReq{
		TaskID: spec.TaskID, Generation: spec.Generation, Attempt: bound.Attempt, LeaseID: leaseID,
		Status: model.TaskStatusFailed, ErrorMessage: "QC failed after the legacy gatekeeper pass",
	})
	require.NoError(t, err)
	require.True(t, finished.Accepted, finished.Reason)
}

func issue197NewScopedWorker(t *testing.T, h *runHarness, srv *realNibTestServer, spec model.TaskSpec, adapter git.Adapter) *worker.TaskWorker {
	t.Helper()
	launcher := &issue157Launcher{}
	launcher.begin(2, issue157CheckpointingWork("same frozen commit", "continue", "provider failed before gatekeeper"), nil)
	builtin := executor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register(spec.Executor, &runner.SofaWorkerExecutor{
		GitAdapter: adapter, SandboxEngine: issue157SandboxEngine{}, SessionLauncher: launcher,
	}))
	return issue197TaskWorker(t, h, builtin, &recordingWorkerTaskClient{store: srv.store})
}

func issue197TaskWorker(t *testing.T, h *runHarness, builtin *executor.BuiltinExecutor, tasks worker.TaskClient) *worker.TaskWorker {
	t.Helper()
	opts := worker.Options{
		ProcessID: "proc-issue197", AppID: "worker-issue197", Executors: builtin,
		Registry: noopWorkerRegistry{}, Tasks: tasks, BlobStore: h.blobStore,
		SecretResolver: secrets.NewHostResolver(secrets.HostResolverOptions{LookupEnv: func(string) (string, bool) { return "", false }}),
	}
	runner.ApplySofaWorkerOptions(&opts, func(context.Context, string, string, uint64) (blob.Store, error) {
		return issue197ScopedBlobStore{h.blobStore}, nil
	})
	wk, err := worker.NewTaskWorker(opts)
	require.NoError(t, err)
	t.Cleanup(wk.Stop)
	return wk
}

func issue197AdoptFailure(t *testing.T, h *runHarness, reason string) {
	t.Helper()
	_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: reason})
	require.NoError(t, err)
	require.Equal(t, run.StatusFailed, qcNodeSummary(t, h, issue157RealNode).Status)
}

func issue197ReadMirror(t *testing.T, h *runHarness, key, digest string) (checkpoint.CheckpointRecord, []byte) {
	t.Helper()
	reader, _, err := h.blobStore.Get(h.ctx, key, digest)
	require.NoError(t, err)
	defer func() { require.NoError(t, reader.Close()) }()
	data, err := io.ReadAll(reader)
	require.NoError(t, err)
	var record checkpoint.CheckpointRecord
	require.NoError(t, json.Unmarshal(data, &record))
	return record, data
}

func issue197AssertPromotion(t *testing.T, h *runHarness, sha string, verified bool) {
	t.Helper()
	before := len(issue158Anchors(h.gitAdapter))
	resp, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
		NodeAddr: issue157RealNode, Reason: issue158Reason, ExpectedCheckpointSHA: sha,
	})
	require.NoError(t, err)
	anchors := issue158Anchors(h.gitAdapter)
	if !verified {
		require.Equal(t, run.ErrCodeGatekeeperUnverified, resp.ErrorCode)
		require.Len(t, anchors, before)
		return
	}
	require.True(t, resp.Succeeded, "%+v", resp)
	require.True(t, resp.GatekeeperVerified)
	require.Equal(t, sha, resp.CommitSHA)
	require.True(t, slices.ContainsFunc(anchors[before:], func(anchor string) bool {
		return strings.HasSuffix(anchor, "\x00"+resp.WorkBranch+"\x00"+sha)
	}))
}
