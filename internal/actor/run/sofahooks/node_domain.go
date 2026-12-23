// Package sofahooks implements sofa's domain hooks and domain projections for the substrate
// NodeActor. Keeping them in their own package is what lets `internal/actor/node` stay free of
// sofa-only Git, worker-runner and worker-spec types.
package sofahooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/zclconf/go-cty/cty"
)

// Hooks is sofa's implementation of the substrate's node seams: the state-transition hooks
// (`NodeHooks`) and the ref-naming/worker-plan projection domain (`NodeDomain`).
type Hooks struct{}

// New returns sofa's node hooks.
func New() *Hooks { return &Hooks{} }

var (
	_ run.NodeHooks  = (*Hooks)(nil)
	_ run.NodeDomain = (*Hooks)(nil)
)

// ValidateStart vets a node start request: revision fields must be pushable commit SHAs.
func (h *Hooks) ValidateStart(ctx context.Context, req run.StartNodeRequest) error {
	if req.CommitSHA != "" && !git.IsValidCommitSHA(req.CommitSHA) {
		return run.NewDomainError(run.ErrorCodeInvalidRevision,
			fmt.Errorf("%w: commit_sha %q", run.ErrInvalidRevision, req.CommitSHA))
	}
	if req.BaseSHA != "" && !git.IsValidCommitSHA(req.BaseSHA) {
		return run.NewDomainError(run.ErrorCodeInvalidRevision,
			fmt.Errorf("%w: base_sha %q", run.ErrInvalidRevision, req.BaseSHA))
	}
	if req.Ref != nil {
		return h.ValidateRefRegistration(ctx, *req.Ref)
	}
	return nil
}

// ValidateCheckpoint vets the initial revision of one checkpoint write.
func (h *Hooks) ValidateCheckpoint(_ context.Context, _ uint64, ref run.CheckpointRef) error {
	if !git.IsValidCommitSHA(ref.Revision) {
		return run.NewDomainError(run.ErrorCodeInvalidRevision,
			fmt.Errorf("%w: initial_sha %s", run.ErrInvalidRevision, ref.Revision))
	}
	return nil
}

// ValidatePublish vets the final revision of one terminal publication.
func (h *Hooks) ValidatePublish(_ context.Context, _ uint64, pub run.PublishPayload) error {
	if !git.IsValidCommitSHA(pub.Ref.Revision) {
		return run.NewDomainError(run.ErrorCodeInvalidRevision,
			fmt.Errorf("%w: final_sha %s", run.ErrInvalidRevision, pub.Ref.Revision))
	}
	return nil
}

// BuildStartDomainPayload hands the opaque worker plan back to the worker daemon verbatim.
func (h *Hooks) BuildStartDomainPayload(_ context.Context, state run.NodeState) (json.RawMessage, error) {
	if len(strings.TrimSpace(string(state.WorkerPlan))) == 0 {
		return json.RawMessage("{}"), nil
	}
	if !json.Valid(state.WorkerPlan) {
		return nil, errors.New("node: worker plan is not valid JSON")
	}
	return json.RawMessage(state.WorkerPlan), nil
}

// NormalizeRef canonicalizes a Git ref name.
func (h *Hooks) NormalizeRef(name string) (string, error) { return git.NormalizeBranchName(name) }

// ValidRevision reports whether rev is a 40-character lowercase hex commit SHA.
func (h *Hooks) ValidRevision(rev string) bool { return git.IsValidCommitSHA(rev) }

// IsCandidateRef reports whether name lives in the candidate publication namespace.
func (h *Hooks) IsCandidateRef(name string) bool { return git.IsCandidateBranch(name) }

// OwnedRef returns the deterministic ref name a node owns for the given kind and epoch.
func (h *Hooks) OwnedRef(kind run.RefKind, runID, nodeAddr string, epoch uint64) (string, error) {
	switch kind {
	case run.RefKindWork:
		return git.WorkBranchName(runID, nodeAddr), nil
	case run.RefKindCandidate:
		return git.CandidateBranchName(runID, nodeAddr, epoch), nil
	case run.RefKindCheckpoint:
		return git.CheckpointBranchName(runID, nodeAddr, epoch), nil
	default:
		return "", fmt.Errorf("unsupported branch kind %q", kind)
	}
}

// NormalizeRepoURL canonicalizes a repository URL for ownership comparison.
func (h *Hooks) NormalizeRepoURL(repoURL string) string { return git.NormalizeRepoURL(repoURL) }

