package run

import (
	"github.com/lonegunmanb/sofa/internal/git/substrate"
)

// nodeSourceRefs converts the run ledger's protected sources into the substrate's opaque form.
func nodeSourceRefs(refs []gitx.SourceRef) []SourceRef {
	if len(refs) == 0 {
		return nil
	}
	out := make([]SourceRef, 0, len(refs))
	for _, ref := range refs {
		out = append(out, SourceRef{URL: ref.URL, Branch: ref.Branch})
	}
	return out
}
