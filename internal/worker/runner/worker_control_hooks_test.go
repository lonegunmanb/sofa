package runner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/stretchr/testify/require"
)

// handoffGit fakes only the two adapter surfaces ValidateWorkspaceForHandoff needs. The embedded nil
// git.Adapter satisfies the rest of the interface and panics if an unexpected method is reached.
type handoffGit struct {
	git.Adapter
	status   []git.ChangedPath
	limitErr error
}

func (h *handoffGit) StatusPaths(context.Context, string) ([]git.ChangedPath, error) {
	return h.status, nil
}

func (h *handoffGit) ValidateWorkspaceLimits(context.Context, string) error { return h.limitErr }

func TestValidateWorkspaceForHandoffEnforcesPreStageGuard(t *testing.T) {
	t.Parallel()
	limitErr := &git.WorkspaceLimitError{
		ChangedFiles:   1,
		FileLimit:      git.MaxStagedFiles,
		MaxFileBytes:   git.MaxStagedFileBytes,
		OversizedCount: 1,
		OversizedFiles: []git.OversizedWorkspaceFile{{Path: "build/huge.bin", Size: git.MaxStagedFileBytes + 1}},
	}
	hooks := &workerControlHooks{
		gitAdapter:    &handoffGit{limitErr: limitErr},
		workspaceDir:  t.TempDir(),
		writablePaths: []string{"internal/**"},
	}

	_, err := hooks.ValidateWorkspaceForHandoff(context.Background())
	require.Error(t, err)
	require.True(t, git.IsRemediableWorkspaceFailure(err), "the handoff gate must report the guard rejection as remediable")
	require.Contains(t, err.Error(), "build/huge.bin")
}

func TestValidateWorkspaceForHandoffExemptsHostWrittenGitignore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()

	editor := git.NewCLIAdapter(git.CLIAdapterOptions{})
	_, err := editor.UpdateGitignore(ctx, dir, git.GitignoreActionAdd, []string{"dist/"})
	require.NoError(t, err)

	calls := 0
	hooks := &workerControlHooks{
		gitAdapter: &handoffGit{status: []git.ChangedPath{
			{Path: git.GitignoreFileName, Untracked: true},
			{Path: "internal/a.go"},
		}},
		workspaceDir:  dir,
		writablePaths: []string{"internal/**"},
		recoverUnauthorized: func(context.Context, []string) error {
			calls++
			return nil
		},
	}

	unauth, err := hooks.ValidateWorkspaceForHandoff(ctx)
	require.NoError(t, err)
	require.Empty(t, unauth, "a host-written .gitignore must be exempt from writable_paths")
	require.Zero(t, calls)

	// A direct bash/edit write changes the bytes and revokes the exemption.
	require.NoError(t, os.WriteFile(filepath.Join(dir, git.GitignoreFileName), []byte("dist/\n!.env\n"), 0o644))
	unauth, err = hooks.ValidateWorkspaceForHandoff(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{git.GitignoreFileName}, unauth)
	require.Equal(t, 1, calls, "rejected handoffs still trigger unauthorized-state recovery")
}
