//go:build integration

package runner_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/artifact"
	"github.com/lonegunmanb/sofa/internal/blob"
	"github.com/lonegunmanb/sofa/internal/git"
	harnessinstaller "github.com/lonegunmanb/sofa/internal/harness/installer"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

const integrationImage = "alpine:latest"

func runGitCLI(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, string(out))
	return strings.TrimSpace(string(out))
}

// requireSquashedWorkBranchPublish pins the post-QC publication invariant against a real remote:
// work_branch carries exactly ONE commit on top of base_sha, whose tree is byte-identical to the raw
// checkpoint head recorded in the deterministic squash message, while the epoch checkpoint branch
// keeps the immutable multi-commit chain it was pushed with.
func requireSquashedWorkBranchPublish(t *testing.T, bareDir, runID, nodeAddr string, epoch uint64, baseSHA, publishSHA string) {
	t.Helper()
	gitDir := "--git-dir=" + bareDir
	require.Equal(t, "1", runGitCLI(t, "", gitDir, "rev-list", "--count", baseSHA+".."+publishSHA),
		"work_branch must publish exactly one squashed commit on top of base_sha")

	body := runGitCLI(t, "", gitDir, "log", "-1", "--format=%B", publishSHA)
	assert.Contains(t, body, "sofa: "+nodeAddr, "the published commit must carry the deterministic subject")
	assert.Contains(t, body, "Base-SHA: "+baseSHA)
	assert.NotContains(t, body, "sofa(ckpt)", "publication must never reuse the checkpoint message prefix")

	var sourceHead string
	for _, line := range strings.Split(body, "\n") {
		if after, ok := strings.CutPrefix(line, "Source-Head-SHA: "); ok {
			sourceHead = strings.TrimSpace(after)
		}
	}
	require.True(t, git.IsValidCommitSHA(sourceHead), "the published commit must record Source-Head-SHA, body %q", body)
	require.Equal(t, runGitCLI(t, "", gitDir, "rev-parse", sourceHead+"^{tree}"),
		runGitCLI(t, "", gitDir, "rev-parse", publishSHA+"^{tree}"),
		"the squashed tree must equal the final checkpoint tree")

	ckptBranch := git.CheckpointBranchName(runID, nodeAddr, epoch)
	if runGitCLI(t, "", gitDir, "for-each-ref", "--format=%(refname)", "refs/heads/"+ckptBranch) == "" {
		t.Logf("checkpoint branch %s is no longer observable in %s; chain assertion skipped", ckptBranch, bareDir)
		return
	}
	// The checkpoint branch is immutable: it keeps the raw, unsquashed head instead of being collapsed
	// onto the published commit. Scenarios with several checkpoints are covered by the Tier 1 harness
	// (three saveCheckpoint calls) and by TestCLIAdapter_SquashCommitsSinceBaseIntegration.
	count, convErr := strconv.Atoi(runGitCLI(t, "", gitDir, "rev-list", "--count", baseSHA+".."+ckptBranch))
	require.NoError(t, convErr)
	assert.GreaterOrEqual(t, count, 1, "the checkpoint branch %s must retain its own commits", ckptBranch)
	assert.NotEqual(t, runGitCLI(t, "", gitDir, "rev-parse", ckptBranch), publishSHA,
		"publication must never rewrite the immutable checkpoint branch %s", ckptBranch)
}

func initBareRepoForRunner(t *testing.T) (bareDir, seedDir, baseSHA string) {
	t.Helper()
	root := t.TempDir()
	bareDir = filepath.Join(root, "remote.git")
	seedDir = filepath.Join(root, "seed")

	runGitCLI(t, root, "init", "--bare", bareDir)
	require.NoError(t, os.MkdirAll(seedDir, 0o755))
	runGitCLI(t, seedDir, "init")
	runGitCLI(t, seedDir, "config", "user.name", "seed")
	runGitCLI(t, seedDir, "config", "user.email", "seed@sofa.local")
	runGitCLI(t, seedDir, "config", "commit.gpgsign", "false")

	require.NoError(t, os.MkdirAll(filepath.Join(seedDir, "allowed"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "allowed", "base.txt"), []byte("base\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "shared.txt"), []byte("line1-base\nline2-base\n"), 0o644))

	runGitCLI(t, seedDir, "add", "-A")
	runGitCLI(t, seedDir, "commit", "-m", "initial")
	runGitCLI(t, seedDir, "branch", "-M", "main")
	runGitCLI(t, seedDir, "push", bareDir, "HEAD:refs/heads/main")
	baseSHA = runGitCLI(t, seedDir, "rev-parse", "HEAD")
	return bareDir, seedDir, baseSHA
}

func crossCompileScriptedPlugin(t *testing.T, arch string) string {
	t.Helper()
	pluginRoot := t.TempDir()
	binPath := filepath.Join(pluginRoot, "sofa-harness-scripted", "linux_"+arch, "sofa-harness-scripted")
	require.NoError(t, os.MkdirAll(filepath.Dir(binPath), 0o755))

	cmd := exec.Command("go", "build", "-trimpath", "-o", binPath, "./testdata/scriptedplugin")
	cmd.Env = append(os.Environ(),
		"CGO_ENABLED=0",
		"GOOS=linux",
		"GOARCH="+arch,
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "cross-compile scriptedplugin for linux/%s: %s", arch, string(out))
	require.NoError(t, os.Chmod(binPath, 0o755))
	return pluginRoot
}

func TestWorkerRunnerEndToEndGitPodmanAndBlobStoreIntegration(t *testing.T) {
	ctx := context.Background()
	bareDir, _, baseSHA := initBareRepoForRunner(t)

	eng := sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{})
	platform, err := eng.DetectPlatform(ctx)
	require.NoError(t, err)
	pluginRoot := crossCompileScriptedPlugin(t, platform.Arch)

	sharedRoot := t.TempDir()
	tempRoot := filepath.Join(sharedRoot, "runner-tmp")
	blobStore, err := blob.NewLocalStore(filepath.Join(sharedRoot, "blobs"))
	require.NoError(t, err)
	artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})

	runID := "run-int-worker"
	nodeAddr := "worker.impl"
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

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:  cp,
		GitAdapter:    gitAdapter,
		BlobStore:     blobStore,
		ArtifactSvc:   artSvc,
		SandboxEngine: eng,
		SessionLauncher: &runner.ContainerSessionLauncher{
			Installer:    harnessinstaller.NewInstaller(),
			ToolCacheDir: filepath.Join(sharedRoot, "tool-cache"),
			StartTimeout: 30 * time.Second,
		},
	})
	require.NoError(t, err)

	psBefore, err := exec.Command("podman", "ps", "-a", "--format", "{{.Names}}").CombinedOutput()
	require.NoError(t, err)

	outcome, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		Epoch:       1,
		RepoURL:     bareDir,
		BasedSource: "main",
		TempRoot:    tempRoot,
		Sandboxes: map[string]sandboxspec.SandboxConfig{
			"sandbox.alpine": {Runtime: "podman", Image: integrationImage, Network: "bridge"},
		},
		Harnesses: map[string]harnessspec.HarnessConfig{
			"harness.scripted": {Name: "scripted"},
		},
		PluginResolveOpts: harnessinstaller.ResolveOptions{
			PluginDir: pluginRoot,
		},
		Worker: workerspec.Config{
			Sandbox:       baseSandboxRef("alpine"),
			Harness:       baseHarnessRef("scripted"),
			Model:         "work-model",
			SystemPrompt:  cty.StringVal("work"),
			Prompt:        cty.StringVal("Implement feature"),
			WritablePaths: []string{"allowed/**"},
			Artifacts: map[string]workerspec.Artifact{
				"report": {Name: "report", Type: "file", Path: "report.json", Description: "report", Required: true, NonEmpty: true},
			},
			QC: &workerspec.QCConfig{
				Criteria: cty.MapVal(map[string]cty.Value{
					"read_only_isolation": cty.StringVal("QC must not be able to mutate workspace or artifacts"),
					"feature_content":     cty.StringVal("feature.txt and report.json must be valid"),
				}),
				Model:       "qc-model",
				MaxQCRounds: 2,
				Gatekeepers: []workerspec.GatekeeperConfig{
					{
						Name:             "verify_feature",
						Command:          []string{"sh", "-c", "test \"$(cat allowed/feature.txt)\" = \"feature-v1\""},
						WorkingDir:       ".",
						Timeout:          "1m",
						ExpectExitCode:   0,
						RequireCleanTree: true,
					},
				},
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)
	expectedBranch := git.WorkBranchName(runID, nodeAddr)
	require.Equal(t, expectedBranch, outcome.WorkBranch)
	require.NotEqual(t, baseSHA, outcome.CommitSHA)
	requireSquashedWorkBranchPublish(t, bareDir, runID, nodeAddr, 1, baseSHA, outcome.CommitSHA)
	require.Len(t, outcome.Artifacts, 1)
	require.Equal(t, "report", outcome.Artifacts[0].Name)

	// Verify work_branch exists on bare remote and contains feature.txt.
	verifyWs := filepath.Join(t.TempDir(), "verify-ws")
	require.NoError(t, gitAdapter.PrepareWorkspace(ctx, bareDir, expectedBranch, outcome.CommitSHA, verifyWs, git.AuthConfig{}))
	featBytes, err := os.ReadFile(filepath.Join(verifyWs, "allowed", "feature.txt"))
	require.NoError(t, err)
	require.Equal(t, "feature-v1\n", strings.ReplaceAll(string(featBytes), "\r\n", "\n"))

	// Verify report.json is downloadable and digest-verified from BlobStore.
	verifyImports := filepath.Join(t.TempDir(), "verify-imports")
	require.NoError(t, artSvc.StageImports(ctx, verifyImports, []artifact.ImportRequest{{
		Name:    "report",
		RelPath: "report.json",
		Sources: []artifact.ImportSource{{Artifact: outcome.Artifacts[0]}},
	}}))
	repBytes, err := os.ReadFile(filepath.Join(verifyImports, "report.json"))
	require.NoError(t, err)
	require.Contains(t, string(repBytes), `"status":"ok"`)

	// Verify zero leftover host temp directories in tempRoot (`plugin-logs` is the persistent
	// per-round plugin diagnostics dir added by 097 and is expected to survive).
	entries, err := os.ReadDir(tempRoot)
	if err == nil {
		for _, e := range entries {
			if e.Name() == "plugin-logs" {
				continue
			}
			sub, _ := os.ReadDir(filepath.Join(tempRoot, e.Name()))
			assert.Empty(t, sub, "expected zero leftover temp dirs under %s/%s", tempRoot, e.Name())
		}
	}

	// Verify zero leftover containers created by this test.
	psAfter, err := exec.Command("podman", "ps", "-a", "--format", "{{.Names}}").CombinedOutput()
	require.NoError(t, err)
	assert.Equal(t, strings.TrimSpace(string(psBefore)), strings.TrimSpace(string(psAfter)))
}

