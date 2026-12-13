package git

import (
	nibexecutor "github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
)

// The Git boundary moved into the nib Worker executor SPI so the daemon can consume it without
// importing this package. The aliases below keep every existing caller compiling while the
// substrate import rewrite lands (cleaned up in slice 191).

// AuthConfig is a deprecated alias for nibexecutor.AuthConfig.
//
// Deprecated: use nibexecutor.AuthConfig instead.
type AuthConfig = nibexecutor.AuthConfig

// RebaseOutcome is a deprecated alias for nibexecutor.RebaseOutcome.
//
// Deprecated: use nibexecutor.RebaseOutcome instead.
type RebaseOutcome = nibexecutor.RebaseOutcome

// MergeStrategy is a deprecated alias for nibexecutor.MergeStrategy.
//
// Deprecated: use nibexecutor.MergeStrategy instead.
type MergeStrategy = nibexecutor.MergeStrategy

const (
	// Deprecated: use nibexecutor.StrategyRebase instead.
	StrategyRebase = nibexecutor.StrategyRebase
	// Deprecated: use nibexecutor.StrategyMerge instead.
	StrategyMerge = nibexecutor.StrategyMerge
	// Deprecated: use nibexecutor.StrategySquash instead.
	StrategySquash = nibexecutor.StrategySquash
)

// NormalizeMergeStrategy canonicalizes a merge strategy string.
//
// Deprecated: use nibexecutor.NormalizeMergeStrategy instead.
var NormalizeMergeStrategy = nibexecutor.NormalizeMergeStrategy

// Adapter defines host Git operations without persistent credentials or shared bare caches.
//
// Deprecated: use nibexecutor.GitAdapter instead.
type Adapter = nibexecutor.GitAdapter
