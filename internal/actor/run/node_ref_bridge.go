package run

import (
	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/git"
)

// nodeRefEntriesToGit converts the substrate's opaque branch snapshot into the run ledger's
// entries. The two structs carry identical json tags and kind strings, so this is a pure
// representation change at the run/node boundary.
func nodeRefEntriesToGit(entries []node.RefEntry) []git.BranchEntry {
	if len(entries) == 0 {
		return nil
	}
	out := make([]git.BranchEntry, 0, len(entries))
	for _, entry := range entries {
		out = append(out, git.BranchEntry{
			RepoURL:    entry.RepoURL,
			Branch:     entry.Branch,
			BaseSHA:    entry.BaseSHA,
			Kind:       git.BranchKind(entry.Kind),
			OwnerNode:  entry.OwnerNode,
			Epoch:      entry.Epoch,
			Registered: entry.Registered,
		})
	}
	return out
}

// nodeSourceRefs converts the run ledger's protected sources into the substrate's opaque form.
func nodeSourceRefs(refs []git.SourceRef) []node.SourceRef {
	if len(refs) == 0 {
		return nil
	}
	out := make([]node.SourceRef, 0, len(refs))
	for _, ref := range refs {
		out = append(out, node.SourceRef{URL: ref.URL, Branch: ref.Branch})
	}
	return out
}
