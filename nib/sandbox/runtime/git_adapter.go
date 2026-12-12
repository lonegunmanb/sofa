package runtime

import (
	"context"

	corespec "github.com/lonegunmanb/sofa/nib/spec"
)

// GitAdapter is the narrow git surface the engines need in order to reconcile a
// workspace after a sandboxed command ran: the changed paths of the worktree and
// a way to revert them. Concrete adapters are injected by the caller so this
// package never depends on a concrete git implementation.
type GitAdapter interface {
	StatusPaths(ctx context.Context, workspaceDir string) ([]corespec.ChangedPath, error)
	RevertPaths(ctx context.Context, workspaceDir string, paths []string) error
}

// defaultGitAdapterFactory is installed by the host that owns a git
// implementation; it is the fallback used when an engine is constructed without
// an explicit GitAdapter.
var defaultGitAdapterFactory func() GitAdapter

// SetDefaultGitAdapterFactory installs the fallback adapter used whenever an
// engine is constructed without an explicit GitAdapter.
func SetDefaultGitAdapterFactory(factory func() GitAdapter) {
	defaultGitAdapterFactory = factory
}

// defaultGitAdapter returns the host-installed fallback adapter, or nil when no
// host has installed one.
func defaultGitAdapter() GitAdapter {
	if defaultGitAdapterFactory == nil {
		return nil
	}
	return defaultGitAdapterFactory()
}
