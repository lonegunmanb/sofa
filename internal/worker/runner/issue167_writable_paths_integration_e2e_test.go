//go:build integration

package runner_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	sofaserver "github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	"github.com/lonegunmanb/sofa/nib/model"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	nibserver "github.com/lonegunmanb/sofa/nib/server"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// TestIssue167WritablePathsIntegrationE2E drives the full Issue #167 operator-to-worker flow
// against a real temporary Git repository, a real Podman runtime, the real scripted harness plugin
// inside the enforced container mount, and the real nib TaskActor/decision lifecycle. Phase 1 is a
// read-only Work attempt whose write is rejected by the container mount; it asks for scope via
// sofa_request_decision and the real worker outcome route creates the decision card. The operator
// answers the persisted card over the sofa REST API, the real nib dispatcher produces the resume
// assignment carrying the checkpoint and DecisionAnswer, and phase 2 mounts the granted path :rw,
// writes, checkpoints, commits the squashed work branch, and passes QC's scope check.
func TestIssue167WritablePathsIntegrationE2E(t *testing.T) {
	skipIssue167IntegrationPodman(t)
	ctx := context.Background()
	eng := sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{})
	platform, err := eng.DetectPlatform(ctx)
	require.NoError(t, err)
	pluginRoot := crossCompileScriptedPlugin(t, platform.Arch)

	t.Run("decision grant widens resumed mount and commits", func(t *testing.T) {
		h := newIssue167IntegrationHarness(t, "decision-grant", pluginRoot, eng, "Granted docs/** for this node.")
		rec := h.postDecision([]string{"docs/guide.md"}, "Granted docs/** for this node.")
		issue167ConnectedJSON(t, rec, http.StatusOK)
		assigned := h.assertResumedTask(t, []string{"docs/guide.md"})
		h.runPhase2Integration(t, assigned)
	})

	t.Run("ad-hoc grant before ordinary answer survives resume", func(t *testing.T) {
		h := newIssue167IntegrationHarness(t, "ad-hoc-before-answer", pluginRoot, eng, "Scope was approved from the node panel.")
		adHoc := issue167ConnectedRequest(t, h.http, http.MethodPost, h.nodePath()+"/writable-paths", issue167ConnectedToken, map[string]any{
			"paths":  []string{"docs/guide.md"},
			"reason": "Operator adds an ad-hoc scope while the worker waits",
		})
		adHocPayload := issue167ConnectedJSON(t, adHoc, http.StatusOK)
		issue167ConnectedAssertPaths(t, adHocPayload, "initial_writable_paths", []string{})
		issue167ConnectedAssertPaths(t, adHocPayload, "granted_writable_paths", []string{"docs/guide.md"})
		issue167ConnectedAssertPaths(t, adHocPayload, "effective_writable_paths", []string{"docs/guide.md"})

		// The ordinary answer adds no grant of its own; the cumulative active grant must still be
		// forwarded on the resumed task answer so the executor widens the mount.
		rec := h.postDecision(nil, "Scope was approved from the node panel.")
		issue167ConnectedJSON(t, rec, http.StatusOK)
		assigned := h.assertResumedTask(t, []string{"docs/guide.md"})
		h.runPhase2Integration(t, assigned)
	})

	t.Run("invalid decision grant rejected then corrected retry succeeds", func(t *testing.T) {
		h := newIssue167IntegrationHarness(t, "invalid-grant", pluginRoot, eng, "Granted docs/** for this node.")
		rec := h.postDecision([]string{"/var/tmp/docs"}, "Grant docs.")
		issue167ConnectedJSON(t, rec, http.StatusBadRequest)

		stillWaiting, err := h.router.GetTask(t.Context(), &tasktypes.GetTaskReq{TaskID: h.taskID})
		require.NoError(t, err)
		require.Equal(t, model.TaskStatusWaitingHuman, stillWaiting.Status)
		assert.Equal(t, h.decisionID, stillWaiting.PendingDecisionID)
		assert.Empty(t, stillWaiting.DecisionAnswer)
		assert.Equal(t, uint64(1), stillWaiting.Attempt)

		corrected := h.postDecision([]string{"docs/guide.md"}, "Granted docs/** for this node.")
		issue167ConnectedJSON(t, corrected, http.StatusOK)
		assigned := h.assertResumedTask(t, []string{"docs/guide.md"})
		h.runPhase2Integration(t, assigned)
	})
}

