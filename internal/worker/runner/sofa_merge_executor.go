package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/sandbox"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/brand"
	"github.com/lonegunmanb/sofa/nib/model"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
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
	req MergeCandidateRequest,
) (MergeCandidateResult, error) {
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

// SofaMergeTaskPayload is the opaque sofa merge payload carried in TaskSpec.Payload.
type SofaMergeTaskPayload struct {
	Fence taskFence `json:"fence"`

	RunID              string                        `json:"run_id"`
	MergeNodeAddr      string                        `json:"merge_node_addr"`
	Epoch              uint64                        `json:"epoch"`
	RepoURL            string                        `json:"repo_url"`
	BasedSource        string                        `json:"based_source,omitempty"`
	BaseSHA            string                        `json:"base_sha,omitempty"`
	CandidateBranch    string                        `json:"candidate_branch"`
	CandidateCommitSHA string                        `json:"candidate_commit_sha,omitempty"`
	Strategy           string                        `json:"strategy,omitempty"`
	Auth               git.AuthConfig                `json:"auth"`
	Sandbox            sandboxspec.SandboxConfig     `json:"sandbox"`
	Gatekeepers        []workerspec.GatekeeperConfig `json:"gatekeepers,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	BundleDir          string                        `json:"bundle_dir,omitempty"`
	ImportsDir         string                        `json:"imports_dir,omitempty"`
	HostOS             string                        `json:"host_os,omitempty"`
	TempRoot           string                        `json:"temp_root,omitempty"`
	AllocatedDevices   []sandboxspec.AllocatedDevice `json:"allocated_devices,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
}

// NewSofaMergeTaskPayload builds an attempt payload from a merge candidate request.
func NewSofaMergeTaskPayload(task nibworker.AssignedTask, req MergeCandidateRequest) SofaMergeTaskPayload {
	return SofaMergeTaskPayload{
		Fence:              fenceForTask(task),
		RunID:              req.RunID,
		MergeNodeAddr:      req.MergeNodeAddr,
		Epoch:              req.Epoch,
		RepoURL:            req.RepoURL,
		BasedSource:        req.BasedSource,
		BaseSHA:            req.BaseSHA,
		CandidateBranch:    req.CandidateBranch,
		CandidateCommitSHA: req.CandidateCommitSHA,
		Strategy:           req.Strategy,
		Auth:               req.Auth,
		Sandbox:            req.Sandbox,
		Gatekeepers:        req.Gatekeepers,
		BundleDir:          req.BundleDir,
		ImportsDir:         req.ImportsDir,
		HostOS:             req.HostOS,
		TempRoot:           req.TempRoot,
		AllocatedDevices:   req.AllocatedDevices,
	}
}

// EncodeSofaMergeTaskPayload serializes a merge task payload.
func EncodeSofaMergeTaskPayload(payload SofaMergeTaskPayload) ([]byte, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode sofa merge payload: %w", err)
	}
	return data, nil
}

// DecodeSofaMergeTaskPayload decodes an opaque sofa merge payload.
func DecodeSofaMergeTaskPayload(raw []byte) (SofaMergeTaskPayload, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return SofaMergeTaskPayload{}, errors.New("sofa merge payload is required")
	}
	var payload SofaMergeTaskPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return SofaMergeTaskPayload{}, fmt.Errorf("decode sofa merge payload: %w", err)
	}
	return payload, nil
}

// SofaMergeTaskExecutor implements sofa.merge.v1 on the TaskExecutor SPI.
type SofaMergeTaskExecutor struct {
	GitAdapter    git.Adapter
	SandboxEngine sandboxruntime.Engine
	BlobStore     blob.Store
	Ledger        *git.Ledger
	LookupEnv     func(string) (string, bool)
}

