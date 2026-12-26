// Package spec defines the flat `trap` block family: `trap "<type>" "<name>"`.
//
// docs/stage5/051-trap-schema-and-human-timer-traps.md owns the flat syntax this package
// decodes; docs/stage5/052-trap-polling-probe-and-github-pr.md owns the `probe` and
// `github_pr` fields. Runtime behaviour (human waits, timers, polling, rework counters) is
// deliberately out of scope here: this package only freezes the plan-time schema and the
// values published under `trap.<type>.<name>`.
package spec

import (
	"slices"
	"sync"

	"github.com/lonegunmanb/golden"
)

// BlockName is the HCL block type registered with golden. The first label selects the trap
// type, the second label is the trap name.
const BlockName = "trap"

// Registered trap types.
const (
	// TypeHuman waits for a human decision.
	TypeHuman = "human"
	// TypeTimer waits for a fixed duration.
	TypeTimer = "timer"
	// TypeProbe polls a tool until an outcome is reached.
	TypeProbe = "probe"
	// TypeGitHubPR polls a GitHub pull request until an outcome is reached.
	TypeGitHubPR = "github_pr"
)

// Kind is the value published by every trap block under its `kind` attribute.
const Kind = "trap"

// Entry describes one registered trap type.
type Entry struct {
	// Type is the trap type label, e.g. "human".
	Type string
	// New constructs an empty block so golden can register and instantiate it.
	New func() golden.Block
}

var (
	registerOnce sync.Once
	registryMu   sync.RWMutex
	registry     = map[string]Entry{} //nolint:tmgocheck // bounded static built-in trap type registry populated once via sync.Once
	orderedTypes []string
	builtinTypes = []Entry{
		{Type: TypeHuman, New: func() golden.Block { return &HumanTrap{} }},
		{Type: TypeTimer, New: func() golden.Block { return &TimerTrap{} }},
		{Type: TypeProbe, New: func() golden.Block { return &ProbeTrap{} }},
		{Type: TypeGitHubPR, New: func() golden.Block { return &GitHubPRTrap{} }},
	}
)

// Register installs the built-in trap types into golden's block registry. It is idempotent
// and safe for concurrent use.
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

// Lookup returns the registry entry for a trap type.
func Lookup(trapType string) (Entry, bool) {
	Register()
	registryMu.RLock()
	defer registryMu.RUnlock()
	entry, ok := registry[trapType]
	return entry, ok
}

// Types returns the registered trap types in registration order.
func Types() []string {
	Register()
	registryMu.RLock()
	defer registryMu.RUnlock()
	return slices.Clone(orderedTypes)
}
