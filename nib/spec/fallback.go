package spec

import "slices"

// DefaultMaxProtocolAttempts is the generic session protocol-attempt budget used
// when a worker declares no explicit value.
const DefaultMaxProtocolAttempts = 10

// FallbackConfig is the resolved form of one worker fallback block.
//
// It lives in the nib substrate because the domain-agnostic session runner only
// needs the escalation trigger and name; the worker spec package exposes the very
// same type through a real alias.
type FallbackConfig struct {
	Name       string
	On         []string
	Target     string
	MaxReworks int
	Artifacts  []string
}

// Clone returns a deep copy that shares no backing array with the receiver.
func (f FallbackConfig) Clone() FallbackConfig {
	cloned := f
	cloned.On = slices.Clone(f.On)
	cloned.Artifacts = slices.Clone(f.Artifacts)
	return cloned
}
