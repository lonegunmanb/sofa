//go:build integration

package runtime

import (
	"context"
	"net/http"
	"os/exec"
	"testing"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// githubPRIntegrationRemoteURL is what the workflow configuration carries; the adapter
// rewrite below maps it onto the local bare repository because ParseGitHubRepoURL only
// accepts real GitHub/GHES URLs.
const githubPRIntegrationRemoteURL = "https://github.example.com/acme/widgets.git"

// githubPRIntegrationAdapter rewrites the configured remote to a local bare repository
// while delegating every other operation to the real CLI adapter.
type githubPRIntegrationAdapter struct {
	git.Adapter
	local string
}

func (a *githubPRIntegrationAdapter) target(repoURL string) string {
	if repoURL == githubPRIntegrationRemoteURL {
		return a.local
	}
	return repoURL
}

func (a *githubPRIntegrationAdapter) ResolveBranchSHA(
	ctx context.Context, repoURL, branch string, auth git.AuthConfig,
) (string, error) {
	return a.Adapter.ResolveBranchSHA(ctx, a.target(repoURL), branch, auth)
}

func (a *githubPRIntegrationAdapter) PrepareWorkspace(
	ctx context.Context, repoURL, fetchBranch, pinSHA, destDir string, auth git.AuthConfig,
) error {
	return a.Adapter.PrepareWorkspace(ctx, a.target(repoURL), fetchBranch, pinSHA, destDir, auth)
}

func (a *githubPRIntegrationAdapter) PushCommit(
	ctx context.Context, workspaceDir, repoURL, remoteBranch, commitSHA, expectedOldRemoteSHA string,
	auth git.AuthConfig,
) error {
	return a.Adapter.PushCommit(
		ctx, workspaceDir, a.target(repoURL), remoteBranch, commitSHA, expectedOldRemoteSHA, auth)
}

func githubPRIntegrationConfig(fromSHA string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"from":        githubPRTestFromValue(fromSHA, "main"),
		"into":        githubPRTestIntoValue(githubPRIntegrationRemoteURL, "main"),
		"title":       cty.StringVal("feat/049 integration"),
		"body":        cty.StringVal("# 049\n"),
		"head_branch": cty.StringVal("feat/049"),
	})
}

func TestGitHubPRIntegrationPushesAndUpsertsSinglePullRequest(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary is not available")
	}

	bareDir, seedDir, firstSHA := newIntegrationRepos(t)
	srv, server := githubPRTestNewPullServer(t)
	adapter := &githubPRIntegrationAdapter{
		Adapter: git.NewCLIAdapter(git.CLIAdapterOptions{
			LookupEnv: func(name string) (string, bool) {
				if name == "GITHUB_TOKEN" {
					return "integration-token", true
				}
				return "", false
			},
		}),
		local: bareDir,
	}
	handler := NewGitHubPRHandler(GitHubPRHandlerOptions{
		Git:       adapter,
		APIBase:   srv.URL,
		Artifacts: &githubPRTestReader{},
	})

	run := func(fromSHA string) Result {
		t.Helper()
		result, err := handler.Execute(context.Background(), Request{
			Address: githubPRTestAddress,
			Type:    githubPRTestAddress.Type,
			Config:  githubPRIntegrationConfig(fromSHA),
			EnvVars: map[string]string{"GITHUB_TOKEN": "integration-token"},
			WorkDir: t.TempDir(),
		})
		require.NoError(t, err)
		return result
	}

	first := run(firstSHA)
	require.Equal(t, firstSHA, integrationGit(t, bareDir, "rev-parse", "refs/heads/feat/049"))
	require.Equal(t, 1, server.methodCount(http.MethodPost))
	require.Equal(t, 0, server.methodCount(http.MethodPatch))
	require.True(t, first.Output.GetAttr("pr_number").Equals(cty.NumberIntVal(1)).True())
	require.Equal(t, "feat/049", server.firstBody(http.MethodPost)["head"])
	require.Equal(t, "main", server.firstBody(http.MethodPost)["base"])
	require.Equal(t, "# 049\n", server.firstBody(http.MethodPost)["body"])

	secondSHA := integrationCommit(t, seedDir, "second.go", "package main // second\n")
	integrationGit(t, seedDir, "push", bareDir, "main")

	second := run(secondSHA)
	require.Equal(t, secondSHA, integrationGit(t, bareDir, "rev-parse", "refs/heads/feat/049"))
	require.Equal(t, 1, server.methodCount(http.MethodPost), "a re-run must not open a second pull request")
	require.Equal(t, 1, server.methodCount(http.MethodPatch))
	require.Equal(t, secondSHA, second.Output.GetAttr("head_sha").AsString())
	require.Equal(t, first.Output.GetAttr("pr_url").AsString(), second.Output.GetAttr("pr_url").AsString())
	require.True(t, second.Output.GetAttr("pr_number").Equals(cty.NumberIntVal(1)).True())
}
