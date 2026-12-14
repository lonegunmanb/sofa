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
	actionspec "github.com/lonegunmanb/sofa/internal/action/spec"
	nibexecutor "github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
	corespec "github.com/lonegunmanb/sofa/internal/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
)

// DefaultMaxReworks is the `rework.max_reworks` value used when the block omits it.
const DefaultMaxReworks = 5

// DefaultPollInterval is the `probe.poll_interval` / `github_pr.poll_interval` value used
// when the block omits it.
const DefaultPollInterval = time.Minute

// TrapConfig is the plan-time snapshot of a decoded `trap` block. Runtime-only data (human
// answers, timer completion, probe payloads, PR state) is not part of the snapshot; the
// `*Expr` fields keep the raw HCL so the runtime can re-evaluate deferred expressions.
type TrapConfig struct {
	// Address is the golden block address, e.g. "trap.human.review".
	Address string
	// Type is the trap type label, e.g. "human".
	Type string
	// Name is the trap name label.
	Name string
	// Timeout is the parsed outer `timeout`, nil when unset.
	Timeout *time.Duration
	// TimeoutRaw is the original `timeout` source, empty when unset.
	TimeoutRaw string
	// PassOn lists the outcomes that let the DAG continue.
	PassOn []string
	// Reworks lists the declared `rework` blocks in source order.
	Reworks []ReworkConfig
	// Prompt is the evaluated `prompt`, unknown when it references plan-unknown values.
	Prompt cty.Value
	// PromptExpr is the raw `prompt` source for runtime re-evaluation.
	PromptExpr string
	// BindSHA is the evaluated `bind_sha`, null string when unset.
	BindSHA cty.Value
	// BindSHAExpr is the raw `bind_sha` source, empty when unset.
	BindSHAExpr string
	// Artifacts is the evaluated `artifacts` collection, null object when unset.
	Artifacts cty.Value
	// ArtifactsExpr is the raw `artifacts` source, empty when unset.
	ArtifactsExpr string
	// Options lists the declared `option` blocks in source order.
	Options []TrapOption
	// Duration is the parsed `duration` for timers.
	Duration *time.Duration
	// DurationRaw is the original `duration` source.
	DurationRaw string
	// Tool is the probe tool id, empty when plan-unknown.
	Tool string
	// Sandbox is the referenced sandbox block value, null object when unset.
	Sandbox cty.Value
	// Input is the evaluated probe `input` object, null object when unset.
	Input cty.Value
	// InputExpr is the raw `input` source, empty when unset.
	InputExpr string
	// EnvRefs maps trap env names to harness environment variable names.
	EnvRefs map[string]string
	// PollInterval is the parsed `poll_interval`, nil for types that do not poll.
	PollInterval *time.Duration
	// PollIntervalRaw is the original `poll_interval` source, empty when defaulted.
	PollIntervalRaw string
	// Source is the referenced source block value.
	Source cty.Value
	// SourceExpr is the raw `source` source.
	SourceExpr string
	// PRNumber is the evaluated `pr_number`, a number that may still be unknown.
	PRNumber cty.Value
	// PRNumberExpr is the raw `pr_number` source.
	PRNumberExpr string
	// ChecksFailFast stops PR checks polling on the first failure.
	ChecksFailFast bool
	// Tolerations lists the normalized `tolerations` tokens when the declared set is
	// wholly known during plan; empty when it is deferred to Apply.
	Tolerations []string
	// TolerationsExpr is the raw `tolerations` source, empty when unset.
	TolerationsExpr string
}

// ReworkConfig is one decoded `rework` nested block.
//
// Deprecated: use nibexecutor.TrapRework instead.
type ReworkConfig = nibexecutor.TrapRework

// TrapOption is one decoded `option` nested block of a human trap.
type TrapOption struct {
	// ID is the `option` block label.
	ID string
	// Label is the required human-readable label.
	Label string
	// RequireFeedback requires the human to type feedback before answering.
	RequireFeedback bool
}

