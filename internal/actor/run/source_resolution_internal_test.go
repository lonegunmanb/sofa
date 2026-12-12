package run_test

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/lonegunmanb/golden"
	actorconfig "github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	appcfg "github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/planner"
	"github.com/lonegunmanb/sofa/internal/project"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests exercise the RunActor startup source resolution of the shipped self-host example
// without a Dapr sidecar: exactly the boundary where a `token_ref` that cannot be resolved
// rejects the whole run, and where a fake-remote URL must be rewritten by the injected Git
// adapter before it reaches the real remote.

const (
	selfHostResolveSlicePrompt = "Implement Slice 055 with strict TDD."
	selfHostResolveSHA         = "4444444444444444444444444444444444444444"
)

// planSelfHostShippedExample plans a copy of examples/copilot-agy-self-host so the resolution
// tests below start from the real shipped HCL instead of a hand-written stand-in.
func planSelfHostShippedExample(t *testing.T, repoURL string, extraVars map[string]string) *plan.Plan {
	t.Helper()

	ctx := context.Background()
	repoRoot, err := os.Getwd()
	require.NoError(t, err)
	repoRoot = filepath.Clean(filepath.Join(repoRoot, "..", "..", ".."))

	exampleDir := filepath.Join(t.TempDir(), "copilot-agy-self-host")
	src := filepath.Join(repoRoot, "examples", "copilot-agy-self-host")
	require.NoError(t, filepath.WalkDir(src, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, relErr := filepath.Rel(src, path)
		if relErr != nil {
			return relErr
		}
		target := filepath.Join(exampleDir, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		return os.WriteFile(target, data, 0o644)
	}))

	stateDir := filepath.Join(t.TempDir(), ".sofa")
	require.NoError(t, project.Init(ctx, exampleDir, stateDir, project.InitOptions{}))
	proj, err := project.OpenProject(stateDir)
	require.NoError(t, err)

	loadedDir, diags, err := appcfg.LoadDirectoryContext(ctx, proj.ConfigDirectory)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	assigned := []golden.CliFlagAssignedVariables{
		golden.NewCliFlagAssignedVariable("repo_url", strconv.Quote(repoURL)),
		golden.NewCliFlagAssignedVariable("slice_prompt", strconv.Quote(selfHostResolveSlicePrompt)),
	}
	for name, raw := range extraVars {
		assigned = append(assigned, golden.NewCliFlagAssignedVariable(name, raw))
	}

	cfg := planner.NewSofaConfig(planner.ConfigArgs{
		Context:                  ctx,
		Directory:                proj.ConfigDirectory,
		ModulesDirectory:         proj.ModulesDirectory,
		BundlePath:               "config",
		CliFlagAssignedVariables: assigned,
	})
	require.NoError(t, cfg.Init(loadedDir.Blocks))
	require.NoError(t, cfg.RunPlan())

	exported, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)
	return exported
}

// selfHostResolveConfigManager models the documented ConfigActor precedence for the keys a
// source declares: run overrides win, then stored scopes (which this fixture intentionally
// leaves empty), and anything left over is reported as missing.
type selfHostResolveConfigManager struct {
	calls   int
	keys    []string
	missing []string
}

func (m *selfHostResolveConfigManager) ResolveForNode(
	_ context.Context, req *actorconfig.ResolveForNodeReq,
) (*actorconfig.ResolveForNodeResp, error) {
	m.calls++
	m.keys = append(m.keys, req.Keys...)
	resp := &actorconfig.ResolveForNodeResp{Values: map[string]string{}}
	for _, key := range req.Keys {
		if value, ok := req.RunOverrides[key]; ok && value != "" {
			resp.Values[key] = value
			continue
		}
		resp.MissingKeys = append(resp.MissingKeys, key)
	}
	return resp, nil
}

func (m *selfHostResolveConfigManager) DeleteRunScope(
	context.Context, *actorconfig.DeleteRunScopeReq,
) (*actorconfig.DeleteRunScopeResp, error) {
	return &actorconfig.DeleteRunScopeResp{}, nil
}

// selfHostResolveGitAdapter records what the control plane asks the Git adapter to resolve and
// rewrites the fake remote onto a local repository, mirroring the URL decoration the Tier 2
// fixture installs.
type selfHostResolveGitAdapter struct {
	git.Adapter
	local string

	urls      []string
	rewritten []string
	auths     []git.AuthConfig
}