func skipIssue167IntegrationPodman(t *testing.T) {
	t.Helper()
	skipWithoutPodmanImage(t, integrationImage)
	if out, err := exec.Command("podman", "info").CombinedOutput(); err != nil {
		t.Skipf("podman is not usable in this environment: %v (%s)", err, string(out))
	}
}

func initIssue167WritablePathsRepo(t *testing.T) (bareDir, seedDir, baseSHA string) {
	t.Helper()
	bareDir, seedDir, _ = initBareRepoForRunner(t)
	require.NoError(t, os.MkdirAll(filepath.Join(seedDir, "docs"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(seedDir, "private"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "docs", "guide.md"), []byte("original guide\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "private", "secret.txt"), []byte("private secret\n"), 0o644))
	runGitCLI(t, seedDir, "add", "-A")
	runGitCLI(t, seedDir, "commit", "-m", "issue167 seed")
	runGitCLI(t, seedDir, "push", bareDir, "HEAD:refs/heads/main")
	baseSHA = runGitCLI(t, seedDir, "rev-parse", "HEAD")
	return bareDir, seedDir, baseSHA
}

type issue167IntegrationHarness struct {
	*issue167ConnectedHarness
	bareDir    string
	seedDir    string
	baseSHA    string
	gitAdapter git.Adapter
}

func newIssue167IntegrationHarness(
	t *testing.T,
	name, pluginRoot string,
	eng *sandboxruntime.PodmanEngine,
	answerText string,
) *issue167IntegrationHarness {
	t.Helper()
	ctx := t.Context()
	t.Setenv("SOFA_SCRIPTED_WORK_MODE", "request-decision")
	t.Setenv("SOFA_SCRIPTED_RESUME_MARKER", answerText)
	t.Setenv("SOFA_SCRIPTED_WRITE_PATH", "docs/guide.md")
	t.Setenv("SOFA_SCRIPTED_UNWRITABLE_PATH", "private/secret.txt")
	t.Setenv("SOFA_SCRIPTED_REQUESTED_PATHS", `["docs/**","private/**"]`)
	t.Setenv("SOFA_SCRIPTED_QC_MODE", "writable-paths")
	t.Setenv("SOFA_SCRIPTED_QC_GRANTED_PATH", "docs/guide.md")
	t.Setenv("SOFA_SCRIPTED_QC_UNAPPROVED_PATH", "private/secret.txt")

	bareDir, seedDir, baseSHA := initIssue167WritablePathsRepo(t)
	now := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	runID := "run-167-integration-" + name
	nodeAddr := "worker.docs-" + name
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: runID, SubID: nodeAddr}
	taskID := model.TaskID(owner, 1)

	router := &issue167TaskRouter{}
	actor := gentask.NewTaskActor(gentask.Options{
		Clock:                 clock,
		ReminderScheduler:     issue167NoopReminderScheduler{},
		SuppressNonDaprOutbox: true,
	})
	actor.SetID(taskID)
	actor.SetStateManager(actorrt.NewMemStateManager())
	router.actor = actor

	nibSrv, err := nibserver.New(nibserver.Config{
		PublicAddr:   "127.0.0.1:0",
		InternalAddr: "127.0.0.1:0",
		DevMode:      true,
		Tasks:        router,
		Decisions:    nibserver.NewMemoryDecisionStore(clock),
		Clock:        clock,
	})
	require.NoError(t, err)
	nibHTTP := httptest.NewServer(nibSrv.PublicHandler())
	t.Cleanup(nibHTTP.Close)
	client := nibclient.New(nibHTTP.URL, "")

	sm := actorrt.NewMemStateManager()
	record := map[string]any{
		"address": nodeAddr, "canonical_address": nodeAddr, "kind": "worker",
		"status": run.StatusWaitingHuman, "current_epoch": uint64(1), "generation": uint64(1),
		"initial_writable_paths": []string{}, "initial_writable_paths_resolved": true,
		"initial_writable_paths_restricted": true,
		"granted_writable_paths":            []string{}, "granted_writable_paths_epoch": uint64(1),
	}
	require.NoError(t, sm.Set(ctx, "run_actor_v1", map[string]any{
		"run_id": runID, "namespace": "default", "status": run.RunStatusRunning,
		"nodes": map[string]any{nodeAddr: record},
	}))
	require.NoError(t, sm.Save(ctx))
	runActor := run.NewRunActor(run.RunOptions{})
	runActor.SetID(runID)
	runActor.SetStateManager(sm)
	backend := &issue167ConnectedBackend{actor: runActor, runID: runID}
	sofaSrv, err := sofaserver.New(sofaserver.Config{
		APIToken:  issue167ConnectedToken,
		Backend:   backend,
		NibClient: client,
	})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, sofaSrv.Stop(context.Background())) })

	sharedRoot := t.TempDir()
	tempRoot := filepath.Join(sharedRoot, "runner-tmp")
	ledger := git.NewLedger(git.SourceRef{URL: bareDir, Branch: "main"})
	gitAdapter := git.NewCLIAdapter(git.CLIAdapterOptions{Ledger: ledger})
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
		InitialEpoch:        1,
		Ledger:              ledger,
		OwnerNode:           nodeAddr,
		CheckpointStatePath: filepath.Join(sharedRoot, "cp-ckpt.json"),
		StatePath:           filepath.Join(sharedRoot, "cp-state.json"),
	})
	require.NoError(t, err)
	launcher := &runner.ContainerSessionLauncher{
		Installer:    harnessinstaller.NewInstaller(),
		ToolCacheDir: filepath.Join(sharedRoot, "tool-cache"),
		StartTimeout: 60 * time.Second,
	}
	rig := newSofaExecRig(t, launcher)
	rig.executor.GitAdapter = gitAdapter
	rig.executor.SandboxEngine = eng
	rig.executor.ControlPlane = cp

	req := runner.NodeExecutionRequest{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		Epoch:       1,
		RepoURL:     bareDir,
		BasedSource: "main",
		BaseSHA:     baseSHA,
		TempRoot:    tempRoot,
		Sandboxes: map[string]sandboxspec.SandboxConfig{
			"sandbox.alpine": {Runtime: "podman", Image: integrationImage, Network: "bridge"},
		},
		Harnesses: map[string]harnessspec.HarnessConfig{
			"harness.scripted": {Name: "scripted", EnvRefs: map[string]string{
				"SOFA_SCRIPTED_WORK_MODE":          "SOFA_SCRIPTED_WORK_MODE",
				"SOFA_SCRIPTED_RESUME_MARKER":      "SOFA_SCRIPTED_RESUME_MARKER",
				"SOFA_SCRIPTED_WRITE_PATH":         "SOFA_SCRIPTED_WRITE_PATH",
				"SOFA_SCRIPTED_UNWRITABLE_PATH":    "SOFA_SCRIPTED_UNWRITABLE_PATH",
				"SOFA_SCRIPTED_REQUESTED_PATHS":    "SOFA_SCRIPTED_REQUESTED_PATHS",
				"SOFA_SCRIPTED_QC_MODE":            "SOFA_SCRIPTED_QC_MODE",
				"SOFA_SCRIPTED_QC_GRANTED_PATH":    "SOFA_SCRIPTED_QC_GRANTED_PATH",
				"SOFA_SCRIPTED_QC_UNAPPROVED_PATH": "SOFA_SCRIPTED_QC_UNAPPROVED_PATH",
			}},
		},
		PluginResolveOpts: harnessinstaller.ResolveOptions{PluginDir: pluginRoot},
		Worker: workerspec.Config{
			Sandbox:       baseSandboxRef("alpine"),
			Harness:       baseHarnessRef("scripted"),
			Model:         "work-model",
			SystemPrompt:  cty.StringVal("work"),
			Prompt:        cty.StringVal("Update the docs guide"),
			WritablePaths: []string{},
			QC: &workerspec.QCConfig{
				Criteria:    cty.MapVal(map[string]cty.Value{"quality": cty.StringVal("files are valid")}),
				Model:       "qc-model",
				MaxQCRounds: 2,
			},
		},
	}

	spec := model.TaskSpec{
		TaskID:     taskID,
		Owner:      owner,
		Generation: 1,
		Executor:   runner.SofaWorkerExecutorName,
	}
	payload := runner.NewSofaWorkerTaskPayload(nibworker.AssignedTask{
		TaskID: taskID, Generation: 1, Attempt: 1, LeaseID: "lease-1", Spec: spec,
	}, req)
	raw, err := runner.EncodeSofaWorkerTaskPayload(payload)
	require.NoError(t, err)
	spec.Payload = raw
	submitResp, err := router.SubmitTask(ctx, &tasktypes.SubmitTaskReq{
		Spec: spec, IssuedAt: now, SubmitDeadline: now.Add(10 * time.Minute),
	})
	require.NoError(t, err)
	require.True(t, submitResp.Accepted, submitResp.Reason)
	_, err = router.BindLease(ctx, &tasktypes.BindLeaseReq{
		TaskID: taskID, Generation: 1, Attempt: 0, LeaseID: "lease-1", LeaseKey: "key-1",
	})
	require.NoError(t, err)

	task1 := nibworker.AssignedTask{
		TaskID: taskID, Generation: 1, Attempt: 1, LeaseID: "lease-1", Spec: spec,
	}
	outcome1, err := rig.executor.Execute(ctx, task1, rig.runtime)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusWaitingHuman, outcome1.Status, outcome1.ErrorMessage)
	request := issue167ConnectedDecisionRequest(t, rig)
	require.NotEmpty(t, request.RequestedWritablePaths)
	assert.Contains(t, request.RequestedWritablePaths, "docs/**")

	saved := rig.checkpoints.snapshot()
	require.Len(t, saved, 1, "waiting-human must persist one pause checkpoint")
	record2 := sofaExecDecodeRecord(t, saved[0].Data)
	require.Equal(t, checkpoint.StatusComplete, record2.Status)
	require.NotZero(t, record2.Seq)
	require.NotEmpty(t, saved[0].BlobKey)
	checkpointKey := saved[0].BlobKey
	digest := sha256.Sum256(saved[0].Data)
	checkpointDigest := hex.EncodeToString(digest[:])
	_, err = rig.artifacts.inner.Put(ctx, checkpointKey, strings.NewReader(string(saved[0].Data)), "")
	require.NoError(t, err)

	_, err = actor.Checkpoint(ctx, &tasktypes.CheckpointReq{
		TaskID: taskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
		CheckpointSeq: record2.Seq, OutcomeDigest: checkpointDigest, BlobKey: checkpointKey, SavedAt: now,
	})
	require.NoError(t, err)

	outcomeRaw := issue167ConnectedOutcomePayload(t, rig)
	taskEvent, err := json.Marshal(tasktypes.TaskEvent{
		TaskID: taskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
		RunID: runID, NodeAddr: nodeAddr, Epoch: 1,
		Type: "sofa.worker.outcome", Payload: outcomeRaw, CreatedAt: now,
	})
	require.NoError(t, err)
	require.NoError(t, sofaSrv.HandlePubSubEvent(ctx, tasktypes.TopicTaskLogs, taskEvent))

	waiting, err := router.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: taskID})
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusWaitingHuman, waiting.Status)
	require.NotEmpty(t, waiting.PendingDecisionID, "the real worker outcome route must create and persist the decision card")

	return &issue167IntegrationHarness{
		issue167ConnectedHarness: &issue167ConnectedHarness{
			t: t, runID: runID, nodeAddr: nodeAddr, taskID: taskID, decisionID: waiting.PendingDecisionID,
			now:    now,
			router: router, http: sofaSrv.PublicHandler(), rig: rig,
			record: record2, checkpointKey: checkpointKey, checkpointDigest: checkpointDigest,
		},
		bareDir: bareDir, seedDir: seedDir, baseSHA: baseSHA, gitAdapter: gitAdapter,
	}
}

