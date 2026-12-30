package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/provider"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/session"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/zclconf/go-cty/cty"
)

// NibWorkerExecutor is the executor name understood by nib's worker runner.
const NibWorkerExecutor = runner.SofaWorkerExecutorName

const (
	nibTaskNamespace = "sofa"
	nibTaskOwnerKind = "sofa.node"
	nibRoleSuffixQC  = ":qc"
)

// NibTaskRole selects the deterministic owner sub-identifier for a node task.
type NibTaskRole string

const (
	// NibTaskRoleWorker is the primary worker execution of a node.
	NibTaskRoleWorker NibTaskRole = "worker"
	// NibTaskRoleQC is an independent QC execution of a node.
	NibTaskRoleQC NibTaskRole = "qc"
)

var (
	// ErrNibTaskClientMissing reports that no nib task client is configured.
	ErrNibTaskClientMissing = errors.New("run: nib task client is required")
	// ErrNibResumeFenceInvalid reports a missing or stale two-key resume fence.
	ErrNibResumeFenceInvalid = errors.New("run: invalid nib resume fence")
	// ErrNibTaskPayloadSensitive reports a sensitive value that would be serialized in plaintext.
	ErrNibTaskPayloadSensitive = errors.New("run: sensitive value in nib task payload")
)

// NibTaskClient is the narrow nib/client task surface used by RunActor.
// A *nibclient.Client satisfies this interface directly.
type NibTaskClient interface {
	SubmitTask(ctx context.Context, spec model.TaskSpec, opts nibclient.SubmitTaskOptions) (*task.SubmitTaskResp, error)
	GetTask(ctx context.Context, taskID string, generation uint64) (*task.GetTaskResp, error)
	PauseTask(ctx context.Context, req task.PauseTaskReq) (*task.PauseTaskResp, error)
	ResumeTask(ctx context.Context, req task.ResumeTaskReq) (*task.ResumeTaskResp, error)
	CancelTask(ctx context.Context, req task.CancelTaskReq) (*task.CancelTaskResp, error)
}

// nibTerminalAckClient is the optional terminal-ack extension satisfied by *nibclient.Client.
type nibTerminalAckClient interface {
	AckTaskTerminal(ctx context.Context, req task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error)
}

// NibTaskRequest carries the pure inputs needed to build one model.TaskSpec.
// Secret values must never be placed in this struct; only logical references.
type NibTaskRequest struct {
	RunID           string
	NodeAddr        string
	Role            NibTaskRole
	CandidateID     string
	Namespace       string
	Generation      uint64
	Priority        int32
	Resources       model.ResourceRequest
	Payload         json.RawMessage
	Inputs          []model.ArtifactRef
	TokenRef        *string
	SSHKeyRef       *string
	ProviderRefs    []string
	RequiredEnvKeys []string
	HarnessEnvKeys  []string
	SensitiveValues []string
	PlanSHA256      string
	ExecutorRef     *model.PluginRef
}

// NibResumeRequest is the two-key resume fence sent to nib's TaskActor.
type NibResumeRequest struct {
	TaskID                string
	Generation            uint64
	AppliedControlVersion uint64
	ControlVersion        uint64
	RequireDecision       bool
	PendingDecisionID     string
	DecisionID            string
	ResumedAt             time.Time
}

// NibTaskBridge builds pure TaskSpecs and drives nib's task control API.
type NibTaskBridge struct {
	client NibTaskClient
	clock  func() time.Time
}

// NewNibTaskBridge constructs a bridge around a nib task client.
func NewNibTaskBridge(client NibTaskClient, clock func() time.Time) *NibTaskBridge {
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &NibTaskBridge{client: client, clock: clock}
}

// nibTaskOwner returns the deterministic nib owner reference for a run node role.
func nibTaskOwner(runID, nodeAddr string, role NibTaskRole) model.OwnerRef {
	subID := strings.TrimSpace(nodeAddr)
	if role == NibTaskRoleQC {
		subID += nibRoleSuffixQC
	}
	return model.OwnerRef{
		Namespace: nibTaskNamespace,
		Kind:      nibTaskOwnerKind,
		ID:        strings.TrimSpace(runID),
		SubID:     subID,
	}
}

// nibDivergeCandidateOwner isolates one diverged candidate under its own deterministic SubID.
func nibDivergeCandidateOwner(runID, nodeAddr, candidateID string) model.OwnerRef {
	subID := strings.TrimSpace(nodeAddr)
	suffix := ":diverge:" + strings.TrimSpace(candidateID)
	if !strings.HasSuffix(subID, suffix) {
		subID += suffix
	}
	return model.OwnerRef{
		Namespace: nibTaskNamespace,
		Kind:      nibTaskOwnerKind,
		ID:        strings.TrimSpace(runID),
		SubID:     subID,
	}
}

func nibTaskOwnerForRequest(req NibTaskRequest) model.OwnerRef {
	if candidateID := strings.TrimSpace(req.CandidateID); candidateID != "" {
		return nibDivergeCandidateOwner(req.RunID, req.NodeAddr, candidateID)
	}
	role := req.Role
	if role == "" {
		role = NibTaskRoleWorker
	}
	return nibTaskOwner(req.RunID, req.NodeAddr, role)
}

