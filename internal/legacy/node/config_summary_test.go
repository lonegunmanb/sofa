package node_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/golden"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/provider"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func configSummaryDispatchReq(t *testing.T) *node.StartOrResumeReq {
	t.Helper()
	req := baseStartReq("run-config", "worker.a")
	req.RequiredArch = "linux/amd64"
	req.SystemPrompt = "system prompt text"
	req.Prompt = "prompt-secret"
	// cty marks cannot cross the opaque worker-plan seam, so the dispatch-time flag carries them.
	req.PromptSensitive = true
	req.Worker = workerPlan(t, workerspec.Config{
		Model:               "gpt-5",
		Profile:             "work-profile",
		ReasoningEffort:     "high",
		Sandbox:             refVal("sandbox", "work"),
		Harness:             refVal("harness", "copilot"),
		ModelProvider:       refVal("model_provider", "openai"),
		UpstreamRef:         "main",
		UpstreamExpr:        "refs/heads/main",
		UpstreamSHA:         "abc123",
		Permission:          "workspace-write",
		WritablePaths:       []string{"src", "docs"},
		TimeoutRaw:          "45m",
		CheckpointRounds:    0,
		CheckpointToolCalls: 25,
		CheckpointInterval:  5 * time.Minute,
		MaxProtocolAttempts: 3,
		SystemPrompt:        cty.StringVal("system prompt text"),
		Prompt:              cty.StringVal("prompt-secret").Mark(golden.SensitiveMark),
		ToolIDs:             []string{"tool.read"},
		MCPToolIDs:          []string{"mcp.search"},
		MCPResourceIDs:      []string{"res.docs"},
		TerminateToolID:     "tool.done",
		AllowedTools:        []string{"tool.read", "tool.write"},
		DisallowedTools:     []string{"tool.rm"},
		ToolCallQuota:       map[string]int{"tool.read": 10},
		SkillDirectories:    []string{".skills"},
		Skills:              []string{"review"},
		DisabledSkills:      []string{"legacy"},
		Retry: provider.RetryOverride{
			LifecycleRetries:  intPtr(2),
			ModelCallRetries:  intPtr(4),
			Interval:          durationPtr(30 * time.Second),
			MaxInterval:       durationPtr(5 * time.Minute),
			ErrorMessageRegex: []string{"rate limit"},
		},
		Artifacts: map[string]workerspec.Artifact{
			"summary": {Name: "summary", Type: "file", Path: "out/summary.md"},
			"patch":   {Name: "patch", Type: "diff", Path: "out/patch.diff"},
		},
		Imports: map[string]workerspec.ImportArtifact{
			"input": {Name: "input", Desc: "upstream patch", Path: "in.patch"},
		},
		QC: &workerspec.QCConfig{
			Model:                  "qc-model",
			Permission:             "read-only",
			MaxQCRounds:            3,
			MaxQCNegotiationRounds: 2,
			MaxGatekeeperReworks:   1,
			Criteria: cty.MapVal(map[string]cty.Value{
				"correctness": cty.StringVal("tests pass"),
				"secret":      cty.StringVal("criteria-secret").Mark(golden.SensitiveMark),
			}),
			Gatekeepers: []workerspec.GatekeeperConfig{{
				Name:             "lint",
				Command:          []string{"go", "vet", "./..."},
				WorkingDir:       "src",
				Timeout:          "5m",
				ExpectExitCode:   0,
				RequireCleanTree: true,
			}},
			ToolIDs: []string{"tool.qc"},
			Retry:   provider.RetryOverride{LifecycleRetries: intPtr(1)},
		},
		Fallbacks: []workerspec.FallbackConfig{{
			Name:       "retry",
			On:         []string{"qc_failed"},
			Target:     "worker.b",
			MaxReworks: 2,
			Artifacts:  []string{"summary"},
		}},
	})
	req.Sandboxes = map[string]sandboxspec.SandboxConfig{
		"sandbox.work": {
			Runtime: "podman",
			Image:   "ubuntu:24.04",
			Network: "none",
			Mounts: []sandboxspec.MountSpec{
				{Source: "/host/cache", Target: "/cache", ReadOnly: true},
			},
			Resources: &sandboxspec.ResourcesSpec{CPUs: "2", Memory: "4g"},
			ContainerNesting: &sandboxspec.ContainerNestingSpec{
				Runtime:    "podman",
				Image:      "nested:1",
				Privileged: true,
			},
		},
	}
	req.Harnesses = map[string]harnessspec.HarnessConfig{
		"harness.copilot": {
			Name:      "copilot",
			Source:    "github.com/example/copilot",
			Version:   "v1.2.0",
			Signature: harnessspec.SignatureModeAuto,
			EnvRefs:   map[string]string{"GITHUB_TOKEN": "secret.github"},
			Options: cty.ObjectVal(map[string]cty.Value{
				"region":     cty.StringVal("us-east-1"),
				"auth_token": cty.StringVal("harness-secret").Mark(golden.SensitiveMark),
			}),
		},
	}
	req.ModelProviders = map[string]provider.Config{
		"model_provider.openai": {
			Type:        provider.TypeOpenAI,
			Endpoint:    "https://api.example/v1",
			APIKeyRef:   strPtr("secret.openai"),
			APIKey:      strPtr("sk-inline-secret"),
			BearerToken: strPtr("bearer-inline-secret"),
			Headers: cty.ObjectVal(map[string]cty.Value{
				"Authorization": cty.StringVal("Bearer header-secret"),
				"X-Tenant":      cty.StringVal("acme"),
			}),
			Retry: provider.RetryOverride{LifecycleRetries: intPtr(5)},
		},
	}
	return req
}

