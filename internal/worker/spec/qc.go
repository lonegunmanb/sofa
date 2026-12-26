package spec

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/golden"
	arbitratorspec "github.com/lonegunmanb/sofa/internal/arbitrator/spec"
	"github.com/lonegunmanb/sofa/internal/provider"
	"github.com/zclconf/go-cty/cty"
)

const (
	DefaultMaxQCRounds            = 3
	DefaultMaxGatekeeperReworks   = 3
	DefaultMaxQCNegotiationRounds = 10

	DefaultReviseTriageTimeout          = 60 * time.Second
	MinReviseTriageTimeout              = 5 * time.Second
	MaxReviseTriageTimeout              = 5 * time.Minute
	DefaultReviseTriageMaxOutputTokens  = 2048
	MinReviseTriageMaxOutputTokens      = 256
	MaxReviseTriageMaxOutputTokens      = 16384
	DefaultMaxConsecutivePedanticRounds = 2
	defaultReviseTriageTimeoutText      = "60s"
)

var (
	qcAllowedAttrs = map[string]struct{}{
		"criteria":                  {},
		"arbitrator":                {},
		"harness":                   {},
		"model_provider":            {},
		"model":                     {},
		"profile":                   {},
		"reasoning_effort":          {},
		"permission":                {},
		"context_window":            {},
		"auto_compact_token_limit":  {},
		"max_qc_rounds":             {},
		"freeze_after_round":        {},
		"blocker_quotas":            {},
		"max_qc_negotiation_rounds": {},
		"max_gatekeeper_reworks":    {},
		"tool_ids":                  {},
		"tool_call_quota":           {},
		"allowed_tools":             {},
		"disallowed_tools":          {},
		"skill_directories":         {},
		"skills":                    {},
		"disabled_skills":           {},
	}
	qcAllowedNested = map[string]struct{}{
		"retry":         {},
		"gatekeeper":    {},
		"revise_triage": {},
	}
)

var reviseTriageAllowedAttrs = map[string]struct{}{
	"model_provider":                  {},
	"model":                           {},
	"reasoning_effort":                {},
	"timeout":                         {},
	"max_output_tokens":               {},
	"guidance":                        {},
	"max_consecutive_pedantic_rounds": {},
}

// QCReviseTriageSpec is the decoded `qc { revise_triage { ... } }` block. A nil pointer on
// QCConfig means the block was not configured at all, preserving backward compatibility.
type QCReviseTriageSpec struct {
	ModelProvider    cty.Value
	ModelProviderSet bool
	Model            string
	ReasoningEffort  string
	Timeout          string
	MaxOutputTokens  int
	Guidance         string
	// MaxConsecutivePedanticRounds is the circuit-breaker threshold; 0 disables it.
	MaxConsecutivePedanticRounds int
	// MaxConsecutivePedanticRoundsSet distinguishes an explicit 0 from legacy payloads
	// that omitted the attribute.
	MaxConsecutivePedanticRoundsSet bool
	// GuidanceSensitive records that the guidance attribute carried a sensitive mark
	// so plan display and dynamic shard export never disclose its value.
	GuidanceSensitive bool
}

// DefaultQCReviseTriageSpec returns the decoded defaults for a configured `revise_triage {}`.
func DefaultQCReviseTriageSpec() *QCReviseTriageSpec {
	return &QCReviseTriageSpec{
		ModelProvider:                cty.NullVal(cty.EmptyObject),
		Timeout:                      defaultReviseTriageTimeoutText,
		MaxOutputTokens:              DefaultReviseTriageMaxOutputTokens,
		MaxConsecutivePedanticRounds: DefaultMaxConsecutivePedanticRounds,
	}
}

// Clone deep-copies a revise triage spec.
func (s *QCReviseTriageSpec) Clone() *QCReviseTriageSpec {
	if s == nil {
		return nil
	}
	cloned := *s
	return &cloned
}

// TimeoutDuration parses the configured timeout, applying the documented default when blank.
func (s *QCReviseTriageSpec) TimeoutDuration() (time.Duration, error) {
	raw := s.timeoutText()
	if raw == "" {
		return DefaultReviseTriageTimeout, nil
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fail("qc revise_triage timeout must be a duration between 5s and 5m")
	}
	if parsed < MinReviseTriageTimeout || parsed > MaxReviseTriageTimeout {
		return 0, fail("qc revise_triage timeout must be between 5s and 5m")
	}
	return parsed, nil
}

func (s *QCReviseTriageSpec) timeoutText() string {
	if s == nil {
		return ""
	}
	raw := strings.TrimSpace(s.Timeout)
	if raw == "" {
		return defaultReviseTriageTimeoutText
	}
	return raw
}

// ValidateQCReviseTriageSpec validates the configured timeout and output-token bounds.
func ValidateQCReviseTriageSpec(spec *QCReviseTriageSpec) error {
	if spec == nil {
		return nil
	}
	if _, err := spec.TimeoutDuration(); err != nil {
		return err
	}
	tokens := spec.MaxOutputTokens
	if tokens == 0 {
		tokens = DefaultReviseTriageMaxOutputTokens
	}
	if tokens < MinReviseTriageMaxOutputTokens || tokens > MaxReviseTriageMaxOutputTokens {
		return fail("qc revise_triage max_output_tokens must be between 256 and 16384")
	}
	if spec.MaxConsecutivePedanticRounds < 0 {
		return fail("qc revise_triage max_consecutive_pedantic_rounds must be non-negative")
	}
	return nil
}

