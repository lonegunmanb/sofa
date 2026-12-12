package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/session"
)

// ErrHostWorkspaceGitUnsupported is returned when the injected git adapter cannot provide the
// host workspace helpers required by sandbox { runtime = "host" }.
var ErrHostWorkspaceGitUnsupported = errors.New("worker runner: host sandbox requires a git adapter with host workspace support")

// SofaWorkspaceForbiddenPrefixes lists workspace roots that may never be committed by an agent,
// regardless of writable_paths. The first path segment is matched, so ".sofa" and ".sofa/x" are
// rejected while "pkg/.sofa/x" is not.
var SofaWorkspaceForbiddenPrefixes = []string{".sofa/"}

// hostWorkspaceGit is the narrow optional adapter surface the runner needs for host sandboxes. It
// is deliberately separate from git.Adapter so container-mode fakes stay untouched.
type hostWorkspaceGit interface {
	EnsureSofaExclude(ctx context.Context, workspaceDir string) error
	CloneShallowSnapshot(ctx context.Context, srcWorkspaceDir, destDir string) error
	SyncWorktreeChanges(ctx context.Context, srcDir, destDir string) error
}

// hostWorkspaceGitFor returns the host workspace surface of adapter, or
// ErrHostWorkspaceGitUnsupported.
func hostWorkspaceGitFor(adapter any) (hostWorkspaceGit, error) {
	hg, ok := adapter.(hostWorkspaceGit)
	if !ok || hg == nil {
		return nil, ErrHostWorkspaceGitUnsupported
	}
	return hg, nil
}

// gitExecutableModeSetterFor returns the optional executable-mode surface of adapter. Adapters
// without it (container fakes) simply disable the Windows-only sofa_git_chmod host tool.
func gitExecutableModeSetterFor(adapter git.Adapter) session.GitExecutableModeSetter {
	setter, ok := adapter.(session.GitExecutableModeSetter)
	if !ok || setter == nil {
		return nil
	}
	return setter
}

// gitignoreEditorFor returns the optional .gitignore editing surface of adapter. Adapters without it
// simply disable sofa_gitignore.
func gitignoreEditorFor(adapter git.Adapter) session.GitignoreHost {
	editor, ok := adapter.(session.GitignoreHost)
	if !ok || editor == nil {
		return nil
	}
	return editor
}

// ensureHostWorkspaceExclude writes the /.sofa/ exclude entry when the workspace already holds a
// git repository. It is idempotent so the checkpoint-recovery path can call it safely.
func ensureHostWorkspaceExclude(ctx context.Context, hg hostWorkspaceGit, workspaceDir string) error {
	if hg == nil || workspaceDir == "" {
		return nil
	}
	info, err := os.Stat(filepath.Join(workspaceDir, ".git"))
	if err != nil || !info.IsDir() {
		return nil //nolint:nilerr // no .git directory means there is no host repository exclude to update
	}
	return hg.EnsureSofaExclude(ctx, workspaceDir)
}

// absoluteSkillDirs keeps only absolute host skill directories so QuotePaths containment can be
// verified against them.
func absoluteSkillDirs(dirs []string) []string {
	var out []string
	for _, dir := range dirs {
		if filepath.IsAbs(dir) {
			out = append(out, dir)
		}
	}
	return out
}

// forbiddenPrefixesForPhases returns the never-committable workspace prefixes for a phase set.
// Container phases keep the byte-identical empty list.
func forbiddenPrefixesForPhases(hostPhase bool) []string {
	if !hostPhase {
		return nil
	}
	return SofaWorkspaceForbiddenPrefixes
}
