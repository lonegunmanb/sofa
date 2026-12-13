package spec

import (
	"fmt"
	"math"
	"math/big"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/golden"
	"github.com/lonegunmanb/sofa/internal/provider"
	corespec "github.com/lonegunmanb/sofa/internal/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/zclconf/go-cty/cty"
)

// ActionConfig is the plan-time snapshot of a decoded `action` block. Values that only
// exist after the action ran are kept as raw HCL in ConfigExpr so the runtime can
// re-evaluate a single step.
type ActionConfig struct {
	// Type is the action type label, e.g. "git_push".
	Type string
	// Name is the action name label.
	Name string
	// Timeout is the parsed outer `timeout`, nil when unset.
	Timeout *time.Duration
	// TimeoutRaw is the original `timeout` source, empty when unset.
	TimeoutRaw string
	// EnvRefs maps action env names to harness environment variable names.
	EnvRefs map[string]string
	// ToolID is the referenced tool id for type "tool", empty when unknown.
	ToolID string
	// Sandbox is the referenced sandbox block value, null object when unset.
	Sandbox cty.Value
	// Retry is the `retry {}` override, zero value when HasRetry is false.
	Retry provider.RetryOverride
	// HasRetry reports whether the block declared `retry {}`.
	HasRetry bool
	// ConfigType is the object type of the declared `config {}` attributes, cty.NilType
	// when the block declared no `config {}`. Only attribute types are captured so tool
	// input validation can run without materialising plan-time values.
	ConfigType cty.Type
	// ConfigExpr is the raw `config {}` source captured for runtime re-evaluation.
	ConfigExpr string
	// HasConfig reports whether the block declared `config {}`.
	HasConfig bool
	// Tolerations lists the normalized `tolerations` tokens when the declared set is
	// wholly known during plan; empty when it is deferred to Apply.
	Tolerations []string
	// TolerationsExpr is the raw `tolerations` source, empty when unset.
	TolerationsExpr string
}

// Clone deep-copies the config so callers cannot mutate the block's snapshot.
func (c ActionConfig) Clone() ActionConfig {
	cloned := c
	if c.Timeout != nil {
		timeout := *c.Timeout
		cloned.Timeout = &timeout
	}
	if c.EnvRefs != nil {
		cloned.EnvRefs = make(map[string]string, len(c.EnvRefs))
		for name, target := range c.EnvRefs {
			cloned.EnvRefs[name] = target
		}
	}
	cloned.Retry = cloneRetryOverride(c.Retry)
	cloned.Tolerations = slices.Clone(c.Tolerations)
	return cloned
}

func cloneRetryOverride(override provider.RetryOverride) provider.RetryOverride {
	cloned := override
	if override.LifecycleRetries != nil {
		value := *override.LifecycleRetries
		cloned.LifecycleRetries = &value
	}
	if override.ModelCallRetries != nil {
		value := *override.ModelCallRetries
		cloned.ModelCallRetries = &value
	}
	if override.Interval != nil {
		value := *override.Interval
		cloned.Interval = &value
	}
	if override.MaxInterval != nil {
		value := *override.MaxInterval
		cloned.MaxInterval = &value
	}
	cloned.ErrorMessageRegex = append([]string{}, override.ErrorMessageRegex...)
	return cloned
}

var (
	envVarPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

	actionSharedAttributes = map[string]struct{}{
		"timeout":     {},
		"env_refs":    {},
		"tolerations": {},
	}
	toolActionAttributes = map[string]struct{}{
		"tool":    {},
		"sandbox": {},
	}
	retryAttributes = map[string]struct{}{
		"lifecycle_retries":    {},
		"model_call_retries":   {},
		"interval_seconds":     {},
		"max_interval_seconds": {},
		"error_message_regex":  {},
	}
	actionNestedBlocks = map[string]struct{}{
		"retry":  {},
		"config": {},
	}
	forbiddenToolArguments = []string{"tool", "sandbox"}
)

// callerObjectType is the plan-time shape of the `caller` placeholder bound while
// evaluating `config {}`. `result` and `artifact` stay dynamic so any runtime attribute
// access type-checks during planning.
var callerObjectType = cty.Object(map[string]cty.Type{
	"kind":        cty.String,
	"name":        cty.String,
	"url":         cty.String,
	"work_branch": cty.String,
	"commit_sha":  cty.String,
	"result":      cty.DynamicPseudoType,
	"artifact":    cty.Map(cty.DynamicPseudoType),
})

