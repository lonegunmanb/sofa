package server

import (
	"context"
	"strings"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/actor/run/sofahooks"
	"github.com/lonegunmanb/sofa/internal/applyeval"
	"github.com/lonegunmanb/sofa/internal/diverge"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/provider"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	runnerpkg "github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/zclconf/go-cty/cty"
)

// sensitiveMarkKey is the bare sensitivity mark key shared by golden and cty values.
const sensitiveMarkKey = "sensitive"

// resolveStaticWorkerConfig projects the compiled plan of a Run into the worker config summary of
// an undispatched node (slice 113). It is strictly best-effort: a missing blob store, an absent
// plan archive, an unresolvable node or any evaluation failure degrades to (nil, nil, nil) so the
// node-detail read can never fail because of a read-only projection.
func (s *Server) resolveStaticWorkerConfig(
	ctx context.Context,
	runState *run.GetRunStateResp,
	summary *run.NodeRunSummary,
	canon string,
) (*run.WorkerConfigSummary, *NodeSessionDetail, *NodeSessionDetail) {
	if s == nil || s.cfg.BlobStore == nil || runState == nil {
		return nil, nil, nil
	}
	if strings.TrimSpace(runState.PlanBlobKey) == "" {
		return nil, nil, nil
	}
	loaded, err := s.loadPlanArchive(ctx, runState)
	if err != nil || loaded == nil || loaded.Plan == nil {
		return nil, nil, nil
	}
	planNode, scope, parents, prefix, ok := locatePlanNode(loaded.Plan, canon)
	if !ok {
		return nil, nil, nil
	}
	workerCfg, ok := staticEffectiveWorkerConfig(runState, summary, planNode, scope, parents, canon, prefix)
	if !ok {
		return nil, nil, nil
	}
	sandboxes, harnesses, providers := planResourceCatalogs(loaded.Plan)
	projected := sofahooks.BuildWorkerConfigSummary("plan", workerCfg, sandboxes, harnesses, providers)
	redactWorkerConfigSummary(projected, planSensitiveRedactor(loaded.Plan))
	workerSession, qcSession := staticSessionDetails(workerCfg)
	return projected, workerSession, qcSession
}

// staticEffectiveWorkerConfig materializes the worker config of an undispatched node, applying
// the persisted diverge overlay when one exists so the Config tab reflects the effective HCL.
func staticEffectiveWorkerConfig(
	runState *run.GetRunStateResp,
	summary *run.NodeRunSummary,
	planNode plan.NodeSpec,
	scope *plan.Plan,
	parents []*plan.Plan,
	canon, prefix string,
) (workerspec.Config, bool) {
	if override, ok := staticNodeOverride(runState, summary, canon); ok {
		if cfg, applied := overrideStaticWorkerConfig(planNode, scope, parents, canon, prefix, summary, override); applied {
			return cfg, true
		}
	}
	return staticWorkerConfig(planNode, scope, parents, canon)
}

// staticNodeOverride resolves the persisted overlay that governs a canonical node address. A
// dynamic instance address wins over its parent declaration, matching RunActor's dispatch lookup.
func staticNodeOverride(
	runState *run.GetRunStateResp,
	summary *run.NodeRunSummary,
	canon string,
) (run.PersistedNodeOverride, bool) {
	if runState == nil || len(runState.NodeOverrides) == 0 {
		return run.PersistedNodeOverride{}, false
	}
	candidates := []string{strings.TrimSpace(canon), planBlockAddr(canon)}
	if summary != nil {
		candidates = append(candidates, strings.TrimSpace(summary.ParentDynamicAddr))
	}
	for _, addr := range candidates {
		if addr == "" {
			continue
		}
		override, ok := runState.NodeOverrides[addr]
		if ok && strings.TrimSpace(override.OverlayHCL) != "" {
			return override, true
		}
	}
	return run.PersistedNodeOverride{}, false
}

