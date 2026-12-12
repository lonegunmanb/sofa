package spec

// ChangedPath describes one changed entry reported by git status in a workspace.
//
// It lives in the nib substrate so that container/host runtime engines can
// reconcile a workspace without importing a concrete git implementation; the
// concrete git adapter exposes the very same type through a type alias.
type ChangedPath struct {
	Path      string
	OldPath   string
	Untracked bool
}