// CallerPlaceholder returns the unknown `caller` value bound inside `config {}`.
func CallerPlaceholder() cty.Value { return cty.UnknownVal(callerObjectType) }

func allowedActionAttributes(actionType string) map[string]struct{} {
	allowed := make(map[string]struct{}, len(actionSharedAttributes)+len(toolActionAttributes))
	for name := range actionSharedAttributes {
		allowed[name] = struct{}{}
	}
	if actionType == TypeTool {
		for name := range toolActionAttributes {
			allowed[name] = struct{}{}
		}
	}
	return allowed
}

func validateActionSchema(block *golden.HclBlock, actionType string) error {
	allowed := allowedActionAttributes(actionType)
	for name := range block.Attributes() {
		if _, ok := allowed[name]; ok {
			continue
		}
		if golden.MetaAttributeNames.Contains(name) {
			continue
		}
		return fmt.Errorf("unsupported argument %q in action block", name)
	}

	counts := map[string]int{}
	for _, nested := range block.NestedBlocks() {
		if _, ok := actionNestedBlocks[nested.Type]; !ok {
			if golden.MetaNestedBlockNames.Contains(nested.Type) {
				continue
			}
			return fmt.Errorf("unsupported block type %q in action block", nested.Type)
		}
		if len(nested.Labels) != 0 {
			return fmt.Errorf("%s block does not accept labels", nested.Type)
		}
		counts[nested.Type]++
		if counts[nested.Type] > 1 {
			return fmt.Errorf("action block allows at most one %s block", nested.Type)
		}
	}
	return nil
}

func decodeAction(block *golden.HclBlock, baseCtx *hcl.EvalContext, actionType string, out *ActionConfig) error {
	expanded, name, err := prepareActionBlock(block, baseCtx, actionType)
	if err != nil {
		return err
	}

	cfg, err := decodeActionCommon(expanded, baseCtx, actionType, name)
	if err != nil {
		return err
	}
	if actionType == TypeTool {
		if err := decodeToolActionConfig(expanded, baseCtx, &cfg); err != nil {
			return err
		}
	}

	*out = cfg
	return nil
}

func prepareActionBlock(block *golden.HclBlock, baseCtx *hcl.EvalContext, actionType string) (*golden.HclBlock, string, error) {
	if block == nil {
		return nil, "", fmt.Errorf("action block is missing")
	}
	if len(block.Labels) != 2 {
		return nil, "", fmt.Errorf("action block requires exactly one type label and one name label")
	}
	if block.Labels[0] != actionType {
		return nil, "", fmt.Errorf("action block type %q is not handled by this action plugin", block.Labels[0])
	}
	if _, ok := Lookup(actionType); !ok {
		return nil, "", fmt.Errorf("unregistered action: %s", actionType)
	}
	name := block.Labels[1]
	if strings.TrimSpace(name) == "" {
		return nil, "", fmt.Errorf("action name must not be empty")
	}

	expanded := block
	if workerspec.HasDynamicBlocks(block) {
		var err error
		expanded, err = block.ExpandDynamicBlocks(baseCtx)
		if err != nil {
			return nil, "", err
		}
	}

	if actionType != TypeTool {
		for _, name := range forbiddenToolArguments {
			if _, ok := expanded.Attributes()[name]; ok {
				return nil, "", fmt.Errorf("action type %q does not accept the %s argument", actionType, name)
			}
		}
	}
	if err := validateActionSchema(expanded, actionType); err != nil {
		return nil, "", err
	}
	return expanded, name, nil
}

func decodeActionCommon(expanded *golden.HclBlock, baseCtx *hcl.EvalContext, actionType, name string) (ActionConfig, error) {
	timeout, timeoutRaw, err := decodeActionTimeout(expanded, baseCtx)
	if err != nil {
		return ActionConfig{}, err
	}
	envRefs, err := decodeEnvRefs(expanded, baseCtx)
	if err != nil {
		return ActionConfig{}, err
	}
	tolerations, tolerationsExpr, err := decodeActionTolerations(expanded, baseCtx, actionType, name)
	if err != nil {
		return ActionConfig{}, err
	}
	retry, hasRetry, err := decodeRetryBlock(expanded, baseCtx)
	if err != nil {
		return ActionConfig{}, err
	}
	configExpr, configType, hasConfig, err := decodeConfigBlock(expanded, baseCtx)
	if err != nil {
		return ActionConfig{}, err
	}

	return ActionConfig{
		Type:            actionType,
		Name:            name,
		Timeout:         timeout,
		TimeoutRaw:      timeoutRaw,
		EnvRefs:         envRefs,
		Sandbox:         cty.NullVal(cty.EmptyObject),
		Retry:           retry,
		HasRetry:        hasRetry,
		ConfigType:      configType,
		ConfigExpr:      configExpr,
		HasConfig:       hasConfig,
		Tolerations:     tolerations,
		TolerationsExpr: tolerationsExpr,
	}, nil
}