// overrideStaticWorkerConfig runs the frozen diverge merger over the planned origin source and
// returns the effective worker configuration for a pending diverged node.
func overrideStaticWorkerConfig(
	planNode plan.NodeSpec,
	scope *plan.Plan,
	parents []*plan.Plan,
	canon, prefix string,
	summary *run.NodeRunSummary,
	override run.PersistedNodeOverride,
) (workerspec.Config, bool) {
	kind := planEditableKind(planNode.Kind, canon)
	shortName := planShortName(canon)
	if summary != nil && strings.TrimSpace(summary.ParentDynamicAddr) != "" {
		kind = "dynamic_worker"
		shortName = planShortName(summary.ParentDynamicAddr)
	}
	if kind != "worker" && kind != "dynamic_worker" {
		return workerspec.Config{}, false
	}
	evalCtx, err := scopeEvalContext(scope, parents)
	if err != nil || evalCtx == nil {
		return workerspec.Config{}, false
	}
	applied := diverge.ApplyHCLOverride(diverge.ApplyHCLOverrideRequest{
		NodeAddr:     canon,
		Kind:         kind,
		ShortName:    shortName,
		ModulePrefix: prefix,
		OriginalHCL:  planNode.Origin.Source,
		Override:     override.OverlayHCL,
		Mode:         override.Mode,
		EvalCtx:      evalCtx,
		Self:         cty.NilVal,
		Inherited:    workerspec.ResolveInheritedWorkerDefaults(evalCtx),
	})
	if len(applied.Diagnostics) > 0 {
		return workerspec.Config{}, false
	}
	if applied.Worker != nil {
		return *applied.Worker, true
	}
	key := dynamicInstanceKey(canon)
	for i := range applied.DynamicWorkers {
		if applied.DynamicWorkers[i].Name == key {
			return applied.DynamicWorkers[i].Config, true
		}
	}
	return workerspec.Config{}, false
}

// dispatchedWorkerConfigFromTask projects the worker config carried by a retained nib task. It is
// the live dispatch projection when no legacy NodeActor DispatchSpec is available.
func dispatchedWorkerConfigFromTask(resp *task.GetTaskResp) *run.WorkerConfigSummary {
	if resp == nil || !resp.Found || len(resp.Spec.Payload) == 0 {
		return nil
	}
	payload, err := runnerpkg.DecodeSofaWorkerTaskPayload(resp.Spec.Payload)
	if err != nil {
		return nil
	}
	summary := sofahooks.BuildWorkerConfigSummary(
		"dispatch",
		payload.Worker,
		payload.Sandboxes,
		payload.Harnesses,
		payload.ModelProviders,
	)
	if payload.GrantedWritablePaths != nil {
		summary.GrantedWritablePaths = append([]string{}, payload.GrantedWritablePaths...)
	}
	return summary
}

// staticWorkerConfig materializes the worker config declared by one plan node. Only the three
// worker-declaring kinds can be projected; every other kind (merge, action, ...) returns false.
func staticWorkerConfig(planNode plan.NodeSpec, scope *plan.Plan, parents []*plan.Plan, canon string) (workerspec.Config, bool) {
	if len(parents) > 0 && scope == nil {
		return workerspec.Config{}, false
	}
	switch planEditableKind(planNode.Kind, canon) {
	case "worker":
		evalCtx, err := scopeEvalContext(scope, parents)
		if err == nil && evalCtx != nil {
			opts := []applyeval.EvalOption{applyeval.WithPlan(scope)}
			if len(parents) > 0 {
				opts = append(opts, applyeval.WithParentPlans(parents...))
			}
			if cfg, evalErr := applyeval.EvalReadyWorker(evalCtx, planNode, opts...); evalErr == nil {
				return cfg, true
			}
		}
		cfg, decErr := applyeval.DecodeWorkerConfigFromPlanVal(planNode.Config, canon)
		if decErr != nil {
			return workerspec.Config{}, false
		}
		return cfg, true
	case "dynamic_worker":
		item, ok := dynamicWorkerItem(scope, parents, planNode, dynamicInstanceKey(canon))
		if !ok {
			return workerspec.Config{}, false
		}
		return item.Config, true
	case "serialized_worker":
		evalCtx, err := scopeEvalContext(scope, parents)
		if err != nil || evalCtx == nil {
			return workerspec.Config{}, false
		}
		cfg, unknown, err := applyeval.EvalSerializedWorkerSlice(
			evalCtx, planNode, dynamicInstanceKey(canon),
			workerspec.ResolveInheritedWorkerDefaults(evalCtx),
			applyeval.WithPlan(scope),
		)
		if err != nil || unknown {
			return workerspec.Config{}, false
		}
		return cfg, true
	default:
		return workerspec.Config{}, false
	}
}

