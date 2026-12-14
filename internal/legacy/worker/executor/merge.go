package executor

import (
	"context"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	nibspec "github.com/lonegunmanb/sofa/internal/spec"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
)

// MergeStatus classifies the outcome of ExecuteMergeCandidate.
type MergeStatus string

const (
	// MergeStatusSucceeded reports an integrated candidate.
	MergeStatusSucceeded MergeStatus = "succeeded"
	// MergeStatusReworkSource reports a candidate that must be reworked against its source.
	MergeStatusReworkSource MergeStatus = "rework_source"
)

// MergeCandidateRequest configures a single deterministic candidate rebase plus gatekeeper merge
// check. It is the domain extension of the substrate's merge task: the substrate owns the lease,
// the bundle and the outcome delivery, the executor owns the Git integration.
type MergeCandidateRequest struct {
	RunID         string
	MergeNodeAddr string
	Epoch         uint64
	RepoURL       string
	// BasedSource carries the resolved upstream ref; the legacy HCL attribute was removed in 045.
	BasedSource     string
	BaseSHA         string
	CandidateBranch string
	// CandidateCommitSHA is the publication-confirmed / control-plane-approved commit of
	// CandidateBranch. When set, the executor verifies the fetched branch tip equals it before any
	// integration work happens and integrates that exact object.
	CandidateCommitSHA string
	// Strategy selects the integration strategy (rebase, merge, squash); empty normalizes to rebase.
	Strategy         string
	Auth             AuthConfig
	Sandbox          sandboxspec.SandboxConfig
	Gatekeepers      []nibspec.GatekeeperConfig
	GitAdapter       GitAdapter
	SandboxEngine    sandboxruntime.Engine
	BundleDir        string
	ImportsDir       string
	HostOS           string
	TempRoot         string
	AllocatedDevices []sandboxspec.AllocatedDevice
	// LookupEnv resolves the environment references of an isolated adapter the executor has to
	// build itself because the substrate left GitAdapter nil.
	LookupEnv func(string) (string, bool)
}

// MergeCandidateResult captures the deterministic result of ExecuteMergeCandidate.
type MergeCandidateResult struct {
	Status            MergeStatus
	TargetBranch      string
	LatestTargetSHA   string
	MergedCommitSHA   string
	ConflictFiles     []string
	GatekeeperFailure *sandboxruntime.GatekeeperFailure
	FailureReport     string
}

// MergeExecutor runs one merge candidate. It is an optional domain extension: a host that does
// not register one leaves the merge route disabled.
type MergeExecutor interface {
	ExecuteMergeCandidate(ctx context.Context, req MergeCandidateRequest) (MergeCandidateResult, error)
}
