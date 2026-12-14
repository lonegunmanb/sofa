package config_test

import (
	"context"
	"path/filepath"
	"testing"

	configactor "github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/planner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func planContainerNestingRefsHCL(t *testing.T) *plan.Plan {
	t.Helper()
	rootDir := t.TempDir()
	writeHCL(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "repo" {
  url       = "https://github.com/example/repo.git"
  branch    = "main"
  token_ref = "HOST_GIT_TOKEN"
}

sandbox "proxy_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    env = {
      HTTP_PROXY = "http://proxy.internal:8080"
    }
    env_refs = {
      HTTPS_PROXY = "HOST_HTTPS_PROXY"
      NO_PROXY    = "HOST_NO_PROXY"
    }
  }
}

sandbox "unused_proxy" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"

  container_nesting {
    env_refs = {
      ALL_PROXY = "HOST_UNUSED_SANDBOX_PROXY"
    }
  }
}

harness "work_h" {
  env_refs = {
    WORK_KEY = "HOST_WORK_HARNESS_KEY"
  }
}

model_provider "work_mp" {
  type        = "openai"
  endpoint    = "https://api.openai.com/v1"
  api_key_ref = "HOST_WORK_OPENAI_KEY"
}

worker "w" {
  upstream       = source.repo
  sandbox        = sandbox.proxy_env
  harness        = harness.work_h
  model_provider = model_provider.work_mp
  model          = "gpt-5"
  system_prompt  = "sys"
}

merge "m" {
  upstream = source.repo
  sources  = worker.w
  sandbox  = sandbox.proxy_env
}
`)

	loaded, diags, err := config.LoadDirectoryContext(context.Background(), rootDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	cfg := planner.NewSofaConfig(planner.ConfigArgs{
		Context:    context.Background(),
		Directory:  rootDir,
		BundlePath: "config",
	})
	require.NoError(t, cfg.Init(loaded.Blocks))
	require.NoError(t, cfg.RunPlan())
	planned, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)
	return planned
}

func TestExtractNodeEnvRefsIncludesContainerNestingSandboxRefs(t *testing.T) {
	planned := planContainerNestingRefsHCL(t)

	allRefs := configactor.ExtractPlanEnvRefs(planned)
	assert.Equal(t, []string{
		"HOST_GIT_TOKEN",
		"HOST_HTTPS_PROXY",
		"HOST_NO_PROXY",
		"HOST_UNUSED_SANDBOX_PROXY",
		"HOST_WORK_HARNESS_KEY",
		"HOST_WORK_OPENAI_KEY",
	}, allRefs)
	for _, destinationKey := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY"} {
		assert.NotContains(t, allRefs, destinationKey,
			"container side env keys must never be requested from the host")
	}

	workerRefs, err := configactor.ExtractNodeEnvRefs(planned, "worker.w")
	require.NoError(t, err)
	assert.Equal(t, []string{
		"HOST_GIT_TOKEN",
		"HOST_HTTPS_PROXY",
		"HOST_NO_PROXY",
		"HOST_WORK_HARNESS_KEY",
		"HOST_WORK_OPENAI_KEY",
	}, workerRefs)

	mergeRefs, err := configactor.ExtractNodeEnvRefs(planned, "merge.m")
	require.NoError(t, err)
	assert.Equal(t, []string{
		"HOST_GIT_TOKEN",
		"HOST_HTTPS_PROXY",
		"HOST_NO_PROXY",
	}, mergeRefs)
}

func TestExtractNodeEnvRefsResolvesDynamicWorkerSandboxNestingRefs(t *testing.T) {
	nesting := cty.ObjectVal(map[string]cty.Value{
		"env_refs": cty.MapVal(map[string]cty.Value{
			"HTTPS_PROXY": cty.StringVal("HOST_HTTPS_PROXY"),
		}),
	})
	sandboxNode := plan.NodeSpec{
		Address:          "sandbox.proxy_env",
		CanonicalAddress: "sandbox.proxy_env",
		Kind:             "sandbox",
		Config: cty.ObjectVal(map[string]cty.Value{
			"runtime":           cty.StringVal("podman"),
			"image":             cty.StringVal("alpine:latest"),
			"container_nesting": nesting,
		}),
	}
	sandboxRef := cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal("sandbox.proxy_env"),
		"kind":    cty.StringVal("sandbox"),
	})

	t.Run("plan-time known workers", func(t *testing.T) {
		p, err := plan.New(plan.Args{Nodes: []plan.NodeSpec{
			sandboxNode,
			{
				Address:          "dynamic_worker.dyn",
				CanonicalAddress: "dynamic_worker.dyn",
				Kind:             "dynamic_worker",
				Config: cty.ObjectVal(map[string]cty.Value{
					"workers": cty.TupleVal([]cty.Value{
						cty.ObjectVal(map[string]cty.Value{"sandbox": sandboxRef}),
					}),
					"workers_expr": cty.StringVal(""),
				}),
			},
		}})
		require.NoError(t, err)

		refs, err := configactor.ExtractNodeEnvRefs(p, "dynamic_worker.dyn")
		require.NoError(t, err)
		assert.Equal(t, []string{"HOST_HTTPS_PROXY"}, refs)
	})

	t.Run("apply-time deferred workers expression", func(t *testing.T) {
		p, err := plan.New(plan.Args{Nodes: []plan.NodeSpec{
			sandboxNode,
			{
				Address:          "dynamic_worker.dyn",
				CanonicalAddress: "dynamic_worker.dyn",
				Kind:             "dynamic_worker",
				Config: cty.ObjectVal(map[string]cty.Value{
					"workers_expr": cty.StringVal(`[{ sandbox = sandbox.proxy_env }]`),
				}),
			},
		}})
		require.NoError(t, err)

		refs, err := configactor.ExtractNodeEnvRefs(p, "dynamic_worker.dyn")
		require.NoError(t, err)
		assert.Equal(t, []string{"HOST_HTTPS_PROXY"}, refs)
	})
}

func TestResolveExtractedContainerNestingRefsMarksSecrets(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	planned := planContainerNestingRefsHCL(t)

	workerRefs, err := configactor.ExtractNodeEnvRefs(planned, "worker.w")
	require.NoError(t, err)

	actor := newTestConfigActor()
	_, err = actor.UpsertEntries(ctx, &configactor.UpsertEntriesReq{
		Scope: configactor.ScopeGlobal,
		Entries: []configactor.EntryInput{
			{Name: "HOST_GIT_TOKEN", Value: "git-secret-value", IsSecret: true},
			{Name: "HOST_HTTPS_PROXY", Value: "https://secret-proxy.internal:3128", IsSecret: true},
			{Name: "HOST_NO_PROXY", Value: "localhost", IsSecret: false},
			{Name: "HOST_WORK_HARNESS_KEY", Value: "harness-secret-value", IsSecret: true},
			{Name: "HOST_WORK_OPENAI_KEY", Value: "openai-secret-value", IsSecret: true},
		},
	})
	require.NoError(t, err)

	resp, err := actor.ResolveForNode(ctx, &configactor.ResolveForNodeReq{Keys: workerRefs})
	require.NoError(t, err)
	assert.Empty(t, resp.MissingKeys)
	assert.Equal(t, "https://secret-proxy.internal:3128", resp.Values["HOST_HTTPS_PROXY"])
	assert.Contains(t, resp.SecretKeys, "HOST_HTTPS_PROXY",
		"resolved container_nesting secrets must feed dispatch redaction")
}