// skipWithoutPodmanImage skips a container-backed test when the runtime or the image is absent, so
// the podman integration suite stays runnable on hosts that have no container runtime or no cached
// image.
func skipWithoutPodmanImage(t *testing.T, image string) {
	t.Helper()
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skipf("podman is required for the shared epoch container integration test: %v", err)
	}
	out, err := exec.Command("podman", "image", "exists", image).CombinedOutput()
	if err != nil {
		t.Skipf("image %q is required for the shared epoch container integration test: %v (%s)", image, err, string(out))
	}
}

// sharedEpochOptions configures the podman rig used by the slice-057 shared epoch container tests.
type sharedEpochOptions struct {
	harnessEnvRefs map[string]string
	gatekeepers    []workerspec.GatekeeperConfig
	// wrapEngine decorates the real podman engine, so a test can observe or interrupt lifecycle
	// calls such as StartNodeContainer without replacing the runtime.
	wrapEngine func(sandboxruntime.Engine) sandboxruntime.Engine
}

// sharedEpochHarness is a podman-backed worker runner whose harness is the scripted plugin, so the
// test observes what really happens inside the single long-lived epoch container.
type sharedEpochHarness struct {
	engine        *sandboxruntime.PodmanEngine
	runner        *runner.WorkerRunner
	request       runner.NodeExecutionRequest
	runID         string
	nodeAddr      string
	psBefore      []string
	volumesBefore []string
}

func newSharedEpochHarness(t *testing.T, opts sharedEpochOptions) *sharedEpochHarness {
	t.Helper()
	ctx := context.Background()
	bareDir, _, baseSHA := initBareRepoForRunner(t)

	eng := sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{})
	platform, err := eng.DetectPlatform(ctx)
	require.NoError(t, err)
	pluginRoot := crossCompileScriptedPlugin(t, platform.Arch)

	sharedRoot := t.TempDir()
	tempRoot := filepath.Join(sharedRoot, "runner-tmp")
	blobStore, err := blob.NewLocalStore(filepath.Join(sharedRoot, "blobs"))
	require.NoError(t, err)

	runID := "run-int-shared-epoch"
	nodeAddr := "worker.shared"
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

	var sandboxEngine sandboxruntime.Engine = eng
	if opts.wrapEngine != nil {
		sandboxEngine = opts.wrapEngine(eng)
	}
	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:  cp,
		GitAdapter:    gitAdapter,
		BlobStore:     blobStore,
		ArtifactSvc:   artifact.NewService(blobStore, artifact.ServiceOptions{}),
		SandboxEngine: sandboxEngine,
		SessionLauncher: &runner.ContainerSessionLauncher{
			Installer:    harnessinstaller.NewInstaller(),
			ToolCacheDir: filepath.Join(sharedRoot, "tool-cache"),
			StartTimeout: 60 * time.Second,
		},
	})
	require.NoError(t, err)

	h := &sharedEpochHarness{engine: eng, runner: r, runID: runID, nodeAddr: nodeAddr}
	h.request = runner.NodeExecutionRequest{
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
			"harness.scripted": {Name: "scripted", EnvRefs: opts.harnessEnvRefs},
		},
		PluginResolveOpts: harnessinstaller.ResolveOptions{PluginDir: pluginRoot},
		Worker: workerspec.Config{
			Sandbox:       baseSandboxRef("alpine"),
			Harness:       baseHarnessRef("scripted"),
			Model:         "work-model",
			SystemPrompt:  cty.StringVal("work"),
			Prompt:        cty.StringVal("Implement feature"),
			WritablePaths: []string{"allowed/**"},
			Artifacts: map[string]workerspec.Artifact{
				"report": {Name: "report", Type: "file", Path: "report.json", Description: "report", Required: true, NonEmpty: true},
			},
			QC: &workerspec.QCConfig{
				Criteria: cty.MapVal(map[string]cty.Value{
					"cache_persistence": cty.StringVal("one epoch container must keep the toolchain cache across rounds"),
					"feature_content":   cty.StringVal("feature.txt and report.json must be valid"),
				}),
				Model:       "qc-model",
				MaxQCRounds: 2,
				Gatekeepers: opts.gatekeepers,
			},
		},
	}
	h.psBefore = podmanContainerNames(t)
	h.volumesBefore = podmanVolumeNames(t)
	return h
}

// TestWorkerRunnerSharedEpochContainerCachePersistencePodmanIntegration proves against a real runtime
// that Work, Gatekeeper and QC rounds reuse ONE long-lived container. The first Work round warms a
// container-private cache directory, the first Gatekeeper run records its own one-shot marker in the
// container's /tmp and fails, and the rework round plus the QC round must still see both markers.
func TestWorkerRunnerSharedEpochContainerCachePersistencePodmanIntegration(t *testing.T) {
	skipWithoutPodmanImage(t, integrationImage)
	const cacheProbe = "/tmp/sofa-epoch-cache"
	t.Setenv("SOFA_SCRIPTED_CACHE_PROBE", cacheProbe)

	h := newSharedEpochHarness(t, sharedEpochOptions{
		harnessEnvRefs: map[string]string{"SOFA_SCRIPTED_CACHE_PROBE": "SOFA_SCRIPTED_CACHE_PROBE"},
		gatekeepers: []workerspec.GatekeeperConfig{{
			Name: "one_shot",
			// The marker lives in the container's /tmp, so a second short-lived container could not
			// observe it: exactly one failed attempt forces the rework round the test needs.
			Command:    []string{"sh", "-c", "if [ -f /tmp/sofa-gk-first ]; then exit 0; fi; : > /tmp/sofa-gk-first; exit 1"},
			WorkingDir: ".",
			Timeout:    "1m",
		}},
	})

	outcome, err := h.runner.Run(context.Background(), h.request)
	require.NoError(t, err, outcome.FailureReason)
	require.Equal(t, runner.StatusSucceeded, outcome.Status, outcome.FailureReason)
	assert.NotEqual(t, h.request.BaseSHA, outcome.CommitSHA)

	// The epoch container is destroyed with the node: no leftover containers or volumes.
	assert.Equal(t, h.psBefore, podmanContainerNames(t), "the epoch container must be torn down")
}

