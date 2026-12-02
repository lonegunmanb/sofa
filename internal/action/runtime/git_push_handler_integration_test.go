//go:build integration

package runtime

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// integrationGit runs the real git binary in dir with a deterministic environment.
func integrationGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	// Bare repositories are only reachable when the sandboxed git configuration
	// does not pin safe.bareRepository=explicit.
	args = append([]string{"-c", "safe.bareRepository=all", "-c", "protocol.file.allow=always"}, args...)
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, string(out))
	return strings.TrimSpace(string(out))
}

func initIntegrationSeedRepo(t *testing.T, dir string) {
	t.Helper()
	integrationGit(t, dir, "init", "-b", "main")
	integrationGit(t, dir, "config", "user.name", "seed")
	integrationGit(t, dir, "config", "user.email", "seed@sofa.local")
	integrationGit(t, dir, "config", "commit.gpgsign", "false")
	integrationGit(t, dir, "config", "core.autocrlf", "false")
}

func integrationCommit(t *testing.T, repoDir, name, content string) string {
	t.Helper()
	full := filepath.Join(repoDir, filepath.FromSlash(name))
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
	integrationGit(t, repoDir, "add", "-A")
	integrationGit(t, repoDir, "commit", "-m", "commit "+name)
	return integrationGit(t, repoDir, "rev-parse", "HEAD")
}

// newIntegrationRepos creates an empty bare repository and a seeded working repository
// whose `main` branch is already pushed to the bare repository.
func newIntegrationRepos(t *testing.T) (bareDir, seedDir, mainSHA string) {
	t.Helper()
	root := t.TempDir()
	bareDir = filepath.Join(root, "remote.git")
	seedDir = filepath.Join(root, "seed")

	integrationGit(t, root, "init", "--bare", "-b", "main", bareDir)

	require.NoError(t, os.MkdirAll(seedDir, 0o755))
	initIntegrationSeedRepo(t, seedDir)
	mainSHA = integrationCommit(t, seedDir, "main.go", "package main\n")
	integrationGit(t, seedDir, "push", bareDir, "main")
	return bareDir, seedDir, mainSHA
}

func integrationConfig(fromSHA, workBranch, repoURL, ref string, forceWithLease cty.Value) cty.Value {
	plain := map[string]cty.Value{
		"from": cty.ObjectVal(map[string]cty.Value{
			"address":     cty.StringVal("worker.implement"),
			"kind":        cty.StringVal("worker"),
			"name":        cty.StringVal("implement"),
			"work_branch": cty.StringVal(workBranch),
			"commit_sha":  cty.StringVal(fromSHA),
		}),
		"into": cty.ObjectVal(map[string]cty.Value{
			"address":    cty.StringVal("source.repo"),
			"kind":       cty.StringVal("source"),
			"name":       cty.StringVal("repo"),
			"url":        cty.StringVal(repoURL),
			"branch":     cty.StringVal("main"),
			"commit_sha": cty.UnknownVal(cty.String),
		}),
		"ref": cty.StringVal(ref),
	}
	if forceWithLease != cty.NilVal {
		plain["force_with_lease"] = forceWithLease
	}
	return cty.ObjectVal(plain)
}

func runIntegrationGitPush(t *testing.T, adapter git.Adapter, config cty.Value) (Result, error) {
	t.Helper()
	return NewGitPushHandler(adapter).Execute(context.Background(), Request{
		Address: testAddress,
		Config:  config,
		WorkDir: t.TempDir(),
	})
}

func TestGitPushIntegrationCreatesAndUpdatesRef(t *testing.T) {
	bareDir, seedDir, firstSHA := newIntegrationRepos(t)
	adapter := git.NewCLIAdapter(git.CLIAdapterOptions{})
	ref := "review/implement"

	result, err := runIntegrationGitPush(t, adapter,
		integrationConfig(firstSHA, "main", bareDir, ref, cty.NilVal))
	require.NoError(t, err)
	require.Equal(t, firstSHA, integrationGit(t, bareDir, "rev-parse", "refs/heads/"+ref))
	require.Equal(t, firstSHA, result.Output.GetAttr("commit_sha").AsString())

	secondSHA := integrationCommit(t, seedDir, "second.go", "package main // second\n")
	integrationGit(t, seedDir, "push", bareDir, "main")

	_, err = runIntegrationGitPush(t, adapter,
		integrationConfig(secondSHA, "main", bareDir, ref, cty.True))
	require.NoError(t, err)
	require.Equal(t, secondSHA, integrationGit(t, bareDir, "rev-parse", "refs/heads/"+ref))

	// A lease push against a branch that does not exist yet must still create it.
	freshRef := "review/fresh"
	_, err = runIntegrationGitPush(t, adapter,
		integrationConfig(secondSHA, "main", bareDir, freshRef, cty.True))
	require.NoError(t, err)
	require.Equal(t, secondSHA, integrationGit(t, bareDir, "rev-parse", "refs/heads/"+freshRef))
}

// advancingAdapter moves the remote head immediately after lease resolution, which makes the
// expected-old-SHA stale without racing wall-clock time.
type advancingAdapter struct {
	git.Adapter
	afterResolve func()
}

func (a *advancingAdapter) ResolveBranchSHA(
	ctx context.Context, repoURL, branch string, auth git.AuthConfig,
) (string, error) {
	sha, err := a.Adapter.ResolveBranchSHA(ctx, repoURL, branch, auth)
	if err == nil && a.afterResolve != nil {
		a.afterResolve()
	}
	return sha, err
}

func TestGitPushIntegrationLeaseViolationLeavesRefUnchanged(t *testing.T) {
	bareDir, seedDir, firstSHA := newIntegrationRepos(t)
	ref := "review/implement"
	cliAdapter := git.NewCLIAdapter(git.CLIAdapterOptions{})

	_, err := runIntegrationGitPush(t, cliAdapter,
		integrationConfig(firstSHA, "main", bareDir, ref, cty.NilVal))
	require.NoError(t, err)

	secondSHA := integrationCommit(t, seedDir, "second.go", "package main // second\n")
	integrationGit(t, seedDir, "push", bareDir, "main")
	thirdSHA := integrationCommit(t, seedDir, "third.go", "package main // third\n")
	integrationGit(t, seedDir, "push", bareDir, "main")

	adapter := &advancingAdapter{
		Adapter: cliAdapter,
		afterResolve: func() {
			integrationGit(t, bareDir, "update-ref", "refs/heads/"+ref, thirdSHA)
		},
	}

	_, err = runIntegrationGitPush(t, adapter,
		integrationConfig(secondSHA, "main", bareDir, ref, cty.True))
	require.Error(t, err)
	require.ErrorContains(t, err, "git_push push:")
	require.Equal(t, thirdSHA, integrationGit(t, bareDir, "rev-parse", "refs/heads/"+ref))
}

func TestGitPushIntegrationRejectsInvalidRefBeforeMutation(t *testing.T) {
	bareDir, _, firstSHA := newIntegrationRepos(t)
	snapshot := func() string {
		return integrationGit(t, bareDir, "for-each-ref", "--format=%(refname) %(objectname)")
	}
	before := snapshot()

	_, err := runIntegrationGitPush(t, git.NewCLIAdapter(git.CLIAdapterOptions{}),
		integrationConfig(firstSHA, "main", bareDir, "bad..ref", cty.NilVal))
	require.ErrorContains(t, err, `git_push config: branch name "bad..ref" must not contain '..'`)
	require.Equal(t, before, snapshot())
}