// planResourceCatalogs builds the sandbox/harness/model_provider catalogs a static worker
// reference resolves against. Every module scope of the plan contributes, keyed by canonical
// address, block address and short name so a reference from any scope resolves.
func planResourceCatalogs(root *plan.Plan) (
	map[string]sandboxspec.SandboxConfig,
	map[string]harnessspec.HarnessConfig,
	map[string]provider.Config,
) {
	sandboxes := map[string]sandboxspec.SandboxConfig{}
	harnesses := map[string]harnessspec.HarnessConfig{}
	providers := map[string]provider.Config{}
	var walk func(p *plan.Plan, modulePrefix string)
	walk = func(p *plan.Plan, modulePrefix string) {
		if p == nil {
			return
		}
		for _, n := range p.Nodes() {
			canon := planNodeCanonical(n, modulePrefix)
			keys := []string{canon, planBlockAddr(canon), planShortName(canon)}
			switch n.Kind {
			case "sandbox":
				if cfg, ok := decodeSandboxNodeConfig(n.Config); ok {
					for _, key := range keys {
						sandboxes[key] = cfg
					}
				}
			case "harness":
				cfg := decodeHarnessNodeConfig(n.Config)
				for _, key := range keys {
					harnesses[key] = cfg
				}
			case "model_provider":
				cfg := decodeProviderNodeConfig(n.Config)
				for _, key := range keys {
					providers[key] = cfg
				}
			case "module":
				if n.Module != nil {
					walk(n.Module.Plan, canon)
				}
			}
		}
	}
	walk(root, "")
	return sandboxes, harnesses, providers
}

// decodeSandboxNodeConfig restores the read-only sandbox projection from a planned sandbox node.
func decodeSandboxNodeConfig(val cty.Value) (sandboxspec.SandboxConfig, bool) {
	unmarked, _ := val.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().IsObjectType() {
		return sandboxspec.SandboxConfig{}, false
	}
	cfg := sandboxspec.SandboxConfig{
		Runtime: planStringAttr(unmarked, "runtime"),
		Image:   planStringAttr(unmarked, "image"),
		Network: planStringAttr(unmarked, "network"),
		Driver:  planStringAttr(unmarked, "driver"),
	}
	if cfg.Network == "" {
		cfg.Network = "none"
	}
	if mounts := planAttr(unmarked, "mounts"); mounts != cty.NilVal && !mounts.IsNull() && mounts.IsKnown() && mounts.CanIterateElements() {
		for it := mounts.ElementIterator(); it.Next(); {
			_, m := it.Element()
			cfg.Mounts = append(cfg.Mounts, sandboxspec.MountSpec{
				Source:   planStringAttr(m, "source"),
				Target:   planStringAttr(m, "target"),
				ReadOnly: planBoolAttr(m, "read_only"),
				Overlay:  planBoolAttr(m, "overlay"),
			})
		}
	}
	if resources := planAttr(unmarked, "resources"); resources != cty.NilVal && !resources.IsNull() && resources.IsKnown() && resources.Type().IsObjectType() {
		cfg.Resources = &sandboxspec.ResourcesSpec{
			CPUs:   planStringAttr(resources, "cpus"),
			Memory: planStringAttr(resources, "memory"),
		}
	}
	if nesting := planAttr(unmarked, "container_nesting"); nesting != cty.NilVal && !nesting.IsNull() && nesting.IsKnown() && nesting.Type().IsObjectType() {
		cfg.ContainerNesting = &sandboxspec.ContainerNestingSpec{
			Runtime:        planStringAttr(nesting, "runtime"),
			Image:          planStringAttr(nesting, "image"),
			Privileged:     planBoolAttr(nesting, "privileged"),
			StartupTimeout: planStringAttr(nesting, "startup_timeout"),
			RegistryMirror: planStringAttr(nesting, "registry_mirror"),
		}
	}
	return cfg, true
}

