package runner_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"

	"github.com/lonegunmanb/sofa/internal/blob"
	harnessruntime "github.com/lonegunmanb/sofa/internal/harness/runtime"
	"github.com/lonegunmanb/sofa/internal/provider"
	"github.com/lonegunmanb/sofa/internal/session"
	runner "github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
)

// parityProviders extends the shared catalog with a second provider so an explicit QC
// model_provider override can be distinguished from worker-provider inheritance.
func parityProviders() map[string]provider.Config {
	catalog := testProviders()
	key := "sk-gemini"
	catalog["model_provider.gemini"] = provider.Config{
		Type:     provider.TypeOpenAI,
		Endpoint: "https://gemini.example.invalid/v1",
		APIKey:   &key,
	}
	return catalog
}

// runQCParityRun executes one Work turn followed by one QC pass round and returns the QC
// session config plus the QC session launch request observed by the runner.
func runQCParityRun(t *testing.T, cfg workerspec.Config) (harnessruntime.SessionConfig, runner.SessionLaunchRequest) {
	t.Helper()
	ctx := context.Background()
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)

	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{shaCkpt1}

	var (
		qcCfg harnessruntime.SessionConfig
		qcReq runner.SessionLaunchRequest
	)
	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "parity-work", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					}}, nil
				}}
			},
			func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
				qcReq = req
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					qcCfg = cfg
					return &scriptedSession{id: "parity-qc", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "pass", "summary": "ok"})
						return harnessruntime.TurnSummary{FinalContent: "ok"}, nil
					}}, nil
				}}
			},
		},
	}

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      fakeGit,
		BlobStore:       blobStore,
		SandboxEngine:   &mockSandboxEngine{},
		SessionLauncher: launcher,
	})
	require.NoError(t, err)

	out, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:          "run-qc-parity",
		NodeAddr:       "worker.parity",
		Epoch:          1,
		RepoURL:        "https://github.com/acme/repo.git",
		BasedSource:    "main",
		Sandboxes:      testSandboxes(),
		Harnesses:      testHarnesses(),
		ModelProviders: parityProviders(),
		TempRoot:       t.TempDir(),
		Worker:         cfg,
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, out.Status, out.FailureReason)
	return qcCfg, qcReq
}

func TestEffectiveQCSettings_ParityWithRunnerResolvedQCSession(t *testing.T) {
	baseWorker := func() workerspec.Config {
		return workerspec.Config{
			Sandbox:         baseSandboxRef("work"),
			Harness:         baseHarnessRef("copilot"),
			ModelProvider:   baseProviderRef("openai"),
			Model:           "gpt-5",
			Profile:         "work-profile",
			ReasoningEffort: "high",
			SystemPrompt:    cty.StringVal("sys"),
			Prompt:          cty.StringVal("implement"),
			QC: &workerspec.QCConfig{
				Criteria:    cty.MapVal(map[string]cty.Value{"quality": cty.StringVal("must pass")}),
				MaxQCRounds: 1,
			},
		}
	}

	cases := []struct {
		name   string
		mutate func(*workerspec.QCConfig)
	}{
		{
			name:   "blank qc settings inherit the worker",
			mutate: func(qc *workerspec.QCConfig) {},
		},
		{
			name: "explicit qc settings win",
			mutate: func(qc *workerspec.QCConfig) {
				qc.Model = "gemini-2.5-pro"
				qc.Profile = "qc-profile"
				qc.ReasoningEffort = "low"
				qc.ModelProviderSet = true
				qc.ModelProvider = baseProviderRef("gemini")
				qc.Harness = baseHarnessRef("antigravity")
			},
		},
		{
			name: "explicit null qc provider clears inheritance",
			mutate: func(qc *workerspec.QCConfig) {
				qc.ModelProviderSet = true
				qc.ModelProvider = cty.NullVal(cty.EmptyObject)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			worker := baseWorker()
			tc.mutate(worker.QC)

			effective := workerspec.EffectiveQCSettings(worker)
			qcCfg, qcReq := runQCParityRun(t, worker)

			assert.Equal(t, effective.Model, qcCfg.Model)
			assert.Equal(t, effective.Profile, qcCfg.Profile)
			assert.Equal(t, effective.ReasoningEffort, qcCfg.ReasoningEffort)

			if effective.ModelProvider == "" {
				assert.Nil(t, qcCfg.Provider, "summary reports no provider, so the runner must not materialize one")
			} else {
				require.NotNil(t, qcCfg.Provider, "summary reports provider %q, so the runner must materialize it", effective.ModelProvider)
				assert.Equal(t, parityProviders()[effective.ModelProvider].Endpoint, qcCfg.Provider.BaseURL)
			}

			assert.Equal(t, "sandbox.work", effective.Sandbox, "qc always inherits the owning worker sandbox")
			wantSandbox := testSandboxes()[effective.Sandbox]
			assert.Equal(t, wantSandbox.Image, qcReq.Sandbox.Image)
			wantHarness := testHarnesses()[effective.Harness]
			assert.Equal(t, wantHarness.Name, qcReq.Harness.Name)

			if qcCfg.Provider != nil {
				assert.Equal(t, effective.Model, qcCfg.Provider.WireModel)
			}
		})
	}
}
