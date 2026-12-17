package spec

import (
	"fmt"
	"math"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/golden"
	"github.com/lonegunmanb/sofa/internal/provider"
	corespec "github.com/lonegunmanb/sofa/internal/spec"
	"github.com/zclconf/go-cty/cty"
)

// ToolRegistry reports whether a tool id is registered in the current module. The planner's
// SofaConfig implements it; unit tests may omit it to skip tool validation.
type ToolRegistry interface {
	HasRegisteredTool(id string) bool
}

// OpinionToolID is the mandatory protocol tool every expert must be able to call, otherwise
// the duo-review protocol can never terminate.
const OpinionToolID = "sofa_arbitrator_submit_opinion"

// DefaultExpertPermission is the only permission mode experts accept.
const DefaultExpertPermission = "approve_all"

// ExpertConfig is the read-only session configuration of one expert.
type ExpertConfig struct {
	Harness          cty.Value
	HarnessName      string
	ModelProvider    cty.Value
	ModelProviderSet bool
	Model            string
	Profile          string
	ReasoningEffort  string
	Permission       string
	ToolIDs          []string
	ToolCallQuota    map[string]int
	AllowedTools     []string
	DisallowedTools  []string
	SkillDirectories []string
	Skills           []string
	DisabledSkills   []string
	Retry            provider.RetryOverride
}

// Clone returns a deep copy so callers can never mutate the planned snapshot.
func (e ExpertConfig) Clone() ExpertConfig {
	result := e
	result.ToolIDs = slices.Clone(e.ToolIDs)
	result.AllowedTools = slices.Clone(e.AllowedTools)
	result.DisallowedTools = slices.Clone(e.DisallowedTools)
	result.SkillDirectories = slices.Clone(e.SkillDirectories)
	result.Skills = slices.Clone(e.Skills)
	result.DisabledSkills = slices.Clone(e.DisabledSkills)
	if e.ToolCallQuota != nil {
		quota := make(map[string]int, len(e.ToolCallQuota))
		for name, limit := range e.ToolCallQuota {
			quota[name] = limit
		}
		result.ToolCallQuota = quota
	}
	result.Retry = cloneRetryOverride(e.Retry)
	return result
}

// DuoReviewConfig is the planned configuration of a `duo_review` arbitrator.
type DuoReviewConfig struct {
	TriggerAfterRound             int
	MaxArbitrations               int
	FreshQCAfterArbitration       bool
	RequireHumanConfirmOnOverride bool
	Expert1                       ExpertConfig
	Expert2                       ExpertConfig
}

// Clone returns a deep copy so callers can never mutate the planned snapshot.
func (d DuoReviewConfig) Clone() DuoReviewConfig {
	return DuoReviewConfig{
		TriggerAfterRound:             d.TriggerAfterRound,
		MaxArbitrations:               d.MaxArbitrations,
		FreshQCAfterArbitration:       d.FreshQCAfterArbitration,
		RequireHumanConfirmOnOverride: d.RequireHumanConfirmOnOverride,
		Expert1:                       d.Expert1.Clone(),
		Expert2:                       d.Expert2.Clone(),
	}
}

// ArbitratorConfig is the plan-time snapshot of one arbitrator block.
type ArbitratorConfig struct {
	Address   string
	Type      string
	Name      string
	DuoReview *DuoReviewConfig
}

// Value publishes `{ address, kind, type, name }` under `arbitrator.<type>.<name>`.
func (c ArbitratorConfig) Value() cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal(c.Address),
		"kind":    cty.StringVal(Kind),
		"type":    cty.StringVal(c.Type),
		"name":    cty.StringVal(c.Name),
	})
}

// Clone returns a deep copy so callers can never mutate the planned snapshot.
func (c ArbitratorConfig) Clone() ArbitratorConfig {
	result := c
	if c.DuoReview != nil {
		duo := c.DuoReview.Clone()
		result.DuoReview = &duo
	}
	return result
}

