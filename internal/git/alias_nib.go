package git

import (
	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
)

// The Git boundary moved into the nib Worker executor SPI so the daemon can consume it without
// importing this package. The aliases below keep every existing caller compiling while the
// substrate import rewrite lands (cleaned up in slice 191).

// Deprecated: use nibexecutor.AuthConfig instead.
type AuthConfig = nibexecutor.AuthConfig

// Deprecated: use nibexecutor.RebaseOutcome instead.
type RebaseOutcome = nibexecutor.RebaseOutcome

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

// Deprecated: use nibexecutor.NormalizeMergeStrategy instead.
var NormalizeMergeStrategy = nibexecutor.NormalizeMergeStrategy

// Deprecated: use nibexecutor.GitAdapter instead.
type Adapter = nibexecutor.GitAdapter