// nibTaskID returns the deterministic task identifier for a node role and generation.
func nibTaskID(runID, nodeAddr string, role NibTaskRole, generation uint64) string {
	return model.TaskID(nibTaskOwner(runID, nodeAddr, role), generation)
}

func nibNodeGeneration(rec *nodeStateRecord) uint64 {
	if rec == nil || rec.Generation == 0 {
		return 1
	}
	return rec.Generation
}

type nibControlTarget struct {
	canon          string
	taskID         string
	generation     uint64
	controlVersion uint64
}

// advanceNibControlTargets bumps and persists ControlVersion for every node that owns a nib task.
// A node whose dispatch is still in flight may not have folded its TaskID yet; its deterministic
// identity is reconstructed from the run id, canonical address and generation so a concurrent stop
// can still fence the outstanding submission. Failed persistence is reported so callers never
// proceed with control versions that were not durably recorded.
func (a *RunActor) advanceNibControlTargets(ctx context.Context, canons []string) ([]nibControlTarget, error) {
	if len(canons) == 0 {
		return nil, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok, lErr := a.loadStateLocked(ctx)
	if lErr != nil {
		return nil, lErr
	}
	if !ok {
		return nil, nil
	}
	targets := make([]nibControlTarget, 0, len(canons))
	for _, canon := range canons {
		rec := cur.Nodes[canon]
		if rec == nil {
			continue
		}
		taskID := strings.TrimSpace(rec.TaskID)
		if taskID == "" {
			if !nibNodeHasOutstandingDispatch(rec) {
				continue
			}
			generation := nibNodeGeneration(rec)
			taskID = nibTaskID(cur.RunID, canon, NibTaskRoleWorker, generation)
			rec.TaskID = taskID
			rec.Generation = generation
		}
		rec.ControlVersion++
		targets = append(targets, nibControlTarget{
			canon:          canon,
			taskID:         taskID,
			generation:     nibNodeGeneration(rec),
			controlVersion: rec.ControlVersion,
		})
	}
	if len(targets) > 0 {
		if err := a.saveStateLocked(ctx, cur); err != nil {
			return nil, err
		}
	}
	return targets, nil
}

// nibNodeHasOutstandingDispatch reports whether a node owns a submission whose TaskID has not
// been folded from a SubmitTask reply yet.
func nibNodeHasOutstandingDispatch(rec *nodeStateRecord) bool {
	if rec == nil {
		return false
	}
	return rec.Status == StatusQueuedSlot || rec.Status == StatusRunning ||
		rec.SubmitUnconfirmed || rec.ResumeInFlight
}

// isNibTaskNotFound reports nib's authoritative missing-task response, which means a parked
// task identity was never created (for example a pre-submit pause tombstone intercepted it).
func isNibTaskNotFound(err error) bool {
	var apiErr *nibclient.APIError
	return errors.As(err, &apiErr) && apiErr.Code == "TASK_NOT_FOUND"
}

// isNibResumeNotResumable reports nib's authoritative 409 RESUME_REJECTED response. Nib returns
// this both for active duplicate resumes (the task already advanced past the requested control
// version) and for tasks that are no longer resumable (SUCCEEDED, WAITING_HUMAN, FAILED). Callers
// must query the task lifecycle state before deciding whether to preserve or replace the identity.
func isNibResumeNotResumable(err error) bool {
	var apiErr *nibclient.APIError
	return errors.As(err, &apiErr) && apiErr.Code == "RESUME_REJECTED" &&
		strings.Contains(strings.ToLower(apiErr.Message), "not resumable")
}

// isNibControlVersionStale reports nib's authoritative 409 rejection when a
// newer control action (such as a manual pause) already advanced the task's
// ControlVersion past an in-flight ResumeTask request.
func isNibControlVersionStale(err error) bool {
	var apiErr *nibclient.APIError
	return errors.As(err, &apiErr) && apiErr.Code == "CONTROL_VERSION_STALE"
}

func (a *RunActor) releaseSupersededNibResume(ctx context.Context, canon string, req NibResumeRequest, rErr error) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok, lErr := a.loadStateLocked(ctx)
	if lErr != nil || !ok {
		return lErr
	}
	rec := cur.Nodes[canon]
	if rec == nil || rec.TaskID != req.TaskID || nibNodeGeneration(rec) != req.Generation {
		return nil
	}
	if !cur.ManualPaused && rec.ControlVersion <= req.ControlVersion {
		return rErr
	}
	if !rec.ResumeInFlight {
		return nil
	}
	rec.ResumeInFlight = false
	return a.saveStateLocked(ctx, cur)
}

// isNibPreSubmitInterception reports nib's authoritative rejection of a submission blocked by a
// pause/cancel tombstone, meaning no task exists at that generation.
func isNibPreSubmitInterception(err error) bool {
	var apiErr *nibclient.APIError
	return errors.As(err, &apiErr) && apiErr.Code == "TASK_REJECTED" &&
		strings.Contains(apiErr.Message, "pre-submit")
}

