// Package spec keeps the software-engineering Git branch primitives that stay in
// sofa and re-exports the domain-agnostic HCL validation primitives that moved to
// the nib substrate.
//
// Deprecated: every re-exported symbol below is a real Go type alias or a plain
// constant / variable / function forward to
// github.com/lonegunmanb/sofa/nib/spec. New code must import nib/spec directly;
// slice 191 deletes these re-exports. BranchRef / UpstreamSpec and their helpers
// are sofa-specific and remain declared in this package.
package spec

import (
	nibspec "github.com/lonegunmanb/sofa/nib/spec"
)

// MaxTaintsPerEntity bounds both a worker's taint set and a task's toleration set.
const MaxTaintsPerEntity = nibspec.MaxTaintsPerEntity

// TaintTokenPattern is the frozen taint/toleration token grammar.
var TaintTokenPattern = nibspec.TaintTokenPattern

// DefaultMaxProtocolAttempts is the generic session protocol-attempt budget.
const DefaultMaxProtocolAttempts = nibspec.DefaultMaxProtocolAttempts

// Gitignore action names shared by host-side editors and protocol tools.
const (
	GitignoreActionRead   = nibspec.GitignoreActionRead
	GitignoreActionAdd    = nibspec.GitignoreActionAdd
	GitignoreActionRemove = nibspec.GitignoreActionRemove
)

type (
	// Issue describes a structured validation failure returned by a tool invocation.
	Issue = nibspec.Issue
	// ToolResponse is the standard typed envelope returned by Go tool invocations.
	ToolResponse[T any] = nibspec.ToolResponse[T] //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	// ChangedPath describes one changed entry reported by git status.
	ChangedPath = nibspec.ChangedPath
	// FallbackConfig is the resolved form of one worker fallback block.
	FallbackConfig = nibspec.FallbackConfig
	// GatekeeperConfig is the fully resolved form of one gatekeeper block.
	GatekeeperConfig = nibspec.GatekeeperConfig
	// GitignoreReadResult is the host-side view of a workspace .gitignore.
	GitignoreReadResult = nibspec.GitignoreReadResult
	// GitignoreUpdateResult describes one .gitignore mutation.
	GitignoreUpdateResult = nibspec.GitignoreUpdateResult //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
)

// NormalizeTaintSet validates, dedupes, and sorts a taint/toleration set ascending.
func NormalizeTaintSet(tokens []string) ([]string, error) {
	return nibspec.NormalizeTaintSet(tokens)
}

// ValidateTaintToken validates one taint/toleration token.
func ValidateTaintToken(raw string) error { return nibspec.ValidateTaintToken(raw) }

// NormalizeTaints validates, dedupes, and sorts a taint set ascending.
func NormalizeTaints(tokens []string) ([]string, error) { return nibspec.NormalizeTaints(tokens) }

// ToleratesAll reports whether the worker taints are all tolerated.
func ToleratesAll(taskTolerations, workerTaints []string) bool {
	return nibspec.ToleratesAll(taskTolerations, workerTaints)
}