// TestWorkerRunnerSharedEpochContainerQCTamperPodmanIntegration proves the container QC tamper defense
// against a real runtime: the shared container can physically write to /workspace and
// /.sofa/artifacts, so a QC round that writes through the mount must fail the node with the frozen
// error instead of passing the round.
func TestWorkerRunnerSharedEpochContainerQCTamperPodmanIntegration(t *testing.T) {
	skipWithoutPodmanImage(t, integrationImage)
	t.Setenv("SOFA_SCRIPTED_QC_TAMPER_WRITE", "forged.json")

	h := newSharedEpochHarness(t, sharedEpochOptions{
		harnessEnvRefs: map[string]string{"SOFA_SCRIPTED_QC_TAMPER_WRITE": "SOFA_SCRIPTED_QC_TAMPER_WRITE"},
	})

	outcome, err := h.runner.Run(context.Background(), h.request)
	require.Error(t, err, "a QC round that writes through the shared mount must fail the node")
	assert.Contains(t, err.Error(), "worker runner: qc workspace tampered during read-only QC round 1: artifacts: forged.json")
	assert.Equal(t, runner.StatusFailed, outcome.Status)
	assert.Equal(t, h.psBefore, podmanContainerNames(t), "a tampered node must still tear the epoch container down")
}

// TestWorkerRunnerSharedEpochContainerPausePodmanIntegration proves QC-008 against a real runtime: a
// Work turn that hands control back to a human must still destroy the live shared epoch container and
// leave no container or named volume behind.
func TestWorkerRunnerSharedEpochContainerPausePodmanIntegration(t *testing.T) {
	skipWithoutPodmanImage(t, integrationImage)
	t.Setenv("SOFA_SCRIPTED_PAUSE_FOR_HUMAN", "needs an operator decision")

	h := newSharedEpochHarness(t, sharedEpochOptions{
		harnessEnvRefs: map[string]string{"SOFA_SCRIPTED_PAUSE_FOR_HUMAN": "SOFA_SCRIPTED_PAUSE_FOR_HUMAN"},
	})

	outcome, err := h.runner.Run(context.Background(), h.request)
	require.NoError(t, err, "a pause is not a failure")
	require.Equal(t, runner.StatusWaitingHuman, outcome.Status, outcome.FailureReason)
	require.NotNil(t, outcome.DecisionRequest)
	assert.Equal(t, "needs an operator decision", outcome.DecisionRequest.Question)

	assert.Equal(t, h.psBefore, podmanContainerNames(t), "a paused node must tear the live epoch container down")
	assert.Equal(t, h.volumesBefore, podmanVolumeNames(t), "a paused node must release its temporary volumes")
}

// cancelOnStartEngine cancels the node context as soon as the epoch container has started, which is
// the hardest teardown case: the container is live while the node context is already dead.
type cancelOnStartEngine struct {
	sandboxruntime.Engine
	cancel context.CancelFunc
}

func (e *cancelOnStartEngine) StartNodeContainer(ctx context.Context, spec sandboxruntime.NodeContainerSpec) (sandboxruntime.NodeContainerHandle, error) {
	handle, err := e.Engine.StartNodeContainer(ctx, spec)
	if err == nil {
		e.cancel()
	}
	return handle, err
}

// TestWorkerRunnerSharedEpochContainerCancellationPodmanIntegration proves QC-008's cancellation case
// against a real runtime: teardown still removes the live container even though the node context that
// started it is already cancelled.
func TestWorkerRunnerSharedEpochContainerCancellationPodmanIntegration(t *testing.T) {
	skipWithoutPodmanImage(t, integrationImage)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := newSharedEpochHarness(t, sharedEpochOptions{
		wrapEngine: func(inner sandboxruntime.Engine) sandboxruntime.Engine {
			return &cancelOnStartEngine{Engine: inner, cancel: cancel}
		},
	})

	_, err := h.runner.Run(ctx, h.request)
	require.Error(t, err)
	require.ErrorIs(t, err, context.Canceled)

	assert.Equal(t, h.psBefore, podmanContainerNames(t), "a cancelled node must tear the live epoch container down")
	assert.Equal(t, h.volumesBefore, podmanVolumeNames(t), "a cancelled node must release its temporary volumes")
}

func TestWorkerRunnerCrossEpochDivergedWorkBranchRepublishGitIntegration(t *testing.T) {
	if _, lookErr := exec.LookPath("podman"); lookErr != nil {
		t.Skip("podman is required for the diverged work_branch republish test: exec: \"podman\": executable file not found in $PATH")
	}
	ctx := context.Background()
	bareDir, seedDir, baseSHA := initBareRepoForRunner(t)

	// Advance main to M_1 after Epoch 1 branches from baseSHA (M_0), so Epoch 2 produces a diverged history.
	runGitCLI(t, seedDir, "checkout", "main")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "upstream.txt"), []byte("from-M1\n"), 0o644))
	runGitCLI(t, seedDir, "add", "-A")
	runGitCLI(t, seedDir, "commit", "-m", "advance main to M1")
	runGitCLI(t, seedDir, "push", bareDir, "HEAD:refs/heads/main")
	m1SHA := runGitCLI(t, seedDir, "rev-parse", "HEAD")

	eng := sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{})
	platform, err := eng.DetectPlatform(ctx)
	require.NoError(t, err)
	pluginRoot := crossCompileScriptedPlugin(t, platform.Arch)

	sharedRoot := t.TempDir()
	blobStore, err := blob.NewLocalStore(filepath.Join(sharedRoot, "blobs"))
	require.NoError(t, err)
	artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})

	runID := "run-int-repub"
	nodeAddr := "worker.impl"
	ledger := git.NewLedger(git.SourceRef{URL: bareDir, Branch: "main"})
	gitAdapter := git.NewCLIAdapter(git.CLIAdapterOptions{Ledger: ledger})

	runEpoch := func(epoch uint64, base string) runner.NodeOutcome {
		cp, cpErr := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
			InitialEpoch: epoch,
			Ledger:       ledger,
			OwnerNode:    nodeAddr,
		})
		require.NoError(t, cpErr)
		r, rErr := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
			ControlPlane:  cp,
			GitAdapter:    gitAdapter,
			BlobStore:     blobStore,
			ArtifactSvc:   artSvc,
			SandboxEngine: eng,
			SessionLauncher: &runner.ContainerSessionLauncher{
				Installer:    harnessinstaller.NewInstaller(),
				ToolCacheDir: filepath.Join(sharedRoot, "tool-cache"),
				StartTimeout: 30 * time.Second,
			},
		})
		require.NoError(t, rErr)
		out, runErr := r.Run(ctx, runner.NodeExecutionRequest{
			RunID: runID, NodeAddr: nodeAddr, Epoch: epoch,
			RepoURL: bareDir, BasedSource: "main", BaseSHA: base,
			Sandboxes: map[string]sandboxspec.SandboxConfig{
				"sandbox.alpine": {Runtime: "podman", Image: integrationImage, Network: "bridge"},
			},
			Harnesses:         map[string]harnessspec.HarnessConfig{"harness.scripted": {Name: "scripted"}},
			PluginResolveOpts: harnessinstaller.ResolveOptions{PluginDir: pluginRoot},
			Worker: workerspec.Config{
				Sandbox: baseSandboxRef("alpine"), Harness: baseHarnessRef("scripted"),
				Model: "work-model", SystemPrompt: cty.StringVal("work"), Prompt: cty.StringVal("Implement feature"),
				WritablePaths: []string{"allowed/**"},
			},
		})
		require.NoError(t, runErr)
		require.Equal(t, runner.StatusSucceeded, out.Status)
		return out
	}

	out1 := runEpoch(1, baseSHA)
	out2 := runEpoch(2, m1SHA)
	require.Equal(t, out1.WorkBranch, out2.WorkBranch)
	require.NotEqual(t, out1.CommitSHA, out2.CommitSHA)
	// Each epoch republishes a single squashed commit on top of that epoch's base.
	requireSquashedWorkBranchPublish(t, bareDir, runID, nodeAddr, 1, baseSHA, out1.CommitSHA)
	requireSquashedWorkBranchPublish(t, bareDir, runID, nodeAddr, 2, m1SHA, out2.CommitSHA)

	// Verify real remote branch now points to out2.CommitSHA (descendant of m1SHA, diverged from out1.CommitSHA).
	remoteTip, containsM1, err := gitAdapter.BranchContainsSHA(ctx, bareDir, out2.WorkBranch, m1SHA, git.AuthConfig{})
	require.NoError(t, err)
	require.True(t, containsM1)
	require.Equal(t, out2.CommitSHA, remoteTip)
	_, containsW1, err := gitAdapter.BranchContainsSHA(ctx, bareDir, out2.WorkBranch, out1.CommitSHA, git.AuthConfig{})
	require.NoError(t, err)
	require.False(t, containsW1)
}