// Execute runs one attempt-scoped merge candidate integration.
func (e *SofaMergeTaskExecutor) Execute(ctx context.Context, task nibworker.AssignedTask, rt nibworker.Runtime) (nibworker.Outcome, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	payload, err := DecodeSofaMergeTaskPayload(task.Spec.Payload)
	if err != nil {
		return failedExecutorOutcome("sofa merge payload", err)
	}
	if err := validateTaskFence(task, payload.Fence); err != nil {
		return failedExecutorOutcome("sofa merge fence", err)
	}
	if rt == nil {
		return failedExecutorOutcome("sofa merge runtime", errors.New("runtime is required"))
	}
	rpcPrep := rpcRunPreparationFor(e.SandboxEngine, rt)
	if rpcPrep.scratchDir != "" && strings.TrimSpace(payload.TempRoot) == "" {
		payload.TempRoot = rpcPrep.scratchDir
	}
	bundleDir, cleanupBundle, err := e.materializeBundle(ctx, task, payload, rt, rpcPrep.bundleTempRoot)
	if err != nil {
		return failedExecutorOutcome("sofa merge bundle", err)
	}
	if cleanupBundle != nil {
		defer cleanupBundle()
	}
	scope := newAttemptScope(task.Generation, task.Attempt).withOwnership(payload.RunID, payload.MergeNodeAddr)
	var secretAccess nibworker.SecretAccess
	if secretRuntime, ok := rt.(nibworker.SecretRuntime); ok && secretRuntime != nil {
		secretAccess = secretRuntime.Secrets()
	}
	lookup := &executorSecretLookup{secrets: secretAccess, override: e.LookupEnv}
	ledger := e.mergeLedger(payload)
	gitAdapter := e.mergeGitAdapter(lookup.gitLookup, scope, ledger, runtimePrepareGitAuth(rt))
	engine, cleanupEngine := e.mergeSandboxEngine(ctx, gitAdapter, rpcPrep)
	if cleanupEngine != nil {
		defer cleanupEngine()
	}
	result, runErr := ExecuteMergeCandidate(ctx, MergeCandidateRequest{
		RunID:              payload.RunID,
		MergeNodeAddr:      payload.MergeNodeAddr,
		Epoch:              payload.Epoch,
		RepoURL:            payload.RepoURL,
		BasedSource:        payload.BasedSource,
		BaseSHA:            payload.BaseSHA,
		CandidateBranch:    payload.CandidateBranch,
		CandidateCommitSHA: payload.CandidateCommitSHA,
		Strategy:           payload.Strategy,
		Auth:               payload.Auth,
		Sandbox:            payload.Sandbox,
		Gatekeepers:        payload.Gatekeepers,
		GitAdapter:         gitAdapter,
		Ledger:             ledger,
		AttemptScope:       &scope,
		SandboxEngine:      engine,
		BundleDir:          bundleDir,
		ImportsDir:         payload.ImportsDir,
		HostOS:             payload.HostOS,
		TempRoot:           payload.TempRoot,
		AllocatedDevices:   payload.AllocatedDevices,
		LookupEnv:          lookup.runtimeLookup,
	})
	return settleMergeRun(ctx, rt, payload, scope, result, runErr, secretAccess)
}

func (e *SofaMergeTaskExecutor) materializeBundle(
	ctx context.Context,
	task nibworker.AssignedTask,
	payload SofaMergeTaskPayload,
	rt nibworker.Runtime,
	tempRoot string,
) (string, func(), error) {
	store := e.BlobStore
	if store == nil && rt != nil && rt.Artifacts() != nil {
		store = runtimeBlobStore{artifacts: rt.Artifacts()}
	}
	bundleDir, _, cleanup, err := materializePlanBundle(ctx, task.Spec.Inputs, payload.BundleDir, store, tempRoot)
	if err != nil {
		return "", nil, err
	}
	return bundleDir, cleanup, nil
}

func (e *SofaMergeTaskExecutor) mergeLedger(payload SofaMergeTaskPayload) *git.Ledger {
	if e.Ledger != nil {
		return e.Ledger
	}
	var sources []git.SourceRef
	if source := strings.TrimSpace(payload.BasedSource); source != "" {
		sources = append(sources, git.SourceRef{URL: payload.RepoURL, Branch: source})
	}
	return git.NewLedger(sources...)
}

func (e *SofaMergeTaskExecutor) mergeGitAdapter(
	lookup func(string) (string, bool),
	scope attemptScope,
	ledger *git.Ledger,
	prepareAuth func(context.Context, string, git.AuthConfig) ([]string, error),
) git.Adapter {
	base := e.GitAdapter
	if base == nil {
		base = git.NewCLIAdapter(git.CLIAdapterOptions{
			LookupEnv:   lookup,
			PrepareAuth: prepareAuth,
			Ledger:      ledger,
		})
	}
	return &attemptScopedGitAdapter{inner: base, scope: scope}
}

