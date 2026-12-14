package publication_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/gen/publication"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/nib/actorrt"
)

func runPublicationGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=sofa-test",
		"GIT_AUTHOR_EMAIL=sofa-test@example.invalid",
		"GIT_COMMITTER_NAME=sofa-test",
		"GIT_COMMITTER_EMAIL=sofa-test@example.invalid",
		"GIT_TERMINAL_PROMPT=0",
	)
	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "git %s: %s", strings.Join(args, " "), string(out))
	return strings.TrimSpace(string(out))
}

func commitPublicationFile(t *testing.T, workDir, name, contents string) string {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(workDir, name), []byte(contents), 0o644))
	runPublicationGit(t, workDir, "add", name)
	runPublicationGit(t, workDir, "commit", "-q", "-m", "commit "+name)
	return runPublicationGit(t, workDir, "rev-parse", "HEAD")
}

func TestPublicationEpochBeyondModelBoundBareRepository(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not available")
	}
	ctx := context.Background()
	root := t.TempDir()
	bare := filepath.Join(root, "remote.git")
	work := filepath.Join(root, "work")
	runPublicationGit(t, "", "init", "--bare", "--initial-branch=main", bare)
	runPublicationGit(t, "", "init", "--initial-branch=main", work)
	runPublicationGit(t, work, "config", "user.name", "sofa-test")
	runPublicationGit(t, work, "config", "user.email", "sofa-test@example.invalid")
	baseSHA := commitPublicationFile(t, work, "base.txt", "base\n")
	runPublicationGit(t, work, "remote", "add", "origin", bare)
	runPublicationGit(t, work, "push", "-q", "origin", "main")

	workBranch := git.WorkBranchName("run-80", "worker.w1")
	runPublicationGit(t, work, "checkout", "-q", "-b", workBranch)
	epoch3SHA := commitPublicationFile(t, work, "epoch3.txt", "epoch3\n")
	runPublicationGit(t, work, "push", "-q", "origin", workBranch)

	adapter := git.NewCLIAdapter(git.CLIAdapterOptions{})
	sm := actorrt.NewMemStateManager()
	newController := func() *publication.Controller {
		t.Helper()
		ctrl, err := publication.NewController(publication.ControllerOptions{
			Git:          adapter,
			StateManager: publication.ScopedStateManager(sm, "publication:worker.w1"),
			ActorID:      "n1",
		})
		require.NoError(t, err)
		return ctrl
	}
	cand := func(epoch uint64, sha string) publication.Candidate {
		return publication.Candidate{
			RunID: "run-80", Node: "worker.w1", RepoURL: bare, WorkBranch: workBranch,
			CandidateSHA: sha, BaseSHA: baseSHA, Epoch: epoch,
		}
	}

	ctrl := newController()
	epoch3, err := ctrl.Ensure(ctx, cand(3, epoch3SHA))
	require.NoError(t, err, "epoch 3 must publish despite the TLA+ [1,2] bound")
	require.True(t, epoch3.Confirmed)
	require.Equal(t, epoch3SHA, epoch3.ConfirmedSHA)

	epoch5SHA := commitPublicationFile(t, work, "epoch5.txt", "epoch5\n")
	runPublicationGit(t, work, "push", "-q", "origin", workBranch)
	epoch5, err := ctrl.Ensure(ctx, cand(5, epoch5SHA))
	require.NoError(t, err, "epoch 5 must publish")
	require.True(t, epoch5.Confirmed)
	require.Equal(t, epoch5SHA, epoch5.ConfirmedSHA)

	tip, err := adapter.ResolveBranchSHA(ctx, bare, workBranch, git.AuthConfig{})
	require.NoError(t, err)
	assert.Equal(t, epoch5SHA, tip)

	for _, staleEpoch := range []uint64{2, 3, 4} {
		stale, err := ctrl.Ensure(ctx, cand(staleEpoch, epoch3SHA))
		require.Error(t, err)
		assert.True(t, errors.Is(err, publication.ErrStaleCandidate))
		assert.True(t, stale.Stale)
	}
	tipAfterStale, err := adapter.ResolveBranchSHA(ctx, bare, workBranch, git.AuthConfig{})
	require.NoError(t, err)
	assert.Equal(t, epoch5SHA, tipAfterStale, "stale epochs must never move the shared branch")

	restarted := newController()
	again, err := restarted.Ensure(ctx, cand(5, epoch5SHA))
	require.NoError(t, err)
	require.True(t, again.Confirmed)
	assert.Equal(t, epoch5SHA, again.ConfirmedSHA)
	assert.True(t, again.MergeReleased)
	assert.True(t, again.DownstreamReleased)
}
