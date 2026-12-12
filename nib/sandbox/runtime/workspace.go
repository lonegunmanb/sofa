package runtime

import "context"

// ChangedPath describes one changed entry reported by a workspace Git status command.
//
// It is the domain-agnostic data contract between the sandbox runtime and whatever host
// workspace adapter the embedding product injects. sofa keeps its richer Git adapter in
// internal/git and aliases this struct, so the engine never imports a product-private package.
type ChangedPath struct {
	Path      string
	OldPath   string
	Untracked bool
}

// WorkspaceGit is the narrow consumer-side Git surface the sandbox runtime needs to audit and
// restore a host workspace around a gatekeeper run.
//
// It is deliberately limited to the two operations the engine calls. A full product Git adapter
// (for example sofa's internal/git.Adapter) satisfies it implicitly, so the engine package stays
// free of any Git implementation, credentials or remote-branch logic.
type WorkspaceGit interface {
	// StatusPaths reports the workspace-relative paths whose content differs from HEAD, including
	// untracked paths. Renames report both the new Path and the OldPath.
	StatusPaths(ctx context.Context, workspaceDir string) ([]ChangedPath, error)
	// RevertPaths restores the given workspace-relative paths to their HEAD/index state, deleting
	// untracked paths that have no committed or staged content.
	RevertPaths(ctx context.Context, workspaceDir string, paths []string) error
}
