package runner_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/provider"
	"github.com/lonegunmanb/sofa/internal/session"
	corespec "github.com/lonegunmanb/sofa/internal/spec"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestQC102InactiveCatalogRefWithoutProxyAllowsInlineWork(t *testing.T) {
	ctx := context.Background()
	const (
		workKey      = "sk-qc102-inline-work-0123456789"
		inactivePlan = "sk-qc102-inactive-plan-0123456789"
	)
	unusedRef := "QC102_UNUSED_PROVIDER_KEY"
	req := newSofaExecWorkerRequest(t, "run-qc102-inactive-ref", "worker.inline")
	req.ModelProviders = map[string]provider.Config{
		"model_provider.openai": {
			Type:     provider.TypeOpenAI,
			Endpoint: "https://api.openai.com/v1",
		},
		"model_provider.unused": {
			Type:      provider.TypeOpenAI,
			Endpoint:  "https://api.openai.com/v1",
			APIKeyRef: &unusedRef,
		},
	}
	req.Worker.ModelProvider = baseProviderRef("openai")
	req.Worker.QC = nil

	var captured harnessruntime.SessionConfig
	launcher := &scriptedSessionLauncher{openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
			return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
				captured = cfg
				return &scriptedSession{
					id:  "work-qc102-inactive-ref",
					cfg: cfg,
					onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					},
				}, nil
			}}
		},
	}}
	rig := newSofaExecRig(t, launcher)
	rig.runtime.secrets = secrets.NewEmpty()
	key, digest := putInlineProviderPlanArchive(t, ctx, rig, workKey, "", "", inactivePlan)
	task := newSofaExecWorkerTask(t, req, "task-qc102-inactive-ref", 1, 1, "lease-qc102-inactive-ref")
	task.Spec.Inputs = []model.ArtifactRef{{Name: "plan", BlobKey: key, Digest: digest}}
	sofaExecAssertNoSecrets(t, string(task.Spec.Payload), workKey, inactivePlan)

	outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
	require.NoError(t, err, "inactive catalog references must not require a proxy")
	assert.Equal(t, model.TaskStatusSucceeded, outcome.Status)
	require.NotNil(t, captured.Provider)
	assert.Equal(t, workKey, captured.Provider.APIKey)
	assert.Equal(t, "https://api.openai.com/v1", captured.Provider.BaseURL)
	assert.Nil(t, captured.LLMProxy)
}

func TestQC102MixedInlineWorkAndReferencedQCPreservesWorkInlineAuth(t *testing.T) {
	ctx := context.Background()
	const (
		workKey      = "sk-qc102-mixed-work-0123456789"
		virtualToken = "qc102-virtual-token-0123456789abcdef0123"
	)
	qcRef := "QC102_QC_PROVIDER_KEY"
	req := newSofaExecWorkerRequest(t, "run-qc102-mixed-auth", "worker.mixed")
	req.ModelProviders = map[string]provider.Config{
		"model_provider.openai": {
			Type:     provider.TypeOpenAI,
			Endpoint: "https://api.openai.com/v1",
		},
		"model_provider.anthropic": {
			Type:      provider.TypeAnthropic,
			Endpoint:  "https://api.anthropic.com",
			APIKeyRef: &qcRef,
		},
	}
	req.Worker.ModelProvider = baseProviderRef("openai")
	req.Worker.QC = &workerspec.QCConfig{
		Criteria:         cty.MapVal(map[string]cty.Value{"quality": cty.StringVal("must pass")}),
		Harness:          baseHarnessRef("antigravity"),
		ModelProvider:    baseProviderRef("anthropic"),
		ModelProviderSet: true,
		Model:            "claude-sonnet-4",
		MaxQCRounds:      1,
	}

	adapt := func(cfg harnessruntime.SessionConfig) (harnessruntime.SessionConfig, error) {
		if cfg.LLMProxy == nil {
			return cfg, nil
		}
		return harnessruntime.ApplyLLMProxyToSession(cfg, *cfg.LLMProxy)
	}
	var capturedWork, capturedQC harnessruntime.SessionConfig
	launcher := &scriptedSessionLauncher{openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
			return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
				adapted, err := adapt(cfg)
				if err != nil {
					return nil, err
				}
				capturedWork = adapted
				return &scriptedSession{
					id:  "work-qc102-mixed-auth",
					cfg: adapted,
					onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					},
				}, nil
			}}
		},
		func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
			return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
				adapted, err := adapt(cfg)
				if err != nil {
					return nil, err
				}
				capturedQC = adapted
				return &scriptedSession{
					id:  "qc-qc102-mixed-auth",
					cfg: adapted,
					onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{
							"decision": "pass",
							"summary":  "ok",
						})
						return harnessruntime.TurnSummary{FinalContent: "pass"}, nil
					},
				}, nil
			}}
		},
	}}
	rig := newSofaExecRig(t, launcher)
	rig.runtime.secrets = secrets.NewEmpty()
	rig.runtime.proxy = &sofaExecLLMProxy{
		socketPath:          filepath.Join(t.TempDir(), "llm-proxy.sock"),
		containerSocketPath: "/.nib/llm-proxy.sock",
		virtualToken:        virtualToken,
		upstreamHost:        "api.anthropic.com",
	}
	key, digest := putMixedAuthProviderPlanArchive(t, ctx, rig, workKey, qcRef)
	task := newSofaExecWorkerTask(t, req, "task-qc102-mixed-auth", 1, 1, "lease-qc102-mixed-auth")
	task.Spec.Inputs = []model.ArtifactRef{{Name: "plan", BlobKey: key, Digest: digest}}
	sofaExecAssertNoSecrets(t, string(task.Spec.Payload), workKey)
	rawTask, err := json.Marshal(task)
	require.NoError(t, err)
	sofaExecAssertNoSecrets(t, string(rawTask), workKey)

	outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusSucceeded, outcome.Status)

	require.NotNil(t, capturedWork.Provider)
	assert.Equal(t, workKey, capturedWork.Provider.APIKey, "inline work auth must survive session open")
	assert.Equal(t, "https://api.openai.com/v1", capturedWork.Provider.BaseURL)
	assert.Nil(t, capturedWork.LLMProxy, "inline work auth must not be rewritten by the LLM proxy")

	require.NotNil(t, capturedQC.Provider)
	assert.Equal(t, virtualToken, capturedQC.Provider.APIKey)
	assert.Equal(t, "http://api.anthropic.com", capturedQC.Provider.BaseURL)
	require.NotNil(t, capturedQC.LLMProxy)
}

