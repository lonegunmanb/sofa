package run_test

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const issue158DownstreamFeatureContent = "force-succeed checkpoint payload\n"

func issue158RealPlan(repoURL string) string {
	return fmt.Sprintf(`
source "project" {
  url    = %q
  branch = "main"
}

sandbox "host_env" {
  runtime = "host"
}

harness "copilot" {}

worker "w1" {
  upstream      = source.project
  sandbox       = sandbox.host_env
  model         = "gpt-5"
  system_prompt = "Do the work"
  qc {
    max_qc_rounds = 1
    gatekeeper "unit" {
      command = ["true"]
    }
    criteria = {
      correctness = "tests pass"
    }
  }
}

worker "w3" {
  upstream      = worker.w1
  sandbox       = sandbox.host_env
  model         = "gpt-5"
  system_prompt = "Do the downstream work"
}
`, repoURL)
}

func issue158RunGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=sofa-test",
		"GIT_AUTHOR_EMAIL=sofa-test@example.com",
		"GIT_COMMITTER_NAME=sofa-test",
		"GIT_COMMITTER_EMAIL=sofa-test@example.com",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v in %s: %s", args, dir, string(out))
	return strings.TrimSpace(string(out))
}

func issue158SeedBareRepo(t *testing.T) string {
	t.Helper()
	seed := t.TempDir()
	issue158RunGit(t, seed, "init")
	require.NoError(t, os.WriteFile(filepath.Join(seed, "README.md"), []byte("base\n"), 0o644))
	issue158RunGit(t, seed, "add", ".")
	issue158RunGit(t, seed, "commit", "-m", "base")
	issue158RunGit(t, seed, "branch", "-M", "main")

	bare := filepath.Join(t.TempDir(), "remote.git")
	require.NoError(t, os.MkdirAll(bare, 0o755))
	issue158RunGit(t, bare, "init", "--bare")
	issue158RunGit(t, bare, "symbolic-ref", "HEAD", "refs/heads/main")
	issue158RunGit(t, seed, "remote", "add", "origin", bare)
	issue158RunGit(t, seed, "push", "origin", "main")
	return bare
}

func issue158WriteCheckpointingWork() issue157TurnFunc {
	return func(_ string, cfg harnessruntime.SessionConfig, call int) (harnessruntime.TurnSummary, error) {
		if call > 1 {
			return harnessruntime.TurnSummary{}, errors.New("unexpected second work turn after complete_work")
		}
		workspace := strings.TrimSpace(cfg.WorkingDirectory)
		if workspace == "" {
			return harnessruntime.TurnSummary{}, errors.New("worker session has no working directory")
		}
		if err := os.WriteFile(filepath.Join(workspace, "feature.txt"), []byte(issue158DownstreamFeatureContent), 0o644); err != nil {
			return harnessruntime.TurnSummary{}, fmt.Errorf("write feature in worker workspace: %w", err)
		}
		if err := issue157InvokeTool(cfg, session.ToolSofaCheckpoint, map[string]any{
			"completed":  []string{"w1 checkpoint"},
			"next_steps": []string{"continue downstream"},
		}); err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		if err := issue157InvokeTool(cfg, session.ToolSofaCompleteWork, map[string]any{
			"summary": "w1 work complete; gatekeeper must verify the checkpointed tree",
		}); err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		return harnessruntime.TurnSummary{FinalContent: "w1 work complete"}, nil
	}
}

func issue158FailingQC() issue157TurnFunc {
	return func(_ string, _ harnessruntime.SessionConfig, _ int) (harnessruntime.TurnSummary, error) {
		return harnessruntime.TurnSummary{}, errors.New("simulated QC provider failure after gatekeeper pass")
	}
}