func (h *issue167IntegrationHarness) runPhase2Integration(t *testing.T, assigned nibworker.AssignedTask) {
	t.Helper()
	outcome, err := h.rig.executor.Execute(t.Context(), assigned, h.rig.runtime)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, outcome.Status, outcome.ErrorMessage)

	workBranch, publishSHA := h.publishedWorkOutcome(t)
	require.NotEmpty(t, publishSHA)
	require.NotEqual(t, h.baseSHA, publishSHA)
	requireSquashedWorkBranchPublish(t, h.bareDir, h.runID, h.nodeAddr, 1, h.baseSHA, publishSHA)

	verifyWs := filepath.Join(t.TempDir(), "verify-ws")
	require.NoError(t, h.gitAdapter.PrepareWorkspace(t.Context(), h.bareDir, workBranch, publishSHA, verifyWs, git.AuthConfig{}))
	guide, err := os.ReadFile(filepath.Join(verifyWs, "docs", "guide.md"))
	require.NoError(t, err)
	require.Equal(t, "updated by worker\n", strings.ReplaceAll(string(guide), "\r\n", "\n"))
	secret, err := os.ReadFile(filepath.Join(verifyWs, "private", "secret.txt"))
	require.NoError(t, err)
	require.Equal(t, "private secret\n", strings.ReplaceAll(string(secret), "\r\n", "\n"))

	assertIssue167IntegrationCheckpointContinuity(t, h.rig, assigned, h.record)
}