// decodeHarnessNodeConfig restores the non-secret harness fields, keeping option marks intact so
// the sanitiser can redact sensitive values.
func decodeHarnessNodeConfig(val cty.Value) harnessspec.HarnessConfig {
	unmarked, _ := val.UnmarkDeep()
	sig := harnessspec.SignatureMode(planStringAttr(unmarked, "signature"))
	if sig == "" {
		sig = harnessspec.SignatureModeAuto
	}
	options := planAttr(val, "options")
	if options == cty.NilVal {
		options = cty.NullVal(cty.EmptyObject)
	}
	return harnessspec.HarnessConfig{
		Name:        planStringAttr(unmarked, "name"),
		Source:      planStringAttr(unmarked, "source"),
		SourceHost:  planStringAttr(unmarked, "source_host"),
		SourceOwner: planStringAttr(unmarked, "source_owner"),
		SourceRepo:  planStringAttr(unmarked, "source_repo"),
		Version:     planStringAttr(unmarked, "version"),
		Signature:   sig,
		EnvRefs:     planStringMapAttr(unmarked, "env_refs"),
		Options:     options,
	}
}

// decodeProviderNodeConfig restores the provider wiring. Inline credential values are decoded only
// so the projection can report their existence; they are never serialized.
func decodeProviderNodeConfig(val cty.Value) provider.Config {
	unmarked, _ := val.UnmarkDeep()
	cfg := provider.Config{
		Type:           provider.Type(planStringAttr(unmarked, "type")),
		Endpoint:       planStringAttr(unmarked, "endpoint"),
		Headers:        planAttr(val, "headers"),
		APIKey:         planOptionalStringPtr(unmarked, "api_key"),
		APIKeyRef:      planOptionalStringPtr(unmarked, "api_key_ref"),
		BearerToken:    planOptionalStringPtr(unmarked, "bearer_token"),
		BearerTokenRef: planOptionalStringPtr(unmarked, "bearer_token_ref"),
	}
	if wire := planOptionalStringPtr(unmarked, "wire_api"); wire != nil {
		value := provider.WireAPI(*wire)
		cfg.WireAPI = &value
	}
	if transport := planOptionalStringPtr(unmarked, "transport"); transport != nil {
		value := provider.Transport(*transport)
		cfg.Transport = &value
	}
	return cfg
}