// EffectiveMaxConsecutivePedanticRounds resolves the circuit-breaker threshold, defaulting
// omitted or legacy payload values to DefaultMaxConsecutivePedanticRounds.
func (s *QCReviseTriageSpec) EffectiveMaxConsecutivePedanticRounds() int {
	if s == nil {
		return DefaultMaxConsecutivePedanticRounds
	}
	if s.MaxConsecutivePedanticRoundsSet {
		return s.MaxConsecutivePedanticRounds
	}
	if s.MaxConsecutivePedanticRounds > 0 {
		return s.MaxConsecutivePedanticRounds
	}
	return DefaultMaxConsecutivePedanticRounds
}

type QCConfig struct {
	Criteria                  cty.Value
	Harness                   cty.Value
	ModelProvider             cty.Value
	ModelProviderSet          bool
	Model                     string
	Profile                   string
	ReasoningEffort           string
	Permission                string
	ContextWindow             int64
	ContextWindowSet          bool
	AutoCompactTokenLimit     int64
	AutoCompactTokenLimitSet  bool
	MaxQCRounds               int
	FreezeAfterRound          int
	BlockerQuotas             []int
	MaxQCNegotiationRounds    int
	MaxQCNegotiationRoundsSet bool
	MaxGatekeeperReworks      int
	MaxGatekeeperReworksSet   bool
	Arbitrator                cty.Value
	ArbitratorAddr            string
	ArbitratorConfig          *arbitratorspec.ArbitratorConfig
	Gatekeepers               []GatekeeperConfig
	ToolIDs                   []string
	ToolCallQuota             map[string]int
	AllowedTools              []string
	DisallowedTools           []string
	SkillDirectories          []string
	Skills                    []string
	DisabledSkills            []string
	Retry                     provider.RetryOverride
	ReviseTriage              *QCReviseTriageSpec
}

func (q QCConfig) Clone() QCConfig {
	cloned := q //nolint:tmgocheck // slice fields are deep-cloned via element Clone; remaining pointer and cty fields are immutable plan handles
	if q.Gatekeepers != nil {
		cloned.Gatekeepers = make([]GatekeeperConfig, len(q.Gatekeepers))
		for i, g := range q.Gatekeepers {
			cloned.Gatekeepers[i] = g.Clone()
		}
	}
	cloned.ToolIDs = slices.Clone(q.ToolIDs)
	cloned.BlockerQuotas = slices.Clone(q.BlockerQuotas)
	cloned.ToolCallQuota = maps.Clone(q.ToolCallQuota)
	cloned.AllowedTools = slices.Clone(q.AllowedTools)
	cloned.DisallowedTools = slices.Clone(q.DisallowedTools)
	cloned.SkillDirectories = slices.Clone(q.SkillDirectories)
	cloned.Skills = slices.Clone(q.Skills)
	cloned.DisabledSkills = slices.Clone(q.DisabledSkills)
	cloned.Retry = cloneRetryOverride(q.Retry)
	if q.ReviseTriage != nil {
		cloned.ReviseTriage = q.ReviseTriage.Clone()
	}
	if q.ArbitratorConfig != nil {
		snapshot := q.ArbitratorConfig.Clone()
		cloned.ArbitratorConfig = &snapshot
	}
	return cloned
}

func decodeQC(block *golden.HclBlock, ctx *hcl.EvalContext, deferred *bool) (QCConfig, error) {
	if len(block.Labels) != 0 {
		return QCConfig{}, fail("worker qc block does not accept labels")
	}
	if err := validateNestedBlockSchema(block, "qc", qcAllowedAttrs, qcAllowedNested); err != nil {
		return QCConfig{}, err
	}

	criteria, hasCriteria, err := decodeQCCriteria(block, ctx, deferred)
	if err != nil {
		return QCConfig{}, err
	}
	result := QCConfig{
		Criteria:      criteria,
		Harness:       cty.NullVal(cty.EmptyObject),
		ModelProvider: cty.NullVal(cty.EmptyObject),
	}
	if err := decodeQCRounds(block, ctx, &result); err != nil {
		return QCConfig{}, err
	}
	if err := decodeQCContextWindow(block, ctx, &result); err != nil {
		return QCConfig{}, err
	}
	if err := decodeQCArbitratorField(block, ctx, deferred, &result); err != nil {
		return QCConfig{}, err
	}
	if err := decodeQCGatekeeperReworks(block, ctx, &result); err != nil {
		return QCConfig{}, err
	}
	if err := decodeQCStringFields(block, ctx, &result); err != nil {
		return QCConfig{}, err
	}
	if err := decodeQCToolSettings(block, ctx, &result); err != nil {
		return QCConfig{}, err
	}
	if err := decodeQCBlockRefs(block, ctx, &result); err != nil {
		return QCConfig{}, err
	}
	if err := decodeQCNestedSettings(block, ctx, deferred, hasCriteria, &result); err != nil {
		return QCConfig{}, err
	}
	return result, nil
}

func decodeQCCriteria(block *golden.HclBlock, ctx *hcl.EvalContext, deferred *bool) (cty.Value, bool, error) {
	criteria := cty.MapValEmpty(cty.String)
	criteriaAttr, ok := block.Attributes()["criteria"]
	if !ok {
		return criteria, false, nil
	}
	val, diags := criteriaAttr.Expr.Value(ctx)
	if diags.HasErrors() {
		return cty.NilVal, false, diags
	}
	unmarkedCriteria, _ := val.UnmarkDeep()
	if unmarkedCriteria.IsNull() {
		return criteria, false, nil
	}
	vt := unmarkedCriteria.Type()
	if !unmarkedCriteria.IsKnown() {
		if deferred == nil || (!vt.IsMapType() && !vt.IsObjectType() && vt != cty.DynamicPseudoType) {
			return cty.NilVal, false, fail("qc criteria must be a known non-empty map(string)")
		}
		*deferred = true
		return val, true, nil
	}
	if (!vt.IsMapType() && !vt.IsObjectType()) || unmarkedCriteria.LengthInt() == 0 {
		return cty.NilVal, false, fail("qc criteria must be a known non-empty map(string)")
	}
	if err := validateQCCriteriaElements(unmarkedCriteria, deferred); err != nil {
		return cty.NilVal, false, err
	}
	return val, true, nil
}