func decodeToolActionConfig(expanded *golden.HclBlock, baseCtx *hcl.EvalContext, cfg *ActionConfig) error {
	if _, ok := expanded.Attributes()["tool"]; !ok {
		return fmt.Errorf("action type %q requires the tool argument", TypeTool)
	}
	toolValue, err := requiredStringAllowUnknown(expanded, baseCtx, "tool", "action")
	if err != nil {
		return err
	}
	if toolValue.IsKnown() {
		cfg.ToolID = toolValue.AsString()
		if strings.TrimSpace(cfg.ToolID) == "" {
			return fmt.Errorf("action tool must not be empty")
		}
	}
	sandbox, set, err := optionalAttributeValue(expanded, baseCtx, "sandbox")
	if err != nil {
		return err
	}
	if set {
		if err := workerspec.ValidateBlockReference(sandbox, "sandbox", "action sandbox"); err != nil {
			return err
		}
		cfg.Sandbox = sandbox
	}
	return nil
}

// decodeActionTolerations decodes the optional `tolerations` argument. A set that depends
// on a runtime-only value is deferred: the tokens stay empty and Apply re-evaluates
// TolerationsExpr.
func decodeActionTolerations(block *golden.HclBlock, baseCtx *hcl.EvalContext, actionType, name string) ([]string, string, error) {
	attribute, ok := block.Attributes()["tolerations"]
	if !ok {
		return nil, "", nil
	}
	value, diags := attribute.Expr.Value(actionContextWithCaller(baseCtx))
	if diags.HasErrors() {
		return nil, "", diags
	}
	scope := fmt.Sprintf("action %s %s", actionType, name)
	tokens, known, err := corespec.EvalTolerationsValue(value, scope, true)
	if err != nil {
		return nil, "", err
	}
	if !known {
		return nil, attribute.ExprString(), nil
	}
	return tokens, attribute.ExprString(), nil
}

// actionContextWithCaller binds the unknown `caller` placeholder so a top-level action
// attribute can reference runtime `caller.*` fields.
func actionContextWithCaller(baseCtx *hcl.EvalContext) *hcl.EvalContext {
	if baseCtx == nil {
		return &hcl.EvalContext{Variables: map[string]cty.Value{"caller": CallerPlaceholder()}}
	}
	child := baseCtx.NewChild()
	child.Variables = map[string]cty.Value{"caller": CallerPlaceholder()}
	return child
}

func decodeActionTimeout(block *golden.HclBlock, ctx *hcl.EvalContext) (*time.Duration, string, error) {
	value, set, err := optionalAttributeValue(block, ctx, "timeout")
	if err != nil || !set {
		return nil, "", err
	}
	if !value.IsKnown() {
		return nil, "", fmt.Errorf("action timeout must be known during plan")
	}
	if !value.Type().Equals(cty.String) {
		return nil, "", fmt.Errorf("action timeout must be a string duration")
	}
	raw := value.AsString()
	if strings.TrimSpace(raw) == "" {
		return nil, "", fmt.Errorf("action timeout must not be empty")
	}
	timeout, err := time.ParseDuration(raw)
	if err != nil {
		return nil, "", fmt.Errorf("action timeout must be a positive duration: %q is not a valid duration", raw)
	}
	if timeout <= 0 {
		return nil, "", fmt.Errorf("action timeout must be a positive duration: %q is not positive", raw)
	}
	return &timeout, raw, nil
}

