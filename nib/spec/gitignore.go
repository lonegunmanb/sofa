package spec

// Gitignore action names shared by the host-side gitignore editor and the
// generic session protocol-tool extension interface.
const (
	// GitignoreActionRead returns the current file without mutating it.
	GitignoreActionRead = "read"
	// GitignoreActionAdd appends patterns that are not already present.
	GitignoreActionAdd = "add"
	// GitignoreActionRemove deletes exact pattern lines.
	GitignoreActionRemove = "remove"
)

// GitignoreReadResult is the host-side view of a workspace .gitignore.
type GitignoreReadResult struct {
	Path     string   `json:"path"`
	Content  string   `json:"content"`
	Patterns []string `json:"patterns"`
	Trusted  bool     `json:"trusted"`
}

// GitignoreUpdateResult describes one add/remove mutation and its warnings.
type GitignoreUpdateResult struct {
	Path     string   `json:"path"`
	Action   string   `json:"action"`
	Added    []string `json:"added,omitempty"`
	Removed  []string `json:"removed,omitempty"`
	Skipped  []string `json:"skipped,omitempty"`
	Patterns []string `json:"patterns"`
	Warnings []string `json:"warnings,omitempty"`
	SHA256   string   `json:"sha256"`
	Trusted  bool     `json:"trusted"`
}
