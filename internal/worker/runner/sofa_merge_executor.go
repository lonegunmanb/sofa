package runner

import (
	"context"

	"github.com/lonegunmanb/sofa/internal/git"
	nibexecutor "github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
)

// SofaMergeExecutor adapts ExecuteMergeCandidate to the substrate MergeExecutor SPI. It is the sofa
// Git-integration extension: a host that does not register it simply leaves the merge route
// disabled.
type SofaMergeExecutor struct{}

// NewSofaMergeExecutor returns the sofa merge executor adapter.
func NewSofaMergeExecutor() *SofaMergeExecutor {
	return &SofaMergeExecutor{}
}

// ExecuteMergeCandidate runs one deterministic candidate rebase plus gatekeeper merge check.
func (e *SofaMergeExecutor) ExecuteMergeCandidate(
	ctx context.Context,
	req nibexecutor.MergeCandidateRequest,
) (nibexecutor.MergeCandidateResult, error) {
	gitAdapter := req.GitAdapter
	if gitAdapter == nil {
		lookupEnv := req.LookupEnv
		if lookupEnv == nil {
			lookupEnv = func(string) (string, bool) { return "", false }
		}
		gitAdapter = git.NewCLIAdapter(git.CLIAdapterOptions{LookupEnv: lookupEnv})
	}
	return ExecuteMergeCandidate(ctx, MergeCandidateRequest{
		RunID:              req.RunID,
		MergeNodeAddr:      req.MergeNodeAddr,
		Epoch:              req.Epoch,
		RepoURL:            req.RepoURL,
		BasedSource:        req.BasedSource,
		BaseSHA:            req.BaseSHA,
		CandidateBranch:    req.CandidateBranch,
		CandidateCommitSHA: req.CandidateCommitSHA,
		Strategy:           string(git.NormalizeMergeStrategy(req.Strategy)),
		Auth:               req.Auth,
		Sandbox:            req.Sandbox,
		Gatekeepers:        req.Gatekeepers,
		GitAdapter:         gitAdapter,
		SandboxEngine:      req.SandboxEngine,
		BundleDir:          req.BundleDir,
		ImportsDir:         req.ImportsDir,
		HostOS:             req.HostOS,
		TempRoot:           req.TempRoot,
		AllocatedDevices:   req.AllocatedDevices,
		LookupEnv:          req.LookupEnv,
	})
}