func decodeEnvRefs(block *golden.HclBlock, ctx *hcl.EvalContext) (map[string]string, error) {
	value, set, err := optionalAttributeValue(block, ctx, "env_refs")
	if err != nil || !set {
		return nil, err
	}
	if !value.IsKnown() {
		return nil, fmt.Errorf("action env_refs must be known during plan")
	}
	valueType := value.Type()
	if !valueType.IsMapType() && !valueType.IsObjectType() {
		return nil, fmt.Errorf("action env_refs must be a map of strings")
	}
	entries := value.AsValueMap()
	refs := make(map[string]string, len(entries))
	for _, key := range sortedKeys(entries) {
		if !envVarPattern.MatchString(key) {
			return nil, fmt.Errorf("action env_refs key %q is not a valid environment variable name", key)
		}
		item, _ := entries[key].Unmark()
		if !item.IsKnown() {
			return nil, fmt.Errorf("action env_refs value for key %q must be known during plan", key)
		}
		if item.IsNull() || !item.Type().Equals(cty.String) {
			return nil, fmt.Errorf("action env_refs value for key %q must be a string", key)
		}
		target := item.AsString()
		if !envVarPattern.MatchString(target) {
			return nil, fmt.Errorf("action env_refs value %q for key %q is not a valid environment variable name", target, key)
		}
		refs[key] = target
	}
	return refs, nil
}

func decodeRetryBlock(block *golden.HclBlock, ctx *hcl.EvalContext) (provider.RetryOverride, bool, error) {
	nested := findNestedBlock(block, "retry")
	if nested == nil {
		return provider.RetryOverride{}, false, nil
	}
	if len(nested.NestedBlocks()) != 0 {
		return provider.RetryOverride{}, false, fmt.Errorf("retry block does not allow nested blocks")
	}
	for name := range nested.Attributes() {
		if _, ok := retryAttributes[name]; !ok {
			return provider.RetryOverride{}, false, fmt.Errorf("unsupported argument %q in retry block", name)
		}
	}

	var override provider.RetryOverride
	lifecycle, set, err := optionalWholeInt(nested, ctx, "lifecycle_retries", "action retry")
	if err != nil {
		return provider.RetryOverride{}, false, err
	} else if set {
		override.LifecycleRetries = lifecycle
	}
	modelCalls, set, err := optionalWholeInt(nested, ctx, "model_call_retries", "action retry")
	if err != nil {
		return provider.RetryOverride{}, false, err
	} else if set {
		override.ModelCallRetries = modelCalls
	}
	interval, set, err := optionalSeconds(nested, ctx, "interval_seconds", "action retry")
	if err != nil {
		return provider.RetryOverride{}, false, err
	} else if set {
		override.Interval = interval
	}
	maxInterval, set, err := optionalSeconds(nested, ctx, "max_interval_seconds", "action retry")
	if err != nil {
		return provider.RetryOverride{}, false, err
	} else if set {
		override.MaxInterval = maxInterval
	}
	regexes, err := optionalStringList(nested, ctx, "error_message_regex", "action retry")
	if err != nil {
		return provider.RetryOverride{}, false, err
	}
	override.ErrorMessageRegex = regexes

	if _, err := provider.MergeRetry(provider.DefaultRetryPolicy(), override); err != nil {
		return provider.RetryOverride{}, false, fmt.Errorf("action retry: %w", err)
	}
	return override, true, nil
}

func decodeConfigBlock(block *golden.HclBlock, baseCtx *hcl.EvalContext) (string, cty.Type, bool, error) {
	nested := findNestedBlock(block, "config")
	if nested == nil {
		return "", cty.NilType, false, nil
	}
	if len(nested.NestedBlocks()) != 0 {
		return "", cty.NilType, false, fmt.Errorf("config block does not allow nested blocks")
	}

	configCtx := &hcl.EvalContext{Variables: map[string]cty.Value{"caller": CallerPlaceholder()}}
	if baseCtx != nil {
		configCtx = baseCtx.NewChild()
		configCtx.Variables = map[string]cty.Value{"caller": CallerPlaceholder()}
	}

	attributes := nested.Attributes()
	attributeTypes := make(map[string]cty.Type, len(attributes))
	var source strings.Builder
	for _, name := range sortedKeys(attributes) {
		value, diags := attributes[name].Expr.Value(configCtx)
		if diags.HasErrors() {
			return "", cty.NilType, false, diags
		}
		attributeTypes[name] = value.Type()
		source.WriteString(name)
		source.WriteString(" = ")
		source.WriteString(attributes[name].ExprString())
		source.WriteString("\n")
	}
	return source.String(), cty.Object(attributeTypes), true, nil
}

func findNestedBlock(block *golden.HclBlock, blockType string) *golden.HclBlock {
	for _, nested := range block.NestedBlocks() {
		if nested.Type == blockType {
			return nested
		}
	}
	return nil
}

