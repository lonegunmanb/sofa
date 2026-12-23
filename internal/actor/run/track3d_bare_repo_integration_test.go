//go:build integration

package run_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	actorcfg "github.com/lonegunmanb/sofa/internal/actor/config"
	genmerge "github.com/lonegunmanb/sofa/internal/actor/gen/merge"
	"github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// track3DDropFirstPromotion is the fault injector of the lost-callback scenario. The wrapped
// dispatcher performs the real bare-repo push first; this wrapper then swallows exactly one
// PUBLISH_WORK_PROMOTION result, which is indistinguishable from a callback lost in flight.
type track3DDropFirstPromotion struct {
	inner run.RunCallbackInvoker

	mu      sync.Mutex
	dropped bool
}

func (d *track3DDropFirstPromotion) InvokeOnGitTaskResult(ctx context.Context, runID string, req *run.GitTaskResultReq) (*run.GitTaskResultResp, error) {
	if req != nil && req.Kind == run.GitOpPublishWorkPromotion {
		d.mu.Lock()
		if !d.dropped {
			d.dropped = true
			d.mu.Unlock()
			return &run.GitTaskResultResp{Accepted: true}, nil
		}
		d.mu.Unlock()
	}
	return d.inner.InvokeOnGitTaskResult(ctx, runID, req)
}

func (d *track3DDropFirstPromotion) InvokeOnAfterStepResult(ctx context.Context, runID string, req *run.AfterStepResultNotification) (*run.OnAfterStepResultResp, error) {
	return d.inner.InvokeOnAfterStepResult(ctx, runID, req)
}

func (d *track3DDropFirstPromotion) InvokeOnTrapPollResult(ctx context.Context, runID string, req *run.TrapPollResultReq) (*run.TrapPollResultResp, error) {
	return d.inner.InvokeOnTrapPollResult(ctx, runID, req)
}

func (d *track3DDropFirstPromotion) didDrop() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dropped
}

// track3DDirectMergeController exposes one in-process generated MergeActor behind the Run
// actor's MergeController boundary.
type track3DDirectMergeController struct {
	mu    sync.Mutex
	actor *genmerge.MergeActor
}

func (c *track3DDirectMergeController) set(actor *genmerge.MergeActor) {
	c.mu.Lock()
	c.actor = actor
	c.mu.Unlock()
}

func (c *track3DDirectMergeController) get() (*genmerge.MergeActor, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.actor == nil {
		return nil, fmt.Errorf("track3d: merge actor is not bound")
	}
	return c.actor, nil
}

func (c *track3DDirectMergeController) EnqueueCandidate(ctx context.Context, _, _ string, req *merge.EnqueueCandidateReq) (*merge.EnqueueCandidateResp, error) {
	actor, err := c.get()
	if err != nil {
		return nil, err
	}
	return actor.EnqueueCandidate(ctx, req)
}

func (c *track3DDirectMergeController) CancelByRun(ctx context.Context, _, _ string, req *merge.CancelByRunReq) (*merge.CancelByRunResp, error) {
	actor, err := c.get()
	if err != nil {
		return nil, err
	}
	return actor.CancelByRun(ctx, req)
}

func (c *track3DDirectMergeController) GetMergeState(ctx context.Context, _, _ string) (*merge.GetMergeStateResp, error) {
	actor, err := c.get()
	if err != nil {
		return nil, err
	}
	return actor.GetState(ctx, &merge.GetMergeStateReq{})
}

func (c *track3DDirectMergeController) Recover(ctx context.Context, _, _ string, req *merge.RecoverReq) (*merge.RecoverResp, error) {
	actor, err := c.get()
	if err != nil {
		return nil, err
	}
	return actor.Recover(ctx, req)
}

// track3DMergeNotifier bridges the generated MergeActor back to the RunActor exactly as the Dapr
// notifier does.
type track3DMergeNotifier struct {
	run func() *run.RunActor
}

