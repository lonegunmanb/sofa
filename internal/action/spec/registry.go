// Package spec defines the `action` block: a two-label (`type`, `name`) declaration
// that plans a runtime action instance. Addressing, meta-arguments and DAG wiring are
// delegated to golden; this package only owns the action-specific schema.
package spec

import (
	"slices"
	"sync"

	"github.com/lonegunmanb/golden"
)

// BlockName is the HCL block type registered with golden. The first label selects the
// action type, the second label is the action name.
const BlockName = "action"

// Registered action types.
const (
	// TypeTool invokes a plan-registered tool.
	TypeTool = "tool"
	// TypeGitPush pushes a commit range to a remote repository.
	TypeGitPush = "git_push"
	// TypeGitHubPR opens a GitHub pull request.
	TypeGitHubPR = "github_pr"
)

// Kind is the value published by every action block under its `kind` attribute.
const Kind = "action"

// Entry describes one registered action type.
type Entry struct {
	// Type is the action type label, e.g. "git_push".
	Type string
	// New constructs an empty block so golden can register and instantiate it.
	New func() golden.Block
}

var (
	registerOnce sync.Once
	registryMu   sync.RWMutex
	registry     = map[string]Entry{}
	orderedTypes []string
	builtinTypes = []Entry{
		{Type: TypeTool, New: func() golden.Block { return &ToolAction{} }},
		{Type: TypeGitPush, New: func() golden.Block { return &GitPushAction{} }},
		{Type: TypeGitHubPR, New: func() golden.Block { return &GitHubPRAction{} }},
	}
)

// Register installs the built-in action types into golden's block registry. It is
// idempotent and safe for concurrent use.
func Register() {
	registerOnce.Do(func() {
		for _, entry := range builtinTypes {
			registerEntry(entry)
		}
	})
}

func registerEntry(entry Entry) {
	if entry.Type == "" || entry.New == nil {
		return
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	if _, exists := registry[entry.Type]; exists {
		return
	}
	registry[entry.Type] = entry
	orderedTypes = append(orderedTypes, entry.Type)
	golden.RegisterBlock(entry.New())
}

// Lookup returns the registry entry for an action type.
func Lookup(actionType string) (Entry, bool) {
	Register()
	registryMu.RLock()
	defer registryMu.RUnlock()
	entry, ok := registry[actionType]
	return entry, ok
}

// Types returns the registered action types in registration order.
func Types() []string {
	Register()
	registryMu.RLock()
	defer registryMu.RUnlock()
	return slices.Clone(orderedTypes)
}
