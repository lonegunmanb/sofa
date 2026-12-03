package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lonegunmanb/golden"
	actionspec "github.com/lonegunmanb/sofa/internal/action/spec"
	"github.com/lonegunmanb/sofa/internal/applyeval"
	appcfg "github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/planner"
	"github.com/lonegunmanb/sofa/internal/project"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The shipped self-host example delivers every slice through `action "github_pr" "upsert_pr"`.
// These tests evaluate that exact config body and then hand the result to the real handler, so
// the example is proven to carry a usable authentication binding instead of only a plausible
// looking `into` block.

const (
	selfHostActionSourceURL = "https://github.com/lonegunmanb/sofa.git"
	selfHostActionSHA       = "5e1f0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d"
	selfHostActionPrompt    = "Implement Slice 055 with strict TDD."
	selfHostActionToken     = "gh-token"
)

// planShippedSelfHostExample plans a copy of examples/copilot-agy-self-host and returns the
// exported plan so the tests below read the real shipped action block.
func planShippedSelfHostExample(t *testing.T) *plan.Plan {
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

	cfg := planner.NewSofaConfig(planner.ConfigArgs{
		Context:          ctx,
		Directory:        proj.ConfigDirectory,
		ModulesDirectory: proj.ModulesDirectory,
		BundlePath:       "config",
		CliFlagAssignedVariables: []golden.CliFlagAssignedVariables{
			golden.NewCliFlagAssignedVariable("repo_url", strconv.Quote(selfHostActionSourceURL)),
			golden.NewCliFlagAssignedVariable("slice_prompt", strconv.Quote(selfHostActionPrompt)),
			golden.NewCliFlagAssignedVariable("enable_pr_delivery", "true"),
		},
	})
	require.NoError(t, cfg.Init(loadedDir.Blocks))
	require.NoError(t, cfg.RunPlan())

	exported, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)
	return exported
}

func TestShippedSelfHostPRActionAuthenticatesFromSourceToken(t *testing.T) {
	planned := planShippedSelfHostExample(t)

	evalCtx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{
		Sources: map[string]applyeval.SourceRuntimeState{
			"source.repo": {
				URL:       selfHostActionSourceURL,
				Branch:    "main",
				CommitSHA: selfHostActionSHA,
			},
		},
	}, applyeval.WithBaseDir(t.TempDir()))
	require.NoError(t, err)

	config, err := applyeval.EvalAfterStepConfig(
		evalCtx,
		planned,
		applyeval.AfterStepSpec{Index: 1, Kind: applyeval.AfterKindAction, Address: "action.github_pr.upsert_pr"},
		applyeval.CallerState{
			Kind:       "serialized_worker",
			Name:       "slice-0",
			WorkBranch: "sofa/work/run-1/slice-0",
			CommitSHA:  selfHostActionSHA,
		},
		nil,
	)
	require.NoError(t, err, "the shipped action config must evaluate for a real slice caller")

	into := config.GetAttr("into")
	require.True(t, into.Type().IsObjectType())
	require.True(t, into.Type().HasAttribute("address"),
		"the shipped action must name the source whose token_ref authenticates the REST API")
	assert.Equal(t, "source.repo", into.GetAttr("address").AsString())
	assert.Equal(t, selfHostActionSourceURL, into.GetAttr("url").AsString())
	assert.Equal(t, "main", into.GetAttr("branch").AsString())

	srv, server := githubPRTestNewPullServer(t)
	tokenRef := "GITHUB_TOKEN"
	handler := githubPRTestHandlerWith(t, GitHubPRHandlerOptions{
		Git:       &githubPRTestGit{resolveSHA: selfHostActionSHA},
		APIBase:   srv.URL,
		Artifacts: &githubPRTestReader{},
		// The daemon resolves source credentials by the address the config carries, so the
		// evaluated `into.address` must be exactly the source's canonical address.
		ResolveSourceCred: func(address string) (*string, *string, bool) {
			require.Equal(t, into.GetAttr("address").AsString(), address)
			return &tokenRef, nil, true
		},
	})

	_, err = handler.Execute(context.Background(), Request{
		Address: ActionAddress{Type: actionspec.TypeGitHubPR, Name: "upsert_pr"},
		Type:    actionspec.TypeGitHubPR,
		Config:  config,
		WorkDir: t.TempDir(),
		LookupEnv: func(name string) (string, bool) {
			if name == tokenRef {
				return selfHostActionToken, true
			}
			return "", false
		},
	})
	require.NoError(t, err, "the shipped action must authenticate through source.repo's token_ref")

	var created bool
	for _, req := range server.snapshot() {
		if req.method != "POST" || !strings.HasSuffix(req.path, "/pulls") {
			continue
		}
		created = true
		assert.Equal(t, selfHostActionToken, strings.TrimPrefix(req.authorization, "Bearer "),
			"the REST API must receive the token the source credential resolved")
	}
	assert.True(t, created, "upsert must create the pull request")
}