// Clone deep-copies the snapshot so callers cannot mutate the block's state.
func (c TrapConfig) Clone() TrapConfig {
	cloned := c
	if c.Timeout != nil {
		timeout := *c.Timeout
		cloned.Timeout = &timeout
	}
	if c.Duration != nil {
		duration := *c.Duration
		cloned.Duration = &duration
	}
	if c.PollInterval != nil {
		interval := *c.PollInterval
		cloned.PollInterval = &interval
	}
	cloned.PassOn = slices.Clone(c.PassOn)
	cloned.Options = slices.Clone(c.Options)
	cloned.Tolerations = slices.Clone(c.Tolerations)
	if c.Reworks != nil {
		cloned.Reworks = make([]ReworkConfig, len(c.Reworks))
		for i, rework := range c.Reworks {
			cloned.Reworks[i] = rework.Clone()
		}
	}
	if c.EnvRefs != nil {
		refs := make(map[string]string, len(c.EnvRefs))
		for name, target := range c.EnvRefs {
			refs[name] = target
		}
		cloned.EnvRefs = refs
	}
	return cloned
}

// OptionIDs returns the declared option ids in source order.
func (c TrapConfig) OptionIDs() []string {
	ids := make([]string, 0, len(c.Options))
	for _, option := range c.Options {
		ids = append(ids, option.ID)
	}
	return ids
}

// Value builds the plan-time object for this trap type. Address, kind, type and name are
// known; every runtime-only attribute stays unknown. `*Expr` fields are never published.
func (c TrapConfig) Value() cty.Value {
	values := map[string]cty.Value{
		"address": cty.StringVal(c.Address),
		"kind":    cty.StringVal(Kind),
		"type":    cty.StringVal(c.Type),
		"name":    cty.StringVal(c.Name),
	}
	switch c.Type {
	case TypeHuman:
		values["outcome"] = cty.UnknownVal(cty.String)
		values["feedback"] = cty.UnknownVal(cty.String)
	case TypeTimer:
		values["completed_at"] = cty.UnknownVal(cty.String)
	case TypeProbe:
		values["outcome"] = cty.UnknownVal(cty.String)
		values["summary"] = cty.UnknownVal(cty.String)
		values["payload"] = cty.DynamicVal
	case TypeGitHubPR:
		prNumber := c.PRNumber
		if prNumber == cty.NilVal {
			prNumber = cty.UnknownVal(cty.Number)
		}
		values["pr_number"] = prNumber
		values["outcome"] = cty.UnknownVal(cty.String)
		values["state"] = cty.UnknownVal(cty.String)
		values["merge_commit_sha"] = cty.UnknownVal(cty.String)
		values["url"] = cty.UnknownVal(cty.String)
		values["branch"] = cty.UnknownVal(cty.String)
		values["commit_sha"] = cty.UnknownVal(cty.String)
	}
	return cty.ObjectVal(values)
}

var (
	envVarPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

	workerTargetPattern = regexp.MustCompile(`^worker\.[A-Za-z0-9_-]+(\[[^\[\]]+\])?$`)

	trapCommonAttributes = map[string]struct{}{
		"timeout": {},
	}
	humanAttributes = map[string]struct{}{
		"prompt":    {},
		"bind_sha":  {},
		"artifacts": {},
		"pass_on":   {},
	}
	timerAttributes = map[string]struct{}{
		"duration": {},
	}
	probeAttributes = map[string]struct{}{
		"tool":          {},
		"sandbox":       {},
		"input":         {},
		"env_refs":      {},
		"poll_interval": {},
		"pass_on":       {},
		"tolerations":   {},
	}
	githubPRAttributes = map[string]struct{}{
		"source":           {},
		"pr_number":        {},
		"env_refs":         {},
		"poll_interval":    {},
		"checks_fail_fast": {},
		"pass_on":          {},
		"tolerations":      {},
	}

	// knownTrapAttributes is the union of every trap attribute, so a type can tell
	// "does not accept" apart from "unsupported argument".
	knownTrapAttributes = map[string]struct{}{
		"timeout":          {},
		"prompt":           {},
		"bind_sha":         {},
		"artifacts":        {},
		"pass_on":          {},
		"duration":         {},
		"tool":             {},
		"sandbox":          {},
		"input":            {},
		"env_refs":         {},
		"poll_interval":    {},
		"source":           {},
		"pr_number":        {},
		"checks_fail_fast": {},
		"tolerations":      {},
	}

	humanNestedBlocks = map[string]struct{}{
		"option": {},
		"rework": {},
	}
	probeNestedBlocks = map[string]struct{}{
		"rework": {},
	}
	githubPRNestedBlocks = map[string]struct{}{
		"rework": {},
	}
	timerNestedBlocks = map[string]struct{}{}

	// knownTrapNestedBlocks is the union of every trap nested block, so a type can tell
	// "does not accept" apart from "unsupported block type".
	knownTrapNestedBlocks = map[string]struct{}{
		"option": {},
		"rework": {},
	}

	// optionAttributes and reworkAttributes also accept the identifier argument, which
	// only dynamic-expanded blocks need because expansion drops nested block labels.
	optionAttributes = map[string]struct{}{
		"id":               {},
		"label":            {},
		"require_feedback": {},
	}
	reworkAttributes = map[string]struct{}{
		"name":        {},
		"on":          {},
		"target":      {},
		"max_reworks": {},
	}

	githubPRPassOnOutcomes = map[string]struct{}{
		"merged":        {},
		"approved":      {},
		"checks_passed": {},
	}
	githubPRReworkOutcomes = map[string]struct{}{
		"changes_requested": {},
		"checks_failed":     {},
	}
)