func TestQC102HarnessEventsScrubShortAuthorizedAndStructuredToolFailures(t *testing.T) {
	ctx := context.Background()
	const (
		shortSecret      = "q9z"
		ordinarySecret   = "ordinary-harness-env-0123456789"
		redactOnlySecret = "redact-only-harness-control-0123456789"
	)
	req := newSofaExecWorkerRequest(t, "run-qc102-events", "worker.events")
	req.ModelProviders = map[string]provider.Config{
		"model_provider.openai": {
			Type:     provider.TypeOpenAI,
			Endpoint: "https://api.openai.com/v1",
		},
	}
	req.Harnesses["harness.copilot"] = harnessspec.HarnessConfig{
		Name: "copilot",
		EnvRefs: map[string]string{
			"SHORT":    "SOFA_SHORT_ENV",
			"ORDINARY": "SOFA_ORDINARY_ENV",
		},
	}
	resolved, err := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			switch key {
			case "SOFA_SHORT_ENV":
				return shortSecret, true
			case "SOFA_ORDINARY_ENV":
				return ordinarySecret, true
			case "SOFA_REDACT_ONLY":
				return redactOnlySecret, true
			default:
				return "", false
			}
		},
	}).Resolve(ctx,
		model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-qc102-events"},
		[]model.SecretRef{
			{Name: "SOFA_SHORT_ENV", Source: "SOFA_SHORT_ENV", Scope: model.SecretScopeHarnessEnv},
			{Name: "SOFA_ORDINARY_ENV", Source: "SOFA_ORDINARY_ENV", Scope: model.SecretScopeHarnessEnv},
			{Name: "audit", Source: "SOFA_REDACT_ONLY", Scope: model.SecretScopeRedactOnly},
		},
	)
	require.NoError(t, err)

	var captured harnessruntime.SessionConfig
	launcher := &scriptedSessionLauncher{openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
			return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
				captured = cfg
				baseSession := &scriptedSession{
					id:  "work-qc102-events",
					cfg: cfg,
					onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					},
				}
				return &sofaExecEventSession{
					scriptedSession: baseSession,
					events: []harnessruntime.Event{
						{
							Kind: harnessruntime.EventAssistantMessage,
							Text: "assistant output " + shortSecret + " / " + ordinarySecret + " / " + redactOnlySecret,
						},
						{
							Kind:          harnessruntime.EventToolExecutionComplete,
							ToolName:      "read_file",
							ErrorMessage:  "tool failed " + shortSecret + " / " + ordinarySecret,
							ArgumentsJSON: []byte(`{"path":"/tmp/` + shortSecret + `","limit":7,"safe":false}`),
							ResultJSON:    []byte(`{"error":"failed ` + shortSecret + `","count":3,"nested":{"token":"` + shortSecret + `"}}`),
						},
					},
				}, nil
			}}
		},
	}}
	rig := newSofaExecRig(t, launcher)
	rig.runtime.secrets = resolved
	task := newSofaExecWorkerTask(t, req, "task-qc102-events", 1, 1, "lease-qc102-events")
	sofaExecAssertNoSecrets(t, string(task.Spec.Payload), shortSecret, ordinarySecret, redactOnlySecret)
	rawTask, err := json.Marshal(task)
	require.NoError(t, err)
	sofaExecAssertNoSecrets(t, string(rawTask), shortSecret, ordinarySecret, redactOnlySecret)

	outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusSucceeded, outcome.Status)
	assert.Equal(t, shortSecret, captured.HarnessEnv["SHORT"])
	assert.Equal(t, ordinarySecret, captured.HarnessEnv["ORDINARY"])
	sofaExecAssertNoSecrets(t, fmt.Sprint(captured.HarnessEnv), redactOnlySecret)

	events := rig.events.snapshot()
	require.NotEmpty(t, events)
	for _, event := range events {
		sofaExecAssertNoSecrets(t, string(event.Payload), shortSecret, ordinarySecret, redactOnlySecret)
	}
	assistantEvents := sofaExecEventPayloads(t, events, "harness.assistant_message")
	require.NotEmpty(t, assistantEvents)
	text := fmt.Sprint(assistantEvents[0]["text"])
	assert.Contains(t, text, redact.Placeholder)
	sofaExecAssertNoSecrets(t, text, shortSecret, ordinarySecret, redactOnlySecret)

	toolEvents := sofaExecEventPayloads(t, events, "harness.tool_execution_complete")
	require.NotEmpty(t, toolEvents)
	toolError := fmt.Sprint(toolEvents[0]["error"])
	assert.Contains(t, toolError, redact.Placeholder)
	sofaExecAssertNoSecrets(t, toolError, shortSecret, ordinarySecret)

	arguments, ok := toolEvents[0]["arguments"].(map[string]any)
	require.True(t, ok, "arguments must remain a JSON object")
	assert.Equal(t, float64(7), arguments["limit"])
	assert.Equal(t, false, arguments["safe"])
	sofaExecAssertNoSecrets(t, fmt.Sprint(arguments["path"]), shortSecret)

	result, ok := toolEvents[0]["result"].(map[string]any)
	require.True(t, ok, "result must remain a JSON object")
	assert.Equal(t, float64(3), result["count"])
	sofaExecAssertNoSecrets(t, fmt.Sprint(result["error"]), shortSecret, ordinarySecret)
	nested, ok := result["nested"].(map[string]any)
	require.True(t, ok)
	sofaExecAssertNoSecrets(t, fmt.Sprint(nested["token"]), shortSecret)
}