// ArbitratorBlock plans `arbitrator "<type>" "<name>"`.
type ArbitratorBlock struct {
	*golden.BaseBlock
	planned      ArbitratorConfig
	plannedValue cty.Value
	plannedSet   bool
}

var (
	_ golden.Block        = (*ArbitratorBlock)(nil)
	_ golden.PlanBlock    = (*ArbitratorBlock)(nil)
	_ golden.CustomDecode = (*ArbitratorBlock)(nil)
)

// BaseValues publishes exactly `{ address, kind, type, name }` so the block is reachable as
// `arbitrator.<type>.<name>` without golden's random `id`, which would otherwise leak into
// every consumer of the three-segment address.
func (b *ArbitratorBlock) BaseValues() map[string]cty.Value {
	if !b.plannedSet {
		return map[string]cty.Value{
			"address": cty.DynamicVal,
			"kind":    cty.DynamicVal,
			"type":    cty.DynamicVal,
			"name":    cty.DynamicVal,
		}
	}
	return b.plannedValue.AsValueMap()
}

// Type returns the first label, so `arbitrator.duo_review.<name>` keeps three segments.
func (b *ArbitratorBlock) Type() string {
	if b.BaseBlock != nil {
		if block := b.HclBlock(); block != nil && len(block.Labels) > 0 {
			if arbType := block.Labels[0]; arbType != "" {
				return arbType
			}
		}
	}
	return TypeDuoReview
}

func (b *ArbitratorBlock) BlockType() string       { return BlockName }
func (b *ArbitratorBlock) AddressLength() int      { return 3 }
func (b *ArbitratorBlock) CanExecutePrePlan() bool { return false }

// ArbitratorConfig returns the plan-time snapshot of the decoded block.
func (b *ArbitratorBlock) ArbitratorConfig() ArbitratorConfig { return b.planned.Clone() }

func (b *ArbitratorBlock) Decode(block *golden.HclBlock, baseCtx *hcl.EvalContext) error {
	b.planned = ArbitratorConfig{}
	b.plannedValue = cty.NilVal
	b.plannedSet = false

	planned, err := decodeArbitrator(block, baseCtx)
	if err != nil {
		return err
	}
	planned.Address = b.Address()
	b.planned = planned
	return nil
}

func (b *ArbitratorBlock) ExecuteDuringPlan() error {
	if registry, ok := b.Config().(ToolRegistry); ok {
		if err := validateExpertTools(b.planned, registry); err != nil {
			return err
		}
	}
	b.plannedValue = b.planned.Value()
	b.plannedSet = true
	return nil
}

// Values publishes the arbitrator value for golden's `arbitrator.<type>.<name>` evaluation
// tree. It must never implement golden.SingleValueBlock.
func (b *ArbitratorBlock) Values() map[string]cty.Value {
	if !b.plannedSet {
		return nil
	}
	return b.plannedValue.AsValueMap()
}

var (
	arbitratorAttributes = map[string]struct{}{
		"trigger_after_round":               {},
		"max_arbitrations":                  {},
		"fresh_qc_after_arbitration":        {},
		"require_human_confirm_on_override": {},
	}
	arbitratorNestedBlockTypes = map[string]struct{}{
		"expert1": {},
		"expert2": {},
	}
	expertAttributes = map[string]struct{}{
		"harness":           {},
		"model_provider":    {},
		"model":             {},
		"profile":           {},
		"reasoning_effort":  {},
		"permission":        {},
		"tool_ids":          {},
		"tool_call_quota":   {},
		"allowed_tools":     {},
		"disallowed_tools":  {},
		"skill_directories": {},
		"skills":            {},
		"disabled_skills":   {},
	}
	expertNestedBlockTypes = map[string]struct{}{
		"retry": {},
	}
	retryAllowedAttrs = map[string]struct{}{
		"lifecycle_retries":    {},
		"model_call_retries":   {},
		"interval_seconds":     {},
		"max_interval_seconds": {},
		"error_message_regex":  {},
	}
)