func allowedTrapAttributes(trapType string) map[string]struct{} {
	allowed := make(map[string]struct{}, len(trapCommonAttributes)+8)
	for name := range trapCommonAttributes {
		allowed[name] = struct{}{}
	}
	var specific map[string]struct{}
	switch trapType {
	case TypeHuman:
		specific = humanAttributes
	case TypeTimer:
		specific = timerAttributes
	case TypeProbe:
		specific = probeAttributes
	case TypeGitHubPR:
		specific = githubPRAttributes
	}
	for name := range specific {
		allowed[name] = struct{}{}
	}
	return allowed
}

func allowedTrapNestedBlocks(trapType string) map[string]struct{} {
	switch trapType {
	case TypeHuman:
		return humanNestedBlocks
	case TypeTimer:
		return timerNestedBlocks
	case TypeProbe:
		return probeNestedBlocks
	case TypeGitHubPR:
		return githubPRNestedBlocks
	default:
		return nil
	}
}

// trapQuotedScope renders `trap "<type>" <name>`, used by diagnostics that quote the type.
func trapQuotedScope(trapType, name string) string {
	return fmt.Sprintf("trap %q %s", trapType, name)
}

// trapFlatScope renders `trap <type> <name>`, used by diagnostics that do not quote.
func trapFlatScope(trapType, name string) string {
	return fmt.Sprintf("trap %s %s", trapType, name)
}

func validateTrapSurface(block *golden.HclBlock, trapType, name string) error {
	allowedAttributes := allowedTrapAttributes(trapType)
	for _, attribute := range sortedKeys(block.Attributes()) {
		if _, ok := allowedAttributes[attribute]; ok {
			continue
		}
		if golden.MetaAttributeNames.Contains(attribute) {
			continue
		}
		if attribute == "tolerations" && (trapType == TypeHuman || trapType == TypeTimer) {
			return fmt.Errorf("unsupported argument %q in trap %q block: %s traps run on the control plane without scheduling onto a worker", attribute, trapType, trapType)
		}
		if _, known := knownTrapAttributes[attribute]; known {
			return fmt.Errorf("%s does not accept the %s argument", trapQuotedScope(trapType, name), attribute)
		}
		return fmt.Errorf("unsupported argument %q in trap block", attribute)
	}

	allowedBlocks := allowedTrapNestedBlocks(trapType)
	for _, nested := range block.NestedBlocks() {
		if _, ok := allowedBlocks[nested.Type]; ok {
			continue
		}
		if golden.MetaNestedBlockNames.Contains(nested.Type) {
			continue
		}
		if _, known := knownTrapNestedBlocks[nested.Type]; known {
			return fmt.Errorf("%s does not accept the %s block", trapQuotedScope(trapType, name), nested.Type)
		}
		return fmt.Errorf("unsupported block type %q in trap block", nested.Type)
	}
	return nil
}

