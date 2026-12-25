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

	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/provider"
	"github.com/lonegunmanb/sofa/internal/session"
	corespec "github.com/lonegunmanb/sofa/internal/spec"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/redact"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestSofaWorkerExecutorRehydratesInlineProviderCredentialsFromVerifiedPlan(t *testing.T) {
	ctx := context.Background()
	const (
		runID       = "run-inline-provider"
		rawAPIKey   = "sk-inline-provider-key-0123456789"
		rawBearer   = "inline-provider-bearer-0123456789"
		rawHeader   = "inline-provider-header-0123456789"
		inactiveKey = "sk-inactive-provider-key-0123456789"
		headerTrace = "trace-123"
	)

	req := newSofaExecWorkerRequest(t, runID, "worker.inline")
	providerCfg := provider.Config{
		Type:     provider.TypeOpenAI,
		Endpoint: "https://api.openai.com/v1",
		APIKey:   sofaExecStringPtr(rawAPIKey),
		Headers: cty.MapVal(map[string]cty.Value{
			"X-API-Key": cty.StringVal(rawHeader),
			"X-Trace":   cty.StringVal(headerTrace),
		}),
	}
	bearerCfg := provider.Config{
		Type:        provider.TypeAnthropic,
		Endpoint:    "https://api.anthropic.com",
		BearerToken: sofaExecStringPtr(rawBearer),
	}
	inactiveCfg := provider.Config{
		Type:     provider.TypeOpenAI,
		Endpoint: "https://api.openai.com/v1",
		APIKey:   sofaExecStringPtr(inactiveKey),
	}
	req.ModelProviders = map[string]provider.Config{
		"model_provider.openai":    providerCfg,
		"model_provider.anthropic": bearerCfg,
		"model_provider.unused":    inactiveCfg,
	}
	req.Worker.QC = &workerspec.QCConfig{
		Criteria:         cty.MapVal(map[string]cty.Value{"quality": cty.StringVal("must pass")}),
		Harness:          baseHarnessRef("antigravity"),
		ModelProvider:    baseProviderRef("anthropic"),
		ModelProviderSet: true,
		Model:            "claude-sonnet-4",
		MaxQCRounds:      1,
	}

	task := newSofaExecWorkerTask(t, req, "task-inline-provider", 1, 1, "lease-inline-provider")
	sofaExecAssertNoSecrets(t, string(task.Spec.Payload), rawAPIKey, rawBearer, rawHeader, inactiveKey)
	rawTask, err := json.Marshal(task)
	require.NoError(t, err)
	sofaExecAssertNoSecrets(t, string(rawTask), rawAPIKey, rawBearer, rawHeader, inactiveKey)

	var capturedProvider *harnessruntime.ProviderConfig
	var capturedQCProvider *harnessruntime.ProviderConfig
	launcher := &scriptedSessionLauncher{openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
			return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
				capturedProvider = cfg.Provider
				baseSession := &scriptedSession{
					id:  "work-inline-provider",
					cfg: cfg,
					onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					},
				}
				return &sofaExecEventSession{
					scriptedSession: baseSession,
					events: []harnessruntime.Event{{
						Kind: harnessruntime.EventAssistantMessage,
						Text: "leaked " + rawAPIKey + " and " + rawHeader,
					}},
				}, nil
			}}
		},
		func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
			return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
				capturedQCProvider = cfg.Provider
				return &scriptedSession{id: "qc-inline-provider", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "pass", "summary": "ok"})
					return harnessruntime.TurnSummary{FinalContent: "pass"}, nil
				}}, nil
			}}
		},
	}}
	rig := newSofaExecRig(t, launcher)
	resolved := secrets.NewEmpty()
	rig.runtime.secrets = resolved

	key, digest := putInlineProviderPlanArchive(t, ctx, rig, rawAPIKey, rawBearer, rawHeader, inactiveKey)
	task.Spec.Inputs = []model.ArtifactRef{{Name: "plan", BlobKey: key, Digest: digest}}

	outcome, err := rig.executor.Execute(ctx, task, rig.runtime)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusSucceeded, outcome.Status)
	require.NotNil(t, capturedProvider)
	assert.Equal(t, rawAPIKey, capturedProvider.APIKey)
	assert.Empty(t, capturedProvider.BearerToken)
	assert.Equal(t, rawHeader, capturedProvider.Headers["X-API-Key"])
	assert.Equal(t, headerTrace, capturedProvider.Headers["X-Trace"])
	assert.NotContains(t, capturedProvider.APIKey, inactiveKey)
	require.NotNil(t, capturedQCProvider)
	assert.Equal(t, rawBearer, capturedQCProvider.BearerToken)
	assert.Empty(t, capturedQCProvider.APIKey)

	assert.NotContains(t, resolved.Scrub("value="+rawAPIKey), rawAPIKey,
		"rehydrated inline credentials must be registered in the task redactor")
	assert.NotContains(t, resolved.Scrub("value="+rawBearer), rawBearer)
	assert.NotContains(t, resolved.Scrub("value="+rawHeader), rawHeader)
	assert.Nil(t, resolved.ValuesForScope(nibworker.SecretScopeHarnessEnv),
		"rehydrated inline credentials must never become a scoped secret value")

	events := rig.events.snapshot()
	require.NotEmpty(t, events)
	for _, event := range events {
		sofaExecAssertNoSecrets(t, string(event.Payload), rawAPIKey, rawBearer, rawHeader)
	}
	harnessEvents := sofaExecEventPayloads(t, events, "harness.assistant_message")
	require.NotEmpty(t, harnessEvents)
	assert.Contains(t, fmt.Sprint(harnessEvents[0]["text"]), redact.Placeholder)
}