// BuildTaskSpec builds a deterministic, secret-reference-only TaskSpec.
func (b *NibTaskBridge) BuildTaskSpec(req NibTaskRequest) (model.TaskSpec, error) {
	owner := nibTaskOwnerForRequest(req)
	payload := req.Payload
	if len(payload) == 0 {
		payload = json.RawMessage(`{}`)
	}
	if err := rejectSensitivePayload(payload, req.SensitiveValues); err != nil {
		return model.TaskSpec{}, err
	}
	secretRefs, err := nibSecretRefs(req)
	if err != nil {
		return model.TaskSpec{}, err
	}
	spec := model.TaskSpec{
		TaskID:     model.TaskID(owner, req.Generation),
		Owner:      owner,
		Executor:   NibWorkerExecutor,
		Generation: req.Generation,
		Priority:   req.Priority,
		Resources:  req.Resources,
		Payload:    payload,
		Inputs:     append([]model.ArtifactRef(nil), req.Inputs...),
		SecretRefs: secretRefs,
	}
	executorRef := req.ExecutorRef
	if executorRef == nil && strings.TrimSpace(req.PlanSHA256) != "" {
		if pin, ok := plan.ExecutorBindingForPlan(req.PlanSHA256); ok {
			executorRef = &pin
		}
	}
	if executorRef != nil {
		ref := clonePluginRef(*executorRef)
		spec.ExecutorRef = &ref
		spec.HostHelperRefs = map[string]model.PluginRef{
			"git-credential": clonePluginRef(ref),
		}
	}
	if err := spec.Validate(); err != nil {
		return model.TaskSpec{}, fmt.Errorf("run: build nib task spec: %w", err)
	}
	return spec, nil
}

func clonePluginRef(ref model.PluginRef) model.PluginRef {
	cloned := ref
	if ref.Assets != nil {
		cloned.Assets = make(map[string]model.PluginAsset, len(ref.Assets))
		for platform, asset := range ref.Assets {
			cloned.Assets[platform] = asset
		}
	}
	return cloned
}

func cloneExecutorPluginRef(ref *model.PluginRef) *model.PluginRef {
	if ref == nil {
		return nil
	}
	cloned := clonePluginRef(*ref)
	return &cloned
}

// BuildWorkerTaskSpec maps a legacy node dispatch request onto a nib TaskSpec.
// The payload is the opaque sofa.worker.v1 attempt payload with its fence bound
// to the deterministic TaskID and generation.
func (b *NibTaskBridge) BuildWorkerTaskSpec(generation, epoch uint64, req *StartOrResumeReq) (model.TaskSpec, error) {
	return b.buildWorkerTaskSpec(generation, epoch, req, "")
}

// buildWorkerTaskSpec builds a worker TaskSpec optionally bound to one Diverge candidate identity.
func (b *NibTaskBridge) buildWorkerTaskSpec(
	generation, epoch uint64,
	req *StartOrResumeReq,
	candidateID string,
) (model.TaskSpec, error) {
	nibReq, err := b.buildWorkerNibRequest(generation, epoch, req, candidateID)
	if err != nil {
		return model.TaskSpec{}, err
	}
	return b.BuildTaskSpec(nibReq)
}

// buildWorkerNibRequest maps a legacy node dispatch request onto the pure NibTaskRequest used by
// both single-node dispatch and Diverge candidate submission.
func (b *NibTaskBridge) buildWorkerNibRequest(
	generation, epoch uint64,
	req *StartOrResumeReq,
	candidateID string,
) (NibTaskRequest, error) {
	if req == nil {
		return NibTaskRequest{}, errors.New("run: node dispatch request is nil")
	}
	if generation == 0 {
		generation = 1
	}
	execReq, err := nibNodeExecutionRequest(req, epoch)
	if err != nil {
		return NibTaskRequest{}, err
	}
	owner := nibTaskOwnerForRequest(NibTaskRequest{
		RunID: req.RunID, NodeAddr: req.NodeAddr, Role: NibTaskRoleWorker, CandidateID: candidateID,
	})
	taskID := model.TaskID(owner, generation)
	assigned := nibworker.AssignedTask{
		TaskID:     taskID,
		Generation: generation,
		Spec:       model.TaskSpec{TaskID: taskID, Generation: generation},
	}
	payload, err := runner.EncodeSofaWorkerTaskPayload(runner.NewSofaWorkerTaskPayload(assigned, execReq))
	if err != nil {
		return NibTaskRequest{}, fmt.Errorf("run: encode nib worker payload: %w", err)
	}
	sensitiveValues := workerSensitiveValues(req)
	tokenRef, sshKeyRef := nibCredentialRefs(req)
	providerRefs := collectNibProviderRefs(req.ModelProviders, execReq.Worker)
	return NibTaskRequest{
		RunID:           req.RunID,
		NodeAddr:        req.NodeAddr,
		Role:            NibTaskRoleWorker,
		CandidateID:     candidateID,
		Namespace:       req.Namespace,
		Generation:      generation,
		Resources:       nibResourceRequest(req.RequiredArch, execReq.Worker, req.Sandboxes),
		Payload:         payload,
		Inputs:          nibPlanArchiveInputs(req.PlanBlobKey, req.PlanSHA256),
		TokenRef:        tokenRef,
		SSHKeyRef:       sshKeyRef,
		ProviderRefs:    providerRefs,
		RequiredEnvKeys: req.RequiredEnvKeys,
		HarnessEnvKeys:  selectedNibHarnessEnvKeys(execReq.Worker, execReq.Harnesses),
		SensitiveValues: sensitiveValues,
		PlanSHA256:      strings.TrimSpace(req.PlanSHA256),
		ExecutorRef:     cloneExecutorPluginRef(req.ExecutorRef),
	}, nil
}