// decodeTrapBase validates the shared surface and returns the expanded block plus the
// partially populated snapshot. Type-specific decoders fill in the remaining fields.
func decodeTrapBase(block *golden.HclBlock, trapType string, baseCtx *hcl.EvalContext) (TrapConfig, *golden.HclBlock, error) {
	if block == nil {
		return TrapConfig{}, nil, fmt.Errorf("trap block is missing")
	}
	if len(block.Labels) != 2 {
		return TrapConfig{}, nil, fmt.Errorf("trap block requires exactly one type label and one name label")
	}
	if block.Labels[0] != trapType {
		return TrapConfig{}, nil, fmt.Errorf("trap block type %q is not handled by this trap plugin", block.Labels[0])
	}
	if _, ok := Lookup(trapType); !ok {
		return TrapConfig{}, nil, fmt.Errorf("unregistered trap: %s", trapType)
	}
	name := block.Labels[1]
	if err := workerspec.ValidateSafeLabel(name, fmt.Sprintf("trap %s block", trapType), false); err != nil {
		return TrapConfig{}, nil, err
	}
	if err := validateTrapSurface(block, trapType, name); err != nil {
		return TrapConfig{}, nil, err
	}

	expanded := block
	if workerspec.HasDynamicBlocks(block) {
		var err error
		expanded, err = block.ExpandDynamicBlocks(baseCtx)
		if err != nil {
			return TrapConfig{}, nil, err
		}
		// Re-validate so a `dynamic "config"` cannot smuggle an unsupported nested block
		// past the pre-expansion allowlist check.
		if err := validateTrapSurface(expanded, trapType, name); err != nil {
			return TrapConfig{}, nil, err
		}
	}

	timeout, timeoutRaw, _, err := optionalPositiveDuration(expanded, baseCtx, "timeout", trapFlatScope(trapType, name))
	if err != nil {
		return TrapConfig{}, nil, err
	}
	return TrapConfig{
		Type:       trapType,
		Name:       name,
		Timeout:    timeout,
		TimeoutRaw: timeoutRaw,
	}, expanded, nil
}

// evalContextWithCaller merges every parent variable and function, then binds the unknown
// `caller` placeholder so trap expressions can reference both `caller.*` and previously
// planned `action.*` outputs.
func evalContextWithCaller(base *hcl.EvalContext) *hcl.EvalContext {
	chain := make([]*hcl.EvalContext, 0, 4)
	for ctx := base; ctx != nil; ctx = ctx.Parent() {
		chain = append(chain, ctx)
	}
	merged := &hcl.EvalContext{
		Variables: map[string]cty.Value{},
		Functions: map[string]function.Function{},
	}
	for i := len(chain) - 1; i >= 0; i-- {
		for name, value := range chain[i].Variables {
			merged.Variables[name] = value
		}
		for name, fn := range chain[i].Functions {
			merged.Functions[name] = fn
		}
	}
	merged.Variables["caller"] = actionspec.CallerPlaceholder()
	return merged
}

// decodePollTrapTolerations decodes the optional `tolerations` argument of a polling trap.
// A set that depends on a runtime-only value is deferred: the tokens stay empty and Apply
// re-evaluates TolerationsExpr.
func decodePollTrapTolerations(block *golden.HclBlock, ctx *hcl.EvalContext, scope string, cfg *TrapConfig) error {
	value, attribute, set, err := trapAttributeValue(block, ctx, "tolerations")
	if err != nil || !set {
		return err
	}
	tokens, known, err := corespec.EvalTolerationsValue(value, scope, true)
	if err != nil {
		return err
	}
	cfg.TolerationsExpr = attribute.ExprString()
	if known {
		cfg.Tolerations = tokens
	}
	return nil
}

// trapAttributeValue evaluates an attribute, normalizing null to "not set".
func trapAttributeValue(block *golden.HclBlock, ctx *hcl.EvalContext, name string) (cty.Value, *golden.HclAttribute, bool, error) {
	attribute, ok := block.Attributes()[name]
	if !ok {
		return cty.NilVal, nil, false, nil
	}
	value, err := attribute.Value(ctx)
	if err != nil {
		return cty.NilVal, attribute, true, err
	}
	unmarked, _ := value.UnmarkDeep()
	if unmarked.IsNull() {
		return cty.NilVal, attribute, false, nil
	}
	return unmarked, attribute, true, nil
}

func optionalPositiveDuration(block *golden.HclBlock, ctx *hcl.EvalContext, name, scope string) (*time.Duration, string, bool, error) {
	value, _, set, err := trapAttributeValue(block, ctx, name)
	if err != nil || !set {
		return nil, "", set, err
	}
	parsed, err := positiveDuration(value, scope+" "+name)
	if err != nil {
		return nil, "", false, err
	}
	return parsed, strings.TrimSpace(value.AsString()), true, nil
}

