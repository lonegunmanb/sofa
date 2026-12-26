package sofahooks

import (
	"maps"
	"sort"
	"strings"

	"github.com/lonegunmanb/golden"
	run "github.com/lonegunmanb/sofa/internal/actor/run"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/provider"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/zclconf/go-cty/cty"
)

// redactedValue is the exact marker every sanitized secret renders as.
const redactedValue = "[REDACTED]"

// deferredValue marks a plan expression that is not known until an upstream node completes.
const deferredValue = "(known after apply)"

// sensitiveMarkKey is the bare mark key used for sensitivity across golden and cty values.
const sensitiveMarkKey = "sensitive"

type workerConfigBuildOptions struct {
	requiredArch         string
	systemPrompt         string
	prompt               string
	systemPromptMasked   bool
	promptMasked         bool
	grantedWritablePaths []string
}

// WithGrantedWritablePaths carries the node's accumulated temporary writable_paths grants (Issue #167).
func WithGrantedWritablePaths(paths []string) WorkerConfigOption {
	return func(o *workerConfigBuildOptions) { o.grantedWritablePaths = cloneStringsPreserveNil(paths) }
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
) *run.WorkerConfigSummary {
	var build workerConfigBuildOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&build)
		}
	}

	summary := &run.WorkerConfigSummary{
		Source:               source,
		Model:                worker.Model,
		Profile:              worker.Profile,
		ReasoningEffort:      worker.ReasoningEffort,
		UpstreamRef:          worker.UpstreamRef,
		UpstreamExpr:         worker.UpstreamExpr,
		BaseSHA:              worker.UpstreamSHA,
		RequiredArch:         build.requiredArch,
		Permission:           worker.Permission,
		WritablePaths:        cloneStrings(worker.WritablePaths),
		InitialWritablePaths: cloneStringsPreserveNil(worker.WritablePaths),
		GrantedWritablePaths: cloneStringsPreserveNil(build.grantedWritablePaths),
		CheckpointRounds:     worker.CheckpointRounds,
		CheckpointToolCalls:  worker.CheckpointToolCalls,
		MaxProtocolAttempts:  worker.MaxProtocolAttempts,
		Retry:                retrySummary(worker.Retry),
		ToolIDs:              cloneStrings(worker.ToolIDs),
		MCPToolIDs:           cloneStrings(worker.MCPToolIDs),
		MCPResourceIDs:       cloneStrings(worker.MCPResourceIDs),
		TerminateToolID:      worker.TerminateToolID,
		AllowedTools:         cloneStrings(worker.AllowedTools),
		DisallowedTools:      cloneStrings(worker.DisallowedTools),
		ToolCallQuota:        cloneIntMap(worker.ToolCallQuota),
		SkillDirectories:     cloneStrings(worker.SkillDirectories),
		Skills:               cloneStrings(worker.Skills),
		DisabledSkills:       cloneStrings(worker.DisabledSkills),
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

func buildSandboxSummary(address string, sandboxes map[string]sandboxspec.SandboxConfig) *run.ResolvedSandboxSummary {
	if strings.TrimSpace(address) == "" {
		return nil
	}
	out := &run.ResolvedSandboxSummary{Address: address}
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
		out.Mounts = append(out.Mounts, run.SandboxMountSummary{
			Source:   mount.Source,
			Target:   mount.Target,
			ReadOnly: mount.ReadOnly,
		})
	}
	if cfg.ContainerNesting != nil {
		nesting := *cfg.ContainerNesting
		nesting.Env = maps.Clone(cfg.ContainerNesting.Env)
		nesting.EnvRefs = maps.Clone(cfg.ContainerNesting.EnvRefs)
		if nesting.Resources != nil {
			resources := *nesting.Resources
			resources.Devices = append([]sandboxspec.DeviceSpec(nil), nesting.Resources.Devices...)
			nesting.Resources = &resources
		}
		out.ContainerNesting = &nesting
	}
	return out
}

func buildHarnessSummary(address string, harnesses map[string]harnessspec.HarnessConfig) *run.ResolvedHarnessSummary {
	if strings.TrimSpace(address) == "" {
		return nil
	}
	out := &run.ResolvedHarnessSummary{Address: address}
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

func buildProviderSummary(address string, providers map[string]provider.Config) *run.ResolvedProviderSummary {
	if strings.TrimSpace(address) == "" {
		return nil
	}
	out := &run.ResolvedProviderSummary{Address: address}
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

func qcSummary(worker workerspec.Config) *run.WorkerQCSummary {
	qc := worker.QC
	if qc == nil {
		return nil
	}
	effective := workerspec.EffectiveQCSettings(worker)
	out := &run.WorkerQCSummary{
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
		out.Gatekeepers = append(out.Gatekeepers, run.GatekeeperSummary{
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

func fallbackSummaries(fallbacks []workerspec.FallbackConfig) []run.FallbackSummary {
	if len(fallbacks) == 0 {
		return nil
	}
	out := make([]run.FallbackSummary, 0, len(fallbacks))
	for _, fallback := range fallbacks {
		out = append(out, run.FallbackSummary{
			Name:       fallback.Name,
			On:         cloneStrings(fallback.On),
			Target:     fallback.Target,
			MaxReworks: fallback.MaxReworks,
			Artifacts:  cloneStrings(fallback.Artifacts),
		})
	}
	return out
}

func artifactSummaries(artifacts map[string]workerspec.Artifact) []run.ArtifactDeclSummary {
	if len(artifacts) == 0 {
		return nil
	}
	out := make([]run.ArtifactDeclSummary, 0, len(artifacts))
	for _, artifact := range artifacts {
		out = append(out, run.ArtifactDeclSummary{Name: artifact.Name, Type: artifact.Type})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func importSummaries(imports map[string]workerspec.ImportArtifact) []run.ImportArtifactSummary {
	if len(imports) == 0 {
		return nil
	}
	out := make([]run.ImportArtifactSummary, 0, len(imports))
	for _, imported := range imports {
		out = append(out, run.ImportArtifactSummary{Name: imported.Name, Desc: imported.Desc})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func retrySummary(retry provider.RetryOverride) *run.RetrySummary {
	if retry.LifecycleRetries == nil && retry.ModelCallRetries == nil &&
		retry.Interval == nil && retry.MaxInterval == nil && len(retry.ErrorMessageRegex) == 0 {
		return nil
	}
	out := &run.RetrySummary{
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
	keys := make([]string, 0, len(resources))
	for key := range resources {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if strings.HasSuffix(key, "."+address) || planBlockAddress(key) == address {
			return resources[key], true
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

// cloneStringsPreserveNil preserves the Issue #47 tri-state: nil stays nil while an explicitly
// empty non-nil slice stays non-nil empty so JSON encodes [] rather than null.
func cloneStringsPreserveNil(values []string) []string {
	if values == nil {
		return nil
	}
	out := make([]string, len(values))
	copy(out, values)
	return out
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