func decodeArbitrator(block *golden.HclBlock, baseCtx *hcl.EvalContext) (ArbitratorConfig, error) {
	if block == nil {
		return ArbitratorConfig{}, fail("arbitrator block is missing")
	}
	if len(block.Labels) != 2 {
		return ArbitratorConfig{}, fail("arbitrator block requires exactly one type label and one name label")
	}
	arbitratorType := block.Labels[0]
	if !IsRegisteredType(arbitratorType) {
		return ArbitratorConfig{}, fail("unregistered arbitrator: %s", arbitratorType)
	}
	name := block.Labels[1]
	if err := validateSafeLabel(name, fmt.Sprintf("arbitrator %s block", arbitratorType)); err != nil {
		return ArbitratorConfig{}, err
	}
	if err := validateArbitratorSurface(block); err != nil {
		return ArbitratorConfig{}, err
	}

	expanded := block
	if hasDynamicBlocks(block) {
		var err error
		expanded, err = block.ExpandDynamicBlocks(baseCtx)
		if err != nil {
			return ArbitratorConfig{}, err
		}
		// Re-validate so a `dynamic "config"` cannot smuggle an unsupported nested block
		// past the pre-expansion allowlist check.
		if err := validateArbitratorSurface(expanded); err != nil {
			return ArbitratorConfig{}, err
		}
	}

	quoted := fmt.Sprintf("arbitrator %q %q", arbitratorType, name)
	duoReview, err := decodeDuoReview(expanded, baseCtx, quoted)
	if err != nil {
		return ArbitratorConfig{}, err
	}
	return ArbitratorConfig{
		Type:      arbitratorType,
		Name:      name,
		DuoReview: &duoReview,
	}, nil
}

func validateArbitratorSurface(block *golden.HclBlock) error {
	for _, attribute := range sortedKeys(block.Attributes()) {
		if _, ok := arbitratorAttributes[attribute]; ok {
			continue
		}
		if golden.MetaAttributeNames.Contains(attribute) {
			continue
		}
		return fail("unsupported argument %q in arbitrator block", attribute)
	}
	for _, nested := range block.NestedBlocks() {
		if _, ok := arbitratorNestedBlockTypes[nested.Type]; ok {
			continue
		}
		if golden.MetaNestedBlockNames.Contains(nested.Type) {
			continue
		}
		return fail("unsupported block type %q in arbitrator block", nested.Type)
	}
	return nil
}