func positiveDuration(value cty.Value, field string) (*time.Duration, error) {
	if !value.IsKnown() || !value.Type().Equals(cty.String) {
		return nil, fmt.Errorf("%s must be a positive Go duration", field)
	}
	text := strings.TrimSpace(value.AsString())
	if text == "" {
		return nil, fmt.Errorf("%s must be a positive Go duration", field)
	}
	parsed, err := time.ParseDuration(text)
	if err != nil || parsed <= 0 {
		return nil, fmt.Errorf("%s must be a positive Go duration", field)
	}
	return &parsed, nil
}

// decodeStringListAttribute decodes a required-or-optional list/tuple of non-blank strings.
// A present but empty collection is an error.
func decodeStringListAttribute(block *golden.HclBlock, ctx *hcl.EvalContext, name, scope string) ([]string, bool, error) {
	value, _, set, err := trapAttributeValue(block, ctx, name)
	if err != nil || !set {
		return nil, set, err
	}
	if !value.IsKnown() {
		return nil, false, fmt.Errorf("%s must be known during plan", scope)
	}
	valueType := value.Type()
	if !valueType.IsListType() && !valueType.IsTupleType() {
		return nil, false, fmt.Errorf("%s must be a list of non-empty strings", scope)
	}
	items := make([]string, 0, value.LengthInt())
	for iterator := value.ElementIterator(); iterator.Next(); {
		_, element := iterator.Element()
		item, _ := element.Unmark()
		if !item.IsKnown() || item.IsNull() || !item.Type().Equals(cty.String) {
			return nil, false, fmt.Errorf("%s must be a list of non-empty strings", scope)
		}
		text := item.AsString()
		if strings.TrimSpace(text) == "" {
			return nil, false, fmt.Errorf("%s must be a list of non-empty strings", scope)
		}
		items = append(items, text)
	}
	if len(items) == 0 {
		return nil, false, fmt.Errorf("%s must not be empty", scope)
	}
	return items, true, nil
}

func decodeTrapEnvRefs(block *golden.HclBlock, ctx *hcl.EvalContext, scope string) (map[string]string, error) {
	value, _, set, err := trapAttributeValue(block, ctx, "env_refs")
	if err != nil || !set {
		return nil, err
	}
	if !value.IsKnown() {
		return nil, fmt.Errorf("%s env_refs must be known during plan", scope)
	}
	valueType := value.Type()
	if !valueType.IsMapType() && !valueType.IsObjectType() {
		return nil, fmt.Errorf("%s env_refs must be a map of strings", scope)
	}
	entries := value.AsValueMap()
	refs := make(map[string]string, len(entries))
	for _, key := range sortedKeys(entries) {
		if !envVarPattern.MatchString(key) {
			return nil, fmt.Errorf("%s env_refs key %q is not a valid environment variable name", scope, key)
		}
		item, _ := entries[key].Unmark()
		if !item.IsKnown() {
			return nil, fmt.Errorf("%s env_refs value for key %q must be known during plan", scope, key)
		}
		if item.IsNull() || !item.Type().Equals(cty.String) {
			return nil, fmt.Errorf("%s env_refs value for key %q must be a string", scope, key)
		}
		target := item.AsString()
		if !envVarPattern.MatchString(target) {
			return nil, fmt.Errorf("%s env_refs value %q for key %q is not a valid environment variable name", scope, target, key)
		}
		refs[key] = target
	}
	return refs, nil
}

func decodeArtifacts(block *golden.HclBlock, ctx *hcl.EvalContext, scope string) (cty.Value, string, error) {
	value, attribute, set, err := trapAttributeValue(block, ctx, "artifacts")
	if err != nil || !set {
		return cty.NullVal(cty.EmptyObject), "", err
	}
	raw := attribute.ExprString()
	if !value.IsKnown() {
		return value, raw, nil
	}
	valueType := value.Type()
	if !valueType.IsListType() && !valueType.IsTupleType() && !valueType.IsSetType() {
		return cty.NilVal, "", fmt.Errorf("%s artifacts must be a list of artifact objects", scope)
	}
	for iterator := value.ElementIterator(); iterator.Next(); {
		_, element := iterator.Element()
		item, _ := element.Unmark()
		if !item.IsKnown() {
			continue
		}
		if err := validateArtifactEntry(item, scope); err != nil {
			return cty.NilVal, "", err
		}
	}
	return value, raw, nil
}

