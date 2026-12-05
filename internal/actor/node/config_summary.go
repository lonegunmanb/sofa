package node

import (
	"sort"
	"strings"

	"github.com/lonegunmanb/golden"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/provider"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/zclconf/go-cty/cty"
)

// redactedValue is the exact marker every sanitized secret renders as. It is deliberately
// uppercase and distinct from redact.Placeholder so a DTO redaction is never confused with a
// log scrub.
const redactedValue = "[REDACTED]"

// deferredValue marks a plan expression that is not known until an upstream node completes.
const deferredValue = "(known after apply)"

// sensitiveMarkKey is the bare mark key used for sensitivity across golden and cty values.
const sensitiveMarkKey = "sensitive"

// WorkerConfigSummary is the sanitized, read-only configuration projection of a worker node.
// Source is "dispatch" when derived from NodeActor's authoritative DispatchSpec, or "plan"
// when statically projected from the compiled .sofaplan for an undispatched (PENDING) node.
type WorkerConfigSummary struct {
	Source               string                   `json:"source"` // "dispatch" | "plan"
	Model                string                   `json:"model,omitempty"`
	Profile              string                   `json:"profile,omitempty"`
	ReasoningEffort      string                   `json:"reasoning_effort,omitempty"`
	Harness              *ResolvedHarnessSummary  `json:"harness,omitempty"`
	Sandbox              *ResolvedSandboxSummary  `json:"sandbox,omitempty"`
	ModelProvider        *ResolvedProviderSummary `json:"model_provider,omitempty"`
	UpstreamRef          string                   `json:"upstream_ref,omitempty"`
	UpstreamExpr         string                   `json:"upstream_expr,omitempty"`
	BaseSHA              string                   `json:"base_sha,omitempty"`
	RequiredArch         string                   `json:"required_arch,omitempty"`
	Permission           string                   `json:"permission,omitempty"`
	WritablePaths        []string                 `json:"writable_paths,omitempty"`
	Timeout              string                   `json:"timeout,omitempty"`
	CheckpointRounds     int                      `json:"checkpoint_rounds,omitempty"`
	CheckpointToolCalls  int                      `json:"checkpoint_tool_calls,omitempty"`
	CheckpointInterval   string                   `json:"checkpoint_interval,omitempty"`
	MaxProtocolAttempts  int                      `json:"max_protocol_attempts,omitempty"`
	Retry                *RetrySummary            `json:"retry,omitempty"`
	ToolIDs              []string                 `json:"tool_ids,omitempty"`
	MCPToolIDs           []string                 `json:"mcp_tool_ids,omitempty"`
	MCPResourceIDs       []string                 `json:"mcp_resource_ids,omitempty"`
	TerminateToolID      string                   `json:"terminate_tool_id,omitempty"`
	AllowedTools         []string                 `json:"allowed_tools,omitempty"`
	DisallowedTools      []string                 `json:"disallowed_tools,omitempty"`
	ToolCallQuota        map[string]int           `json:"tool_call_quota,omitempty"`
	SkillDirectories     []string                 `json:"skill_directories,omitempty"`
	Skills               []string                 `json:"skills,omitempty"`
	DisabledSkills       []string                 `json:"disabled_skills,omitempty"`
	Artifacts            []ArtifactDeclSummary    `json:"artifacts,omitempty"`
	Imports              []ImportArtifactSummary  `json:"imports,omitempty"`
	SystemPrompt         string                   `json:"system_prompt,omitempty"`
	SystemPromptMasked   bool                     `json:"system_prompt_masked,omitempty"`
	SystemPromptDeferred bool                     `json:"system_prompt_deferred,omitempty"`
	Prompt               string                   `json:"prompt,omitempty"`
	PromptMasked         bool                     `json:"prompt_masked,omitempty"`
	PromptDeferred       bool                     `json:"prompt_deferred,omitempty"`
	QC                   *WorkerQCSummary         `json:"qc,omitempty"`
	Fallbacks            []FallbackSummary        `json:"fallbacks,omitempty"`
}

