package run

import (
	"github.com/lonegunmanb/sofa/internal/git/substrate"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
)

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