// nibPlanArchiveInputs exposes the stored plan archive as a verifiable read-only task input.
// The relative BundleDir in the payload selects the module/root directory inside the extracted
// archive; the blob key and digest let the worker fetch and verify that archive.
func nibPlanArchiveInputs(planBlobKey, planSHA256 string) []model.ArtifactRef {
	key := strings.TrimSpace(planBlobKey)
	if key == "" {
		return nil
	}
	return []model.ArtifactRef{{
		Name:    "plan",
		BlobKey: key,
		Digest:  strings.TrimSpace(planSHA256),
	}}
}

// nibCredentialRefs prefers the top-level git credential refs and falls back to the Auth block.
func nibCredentialRefs(req *StartOrResumeReq) (*string, *string) {
	tokenRef := req.TokenRef
	if tokenRef == nil {
		tokenRef = req.Auth.TokenRef
	}
	sshKeyRef := req.SSHKeyRef
	if sshKeyRef == nil {
		sshKeyRef = req.Auth.SSHKeyRef
	}
	return tokenRef, sshKeyRef
}

// workerSensitiveValues gathers every value that must never appear plaintext in a serialized
// TaskSpec.Payload: known sensitive input-variable values plus prompts explicitly marked sensitive.
func workerSensitiveValues(req *StartOrResumeReq) []string {
	values := append([]string(nil), req.SensitiveVarValues...)
	if req.PromptSensitive && strings.TrimSpace(req.Prompt) != "" {
		values = append(values, req.Prompt)
	}
	if req.SystemPromptSensitive && strings.TrimSpace(req.SystemPrompt) != "" {
		values = append(values, req.SystemPrompt)
	}
	return values
}

// rejectSensitivePayload fails closed when a known sensitive value occurs verbatim in a serialized
// payload. Both the raw and JSON-escaped forms are checked so quotes and newlines cannot mask a leak.
func rejectSensitivePayload(payload json.RawMessage, sensitive []string) error {
	if len(sensitive) == 0 {
		return nil
	}
	encoded := string(payload)
	for _, value := range sensitive {
		if value == "" {
			continue
		}
		if strings.Contains(encoded, value) || strings.Contains(encoded, jsonEscapeString(value)) {
			return fmt.Errorf("%w: sensitive value must be replaced with an authorized reference before serialization",
				ErrNibTaskPayloadSensitive)
		}
	}
	return nil
}

func jsonEscapeString(value string) string {
	raw, err := json.Marshal(value)
	if err != nil || len(raw) < 2 {
		return value
	}
	return string(raw[1 : len(raw)-1])
}

// collectNibProviderRefs returns the credential references of only the providers the effective
// worker, QC round and applicable arbitration experts actually select. Requesting unrelated plan
// providers makes nib resolve every one of them and reject the task when an unused source is
// unauthorized.
func collectNibProviderRefs(providers map[string]provider.Config, worker workerspec.Config) []string {
	effective := effectiveNibProviderAddresses(worker)
	seen := make(map[string]struct{})
	var refs []string
	for _, addr := range effective {
		cfg, ok := lookupNibProviderConfig(providers, addr)
		if !ok {
			continue
		}
		for _, ref := range []*string{cfg.APIKeyRef, cfg.BearerTokenRef} {
			name := strings.TrimSpace(derefString(ref))
			if name == "" {
				continue
			}
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			refs = append(refs, name)
		}
	}
	sort.Strings(refs)
	return refs
}

// effectiveNibProviderAddresses resolves the work provider, effective QC provider and any
// arbitrator expert provider overrides. An omitted expert provider inherits the worker provider;
// an explicit null adds none.
func effectiveNibProviderAddresses(worker workerspec.Config) []string {
	seen := make(map[string]struct{})
	add := func(addr string) {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			return
		}
		seen[addr] = struct{}{}
	}
	workAddr := workerspec.BlockAddress(worker.ModelProvider)
	add(workAddr)
	add(workerspec.EffectiveQCSettings(worker).ModelProvider)
	if worker.QC != nil && worker.QC.ReviseTriage != nil && worker.QC.ReviseTriage.ModelProviderSet {
		add(workerspec.BlockAddress(worker.QC.ReviseTriage.ModelProvider))
	}
	if worker.QC != nil && worker.QC.ArbitratorConfig != nil && worker.QC.ArbitratorConfig.DuoReview != nil {
		duo := worker.QC.ArbitratorConfig.DuoReview
		for _, expert := range []struct {
			provider cty.Value
			set      bool
		}{
			{provider: duo.Expert1.ModelProvider, set: duo.Expert1.ModelProviderSet},
			{provider: duo.Expert2.ModelProvider, set: duo.Expert2.ModelProviderSet},
		} {
			addr := workerspec.BlockAddress(expert.provider)
			if addr != "" {
				add(addr)
			} else if !expert.set {
				add(workAddr)
			}
		}
	}
	out := make([]string, 0, len(seen))
	for addr := range seen {
		out = append(out, addr)
	}
	sort.Strings(out)
	return out
}

func lookupNibProviderConfig(providers map[string]provider.Config, addr string) (provider.Config, bool) {
	if cfg, ok := providers[addr]; ok {
		return cfg, true
	}
	if i := strings.LastIndex(addr, "."); i >= 0 {
		if cfg, ok := providers[addr[i+1:]]; ok {
			return cfg, true
		}
	}
	return provider.Config{}, false
}

