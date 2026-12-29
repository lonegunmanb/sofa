package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	goruntime "runtime"
	"strings"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/nib/brand"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
)

// ExecuteMergeCandidate performs deterministic candidate integration onto targetBranch using the
// requested strategy (rebase, merge, or squash), optional container gatekeeper verification, and
// lease-protected target branch advancement.
func ExecuteMergeCandidate(ctx context.Context, req MergeCandidateRequest) (MergeCandidateResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	expectedCandidateSHA, err := validateMergeCandidateRequest(ctx, req)
	if err != nil {
		return MergeCandidateResult{}, err
	}
	// Every merge node targets the Run-exclusive managed branch (056b removed merge.target_branch).
	targetBranch, err := scopedMergeTargetBranch(req)
	if err != nil {
		return MergeCandidateResult{}, err
	}
	if err := prepareMergeTarget(ctx, req, targetBranch); err != nil {
		return MergeCandidateResult{}, err
	}
	engine := mergeSandboxEngine(req)
	hostOS := mergeHostOS(req)
	tempWorkDir, err := os.MkdirTemp(req.TempRoot, "sofa-merge-work-*")
	if err != nil {
		return MergeCandidateResult{}, fmt.Errorf("create merge work dir: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(tempWorkDir)
	}()

	strategy := git.NormalizeMergeStrategy(req.Strategy)
	rebaseOut, err := integrateMergeCandidate(ctx, req, targetBranch, expectedCandidateSHA, strategy, tempWorkDir)
	if err != nil {
		return MergeCandidateResult{}, err
	}
	if rebaseOut.Conflicted {
		return MergeCandidateResult{
			Status:          MergeStatusReworkSource,
			TargetBranch:    targetBranch,
			LatestTargetSHA: rebaseOut.TargetSHA,
			ConflictFiles:   append([]string(nil), rebaseOut.ConflictFiles...),
			FailureReport:   rebaseOut.Details,
		}, nil
	}

	if len(req.Gatekeepers) > 0 {
		outcome, err := runMergeGatekeepers(ctx, req, engine, hostOS, targetBranch, rebaseOut, tempWorkDir)
		if err != nil || outcome != nil {
			if outcome != nil {
				return *outcome, nil
			}
			return MergeCandidateResult{}, err
		}
	}

	if err := req.GitAdapter.PushCommit(ctx, tempWorkDir, req.RepoURL, targetBranch, rebaseOut.RebasedSHA, rebaseOut.TargetSHA, req.Auth); err != nil {
		return MergeCandidateResult{}, fmt.Errorf("advance target branch %q: %w", targetBranch, err)
	}

	return MergeCandidateResult{
		Status:          MergeStatusSucceeded,
		TargetBranch:    targetBranch,
		LatestTargetSHA: rebaseOut.RebasedSHA,
		MergedCommitSHA: rebaseOut.RebasedSHA,
	}, nil
}

func scopedMergeTargetBranch(req MergeCandidateRequest) (string, error) {
	targetBranch := git.WorkBranchName(req.RunID, req.MergeNodeAddr)
	if req.AttemptScope == nil {
		return targetBranch, nil
	}
	// Attempt-scoped merge targets live in the candidate namespace so they can never
	// collide with the shared sofa/work/<run>/<node> ref (Git D/F lock). RunActor
	// promotes the final integrated commit to the shared work ref after merge success.
	return req.AttemptScope.scopeOwnedBranchWrite(req.RunID, req.MergeNodeAddr, git.CandidateBranchName(req.RunID, req.MergeNodeAddr, req.Epoch))
}

func prepareMergeTarget(ctx context.Context, req MergeCandidateRequest, targetBranch string) error {
	// Probe whether targetBranch already exists on remote without relying on error string parsing.
	existingTip, _, err := req.GitAdapter.BranchContainsSHA(ctx, req.RepoURL, targetBranch, strings.Repeat("0", 40), req.Auth)
	if err != nil {
		return fmt.Errorf("inspect target branch %q: %w", targetBranch, err)
	}
	resolver := &mergeBaseResolver{ctx: ctx, req: req, existingTip: existingTip, baseSHA: strings.TrimSpace(req.BaseSHA)}
	if err := ensureMergeTargetRegistered(ctx, req, targetBranch, resolver); err != nil {
		return err
	}
	if existingTip == "" {
		return initializeMergeTarget(ctx, req, targetBranch, resolver)
	}
	return nil
}

func mergeSandboxEngine(req MergeCandidateRequest) sandboxruntime.Engine {
	if req.SandboxEngine != nil {
		return req.SandboxEngine
	}
	return sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{GitAdapter: req.GitAdapter, Brand: brand.DefaultSofa()})
}