func issue158VerifyDownstreamCheckoutWork() issue157TurnFunc {
	return func(_ string, cfg harnessruntime.SessionConfig, call int) (harnessruntime.TurnSummary, error) {
		if call > 1 {
			return harnessruntime.TurnSummary{}, errors.New("unexpected second downstream work turn")
		}
		workspace := strings.TrimSpace(cfg.WorkingDirectory)
		if workspace == "" {
			return harnessruntime.TurnSummary{}, errors.New("downstream session has no working directory")
		}
		data, err := os.ReadFile(filepath.Join(workspace, "feature.txt"))
		if err != nil {
			return harnessruntime.TurnSummary{}, fmt.Errorf("downstream real checkout missing feature.txt: %w", err)
		}
		if string(data) != issue158DownstreamFeatureContent {
			return harnessruntime.TurnSummary{}, fmt.Errorf("downstream real checkout content = %q, want %q", string(data), issue158DownstreamFeatureContent)
		}
		if err := issue157InvokeTool(cfg, session.ToolSofaPostMessage, map[string]any{
			"message": "downstream checked out promoted checkpoint content",
		}); err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		if err := issue157InvokeTool(cfg, session.ToolSofaCompleteWork, map[string]any{
			"summary": "downstream work complete",
		}); err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		return harnessruntime.TurnSummary{FinalContent: "downstream verified promoted content"}, nil
	}
}