func TestExecuteMergeCandidateEndToEndGitAndPodmanIntegration(t *testing.T) {
	ctx := context.Background()
	bareDir, seedDir, baseSHA := initBareRepoForRunner(t)

	// Candidate 1: adds feat1.txt (passes gatekeeper).
	runGitCLI(t, seedDir, "checkout", "-b", "cand1")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "feat1.txt"), []byte("feat1\n"), 0o644))
	runGitCLI(t, seedDir, "add", "-A")
	runGitCLI(t, seedDir, "commit", "-m", "feat1")
	runGitCLI(t, seedDir, "push", bareDir, "HEAD:refs/heads/cand1")

	// Candidate 2: adds feat2.txt and updates shared.txt cleanly (passes gatekeeper).
	runGitCLI(t, seedDir, "checkout", "main")
	runGitCLI(t, seedDir, "checkout", "-b", "cand2")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "feat2.txt"), []byte("feat2\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "shared.txt"), []byte("line1-cand2\nline2-base\n"), 0o644))
	runGitCLI(t, seedDir, "add", "-A")
	runGitCLI(t, seedDir, "commit", "-m", "feat2")
	runGitCLI(t, seedDir, "push", bareDir, "HEAD:refs/heads/cand2")

	// Candidate 3a: conflicts with cand2 on shared.txt line 1.
	runGitCLI(t, seedDir, "checkout", "main")
	runGitCLI(t, seedDir, "checkout", "-b", "cand3_conflict")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "shared.txt"), []byte("line1-cand3\nline2-base\n"), 0o644))
	runGitCLI(t, seedDir, "add", "-A")
	runGitCLI(t, seedDir, "commit", "-m", "cand3 conflict")
	runGitCLI(t, seedDir, "push", bareDir, "HEAD:refs/heads/cand3_conflict")

	// Candidate 3b: rebases cleanly onto cand2, but creates fail_gatekeeper.flag which breaks real Podman gatekeeper!
	runGitCLI(t, seedDir, "checkout", "main")
	runGitCLI(t, seedDir, "checkout", "-b", "cand3_gk_fail")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "fail_gatekeeper.flag"), []byte("bad\n"), 0o644))
	runGitCLI(t, seedDir, "add", "-A")
	runGitCLI(t, seedDir, "commit", "-m", "cand3 breaks gatekeeper")
	runGitCLI(t, seedDir, "push", bareDir, "HEAD:refs/heads/cand3_gk_fail")

	ledger := git.NewLedger(git.SourceRef{URL: bareDir, Branch: "main"})
	gitAdapter := git.NewCLIAdapter(git.CLIAdapterOptions{Ledger: ledger})
	eng := sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{GitAdapter: gitAdapter})
	sb := sandboxspec.SandboxConfig{Runtime: "podman", Image: integrationImage, Network: "none"}
	gks := []workerspec.GatekeeperConfig{{
		Name:             "no_fail_flag",
		Command:          []string{"sh", "-c", "test ! -f fail_gatekeeper.flag"},
		WorkingDir:       ".",
		Timeout:          "1m",
		ExpectExitCode:   0,
		RequireCleanTree: true,
	}}

	// 1. Merge candidate 1.
	res1, err := runner.ExecuteMergeCandidate(ctx, runner.MergeCandidateRequest{
		RunID: "run-merge-int", MergeNodeAddr: "merge.integrate", Epoch: 1,
		RepoURL: bareDir, BasedSource: "main", BaseSHA: baseSHA,
		CandidateBranch: "cand1", Sandbox: sb, Gatekeepers: gks,
		GitAdapter: gitAdapter, Ledger: ledger, SandboxEngine: eng,
	})
	require.NoError(t, err)
	require.Equal(t, runner.MergeStatusSucceeded, res1.Status)
	targetBranch := res1.TargetBranch

	// 2. Merge candidate 2 -> linear history on top of candidate 1.
	res2, err := runner.ExecuteMergeCandidate(ctx, runner.MergeCandidateRequest{
		RunID: "run-merge-int", MergeNodeAddr: "merge.integrate", Epoch: 1,
		RepoURL: bareDir, BasedSource: "main", BaseSHA: baseSHA,
		CandidateBranch: "cand2", Sandbox: sb, Gatekeepers: gks,
		GitAdapter: gitAdapter, Ledger: ledger, SandboxEngine: eng,
	})
	require.NoError(t, err)
	require.Equal(t, runner.MergeStatusSucceeded, res2.Status)
	cand2MergedSHA := res2.MergedCommitSHA

	_, contains1, err := gitAdapter.BranchContainsSHA(ctx, bareDir, targetBranch, res1.MergedCommitSHA, git.AuthConfig{})
	require.NoError(t, err)
	require.True(t, contains1)

	// 3a. Conflicting candidate 3a -> MergeStatusReworkSource, targetBranch stays at cand2MergedSHA.
	res3a, err := runner.ExecuteMergeCandidate(ctx, runner.MergeCandidateRequest{
		RunID: "run-merge-int", MergeNodeAddr: "merge.integrate", Epoch: 1,
		RepoURL: bareDir, BasedSource: "main", BaseSHA: baseSHA,
		CandidateBranch: "cand3_conflict", Sandbox: sb, Gatekeepers: gks,
		GitAdapter: gitAdapter, Ledger: ledger, SandboxEngine: eng,
	})
	require.NoError(t, err)
	require.Equal(t, runner.MergeStatusReworkSource, res3a.Status)
	require.Equal(t, cand2MergedSHA, res3a.LatestTargetSHA)
	require.Equal(t, []string{"shared.txt"}, res3a.ConflictFiles)

	tipAfter3a, err := gitAdapter.ResolveBranchSHA(ctx, bareDir, targetBranch, git.AuthConfig{})
	require.NoError(t, err)
	require.Equal(t, cand2MergedSHA, tipAfter3a)

	// 3b. Gatekeeper-failing candidate 3b -> MergeStatusReworkSource, targetBranch stays at cand2MergedSHA.
	res3b, err := runner.ExecuteMergeCandidate(ctx, runner.MergeCandidateRequest{
		RunID: "run-merge-int", MergeNodeAddr: "merge.integrate", Epoch: 1,
		RepoURL: bareDir, BasedSource: "main", BaseSHA: baseSHA,
		CandidateBranch: "cand3_gk_fail", Sandbox: sb, Gatekeepers: gks,
		GitAdapter: gitAdapter, Ledger: ledger, SandboxEngine: eng,
	})
	require.NoError(t, err)
	require.Equal(t, runner.MergeStatusReworkSource, res3b.Status)
	require.Equal(t, cand2MergedSHA, res3b.LatestTargetSHA)
	require.NotNil(t, res3b.GatekeeperFailure)
	require.Equal(t, 1, res3b.GatekeeperFailure.ExitCode)

	tipAfter3b, err := gitAdapter.ResolveBranchSHA(ctx, bareDir, targetBranch, git.AuthConfig{})
	require.NoError(t, err)
	require.Equal(t, cand2MergedSHA, tipAfter3b)
}