// ResolvedSandboxSummary is the read-only sandbox projection. Resource, constraint, affinity and
// nesting detail is reused verbatim from the sandbox spec so no second schema drifts.
type ResolvedSandboxSummary struct {
	Address          string                            `json:"address,omitempty"`
	Runtime          string                            `json:"runtime,omitempty"`
	Image            string                            `json:"image,omitempty"`
	Network          string                            `json:"network,omitempty"`
	Resources        *sandboxspec.ResourcesSpec        `json:"resources,omitempty"`
	Constraints      []sandboxspec.ConstraintSpec      `json:"constraints,omitempty"`
	Affinities       []sandboxspec.AffinitySpec        `json:"affinities,omitempty"`
	Mounts           []SandboxMountSummary             `json:"mounts,omitempty"`
	ContainerNesting *sandboxspec.ContainerNestingSpec `json:"container_nesting,omitempty"`
}

type SandboxMountSummary struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

type ResolvedHarnessSummary struct {
	Address   string            `json:"address,omitempty"`
	Name      string            `json:"name,omitempty"`
	Source    string            `json:"source,omitempty"`
	Version   string            `json:"version,omitempty"`
	Signature string            `json:"signature,omitempty"`
	EnvRefs   map[string]string `json:"env_refs,omitempty"`
	Options   map[string]any    `json:"options,omitempty"`
}

// ResolvedProviderSummary never carries credential material: only refs, existence booleans and
// sorted header names.
type ResolvedProviderSummary struct {
	Address              string        `json:"address,omitempty"`
	Type                 string        `json:"type,omitempty"`
	Endpoint             string        `json:"endpoint,omitempty"`
	WireAPI              string        `json:"wire_api,omitempty"`
	Transport            string        `json:"transport,omitempty"`
	APIKeyRef            string        `json:"api_key_ref,omitempty"`
	BearerTokenRef       string        `json:"bearer_token_ref,omitempty"`
	HasInlineAPIKey      bool          `json:"has_inline_api_key,omitempty"`
	HasInlineBearerToken bool          `json:"has_inline_bearer_token,omitempty"`
	HeaderKeys           []string      `json:"header_keys,omitempty"`
	Retry                *RetrySummary `json:"retry,omitempty"`
}

type RetrySummary struct {
	LifecycleRetries  *int     `json:"lifecycle_retries,omitempty"`
	ModelCallRetries  *int     `json:"model_call_retries,omitempty"`
	Interval          string   `json:"interval,omitempty"`
	MaxInterval       string   `json:"max_interval,omitempty"`
	ErrorMessageRegex []string `json:"error_message_regex,omitempty"`
}

type ArtifactDeclSummary struct {
	Name string `json:"name"`
	Type string `json:"type,omitempty"`
}

type ImportArtifactSummary struct {
	Name string `json:"name"`
	Desc string `json:"desc,omitempty"`
}

type GatekeeperSummary struct {
	Name             string   `json:"name"`
	Command          []string `json:"command,omitempty"`
	WorkingDir       string   `json:"working_dir,omitempty"`
	Timeout          string   `json:"timeout,omitempty"`
	ExpectExitCode   int      `json:"expect_exit_code,omitempty"`
	RequireCleanTree bool     `json:"require_clean_worktree"`
}