func putMixedAuthProviderPlanArchive(t *testing.T, ctx context.Context, rig *sofaExecRig, workKey, qcRef string) (string, string) {
	t.Helper()
	configDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "main.sofa.hcl"), []byte("# bundle\n"), 0o644))
	planned, err := plan.New(plan.Args{
		Directory:  configDir,
		BundlePath: "config",
		Nodes: []plan.NodeSpec{
			{
				Address:          "model_provider.openai",
				CanonicalAddress: "model_provider.openai",
				Kind:             "model_provider",
				Config:           mixedAuthPlanProviderConfig("openai", "https://api.openai.com/v1", workKey, ""),
			},
			{
				Address:          "model_provider.anthropic",
				CanonicalAddress: "model_provider.anthropic",
				Kind:             "model_provider",
				Config:           mixedAuthPlanProviderConfig("anthropic", "https://api.anthropic.com", "", qcRef),
			},
		},
	})
	require.NoError(t, err)
	archivePath := filepath.Join(t.TempDir(), "plan.sofaplan")
	require.NoError(t, plan.SaveArchive(archivePath, planned, plan.ArchiveSource{
		ConfigDir:     configDir,
		RootSourceDir: configDir,
	}))
	archiveBytes, err := os.ReadFile(archivePath)
	require.NoError(t, err)
	digestBytes := sha256.Sum256(archiveBytes)
	digest := hex.EncodeToString(digestBytes[:])
	key := "runs/run-qc102-mixed-auth/plans/plan.sofaplan"
	_, err = rig.artifacts.Put(ctx, key, bytes.NewReader(archiveBytes), digest)
	require.NoError(t, err)
	return key, digest
}

func mixedAuthPlanProviderConfig(providerType, endpoint, apiKey, apiKeyRef string) cty.Value {
	optionalString := func(value string, sensitive bool) cty.Value {
		if value == "" {
			return cty.NullVal(cty.String)
		}
		if sensitive {
			return corespec.MarkSensitive(cty.StringVal(value))
		}
		return cty.StringVal(value)
	}
	return cty.ObjectVal(map[string]cty.Value{
		"type":             cty.StringVal(providerType),
		"endpoint":         cty.StringVal(endpoint),
		"headers":          cty.NullVal(cty.Map(cty.String)),
		"api_key":          optionalString(apiKey, true),
		"api_key_ref":      optionalString(apiKeyRef, false),
		"bearer_token":     cty.NullVal(cty.String),
		"bearer_token_ref": cty.NullVal(cty.String),
	})
}