func intPtr(v int) *int { return &v }

func durationPtr(v time.Duration) *time.Duration { return &v }

func strPtr(v string) *string { return &v }

func TestGetState_WorkerConfigSummaryFromDispatch(t *testing.T) {
	ctx := context.Background()
	req := configSummaryDispatchReq(t)
	rig := newTestRig(t, req.RunID, req.NodeAddr)

	if _, err := rig.actor.StartOrResume(ctx, req); err != nil {
		t.Fatalf("StartOrResume: %v", err)
	}
	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)

	summary := state.WorkerConfig
	require.NotNil(t, summary, "dispatched node must expose a worker config summary")
	assert.Equal(t, "dispatch", summary.Source)
	assert.Equal(t, "gpt-5", summary.Model)
	assert.Equal(t, "work-profile", summary.Profile)
	assert.Equal(t, "high", summary.ReasoningEffort)
	assert.Equal(t, "linux/amd64", summary.RequiredArch)
	assert.Equal(t, "main", summary.UpstreamRef)
	assert.Equal(t, "refs/heads/main", summary.UpstreamExpr)
	assert.Equal(t, "abc123", summary.BaseSHA)
	assert.Equal(t, "workspace-write", summary.Permission)
	assert.Equal(t, []string{"src", "docs"}, summary.WritablePaths)
	assert.Equal(t, "45m", summary.Timeout)
	assert.Equal(t, 25, summary.CheckpointToolCalls)
	assert.Equal(t, "5m0s", summary.CheckpointInterval)
	assert.Equal(t, 3, summary.MaxProtocolAttempts)

	require.NotNil(t, summary.Sandbox)
	assert.Equal(t, "sandbox.work", summary.Sandbox.Address)
	assert.Equal(t, "podman", summary.Sandbox.Runtime)
	assert.Equal(t, "ubuntu:24.04", summary.Sandbox.Image)
	assert.Equal(t, "none", summary.Sandbox.Network)
	require.NotNil(t, summary.Sandbox.Resources)
	assert.Equal(t, "2", summary.Sandbox.Resources.CPUs)
	assert.Equal(t, "4g", summary.Sandbox.Resources.Memory)
	require.Len(t, summary.Sandbox.Mounts, 1)
	assert.Equal(t, "/host/cache", summary.Sandbox.Mounts[0].Source)
	assert.True(t, summary.Sandbox.Mounts[0].ReadOnly)
	require.NotNil(t, summary.Sandbox.ContainerNesting)
	assert.Equal(t, "nested:1", summary.Sandbox.ContainerNesting.Image)
	assert.True(t, summary.Sandbox.ContainerNesting.Privileged)

	require.NotNil(t, summary.Harness)
	assert.Equal(t, "harness.copilot", summary.Harness.Address)
	assert.Equal(t, "copilot", summary.Harness.Name)
	assert.Equal(t, "v1.2.0", summary.Harness.Version)
	assert.Equal(t, map[string]string{"GITHUB_TOKEN": "secret.github"}, summary.Harness.EnvRefs)
	require.NotNil(t, summary.Harness.Options)
	assert.Equal(t, "us-east-1", summary.Harness.Options["region"])
	assert.Equal(t, "[REDACTED]", summary.Harness.Options["auth_token"])

	require.NotNil(t, summary.ModelProvider)
	providerSummary := summary.ModelProvider
	assert.Equal(t, "model_provider.openai", providerSummary.Address)
	assert.Equal(t, "openai", providerSummary.Type)
	assert.Equal(t, "https://api.example/v1", providerSummary.Endpoint)
	assert.Equal(t, "secret.openai", providerSummary.APIKeyRef)
	assert.True(t, providerSummary.HasInlineAPIKey)
	assert.True(t, providerSummary.HasInlineBearerToken)
	assert.Equal(t, []string{"Authorization", "X-Tenant"}, providerSummary.HeaderKeys)
	require.NotNil(t, providerSummary.Retry)
	assert.Equal(t, 5, *providerSummary.Retry.LifecycleRetries)

	require.NotNil(t, summary.Retry)
	assert.Equal(t, 2, *summary.Retry.LifecycleRetries)
	assert.Equal(t, 4, *summary.Retry.ModelCallRetries)
	assert.Equal(t, "30s", summary.Retry.Interval)
	assert.Equal(t, "5m0s", summary.Retry.MaxInterval)
	assert.Equal(t, []string{"rate limit"}, summary.Retry.ErrorMessageRegex)

	assert.Equal(t, []string{"tool.read"}, summary.ToolIDs)
	assert.Equal(t, []string{"mcp.search"}, summary.MCPToolIDs)
	assert.Equal(t, []string{"res.docs"}, summary.MCPResourceIDs)
	assert.Equal(t, "tool.done", summary.TerminateToolID)
	assert.Equal(t, []string{"tool.read", "tool.write"}, summary.AllowedTools)
	assert.Equal(t, []string{"tool.rm"}, summary.DisallowedTools)
	assert.Equal(t, map[string]int{"tool.read": 10}, summary.ToolCallQuota)
	assert.Equal(t, []string{".skills"}, summary.SkillDirectories)
	assert.Equal(t, []string{"review"}, summary.Skills)
	assert.Equal(t, []string{"legacy"}, summary.DisabledSkills)
	require.Len(t, summary.Artifacts, 2)
	assert.Equal(t, "patch", summary.Artifacts[0].Name, "artifacts are sorted by name")
	assert.Equal(t, "summary", summary.Artifacts[1].Name)
	require.Len(t, summary.Imports, 1)
	assert.Equal(t, "input", summary.Imports[0].Name)

	assert.Equal(t, "system prompt text", summary.SystemPrompt)
	assert.False(t, summary.SystemPromptMasked)
	assert.Equal(t, "[REDACTED]", summary.Prompt, "sensitive prompt is replaced, not truncated")
	assert.True(t, summary.PromptMasked)
	assert.False(t, summary.PromptDeferred)

	require.NotNil(t, summary.QC)
	assert.Equal(t, "qc-model", summary.QC.Model)
	assert.Equal(t, "read-only", summary.QC.Permission)
	assert.Equal(t, 3, summary.QC.MaxQCRounds)
	assert.Equal(t, 2, summary.QC.MaxQCNegotiationRounds)
	assert.Equal(t, 1, summary.QC.MaxGatekeeperReworks)
	assert.Equal(t, "tests pass", summary.QC.Criteria["correctness"])
	assert.Equal(t, "[REDACTED]", summary.QC.Criteria["secret"])
	require.Len(t, summary.QC.Gatekeepers, 1)
	assert.Equal(t, "lint", summary.QC.Gatekeepers[0].Name)
	assert.Equal(t, []string{"go", "vet", "./..."}, summary.QC.Gatekeepers[0].Command)
	assert.True(t, summary.QC.Gatekeepers[0].RequireCleanTree)
	require.Len(t, summary.Fallbacks, 1)
	assert.Equal(t, "retry", summary.Fallbacks[0].Name)
	assert.Equal(t, []string{"qc_failed"}, summary.Fallbacks[0].On)
	assert.Equal(t, "worker.b", summary.Fallbacks[0].Target)
	assert.Equal(t, 2, summary.Fallbacks[0].MaxReworks)

	raw, err := json.Marshal(state)
	require.NoError(t, err)
	payload := string(raw)
	for _, secret := range []string{
		"sk-inline-secret",
		"bearer-inline-secret",
		"header-secret",
		"harness-secret",
		"criteria-secret",
		"prompt-secret",
	} {
		assert.False(t, strings.Contains(payload, secret), "serialized state leaked %q: %s", secret, payload)
	}
}

func TestGetState_WorkerConfigNilBeforeDispatch(t *testing.T) {
	ctx := context.Background()
	rig := newTestRig(t, "run-config", "worker.pending")

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Nil(t, state.WorkerConfig)
}