type WorkerQCSummary struct {
	Model                  string              `json:"model,omitempty"`
	Profile                string              `json:"profile,omitempty"`
	ReasoningEffort        string              `json:"reasoning_effort,omitempty"`
	ModelProvider          string              `json:"model_provider,omitempty"`
	Harness                string              `json:"harness,omitempty"`
	Sandbox                string              `json:"sandbox,omitempty"`
	Permission             string              `json:"permission,omitempty"`
	MaxQCRounds            int                 `json:"max_qc_rounds,omitempty"`
	MaxQCNegotiationRounds int                 `json:"max_qc_negotiation_rounds,omitempty"`
	MaxGatekeeperReworks   int                 `json:"max_gatekeeper_reworks,omitempty"`
	Criteria               map[string]string   `json:"criteria,omitempty"`
	CriteriaMasked         bool                `json:"criteria_masked,omitempty"`
	CriteriaDeferred       bool                `json:"criteria_deferred,omitempty"`
	Gatekeepers            []GatekeeperSummary `json:"gatekeepers,omitempty"`
	ToolIDs                []string            `json:"tool_ids,omitempty"`
	AllowedTools           []string            `json:"allowed_tools,omitempty"`
	DisallowedTools        []string            `json:"disallowed_tools,omitempty"`
	ToolCallQuota          map[string]int      `json:"tool_call_quota,omitempty"`
	SkillDirectories       []string            `json:"skill_directories,omitempty"`
	Skills                 []string            `json:"skills,omitempty"`
	DisabledSkills         []string            `json:"disabled_skills,omitempty"`
	Retry                  *RetrySummary       `json:"retry,omitempty"`
}

type FallbackSummary struct {
	Name       string   `json:"name"`
	On         []string `json:"on,omitempty"`
	Target     string   `json:"target,omitempty"`
	MaxReworks int      `json:"max_reworks,omitempty"`
	Artifacts  []string `json:"artifacts,omitempty"`
}

type workerConfigBuildOptions struct {
	requiredArch       string
	systemPrompt       string
	prompt             string
	systemPromptMasked bool
	promptMasked       bool
}

// WorkerConfigOption customizes BuildWorkerConfigSummary for a projection source.
type WorkerConfigOption func(*workerConfigBuildOptions)

// WithRequiredArch carries the dispatch-level architecture requirement into the summary.
func WithRequiredArch(arch string) WorkerConfigOption {
	return func(o *workerConfigBuildOptions) { o.requiredArch = strings.TrimSpace(arch) }
}

// WithPromptFallbacks supplies already-evaluated prompt strings. They are only used when the
// source cty value is neither sensitive nor deferred.
func WithPromptFallbacks(systemPrompt, prompt string) WorkerConfigOption {
	return func(o *workerConfigBuildOptions) {
		o.systemPrompt = systemPrompt
		o.prompt = prompt
	}
}

// WithPromptMasks forces the prompt fields to their redacted state. Dispatch persists cty values
// through the actor state store, which does not preserve value marks, so the NodeActor records
// sensitivity at dispatch time and replays it here.
func WithPromptMasks(systemPromptMasked, promptMasked bool) WorkerConfigOption {
	return func(o *workerConfigBuildOptions) {
		o.systemPromptMasked = systemPromptMasked
		o.promptMasked = promptMasked
	}
}

