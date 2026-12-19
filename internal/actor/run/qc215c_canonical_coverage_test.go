package run_test

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	actionruntime "github.com/lonegunmanb/sofa/internal/action/runtime"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	gitpkg "github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

func qc215cGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "safe.bareRepository=all"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, string(out))
	return strings.TrimSpace(string(out))
}

func qc215cInitBareRepo(t *testing.T) (bareDir, seedDir, commitSHA string) {
	t.Helper()
	root := t.TempDir()
	bareDir = filepath.Join(root, "remote.git")
	seedDir = filepath.Join(root, "seed")
	qc215cGit(t, root, "init", "--bare", bareDir)
	require.NoError(t, os.MkdirAll(seedDir, 0o755))
	qc215cGit(t, seedDir, "init")
	qc215cGit(t, seedDir, "config", "user.name", "sofa")
	qc215cGit(t, seedDir, "config", "user.email", "sofa@example.com")
	qc215cGit(t, seedDir, "config", "commit.gpgsign", "false")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "README.md"), []byte("seed\n"), 0o644))
	qc215cGit(t, seedDir, "add", "README.md")
	qc215cGit(t, seedDir, "commit", "-m", "seed")
	qc215cGit(t, seedDir, "branch", "-M", "main")
	qc215cGit(t, seedDir, "remote", "add", "origin", bareDir)
	qc215cGit(t, seedDir, "push", "origin", "main")
	qc215cGit(t, bareDir, "symbolic-ref", "HEAD", "refs/heads/main")
	return bareDir, seedDir, qc215cGit(t, seedDir, "rev-parse", "HEAD")
}

func TestQC215cCanonicalAfterChainGitPushPauseResume(t *testing.T) {
	requireGit := exec.Command("git", "--version")
	if err := requireGit.Run(); err != nil {
		t.Skip("git is not available")
	}
	bareDir, seedDir, _ := qc215cInitBareRepo(t)

	hcl := fmt.Sprintf(`
source "project" {
  url    = %q
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

action "git_push" "first" {
  config {
    from = caller
    into = source.project
    ref  = "after-chain/first"
  }
}

action "git_push" "second" {
  config {
    from = caller
    into = source.project
    ref  = "after-chain/second"
  }
}

worker "step1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Pause/resume host"
  after         = [action.git_push.first, action.git_push.second]
}
`, bareDir)

	h := newRunHarness(t, "run-qc215c-gitpush-pause")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": hcl,
	})
	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	branch := gitpkg.WorkBranchName(h.runID, "worker.step1")
	qc215cGit(t, seedDir, "checkout", "-b", branch)
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "work.txt"), []byte("work\n"), 0o644))
	qc215cGit(t, seedDir, "add", "work.txt")
	qc215cGit(t, seedDir, "commit", "-m", "work")
	workSHA := qc215cGit(t, seedDir, "rev-parse", "HEAD")
	qc215cGit(t, seedDir, "push", "origin", branch+":refs/heads/"+branch)

	adapter := gitpkg.NewCLIAdapter(gitpkg.CLIAdapterOptions{})
	handler := actionruntime.NewGitPushHandler(adapter)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	callbackErr := make(chan error, 1)
	h.actionDisp.mu.Lock()
	h.actionDisp.onCall = func(_ string, req runner.ExecuteActionRequest) (runner.ExecuteActionResponse, error) {
		cfgType, err := ctyjson.ImpliedType(req.Config.ValueJSON)
		if err != nil {
			return runner.ExecuteActionResponse{}, err
		}
		cfg, err := ctyjson.Unmarshal(req.Config.ValueJSON, cfgType)
		if err != nil {
			return runner.ExecuteActionResponse{}, err
		}
		if req.StepIndex == 0 {
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
		}
		res, err := handler.Execute(context.Background(), actionruntime.Request{
			Type:    req.Action.Type,
			Config:  cfg,
			WorkDir: t.TempDir(),
			Git:     adapter,
		})
		if err != nil {
			select {
			case callbackErr <- err:
			default:
			}
			return runner.ExecuteActionResponse{}, err
		}
		out := res.Output
		wire, err := run.EncodeWireValue(out)
		if err != nil {
			return runner.ExecuteActionResponse{}, err
		}
		return runner.ExecuteActionResponse{
			Accepted:      true,
			Output:        runner.ActionWireValue{TypeJSON: wire.TypeJSON, ValueJSON: wire.ValueJSON},
			UpdatedURL:    out.GetAttr("url").AsString(),
			UpdatedBranch: out.GetAttr("ref").AsString(),
			UpdatedSHA:    out.GetAttr("commit_sha").AsString(),
		}, nil
	}
	h.actionDisp.mu.Unlock()

	h.completeNode(t, "worker.step1", branch, workSHA, nil)
	select {
	case <-started:
	case <-h.ctx.Done():
		t.Fatal("first git_push after step never started")
	}

	pauseResp, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{Reason: "qc215c"})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPausing, pauseResp.Status)

	close(release)
	require.Eventually(t, func() bool {
		st := afterChainState(t, h)
		if st.Status == run.RunStatusPaused {
			return true
		}
		select {
		case err := <-callbackErr:
			t.Fatalf("git_push callback failed: %v (status=%s)", err, st.Status)
		default:
		}
		return false
	}, 5*time.Second, 2*time.Millisecond)
	require.NotEmpty(t, qc215cGit(t, bareDir, "rev-parse", "refs/heads/after-chain/first"))
	missing := exec.Command("git", "rev-parse", "--verify", "refs/heads/after-chain/second")
	missing.Dir = bareDir
	missing.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	assert.Error(t, missing.Run(), "second after step must not run while paused")

	resume, err := h.runClient.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	assert.True(t, resume.Resumed)
	awaitAfterNode(t, h, "worker.step1", run.StatusSucceeded)
	assert.Equal(t, workSHA, qc215cGit(t, bareDir, "rev-parse", "refs/heads/after-chain/first"))
	assert.Equal(t, workSHA, qc215cGit(t, bareDir, "rev-parse", "refs/heads/after-chain/second"))
}