func (a *selfHostResolveGitAdapter) ResolveBranchSHA(
	_ context.Context, repoURL, _ string, auth git.AuthConfig,
) (string, error) {
	a.urls = append(a.urls, repoURL)
	a.auths = append(a.auths, auth)
	a.rewritten = append(a.rewritten, a.local)
	return selfHostResolveSHA, nil
}

// TestRunActorResolvePlanSourcesLocalDefaultNeedsNoCredentials proves the shipped default mode
// (every delivery toggle false, a local Git path, no GitHub token anywhere) starts: source
// resolution never touches the config store, so an unresolved credential ref can never reject
// a local run.
func TestRunActorResolvePlanSourcesLocalDefaultNeedsNoCredentials(t *testing.T) {
	localRepo := t.TempDir()
	planned := planSelfHostShippedExample(t, localRepo, nil)

	manager := &selfHostResolveConfigManager{}
	adapter := &selfHostResolveGitAdapter{local: localRepo}
	a := run.NewRunActor(run.RunOptions{GitAdapter: adapter, ConfigManager: manager})

	sources, refs, err := a.ResolvePlanSources(context.Background(), "run-055-local", "default", nil, planned)
	require.NoError(t, err)

	require.Len(t, sources, 1, "the shipped example declares exactly one source")
	source, ok := sources["source.repo"]
	require.True(t, ok, "source.repo must resolve under its canonical address")
	assert.Equal(t, "source.repo", source.CanonicalAddress)
	assert.Equal(t, localRepo, source.URL)
	assert.Equal(t, "main", source.Branch)
	assert.Equal(t, selfHostResolveSHA, source.CommitSHA)
	assert.Nil(t, source.TokenRef, "the shipped default must not declare a Git token")
	assert.Nil(t, source.SSHKeyRef)
	assert.Zero(t, manager.calls, "a token-free local source must not consult the config store")
	require.Len(t, refs, 1)
	assert.Equal(t, localRepo, refs[0].URL)
}

// TestRunActorResolvePlanSourcesTokenRefComesFromRunOverrides proves the authenticated mode:
// a declared `token_ref` is rejected when the run carries no override for it, and resolves to
// the override value through the same decorated Git adapter the workers use.
func TestRunActorResolvePlanSourcesTokenRefComesFromRunOverrides(t *testing.T) {
	localRepo := t.TempDir()
	const fakeRemote = "https://github.example.com/acme/widgets.git"
	planned := planSelfHostShippedExample(t, fakeRemote, map[string]string{
		"git_token_ref":      strconv.Quote("GITHUB_TOKEN"),
		"enable_pr_delivery": "true",
	})

	t.Run("missing credential rejects the run", func(t *testing.T) {
		manager := &selfHostResolveConfigManager{}
		a := run.NewRunActor(run.RunOptions{
			GitAdapter:    &selfHostResolveGitAdapter{local: localRepo},
			ConfigManager: manager,
		})

		_, _, err := a.ResolvePlanSources(context.Background(), "run-055-token", "default", nil, planned)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "missing source credentials for source.repo: GITHUB_TOKEN")
		assert.Equal(t, []string{"GITHUB_TOKEN"}, manager.keys,
			"the declared token_ref must be the key requested from the config store")
	})

	t.Run("run override resolves credential and rewritten url", func(t *testing.T) {
		manager := &selfHostResolveConfigManager{}
		adapter := &selfHostResolveGitAdapter{local: localRepo}
		a := run.NewRunActor(run.RunOptions{GitAdapter: adapter, ConfigManager: manager})

		sources, _, err := a.ResolvePlanSources(
			context.Background(), "run-055-token", "default",
			map[string]string{"GITHUB_TOKEN": "integration-token"}, planned,
		)
		require.NoError(t, err)

		source := sources["source.repo"]
		require.NotNil(t, source.TokenRef)
		assert.Equal(t, "GITHUB_TOKEN", *source.TokenRef,
			"the source record keeps the reference name so after-chain actions can resolve it")
		assert.Equal(t, fakeRemote, source.URL)
		assert.Equal(t, selfHostResolveSHA, source.CommitSHA)

		require.Len(t, adapter.auths, 1)
		require.NotNil(t, adapter.auths[0].TokenRef)
		assert.Equal(t, "integration-token", *adapter.auths[0].TokenRef,
			"the Git adapter must receive the resolved value, not the reference name")
		assert.Equal(t, fakeRemote, adapter.urls[0],
			"RunActor resolves the plan URL and the injected adapter rewrites it locally")
		assert.Equal(t, localRepo, adapter.rewritten[0])
	})
}