func (n *track3DMergeNotifier) actor() (*run.RunActor, error) {
	if n.run == nil || n.run() == nil {
		return nil, fmt.Errorf("track3d: run actor is not bound")
	}
	return n.run(), nil
}

func (n *track3DMergeNotifier) RegisterManagedBranch(ctx context.Context, req merge.RegisterManagedBranchReq) error {
	actor, err := n.actor()
	if err != nil {
		return err
	}
	resp, err := actor.RegisterManagedBranch(ctx, &run.RegisterManagedBranchReq{
		RunID:    req.RunID,
		NodeAddr: req.NodeAddr,
		Epoch:    req.Epoch,
		RepoURL:  req.RepoURL,
		Branch:   req.Branch,
		BaseSHA:  req.BaseSHA,
		Kind:     req.Kind,
	})
	if err != nil {
		return err
	}
	if resp == nil || !resp.OK {
		msg := ""
		if resp != nil {
			msg = resp.ErrorMessage
		}
		return fmt.Errorf("register managed merge branch %q: %s", req.Branch, msg)
	}
	return nil
}

func (n *track3DMergeNotifier) OnMergeCandidateResult(ctx context.Context, notice merge.MergeCandidateNotification) (*merge.MergeAckResult, error) {
	actor, err := n.actor()
	if err != nil {
		return nil, err
	}
	resp, err := actor.OnMergeCandidateResult(ctx, &notice)
	if err != nil {
		return nil, err
	}
	return &merge.MergeAckResult{
		Accepted:     resp.Accepted,
		Duplicate:    resp.Duplicate,
		IgnoredStale: resp.IgnoredStale,
		RunStatus:    string(resp.RunStatus),
		ErrorCode:    resp.ErrorCode,
	}, nil
}

type track3DMergeSlots struct {
	mu     sync.Mutex
	next   int
	active map[string]bool
}

func newTrack3DMergeSlots() *track3DMergeSlots {
	return &track3DMergeSlots{active: make(map[string]bool)}
}

func (s *track3DMergeSlots) ClaimSlot(_ context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	leaseID := fmt.Sprintf("track3d-lease-%d", s.next)
	s.active[leaseID] = true
	return &registry.ClaimSlotResp{
		Granted:   true,
		LeaseID:   leaseID,
		LeaseKey:  req.LeaseKey,
		ProcessID: "track3d-merge-process",
		AppID:     "track3d-merge-app",
	}, nil
}

func (s *track3DMergeSlots) ReleaseSlot(_ context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	released := false
	if req.LeaseID != "" && s.active[req.LeaseID] {
		delete(s.active, req.LeaseID)
		released = true
	}
	return &registry.ReleaseSlotResp{Released: released}, nil
}

func (s *track3DMergeSlots) ReportSuspect(_ context.Context, _ *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	return &registry.ReportSuspectResp{Status: registry.StatusSuspect}, nil
}

type track3DMergeWorker struct {
	mu      sync.Mutex
	started []runner.RunMergeCandidateRequest
	aborted []runner.AbortMergeRequest
}

func (w *track3DMergeWorker) RunMergeCandidate(_ context.Context, _ string, req runner.RunMergeCandidateRequest) (runner.RunMergeCandidateResponse, error) {
	w.mu.Lock()
	w.started = append(w.started, req)
	w.mu.Unlock()
	return runner.RunMergeCandidateResponse{Accepted: true, ProcessID: req.ProcessID}, nil
}

func (w *track3DMergeWorker) AbortMergeCandidate(_ context.Context, _ string, req runner.AbortMergeRequest) (runner.AbortMergeResponse, error) {
	w.mu.Lock()
	w.aborted = append(w.aborted, req)
	w.mu.Unlock()
	return runner.AbortMergeResponse{Aborted: true}, nil
}

func (w *track3DMergeWorker) startedRequests() []runner.RunMergeCandidateRequest {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]runner.RunMergeCandidateRequest(nil), w.started...)
}