func (e *SofaMergeTaskExecutor) mergeSandboxEngine(
	ctx context.Context,
	gitAdapter git.Adapter,
	prep rpcRunPreparation,
) (sandboxruntime.Engine, func()) {
	if e.SandboxEngine != nil {
		return e.SandboxEngine, nil
	}
	if prep.manager != nil {
		rpcEngine := newSandboxRPCEngine(prep.manager, gitAdapter, false, sandboxRPCEngineOptions{})
		return rpcEngine, combineRunCleanup(nil, rpcEngine, ctx)
	}
	container := sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{GitAdapter: gitAdapter, Brand: brand.DefaultSofa()})
	host := sandboxruntime.NewHostEngine(sandbox.ApplySofaHostEnvPolicy(sandboxruntime.HostEngineOptions{GitAdapter: gitAdapter}))
	return sandboxruntime.NewDispatchEngine(sandboxruntime.DispatchEngineOptions{Host: host, Container: container}), nil
}

type mergeDigestInput struct {
	Kind               string           `json:"kind"`
	TaskID             string           `json:"task_id"`
	Generation         uint64           `json:"generation"`
	Attempt            uint64           `json:"attempt"`
	Status             model.TaskStatus `json:"status"`
	MergeStatus        string           `json:"merge_status,omitempty"`
	TargetBranch       string           `json:"target_branch,omitempty"`
	LatestTargetSHA    string           `json:"latest_target_sha,omitempty"`
	MergedCommitSHA    string           `json:"merged_commit_sha,omitempty"`
	CandidateBranch    string           `json:"candidate_branch,omitempty"`
	CandidateCommitSHA string           `json:"candidate_commit_sha,omitempty"`
	ConflictFiles      []string         `json:"conflict_files,omitempty"`
	GatekeeperFailure  string           `json:"gatekeeper_failure,omitempty"`
	FailureReport      string           `json:"failure_report,omitempty"`
	Error              string           `json:"error,omitempty"`
}

func settleMergeRun(ctx context.Context, rt nibworker.Runtime, payload SofaMergeTaskPayload, scope attemptScope, result MergeCandidateResult, runErr error, secrets nibworker.SecretAccess) (nibworker.Outcome, error) {
	if ctx.Err() != nil {
		return nibworker.Outcome{}, ctx.Err()
	}
	status := model.TaskStatusFailed
	if runErr == nil && result.Status == MergeStatusSucceeded {
		status = model.TaskStatusSucceeded
	}
	input := mergeDigestFor(payload, scope, result, runErr, status, secrets)
	data, err := json.Marshal(input)
	if err != nil {
		data = []byte(fmt.Sprintf("%s|%s", status, input.TargetBranch))
	}
	digest := sha256Hex(data)
	if err := saveMergeCheckpoint(ctx, rt.Checkpoints(), payload, scope, data, digest); err != nil {
		status = model.TaskStatusFailed
		runErr = errors.Join(runErr, err)
	}
	emitMergeOutcome(ctx, rt.Events(), payload, scope, input, digest, status, secrets)
	outcome := nibworker.Outcome{
		Status:        status,
		OutcomeDigest: digest,
		FinishedAt:    time.Now().UTC(),
	}
	return outcome, runErr
}