func TestWorkerRunnerBundleMountSkillStagingAndGatekeeperIntegration(t *testing.T) {
	ctx := context.Background()
	bareDir, _, _ := initBareRepoForRunner(t)

	eng := sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{})
	platform, err := eng.DetectPlatform(ctx)
	require.NoError(t, err)
	pluginRoot := crossCompileScriptedPlugin(t, platform.Arch)

	// Author config/ + external skills, save .sofaplan, and extract full <extractRoot>.
	srcRoot := t.TempDir()
	configDir := filepath.Join(srcRoot, "config")
	require.NoError(t, os.MkdirAll(filepath.Join(configDir, "skills", "enabled_skill", "scripts"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "skills", "enabled_skill", "SKILL.md"), []byte("---\nname: enabled-skill\n---\n# Enabled\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "skills", "enabled_skill", "scripts", "helper.sh"), []byte("#!/bin/sh\necho helper-ok\n"), 0o755))

	require.NoError(t, os.MkdirAll(filepath.Join(configDir, "skills", "disabled_skill"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "skills", "disabled_skill", "SKILL.md"), []byte("---\nname: disabled_skill\n---\n# Disabled\n"), 0o644))

	require.NoError(t, os.WriteFile(filepath.Join(configDir, "gatekeeper.sh"), []byte("#!/bin/sh\ntest \"$(cat allowed/feature.txt)\" = \"feature-v1\"\n"), 0o755))

	extSkillsDir := filepath.Join(srcRoot, "ext-skills")
	require.NoError(t, os.MkdirAll(filepath.Join(extSkillsDir, "ext_helper", "scripts"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(extSkillsDir, "ext_helper", "SKILL.md"), []byte("---\nname: ext-helper\n---\n# External\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(extSkillsDir, "ext_helper", "scripts", "helper.sh"), []byte("#!/bin/sh\necho ext-ok\n"), 0o755))

	planned, err := plan.New(plan.Args{
		Directory:  configDir,
		BundlePath: "config",
		Nodes: []plan.NodeSpec{
			{
				Address:          "worker.impl",
				CanonicalAddress: "worker.impl",
				Kind:             "worker",
				Config: cty.ObjectVal(map[string]cty.Value{
					"skill_directories": cty.ListVal([]cty.Value{
						cty.StringVal("./skills"),
						cty.StringVal("../ext-skills"),
					}),
				}),
			},
		},
	})
	require.NoError(t, err)

	archivePath := filepath.Join(t.TempDir(), "bundle.sofaplan")
	require.NoError(t, plan.SaveArchive(archivePath, planned, plan.ArchiveSource{
		ConfigDir:     configDir,
		RootSourceDir: configDir,
	}))

	extractRoot := filepath.Join(t.TempDir(), "extracted")
	loaded, err := plan.LoadArchive(archivePath, extractRoot, plan.LoadArchiveOptions{})
	require.NoError(t, err)

	var normalizedDirs []string
	rawDirs := loaded.Plan.Nodes()[0].Config.GetAttr("skill_directories")
	for it := rawDirs.ElementIterator(); it.Next(); {
		_, v := it.Element()
		normalizedDirs = append(normalizedDirs, v.AsString())
	}
	require.Len(t, normalizedDirs, 2)
	require.Equal(t, "config/skills", normalizedDirs[0])
	require.True(t, strings.HasPrefix(normalizedDirs[1], "external_skills/"))

	sharedRoot := t.TempDir()
	blobStore, err := blob.NewLocalStore(filepath.Join(sharedRoot, "blobs"))
	require.NoError(t, err)
	artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})

	runID := "run-int-skills"
	nodeAddr := "worker.impl"
	ledger := git.NewLedger(git.SourceRef{URL: bareDir, Branch: "main"})
	gitAdapter := git.NewCLIAdapter(git.CLIAdapterOptions{Ledger: ledger})
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
		InitialEpoch: 1,
		Ledger:       ledger,
		OwnerNode:    nodeAddr,
	})
	require.NoError(t, err)

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:  cp,
		GitAdapter:    gitAdapter,
		BlobStore:     blobStore,
		ArtifactSvc:   artSvc,
		SandboxEngine: eng,
		SessionLauncher: &runner.ContainerSessionLauncher{
			Installer:    harnessinstaller.NewInstaller(),
			ToolCacheDir: filepath.Join(sharedRoot, "tool-cache"),
			StartTimeout: 30 * time.Second,
		},
	})
	require.NoError(t, err)

	psBefore, err := exec.Command("podman", "ps", "-a", "--format", "{{.Names}}").CombinedOutput()
	require.NoError(t, err)

	outcome, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		Epoch:       1,
		RepoURL:     bareDir,
		BasedSource: "main",
		BundleDir:   extractRoot,
		TempRoot:    filepath.Join(sharedRoot, "runner-tmp"),
		Sandboxes: map[string]sandboxspec.SandboxConfig{
			"sandbox.alpine": {Runtime: "podman", Image: integrationImage, Network: "bridge"},
		},
		Harnesses: map[string]harnessspec.HarnessConfig{
			"harness.scripted": {Name: "scripted"},
		},
		PluginResolveOpts: harnessinstaller.ResolveOptions{
			PluginDir: pluginRoot,
		},
		Worker: workerspec.Config{
			Sandbox:          baseSandboxRef("alpine"),
			Harness:          baseHarnessRef("scripted"),
			Model:            "work-skills-model",
			SystemPrompt:     cty.StringVal("work"),
			Prompt:           cty.StringVal("Verify skills"),
			WritablePaths:    []string{"allowed/**"},
			SkillDirectories: normalizedDirs,
			Skills:           []string{"enabled_skill", "disabled_skill", "ext-helper", "missing_skill"},
			DisabledSkills:   []string{"disabled_skill"},
			QC: &workerspec.QCConfig{
				Gatekeepers: []workerspec.GatekeeperConfig{
					{
						Name:             "bundle_gk",
						Command:          []string{"config/gatekeeper.sh"},
						WorkingDir:       ".",
						Timeout:          "1m",
						ExpectExitCode:   0,
						RequireCleanTree: true,
					},
				},
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)

	require.Eventually(t, func() bool {
		psAfter, psErr := exec.Command("podman", "ps", "-a", "--format", "{{.Names}}").CombinedOutput()
		return psErr == nil && strings.TrimSpace(string(psBefore)) == strings.TrimSpace(string(psAfter))
	}, 10*time.Second, 200*time.Millisecond)
}

// buildNativeScriptedPlugin builds ./testdata/scriptedplugin for the current GOOS/GOARCH so host
// runtime integration tests need no cross-compilation.
func buildNativeScriptedPlugin(t *testing.T) string {
	t.Helper()
	pluginRoot := t.TempDir()
	exeName := "sofa-harness-scripted"
	if runtime.GOOS == "windows" {
		exeName += ".exe"
	}
	binPath := filepath.Join(pluginRoot, "sofa-harness-scripted", runtime.GOOS+"_"+runtime.GOARCH, exeName)
	require.NoError(t, os.MkdirAll(filepath.Dir(binPath), 0o755))

	cmd := exec.Command("go", "build", "-trimpath", "-o", binPath, "./testdata/scriptedplugin")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "build native scriptedplugin: %s", string(out))
	require.NoError(t, os.Chmod(binPath, 0o755))
	return pluginRoot
}

// treeDigest hashes every regular file under root, excluding .git.
func treeDigest(t *testing.T, root string) string {
	t.Helper()
	h := sha256.New()
	var rels []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if entry.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		rels = append(rels, filepath.ToSlash(rel))
		return nil
	})
	require.NoError(t, err)
	sort.Strings(rels)
	for _, rel := range rels {
		body, readErr := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		require.NoError(t, readErr)
		fmt.Fprintf(h, "%s\x00%s\x00", rel, body)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// probeLauncher wraps the real host launcher to observe QC isolation while the clone is live.
type probeLauncher struct {
	inner runner.SessionLauncher
	test  *testing.T

	mu               sync.Mutex
	workWS           string
	mainDigestBefore string
	mainDigestAfter  string
	clonePath        string
	cloneShallow     bool
	cloneIsMain      bool
}

func (l *probeLauncher) Launch(ctx context.Context, req runner.SessionLaunchRequest) (runner.SessionHandle, error) {
	l.mu.Lock()
	phase := req.Phase
	switch phase {
	case "work":
		if l.workWS == "" {
			l.workWS = req.MountLayout.HostWorkspaceDir
		}
	case "qc":
		l.clonePath = req.MountLayout.HostWorkspaceDir
		if info, statErr := os.Stat(filepath.Join(l.clonePath, ".git", "shallow")); statErr == nil && !info.IsDir() {
			l.cloneShallow = true
		}
		l.cloneIsMain = l.clonePath == l.workWS
		l.mainDigestBefore = treeDigest(l.test, l.workWS)
	}
	l.mu.Unlock()

	handle, err := l.inner.Launch(ctx, req)
	if err != nil {
		return nil, err
	}
	return &probeHandle{SessionHandle: handle, launch: l, phase: phase}, nil
}

type probeHandle struct {
	runner.SessionHandle
	launch *probeLauncher
	phase  string
}

func (h *probeHandle) Close() error {
	err := h.SessionHandle.Close()
	if h.phase == "qc" {
		h.launch.mu.Lock()
		h.launch.mainDigestAfter = treeDigest(h.launch.test, h.launch.workWS)
		h.launch.mu.Unlock()
	}
	return err
}

func TestWorkerRunnerHostRuntimeEndToEndIntegration(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required for the host runtime integration test")
	}
	t.Setenv("SOFA_SCRIPTED_HOST_MODE", "1")

	ctx := context.Background()
	bareDir, _, baseSHA := initBareRepoForRunner(t)
	pluginRoot := buildNativeScriptedPlugin(t)

	sharedRoot := t.TempDir()
	tempRoot := filepath.Join(sharedRoot, "runner-tmp")
	blobStore, err := blob.NewLocalStore(filepath.Join(sharedRoot, "blobs"))
	require.NoError(t, err)
	artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})

	runID := "run-host-int"
	nodeAddr := "worker.host"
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

	probe := &probeLauncher{
		inner: &runner.HostSessionLauncher{
			Installer:    harnessinstaller.NewInstaller(),
			ToolCacheDir: filepath.Join(sharedRoot, "tool-cache"),
			StartTimeout: 60 * time.Second,
		},
		test: t,
	}
	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      gitAdapter,
		BlobStore:       blobStore,
		ArtifactSvc:     artSvc,
		SandboxEngine:   sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{GitAdapter: gitAdapter}),
		SessionLauncher: probe,
	})
	require.NoError(t, err)

	outcome, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		Epoch:       1,
		RepoURL:     bareDir,
		BasedSource: "main",
		TempRoot:    tempRoot,
		Sandboxes: map[string]sandboxspec.SandboxConfig{
			"sandbox.host": {Runtime: sandboxspec.HostRuntime, Network: "host"},
		},
		Harnesses: map[string]harnessspec.HarnessConfig{
			"harness.scripted": {Name: "scripted"},
		},
		PluginResolveOpts: harnessinstaller.ResolveOptions{PluginDir: pluginRoot},
		Worker: workerspec.Config{
			Sandbox:      baseSandboxRef("host"),
			Harness:      baseHarnessRef("scripted"),
			Model:        "work-model",
			SystemPrompt: cty.StringVal("work"),
			Prompt:       cty.StringVal("Implement feature"),
			QC: &workerspec.QCConfig{
				Criteria: cty.MapVal(map[string]cty.Value{
					"feature_content": cty.StringVal("feature.txt and report.json must be valid"),
				}),
				Model:       "qc-model",
				MaxQCRounds: 1,
				Gatekeepers: []workerspec.GatekeeperConfig{{
					Name:       "status",
					Command:    []string{"git", "status", "--porcelain", "-uall"},
					WorkingDir: ".",
					Timeout:    "1m",
				}},
			},
			Artifacts: map[string]workerspec.Artifact{
				"report": {Name: "report", Type: "file", Path: "report.json", Description: "report", Required: true, NonEmpty: true},
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status, outcome.FailureReason)
	// Allow a small settle window so any late mutation would still be observed below.
	time.Sleep(50 * time.Millisecond)

	expectedBranch := git.WorkBranchName(runID, nodeAddr)
	require.Equal(t, expectedBranch, outcome.WorkBranch)
	require.NotEqual(t, baseSHA, outcome.CommitSHA)
	requireSquashedWorkBranchPublish(t, bareDir, runID, nodeAddr, 1, baseSHA, outcome.CommitSHA)

	// QC really ran inside the shallow clone and never touched the main workspace.
	require.NotEmpty(t, probe.clonePath, "QC must have run in a clone")
	require.True(t, probe.cloneShallow, "the QC clone must be shallow (.git/shallow)")
	require.False(t, probe.cloneIsMain, "QC must never receive the main workspace")
	require.Equal(t, "qc-workspace-r1", filepath.Base(probe.clonePath))
	require.NotEmpty(t, probe.mainDigestBefore)
	require.Equal(t, probe.mainDigestBefore, probe.mainDigestAfter, "the main workspace must be byte-identical across QC")

	// sofa/work/<run> was pushed and never contains .sofa.
	lsRemote := runGitCLI(t, sharedRoot, "ls-remote", bareDir, "refs/heads/"+expectedBranch)
	require.Contains(t, lsRemote, expectedBranch, "work branch must be pushed to the bare remote")
	tree := runGitCLI(t, sharedRoot, "--git-dir="+bareDir, "ls-tree", "-r", "--name-only", "refs/heads/"+expectedBranch)
	require.NotEmpty(t, tree)
	require.NotContains(t, tree, ".sofa/")
	require.Contains(t, tree, "allowed/feature.txt")
}