func validateArtifactEntry(value cty.Value, scope string) error {
	invalid := fmt.Errorf("%s artifacts entry must be an object with non-empty string name and path", scope)
	if value.IsNull() || !value.Type().IsObjectType() {
		return invalid
	}
	for _, field := range []string{"name", "path"} {
		if !value.Type().HasAttribute(field) {
			return invalid
		}
		attribute := value.GetAttr(field)
		unmarked, _ := attribute.Unmark()
		if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().Equals(cty.String) ||
			strings.TrimSpace(unmarked.AsString()) == "" {
			return invalid
		}
	}
	return nil
}

// nestedBlockIdentifier resolves the identifier of an `option` or `rework` nested block.
// The single label is canonical; an `id` / `name` argument is the fallback because
// dynamic-expanded blocks carry no labels.
func nestedBlockIdentifier(block *golden.HclBlock, ctx *hcl.EvalContext, attributeName, scope, kind string) (string, error) {
	if len(block.Labels) > 1 {
		return "", fmt.Errorf("%s %s block requires exactly one %s label", scope, kind, attributeName)
	}
	value, _, set, err := trapAttributeValue(block, ctx, attributeName)
	if err != nil {
		return "", err
	}
	if len(block.Labels) == 1 {
		if set {
			return "", fmt.Errorf("%s %s block must use either a %s label or the %s argument, not both", scope, kind, attributeName, attributeName)
		}
		return block.Labels[0], nil
	}
	if !set {
		return "", fmt.Errorf("%s %s block requires exactly one %s label", scope, kind, attributeName)
	}
	if !value.Type().Equals(cty.String) {
		return "", fmt.Errorf("%s %s block %s argument must be a string", scope, kind, attributeName)
	}
	if !value.IsKnown() {
		return "", fmt.Errorf("%s %s block %s argument must be known during plan", scope, kind, attributeName)
	}
	id := value.AsString()
	if strings.TrimSpace(id) == "" {
		return "", fmt.Errorf("%s %s block %s argument must not be empty", scope, kind, attributeName)
	}
	return id, nil
}

// decodePollTrapInterval applies the shared default poll_interval to poll-based traps.
func decodePollTrapInterval(block *golden.HclBlock, baseCtx *hcl.EvalContext, scope string, cfg *TrapConfig) error {
	interval := DefaultPollInterval
	cfg.PollInterval = &interval
	pollInterval, pollIntervalRaw, pollIntervalSet, err := optionalPositiveDuration(block, baseCtx, "poll_interval", scope)
	if err != nil {
		return err
	}
	if pollIntervalSet {
		cfg.PollInterval = pollInterval
		cfg.PollIntervalRaw = pollIntervalRaw
	}
	return nil
}

// decodeTrapPassOn requires and decodes the pass_on argument shared by poll traps.
func decodeTrapPassOn(block *golden.HclBlock, ctx *hcl.EvalContext, quoted, scope string) ([]string, error) {
	if _, ok := block.Attributes()["pass_on"]; !ok {
		return nil, fmt.Errorf("%s requires the pass_on argument", quoted)
	}
	passOn, _, err := decodeStringListAttribute(block, ctx, "pass_on", scope+" pass_on")
	if err != nil {
		return nil, err
	}
	return passOn, nil
}

func decodeTrapOptions(block *golden.HclBlock, ctx *hcl.EvalContext, scope string) ([]TrapOption, error) {
	var options []TrapOption
	seen := map[string]struct{}{}
	for _, nested := range block.NestedBlocks() {
		if nested.Type != "option" {
			continue
		}
		option, err := decodeTrapOption(nested, ctx, scope)
		if err != nil {
			return nil, err
		}
		if _, duplicate := seen[option.ID]; duplicate {
			return nil, fmt.Errorf("%s option id %q is declared more than once", scope, option.ID)
		}
		seen[option.ID] = struct{}{}
		options = append(options, option)
	}
	return options, nil
}

func decodeTrapOption(nested *golden.HclBlock, ctx *hcl.EvalContext, scope string) (TrapOption, error) {
	id, err := nestedBlockIdentifier(nested, ctx, "id", scope, "option")
	if err != nil {
		return TrapOption{}, err
	}
	optionScope := fmt.Sprintf("%s option %q", scope, id)
	if err := workerspec.ValidateSafeLabel(id, scope+" option", false); err != nil {
		return TrapOption{}, err
	}
	if err := validateTrapOptionShape(nested, optionScope); err != nil {
		return TrapOption{}, err
	}
	label, err := decodeTrapOptionLabel(nested, ctx, optionScope)
	if err != nil {
		return TrapOption{}, err
	}
	requireFeedback, err := decodeTrapOptionRequireFeedback(nested, ctx, optionScope)
	if err != nil {
		return TrapOption{}, err
	}
	return TrapOption{ID: id, Label: label, RequireFeedback: requireFeedback}, nil
}