type track3DMergeConfig struct{}

func (track3DMergeConfig) ResolveForNode(context.Context, *actorcfg.ResolveForNodeReq) (*actorcfg.ResolveForNodeResp, error) {
	return &actorcfg.ResolveForNodeResp{Values: map[string]string{}}, nil
}

type track3DMergeReminders struct{}

func (track3DMergeReminders) RegisterSlotRetryReminder(context.Context, string, string, string, time.Duration, time.Duration) error {
	return nil
}

func (track3DMergeReminders) UnregisterSlotRetryReminder(context.Context, string, string, string) error {
	return nil
}

// track3DPushCommit clones the base branch into a fresh worktree, creates one commit on top of it,
// pushes that commit to the requested bare-repo ref, and returns the commit SHA. Each epoch uses a
// separate worktree so W1 and W2 are guaranteed siblings: neither can inherit the other's files
// through a dirty checkout.
func track3DPushCommit(t *testing.T, bareDir, baseBranch, ref, relPath, body, message string) string {
	t.Helper()
	parent := t.TempDir()
	workDir := filepath.Join(parent, "work")
	runGitCLI(t, parent, "clone", "--branch", baseBranch, bareDir, workDir)
	runGitCLI(t, workDir, "config", "user.name", "track3d-worker")
	runGitCLI(t, workDir, "config", "user.email", "track3d@sofa.local")
	runGitCLI(t, workDir, "config", "commit.gpgsign", "false")
	full := filepath.Join(workDir, filepath.FromSlash(relPath))
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(t, os.WriteFile(full, []byte(body), 0o644))
	runGitCLI(t, workDir, "add", "-A")
	runGitCLI(t, workDir, "commit", "-m", message)
	sha := runGitCLI(t, workDir, "rev-parse", "HEAD")
	runGitCLI(t, workDir, "push", bareDir, sha+":refs/heads/"+ref)
	return sha
}

// track3DReportNodeOutcome drives the exact NodeActor→RunActor notification shape, including the
// managed-branch snapshot that keeps candidate/checkpoint refs in the Run cleanup ledger.
func track3DReportNodeOutcome(
	t *testing.T,
	h *runHarness,
	epoch uint64,
	candidateBranch, commitSHA string,
	branches []run.RefEntry,
) *run.OnNodeEventResp {
	t.Helper()
	resp, err := h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: "worker.impl",
		Epoch:    epoch,
		Status:   run.StatusSucceeded,
		Outcome: &runner.NodeOutcome{
			Status:     runner.StatusSucceeded,
			WorkBranch: candidateBranch,
			CommitSHA:  commitSHA,
		},
		RegisteredBranches: branches,
		OccurredAt:         time.Now().UTC(),
	})
	require.NoError(t, err)
	return resp
}

func track3DBarePathExists(t *testing.T, bareDir, sha, path string) bool {
	t.Helper()
	cmd := exec.Command("git", "-C", bareDir, "-c", "safe.bareRepository=all", "cat-file", "-e", sha+":"+path)
	err := cmd.Run()
	if err == nil {
		return true
	}
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, "git cat-file failed for a reason other than a missing path")
	return false
}

func track3DIsAncestor(t *testing.T, bareDir, ancestor, descendant string) bool {
	t.Helper()
	cmd := exec.Command("git", "-C", bareDir, "-c", "safe.bareRepository=all", "merge-base", "--is-ancestor", ancestor, descendant)
	err := cmd.Run()
	if err == nil {
		return true
	}
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, "git merge-base failed for a reason other than a negative ancestor test")
	require.Equal(t, 1, exitErr.ExitCode(), "merge-base --is-ancestor must answer 0/1")
	return false
}