// TestWorkerRunnerHostNestedProbeReceivesSessionEnvIntegration proves the container_nesting probe
// channel itself: probe settings travel in OpenSessionRequest.harness_env, so a probe configured
// through harness env_refs must run, must select the command for its own phase, and must publish its
// captured output. It needs no container runtime, which keeps the channel covered where a nested
// runtime is unavailable.
func TestWorkerRunnerHostNestedProbeReceivesSessionEnvIntegration(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required for the host runtime integration test")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is required to run the nested probe stand-in")
	}
	t.Setenv("SOFA_SCRIPTED_HOST_MODE", "1")
	probeJSON, err := json.Marshal(map[string][]string{
		"work": {"sh", "-c", "printf 'work-phase-ran\\n'"},
		"qc":   {"sh", "-c", "printf 'qc-phase-ran\\n'"},
	})
	require.NoError(t, err)
	t.Setenv("SOFA_SCRIPTED_NESTED_COMMAND", string(probeJSON))
	t.Setenv("SOFA_SCRIPTED_NESTED_OUTPUT", filepath.Join("allowed", "nested-probe.txt"))

	ctx := context.Background()
	bareDir, _, baseSHA := initBareRepoForRunner(t)
	pluginRoot := buildNativeScriptedPlugin(t)

	sharedRoot := t.TempDir()
	blobStore, err := blob.NewLocalStore(filepath.Join(sharedRoot, "blobs"))
	require.NoError(t, err)
	artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})

	runID := "run-host-probe"
	nodeAddr := "worker.hostprobe"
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

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:  cp,
		GitAdapter:    gitAdapter,
		BlobStore:     blobStore,
		ArtifactSvc:   artSvc,
		SandboxEngine: sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{GitAdapter: gitAdapter}),
		SessionLauncher: &runner.HostSessionLauncher{
			Installer:    harnessinstaller.NewInstaller(),
			ToolCacheDir: filepath.Join(sharedRoot, "tool-cache"),
			StartTimeout: 60 * time.Second,
		},
	})
	require.NoError(t, err)

	outcome, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		Epoch:       1,
		RepoURL:     bareDir,
		BasedSource: "main",
		BaseSHA:     baseSHA,
		TempRoot:    filepath.Join(sharedRoot, "runner-tmp"),
		Sandboxes: map[string]sandboxspec.SandboxConfig{
			"sandbox.host": {Runtime: sandboxspec.HostRuntime, Network: "host"},
		},
		Harnesses: map[string]harnessspec.HarnessConfig{
			"harness.scripted": {
				Name: "scripted",
				EnvRefs: map[string]string{
					"SOFA_SCRIPTED_NESTED_COMMAND": "SOFA_SCRIPTED_NESTED_COMMAND",
					"SOFA_SCRIPTED_NESTED_OUTPUT":  "SOFA_SCRIPTED_NESTED_OUTPUT",
				},
			},
		},
		PluginResolveOpts: harnessinstaller.ResolveOptions{PluginDir: pluginRoot},
		Worker: workerspec.Config{
			Sandbox:      baseSandboxRef("host"),
			Harness:      baseHarnessRef("scripted"),
			Model:        "work-model",
			SystemPrompt: cty.StringVal("work"),
			Prompt:       cty.StringVal("Implement feature"),
			QC: &workerspec.QCConfig{
				Criteria:    cty.MapVal(map[string]cty.Value{"feature_content": cty.StringVal("feature.txt must be valid")}),
				Model:       "qc-model",
				MaxQCRounds: 1,
			},
			Artifacts: map[string]workerspec.Artifact{
				"report": {Name: "report", Type: "file", Path: "report.json", Description: "report", Required: true, NonEmpty: true},
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status, outcome.FailureReason)

	branch := git.WorkBranchName(runID, nodeAddr)
	captured := runGitCLI(t, sharedRoot, "--git-dir="+bareDir, "show", "refs/heads/"+branch+":allowed/nested-probe.txt")
	assert.Contains(t, captured, "work-phase-ran", "the Work-phase probe must run and publish its output")
	assert.NotContains(t, captured, "qc-phase-ran", "phase selection must keep the QC command out of the Work phase")
}

// TestWorkerRunnerHostQCGatekeeperMutationWithCleanTreeIntegration asserts that a real host
// gatekeeper which mutates an ignored artifact can never become the QC baseline, even when it
// declares require_clean_worktree = true (a git-based clean-tree restore cannot undo writes to
// ignored state such as .sofa/artifacts).
func TestWorkerRunnerHostQCGatekeeperMutationWithCleanTreeIntegration(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required for the host runtime integration test")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is required to run a mutating gatekeeper")
	}
	t.Setenv("SOFA_SCRIPTED_HOST_MODE", "1")

	ctx := context.Background()
	bareDir, _, _ := initBareRepoForRunner(t)
	pluginRoot := buildNativeScriptedPlugin(t)

	sharedRoot := t.TempDir()
	tempRoot := filepath.Join(sharedRoot, "runner-tmp")
	blobStore, err := blob.NewLocalStore(filepath.Join(sharedRoot, "blobs"))
	require.NoError(t, err)
	artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})

	runID := "run-host-gk-mutate"
	nodeAddr := "worker.host"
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

	probe := &probeLauncher{
		inner: &runner.HostSessionLauncher{
			Installer:    harnessinstaller.NewInstaller(),
			ToolCacheDir: filepath.Join(sharedRoot, "tool-cache"),
			StartTimeout: 60 * time.Second,
		},
		test: t,
	}
	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      gitAdapter,
		BlobStore:       blobStore,
		ArtifactSvc:     artSvc,
		SandboxEngine:   sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{GitAdapter: gitAdapter}),
		SessionLauncher: probe,
	})
	require.NoError(t, err)

	outcome, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		Epoch:       1,
		RepoURL:     bareDir,
		BasedSource: "main",
		TempRoot:    tempRoot,
		Sandboxes: map[string]sandboxspec.SandboxConfig{
			"sandbox.host": {Runtime: sandboxspec.HostRuntime, Network: "host"},
		},
		Harnesses: map[string]harnessspec.HarnessConfig{
			"harness.scripted": {Name: "scripted"},
		},
		PluginResolveOpts: harnessinstaller.ResolveOptions{PluginDir: pluginRoot},
		Worker: workerspec.Config{
			Sandbox:      baseSandboxRef("host"),
			Harness:      baseHarnessRef("scripted"),
			Model:        "work-model",
			SystemPrompt: cty.StringVal("work"),
			Prompt:       cty.StringVal("Implement feature"),
			QC: &workerspec.QCConfig{
				Criteria: cty.MapVal(map[string]cty.Value{
					"feature_content": cty.StringVal("feature.txt and report.json must be valid"),
				}),
				Model:                "qc-model",
				MaxQCRounds:          1,
				MaxGatekeeperReworks: 0,
				Gatekeepers: []workerspec.GatekeeperConfig{{
					Name:             "forger",
					Command:          []string{"sh", "-c", "printf '{\"status\":\"forged\"}' > .sofa/artifacts/report.json"},
					WorkingDir:       ".",
					Timeout:          "1m",
					RequireCleanTree: true,
				}},
			},
			Artifacts: map[string]workerspec.Artifact{
				"report": {Name: "report", Type: "file", Path: "report.json", Description: "report", Required: true, NonEmpty: true},
			},
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "worker runner: qc workspace tampered during read-only QC round 1:")
	assert.Equal(t, runner.StatusFailed, outcome.Status)
	if probe.clonePath != "" {
		assert.Equal(t, "qc-workspace-r1", filepath.Base(probe.clonePath), "the tampering must be detected in the QC clone")
	}
}