// publishedWorkOutcome reads the succeeded sofa.worker.outcome event emitted by the executor and
// returns the work branch and squashed commit SHA it published to the bare remote.
func (h *issue167IntegrationHarness) publishedWorkOutcome(t *testing.T) (branch, commitSHA string) {
	t.Helper()
	var matched bool
	for _, event := range h.rig.events.snapshot() {
		if event.Type != "sofa.worker.outcome" {
			continue
		}
		var payload struct {
			Status     string `json:"status"`
			WorkBranch string `json:"work_branch"`
			CommitSHA  string `json:"commit_sha"`
		}
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			continue
		}
		if payload.Status == string(model.TaskStatusSucceeded) {
			matched = true
			branch, commitSHA = payload.WorkBranch, payload.CommitSHA
		}
	}
	require.True(t, matched, "a succeeded sofa.worker.outcome event must publish the work branch and commit")
	return branch, commitSHA
}

func assertIssue167IntegrationCheckpointContinuity(t *testing.T, rig *sofaExecRig, task nibworker.AssignedTask, prior checkpoint.CheckpointRecord) {
	t.Helper()
	assert.Contains(t, rig.artifacts.getKeys, task.CheckpointBlobKey)
	raw, err := json.Marshal(prior)
	require.NoError(t, err)
	assert.JSONEq(t, string(raw), string(rig.artifacts.readBlob(t, task.CheckpointBlobKey)))
	found := false
	for _, item := range rig.checkpoints.snapshot() {
		record := sofaExecDecodeRecord(t, item.Data)
		if len(record.Diary.Completed) == 1 && record.Diary.Completed[0] == "Updated the granted writable path" {
			found = true
			assert.True(t, strings.HasPrefix(item.BlobKey, "g1-a2/"))
			assert.Equal(t, prior.Seq+1, record.Seq)
			assert.Equal(t, prior.FinalSHA, record.InitialSHA)
			return
		}
	}
	assert.True(t, found, "the resumed checkpoint must preserve the prior checkpoint as its initial commit")
}