func TestIssue158RealForceSucceedFailedNodePromotesCheckpointToDownstream(t *testing.T) {
	const runID = "run-issue158-real-force-succeed"
	t.Setenv("GIT_AUTHOR_NAME", "sofa-test")
	t.Setenv("GIT_AUTHOR_EMAIL", "sofa-test@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "sofa-test")
	t.Setenv("GIT_COMMITTER_EMAIL", "sofa-test@example.com")
	// Define a self-contained git command-line config: some environments export a
	// GIT_CONFIG_COUNT whose numbered keys are incomplete, which makes git reject the env.
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "safe.bareRepository")
	t.Setenv("GIT_CONFIG_VALUE_0", "all")

	bare := issue158SeedBareRepo(t)
	realGit := git.NewCLIAdapter(git.CLIAdapterOptions{})
	srv := newRealNibTestServer(t)
	h := newRunHarnessTunedWithDeps(t, runID, nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.NibClient = nibclient.New(srv.ts.URL, "")
		opts.GitAdapter = realGit
	})
	startRealNibPlan(t, h, issue158RealPlan(filepath.ToSlash(bare)))

	launcher := &issue157Launcher{}
	builtin := executor.NewBuiltinExecutor()
	spec1 := issue157WaitSubmittedSpec(t, srv, issue157RealNode, 1)
	_, err := runner.DecodeSofaWorkerTaskPayload(spec1.Payload)
	require.NoError(t, err)
	require.NoError(t, builtin.Register(spec1.Executor, &runner.SofaWorkerExecutor{
		BlobStore:       h.blobStore,
		GitAdapter:      realGit,
		SandboxEngine:   issue157SandboxEngine{},
		SessionLauncher: launcher,
	}))
	taskClient := &recordingWorkerTaskClient{store: srv.store}
	workerA := issue157NewTaskWorker(t, "proc-issue158-real-a", h.blobStore, builtin, taskClient)

	launcher.begin(1, issue158WriteCheckpointingWork(), issue158FailingQC())
	snap1 := issue157StartWorkerTask(t, srv, workerA, spec1, "proc-issue158-real-a")
	require.NotNil(t, snap1.Terminal)
	require.Equal(t, model.TaskStatusFailed, snap1.Terminal.Status, snap1.Terminal.ErrorMessage)

	rec1 := issue157ReadCheckpointRecord(t, h.blobStore, snap1.CheckpointBlobKey)
	require.NotEmpty(t, rec1.Branch)
	checkpointSHA := strings.TrimSpace(rec1.CommitSHA)
	if checkpointSHA == "" {
		checkpointSHA = strings.TrimSpace(rec1.FinalSHA)
	}
	require.NotEmpty(t, checkpointSHA)

	// The real worker must have created the gatekeeper verification marker itself; the test must not
	// forge gatekeeper evidence.
	markerKey := checkpoint.GatekeeperMarkerKey(snap1.CheckpointBlobKey)
	rc, _, getErr := h.blobStore.Get(h.ctx, markerKey, "")
	require.NoError(t, getErr, "worker must persist a gatekeeper marker for its verified checkpoint")
	rawMarker, readErr := io.ReadAll(rc)
	require.NoError(t, rc.Close())
	require.NoError(t, readErr)
	marker, ok := checkpoint.DecodeGatekeeperVerification(rawMarker)
	require.True(t, ok, "worker marker must decode as verified gatekeeper evidence: %s", string(rawMarker))
	assert.Equal(t, snap1.CheckpointSeq, marker.CheckpointSeq, "sidecars bind to the accepted task reference")
	assert.EqualValues(t, 1, rec1.Seq, "refreshing the mirror must preserve the original diary ordinal")
	assert.Greater(t, snap1.CheckpointSeq, rec1.Seq, "the proof-bearing mirror has its own task sequence")
	assert.Equal(t, checkpointSHA, marker.CheckpointSHA)
	commitTree := issue158RunGit(t, bare, "rev-parse", checkpointSHA+"^{tree}")
	assert.Equal(t, commitTree, marker.TreeSHA, "worker marker must bind the exact checkpoint commit tree")
	assert.Equal(t, issue158DownstreamFeatureContent, issue158RunGit(t, bare, "show", checkpointSHA+":feature.txt")+"\n")

	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "adopt_w1_failure"})
	require.NoError(t, err)
	require.Equal(t, run.StatusFailed, qcNodeSummary(t, h, issue157RealNode).Status)
	require.Equal(t, run.StatusPending, qcNodeSummary(t, h, "worker.w3").Status)

	resp, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
		NodeAddr: issue157RealNode, Reason: "accept worker-verified checkpoint",
	})
	require.NoError(t, err)
	require.True(t, resp.ForceAccepted || resp.Succeeded, resp.ErrorMessage)
	require.Zero(t, resp.ErrorCode)
	if !resp.Succeeded {
		require.True(t, resp.Pending, "promotion must remain pending until the ledger confirms the work ref")
		for i := 0; i < 10 && qcNodeSummary(t, h, issue157RealNode).Status != run.StatusSucceeded; i++ {
			_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "force_succeed_confirm"})
			require.NoError(t, err)
		}
		resp, err = h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
			NodeAddr: issue157RealNode, Reason: "accept worker-verified checkpoint",
		})
		require.NoError(t, err)
	}
	require.True(t, resp.Succeeded, resp.ErrorMessage)
	require.True(t, resp.ForceAccepted)
	assert.Equal(t, run.StatusSucceeded, resp.Status)
	assert.Equal(t, checkpointSHA, resp.CommitSHA)
	assert.True(t, resp.GatekeeperVerified)
	assert.True(t, strings.HasPrefix(resp.WorkBranch, "sofa/work/"), resp.WorkBranch)

	remoteTip := issue158RunGit(t, bare, "rev-parse", "refs/heads/"+resp.WorkBranch)
	assert.Equal(t, checkpointSHA, remoteTip, "promoted work ref must point at the accepted checkpoint commit")

	spec3 := issue157WaitSubmittedSpec(t, srv, "worker.w3", 0)
	payload3, err := runner.DecodeSofaWorkerTaskPayload(spec3.Payload)
	require.NoError(t, err)
	assert.Equal(t, checkpointSHA, payload3.BaseSHA, "downstream node must start from the promoted checkpoint commit")
	assert.Equal(t, resp.WorkBranch, payload3.BasedSource, "downstream node must consume the promoted work branch")
	assert.Equal(t, run.RunStatusRunning, qcRunStatus(t, h))

	workerB := issue157NewTaskWorker(t, "proc-issue158-real-b", h.blobStore, builtin, taskClient)
	launcher.begin(1, issue158VerifyDownstreamCheckoutWork(), issue157PassingQC())
	snap3 := issue157StartWorkerTask(t, srv, workerB, spec3, "proc-issue158-real-b")
	require.NotNil(t, snap3.Terminal)
	require.Equal(t, model.TaskStatusSucceeded, snap3.Terminal.Status, snap3.Terminal.ErrorMessage)

	for i := 0; i < 10 && qcRunStatus(t, h) != run.RunStatusSucceeded; i++ {
		_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "adopt_w3_success"})
		require.NoError(t, err)
	}
	assert.Equal(t, run.RunStatusSucceeded, qcRunStatus(t, h))
	assert.Equal(t, run.StatusSucceeded, qcNodeSummary(t, h, "worker.w3").Status)
	assert.Equal(t, checkpointSHA, issue158RunGit(t, bare, "rev-parse", "refs/heads/"+resp.WorkBranch))
}
