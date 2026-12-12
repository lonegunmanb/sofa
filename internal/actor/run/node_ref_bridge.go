package run

import (
	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/nib/gitx"
)

// nodeRefEntriesToGit converts the substrate's opaque branch snapshot into the run ledger's
// entries. The two structs carry identical json tags and kind strings, so this is a pure
// representation change at the run/node boundary.
func nodeRefEntriesToGit(entries []node.RefEntry) []gitx.BranchEntry {
	if len(entries) == 0 {
		return nil
	}
	out := make([]gitx.BranchEntry, 0, len(entries))
	for _, entry := range entries {
		out = append(out, gitx.BranchEntry{
			RepoURL:    entry.RepoURL,
			Branch:     entry.Branch,
			BaseSHA:    entry.BaseSHA,
			Kind:       gitx.BranchKind(entry.Kind),
			OwnerNode:  entry.OwnerNode,
			Epoch:      entry.Epoch,
			Registered: entry.Registered,
		})
	}
	return out
}

// nodeSourceRefs converts the run ledger's protected sources into the substrate's opaque form.
func nodeSourceRefs(refs []gitx.SourceRef) []node.SourceRef {
	if len(refs) == 0 {
		return nil
	}
	out := make([]node.SourceRef, 0, len(refs))
	for _, ref := range refs {
		out = append(out, node.SourceRef{URL: ref.URL, Branch: ref.Branch})
	}
	return out
}