// staticSessionDetails backfills the configured worker/QC session cards of an undispatched node.
// Runtime stays nil: nothing has executed yet, so there is no session log to digest.
func staticSessionDetails(worker workerspec.Config) (*NodeSessionDetail, *NodeSessionDetail) {
	workerSession := &NodeSessionDetail{
		Configured:      true,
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
	effective := workerspec.EffectiveQCSettings(worker)
	qcSession := &NodeSessionDetail{
		Configured:      true,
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

// planSensitiveRedactor collects the sensitive input-variable values of a compiled plan so the
// static projection can scrub any interpolated plaintext that outlived its cty mark.
func planSensitiveRedactor(root *plan.Plan) *redact.Redactor {
	secrets := collectSensitivePlanValues(root)
	if len(secrets) == 0 {
		return nil
	}
	return redact.New(secrets)
}

// collectSensitivePlanValues walks the plan context, node configs and module inputs, gathering
// every string leaf below a `sensitive` mark path.
func collectSensitivePlanValues(root *plan.Plan) []string {
	var secrets []string
	var walk func(p *plan.Plan)
	walk = func(p *plan.Plan) {
		if p == nil {
			return
		}
		for _, val := range p.Context() {
			secrets = append(secrets, sensitiveStringLeaves(val)...)
		}
		for _, n := range p.Nodes() {
			secrets = append(secrets, sensitiveStringLeaves(n.Config)...)
			if n.Module != nil {
				for _, val := range n.Module.Inputs {
					secrets = append(secrets, sensitiveStringLeaves(val)...)
				}
				walk(n.Module.Plan)
			}
		}
	}
	walk(root)
	return secrets
}

// sensitiveStringLeaves returns the string leaves under every sensitive mark path of val.
func sensitiveStringLeaves(val cty.Value) []string {
	if val == cty.NilVal {
		return nil
	}
	unmarked, pathMarks := val.UnmarkDeepWithPaths()
	var out []string
	for _, pathValueMarks := range pathMarks {
		if _, sensitive := pathValueMarks.Marks[sensitiveMarkKey]; !sensitive {
			continue
		}
		target := unmarked
		if len(pathValueMarks.Path) > 0 {
			applied, err := pathValueMarks.Path.Apply(unmarked)
			if err != nil {
				continue
			}
			target = applied
		}
		out = append(out, plainStringLeaves(target)...)
	}
	return out
}

// plainStringLeaves flattens every known string leaf of a value.
func plainStringLeaves(val cty.Value) []string {
	if val == cty.NilVal || !val.IsKnown() || val.IsNull() {
		return nil
	}
	val, _ = val.UnmarkDeep()
	if val.Type().Equals(cty.String) {
		text := val.AsString()
		if strings.TrimSpace(text) == "" {
			return nil
		}
		return []string{text}
	}
	if !val.CanIterateElements() {
		return nil
	}
	var out []string
	for it := val.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		out = append(out, plainStringLeaves(elem)...)
	}
	return out
}

// redactWorkerConfigSummary scrubs the free-text prompt and criteria fields. A redactor is only
// built when the plan actually declares sensitive variables; the summary never carries credential
// material in the first place, so this is a defensive second pass.
func redactWorkerConfigSummary(summary *run.WorkerConfigSummary, redactor *redact.Redactor) {
	if summary == nil || redactor == nil {
		return
	}
	if redacted, changed := redactField(summary.SystemPrompt, redactor); changed {
		summary.SystemPrompt = redacted
		summary.SystemPromptMasked = true
	}
	if redacted, changed := redactField(summary.Prompt, redactor); changed {
		summary.Prompt = redacted
		summary.PromptMasked = true
	}
	if summary.QC == nil {
		return
	}
	for key, value := range summary.QC.Criteria {
		if redacted, changed := redactField(value, redactor); changed {
			summary.QC.Criteria[key] = redacted
			summary.QC.CriteriaMasked = true
		}
	}
}

// redactField replaces the whole field with the uppercase marker when it carries a secret.
func redactField(text string, redactor *redact.Redactor) (string, bool) {
	if strings.TrimSpace(text) == "" {
		return text, false
	}
	scrubbed := redactor.Scrub(text)
	return redactedValueForProjection(), scrubbed != text
}

// redactedValueForProjection mirrors node.WorkerConfigSummary's marker without re-exporting it.
func redactedValueForProjection() string { return "[REDACTED]" }

// planStringAttr reads a known string attribute from a planned object.
func planStringAttr(val cty.Value, name string) string {
	attr := planAttr(val, name)
	if attr == cty.NilVal {
		return ""
	}
	unmarked, _ := attr.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().Equals(cty.String) {
		return ""
	}
	return unmarked.AsString()
}

// planAttr reads an attribute while keeping marks intact.
func planAttr(val cty.Value, name string) cty.Value {
	if val == cty.NilVal || val.IsNull() || !val.IsKnown() || !val.Type().IsObjectType() {
		return cty.NilVal
	}
	if !val.Type().HasAttribute(name) {
		return cty.NilVal
	}
	return val.GetAttr(name)
}

// planBoolAttr reads a known boolean attribute, defaulting to false.
func planBoolAttr(val cty.Value, name string) bool {
	attr := planAttr(val, name)
	if attr == cty.NilVal {
		return false
	}
	unmarked, _ := attr.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().Equals(cty.Bool) {
		return false
	}
	return unmarked.True()
}

// planStringMapAttr reads a known string map attribute.
func planStringMapAttr(val cty.Value, name string) map[string]string {
	attr := planAttr(val, name)
	if attr == cty.NilVal {
		return nil
	}
	unmarked, _ := attr.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.CanIterateElements() {
		return nil
	}
	out := make(map[string]string, unmarked.LengthInt())
	for it := unmarked.ElementIterator(); it.Next(); {
		key, value := it.Element()
		value, _ = value.UnmarkDeep()
		if !key.Type().Equals(cty.String) || !value.Type().Equals(cty.String) || value.IsNull() {
			continue
		}
		out[key.AsString()] = value.AsString()
	}
	return out
}

// planOptionalStringPtr reads an optional known string attribute.
func planOptionalStringPtr(val cty.Value, name string) *string {
	attr := planAttr(val, name)
	if attr == cty.NilVal {
		return nil
	}
	unmarked, _ := attr.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().Equals(cty.String) {
		return nil
	}
	text := unmarked.AsString()
	return &text
}