func mergeDigestFor(payload SofaMergeTaskPayload, scope attemptScope, result MergeCandidateResult, runErr error, status model.TaskStatus, secrets nibworker.SecretAccess) mergeDigestInput {
	scrub := func(value string) string {
		return scrubStrictSecretMessage(secrets, value)
	}
	targetBranch := strings.TrimSpace(result.TargetBranch)
	if targetBranch == "" {
		targetBranch = git.CandidateBranchName(payload.RunID, payload.MergeNodeAddr, payload.Epoch)
	}
	gatekeeperFailure := ""
	if result.GatekeeperFailure != nil {
		gatekeeperFailure = formatGatekeeperFailurePrompt(result.GatekeeperFailure)
	}
	errorText := ""
	if runErr != nil {
		errorText = runErr.Error()
	}
	return mergeDigestInput{
		Kind:               "sofa.merge.outcome",
		TaskID:             scrub(payload.Fence.TaskID),
		Generation:         scope.generation,
		Attempt:            scope.attempt,
		Status:             status,
		MergeStatus:        string(result.Status),
		TargetBranch:       scrub(scope.scopeOwnedBranch(payload.RunID, payload.MergeNodeAddr, targetBranch)),
		LatestTargetSHA:    scrub(result.LatestTargetSHA),
		MergedCommitSHA:    scrub(result.MergedCommitSHA),
		CandidateBranch:    scrub(scope.scopeOwnedBranch(payload.RunID, payload.MergeNodeAddr, payload.CandidateBranch)),
		CandidateCommitSHA: scrub(payload.CandidateCommitSHA),
		ConflictFiles:      scrubStrictStrings(secrets, result.ConflictFiles),
		GatekeeperFailure:  scrub(gatekeeperFailure),
		FailureReport:      scrub(result.FailureReport),
		Error:              scrub(errorText),
	}
}

func saveMergeCheckpoint(ctx context.Context, store nibworker.CheckpointStore, payload SofaMergeTaskPayload, scope attemptScope, data []byte, digest string) error {
	if store == nil {
		return nil
	}
	runSegment := sanitizePathSegment(payload.RunID, "run")
	nodeSegment := sanitizePathSegment(payload.MergeNodeAddr, "merge")
	blobKey := scope.scopeBlobKey(fmt.Sprintf("runs/%s/checkpoints/%s/merge.json", runSegment, nodeSegment))
	if _, err := store.Save(ctx, nibworker.Checkpoint{
		Seq:           0,
		OutcomeDigest: digest,
		BlobKey:       blobKey,
		Data:          append([]byte(nil), data...),
		SavedAt:       time.Now().UTC(),
	}); err != nil {
		return fmt.Errorf("sofa executor: save merge checkpoint: %w", err)
	}
	return nil
}

type mergeOutcomeEvent struct {
	Kind            string           `json:"kind"`
	TaskID          string           `json:"task_id"`
	Generation      uint64           `json:"generation"`
	Attempt         uint64           `json:"attempt"`
	Status          model.TaskStatus `json:"status"`
	MergeStatus     string           `json:"merge_status,omitempty"`
	TargetBranch    string           `json:"target_branch,omitempty"`
	LatestTargetSHA string           `json:"latest_target_sha,omitempty"`
	MergedCommitSHA string           `json:"merged_commit_sha,omitempty"`
	CandidateBranch string           `json:"candidate_branch,omitempty"`
	ConflictFiles   []string         `json:"conflict_files,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Gatekeeper      string           `json:"gatekeeper_failure,omitempty"`
	FailureReport   string           `json:"failure_report,omitempty"`
	Error           string           `json:"error,omitempty"`
	OutcomeDigest   string           `json:"outcome_digest"`
	FinishedAt      time.Time        `json:"finished_at"`
}

func emitMergeOutcome(ctx context.Context, sink nibworker.EventSink, payload SofaMergeTaskPayload, scope attemptScope, input mergeDigestInput, digest string, status model.TaskStatus, secrets nibworker.SecretAccess) {
	if sink == nil {
		return
	}
	event := mergeOutcomeEvent{
		Kind:            "sofa.merge.outcome",
		TaskID:          input.TaskID,
		Generation:      scope.generation,
		Attempt:         scope.attempt,
		Status:          status,
		MergeStatus:     input.MergeStatus,
		TargetBranch:    input.TargetBranch,
		LatestTargetSHA: input.LatestTargetSHA,
		MergedCommitSHA: input.MergedCommitSHA,
		CandidateBranch: input.CandidateBranch,
		ConflictFiles:   input.ConflictFiles,
		Gatekeeper:      input.GatekeeperFailure,
		FailureReport:   input.FailureReport,
		Error:           input.Error,
		OutcomeDigest:   scrubStrictSecretMessage(secrets, digest),
		FinishedAt:      time.Now().UTC(),
	}
	data, err := json.Marshal(event)
	if err != nil {
		return
	}
	_ = sink.Emit(ctx, nibworker.Event{Type: "sofa.merge.outcome", Payload: data, CreatedAt: time.Now().UTC()})
}