// selectedNibHarnessEnvKeys returns the host env var names declared by the work,
// effective QC and duo-review expert harnesses that are actually selected by
// this dispatch. Only these keys may be exposed through harness_env.
func selectedNibHarnessEnvKeys(worker workerspec.Config, harnesses map[string]harnessspec.HarnessConfig) []string {
	seen := make(map[string]struct{})
	add := func(ref cty.Value) {
		cfg, ok := resolveNibHarnessConfig(harnesses, ref)
		if !ok {
			return
		}
		for _, source := range cfg.EnvRefs {
			if source = strings.TrimSpace(source); source != "" {
				seen[source] = struct{}{}
			}
		}
	}
	add(worker.Harness)
	if worker.QC != nil {
		if workerspec.EffectiveQCSettings(worker).HarnessOverridden {
			add(worker.QC.Harness)
		}
		if worker.QC.ArbitratorConfig != nil && worker.QC.ArbitratorConfig.DuoReview != nil {
			duo := worker.QC.ArbitratorConfig.DuoReview
			for _, expert := range []struct {
				harness cty.Value
				name    string
			}{
				{harness: duo.Expert1.Harness, name: duo.Expert1.HarnessName},
				{harness: duo.Expert2.Harness, name: duo.Expert2.HarnessName},
			} {
				if workerspec.BlockAddress(expert.harness) != "" {
					add(expert.harness)
					continue
				}
				if name := strings.TrimSpace(expert.name); name != "" {
					add(cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal(name)}))
				}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for key := range seen {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func resolveNibHarnessConfig(catalog map[string]harnessspec.HarnessConfig, ref cty.Value) (harnessspec.HarnessConfig, bool) {
	if addr := workerspec.BlockAddress(ref); addr != "" {
		if cfg, ok := catalog[addr]; ok {
			return cfg, true
		}
	}
	if name := workerspec.ReferenceName(ref); name != "" {
		if cfg, ok := catalog[name]; ok {
			return cfg, true
		}
	}
	return harnessspec.HarnessConfig{}, false
}

func nibNodeExecutionRequest(req *StartOrResumeReq, epoch uint64) (runner.NodeExecutionRequest, error) {
	workerCfg, err := decodeNibWorkerConfig(req.Worker)
	if err != nil {
		return runner.NodeExecutionRequest{}, err
	}
	return runner.NodeExecutionRequest{
		RunID:                   req.RunID,
		NodeAddr:                req.NodeAddr,
		Epoch:                   epoch,
		RepoURL:                 req.RepoURL,
		BasedSource:             req.BasedSource,
		BaseSHA:                 req.BaseSHA,
		Auth:                    req.Auth,
		Worker:                  workerCfg,
		GrantedWritablePaths:    append([]string(nil), req.GrantedWritablePaths...),
		SystemPrompt:            req.SystemPrompt,
		Prompt:                  req.Prompt,
		QCPrompt:                req.QCPrompt,
		Sandboxes:               req.Sandboxes,
		Harnesses:               req.Harnesses,
		ModelProviders:          req.ModelProviders,
		MCPServers:              req.MCPServers,
		MCPResources:            req.MCPResources,
		Tools:                   req.Tools,
		ToolEnvs:                req.ToolEnvs,
		Imports:                 req.Imports,
		BundleDir:               req.BundlePath,
		TargetPlatform:          req.TargetPlatform,
		MaxGatekeeperReworks:    req.MaxGatekeeperReworks,
		MaxArtifactReworks:      req.MaxArtifactReworks,
		StallTimeout:            req.StallTimeout,
		WatchdogCheckInterval:   req.WatchdogCheckInterval,
		ResumeCheckpointSeq:     req.ResumeCheckpointSeq,
		ResumeCheckpointDigest:  req.ResumeCheckpointDigest,
		ResumeCheckpointBlobKey: req.ResumeCheckpointBlobKey,
		ResetQCRounds:           req.ResetQCRounds,
		QCRoundBudget:           req.QCRoundBudget,
		ResumeGuidance:          req.ResumeGuidance,
		ResumeGuidanceID:        req.ResumeGuidanceID,
		ResumeGuidanceSource:    req.ResumeGuidanceSource,
		ResumeConversation:      append([]session.ConversationEntry(nil), req.ResumeConversation...),
		ResumeNextTimelineSeq:   req.ResumeNextTimelineSeq,
		ResumeConsumedQCRound:   req.ResumeConsumedQCRound,
	}, nil
}

func decodeNibWorkerConfig(raw json.RawMessage) (workerspec.Config, error) {
	if len(raw) == 0 {
		return workerspec.Config{}, nil
	}
	var cfg workerspec.Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return workerspec.Config{}, fmt.Errorf("run: decode worker config for nib task: %w", err)
	}
	return cfg, nil
}

// workerMaxQCRoundsFromRaw extracts the configured max_qc_rounds from an encoded worker config,
// falling back to the default budget when absent or malformed.
func workerMaxQCRoundsFromRaw(raw json.RawMessage) int {
	cfg, err := decodeNibWorkerConfig(raw)
	if err != nil || cfg.QC == nil || cfg.QC.MaxQCRounds <= 0 {
		return workerspec.DefaultMaxQCRounds
	}
	return cfg.QC.MaxQCRounds
}

func nibResourceRequest(arch string, worker workerspec.Config, sandboxes map[string]sandboxspec.SandboxConfig) model.ResourceRequest {
	res := model.ResourceRequest{
		Architecture: strings.TrimSpace(arch),
		Tolerations:  append([]string(nil), worker.Tolerations...),
	}
	name := workerspec.BlockAddress(worker.Sandbox)
	if name == "" {
		name = nibCtyString(worker.Sandbox)
	}
	sb, ok := sandboxes[name]
	if !ok {
		return res
	}
	demand := sandboxspec.SchedulerDemandFor(sb)
	res.MilliCPU = demand.MilliCPU
	res.MemoryBytes = clampUint64ToInt64(demand.MemoryBytes)
	res.GPUCount = nibGPUCount(demand)
	res.Affinities = nibResourceAffinities(demand)
	res.HostOnly = strings.TrimSpace(sb.Runtime) == sandboxspec.HostRuntime
	return res
}

func nibGPUCount(demand sandboxspec.SchedulerDemand) int {
	count := 0
	for _, device := range demand.Devices {
		if nibIsGPUDevice(device.Name) {
			count += device.Count
		}
	}
	return count
}

// nibIsGPUDevice recognizes bare "gpu", "gpu.<model>", and vendor-qualified names such as
// "nvidia/gpu" or "nvidia/gpu/a100" whose type segment is gpu.
func nibIsGPUDevice(name string) bool {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(name)), "/")
	if len(parts) == 0 {
		return false
	}
	typeSegment := parts[0]
	if len(parts) > 1 {
		typeSegment = parts[1]
	}
	return typeSegment == "gpu" || strings.HasPrefix(typeSegment, "gpu.")
}