func putInlineProviderPlanArchive(t *testing.T, ctx context.Context, rig *sofaExecRig, apiKey, bearer, header, inactiveKey string) (string, string) {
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
				Config: inlineProviderPlanConfig("openai", "https://api.openai.com/v1", apiKey, "", cty.MapVal(map[string]cty.Value{
					"X-API-Key": cty.StringVal(header),
					"X-Trace":   cty.StringVal("trace-123"),
				})),
			},
			{
				Address:          "model_provider.anthropic",
				CanonicalAddress: "model_provider.anthropic",
				Kind:             "model_provider",
				Config:           inlineProviderPlanConfig("anthropic", "https://api.anthropic.com", "", bearer, cty.NilVal),
			},
			{
				Address:          "model_provider.unused",
				CanonicalAddress: "model_provider.unused",
				Kind:             "model_provider",
				Config:           inlineProviderPlanConfig("openai", "https://api.openai.com/v1", inactiveKey, "", cty.NilVal),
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
	key := "runs/run-inline-provider/plans/plan.sofaplan"
	_, err = rig.artifacts.Put(ctx, key, bytes.NewReader(archiveBytes), digest)
	require.NoError(t, err)
	return key, digest
}

func inlineProviderPlanConfig(providerType, endpoint, apiKey, bearer string, headers cty.Value) cty.Value {
	if headers == cty.NilVal {
		headers = cty.NullVal(cty.Map(cty.String))
	}
	optionalString := func(value string) cty.Value {
		if value == "" {
			return cty.NullVal(cty.String)
		}
		return corespec.MarkSensitive(cty.StringVal(value))
	}
	return cty.ObjectVal(map[string]cty.Value{
		"type":             cty.StringVal(providerType),
		"endpoint":         cty.StringVal(endpoint),
		"headers":          headers,
		"api_key":          optionalString(apiKey),
		"api_key_ref":      cty.NullVal(cty.String),
		"bearer_token":     optionalString(bearer),
		"bearer_token_ref": cty.NullVal(cty.String),
	})
}