// BuildWorkerConfigSummary projects a worker config plus its resolved resources into the sanitized
// wire DTO. It is the single conversion shared by the NodeActor dispatch path and the control
// plane's static plan fallback.
func BuildWorkerConfigSummary(
	source string,
	worker workerspec.Config,
	sandboxes map[string]sandboxspec.SandboxConfig,
	harnesses map[string]harnessspec.HarnessConfig,
	providers map[string]provider.Config,
	opts ...WorkerConfigOption,
) *WorkerConfigSummary {
	var build workerConfigBuildOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&build)
		}
	}

	summary := &WorkerConfigSummary{
		Source:              source,
		Model:               worker.Model,
		Profile:             worker.Profile,
		ReasoningEffort:     worker.ReasoningEffort,
		UpstreamRef:         worker.UpstreamRef,
		UpstreamExpr:        worker.UpstreamExpr,
		BaseSHA:             worker.UpstreamSHA,
		RequiredArch:        build.requiredArch,
		Permission:          worker.Permission,
		WritablePaths:       cloneStrings(worker.WritablePaths),
		CheckpointRounds:    worker.CheckpointRounds,
		CheckpointToolCalls: worker.CheckpointToolCalls,
		MaxProtocolAttempts: worker.MaxProtocolAttempts,
		Retry:               retrySummary(worker.Retry),
		ToolIDs:             cloneStrings(worker.ToolIDs),
		MCPToolIDs:          cloneStrings(worker.MCPToolIDs),
		MCPResourceIDs:      cloneStrings(worker.MCPResourceIDs),
		TerminateToolID:     worker.TerminateToolID,
		AllowedTools:        cloneStrings(worker.AllowedTools),
		DisallowedTools:     cloneStrings(worker.DisallowedTools),
		ToolCallQuota:       cloneIntMap(worker.ToolCallQuota),
		SkillDirectories:    cloneStrings(worker.SkillDirectories),
		Skills:              cloneStrings(worker.Skills),
		DisabledSkills:      cloneStrings(worker.DisabledSkills),
	}
	if worker.TimeoutRaw != "" {
		summary.Timeout = worker.TimeoutRaw
	} else if worker.Timeout != nil {
		summary.Timeout = worker.Timeout.String()
	}
	if worker.CheckpointInterval > 0 {
		summary.CheckpointInterval = worker.CheckpointInterval.String()
	}

	summary.Sandbox = buildSandboxSummary(workerspec.BlockAddress(worker.Sandbox), sandboxes)
	summary.Harness = buildHarnessSummary(workerspec.BlockAddress(worker.Harness), harnesses)
	summary.ModelProvider = buildProviderSummary(workerspec.BlockAddress(worker.ModelProvider), providers)

	summary.Artifacts = artifactSummaries(worker.Artifacts)
	summary.Imports = importSummaries(worker.Imports)

	summary.SystemPrompt, summary.SystemPromptMasked, summary.SystemPromptDeferred =
		promptText(worker.SystemPrompt, build.systemPrompt)
	summary.Prompt, summary.PromptMasked, summary.PromptDeferred =
		promptText(worker.Prompt, build.prompt)
	if build.systemPromptMasked {
		summary.SystemPrompt, summary.SystemPromptMasked, summary.SystemPromptDeferred = redactedValue, true, false
	}
	if build.promptMasked {
		summary.Prompt, summary.PromptMasked, summary.PromptDeferred = redactedValue, true, false
	}

	summary.QC = qcSummary(worker)
	summary.Fallbacks = fallbackSummaries(worker.Fallbacks)
	return summary
}

// workerConfigSummaryFromDispatch is the NodeActor-side projection. A node that has never been
// dispatched has no summary at all.
func workerConfigSummaryFromDispatch(dispatch *DispatchSpec) *WorkerConfigSummary {
	if dispatch == nil {
		return nil
	}
	return BuildWorkerConfigSummary(
		"dispatch",
		dispatch.Worker,
		dispatch.Sandboxes,
		dispatch.Harnesses,
		dispatch.ModelProviders,
		WithRequiredArch(dispatch.RequiredArch),
		WithPromptFallbacks(dispatch.SystemPrompt, dispatch.Prompt),
		WithPromptMasks(dispatch.SystemPromptSensitive, dispatch.PromptSensitive),
	)
}