func optionalAttributeValue(block *golden.HclBlock, ctx *hcl.EvalContext, name string) (cty.Value, bool, error) {
	attribute, ok := block.Attributes()[name]
	if !ok {
		return cty.NilVal, false, nil
	}
	value, diags := attribute.Expr.Value(ctx)
	if diags.HasErrors() {
		return cty.NilVal, false, diags
	}
	unmarked, _ := value.UnmarkDeep()
	if unmarked.IsNull() {
		return cty.NilVal, false, nil
	}
	return unmarked, true, nil
}

func requiredStringAllowUnknown(block *golden.HclBlock, ctx *hcl.EvalContext, name, scope string) (cty.Value, error) {
	value, set, err := optionalAttributeValue(block, ctx, name)
	if err != nil {
		return cty.NilVal, err
	}
	if !set {
		return cty.NilVal, fmt.Errorf("%s %s is required", scope, name)
	}
	if !value.Type().Equals(cty.String) {
		return cty.NilVal, fmt.Errorf("%s %s must be a string", scope, name)
	}
	return value, nil
}

func optionalWholeInt(block *golden.HclBlock, ctx *hcl.EvalContext, name, scope string) (*int, bool, error) {
	value, set, err := optionalAttributeValue(block, ctx, name)
	if err != nil || !set {
		return nil, set, err
	}
	n, err := wholeInt(value, scope+" "+name)
	if err != nil {
		return nil, false, err
	}
	return &n, true, nil
}

func optionalSeconds(block *golden.HclBlock, ctx *hcl.EvalContext, name, scope string) (*time.Duration, bool, error) {
	value, set, err := optionalWholeInt(block, ctx, name, scope)
	if err != nil || !set {
		return nil, set, err
	}
	if *value < 0 || int64(*value) > int64(math.MaxInt64/int64(time.Second)) {
		return nil, false, fmt.Errorf("%s %s is out of range", scope, name)
	}
	seconds := time.Duration(*value) * time.Second
	return &seconds, true, nil
}

func optionalStringList(block *golden.HclBlock, ctx *hcl.EvalContext, name, scope string) ([]string, error) {
	value, set, err := optionalAttributeValue(block, ctx, name)
	if err != nil || !set {
		return nil, err
	}
	if !value.IsKnown() {
		return nil, fmt.Errorf("%s %s must be known during plan", scope, name)
	}
	if value.Type().Equals(cty.String) {
		single := value.AsString()
		if strings.TrimSpace(single) == "" {
			return nil, fmt.Errorf("%s %s must not contain blank entries", scope, name)
		}
		return []string{single}, nil
	}
	valueType := value.Type()
	if !valueType.IsListType() && !valueType.IsSetType() && !valueType.IsTupleType() {
		return nil, fmt.Errorf("%s %s must be a string or a list of strings", scope, name)
	}
	items := make([]string, 0)
	for iterator := value.ElementIterator(); iterator.Next(); {
		_, element := iterator.Element()
		item, _ := element.Unmark()
		if !item.IsKnown() {
			return nil, fmt.Errorf("%s %s must be known during plan", scope, name)
		}
		if item.IsNull() || !item.Type().Equals(cty.String) {
			return nil, fmt.Errorf("%s %s must be a string or a list of strings", scope, name)
		}
		text := item.AsString()
		if strings.TrimSpace(text) == "" {
			return nil, fmt.Errorf("%s %s must not contain blank entries", scope, name)
		}
		items = append(items, text)
	}
	return items, nil
}

func wholeInt(value cty.Value, field string) (int, error) {
	if !value.IsKnown() {
		return 0, fmt.Errorf("%s must be known during plan", field)
	}
	if !value.Type().Equals(cty.Number) {
		return 0, fmt.Errorf("%s must be an integer", field)
	}
	number := value.AsBigFloat()
	if number.IsInf() || !number.IsInt() {
		return 0, fmt.Errorf("%s must be a finite whole integer", field)
	}
	i64, accuracy := number.Int64()
	if accuracy != big.Exact || i64 < math.MinInt || i64 > math.MaxInt {
		return 0, fmt.Errorf("%s integer value is out of range", field)
	}
	return int(i64), nil
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// newActionValue assembles the cty object every action block publishes under its
// `action.<type>.<name>` address.
func newActionValue(address, name, actionType string, extra map[string]cty.Value) cty.Value {
	values := make(map[string]cty.Value, len(extra)+4)
	for key, value := range extra {
		values[key] = value
	}
	values["address"] = cty.StringVal(address)
	values["kind"] = cty.StringVal(Kind)
	values["type"] = cty.StringVal(actionType)
	values["name"] = cty.StringVal(name)
	return cty.ObjectVal(values)
}