func validateTrapOptionShape(nested *golden.HclBlock, optionScope string) error {
	for _, attribute := range sortedKeys(nested.Attributes()) {
		if _, ok := optionAttributes[attribute]; !ok {
			return fmt.Errorf("unsupported argument %q in option block", attribute)
		}
	}
	if len(nested.NestedBlocks()) != 0 {
		return fmt.Errorf("%s does not allow nested blocks", optionScope)
	}
	return nil
}

func decodeTrapOptionLabel(nested *golden.HclBlock, ctx *hcl.EvalContext, optionScope string) (string, error) {
	label, _, set, err := trapAttributeValue(nested, ctx, "label")
	if err != nil {
		return "", err
	}
	if !set {
		return "", fmt.Errorf("%s requires the label argument", optionScope)
	}
	if !label.Type().Equals(cty.String) {
		return "", fmt.Errorf("%s label must be a string", optionScope)
	}
	if !label.IsKnown() {
		return "", fmt.Errorf("%s label must be known during plan", optionScope)
	}
	if strings.TrimSpace(label.AsString()) == "" {
		return "", fmt.Errorf("%s label must not be empty", optionScope)
	}
	return label.AsString(), nil
}

func decodeTrapOptionRequireFeedback(nested *golden.HclBlock, ctx *hcl.EvalContext, optionScope string) (bool, error) {
	feedback, _, feedbackSet, err := trapAttributeValue(nested, ctx, "require_feedback")
	if err != nil {
		return false, err
	}
	if !feedbackSet {
		return false, nil
	}
	if !feedback.IsKnown() || !feedback.Type().Equals(cty.Bool) {
		return false, fmt.Errorf("%s require_feedback must be a bool", optionScope)
	}
	return feedback.True(), nil
}

// decodeTrapReworks decodes every `rework` block of the trap. Pass-on and option-id
// cross-checks are applied per type.
func decodeTrapReworks(block *golden.HclBlock, ctx *hcl.EvalContext, trapType, scope string, passOn []string, optionIDs map[string]struct{}) ([]ReworkConfig, error) {
	var reworks []ReworkConfig
	seen := map[string]struct{}{}
	for _, nested := range block.NestedBlocks() {
		if nested.Type != "rework" {
			continue
		}
		name, err := nestedBlockIdentifier(nested, ctx, "name", scope, "rework")
		if err != nil {
			return nil, err
		}
		reworkScope := fmt.Sprintf("%s rework %q", scope, name)
		if err := workerspec.ValidateSafeLabel(name, scope+" rework", false); err != nil {
			return nil, err
		}
		if _, duplicate := seen[name]; duplicate {
			return nil, fmt.Errorf("%s rework name %q is declared more than once", scope, name)
		}
		seen[name] = struct{}{}
		for _, attribute := range sortedKeys(nested.Attributes()) {
			if _, ok := reworkAttributes[attribute]; !ok {
				return nil, fmt.Errorf("unsupported argument %q in rework block", attribute)
			}
		}
		if len(nested.NestedBlocks()) != 0 {
			return nil, fmt.Errorf("%s does not allow nested blocks", reworkScope)
		}
		if _, ok := nested.Attributes()["on"]; !ok {
			return nil, fmt.Errorf("%s requires the on argument", reworkScope)
		}
		on, _, err := decodeStringListAttribute(nested, ctx, "on", reworkScope+" on")
		if err != nil {
			return nil, err
		}
		if err := validateReworkOutcomes(trapType, reworkScope, on, passOn, optionIDs); err != nil {
			return nil, err
		}
		target, targetRaw, err := decodeReworkTarget(nested, ctx, reworkScope)
		if err != nil {
			return nil, err
		}
		maxReworks, maxReworksSet, err := decodeMaxReworks(nested, ctx, reworkScope)
		if err != nil {
			return nil, err
		}
		reworks = append(reworks, ReworkConfig{
			Name:          name,
			On:            on,
			Target:        target,
			TargetRaw:     targetRaw,
			MaxReworks:    maxReworks,
			MaxReworksSet: maxReworksSet,
		})
	}
	return reworks, nil
}