func mergeHostOS(req MergeCandidateRequest) string {
	if hostOS := strings.TrimSpace(req.HostOS); hostOS != "" {
		return hostOS
	}
	return goruntime.GOOS
}

func validateMergeCandidateRequest(ctx context.Context, req MergeCandidateRequest) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if strings.TrimSpace(req.RunID) == "" {
		return "", errors.New("merge candidate: run_id is required")
	}
	if strings.TrimSpace(req.MergeNodeAddr) == "" {
		return "", errors.New("merge candidate: merge_node_addr is required")
	}
	if req.Epoch == 0 {
		return "", errors.New("merge candidate: epoch must be > 0")
	}
	if strings.TrimSpace(req.RepoURL) == "" {
		return "", errors.New("merge candidate: repo_url is required")
	}
	if strings.TrimSpace(req.CandidateBranch) == "" {
		return "", errors.New("merge candidate: candidate_branch is required")
	}
	expectedCandidateSHA := strings.TrimSpace(req.CandidateCommitSHA)
	if expectedCandidateSHA != "" && !git.IsValidCommitSHA(expectedCandidateSHA) {
		return "", fmt.Errorf("merge candidate: candidate_commit_sha %q is invalid", req.CandidateCommitSHA)
	}
	if req.GitAdapter == nil {
		return "", errors.New("merge candidate: git_adapter is required")
	}
	return expectedCandidateSHA, nil
}

type mergeBaseResolver struct {
	ctx         context.Context
	req         MergeCandidateRequest
	existingTip string
	baseSHA     string
}

func (r *mergeBaseResolver) resolve() (string, error) {
	if r.baseSHA != "" {
		return r.baseSHA, nil
	}
	if strings.TrimSpace(r.req.BasedSource) != "" {
		resolved, err := r.req.GitAdapter.ResolveBranchSHA(r.ctx, r.req.RepoURL, r.req.BasedSource, r.req.Auth)
		if err != nil {
			return "", err
		}
		r.baseSHA = resolved
		return r.baseSHA, nil
	}
	if r.existingTip != "" {
		r.baseSHA = r.existingTip
		return r.baseSHA, nil
	}
	return "", errors.New("merge candidate: base_sha or the resolved upstream ref is required to initialize target branch")
}

func ensureMergeTargetRegistered(ctx context.Context, req MergeCandidateRequest, targetBranch string, resolver *mergeBaseResolver) error {
	if req.Ledger == nil {
		return nil
	}
	pinBaseSHA, err := resolver.resolve()
	if err != nil {
		return err
	}
	// Always pass through Register so an existing conflicting ownership or
	// pinned base is rejected before any target branch is created or advanced.
	return req.Ledger.Register(req.RepoURL, targetBranch, pinBaseSHA, git.KindMergeBranch, req.MergeNodeAddr, req.Epoch)
}