func track3DManagedRefs(t *testing.T, bareDir, runID string) []string {
	t.Helper()
	segment := git.RunBranchSegment(runID)
	prefixes := []string{
		"refs/heads/sofa/work/" + segment + "/",
		"refs/heads/sofa/ckpt/" + segment + "/",
		"refs/heads/sofa/base/" + segment + "/",
		"refs/heads/sofa/candidate/" + segment + "/",
	}
	var refs []string
	for _, prefix := range prefixes {
		out := runGitCLI(t, bareDir, "-c", "safe.bareRepository=all", "for-each-ref", "--format=%(refname)", prefix)
		for _, line := range strings.Split(out, "\n") {
			if line = strings.TrimSpace(line); line != "" {
				refs = append(refs, line)
			}
		}
	}
	return refs
}

// TestTrack3D_BareRepoLateEpoch1LostPromoteAndEpoch2Merge is the closing end-to-end test for
// Issue #58 Track 3d. It deliberately interleaves a lost first promotion callback, an Epoch 2
// take-over, and a late Epoch 1 replay against a real bare Git repository, then proves that the
// integrated target and the final cleanup can only ever reflect W2.
func TestTrack3D_BareRepoLateEpoch1LostPromoteAndEpoch2Merge(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	runID := "run-it-058-6-track3d"
	bareDir, _, baseSHA := initAnchorRepoIT(t)

	hclBody := fmt.Sprintf(`
source "project" {
  url    = %q
  branch = "main"
}

sandbox "local_env" {
  runtime = "podman"
  image   = "alpine:latest"
  network = "bridge"
}

harness "copilot" {}

worker "impl" {
  upstream       = source.project
  model          = "fake-model"
  system_prompt  = "Implement"
  writable_paths = ["allowed/**"]
}

merge "integrate" {
  upstream = source.project
  sources  = [worker.impl]
}

output "final_branch" {
  value = merge.integrate.work_branch
}
`, bareDir)

	var (
		realAdapter git.Adapter
		dispatcher  *run.DefaultTaskDispatcher
		invoker     = &run.LocalRunCallbackInvoker{}
		dropper     = &track3DDropFirstPromotion{inner: invoker}
		mergeCtrl   = &track3DDirectMergeController{}
	)
	h := newRunHarnessTunedWithDeps(t, runID, nil, func(opts *run.RunOptions) {
		realAdapter = git.NewCLIAdapter(git.CLIAdapterOptions{})
		dispatcher = run.NewDefaultTaskDispatcher(run.TaskDispatcherOptions{
			GitAdapter:       realAdapter,
			ConfigManager:    opts.ConfigManager,
			ActionDispatcher: opts.ActionDispatcher,
			ProcessLister:    opts.ProcessLister,
			Callbacks:        dropper,
		})
		opts.GitAdapter = realAdapter
		opts.TaskDispatcher = dispatcher
		opts.MergeController = mergeCtrl
	})
	invoker.Actor = h.runActor

	mergeSlots := newTrack3DMergeSlots()
	mergeWorker := &track3DMergeWorker{}
	notifier := &track3DMergeNotifier{run: func() *run.RunActor { return h.runActor }}
	mergeActorID, err := merge.MergeActorID(bareDir, git.WorkBranchName(runID, "merge.integrate"))
	require.NoError(t, err)
	mergeActor := genmerge.NewMergeActor(genmerge.Options{
		ConfigResolver:    track3DMergeConfig{},
		SlotManager:       mergeSlots,
		WorkerDispatcher:  mergeWorker,
		RunNotifier:       notifier,
		ReminderScheduler: track3DMergeReminders{},
		BlobStore:         h.blobStore,
		SlotRetryInterval: 50 * time.Millisecond,
		BaseContext:       func() context.Context { return context.Background() },
	})
	mergeActor.SetID(mergeActorID)
	mergeActor.SetStateManager(newMemoryStateManager())
	mergeCtrl.set(mergeActor)

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": hclBody,
	})
	_, err = h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	pump := func(reason string) {
		t.Helper()
		_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: reason})
		require.NoError(t, err)
		dispatcher.Wait()
	}

	// Drive initialization (ref resolution + durable base anchor) until worker.impl is dispatched.
	require.Eventually(t, func() bool {
		pump("track3d-start")
		return h.nodeCtrl.snapshot(h.runID, "worker.impl").startCalls > 0
	}, 20*time.Second, 20*time.Millisecond, "worker.impl was never dispatched")

	candidateE1 := git.CandidateBranchName(runID, "worker.impl", 1)
	candidateE2 := git.CandidateBranchName(runID, "worker.impl", 2)
	workRef := git.WorkBranchName(runID, "worker.impl")
	ckptE1 := git.CheckpointBranchName(runID, "worker.impl", 1)
	ckptE2 := git.CheckpointBranchName(runID, "worker.impl", 2)

	// ---- Step 1 (Epoch 1): W1 candidate + lost first promotion callback ----
	w1 := track3DPushCommit(t, bareDir, "main", candidateE1, "allowed/w1.txt", "w1-content\n", "epoch 1 work")
	runGitCLI(t, bareDir, "-c", "safe.bareRepository=all", "push", bareDir, w1+":refs/heads/"+ckptE1)
	resp := track3DReportNodeOutcome(t, h, 1, candidateE1, w1, []run.RefEntry{
		{RepoURL: bareDir, Branch: candidateE1, BaseSHA: baseSHA, Kind: run.RefKindCandidate, OwnerNode: "worker.impl", Epoch: 1, Registered: true},
		{RepoURL: bareDir, Branch: ckptE1, BaseSHA: w1, Kind: run.RefKindCheckpoint, OwnerNode: "worker.impl", Epoch: 1, Registered: true},
	})
	require.True(t, resp.Accepted)

	require.Eventually(t, func() bool {
		pump("track3d-epoch1-complete")
		return itBareRevParse(t, bareDir, "refs/heads/"+workRef) == w1
	}, 20*time.Second, 20*time.Millisecond, "the first promotion push must land on the real bare remote")
	assert.True(t, dropper.didDrop(), "the first promotion callback must be intentionally lost")
	assert.Equal(t, w1, itBareRevParse(t, bareDir, "refs/heads/"+candidateE1))

	// ---- Step 2a (rework): advance the source to Epoch 2 ----
	_, err = h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
		RunID:          runID,
		MergeNodeAddr:  "merge.integrate",
		MergeEpoch:     1,
		SourceNodeAddr: "worker.impl",
		SourceEpoch:    1,
		TargetBranch:   git.WorkBranchName(runID, "merge.integrate"),
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusReworkSource,
			TargetBranch:    git.WorkBranchName(runID, "merge.integrate"),
			LatestTargetSHA: baseSHA,
			FailureReport:   "epoch 1 requires rework",
		},
		OccurredAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		pump("track3d-rework")
		return h.nodeCtrl.snapshot(h.runID, "worker.impl").epoch == 2
	}, 20*time.Second, 20*time.Millisecond, "the rework must advance worker.impl to epoch 2")

	// ---- Step 2b (Epoch 2): W2 candidate from the same base, while W1 stays in the remote ----
	w2 := track3DPushCommit(t, bareDir, "main", candidateE2, "allowed/w2.txt", "w2-content\n", "epoch 2 work")
	require.NotEqual(t, w1, w2)
	runGitCLI(t, bareDir, "-c", "safe.bareRepository=all", "push", bareDir, w2+":refs/heads/"+ckptE2)
	resp = track3DReportNodeOutcome(t, h, 2, candidateE2, w2, []run.RefEntry{
		{RepoURL: bareDir, Branch: candidateE2, BaseSHA: baseSHA, Kind: run.RefKindCandidate, OwnerNode: "worker.impl", Epoch: 2, Registered: true},
		{RepoURL: bareDir, Branch: ckptE2, BaseSHA: w2, Kind: run.RefKindCheckpoint, OwnerNode: "worker.impl", Epoch: 2, Registered: true},
	})
	require.True(t, resp.Accepted)

	// ---- Step 2c: the stalled Epoch 1 resumes, pushes its candidate again and reports late ----
	runGitCLI(t, bareDir, "-c", "safe.bareRepository=all", "push", bareDir, w1+":refs/heads/"+candidateE1)
	late := track3DReportNodeOutcome(t, h, 1, candidateE1, w1, []run.RefEntry{
		{RepoURL: bareDir, Branch: candidateE1, BaseSHA: baseSHA, Kind: run.RefKindCandidate, OwnerNode: "worker.impl", Epoch: 1, Registered: true},
	})
	assert.False(t, late.Accepted)
	assert.True(t, late.StaleEpoch, "the late epoch 1 report must be fenced as stale")
	assert.Equal(t, w1, itBareRevParse(t, bareDir, "refs/heads/"+candidateE1),
		"the late candidate push may only replay its own ref")

	// ---- Step 3a: reconcile the lost W1 callback, then promote W2 ----
	h.clock.Advance(run.GitOpInFlightGrace + time.Second)
	require.Eventually(t, func() bool {
		pump("track3d-lost-callback-reconcile")
		return itBareRevParse(t, bareDir, "refs/heads/"+workRef) == w2
	}, 30*time.Second, 20*time.Millisecond, "the shared work ref must converge to W2 after the lost callback")

	// All three refs coexist: the candidate namespace never collides with the shared work ref.
	assert.Equal(t, w1, itBareRevParse(t, bareDir, "refs/heads/"+candidateE1))
	assert.Equal(t, w2, itBareRevParse(t, bareDir, "refs/heads/"+candidateE2))
	assert.Equal(t, w2, itBareRevParse(t, bareDir, "refs/heads/"+workRef))
	assert.True(t, track3DBarePathExists(t, bareDir, w1, "allowed/w1.txt"), "W1 fixture must contain allowed/w1.txt")
	assert.False(t, track3DBarePathExists(t, bareDir, w2, "allowed/w1.txt"), "W2 fixture must be a sibling of W1, not a descendant")
	assert.True(t, track3DBarePathExists(t, bareDir, w2, "allowed/w2.txt"), "W2 fixture must contain allowed/w2.txt")

	// ---- Step 3b: the Epoch 2 candidate reaches the real MergeActor ----
	require.Eventually(t, func() bool {
		pump("track3d-merge-enqueue")
		return len(mergeWorker.startedRequests()) > 0
	}, 30*time.Second, 20*time.Millisecond, "RunActor never enqueued the Epoch 2 candidate")

	started := mergeWorker.startedRequests()
	req := started[0]
	assert.Equal(t, candidateE2, req.CandidateBranch)
	assert.Equal(t, w2, req.CandidateCommitSHA, "MergeActor must carry the control-plane-approved W2 SHA")

	mergeResult, err := runner.ExecuteMergeCandidate(ctx, runner.MergeCandidateRequest{
		RunID:              req.RunID,
		MergeNodeAddr:      req.MergeNodeAddr,
		Epoch:              req.Epoch,
		RepoURL:            req.RepoURL,
		BasedSource:        req.BasedSource,
		BaseSHA:            req.BaseSHA,
		CandidateBranch:    req.CandidateBranch,
		CandidateCommitSHA: req.CandidateCommitSHA,
		Strategy:           req.Strategy,
		Auth:               req.Auth,
		SandboxEngine:      &itSandboxEngine{},
		GitAdapter:         realAdapter,
		TempRoot:           t.TempDir(),
	})
	require.NoError(t, err)
	require.Equal(t, runner.MergeStatusSucceeded, mergeResult.Status, mergeResult.FailureReport)

	report := &runner.MergeOutcomeReport{
		RequestID:       req.RequestID,
		RunID:           req.RunID,
		MergeNodeAddr:   req.MergeNodeAddr,
		Epoch:           req.Epoch,
		CandidateBranch: req.CandidateBranch,
		LeaseID:         req.LeaseID,
		LeaseKey:        req.LeaseKey,
		ProcessID:       req.ProcessID,
		Result:          mergeResult,
	}
	_, err = mergeActor.ReportCandidateResult(ctx, report)
	require.NoError(t, err)

	// ---- Step 3c: the integration is strictly W2 content, with zero W1 leakage ----
	mergeTarget := git.WorkBranchName(runID, "merge.integrate")
	require.Eventually(t, func() bool {
		pump("track3d-merge-report")
		st, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
		return err == nil && st != nil && st.Status == run.RunStatusSucceeded
	}, 30*time.Second, 20*time.Millisecond, "the Run never reached SUCCEEDED after the merge result")

	targetTip := itBareRevParse(t, bareDir, "refs/heads/"+mergeTarget)
	require.NotEmpty(t, targetTip)
	w2Tree := runGitCLI(t, bareDir, "-c", "safe.bareRepository=all", "rev-parse", w2+"^{tree}")
	targetTree := runGitCLI(t, bareDir, "-c", "safe.bareRepository=all", "rev-parse", targetTip+"^{tree}")
	assert.Equal(t, w2Tree, targetTree, "the integrated target tree must be exactly W2's tree")
	assert.True(t, track3DBarePathExists(t, bareDir, targetTip, "allowed/w2.txt"),
		"the integration must contain W2's content")
	assert.False(t, track3DBarePathExists(t, bareDir, targetTip, "allowed/w1.txt"),
		"zero W1 content may leak into the integrated target")
	assert.False(t, track3DIsAncestor(t, bareDir, w1, targetTip),
		"W1 must not be an ancestor of the integrated target")

	// ---- Step 4: DeleteRun removes every managed ref ----
	// Push unregistered per-attempt branches that never reached the run ledger and therefore can
	// only be found by the DeleteRun run-prefix sweep. The sibling run ID must remain untouched.
	unregisteredCkpt := "sofa/ckpt/" + runID + "/unregistered/g1-a1/e1"
	unregisteredCandidate := "sofa/candidate/" + runID + "/unregistered/g1-a1/e1"
	siblingRunBranch := "sofa/ckpt/" + runID + "0/unregistered/g1-a1/e1"
	for _, branch := range []string{unregisteredCkpt, unregisteredCandidate, siblingRunBranch} {
		runGitCLI(t, bareDir, "-c", "safe.bareRepository=all", "push", bareDir, w2+":refs/heads/"+branch)
	}

	before := track3DManagedRefs(t, bareDir, runID)
	for _, want := range []string{
		"refs/heads/" + workRef,
		"refs/heads/" + candidateE1,
		"refs/heads/" + candidateE2,
		"refs/heads/" + ckptE1,
		"refs/heads/" + ckptE2,
		"refs/heads/" + unregisteredCkpt,
		"refs/heads/" + unregisteredCandidate,
		"refs/heads/" + mergeTarget,
		"refs/heads/" + git.BaseBranchName(runID, "worker.impl"),
		"refs/heads/" + git.BaseBranchName(runID, "merge.integrate"),
	} {
		assert.Contains(t, before, want, "fixture precondition: %s must exist before DeleteRun", want)
	}

	deleteResp, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{})
	require.NoError(t, err)
	require.True(t, deleteResp.Deleted, deleteResp.ErrorMessage)

	after := track3DManagedRefs(t, bareDir, runID)
	assert.Empty(t, after, "DeleteRun must leave zero orphan refs under all four managed prefixes")
	assert.Equal(t, w2, itBareRevParse(t, bareDir, "refs/heads/"+siblingRunBranch),
		"DeleteRun must not touch a sibling run ID prefix")
	assert.Equal(t, baseSHA, itBareRevParse(t, bareDir, "refs/heads/main"),
		"DeleteRun must preserve the source branch")
}