func buildSandboxSummary(address string, sandboxes map[string]sandboxspec.SandboxConfig) *ResolvedSandboxSummary {
	if strings.TrimSpace(address) == "" {
		return nil
	}
	out := &ResolvedSandboxSummary{Address: address}
	cfg, ok := lookupResource(sandboxes, address)
	if !ok {
		return out
	}
	out.Runtime = cfg.Runtime
	out.Image = cfg.Image
	out.Network = cfg.Network
	if cfg.Resources != nil {
		resources := *cfg.Resources
		resources.Devices = append([]sandboxspec.DeviceSpec(nil), cfg.Resources.Devices...)
		out.Resources = &resources
	}
	out.Constraints = append([]sandboxspec.ConstraintSpec(nil), cfg.Constraints...)
	out.Affinities = append([]sandboxspec.AffinitySpec(nil), cfg.Affinities...)
	for _, mount := range cfg.Mounts {
		out.Mounts = append(out.Mounts, SandboxMountSummary{
			Source:   mount.Source,
			Target:   mount.Target,
			ReadOnly: mount.ReadOnly,
		})
	}
	if cfg.ContainerNesting != nil {
		nesting := *cfg.ContainerNesting
		if nesting.Resources != nil {
			resources := *nesting.Resources
			resources.Devices = append([]sandboxspec.DeviceSpec(nil), nesting.Resources.Devices...)
			nesting.Resources = &resources
		}
		out.ContainerNesting = &nesting
	}
	return out
}

func buildHarnessSummary(address string, harnesses map[string]harnessspec.HarnessConfig) *ResolvedHarnessSummary {
	if strings.TrimSpace(address) == "" {
		return nil
	}
	out := &ResolvedHarnessSummary{Address: address}
	cfg, ok := lookupResource(harnesses, address)
	if !ok {
		return out
	}
	out.Name = cfg.Name
	out.Source = cfg.Source
	out.Version = cfg.Version
	out.Signature = string(cfg.Signature)
	out.EnvRefs = cloneStringMap(cfg.EnvRefs)
	if options, ok := sanitizeCtyToAny(cfg.Options, "").(map[string]any); ok && len(options) > 0 {
		out.Options = options
	}
	return out
}

func buildProviderSummary(address string, providers map[string]provider.Config) *ResolvedProviderSummary {
	if strings.TrimSpace(address) == "" {
		return nil
	}
	out := &ResolvedProviderSummary{Address: address}
	cfg, ok := lookupResource(providers, address)
	if !ok {
		return out
	}
	out.Type = string(cfg.Type)
	out.Endpoint = cfg.Endpoint
	if cfg.WireAPI != nil {
		out.WireAPI = string(*cfg.WireAPI)
	}
	if cfg.Transport != nil {
		out.Transport = string(*cfg.Transport)
	}
	if cfg.APIKeyRef != nil {
		out.APIKeyRef = strings.TrimSpace(*cfg.APIKeyRef)
	}
	if cfg.BearerTokenRef != nil {
		out.BearerTokenRef = strings.TrimSpace(*cfg.BearerTokenRef)
	}
	out.HasInlineAPIKey = cfg.APIKey != nil && strings.TrimSpace(*cfg.APIKey) != ""
	out.HasInlineBearerToken = cfg.BearerToken != nil && strings.TrimSpace(*cfg.BearerToken) != ""
	out.HeaderKeys = headerKeys(cfg.Headers)
	out.Retry = retrySummary(cfg.Retry)
	return out
}

func qcSummary(worker workerspec.Config) *WorkerQCSummary {
	qc := worker.QC
	if qc == nil {
		return nil
	}
	effective := workerspec.EffectiveQCSettings(worker)
	out := &WorkerQCSummary{
		Model:                  effective.Model,
		Profile:                effective.Profile,
		ReasoningEffort:        effective.ReasoningEffort,
		ModelProvider:          effective.ModelProvider,
		Harness:                effective.Harness,
		Sandbox:                effective.Sandbox,
		Permission:             qc.Permission,
		MaxQCRounds:            qc.MaxQCRounds,
		MaxQCNegotiationRounds: qc.MaxQCNegotiationRounds,
		MaxGatekeeperReworks:   qc.MaxGatekeeperReworks,
		ToolIDs:                cloneStrings(qc.ToolIDs),
		AllowedTools:           cloneStrings(qc.AllowedTools),
		DisallowedTools:        cloneStrings(qc.DisallowedTools),
		ToolCallQuota:          cloneIntMap(qc.ToolCallQuota),
		SkillDirectories:       cloneStrings(qc.SkillDirectories),
		Skills:                 cloneStrings(qc.Skills),
		DisabledSkills:         cloneStrings(qc.DisabledSkills),
		Retry:                  retrySummary(qc.Retry),
	}
	out.Criteria, out.CriteriaMasked, out.CriteriaDeferred = criteriaSummary(qc.Criteria)
	for _, gatekeeper := range qc.Gatekeepers {
		out.Gatekeepers = append(out.Gatekeepers, GatekeeperSummary{
			Name:             gatekeeper.Name,
			Command:          cloneStrings(gatekeeper.Command),
			WorkingDir:       gatekeeper.WorkingDir,
			Timeout:          gatekeeper.Timeout,
			ExpectExitCode:   gatekeeper.ExpectExitCode,
			RequireCleanTree: gatekeeper.RequireCleanTree,
		})
	}
	return out
}