func nibResourceAffinities(demand sandboxspec.SchedulerDemand) []model.Affinity {
	var out []model.Affinity
	for _, affinity := range demand.Affinities {
		attr := strings.TrimSpace(affinity.LTarget)
		val := strings.TrimSpace(affinity.RTarget)
		if attr == "" || val == "" {
			continue
		}
		if affinity.Operand != "==" && affinity.Operand != "=" {
			continue
		}
		weight := affinity.Weight
		if weight < -100 || weight > 100 {
			continue
		}
		out = append(out, model.Affinity{
			Attribute: attr,
			Value:     val,
			Weight:    weight,
		})
	}
	return out
}

func nibCtyString(v cty.Value) string {
	if v.IsNull() || !v.IsKnown() || v.Type() != cty.String {
		return ""
	}
	return v.AsString()
}

func nibSecretRefs(req NibTaskRequest) ([]model.SecretRef, error) {
	refs := make([]model.SecretRef, 0, 2+len(req.ProviderRefs)+len(req.RequiredEnvKeys)+len(req.HarnessEnvKeys))
	byName := make(map[string]int, cap(refs))
	inputs := make([]nibSecretInput, 0, cap(refs))
	if source := strings.TrimSpace(derefString(req.TokenRef)); source != "" {
		inputs = append(inputs, nibSecretInput{name: source, source: source, scope: model.SecretScopeGitCredHelper})
	}
	if source := strings.TrimSpace(derefString(req.SSHKeyRef)); source != "" {
		inputs = append(inputs, nibSecretInput{name: source, source: source, scope: model.SecretScopeGitCredHelper})
	}
	for _, ref := range req.ProviderRefs {
		if ref = strings.TrimSpace(ref); ref != "" {
			inputs = append(inputs, nibSecretInput{name: ref, source: ref, scope: model.SecretScopeLLMProxy})
		}
	}
	for _, key := range req.HarnessEnvKeys {
		if key = strings.TrimSpace(key); key != "" {
			inputs = append(inputs, nibSecretInput{name: key, source: key, scope: model.SecretScopeHarnessEnv})
		}
	}
	for _, key := range req.RequiredEnvKeys {
		if key = strings.TrimSpace(key); key != "" {
			inputs = append(inputs, nibSecretInput{name: key, source: key, scope: model.SecretScopeRedactOnly})
		}
	}
	for _, in := range inputs {
		var err error
		refs, err = appendNibSecretRef(refs, byName, in)
		if err != nil {
			return nil, err
		}
	}
	return refs, nil
}

type nibSecretInput struct {
	name   string
	source string
	scope  string
}

// appendNibSecretRef adds one logical ref, allowing a stronger scope to replace a weaker
// redact_only/harness_env entry for the same secret while rejecting genuinely conflicting
// credential scopes.
func appendNibSecretRef(refs []model.SecretRef, byName map[string]int, in nibSecretInput) ([]model.SecretRef, error) {
	name := strings.TrimSpace(in.name)
	source := strings.TrimSpace(in.source)
	if name == "" || source == "" {
		return refs, nil
	}
	candidate := model.SecretRef{Name: name, Source: source, Scope: in.scope}
	if err := candidate.Validate(); err != nil {
		return nil, fmt.Errorf("run: secret ref %q: %w", name, err)
	}
	if idx, exists := byName[name]; exists {
		if refs[idx].Source != source {
			return nil, fmt.Errorf("run: conflicting secret ref %q", name)
		}
		existingScope := refs[idx].Scope
		existingRank := nibSecretScopeRank(existingScope)
		incomingRank := nibSecretScopeRank(in.scope)
		if existingScope == in.scope {
			return refs, nil
		}
		if existingRank == 2 && incomingRank == 2 {
			return nil, fmt.Errorf("run: conflicting secret ref %q scopes %q and %q", name, existingScope, in.scope)
		}
		if incomingRank <= existingRank {
			return refs, nil
		}
		if existingRank < 2 {
			refs[idx].Scope = in.scope
			return refs, nil
		}
		return nil, fmt.Errorf("run: conflicting secret ref %q scopes %q and %q", name, existingScope, in.scope)
	}
	byName[name] = len(refs)
	return append(refs, candidate), nil
}