// ValidateRefRegistration enforces the Run ledger's protected-source and ownership invariants.
func (h *Hooks) ValidateRefRegistration(_ context.Context, reg run.RefRegistration) error {
	sources := make([]git.SourceRef, 0, len(reg.ProtectedSources))
	for _, src := range reg.ProtectedSources {
		sources = append(sources, git.SourceRef{URL: src.URL, Branch: src.Branch})
	}
	err := git.NewLedger(sources...).Register(reg.RepoURL, reg.Name, reg.Revision, toGitKind(reg.Kind), reg.NodeAddr, reg.Epoch)
	if err == nil {
		return nil
	}
	return mapRefErr(err)
}

// ResetLedgerState clears the one-shot arbitration flags of a persisted sofa QC ledger snapshot
// on a same-base rework. Corrupt snapshots surface the validation error so the substrate keeps the
// original bytes byte-identical, exactly as it did before the nib extraction.
func (h *Hooks) ResetLedgerState(raw []byte) ([]byte, error) {
	return session.ClearQCLedgerArbitrationState(raw)
}

// mapRefErr classifies a ledger failure into the substrate's wire error code while keeping the
// ledger's original diagnostic text.
func mapRefErr(err error) error {
	switch {
	case errors.Is(err, git.ErrProtectedSourceBranch):
		return run.NewDomainError(run.ErrorCodeProtectedSourceRef, err)
	case errors.Is(err, git.ErrBranchOwnershipConflict):
		return run.NewDomainError(run.ErrorCodeRefOwnershipConflict, err)
	case errors.Is(err, git.ErrInvalidBaseSHA):
		return run.NewDomainError(run.ErrorCodeInvalidRevision, err)
	default:
		return run.NewDomainError(run.ErrorCodeRefRegistrationFailed, err)
	}
}

// toGitKind maps the substrate's ref classification onto the Git ledger's branch kinds.
func toGitKind(kind run.RefKind) git.BranchKind {
	switch kind {
	case run.RefKindWork:
		return git.KindWorkBranch
	case run.RefKindCheckpoint:
		return git.KindCheckpointBranch
	case run.RefKindMerge:
		return git.KindMergeBranch
	case run.RefKindCandidate:
		return git.KindCandidateBranch
	case run.RefKindBase:
		return git.KindBaseBranch
	default:
		return git.BranchKind(kind)
	}
}

// decodePlan decodes the opaque worker plan the substrate stores.
func decodePlan(plan json.RawMessage) (workerspec.Config, bool) {
	if len(strings.TrimSpace(string(plan))) == 0 {
		return workerspec.Config{}, false
	}
	var cfg workerspec.Config
	if err := json.Unmarshal(plan, &cfg); err != nil {
		return workerspec.Config{}, false
	}
	return cfg, true
}

// WorkerPlanEmpty reports whether the plan carries no effective worker configuration.
func (h *Hooks) WorkerPlanEmpty(plan json.RawMessage) bool {
	cfg, ok := decodePlan(plan)
	if !ok {
		return true
	}
	return isZeroWorkerConfig(cfg)
}

// isZeroWorkerConfig mirrors the historical node-side emptiness probe: every scalar field unset,
// no list membership, and no qc block.
func isZeroWorkerConfig(w workerspec.Config) bool {
	return w.Model == "" &&
		w.Profile == "" &&
		w.ReasoningEffort == "" &&
		w.Permission == "" &&
		w.Sandbox == cty.NilVal &&
		w.Harness == cty.NilVal &&
		w.SystemPrompt == cty.NilVal &&
		w.Prompt == cty.NilVal &&
		len(w.WritablePaths) == 0 &&
		len(w.Artifacts) == 0 &&
		len(w.Fallbacks) == 0 &&
		len(w.Tolerations) == 0 &&
		w.QC == nil
}

// ClassifyError maps a git or node seam error onto NodeActor's wire error code, so a collaborator
// that returns a raw host error never degrades into the generic invalid-input code.
func (h *Hooks) ClassifyError(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, git.ErrInvalidBaseSHA), errors.Is(err, run.ErrInvalidRevision):
		return run.ErrorCodeInvalidRevision
	case errors.Is(err, git.ErrProtectedSourceBranch), errors.Is(err, run.ErrProtectedSourceRef):
		return run.ErrorCodeProtectedSourceRef
	case errors.Is(err, git.ErrBranchOwnershipConflict), errors.Is(err, run.ErrRefOwnershipConflict):
		return run.ErrorCodeRefOwnershipConflict
	}
	return ""
}