func validateQCCriteriaElements(criteria cty.Value, deferred *bool) error {
	for iterator := criteria.ElementIterator(); iterator.Next(); {
		key, value := iterator.Element()
		if strings.TrimSpace(key.AsString()) == "" {
			return fail("qc criteria keys and values must be non-empty strings")
		}
		if !value.IsKnown() {
			if deferred == nil || (!value.Type().Equals(cty.String) && value.Type() != cty.DynamicPseudoType) {
				return fail("qc criteria must be a known non-empty map(string)")
			}
			*deferred = true
			continue
		}
		if value.IsNull() || !value.Type().Equals(cty.String) || strings.TrimSpace(value.AsString()) == "" {
			return fail("qc criteria keys and values must be non-empty strings")
		}
	}
	return nil
}

func decodeQCRounds(block *golden.HclBlock, ctx *hcl.EvalContext, result *QCConfig) error {
	maxRounds, err := optionalWholeInt(block, ctx, "max_qc_rounds", DefaultMaxQCRounds, "qc")
	if err != nil {
		return err
	}
	if maxRounds <= 0 {
		return fail("qc max_qc_rounds must be positive")
	}
	result.MaxQCRounds = maxRounds

	freezeAfterPtr, freezeAfterSet, err := optionalWholeIntPtr(block, ctx, "freeze_after_round", "qc")
	if err != nil {
		return err
	}
	if freezeAfterSet {
		if *freezeAfterPtr <= 0 {
			return fail("qc freeze_after_round must be positive")
		}
		result.FreezeAfterRound = *freezeAfterPtr
	}

	quotas, err := optionalNonNegativeIntList(block, ctx, "blocker_quotas", "qc")
	if err != nil {
		return err
	}
	result.BlockerQuotas = quotas

	result.MaxQCNegotiationRounds = DefaultMaxQCNegotiationRounds
	maxNegotiationPtr, negotiationSet, err := optionalWholeIntPtr(block, ctx, "max_qc_negotiation_rounds", "qc")
	if err != nil {
		return err
	}
	if negotiationSet {
		if *maxNegotiationPtr < 0 {
			return fail("qc max_qc_negotiation_rounds must be non-negative")
		}
		result.MaxQCNegotiationRounds = *maxNegotiationPtr
		result.MaxQCNegotiationRoundsSet = true
	}
	return nil
}

func decodeQCContextWindow(block *golden.HclBlock, ctx *hcl.EvalContext, result *QCConfig) error {
	contextWindow, contextSet, err := optionalPositiveInt64Attr(block, ctx, "context_window", "qc")
	if err != nil {
		return err
	}
	autoCompact, autoSet, err := optionalPositiveInt64Attr(block, ctx, "auto_compact_token_limit", "qc")
	if err != nil {
		return err
	}
	if contextSet {
		result.ContextWindow = contextWindow
		result.ContextWindowSet = true
	}
	if autoSet {
		result.AutoCompactTokenLimit = autoCompact
		result.AutoCompactTokenLimitSet = true
	}
	return validateAutoCompactLimit(result.ContextWindow, result.AutoCompactTokenLimit, "qc")
}

func decodeQCArbitratorField(block *golden.HclBlock, ctx *hcl.EvalContext, deferred *bool, result *QCConfig) error {
	arbitratorVal, arbitratorAddr, hasArbitrator, err := decodeQCArbitrator(block, ctx, deferred)
	if err != nil {
		return err
	}
	result.Arbitrator = arbitratorVal
	result.ArbitratorAddr = arbitratorAddr
	if !hasArbitrator {
		return nil
	}
	if snapshot, ok := LookupArbitratorConfig(ctx, arbitratorAddr); ok {
		result.ArbitratorConfig = snapshot
	} else {
		result.ArbitratorConfig = &arbitratorspec.ArbitratorConfig{Address: arbitratorAddr}
	}
	return nil
}

func decodeQCGatekeeperReworks(block *golden.HclBlock, ctx *hcl.EvalContext, result *QCConfig) error {
	result.MaxGatekeeperReworks = DefaultMaxGatekeeperReworks
	maxGKReworksPtr, maxGKReworksSet, err := optionalWholeIntPtr(block, ctx, "max_gatekeeper_reworks", "qc")
	if err != nil {
		return err
	}
	if maxGKReworksSet {
		if *maxGKReworksPtr < 0 {
			return fail("qc max_gatekeeper_reworks must be non-negative")
		}
		result.MaxGatekeeperReworks = *maxGKReworksPtr
		result.MaxGatekeeperReworksSet = true
	}
	return nil
}

func decodeQCStringFields(block *golden.HclBlock, ctx *hcl.EvalContext, result *QCConfig) error {
	if model, set, err := optionalKnownString(block, ctx, "model", "qc"); err != nil {
		return err
	} else if set {
		if strings.TrimSpace(model) == "" {
			return fail("qc model must not be empty")
		}
		result.Model = model
	}
	if profile, set, err := optionalKnownString(block, ctx, "profile", "qc"); err != nil {
		return err
	} else if set {
		if strings.TrimSpace(profile) == "" {
			return fail("qc profile must not be empty")
		}
		result.Profile = profile
	}
	if effort, set, err := optionalKnownString(block, ctx, "reasoning_effort", "qc"); err != nil {
		return err
	} else if set {
		if strings.TrimSpace(effort) == "" {
			return fail("qc reasoning_effort must not be empty")
		}
		result.ReasoningEffort = effort
	}
	if perm, set, err := optionalKnownString(block, ctx, "permission", "qc"); err != nil {
		return err
	} else if set {
		if perm != "approve_all" {
			return fail("qc permission must be approve_all")
		}
		result.Permission = perm
	}
	return nil
}