func decodeDuoReview(block *golden.HclBlock, ctx *hcl.EvalContext, quoted string) (DuoReviewConfig, error) {
	cfg := DuoReviewConfig{
		TriggerAfterRound:             DefaultTriggerAfterRound,
		MaxArbitrations:               DefaultMaxArbitrations,
		FreshQCAfterArbitration:       DefaultFreshQCAfterArbitration,
		RequireHumanConfirmOnOverride: DefaultRequireHumanOnOverride,
	}

	trigger, set, err := optionalWholeIntPtr(block, ctx, "trigger_after_round", quoted)
	if err != nil {
		return cfg, fail("%s trigger_after_round must be a positive integer", quoted)
	}
	if set {
		if *trigger <= 0 {
			return cfg, fail("%s trigger_after_round must be a positive integer", quoted)
		}
		cfg.TriggerAfterRound = *trigger
	}

	maxArbitrations, maxSet, err := optionalWholeIntPtr(block, ctx, "max_arbitrations", quoted)
	if err != nil {
		return cfg, fail("%s max_arbitrations must be a positive integer", quoted)
	}
	if maxSet {
		if *maxArbitrations < 1 {
			return cfg, fail("%s max_arbitrations must be a positive integer", quoted)
		}
		cfg.MaxArbitrations = *maxArbitrations
	}

	if cfg.FreshQCAfterArbitration, err = optionalBool(block, ctx, "fresh_qc_after_arbitration", DefaultFreshQCAfterArbitration, quoted); err != nil {
		return cfg, err
	}
	if cfg.RequireHumanConfirmOnOverride, err = optionalBool(block, ctx, "require_human_confirm_on_override", DefaultRequireHumanOnOverride, quoted); err != nil {
		return cfg, err
	}

	experts := map[string]*golden.HclBlock{}
	for _, nested := range block.NestedBlocks() {
		switch nested.Type {
		case "expert1", "expert2":
			if len(nested.Labels) != 0 {
				return cfg, fail("%s block does not accept labels", nested.Type)
			}
			if _, duplicate := experts[nested.Type]; duplicate {
				return cfg, fail("%s allows at most one %s block", quoted, nested.Type)
			}
			experts[nested.Type] = nested
		}
	}
	expert1, ok := experts["expert1"]
	if !ok {
		return cfg, fail("%s requires both expert1 and expert2 blocks", quoted)
	}
	expert2, ok := experts["expert2"]
	if !ok {
		return cfg, fail("%s requires both expert1 and expert2 blocks", quoted)
	}
	if cfg.Expert1, err = decodeExpert(expert1, ctx, quoted, "expert1"); err != nil {
		return cfg, err
	}
	if cfg.Expert2, err = decodeExpert(expert2, ctx, quoted, "expert2"); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func decodeExpert(block *golden.HclBlock, ctx *hcl.EvalContext, quoted, label string) (ExpertConfig, error) {
	scope := fmt.Sprintf("%s %s", quoted, label)
	if err := validateNestedBlockSchema(block, label, expertAttributes, expertNestedBlockTypes); err != nil {
		return ExpertConfig{}, err
	}

	var cfg ExpertConfig
	var err error
	if cfg.Harness, err = optionalBlockReference(block, ctx, "harness", "harness", scope); err != nil {
		return ExpertConfig{}, err
	}
	cfg.HarnessName = referenceName(cfg.Harness)

	if cfg.ModelProvider, cfg.ModelProviderSet, err = decodeModelProviderReference(block, ctx, scope); err != nil {
		return ExpertConfig{}, err
	}

	if cfg.Model, err = requiredExpertModel(block, ctx, scope); err != nil {
		return ExpertConfig{}, err
	}
	if cfg.Profile, _, err = optionalKnownString(block, ctx, "profile", scope); err != nil {
		return ExpertConfig{}, err
	}
	if cfg.ReasoningEffort, _, err = optionalKnownString(block, ctx, "reasoning_effort", scope); err != nil {
		return ExpertConfig{}, err
	}

	cfg.Permission = DefaultExpertPermission
	permission, permissionSet, err := optionalKnownString(block, ctx, "permission", scope)
	if err != nil {
		return ExpertConfig{}, err
	}
	if permissionSet {
		if permission != DefaultExpertPermission {
			return ExpertConfig{}, fail("%s permission must be %s", scope, DefaultExpertPermission)
		}
		cfg.Permission = permission
	}

	if cfg.ToolIDs, err = optionalKnownStringList(block, ctx, "tool_ids", scope, true); err != nil {
		return ExpertConfig{}, err
	}
	if cfg.ToolCallQuota, err = optionalIntMap(block, ctx, "tool_call_quota", scope); err != nil {
		return ExpertConfig{}, err
	}
	if err := validateToolCallQuota(cfg.ToolCallQuota, cfg.ToolIDs, scope); err != nil {
		return ExpertConfig{}, err
	}
	if cfg.AllowedTools, err = optionalKnownStringList(block, ctx, "allowed_tools", scope, true); err != nil {
		return ExpertConfig{}, err
	}
	if cfg.DisallowedTools, err = optionalKnownStringList(block, ctx, "disallowed_tools", scope, true); err != nil {
		return ExpertConfig{}, err
	}
	if cfg.SkillDirectories, err = optionalKnownStringList(block, ctx, "skill_directories", scope, true); err != nil {
		return ExpertConfig{}, err
	}
	if cfg.Skills, err = optionalKnownStringList(block, ctx, "skills", scope, true); err != nil {
		return ExpertConfig{}, err
	}
	if cfg.DisabledSkills, err = optionalKnownStringList(block, ctx, "disabled_skills", scope, true); err != nil {
		return ExpertConfig{}, err
	}

	var retryBlock *golden.HclBlock
	for _, nested := range block.NestedBlocks() {
		if nested.Type != "retry" {
			continue
		}
		if retryBlock != nil {
			return ExpertConfig{}, fail("%s allows at most one retry block", scope)
		}
		retryBlock = nested
	}
	if retryBlock != nil {
		if cfg.Retry, err = decodeRetry(retryBlock, ctx, label+" retry"); err != nil {
			return ExpertConfig{}, err
		}
	}
	return cfg, nil
}

// decodeModelProviderReference distinguishes "argument omitted" (eligible for module
// singleton inheritance) from "explicit null" (the expert opts out of inference).
func decodeModelProviderReference(block *golden.HclBlock, ctx *hcl.EvalContext, scope string) (cty.Value, bool, error) {
	attribute, ok := block.Attributes()["model_provider"]
	if !ok {
		return cty.NullVal(cty.EmptyObject), false, nil
	}
	value, diags := attribute.Expr.Value(ctx)
	if diags.HasErrors() {
		return cty.NilVal, false, diags
	}
	unmarked, _ := value.UnmarkDeep()
	if unmarked.IsNull() {
		return cty.NullVal(cty.EmptyObject), true, nil
	}
	if err := corespec.ValidateBlockReference(value, "model_provider", scope+" model_provider"); err != nil {
		return cty.NilVal, false, err
	}
	return value, true, nil
}

// requiredExpertModel enforces a non-blank `model`, matching the frozen diagnostic wording.
func requiredExpertModel(block *golden.HclBlock, ctx *hcl.EvalContext, scope string) (string, error) {
	attribute, ok := block.Attributes()["model"]
	if !ok {
		return "", fail("%s model is required", scope)
	}
	value, diags := attribute.Expr.Value(ctx)
	if diags.HasErrors() {
		return "", diags
	}
	unmarked, _ := value.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().Equals(cty.String) {
		return "", fail("%s model is required", scope)
	}
	model := strings.TrimSpace(unmarked.AsString())
	if model == "" {
		return "", fail("%s model is required", scope)
	}
	return model, nil
}

// referenceName reads the `name` attribute published by the referenced singleton block.
func referenceName(value cty.Value) string {
	if value == cty.NilVal {
		return ""
	}
	unmarked, _ := value.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().IsObjectType() {
		return ""
	}
	if !unmarked.Type().HasAttribute("name") {
		return ""
	}
	name := unmarked.GetAttr("name")
	if name.IsNull() || !name.IsKnown() || !name.Type().Equals(cty.String) {
		return ""
	}
	return strings.TrimSpace(name.AsString())
}

func validateExpertTools(cfg ArbitratorConfig, registry ToolRegistry) error {
	if cfg.DuoReview == nil {
		return nil
	}
	quoted := fmt.Sprintf("arbitrator %q %q", cfg.Type, cfg.Name)
	experts := []struct {
		label string
		cfg   ExpertConfig
	}{
		{label: "expert1", cfg: cfg.DuoReview.Expert1},
		{label: "expert2", cfg: cfg.DuoReview.Expert2},
	}
	for _, expert := range experts {
		scope := fmt.Sprintf("%s %s", quoted, expert.label)
		for _, id := range expert.cfg.ToolIDs {
			if !registry.HasRegisteredTool(id) {
				return fail("%s tool_id %q is not registered", scope, id)
			}
		}
		// The protocol can only terminate when experts may submit opinions: an allowlist
		// that excludes the opinion tool, or a denylist that blocks it, would deadlock.
		if len(expert.cfg.AllowedTools) > 0 && !slices.ContainsFunc(expert.cfg.AllowedTools, func(filter string) bool {
			return matchesCustomTool(filter, OpinionToolID)
		}) {
			return fail("%s allowed_tools must include %s so the arbitration protocol can terminate", scope, OpinionToolID)
		}
		if slices.ContainsFunc(expert.cfg.DisallowedTools, func(filter string) bool {
			return matchesCustomTool(filter, OpinionToolID)
		}) {
			return fail("%s disallowed_tools must not exclude %s", scope, OpinionToolID)
		}
	}
	return nil
}

func matchesCustomTool(filter, name string) bool {
	return filter == name || filter == "custom:"+name || filter == "custom:*"
}

func validateToolCallQuota(quota map[string]int, sessionToolIDs []string, scope string) error {
	for _, toolName := range sortedKeys(quota) {
		if strings.TrimSpace(toolName) == "" {
			return fail("%s tool_call_quota must not contain an empty tool name", scope)
		}
		if quota[toolName] < 0 {
			return fail("%s tool_call_quota for %q must be non-negative", scope, toolName)
		}
		if strings.HasPrefix(toolName, "mcp_tool_") {
			return fail("%s tool_call_quota does not support mcp tool id %q", scope, toolName)
		}
		if strings.HasPrefix(toolName, "tool_") && !slices.Contains(sessionToolIDs, toolName) {
			return fail("%s tool_call_quota references tool id %q that is not configured for this expert", scope, toolName)
		}
	}
	return nil
}

func cloneRetryOverride(retry provider.RetryOverride) provider.RetryOverride {
	result := retry
	if retry.LifecycleRetries != nil {
		value := *retry.LifecycleRetries
		result.LifecycleRetries = &value
	}
	if retry.ModelCallRetries != nil {
		value := *retry.ModelCallRetries
		result.ModelCallRetries = &value
	}
	if retry.Interval != nil {
		value := *retry.Interval
		result.Interval = &value
	}
	if retry.MaxInterval != nil {
		value := *retry.MaxInterval
		result.MaxInterval = &value
	}
	result.ErrorMessageRegex = slices.Clone(retry.ErrorMessageRegex)
	return result
}

func fail(format string, args ...any) error {
	return fmt.Errorf(format, args...)
}

func validateSafeLabel(label, scope string) error {
	if strings.TrimSpace(label) == "" {
		return fail("%s name must not be empty", scope)
	}
	return nil
}

func hasDynamicBlocks(block *golden.HclBlock) bool {
	if block == nil {
		return false
	}
	for _, nested := range block.NestedBlocks() {
		if nested.Type == "dynamic" || hasDynamicBlocks(nested) {
			return true
		}
	}
	return false
}

// validateNestedBlockSchema rejects unknown arguments and nested blocks inside an expert (or
// the `retry` block), whitelisting golden meta blocks instead of re-implementing them.
func validateNestedBlockSchema(
	block *golden.HclBlock,
	scope string,
	allowedAttrs map[string]struct{},
	allowedNested map[string]struct{},
) error {
	for _, name := range sortedKeys(block.Attributes()) {
		if _, ok := allowedAttrs[name]; ok {
			continue
		}
		if golden.MetaAttributeNames.Contains(name) {
			continue
		}
		return fail("unsupported argument %q in %s block", name, scope)
	}
	for _, nested := range block.NestedBlocks() {
		if nested.Type == "dynamic" {
			if len(nested.Labels) != 1 {
				return fail("unsupported block type %q in %s block", nested.Type, scope)
			}
			if _, ok := allowedNested[nested.Labels[0]]; !ok {
				return fail("unsupported block type %q in %s block", nested.Labels[0], scope)
			}
			continue
		}
		if _, ok := allowedNested[nested.Type]; ok {
			continue
		}
		if golden.MetaNestedBlockNames.Contains(nested.Type) {
			continue
		}
		return fail("unsupported block type %q in %s block", nested.Type, scope)
	}
	return nil
}

func decodeRetry(block *golden.HclBlock, ctx *hcl.EvalContext, scope string) (provider.RetryOverride, error) {
	if len(block.Labels) != 0 {
		return provider.RetryOverride{}, fail("%s block does not accept labels", scope)
	}
	if err := validateNestedBlockSchema(block, scope, retryAllowedAttrs, nil); err != nil {
		return provider.RetryOverride{}, err
	}

	var override provider.RetryOverride
	if value, set, err := optionalWholeIntPtr(block, ctx, "lifecycle_retries", scope); err != nil {
		return provider.RetryOverride{}, err
	} else if set {
		override.LifecycleRetries = value
	}
	if value, set, err := optionalWholeIntPtr(block, ctx, "model_call_retries", scope); err != nil {
		return provider.RetryOverride{}, err
	} else if set {
		override.ModelCallRetries = value
	}
	if value, set, err := optionalSecondsPtr(block, ctx, "interval_seconds", scope); err != nil {
		return provider.RetryOverride{}, err
	} else if set {
		override.Interval = value
	}
	if value, set, err := optionalSecondsPtr(block, ctx, "max_interval_seconds", scope); err != nil {
		return provider.RetryOverride{}, err
	} else if set {
		override.MaxInterval = value
	}
	regexes, err := optionalKnownStringList(block, ctx, "error_message_regex", scope, true)
	if err != nil {
		return provider.RetryOverride{}, err
	}
	override.ErrorMessageRegex = regexes

	if _, err := provider.MergeRetry(provider.DefaultRetryPolicy(), override); err != nil {
		return provider.RetryOverride{}, fmt.Errorf("%s: %w", scope, err)
	}
	return override, nil
}

func optionalKnownString(block *golden.HclBlock, ctx *hcl.EvalContext, name, scope string) (string, bool, error) {
	attribute, ok := block.Attributes()[name]
	if !ok {
		return "", false, nil
	}
	value, diags := attribute.Expr.Value(ctx)
	if diags.HasErrors() {
		return "", false, diags
	}
	unmarked, _ := value.UnmarkDeep()
	if unmarked.IsNull() {
		return "", false, nil
	}
	if !unmarked.IsWhollyKnown() {
		return "", false, fail("%s %s must be known during plan", scope, name)
	}
	if !unmarked.Type().Equals(cty.String) {
		return "", false, fail("%s %s must be a string", scope, name)
	}
	return unmarked.AsString(), true, nil
}

func optionalBlockReference(block *golden.HclBlock, ctx *hcl.EvalContext, name, expectedKind, scope string) (cty.Value, error) {
	attribute, ok := block.Attributes()[name]
	if !ok {
		return cty.NullVal(cty.EmptyObject), nil
	}
	value, diags := attribute.Expr.Value(ctx)
	if diags.HasErrors() {
		return cty.NilVal, diags
	}
	unmarked, _ := value.UnmarkDeep()
	if unmarked.IsNull() {
		return cty.NullVal(cty.EmptyObject), nil
	}
	if err := corespec.ValidateBlockReference(value, expectedKind, scope+" "+name); err != nil {
		return cty.NilVal, err
	}
	return value, nil
}

func optionalKnownStringList(block *golden.HclBlock, ctx *hcl.EvalContext, name, scope string, rejectBlank bool) ([]string, error) {
	attribute, ok := block.Attributes()[name]
	if !ok {
		return nil, nil
	}
	value, diags := attribute.Expr.Value(ctx)
	if diags.HasErrors() {
		return nil, diags
	}
	unmarked, _ := value.UnmarkDeep()
	if unmarked.IsNull() {
		return nil, nil
	}
	field := scope + " " + name
	if !unmarked.IsWhollyKnown() {
		return nil, fail("%s must be wholly known during plan", field)
	}
	valueType := unmarked.Type()
	if !valueType.IsListType() && !valueType.IsTupleType() && !valueType.IsSetType() {
		return nil, fail("%s must be a list of strings", field)
	}
	result := make([]string, 0, unmarked.LengthInt())
	for iterator := unmarked.ElementIterator(); iterator.Next(); {
		_, item := iterator.Element()
		if item.IsNull() || !item.Type().Equals(cty.String) {
			return nil, fail("%s elements must be non-null strings", field)
		}
		text := item.AsString()
		if rejectBlank && strings.TrimSpace(text) == "" {
			return nil, fail("%s must not contain empty strings", field)
		}
		result = append(result, text)
	}
	return result, nil
}

func optionalIntMap(block *golden.HclBlock, ctx *hcl.EvalContext, name, scope string) (map[string]int, error) {
	attribute, ok := block.Attributes()[name]
	if !ok {
		return nil, nil
	}
	value, diags := attribute.Expr.Value(ctx)
	if diags.HasErrors() {
		return nil, diags
	}
	unmarked, _ := value.UnmarkDeep()
	if unmarked.IsNull() {
		return nil, nil
	}
	if !unmarked.IsWhollyKnown() {
		return nil, fail("%s %s must be wholly known during plan", scope, name)
	}
	if !unmarked.Type().IsMapType() && !unmarked.Type().IsObjectType() {
		return nil, fail("%s %s must be a map of integers", scope, name)
	}
	result := make(map[string]int, unmarked.LengthInt())
	for iterator := unmarked.ElementIterator(); iterator.Next(); {
		key, item := iterator.Element()
		number, err := ctyToWholeInt(item, fmt.Sprintf("%s %s[%q]", scope, name, key.AsString()))
		if err != nil {
			return nil, err
		}
		result[key.AsString()] = number
	}
	return result, nil
}

func optionalWholeIntPtr(block *golden.HclBlock, ctx *hcl.EvalContext, name, scope string) (*int, bool, error) {
	attribute, ok := block.Attributes()[name]
	if !ok {
		return nil, false, nil
	}
	value, diags := attribute.Expr.Value(ctx)
	if diags.HasErrors() {
		return nil, false, diags
	}
	unmarked, _ := value.UnmarkDeep()
	if unmarked.IsNull() {
		return nil, false, nil
	}
	number, err := ctyToWholeInt(unmarked, scope+" "+name)
	if err != nil {
		return nil, false, err
	}
	return &number, true, nil
}

func optionalSecondsPtr(block *golden.HclBlock, ctx *hcl.EvalContext, name, scope string) (*time.Duration, bool, error) {
	value, set, err := optionalWholeIntPtr(block, ctx, name, scope)
	if err != nil || !set {
		return nil, set, err
	}
	if *value < 0 || int64(*value) > int64(math.MaxInt64/int64(time.Second)) {
		return nil, false, fail("%s %s is out of range", scope, name)
	}
	duration := time.Duration(*value) * time.Second
	return &duration, true, nil
}

func optionalBool(block *golden.HclBlock, ctx *hcl.EvalContext, name string, defaultValue bool, scope string) (bool, error) {
	attribute, ok := block.Attributes()[name]
	if !ok {
		return defaultValue, nil
	}
	value, diags := attribute.Expr.Value(ctx)
	if diags.HasErrors() {
		return false, diags
	}
	unmarked, _ := value.UnmarkDeep()
	if unmarked.IsNull() {
		return defaultValue, nil
	}
	if !unmarked.IsWhollyKnown() || !unmarked.Type().Equals(cty.Bool) {
		return false, fail("%s %s must be a known bool", scope, name)
	}
	return unmarked.True(), nil
}

func ctyToWholeInt(unmarked cty.Value, field string) (int, error) {
	if unmarked.IsNull() {
		return 0, fail("%s must not be null", field)
	}
	if !unmarked.IsKnown() {
		return 0, fail("%s must be known during plan", field)
	}
	if !unmarked.Type().Equals(cty.Number) {
		return 0, fail("%s must be an integer", field)
	}
	bigFloat := unmarked.AsBigFloat()
	if bigFloat.IsInf() || !bigFloat.IsInt() {
		return 0, fail("%s must be a finite whole integer", field)
	}
	value, accuracy := bigFloat.Int64()
	if accuracy != big.Exact || value < math.MinInt || value > math.MaxInt {
		return 0, fail("%s integer value is out of range", field)
	}
	return int(value), nil
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