// nibSecretScopeRank orders scopes by privilege for duplicate-name resolution. Credential
// scopes are strongest; harness_env may be read by the runtime; redact_only is never exposed.
func nibSecretScopeRank(scope string) int {
	switch scope {
	case model.SecretScopeRedactOnly:
		return 0
	case model.SecretScopeHarnessEnv:
		return 1
	case model.SecretScopeLLMProxy, model.SecretScopeGitCredHelper:
		return 2
	default:
		return -1
	}
}

func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

// DispatchWorker builds and submits the task for one node dispatch.
func (b *NibTaskBridge) DispatchWorker(ctx context.Context, generation, epoch uint64, req *StartOrResumeReq) (*task.SubmitTaskResp, string, error) {
	spec, err := b.BuildWorkerTaskSpec(generation, epoch, req)
	if err != nil {
		return nil, "", err
	}
	issuedAt := b.clock()
	resp, err := b.Submit(ctx, spec, nibclient.SubmitTaskOptions{IssuedAt: issuedAt})
	if err != nil {
		return nil, spec.TaskID, err
	}
	return resp, spec.TaskID, nil
}

// DispatchDivergeWorker builds and submits one isolated Diverge candidate task.
func (b *NibTaskBridge) DispatchDivergeWorker(
	ctx context.Context,
	generation, epoch uint64,
	req *StartOrResumeReq,
	candidateID string,
) (*task.SubmitTaskResp, string, error) {
	spec, err := b.buildWorkerTaskSpec(generation, epoch, req, candidateID)
	if err != nil {
		return nil, "", err
	}
	issuedAt := b.clock()
	resp, err := b.Submit(ctx, spec, nibclient.SubmitTaskOptions{IssuedAt: issuedAt})
	if err != nil {
		return nil, spec.TaskID, err
	}
	return resp, spec.TaskID, nil
}

// Submit sends a constructed TaskSpec through nib/client.
func (b *NibTaskBridge) Submit(ctx context.Context, spec model.TaskSpec, opts nibclient.SubmitTaskOptions) (*task.SubmitTaskResp, error) {
	if b == nil || b.client == nil {
		return nil, ErrNibTaskClientMissing
	}
	return b.client.SubmitTask(ctx, spec, opts)
}

// GetTask reads nib's authoritative task snapshot for superseded-control reconciliation.
func (b *NibTaskBridge) GetTask(ctx context.Context, taskID string, generation uint64) (*task.GetTaskResp, error) {
	if b == nil || b.client == nil {
		return nil, ErrNibTaskClientMissing
	}
	return b.client.GetTask(ctx, taskID, generation)
}

// AckTaskTerminal confirms adoption of a terminal nib receipt. Callers must only invoke this
// after sofa-owned artifact pins and the upper terminal state have been durably persisted.
func (b *NibTaskBridge) AckTaskTerminal(ctx context.Context, taskID string, generation uint64, ackedAt time.Time) (*task.AckTaskTerminalResp, error) {
	if b == nil || b.client == nil {
		return nil, ErrNibTaskClientMissing
	}
	ackClient, ok := b.client.(nibTerminalAckClient)
	if !ok {
		return nil, fmt.Errorf("%w: task client does not implement AckTaskTerminal", ErrNibTaskClientMissing)
	}
	if ackedAt.IsZero() {
		ackedAt = b.clock()
	}
	return ackClient.AckTaskTerminal(ctx, task.AckTaskTerminalReq{
		TaskID: taskID, Generation: generation, AckedAt: ackedAt.UTC(),
	})
}

// ReauthorizeSubmit resubmits the same deterministic task identity with a fresh issuance window
// after GetTask proved the previous submission absent inside the 7-day retention horizon.
func (b *NibTaskBridge) ReauthorizeSubmit(ctx context.Context, spec model.TaskSpec, issuedAt time.Time) (*task.SubmitTaskResp, error) {
	if issuedAt.IsZero() {
		issuedAt = b.clock()
	}
	return b.Submit(ctx, spec, nibclient.SubmitTaskOptions{
		IssuedAt: issuedAt.UTC(), SubmitDeadline: issuedAt.UTC().Add(task.MaxSubmitLifetime),
	})
}

// Pause requests a cooperative pause for a task generation.
func (b *NibTaskBridge) Pause(ctx context.Context, taskID string, generation, controlVersion uint64, reason string) (*task.PauseTaskResp, error) {
	if b == nil || b.client == nil {
		return nil, ErrNibTaskClientMissing
	}
	return b.client.PauseTask(ctx, task.PauseTaskReq{
		TaskID:         taskID,
		Generation:     generation,
		ControlVersion: controlVersion,
		Reason:         reason,
		Source:         task.PauseSourceManual,
	})
}