// validateReworkOutcomes enforces the frozen rework rules: `on` must be disjoint from
// `pass_on` for every trap type that declares both, then the per-type outcome enums apply.
func validateReworkOutcomes(trapType, scope string, on, passOn []string, optionIDs map[string]struct{}) error {
	for _, entry := range on {
		if slices.Contains(passOn, entry) {
			return fmt.Errorf("%s on entry %q is also listed in pass_on", scope, entry)
		}
	}
	switch trapType {
	case TypeHuman:
		for _, entry := range on {
			if _, ok := optionIDs[entry]; !ok {
				return fmt.Errorf("%s on entry %q is not a declared option id", scope, entry)
			}
		}
	case TypeGitHubPR:
		for _, entry := range on {
			if _, ok := githubPRReworkOutcomes[entry]; !ok {
				return fmt.Errorf("%s on entry %q is not a valid github_pr rework outcome", scope, entry)
			}
		}
	}
	return nil
}

func decodeMaxReworks(block *golden.HclBlock, ctx *hcl.EvalContext, scope string) (int, bool, error) {
	value, _, set, err := trapAttributeValue(block, ctx, "max_reworks")
	if err != nil || !set {
		return DefaultMaxReworks, false, err
	}
	invalid := fmt.Errorf("%s max_reworks must be a positive integer", scope)
	if !value.IsKnown() || !value.Type().Equals(cty.Number) {
		return 0, false, invalid
	}
	number := value.AsBigFloat()
	if number.IsInf() || !number.IsInt() {
		return 0, false, invalid
	}
	parsed, accuracy := number.Int64()
	if accuracy != big.Exact || parsed <= 0 || parsed > math.MaxInt {
		return 0, false, invalid
	}
	return int(parsed), true, nil
}

func decodeReworkTarget(block *golden.HclBlock, ctx *hcl.EvalContext, scope string) (string, string, error) {
	attribute, ok := block.Attributes()["target"]
	if !ok {
		return "caller", "", nil
	}
	invalid := fmt.Errorf("%s target must be \"caller\" or \"worker.<name>\"", scope)
	raw := attribute.ExprString()
	if traversal, diags := hcl.AbsTraversalForExpr(attribute.Expr); !diags.HasErrors() {
		target, ok := traversalTarget(traversal)
		if !ok {
			return "", "", invalid
		}
		return target, raw, nil
	}
	value, err := attribute.Value(ctx)
	if err != nil {
		return "", "", err
	}
	unmarked, _ := value.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().Equals(cty.String) {
		return "", "", invalid
	}
	target := strings.TrimSpace(unmarked.AsString())
	if target == "caller" {
		return "caller", raw, nil
	}
	if workerTargetPattern.MatchString(target) {
		return target, raw, nil
	}
	return "", "", invalid
}

// traversalTarget normalizes a syntactic `caller` / `worker.<name>[<key>]` traversal.
func traversalTarget(traversal hcl.Traversal) (string, bool) {
	if len(traversal) == 0 || len(traversal) > 3 {
		return "", false
	}
	root, ok := traversal[0].(hcl.TraverseRoot)
	if !ok {
		return "", false
	}
	switch root.Name {
	case "caller":
		if len(traversal) != 1 {
			return "", false
		}
		return "caller", true
	case "worker":
		if len(traversal) < 2 {
			return "", false
		}
		name, ok := traversal[1].(hcl.TraverseAttr)
		if !ok || name.Name == "" {
			return "", false
		}
		target := "worker." + name.Name
		if len(traversal) == 3 {
			index, ok := traversal[2].(hcl.TraverseIndex)
			if !ok {
				return "", false
			}
			key, ok := indexKeyText(index.Key)
			if !ok {
				return "", false
			}
			target += "[" + key + "]"
		}
		return target, true
	default:
		return "", false
	}
}

func indexKeyText(key cty.Value) (string, bool) {
	unmarked, _ := key.UnmarkDeep()
	if !unmarked.IsKnown() || unmarked.IsNull() {
		return "", false
	}
	switch {
	case unmarked.Type().Equals(cty.String):
		text := unmarked.AsString()
		if strings.TrimSpace(text) == "" || strings.ContainsAny(text, "[]") {
			return "", false
		}
		return text, true
	case unmarked.Type().Equals(cty.Number):
		number := unmarked.AsBigFloat()
		if number.IsInf() || !number.IsInt() {
			return "", false
		}
		return number.Text('f', -1), true
	default:
		return "", false
	}
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