func fallbackSummaries(fallbacks []workerspec.FallbackConfig) []FallbackSummary {
	if len(fallbacks) == 0 {
		return nil
	}
	out := make([]FallbackSummary, 0, len(fallbacks))
	for _, fallback := range fallbacks {
		out = append(out, FallbackSummary{
			Name:       fallback.Name,
			On:         cloneStrings(fallback.On),
			Target:     fallback.Target,
			MaxReworks: fallback.MaxReworks,
			Artifacts:  cloneStrings(fallback.Artifacts),
		})
	}
	return out
}

func artifactSummaries(artifacts map[string]workerspec.Artifact) []ArtifactDeclSummary {
	if len(artifacts) == 0 {
		return nil
	}
	out := make([]ArtifactDeclSummary, 0, len(artifacts))
	for _, artifact := range artifacts {
		out = append(out, ArtifactDeclSummary{Name: artifact.Name, Type: artifact.Type})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func importSummaries(imports map[string]workerspec.ImportArtifact) []ImportArtifactSummary {
	if len(imports) == 0 {
		return nil
	}
	out := make([]ImportArtifactSummary, 0, len(imports))
	for _, imported := range imports {
		out = append(out, ImportArtifactSummary{Name: imported.Name, Desc: imported.Desc})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func retrySummary(retry provider.RetryOverride) *RetrySummary {
	if retry.LifecycleRetries == nil && retry.ModelCallRetries == nil &&
		retry.Interval == nil && retry.MaxInterval == nil && len(retry.ErrorMessageRegex) == 0 {
		return nil
	}
	out := &RetrySummary{
		LifecycleRetries:  retry.LifecycleRetries,
		ModelCallRetries:  retry.ModelCallRetries,
		ErrorMessageRegex: cloneStrings(retry.ErrorMessageRegex),
	}
	if retry.Interval != nil {
		out.Interval = retry.Interval.String()
	}
	if retry.MaxInterval != nil {
		out.MaxInterval = retry.MaxInterval.String()
	}
	return out
}

// promptText extracts a prompt without ever leaking a sensitive or not-yet-known value. A
// sensitive source is fully replaced (never truncated) and flagged; a deferred source keeps an
// empty text and is flagged so the UI can explain the wait.
func promptText(val cty.Value, fallback string) (string, bool, bool) {
	if hasSensitiveMark(val) {
		return redactedValue, true, false
	}
	if val != cty.NilVal {
		unmarked, _ := val.UnmarkDeep()
		if !unmarked.IsKnown() {
			return "", false, true
		}
		if !unmarked.IsNull() && unmarked.Type().Equals(cty.String) {
			if text := unmarked.AsString(); strings.TrimSpace(text) != "" {
				return text, false, false
			}
		}
	}
	if fallback != "" {
		return fallback, false, false
	}
	return "", false, false
}

func criteriaSummary(val cty.Value) (map[string]string, bool, bool) {
	if val == cty.NilVal {
		return nil, false, false
	}
	if hasSensitiveMark(val) {
		return nil, true, false
	}
	unmarked, _ := val.UnmarkDeep()
	if !unmarked.IsKnown() {
		return nil, false, true
	}
	if unmarked.IsNull() || !unmarked.CanIterateElements() {
		return nil, false, false
	}
	out := make(map[string]string, unmarked.LengthInt())
	masked := false
	for iterator := unmarked.ElementIterator(); iterator.Next(); {
		key, value := iterator.Element()
		criteriaKey := key.AsString()
		text, valueMasked, _ := promptText(value, "")
		if valueMasked || isSensitiveKey(criteriaKey) {
			masked = true
			text = redactedValue
		}
		out[criteriaKey] = text
	}
	return out, masked, false
}

// sanitizeCtyToAny is the single recursive cty → JSON sanitizer. Sensitive marks and sensitive
// key names always win over the value, unknown values are labelled, and nulls disappear.
func sanitizeCtyToAny(val cty.Value, keyHint string) any {
	if val == cty.NilVal {
		return nil
	}
	if hasSensitiveMark(val) || isSensitiveKey(keyHint) {
		return redactedValue
	}
	if !val.IsKnown() {
		return deferredValue
	}
	if val.IsNull() {
		return nil
	}
	valueType := val.Type()
	switch {
	case valueType.IsObjectType(), valueType.IsMapType():
		out := make(map[string]any, val.LengthInt())
		for iterator := val.ElementIterator(); iterator.Next(); {
			key, element := iterator.Element()
			keyText := key.AsString()
			out[keyText] = sanitizeCtyToAny(element, keyText)
		}
		return out
	case valueType.IsListType(), valueType.IsTupleType(), valueType.IsSetType():
		out := make([]any, 0, val.LengthInt())
		for iterator := val.ElementIterator(); iterator.Next(); {
			_, element := iterator.Element()
			out = append(out, sanitizeCtyToAny(element, keyHint))
		}
		return out
	case valueType.Equals(cty.String):
		return val.AsString()
	case valueType.Equals(cty.Bool):
		return val.True()
	case valueType.Equals(cty.Number):
		return val.AsBigFloat().String()
	default:
		return nil
	}
}

// hasSensitiveMark accepts both marker spellings used in this repository: golden.SensitiveMark and
// the bare "sensitive" string carried by cty value marks.
func hasSensitiveMark(val cty.Value) bool {
	if val == cty.NilVal {
		return false
	}
	return val.HasMark(golden.SensitiveMark) || val.HasMark(sensitiveMarkKey)
}

func isSensitiveKey(key string) bool {
	if key == "" {
		return false
	}
	lower := strings.ToLower(key)
	for _, needle := range []string{
		"token", "secret", "password", "apikey", "api_key", "authorization", "privatekey", "private_key",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

// headerKeys returns sorted header names and never touches a header value.
func headerKeys(val cty.Value) []string {
	if val == cty.NilVal {
		return nil
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.CanIterateElements() {
		return nil
	}
	keys := make([]string, 0, unmarked.LengthInt())
	for iterator := unmarked.ElementIterator(); iterator.Next(); {
		key, _ := iterator.Element()
		keys = append(keys, key.AsString())
	}
	sort.Strings(keys)
	return keys
}

func lookupResource[T any](resources map[string]T, address string) (T, bool) {
	if len(resources) == 0 {
		return *new(T), false
	}
	if cfg, ok := resources[address]; ok {
		return cfg, true
	}
	for key, cfg := range resources {
		if strings.HasSuffix(key, "."+address) || planBlockAddress(key) == address {
			return cfg, true
		}
	}
	return *new(T), false
}

func planBlockAddress(address string) string {
	if idx := strings.Index(address, "["); idx >= 0 {
		return strings.TrimSpace(address[:idx])
	}
	return strings.TrimSpace(address)
}

func cloneStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	return append([]string(nil), values...)
}

func cloneIntMap(values map[string]int) map[string]int {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]int, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func cloneStringMap(values map[string]string) map[string]string {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]string, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}