// PromptSensitive reports whether the planned prompts carry sensitivity marks.
func (h *Hooks) PromptSensitive(plan json.RawMessage) (bool, bool) {
	cfg, ok := decodePlan(plan)
	if !ok {
		return false, false
	}
	return hasSensitiveMark(cfg.SystemPrompt), hasSensitiveMark(cfg.Prompt)
}

// RequiresHostSandbox reports whether the selected sandbox runs directly on the host.
func (h *Hooks) RequiresHostSandbox(catalog map[string]sandboxspec.SandboxConfig, plan json.RawMessage) bool {
	cfg, ok := decodePlan(plan)
	if !ok {
		return false
	}
	addr := workerspec.BlockAddress(cfg.Sandbox)
	if addr == "" {
		return false
	}
	sandbox, ok := catalog[addr]
	if !ok {
		return false
	}
	return strings.TrimSpace(sandbox.Runtime) == sandboxspec.HostRuntime
}

// SandboxDemand resolves the selected sandbox's scheduler demand.
func (h *Hooks) SandboxDemand(catalog map[string]sandboxspec.SandboxConfig, plan json.RawMessage) sandboxspec.SchedulerDemand {
	cfg, ok := decodePlan(plan)
	if !ok {
		return sandboxspec.DefaultSchedulerDemand()
	}
	addr := workerspec.BlockAddress(cfg.Sandbox)
	if addr == "" {
		return sandboxspec.DefaultSchedulerDemand()
	}
	sandbox, ok := catalog[addr]
	if !ok {
		return sandboxspec.DefaultSchedulerDemand()
	}
	return sandboxspec.SchedulerDemandFor(sandbox)
}

// Tolerations projects the plan's dynamically evaluated worker taints tolerations.
func (h *Hooks) Tolerations(plan json.RawMessage) []string {
	cfg, ok := decodePlan(plan)
	if !ok {
		return nil
	}
	if len(cfg.Tolerations) == 0 {
		return nil
	}
	return append([]string(nil), cfg.Tolerations...)
}

// WorkerConfigSummary projects the sanitized configuration summary of a dispatch.
func (h *Hooks) WorkerConfigSummary(dispatch *run.DispatchSpec) *run.WorkerConfigSummary {
	if dispatch == nil {
		return nil
	}
	cfg, ok := decodePlan(dispatch.Worker)
	if !ok {
		cfg = workerspec.Config{}
	}
	return BuildWorkerConfigSummary(
		"dispatch",
		cfg,
		dispatch.Sandboxes,
		dispatch.Harnesses,
		dispatch.ModelProviders,
		WithRequiredArch(dispatch.RequiredArch),
		WithPromptFallbacks(dispatch.SystemPrompt, dispatch.Prompt),
		WithPromptMasks(dispatch.SystemPromptSensitive, dispatch.PromptSensitive),
		WithGrantedWritablePaths(dispatch.GrantedWritablePaths),
	)
}

// SessionSummaries projects the worker and QC session identities of a dispatch.
func (h *Hooks) SessionSummaries(dispatch *run.DispatchSpec) (*run.SessionConfigSummary, *run.SessionConfigSummary) {
	if dispatch == nil {
		return nil, nil
	}
	worker, ok := decodePlan(dispatch.Worker)
	if !ok {
		return nil, nil
	}
	effective := workerspec.EffectiveQCSettings(worker)
	workerSession := &run.SessionConfigSummary{
		Model:           worker.Model,
		Profile:         worker.Profile,
		ReasoningEffort: worker.ReasoningEffort,
		ModelProvider:   workerspec.BlockAddress(worker.ModelProvider),
		Harness:         workerspec.BlockAddress(worker.Harness),
		Sandbox:         workerspec.BlockAddress(worker.Sandbox),
	}
	if worker.QC == nil {
		return workerSession, nil
	}
	qcSession := &run.SessionConfigSummary{
		Model:           effective.Model,
		Profile:         effective.Profile,
		ReasoningEffort: effective.ReasoningEffort,
		ModelProvider:   effective.ModelProvider,
		Harness:         effective.Harness,
		Sandbox:         effective.Sandbox,
		MaxQCRounds:     worker.QC.MaxQCRounds,
	}
	return workerSession, qcSession
}