// PauseForEstop requests an E-Stop pause that durably fences the active attempt against late
// checkpoint/completion writes while still retiring the registry lease through the normal
// PendingRelease path so a later resume can recover from the last checkpoint.
func (b *NibTaskBridge) PauseForEstop(ctx context.Context, taskID string, generation, controlVersion, estopGeneration uint64, reason string) (*task.PauseTaskResp, error) {
	if b == nil || b.client == nil {
		return nil, ErrNibTaskClientMissing
	}
	return b.client.PauseTask(ctx, task.PauseTaskReq{
		TaskID:          taskID,
		Generation:      generation,
		ControlVersion:  controlVersion,
		Reason:          reason,
		Source:          task.PauseSourceEstop,
		EstopGeneration: estopGeneration,
	})
}

// Cancel cancels an active task generation or intercepts an unsubmitted one.
func (b *NibTaskBridge) Cancel(ctx context.Context, taskID string, generation, controlVersion uint64, reason string) (*task.CancelTaskResp, error) {
	if b == nil || b.client == nil {
		return nil, ErrNibTaskClientMissing
	}
	return b.client.CancelTask(ctx, task.CancelTaskReq{
		TaskID:         taskID,
		Generation:     generation,
		ControlVersion: controlVersion,
		Reason:         reason,
	})
}

// Resume validates the two-key fence before sending ResumeTask to nib/client.
func (b *NibTaskBridge) Resume(ctx context.Context, req NibResumeRequest) (*task.ResumeTaskResp, error) {
	if b == nil || b.client == nil {
		return nil, ErrNibTaskClientMissing
	}
	if err := validateNibResumeFence(req); err != nil {
		return nil, err
	}
	resumedAt := req.ResumedAt
	if resumedAt.IsZero() {
		resumedAt = b.clock()
	}
	return b.client.ResumeTask(ctx, task.ResumeTaskReq{
		TaskID:         req.TaskID,
		Generation:     req.Generation,
		ControlVersion: req.ControlVersion,
		DecisionID:     req.DecisionID,
		ResumedAt:      resumedAt,
	})
}

func validateNibResumeFence(req NibResumeRequest) error {
	if strings.TrimSpace(req.TaskID) == "" || req.Generation == 0 {
		return fmt.Errorf("%w: task id and generation are required", ErrNibResumeFenceInvalid)
	}
	if req.ControlVersion <= req.AppliedControlVersion {
		return fmt.Errorf("%w: control version %d must advance past %d",
			ErrNibResumeFenceInvalid, req.ControlVersion, req.AppliedControlVersion)
	}
	return validateNibDecisionFence(req)
}

func validateNibDecisionFence(req NibResumeRequest) error {
	decisionID := strings.TrimSpace(req.DecisionID)
	pendingID := strings.TrimSpace(req.PendingDecisionID)
	if req.RequireDecision && decisionID == "" {
		return fmt.Errorf("%w: decision id is required", ErrNibResumeFenceInvalid)
	}
	if decisionID != "" && (pendingID == "" || decisionID != pendingID) {
		return fmt.Errorf("%w: decision id %q does not match an authoritative pending key",
			ErrNibResumeFenceInvalid, decisionID)
	}
	if pendingID != "" && decisionID == "" {
		return fmt.Errorf("%w: pending decision id %q requires a matching decision id",
			ErrNibResumeFenceInvalid, pendingID)
	}
	return nil
}

// nibTaskStatusToNodeStatus maps nib's closed task enumeration onto RunActor's node status.
func nibTaskStatusToNodeStatus(status model.TaskStatus) NodeStatus {
	switch status {
	case model.TaskStatusQueued, model.TaskStatusClaiming, model.TaskStatusLaunching:
		return StatusQueuedSlot
	case model.TaskStatusRunning:
		return StatusRunning
	case model.TaskStatusWaitingHuman, model.TaskStatusDecisionAnswered:
		return StatusWaitingHuman
	case model.TaskStatusPausing:
		return StatusRunning
	case model.TaskStatusPaused:
		return StatusPaused
	case model.TaskStatusSucceeded:
		return StatusSucceeded
	case model.TaskStatusFailed, model.TaskStatusCanceled:
		return StatusFailed
	default:
		return StatusPending
	}
}

// nibSubmitRespToStartResp adapts a nib SubmitTaskResp to the RunActor fold shape.
func nibSubmitRespToStartResp(resp *task.SubmitTaskResp, epoch uint64) *StartOrResumeResp {
	if resp == nil {
		return nil
	}
	return &StartOrResumeResp{
		Accepted:     resp.Accepted,
		Epoch:        epoch,
		Status:       nibTaskStatusToNodeStatus(resp.Status),
		ErrorMessage: resp.Reason,
	}
}

// nibResumeRespToStartResp adapts a nib ResumeTaskResp to the RunActor dispatch fold shape.
func nibResumeRespToStartResp(resp *task.ResumeTaskResp, epoch uint64) *StartOrResumeResp {
	if resp == nil {
		return nil
	}
	return &StartOrResumeResp{
		Accepted:     resp.Accepted,
		Epoch:        epoch,
		Status:       nibTaskStatusToNodeStatus(resp.Status),
		ErrorMessage: resp.Reason,
	}
}