func decodeQCToolSettings(block *golden.HclBlock, ctx *hcl.EvalContext, result *QCConfig) error {
	var err error
	if result.ToolIDs, err = optionalKnownStringList(block, ctx, "tool_ids", "qc", true); err != nil {
		return err
	}
	if result.ToolCallQuota, err = optionalIntMap(block, ctx, "tool_call_quota", "qc"); err != nil {
		return err
	}
	if err := validateToolCallQuota(result.ToolCallQuota, result.ToolIDs, "qc"); err != nil {
		return err
	}
	if result.AllowedTools, err = optionalKnownStringList(block, ctx, "allowed_tools", "qc", true); err != nil {
		return err
	}
	if result.DisallowedTools, err = optionalKnownStringList(block, ctx, "disallowed_tools", "qc", true); err != nil {
		return err
	}
	if result.SkillDirectories, err = optionalKnownStringList(block, ctx, "skill_directories", "qc", true); err != nil {
		return err
	}
	if result.Skills, err = optionalKnownStringList(block, ctx, "skills", "qc", true); err != nil {
		return err
	}
	if result.DisabledSkills, err = optionalKnownStringList(block, ctx, "disabled_skills", "qc", true); err != nil {
		return err
	}
	return nil
}

func decodeQCBlockRefs(block *golden.HclBlock, ctx *hcl.EvalContext, result *QCConfig) error {
	var err error
	if result.Harness, err = optionalBlockReference(block, ctx, "harness", "harness", "qc"); err != nil {
		return err
	}
	attr, ok := block.Attributes()["model_provider"]
	if !ok {
		return nil
	}
	result.ModelProviderSet = true
	val, diags := attr.Expr.Value(ctx)
	if diags.HasErrors() {
		return diags
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() {
		return nil
	}
	if err := validateBlockReference(val, "model_provider", "qc model_provider"); err != nil {
		return err
	}
	result.ModelProvider = val
	return nil
}

func decodeQCNestedSettings(
	block *golden.HclBlock,
	ctx *hcl.EvalContext,
	deferred *bool,
	hasCriteria bool,
	result *QCConfig,
) error {
	var retryBlocks []*golden.HclBlock
	var reviseTriageBlocks []*golden.HclBlock
	gatekeeperNames := map[string]struct{}{}
	for _, nested := range block.NestedBlocks() {
		switch nested.Type {
		case "retry":
			retryBlocks = append(retryBlocks, nested)
		case "revise_triage":
			reviseTriageBlocks = append(reviseTriageBlocks, nested)
		case "gatekeeper":
			gk, hasUnknown, err := decodeGatekeeper(nested, ctx, deferred != nil)
			if err != nil {
				return err
			}
			if hasUnknown && deferred != nil {
				*deferred = true
			}
			if _, exists := gatekeeperNames[gk.Name]; exists {
				return fail("qc gatekeeper %q is declared more than once", gk.Name)
			}
			gatekeeperNames[gk.Name] = struct{}{}
			result.Gatekeepers = append(result.Gatekeepers, gk)
		}
	}
	if len(retryBlocks) > 1 {
		return fail("qc supports at most one retry block")
	}
	if len(retryBlocks) == 1 {
		retry, err := decodeRetry(retryBlocks[0], ctx, "qc retry")
		if err != nil {
			return err
		}
		result.Retry = retry
	}
	if len(reviseTriageBlocks) > 1 {
		return fail("qc supports at most one revise_triage block")
	}
	if len(reviseTriageBlocks) == 1 {
		reviseTriage, err := decodeQCReviseTriage(reviseTriageBlocks[0], ctx, deferred)
		if err != nil {
			return err
		}
		result.ReviseTriage = reviseTriage
	}
	if !hasCriteria && len(result.Gatekeepers) == 0 {
		return fail("qc block must declare at least one gatekeeper or non-empty criteria")
	}
	return nil
}

// decodeQCReviseTriage decodes the optional `qc { revise_triage { ... } }` nested block.
// Unknown attribute values defer evaluation to apply time; an unknown model_provider mirrors
// decodeQCArbitrator and marks the whole worker deferred.
func decodeQCReviseTriage(block *golden.HclBlock, ctx *hcl.EvalContext, deferred *bool) (*QCReviseTriageSpec, error) {
	if len(block.Labels) != 0 {
		return nil, fail("qc revise_triage block does not accept labels")
	}
	if err := validateNestedBlockSchema(block, "qc revise_triage", reviseTriageAllowedAttrs, nil); err != nil {
		return nil, err
	}
	decoder := &reviseTriageDecoder{block: block, ctx: ctx, deferred: deferred}
	result := DefaultQCReviseTriageSpec()
	if err := decoder.decodeTimeout(&result.Timeout); err != nil {
		return nil, err
	}
	if err := decoder.decodeMaxTokens(&result.MaxOutputTokens); err != nil {
		return nil, err
	}
	if err := decoder.decodeMaxConsecutivePedanticRounds(&result.MaxConsecutivePedanticRounds, &result.MaxConsecutivePedanticRoundsSet); err != nil {
		return nil, err
	}
	if err := decoder.decodeStringAttr("model", &result.Model, nil); err != nil {
		return nil, err
	}
	if err := decoder.decodeStringAttr("reasoning_effort", &result.ReasoningEffort, nil); err != nil {
		return nil, err
	}
	if err := decoder.decodeStringAttr("guidance", &result.Guidance, &result.GuidanceSensitive); err != nil {
		return nil, err
	}
	if err := decoder.decodeProvider(&result.ModelProvider, &result.ModelProviderSet); err != nil {
		return nil, err
	}
	if !decoder.unknown {
		if err := ValidateQCReviseTriageSpec(result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

type reviseTriageAttr struct {
	present bool
	unknown bool
	value   cty.Value
	raw     cty.Value
}

type reviseTriageDecoder struct {
	block    *golden.HclBlock
	ctx      *hcl.EvalContext
	deferred *bool
	unknown  bool
}

func (d *reviseTriageDecoder) eval(name string) (reviseTriageAttr, error) {
	attr, ok := d.block.Attributes()[name]
	if !ok {
		return reviseTriageAttr{}, nil
	}
	value, diags := attr.Expr.Value(d.ctx)
	if diags.HasErrors() {
		return reviseTriageAttr{}, diags
	}
	unmarked, _ := value.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() {
		return reviseTriageAttr{present: true}, nil
	}
	if !unmarked.IsWhollyKnown() {
		d.unknown = true
		if d.deferred != nil {
			*d.deferred = true
		}
		return reviseTriageAttr{present: true, unknown: true, raw: value}, nil
	}
	return reviseTriageAttr{present: true, value: value, raw: value}, nil
}

func (d *reviseTriageDecoder) decodeTimeout(dst *string) error {
	attr, err := d.eval("timeout")
	if err != nil || !attr.present || attr.unknown || attr.value == cty.NilVal {
		return err
	}
	unmarked, _ := attr.value.UnmarkDeep()
	if !unmarked.Type().Equals(cty.String) {
		return fail("qc revise_triage timeout must be a string")
	}
	*dst = strings.TrimSpace(unmarked.AsString())
	if *dst == "" {
		*dst = defaultReviseTriageTimeoutText
	}
	return nil
}

func (d *reviseTriageDecoder) decodeMaxTokens(dst *int) error {
	attr, err := d.eval("max_output_tokens")
	if err != nil || !attr.present || attr.unknown || attr.value == cty.NilVal {
		return err
	}
	unmarked, _ := attr.value.UnmarkDeep()
	tokens, err := ctyToWholeInt(unmarked, "qc revise_triage max_output_tokens")
	if err != nil {
		return err
	}
	*dst = tokens
	return nil
}

func (d *reviseTriageDecoder) decodeMaxConsecutivePedanticRounds(dst *int, set *bool) error {
	attr, err := d.eval("max_consecutive_pedantic_rounds")
	if err != nil || !attr.present || attr.unknown || attr.value == cty.NilVal {
		return err
	}
	unmarked, _ := attr.value.UnmarkDeep()
	rounds, err := ctyToWholeInt(unmarked, "qc revise_triage max_consecutive_pedantic_rounds")
	if err != nil {
		return err
	}
	if rounds < 0 {
		return fail("qc revise_triage max_consecutive_pedantic_rounds must be non-negative")
	}
	*dst = rounds
	*set = true
	return nil
}

func (d *reviseTriageDecoder) decodeStringAttr(name string, dst *string, sensitive *bool) error {
	attr, err := d.eval(name)
	if err != nil || !attr.present || attr.unknown || attr.value == cty.NilVal {
		return err
	}
	unmarked, _ := attr.value.UnmarkDeep()
	if !unmarked.Type().Equals(cty.String) {
		return fail("qc revise_triage %s must be a string", name)
	}
	*dst = strings.TrimSpace(unmarked.AsString())
	if sensitive != nil {
		*sensitive = attr.raw != cty.NilVal && attr.raw.HasMarkDeep(golden.SensitiveMark)
	}
	return nil
}

func (d *reviseTriageDecoder) decodeProvider(dst *cty.Value, set *bool) error {
	attr, err := d.eval("model_provider")
	if err != nil || !attr.present {
		return err
	}
	*set = true
	if attr.unknown {
		*dst = attr.raw
		if d.deferred == nil {
			return fail("qc revise_triage model_provider must reference a model_provider block")
		}
		return nil
	}
	if attr.value == cty.NilVal {
		*dst = cty.NullVal(cty.EmptyObject)
		return nil
	}
	if err := validateBlockReference(attr.value, "model_provider", "qc revise_triage model_provider"); err != nil {
		return err
	}
	*dst = attr.value
	return nil
}

// decodeQCArbitrator decodes the optional `arbitrator` reference from its already-evaluated
// cty object. The AST expression is deliberately never inspected: dynamic_worker and
// serialized_worker elements are re-bound to synthetic `__sofa_leaf_N` variables, so only the
// resolved object (carrying `kind` and `address`) proves the target block family.
func decodeQCArbitrator(block *golden.HclBlock, ctx *hcl.EvalContext, deferred *bool) (cty.Value, string, bool, error) {
	attr, ok := block.Attributes()["arbitrator"]
	if !ok {
		return cty.NullVal(cty.EmptyObject), "", false, nil
	}
	value, diags := attr.Expr.Value(ctx)
	if diags.HasErrors() {
		return cty.NilVal, "", false, diags
	}
	unmarked, _ := value.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() {
		return cty.NullVal(cty.EmptyObject), "", false, nil
	}
	if !unmarked.IsKnown() {
		if deferred != nil {
			*deferred = true
			return cty.NullVal(cty.EmptyObject), "", false, nil
		}
		return cty.NilVal, "", false, fail("qc arbitrator must reference an arbitrator block")
	}
	addr, err := ArbitratorReferenceAddress(unmarked)
	if err != nil {
		return cty.NilVal, "", false, err
	}
	return value, addr, true, nil
}

// ArbitratorReferenceAddress validates that an evaluated cty value is a real
// `arbitrator "<type>" "<name>"` reference and returns its three-segment address.
func ArbitratorReferenceAddress(val cty.Value) (string, error) {
	unmarked, _ := val.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.Type().IsObjectType() {
		return "", fail("qc arbitrator must reference an arbitrator block")
	}
	if !unmarked.Type().HasAttribute("kind") || !unmarked.Type().HasAttribute("address") {
		return "", fail("qc arbitrator must reference an arbitrator block")
	}
	kind := unmarked.GetAttr("kind")
	addr := unmarked.GetAttr("address")
	if !kind.IsKnown() || kind.IsNull() || !kind.Type().Equals(cty.String) || kind.AsString() != arbitratorspec.Kind {
		return "", fail("qc arbitrator must reference an arbitrator block")
	}
	if !addr.IsKnown() || addr.IsNull() || !addr.Type().Equals(cty.String) || strings.TrimSpace(addr.AsString()) == "" {
		return "", fail("qc arbitrator must reference an arbitrator block")
	}
	return addr.AsString(), nil
}

// hasNonEmptyQCCriteria reports whether qc.criteria holds at least one entry.
func hasNonEmptyQCCriteria(criteria cty.Value) bool {
	unmarked, _ := criteria.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() {
		return false
	}
	if !unmarked.Type().IsMapType() && !unmarked.Type().IsObjectType() {
		return false
	}
	return unmarked.LengthInt() > 0
}

// EffectiveQCArbitratorHarnessModel resolves the (harness name, model) pair that the
// duo-review heterogeneity gate compares, inheriting both members from the owning worker
// when qc omits them.
func EffectiveQCArbitratorHarnessModel(qc *QCConfig, workerHarness cty.Value, workerModel string) (string, string) {
	harnessName := ReferenceName(workerHarness)
	model := strings.TrimSpace(workerModel)
	if qc == nil {
		return harnessName, model
	}
	if name := ReferenceName(qc.Harness); name != "" {
		harnessName = name
	}
	if trimmed := strings.TrimSpace(qc.Model); trimmed != "" {
		model = trimmed
	}
	return harnessName, model
}

func optionalNonNegativeIntList(block *golden.HclBlock, ctx *hcl.EvalContext, name, scope string) ([]int, error) {
	attr, ok := block.Attributes()[name]
	if !ok {
		return nil, nil
	}
	val, diags := attr.Expr.Value(ctx)
	if diags.HasErrors() {
		return nil, diags
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() {
		return nil, nil
	}
	if !unmarked.IsWhollyKnown() {
		return nil, fail("%s %s must be a known list of non-negative integers", scope, name)
	}
	vt := unmarked.Type()
	if !vt.IsListType() && !vt.IsTupleType() && !vt.IsSetType() {
		return nil, fail("%s %s must be a list of non-negative integers", scope, name)
	}
	out := make([]int, 0, unmarked.LengthInt())
	for it := unmarked.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		n, err := ctyToWholeInt(elem, fmt.Sprintf("%s %s", scope, name))
		if err != nil {
			return nil, err
		}
		if n < 0 {
			return nil, fail("%s %s entries must be non-negative", scope, name)
		}
		out = append(out, n)
	}
	return out, nil
}

// ReferenceName reads the `name` attribute of a block reference object, falling back to the
// last segment of its address.
func ReferenceName(val cty.Value) string {
	unmarked, _ := val.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().IsObjectType() {
		return ""
	}
	if unmarked.Type().HasAttribute("name") {
		name := unmarked.GetAttr("name")
		if name.IsKnown() && !name.IsNull() && name.Type().Equals(cty.String) && strings.TrimSpace(name.AsString()) != "" {
			return strings.TrimSpace(name.AsString())
		}
	}
	if unmarked.Type().HasAttribute("address") {
		addr := unmarked.GetAttr("address")
		if addr.IsKnown() && !addr.IsNull() && addr.Type().Equals(cty.String) {
			parts := strings.Split(strings.TrimSpace(addr.AsString()), ".")
			if len(parts) > 0 {
				return parts[len(parts)-1]
			}
		}
	}
	return ""
}

// ValidateQCArbitrator validates all cross-block invariants when qc.ArbitratorConfig != nil.
// effectiveQCHarness and effectiveQCModel are the resolved harness name and model of QC
// (inheriting from owning worker when omitted on qc).
func ValidateQCArbitrator(scope string, effectiveQCHarness, effectiveQCModel string, qc *QCConfig) error {
	if qc == nil || qc.ArbitratorConfig == nil {
		return nil
	}
	if qc.MaxQCNegotiationRoundsSet && qc.MaxQCNegotiationRounds > 0 {
		return fmt.Errorf("%s: qc max_qc_negotiation_rounds must be 0 or omitted when arbitrator is configured", scope)
	}
	if !qc.MaxQCNegotiationRoundsSet {
		qc.MaxQCNegotiationRounds = 0
	}
	if !hasNonEmptyQCCriteria(qc.Criteria) {
		return fmt.Errorf("%s: qc arbitrator requires non-empty qc criteria", scope)
	}
	duo := qc.ArbitratorConfig.DuoReview
	if duo == nil {
		return nil
	}
	if duo.MaxArbitrations < 1 {
		return fmt.Errorf("%s: qc arbitrator %q max_arbitrations must be a positive integer", scope, qc.ArbitratorConfig.Address)
	}
	if qc.MaxQCRounds < duo.TriggerAfterRound+1 {
		return fmt.Errorf(
			"%s: qc max_qc_rounds (%d) must be at least trigger_after_round + 1 (%d) when arbitrator is configured",
			scope, qc.MaxQCRounds, duo.TriggerAfterRound+1,
		)
	}
	address := qc.ArbitratorConfig.Address
	qcPair := [2]string{strings.TrimSpace(effectiveQCHarness), strings.TrimSpace(effectiveQCModel)}
	expert1 := [2]string{strings.TrimSpace(duo.Expert1.HarnessName), strings.TrimSpace(duo.Expert1.Model)}
	expert2 := [2]string{strings.TrimSpace(duo.Expert2.HarnessName), strings.TrimSpace(duo.Expert2.Model)}
	if qcPair == expert1 {
		return fmt.Errorf(
			"%s: qc arbitrator %q expert1 (%s, %s) must differ from qc (%s, %s)",
			scope, address, expert1[0], expert1[1], qcPair[0], qcPair[1],
		)
	}
	if qcPair == expert2 {
		return fmt.Errorf(
			"%s: qc arbitrator %q expert2 (%s, %s) must differ from qc (%s, %s)",
			scope, address, expert2[0], expert2[1], qcPair[0], qcPair[1],
		)
	}
	if expert1 == expert2 {
		return fmt.Errorf(
			"%s: qc arbitrator %q expert1 and expert2 must not use identical (harness, model): (%s, %s)",
			scope, address, expert1[0], expert1[1],
		)
	}
	return nil
}

// LookupArbitratorConfig resolves `arbitrator.<type>.<name>` from an already-built
// evaluation context (planner or applyeval) into its inline snapshot.
func LookupArbitratorConfig(ctx *hcl.EvalContext, addr string) (*arbitratorspec.ArbitratorConfig, bool) {
	if ctx == nil {
		return nil, false
	}
	parts := strings.Split(strings.TrimSpace(addr), ".")
	if len(parts) != 3 || parts[0] != arbitratorspec.Kind {
		return nil, false
	}
	root, ok := lookupEvalVariable(ctx, arbitratorspec.Kind)
	if !ok {
		return nil, false
	}
	rootUnmarked, _ := root.UnmarkDeep()
	if rootUnmarked == cty.NilVal || rootUnmarked.IsNull() || !rootUnmarked.IsKnown() || !rootUnmarked.Type().IsObjectType() {
		return nil, false
	}
	if !rootUnmarked.Type().HasAttribute(parts[1]) {
		return nil, false
	}
	typeRaw := rootUnmarked.GetAttr(parts[1])
	typeVal, _ := typeRaw.UnmarkDeep()
	if typeVal == cty.NilVal || typeVal.IsNull() || !typeVal.IsKnown() || !typeVal.Type().IsObjectType() {
		return nil, false
	}
	if !typeVal.Type().HasAttribute(parts[2]) {
		return nil, false
	}
	snapshotRaw := typeVal.GetAttr(parts[2])
	snapshot, _ := snapshotRaw.UnmarkDeep()
	cfg, err := DecodeArbitratorConfigValue("qc arbitrator "+addr, snapshot)
	if err != nil {
		return nil, false
	}
	// `ArbitratorBlock.Values()` only publishes `{address, kind, type, name}` during plan-time
	// expression evaluation, so a context lookup can yield a snapshot without any expert
	// detail. Such a value is not a usable snapshot: callers must fall back to the module
	// registry (plan time) or the exported `arbitrator_config` (apply time).
	if cfg.DuoReview == nil || (strings.TrimSpace(cfg.DuoReview.Expert1.Model) == "" && strings.TrimSpace(cfg.DuoReview.Expert2.Model) == "") {
		return nil, false
	}
	return cfg, true
}

// DecodeArbitratorConfigValue decodes an inline `qc.arbitrator_config` snapshot back into the
// plan-time ArbitratorConfig. Retry overrides are intentionally not decoded here: the duo
// validation and runtime binding only need the experts' (harness, model) and round budget.
func DecodeArbitratorConfigValue(scope string, val cty.Value) (*arbitratorspec.ArbitratorConfig, error) {
	unmarked, _ := val.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().IsObjectType() {
		return nil, fmt.Errorf("%s must be a known object", scope)
	}
	address := strings.TrimSpace(stringAttrOr(unmarked, "address", ""))
	if address == "" {
		return nil, fmt.Errorf("%s address is required", scope)
	}
	parts := strings.Split(address, ".")
	cfg := &arbitratorspec.ArbitratorConfig{
		Address: address,
		Type:    stringAttrOr(unmarked, "type", ""),
		Name:    stringAttrOr(unmarked, "name", ""),
	}
	if cfg.Type == "" && len(parts) == 3 {
		cfg.Type = parts[1]
	}
	if cfg.Name == "" && len(parts) == 3 {
		cfg.Name = parts[2]
	}
	duo := arbitratorspec.DuoReviewConfig{
		TriggerAfterRound:             arbitratorspec.DefaultTriggerAfterRound,
		MaxArbitrations:               arbitratorspec.DefaultMaxArbitrations,
		FreshQCAfterArbitration:       arbitratorspec.DefaultFreshQCAfterArbitration,
		RequireHumanConfirmOnOverride: arbitratorspec.DefaultRequireHumanOnOverride,
	}
	if n, ok := intAttr(unmarked, "trigger_after_round"); ok {
		duo.TriggerAfterRound = n
	}
	if n, ok := intAttr(unmarked, "max_arbitrations"); ok {
		duo.MaxArbitrations = n
	}
	if b, ok := boolAttr(unmarked, "fresh_qc_after_arbitration"); ok {
		duo.FreshQCAfterArbitration = b
	}
	if b, ok := boolAttr(unmarked, "require_human_confirm_on_override"); ok {
		duo.RequireHumanConfirmOnOverride = b
	}
	if expertVal, ok := objectAttr(unmarked, "expert1"); ok {
		duo.Expert1 = DecodeExpertConfigValue(scope+" expert1", expertVal)
	}
	if expertVal, ok := objectAttr(unmarked, "expert2"); ok {
		duo.Expert2 = DecodeExpertConfigValue(scope+" expert2", expertVal)
	}
	cfg.DuoReview = &duo
	return cfg, nil
}

// DecodeExpertConfigValue decodes one read-only expert snapshot from cty.
func DecodeExpertConfigValue(scope string, val cty.Value) arbitratorspec.ExpertConfig {
	unmarked, _ := val.UnmarkDeep()
	expert := arbitratorspec.ExpertConfig{
		Harness:       cty.NullVal(cty.EmptyObject),
		ModelProvider: cty.NullVal(cty.EmptyObject),
	}
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().IsObjectType() {
		return expert
	}
	if harness, ok := objectAttr(unmarked, "harness"); ok {
		expert.Harness = harness
	}
	expert.HarnessName = strings.TrimSpace(stringAttrOr(unmarked, "harness_name", ""))
	if expert.HarnessName == "" {
		expert.HarnessName = ReferenceName(expert.Harness)
	}
	if providerVal, ok := objectAttr(unmarked, "model_provider"); ok {
		expert.ModelProvider = providerVal
	}
	if b, ok := boolAttr(unmarked, "model_provider_set"); ok {
		expert.ModelProviderSet = b
	}
	expert.Model = stringAttrOr(unmarked, "model", "")
	expert.Profile = stringAttrOr(unmarked, "profile", "")
	expert.ReasoningEffort = stringAttrOr(unmarked, "reasoning_effort", "")
	expert.Permission = stringAttrOr(unmarked, "permission", "")
	expert.ToolIDs = stringListAttr(unmarked, "tool_ids")
	expert.ToolCallQuota = intMapAttr(unmarked, "tool_call_quota")
	expert.AllowedTools = stringListAttr(unmarked, "allowed_tools")
	expert.DisallowedTools = stringListAttr(unmarked, "disallowed_tools")
	expert.SkillDirectories = stringListAttr(unmarked, "skill_directories")
	expert.Skills = stringListAttr(unmarked, "skills")
	expert.DisabledSkills = stringListAttr(unmarked, "disabled_skills")
	return expert
}

func stringAttrOr(obj cty.Value, name, fallback string) string {
	val, ok := objectAttr(obj, name)
	if !ok {
		return fallback
	}
	if !val.IsKnown() || val.IsNull() || !val.Type().Equals(cty.String) {
		return fallback
	}
	return val.AsString()
}

func intAttr(obj cty.Value, name string) (int, bool) {
	val, ok := objectAttr(obj, name)
	if !ok || !val.IsKnown() || val.IsNull() || !val.Type().Equals(cty.Number) {
		return 0, false
	}
	n, err := ctyToWholeInt(val, name)
	if err != nil {
		return 0, false
	}
	return n, true
}

func boolAttr(obj cty.Value, name string) (bool, bool) {
	val, ok := objectAttr(obj, name)
	if !ok || !val.IsKnown() || val.IsNull() || !val.Type().Equals(cty.Bool) {
		return false, false
	}
	return val.True(), true
}

func stringListAttr(obj cty.Value, name string) []string {
	val, ok := objectAttr(obj, name)
	if !ok || !val.IsKnown() || val.IsNull() {
		return nil
	}
	if !val.Type().IsListType() && !val.Type().IsSetType() && !val.Type().IsTupleType() {
		return nil
	}
	out := make([]string, 0, val.LengthInt())
	for iterator := val.ElementIterator(); iterator.Next(); {
		_, elem := iterator.Element()
		if !elem.IsKnown() || elem.IsNull() || !elem.Type().Equals(cty.String) {
			continue
		}
		out = append(out, elem.AsString())
	}
	return out
}

func intMapAttr(obj cty.Value, name string) map[string]int {
	val, ok := objectAttr(obj, name)
	if !ok || !val.IsKnown() || val.IsNull() || !val.Type().IsMapType() {
		return nil
	}
	out := make(map[string]int, val.LengthInt())
	for iterator := val.ElementIterator(); iterator.Next(); {
		key, elem := iterator.Element()
		if !elem.IsKnown() || elem.IsNull() || !elem.Type().Equals(cty.Number) {
			continue
		}
		n, err := ctyToWholeInt(elem, name)
		if err != nil {
			continue
		}
		out[key.AsString()] = n
	}
	return out
}

// validatePlannedQCArbitrator resolves the referenced arbitrator snapshot and enforces the
// five frozen duo-review invariants. Deferred workers are validated at apply time instead,
// because their planned QC may still carry unknown values.
func (w *WorkerBlock) validatePlannedQCArbitrator(reg ModuleRegistry) error {
	if reg == nil || w.planned.QC == nil {
		return nil
	}
	if w.planned.DeferredExpression != "" {
		return nil
	}
	return ValidateWorkerQCArbitrator(w.planned, reg)
}

// ValidateWorkerQCArbitrator resolves qc.arbitrator_config through the registry (when it is
// not inlined yet) and validates the duo-review invariants against the owning worker config.
func ValidateWorkerQCArbitrator(worker Config, reg ModuleRegistry) error {
	qc := worker.QC
	if qc == nil || qc.ArbitratorAddr == "" {
		return nil
	}
	if reg != nil && (qc.ArbitratorConfig == nil || qc.ArbitratorConfig.DuoReview == nil) {
		cfg, ok := reg.LookupArbitrator(qc.ArbitratorAddr)
		if !ok {
			return fail("qc arbitrator %q is not declared", qc.ArbitratorAddr)
		}
		snapshot := cfg.Clone()
		qc.ArbitratorConfig = &snapshot
	}
	harnessName, model := EffectiveQCArbitratorHarnessModel(qc, worker.Harness, worker.Model)
	return ValidateQCArbitrator("worker", harnessName, model, qc)
}
