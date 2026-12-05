//go:build integration

package runner_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/internal/artifact"
	"github.com/lonegunmanb/sofa/internal/blob"
	"github.com/lonegunmanb/sofa/internal/git"
	harnessruntime "github.com/lonegunmanb/sofa/internal/harness/runtime"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// forceStageForbiddenState writes a force-staged `.sofa/artifacts/forced.txt` into the host
// workspace and an ordinary allowed change next to it.
func forceStageForbiddenState(t *testing.T, workspaceDir string) {
	t.Helper()
	forbiddenDir := filepath.Join(workspaceDir, ".sofa", "artifacts")
	require.NoError(t, os.MkdirAll(forbiddenDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(forbiddenDir, "forced.txt"), []byte("must never be committed\n"), 0o644))
	allowedDir := filepath.Join(workspaceDir, "allowed")
	require.NoError(t, os.MkdirAll(allowedDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(allowedDir, "feature.txt"), []byte("feature-v1\n"), 0o644))
	cmd := exec.Command("git", "-C", workspaceDir, "add", "-f", ".sofa/artifacts/forced.txt")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
}

// TestWorkerRunnerHostAutomaticCheckpointsNeverCommitSofaIntegration asserts that every automatic
// checkpoint path (pause and escalation) reverts host-forbidden `.sofa/**` state before persisting,
// for both the nil and the unrestricted (`**`) writable_paths allowlists, while ordinary allowed
// changes still reach the checkpoint tree.
func TestWorkerRunnerHostAutomaticCheckpointsNeverCommitSofaIntegration(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required for the host checkpoint integration test")
	}

	cases := []struct {
		name          string
		writablePaths []string
		escalate      bool
	}{
		{name: "pause with nil writable_paths", writablePaths: nil},
		{name: "pause with unrestricted writable_paths", writablePaths: []string{"**"}},
		{name: "escalation with nil writable_paths", writablePaths: nil, escalate: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			bareDir, _, _ := initBareRepoForRunner(t)
			sharedRoot := t.TempDir()
			runID := "run-sofa-gate"
			nodeAddr := "worker.host"

			blobStore, err := blob.NewLocalStore(filepath.Join(sharedRoot, "blobs"))
			require.NoError(t, err)
			artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})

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

			launcher := &scriptedSessionLauncher{
				openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
					func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
						return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
							return &scriptedSession{id: "w-sofa-gate", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
								forceStageForbiddenState(t, cfg.WorkingDirectory)
								if tc.escalate {
									invokeToolMustOK(t, cfg, session.ToolSofaEscalate, map[string]any{"fallback": "up", "summary": "need spec"})
								} else {
									invokeToolMustOK(t, cfg, session.ToolSofaRequestDecision, map[string]any{
										"question": "Use SQLite or Postgres?",
										"context":  "Both engines satisfy the workload; the choice decides the local test harness.",
										"options":  []string{"sqlite", "postgres"},
									})
								}
								return harnessruntime.TurnSummary{FinalContent: "paused"}, nil
							}}, nil
						}}
					},
				},
			}

			r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
				ControlPlane:    cp,
				GitAdapter:      gitAdapter,
				BlobStore:       blobStore,
				ArtifactSvc:     artSvc,
				SandboxEngine:   sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{GitAdapter: gitAdapter}),
				SessionLauncher: launcher,
			})
			require.NoError(t, err)

			workerCfg := workerspec.Config{
				Sandbox:      baseSandboxRef("host"),
				Harness:      baseHarnessRef("copilot"),
				Model:        "work-model",
				SystemPrompt: cty.StringVal("work"),
				Prompt:       cty.StringVal("Implement feature"),
			}
			workerCfg.WritablePaths = tc.writablePaths
			if tc.escalate {
				workerCfg.Fallbacks = []workerspec.FallbackConfig{{Name: "up", On: []string{"agent_escalated"}, Target: "worker.spec"}}
			}

			outcome, err := r.Run(ctx, runner.NodeExecutionRequest{
				RunID:       runID,
				NodeAddr:    nodeAddr,
				Epoch:       1,
				RepoURL:     bareDir,
				BasedSource: "main",
				TempRoot:    filepath.Join(sharedRoot, "runner-tmp"),
				Sandboxes: map[string]sandboxspec.SandboxConfig{
					"sandbox.host": {Runtime: sandboxspec.HostRuntime, Network: "host"},
				},
				Harnesses: map[string]harnessspec.HarnessConfig{
					"harness.copilot": {Name: "copilot"},
				},
				Worker: workerCfg,
			})
			require.NoError(t, err)
			if tc.escalate {
				require.Equal(t, runner.StatusFallbackTriggered, outcome.Status, outcome.FailureReason)
			} else {
				require.Equal(t, runner.StatusWaitingHuman, outcome.Status, outcome.FailureReason)
			}

			branch := git.CheckpointBranchName(runID, nodeAddr, 1)
			tree := runGitCLI(t, sharedRoot, "--git-dir="+bareDir, "ls-tree", "-r", "--name-only", "refs/heads/"+branch)
			require.NotEmpty(t, tree, "the automatic checkpoint must publish a tree")
			assert.NotContains(t, tree, ".sofa/", "forbidden .sofa state must never be committed")
			assert.NotContains(t, tree, "forced.txt", "force-staged forbidden state must be reverted")
			assert.Contains(t, tree, "allowed/feature.txt", "ordinary allowed changes must survive the gate")
		})
	}
}