func TestQC215cCanonicalRestartRecoveryAcrossEpochTakeover(t *testing.T) {
	h := startAfterChainRun(t, "run-qc215c-restart-recovery", `
worker "step1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Step one"
}

worker "step2" {
  upstream      = worker.step1
  model         = "gpt-5"
  system_prompt = "Step two"
}

merge "final" {
  upstream = source.project
  sources  = [worker.step2]
}
`)
	branch1 := gitpkg.WorkBranchName(h.runID, "worker.step1")
	h.completeNode(t, "worker.step1", branch1, shaW1, nil)

	require.Eventually(t, func() bool {
		h.nodeCtrl.mu.Lock()
		defer h.nodeCtrl.mu.Unlock()
		rec := h.nodeCtrl.records[h.nodeCtrl.key(h.runID, "worker.step2")]
		return rec != nil && rec.startCalls >= 1
	}, 5*time.Second, 2*time.Millisecond, "step2 must start after step1 completes")

	checkpointKey := "runs/" + h.runID + "/checkpoints/worker_step2/seq-000001-e1-artifacts.zip"
	_, err := h.blobStore.Put(h.ctx, checkpointKey, strings.NewReader("epoch-one-checkpoint"), "")
	require.NoError(t, err)

	h.nodeCtrl.mu.Lock()
	rec2 := h.nodeCtrl.records[h.nodeCtrl.key(h.runID, "worker.step2")]
	rec2.status = run.StatusPaused
	rec2.epoch = 1
	h.nodeCtrl.mu.Unlock()
	patchPersistedRunState(t, h.runSM, func(state map[string]any) {
		persistedNodeRecord(t, state, "worker.step2")["status"] = string(run.StatusPending)
	})

	h.rebuildColdRunActor(t)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "cold_restart"})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		h.nodeCtrl.mu.Lock()
		defer h.nodeCtrl.mu.Unlock()
		rec := h.nodeCtrl.records[h.nodeCtrl.key(h.runID, "worker.step2")]
		for _, epoch := range rec.startEpochs {
			if epoch >= 2 {
				return true
			}
		}
		return false
	}, 5*time.Second, 2*time.Millisecond, "cold restart must resume step2 at epoch >= 2")

	h.nodeCtrl.mu.Lock()
	step1 := h.nodeCtrl.records[h.nodeCtrl.key(h.runID, "worker.step1")]
	assert.Equal(t, 1, step1.startCalls, "worker.step1 must not rerun after restart")
	h.nodeCtrl.mu.Unlock()

	reader, _, err := h.blobStore.Get(h.ctx, checkpointKey, "")
	require.NoError(t, err)
	data, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	assert.Equal(t, "epoch-one-checkpoint", string(data))
}

func TestQC215cCanonicalProbeTrapWaitsThenSettlesAfterReminder(t *testing.T) {
	h := startAfterChainRunTuned(t, "run-qc215c-probe-reminder", zeroSlotProbeRoots, nil)
	h.actionDisp.queuePolls(
		runner.PollTrapResponse{State: "WAITING", Summary: "pending"},
		runner.PollTrapResponse{State: "PASS", Summary: "ready"},
	)
	h.completeNode(t, "worker.w1", gitpkg.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitAfterStepStatus(t, h, "worker.w1", 0, run.StatusArmed)
	awaitAfterStepSettled(t, h, "worker.w1", 0)
	require.Equal(t, 1, h.actionDisp.pollCount())
	assert.Equal(t, run.RunStatusRunning, afterChainState(t, h).Status, "a WAITING probe must park without settling the run")
	listed, err := h.runActor.ListDecisions(h.ctx, &run.ListDecisionsReq{})
	require.NoError(t, err)
	assert.Empty(t, listed.Decisions, "periodic probe must not raise a human decision card")

	host := afterChainNode(t, h, "worker.w1")
	reminderName := run.TrapPollReminderName("worker.w1", 0, host.CurrentEpoch)
	require.True(t, h.remSched.isRegistered(reminderName), "armed probe must register its poll reminder")
	h.clock.Advance(time.Minute)
	h.runActor.ReminderCall(reminderName, nil, "", "")
	awaitAfterNode(t, h, "worker.w1", run.StatusSucceeded)
	require.GreaterOrEqual(t, h.actionDisp.pollCount(), 2)
}