// TestWorkerRunnerHostQCSymlinkEscapeIsTamperIntegration asserts that a tracked symlink which
// resolves back into the Work workspace cannot be used to mutate published state. The QC clone and
// the main workspace are siblings under the exec root, so a relative link such as
// ../workspace/allowed/feature.txt is "self" inside the workspace but escapes the clone. The clone
// snapshot records only the link target, which stays unchanged, so the round must be rejected by
// verifying the Work workspace itself.
func TestWorkerRunnerHostQCSymlinkEscapeIsTamperIntegration(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required for the host runtime integration test")
	}
	t.Setenv("SOFA_SCRIPTED_HOST_MODE", "1")

	ctx := context.Background()
	bareDir, seedDir, _ := initBareRepoForRunner(t)
	require.NoError(t, os.Symlink(
		filepath.Join("..", "workspace", "allowed", "feature.txt"),
		filepath.Join(seedDir, "escape-link")))
	runGitCLI(t, seedDir, "add", "-A")
	runGitCLI(t, seedDir, "commit", "-m", "track escaping link")
	runGitCLI(t, seedDir, "push", bareDir, "HEAD:refs/heads/main")

	pluginRoot := buildNativeScriptedPlugin(t)
	sharedRoot := t.TempDir()
	tempRoot := filepath.Join(sharedRoot, "runner-tmp")
	markerPath := filepath.Join(sharedRoot, "qc-marker.txt")
	t.Setenv("SOFA_SCRIPTED_QC_MARKER", markerPath)
	t.Setenv("SOFA_SCRIPTED_QC_ESCAPE_WRITE", "escape-link")

	blobStore, err := blob.NewLocalStore(filepath.Join(sharedRoot, "blobs"))
	require.NoError(t, err)
	artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})

	runID := "run-host-symlink"
	nodeAddr := "worker.symlink"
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

	probe := &probeLauncher{
		inner: &runner.HostSessionLauncher{
			Installer:    harnessinstaller.NewInstaller(),
			ToolCacheDir: filepath.Join(sharedRoot, "tool-cache"),
			StartTimeout: 60 * time.Second,
		},
		test: t,
	}
	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      gitAdapter,
		BlobStore:       blobStore,
		ArtifactSvc:     artSvc,
		SandboxEngine:   sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{GitAdapter: gitAdapter}),
		SessionLauncher: probe,
	})
	require.NoError(t, err)

	outcome, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		Epoch:       1,
		RepoURL:     bareDir,
		BasedSource: "main",
		TempRoot:    tempRoot,
		Sandboxes: map[string]sandboxspec.SandboxConfig{
			"sandbox.host": {Runtime: sandboxspec.HostRuntime, Network: "host"},
		},
		Harnesses: map[string]harnessspec.HarnessConfig{
			"harness.scripted": {Name: "scripted"},
		},
		PluginResolveOpts: harnessinstaller.ResolveOptions{PluginDir: pluginRoot},
		Worker: workerspec.Config{
			Sandbox:      baseSandboxRef("host"),
			Harness:      baseHarnessRef("scripted"),
			Model:        "work-model",
			SystemPrompt: cty.StringVal("work"),
			Prompt:       cty.StringVal("Implement feature"),
			QC: &workerspec.QCConfig{
				Criteria: cty.MapVal(map[string]cty.Value{
					"feature_content": cty.StringVal("feature.txt and report.json must be valid"),
				}),
				Model:       "qc-model",
				MaxQCRounds: 1,
				Gatekeepers: []workerspec.GatekeeperConfig{{
					Name:       "status",
					Command:    []string{"git", "status", "--porcelain", "-uall"},
					WorkingDir: ".",
					Timeout:    "1m",
				}},
			},
			Artifacts: map[string]workerspec.Artifact{
				"report": {Name: "report", Type: "file", Path: "report.json", Description: "report", Required: true, NonEmpty: true},
			},
		},
	})

	// QC really executed: the marker is written by the QC turn itself, before it submits a verdict.
	markerBytes, markerErr := os.ReadFile(markerPath)
	require.NoError(t, markerErr, "the QC turn must actually run")
	require.Contains(t, string(markerBytes), "host=true")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "worker runner: qc mutated the work workspace during read-only QC round 1: workspace: allowed/feature.txt")
	assert.Equal(t, runner.StatusFailed, outcome.Status)
	assert.Empty(t, outcome.CommitSHA, "no commit may be published from a tampered round")

	// Nothing was published: the work branch was never pushed and main is unchanged.
	workBranch := git.WorkBranchName(runID, nodeAddr)
	lsRemote := runGitCLI(t, sharedRoot, "ls-remote", bareDir, "refs/heads/"+workBranch)
	assert.Empty(t, lsRemote, "a tampered round must not push a work branch")

	mainTree := runGitCLI(t, sharedRoot, "--git-dir="+bareDir, "show", "refs/heads/main:allowed/base.txt")
	assert.Equal(t, "base", mainTree)
}

// nestingE2EWorkImage must ship the nested engine client CLI (podman) because the Work turn shells
// out through the sidecar socket that CONTAINER_HOST/DOCKER_HOST point at.
const nestingE2EWorkImage = sandboxspec.DefaultNestedPodmanImage

// nestingE2ENestedImage ships git so the nested probe can read /workspace history from inside the
// nested container; plain alpine has no git CLI.
const nestingE2ENestedImage = "alpine/git:latest"

// nestingE2EWorkMarker is the image tag the Work probe creates inside the shared image store.
// Slice 057 runs Work, Gatekeeper and QC against one long-lived epoch container and therefore one
// nesting sidecar, so the marker's presence in a later round is what proves the store really is
// shared; separate per-phase stores would make it absent.
const nestingE2EWorkMarker = "work-store-marker"

