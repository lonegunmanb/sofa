package executor

import "github.com/lonegunmanb/sofa/internal/git"

// AuthConfig is a deprecated alias for git.AuthConfig.
type AuthConfig = git.AuthConfig

// RebaseOutcome is a deprecated alias for git.RebaseOutcome.
type RebaseOutcome = git.RebaseOutcome

// MergeStrategy is a deprecated alias for git.MergeStrategy.
type MergeStrategy = git.MergeStrategy

const (
	StrategyRebase = git.StrategyRebase
	StrategyMerge  = git.StrategyMerge
	StrategySquash = git.StrategySquash
)

// NormalizeMergeStrategy canonicalizes a declared strategy.
var NormalizeMergeStrategy = git.NormalizeMergeStrategy

// GitAdapter is a deprecated alias for git.GitAdapter.
type GitAdapter = git.GitAdapter
