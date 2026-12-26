// Package spec defines the top-level `arbitrator "<type>" "<name>"` block family.
//
// docs/stage10/152-arbitrator-duo-review-root-block-and-schema.md owns the flat syntax this
// package decodes. Only the plan-time schema, the registry and the values published under
// `arbitrator.<type>.<name>` live here: the duo-review arbitration protocol itself
// (opinion collection, router, rework routing) is implemented by later slices.
//
// This package must never import `internal/worker/spec` or `internal/trap/spec`: slice 153
// binds `qc.arbitrator` from the worker package, so the dependency arrow points the other
// way.
package spec

import (
	"slices"
	"sync"

	"github.com/lonegunmanb/golden"
)

// BlockName is the HCL block type registered with golden. The first label selects the
// arbitrator protocol type, the second label is the arbitrator name.
const BlockName = "arbitrator"

// Kind is the value published by every arbitrator block under its `kind` attribute.
const Kind = "arbitrator"

// Registered arbitrator protocol types.
const (
	// TypeDuoReview runs two independent expert sessions and routes their opinions.
	TypeDuoReview = "duo_review"
)

// Duo-review defaults.
const (
	// DefaultTriggerAfterRound is the QC round after which arbitration is triggered.
	DefaultTriggerAfterRound = 2
	// DefaultFreshQCAfterArbitration runs a fresh QC session on the resolved work.
	DefaultFreshQCAfterArbitration = true
	// DefaultRequireHumanOnOverride asks a human to confirm expert overrides.
	DefaultRequireHumanOnOverride = false
	// DefaultMaxArbitrations bounds how many duo-review arbitrations may run per node.
	DefaultMaxArbitrations = 2
)

// Entry describes one registered arbitrator type.
type Entry struct {
	// Type is the arbitrator type label, e.g. "duo_review".
	Type string
	// New constructs an empty block so golden can register and instantiate it.
	New func() golden.Block
}

var (
	registerOnce sync.Once
	registryMu   sync.RWMutex
	registry     = map[string]Entry{} //nolint:tmgocheck // bounded static built-in arbitrator type registry populated once via sync.Once
	orderedTypes []string
	builtinTypes = []Entry{
		{Type: TypeDuoReview, New: func() golden.Block { return &ArbitratorBlock{} }},
	}
)

// Register installs the built-in arbitrator types into golden's block registry. It is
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

// Lookup returns the registry entry for an arbitrator type.
func Lookup(arbitratorType string) (Entry, bool) {
	Register()
	registryMu.RLock()
	defer registryMu.RUnlock()
	entry, ok := registry[arbitratorType]
	return entry, ok
}

// IsRegisteredType reports whether an arbitrator protocol type is registered.
func IsRegisteredType(arbitratorType string) bool {
	_, ok := Lookup(arbitratorType)
	return ok
}

// Types returns the registered arbitrator types in registration order.
func Types() []string {
	Register()
	registryMu.RLock()
	defer registryMu.RUnlock()
	return slices.Clone(orderedTypes)
}