func initializeMergeTarget(ctx context.Context, req MergeCandidateRequest, targetBranch string, resolver *mergeBaseResolver) error {
	pinBaseSHA, err := resolver.resolve()
	if err != nil {
		return err
	}
	sourceBranch := strings.TrimSpace(req.BasedSource)
	if sourceBranch == "" {
		return errors.New("merge candidate: the resolved upstream ref is required to initialize missing target branch")
	}
	initDir, err := os.MkdirTemp(req.TempRoot, "sofa-merge-init-*")
	if err != nil {
		return fmt.Errorf("create merge init dir: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(initDir)
	}()
	if err := req.GitAdapter.PrepareWorkspace(ctx, req.RepoURL, sourceBranch, pinBaseSHA, initDir, req.Auth); err != nil {
		return fmt.Errorf("prepare initial target workspace: %w", err)
	}
	if err := req.GitAdapter.PushCommit(ctx, initDir, req.RepoURL, targetBranch, pinBaseSHA, "", req.Auth); err != nil {
		return fmt.Errorf("initialize target branch %q: %w", targetBranch, err)
	}
	return nil
}

func integrateMergeCandidate(
	ctx context.Context,
	req MergeCandidateRequest,
	targetBranch, expectedCandidateSHA string, strategy git.MergeStrategy, tempWorkDir string,
) (git.RebaseOutcome, error) {
	var rebaseOut git.RebaseOutcome
	var err error
	if expectedCandidateSHA != "" {
		rebaseOut, err = integrateExpectedCandidate(ctx, req, targetBranch, expectedCandidateSHA, strategy, tempWorkDir)
	} else {
		rebaseOut, err = req.GitAdapter.IntegrateCandidate(ctx, req.RepoURL, targetBranch, req.CandidateBranch, req.CandidateCommitSHA, strategy, tempWorkDir, req.Auth)
	}
	if err != nil {
		var mismatch *git.CandidateVersionMismatchError
		if errors.As(err, &mismatch) {
			return git.RebaseOutcome{}, fmt.Errorf("merge candidate version mismatch: expected %s, actual %s", mismatch.Expected, mismatch.Actual)
		}
		return git.RebaseOutcome{}, fmt.Errorf("integrate candidate %q onto %q with strategy %q: %w", req.CandidateBranch, targetBranch, strategy, err)
	}
	return rebaseOut, nil
}

func integrateExpectedCandidate(
	ctx context.Context,
	req MergeCandidateRequest,
	targetBranch, expectedCandidateSHA string, strategy git.MergeStrategy, tempWorkDir string,
) (git.RebaseOutcome, error) {
	if integrator, ok := req.GitAdapter.(git.ExpectedVersionIntegrator); ok {
		return integrator.IntegrateCandidateAt(ctx, req.RepoURL, targetBranch, req.CandidateBranch, expectedCandidateSHA, strategy, tempWorkDir, req.Auth)
	}
	head, contains, err := req.GitAdapter.BranchContainsSHA(ctx, req.RepoURL, req.CandidateBranch, expectedCandidateSHA, req.Auth)
	if err != nil {
		return git.RebaseOutcome{}, err
	}
	if !contains || !strings.EqualFold(head, expectedCandidateSHA) {
		return git.RebaseOutcome{}, &git.CandidateVersionMismatchError{Expected: expectedCandidateSHA, Actual: head}
	}
	return req.GitAdapter.IntegrateCandidate(ctx, req.RepoURL, targetBranch, req.CandidateBranch, expectedCandidateSHA, strategy, tempWorkDir, req.Auth)
}

func runMergeGatekeepers(
	ctx context.Context,
	req MergeCandidateRequest,
	engine sandboxruntime.Engine,
	hostOS, targetBranch string,
	rebaseOut git.RebaseOutcome,
	tempWorkDir string,
) (*MergeCandidateResult, error) {
	nestingEnv, err := materializeContainerNestingEnv(req.Sandbox.ContainerNesting, req.LookupEnv)
	if err != nil {
		return nil, err
	}
	gkFailure, err := RunGatekeepers(ctx, engine, GatekeeperRunSpec{
		Sandbox:          req.Sandbox,
		HostWorkspaceDir: tempWorkDir,
		BundleDir:        req.BundleDir,
		ImportsDir:       req.ImportsDir,
		HostOS:           hostOS,
		NestingEnv:       nestingEnv,
		AllocatedDevices: req.AllocatedDevices,
	}, req.Gatekeepers)
	if err != nil {
		return nil, fmt.Errorf("run merge gatekeepers: %w", err)
	}
	if gkFailure == nil {
		return nil, nil
	}
	return &MergeCandidateResult{
		Status:            MergeStatusReworkSource,
		TargetBranch:      targetBranch,
		LatestTargetSHA:   rebaseOut.TargetSHA,
		GatekeeperFailure: gkFailure,
		FailureReport:     formatGatekeeperFailurePrompt(gkFailure),
	}, nil
}