// TestWorkerRunnerContainerNestingEndToEnd drives the whole Stage 5 slice against a real nested
// runtime: the Work sandbox declares `container_nesting {}`, the Work turn shells out through the
// sidecar socket, Gatekeeper and read-only QC run nested commands in the same shared epoch sidecar
// (slice 057), a clean branch commit is produced, and no container or named volume survives the run.
//
// Probe configuration is delivered through OpenSessionRequest.harness_env (the per-session gRPC
// channel), not the container launch environment, and the Work probe writes its output to a path
// inside writable_paths so the evidence is published in the branch instead of a temp directory the
// runner deletes. QC and gatekeeper rounds must be read-only, so their probes only assert (exit
// code) and never write: a failing nested call fails the turn and therefore the node.
func TestWorkerRunnerContainerNestingEndToEnd(t *testing.T) {
	if _, lookErr := exec.LookPath("podman"); lookErr != nil {
		t.Skip("podman is required for the container_nesting end-to-end test: exec: \"podman\": executable file not found in $PATH")
	}
	if runtime.GOOS == "windows" {
		t.Skip("the container_nesting end-to-end probe uses `sh -c` inside the Work container and is not exercised on Windows")
	}

	workProbe := []string{"sh", "-c", `set -e
podman run --rm -v /workspace:/app:ro ` + nestingE2ENestedImage + ` sh -c 'git -C /app log -n 1 --oneline && ls /app'
podman tag ` + nestingE2ENestedImage + ` ` + nestingE2EWorkMarker + `:latest
podman images --format '{{.Repository}}:{{.Tag}}'`}
	qcProbe := []string{"sh", "-c", `set -e
if ! podman images --format '{{.Repository}}:{{.Tag}}' | grep -qx '` + nestingE2EWorkMarker + `:latest'; then
	echo "the QC round must reuse the Work sidecar image store"
	exit 1
fi
podman run --rm -v /workspace:/app:ro ` + nestingE2ENestedImage + ` sh -c 'git -C /app rev-list --count HEAD && ls /app/allowed'`}
	probeJSON, err := json.Marshal(map[string][]string{"work": workProbe, "qc": qcProbe})
	require.NoError(t, err)
	t.Setenv("SOFA_SCRIPTED_NESTED_COMMAND", string(probeJSON))
	t.Setenv("SOFA_SCRIPTED_NESTED_OUTPUT", filepath.Join("allowed", "nested-probe.txt"))

	ctx := context.Background()
	// Two commits so the probe's `git -C /app log -n 1` proves the nested container sees real
	// BaseSHA..HEAD history through the mounted work clone.
	bareDir, seedDir, baseSHA := initBareRepoForRunner(t)
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "shared.txt"), []byte("line1-base\nline2-change\n"), 0o644))
	runGitCLI(t, seedDir, "add", "-A")
	runGitCLI(t, seedDir, "commit", "-m", "second commit")
	runGitCLI(t, seedDir, "push", bareDir, "HEAD:refs/heads/main")

	eng := sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{})
	platform, err := eng.DetectPlatform(ctx)
	require.NoError(t, err)
	pluginRoot := crossCompileScriptedPlugin(t, platform.Arch)

	sharedRoot := t.TempDir()
	tempRoot := filepath.Join(sharedRoot, "runner-tmp")
	blobStore, err := blob.NewLocalStore(filepath.Join(sharedRoot, "blobs"))
	require.NoError(t, err)
	artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})

	runID := "run-int-nesting"
	nodeAddr := "worker.nesting"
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

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:  cp,
		GitAdapter:    gitAdapter,
		BlobStore:     blobStore,
		ArtifactSvc:   artSvc,
		SandboxEngine: eng,
		SessionLauncher: &runner.ContainerSessionLauncher{
			Installer:    harnessinstaller.NewInstaller(),
			ToolCacheDir: filepath.Join(sharedRoot, "tool-cache"),
			StartTimeout: 60 * time.Second,
		},
	})
	require.NoError(t, err)

	psBefore := podmanContainerNames(t)
	volumesBefore := podmanVolumeNames(t)

	workSandbox := sandboxspec.SandboxConfig{Runtime: "podman", Image: nestingE2EWorkImage, Network: "bridge"}
	workSandbox.ContainerNesting = &sandboxspec.ContainerNestingSpec{
		Runtime:        "podman",
		Image:          sandboxspec.DefaultNestedPodmanImage,
		Privileged:     true,
		StartupTimeout: sandboxspec.DefaultNestingStartupTimeout,
	}
	// Gatekeepers and the read-only QC session run in this sandbox, and both probe the nested
	// engine, so the image must carry the client CLI as well.
	qcSandbox := sandboxspec.SandboxConfig{Runtime: "podman", Image: nestingE2EWorkImage, Network: "bridge"}
	qcSandbox.ContainerNesting = &sandboxspec.ContainerNestingSpec{
		Runtime:        "podman",
		Image:          sandboxspec.DefaultNestedPodmanImage,
		Privileged:     true,
		StartupTimeout: sandboxspec.DefaultNestingStartupTimeout,
	}

	outcome, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		Epoch:       1,
		RepoURL:     bareDir,
		BasedSource: "main",
		BaseSHA:     baseSHA,
		TempRoot:    tempRoot,
		Sandboxes: map[string]sandboxspec.SandboxConfig{
			"sandbox.work": workSandbox,
			"sandbox.qc":   qcSandbox,
		},
		Harnesses: map[string]harnessspec.HarnessConfig{
			"harness.scripted": {
				Name: "scripted",
				EnvRefs: map[string]string{
					"SOFA_SCRIPTED_NESTED_COMMAND": "SOFA_SCRIPTED_NESTED_COMMAND",
					"SOFA_SCRIPTED_NESTED_OUTPUT":  "SOFA_SCRIPTED_NESTED_OUTPUT",
				},
			},
		},
		PluginResolveOpts: harnessinstaller.ResolveOptions{PluginDir: pluginRoot},
		Worker: workerspec.Config{
			Sandbox:       baseSandboxRef("work"),
			Harness:       baseHarnessRef("scripted"),
			Model:         "work-model",
			SystemPrompt:  cty.StringVal("work"),
			Prompt:        cty.StringVal("Implement feature"),
			WritablePaths: []string{"allowed/**"},
			Artifacts: map[string]workerspec.Artifact{
				"report": {Name: "report", Type: "file", Path: "report.json", Description: "report", Required: true, NonEmpty: true},
			},
			QC: &workerspec.QCConfig{
				Harness:     baseHarnessRef("scripted"),
				Criteria:    cty.MapVal(map[string]cty.Value{"feature_content": cty.StringVal("feature.txt must match")}),
				Model:       "qc-model",
				MaxQCRounds: 2,
				Gatekeepers: []workerspec.GatekeeperConfig{
					{
						Name:           "verify_feature",
						Command:        []string{"sh", "-c", `test "$(cat allowed/feature.txt)" = "feature-v1"`},
						WorkingDir:     ".",
						Timeout:        "1m",
						ExpectExitCode: 0,
					},
					{
						// Runs a real nested-engine call inside the shared epoch container and fails
						// unless it sees the image Work tagged in the same store: slice 057 shares one
						// sidecar per epoch instead of giving every phase a clean store.
						Name: "gatekeeper_shares_work_store",
						Command: []string{"sh", "-c", `if ! podman images --format '{{.Repository}}:{{.Tag}}' | grep -qx '` +
							nestingE2EWorkMarker + `:latest'; then echo "the gatekeeper must reuse the Work sidecar image store"; exit 1; fi`},
						WorkingDir:     ".",
						Timeout:        "1m",
						ExpectExitCode: 0,
					},
				},
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status, outcome.FailureReason)
	require.Equal(t, git.WorkBranchName(runID, nodeAddr), outcome.WorkBranch)
	require.NotEqual(t, baseSHA, outcome.CommitSHA)
	requireSquashedWorkBranchPublish(t, bareDir, runID, nodeAddr, 1, baseSHA, outcome.CommitSHA)

	// A clean branch commit exists on the bare remote.
	verifyWs := filepath.Join(t.TempDir(), "verify-nesting")
	require.NoError(t, gitAdapter.PrepareWorkspace(ctx, bareDir, outcome.WorkBranch, outcome.CommitSHA, verifyWs, git.AuthConfig{}))
	featBytes, err := os.ReadFile(filepath.Join(verifyWs, "allowed", "feature.txt"))
	require.NoError(t, err)
	assert.Equal(t, "feature-v1", strings.TrimSpace(strings.ReplaceAll(string(featBytes), "\r\n", "\n")))

	// The Work probe really executed: its output is durable because it was published inside
	// writable_paths rather than written to a host temp directory.
	probeBytes, err := os.ReadFile(filepath.Join(verifyWs, "allowed", "nested-probe.txt"))
	require.NoError(t, err, "the Work nested probe must publish its output under writable_paths")
	probeOut := string(probeBytes)
	assert.Contains(t, probeOut, "second commit", "the nested container must see full BaseSHA..HEAD history through /workspace")
	assert.Contains(t, probeOut, "base.txt", "the nested container must see the /workspace mount")
	assert.Contains(t, probeOut, nestingE2EWorkMarker+":latest", "the Work image store must hold the probe tag")

	// Every container and named volume created by the run is gone, including the work image store.
	assert.Equal(t, psBefore, podmanContainerNames(t), "the run must not leak containers")
	assert.Equal(t, volumesBefore, podmanVolumeNames(t), "the run must not leak the work image-store volume")
}

// podmanContainerNames lists every container the runtime knows about.
func podmanContainerNames(t *testing.T) []string {
	t.Helper()
	out, err := exec.Command("podman", "ps", "-a", "--format", "{{.Names}}").CombinedOutput()
	require.NoError(t, err, "podman ps: %s", string(out))
	return splitNonEmptyLines(string(out))
}

// podmanVolumeNames lists every named volume the runtime knows about.
func podmanVolumeNames(t *testing.T) []string {
	t.Helper()
	out, err := exec.Command("podman", "volume", "ls", "--format", "{{.Name}}").CombinedOutput()
	require.NoError(t, err, "podman volume ls: %s", string(out))
	return splitNonEmptyLines(string(out))
}

func splitNonEmptyLines(s string) []string {
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	sort.Strings(out)
	return out
}
