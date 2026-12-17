package spec

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/lonegunmanb/sofa/internal/provider"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

// wireCtyValue keeps an untyped cty value lossless across `ArbitratorConfig` JSON round trips
// (`.sofaplan` archives), instead of collapsing block references to plain strings.
type wireCtyValue struct {
	Type  json.RawMessage `json:"type"`
	Value json.RawMessage `json:"value"`
}

func encodeCtyValue(value cty.Value) (*wireCtyValue, error) {
	if value == cty.NilVal {
		return nil, nil
	}
	encodedType, err := ctyjson.MarshalType(value.Type())
	if err != nil {
		return nil, err
	}
	encodedValue, err := ctyjson.Marshal(value, value.Type())
	if err != nil {
		return nil, err
	}
	return &wireCtyValue{Type: encodedType, Value: encodedValue}, nil
}

func decodeCtyValue(wire *wireCtyValue) (cty.Value, error) {
	if wire == nil {
		return cty.NilVal, nil
	}
	valueType, err := ctyjson.UnmarshalType(wire.Type)
	if err != nil {
		return cty.NilVal, err
	}
	return ctyjson.Unmarshal(wire.Value, valueType)
}

type wireRetryOverride struct {
	LifecycleRetries  *int     `json:"lifecycle_retries,omitempty"`
	ModelCallRetries  *int     `json:"model_call_retries,omitempty"`
	IntervalNanos     *int64   `json:"interval_nanos,omitempty"`
	MaxIntervalNanos  *int64   `json:"max_interval_nanos,omitempty"`
	ErrorMessageRegex []string `json:"error_message_regex,omitempty"`
}

func encodeRetryOverride(retry provider.RetryOverride) wireRetryOverride {
	wire := wireRetryOverride{
		LifecycleRetries:  retry.LifecycleRetries,
		ModelCallRetries:  retry.ModelCallRetries,
		ErrorMessageRegex: retry.ErrorMessageRegex,
	}
	if retry.Interval != nil {
		nanos := int64(*retry.Interval)
		wire.IntervalNanos = &nanos
	}
	if retry.MaxInterval != nil {
		nanos := int64(*retry.MaxInterval)
		wire.MaxIntervalNanos = &nanos
	}
	return wire
}

func decodeRetryOverride(wire wireRetryOverride) provider.RetryOverride {
	override := provider.RetryOverride{
		LifecycleRetries:  wire.LifecycleRetries,
		ModelCallRetries:  wire.ModelCallRetries,
		ErrorMessageRegex: wire.ErrorMessageRegex,
	}
	if wire.IntervalNanos != nil {
		duration := time.Duration(*wire.IntervalNanos)
		override.Interval = &duration
	}
	if wire.MaxIntervalNanos != nil {
		duration := time.Duration(*wire.MaxIntervalNanos)
		override.MaxInterval = &duration
	}
	return override
}

type wireExpertConfig struct {
	Harness          *wireCtyValue     `json:"harness,omitempty"`
	HarnessName      string            `json:"harness_name,omitempty"`
	ModelProvider    *wireCtyValue     `json:"model_provider,omitempty"`
	ModelProviderSet bool              `json:"model_provider_set,omitempty"`
	Model            string            `json:"model"`
	Profile          string            `json:"profile,omitempty"`
	ReasoningEffort  string            `json:"reasoning_effort,omitempty"`
	Permission       string            `json:"permission,omitempty"`
	ToolIDs          []string          `json:"tool_ids,omitempty"`
	ToolCallQuota    map[string]int    `json:"tool_call_quota,omitempty"`
	AllowedTools     []string          `json:"allowed_tools,omitempty"`
	DisallowedTools  []string          `json:"disallowed_tools,omitempty"`
	SkillDirectories []string          `json:"skill_directories,omitempty"`
	Skills           []string          `json:"skills,omitempty"`
	DisabledSkills   []string          `json:"disabled_skills,omitempty"`
	Retry            wireRetryOverride `json:"retry,omitempty"`
}

// MarshalJSON serializes an expert with the cty block references preserved losslessly.
func (e ExpertConfig) MarshalJSON() ([]byte, error) {
	harness, err := encodeCtyValue(e.Harness)
	if err != nil {
		return nil, fmt.Errorf("arbitrator expert harness: %w", err)
	}
	modelProvider, err := encodeCtyValue(e.ModelProvider)
	if err != nil {
		return nil, fmt.Errorf("arbitrator expert model_provider: %w", err)
	}
	return json.Marshal(wireExpertConfig{
		Harness:          harness,
		HarnessName:      e.HarnessName,
		ModelProvider:    modelProvider,
		ModelProviderSet: e.ModelProviderSet,
		Model:            e.Model,
		Profile:          e.Profile,
		ReasoningEffort:  e.ReasoningEffort,
		Permission:       e.Permission,
		ToolIDs:          e.ToolIDs,
		ToolCallQuota:    e.ToolCallQuota,
		AllowedTools:     e.AllowedTools,
		DisallowedTools:  e.DisallowedTools,
		SkillDirectories: e.SkillDirectories,
		Skills:           e.Skills,
		DisabledSkills:   e.DisabledSkills,
		Retry:            encodeRetryOverride(e.Retry),
	})
}

// UnmarshalJSON restores an expert, including the `model_provider_set` inference flag.
func (e *ExpertConfig) UnmarshalJSON(data []byte) error {
	var wire wireExpertConfig
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	harness, err := decodeCtyValue(wire.Harness)
	if err != nil {
		return fmt.Errorf("arbitrator expert harness: %w", err)
	}
	modelProvider, err := decodeCtyValue(wire.ModelProvider)
	if err != nil {
		return fmt.Errorf("arbitrator expert model_provider: %w", err)
	}
	*e = ExpertConfig{
		Harness:          harness,
		HarnessName:      wire.HarnessName,
		ModelProvider:    modelProvider,
		ModelProviderSet: wire.ModelProviderSet,
		Model:            wire.Model,
		Profile:          wire.Profile,
		ReasoningEffort:  wire.ReasoningEffort,
		Permission:       wire.Permission,
		ToolIDs:          wire.ToolIDs,
		ToolCallQuota:    wire.ToolCallQuota,
		AllowedTools:     wire.AllowedTools,
		DisallowedTools:  wire.DisallowedTools,
		SkillDirectories: wire.SkillDirectories,
		Skills:           wire.Skills,
		DisabledSkills:   wire.DisabledSkills,
		Retry:            decodeRetryOverride(wire.Retry),
	}
	return nil
}

type wireDuoReviewConfig struct {
	TriggerAfterRound             int              `json:"trigger_after_round"`
	MaxArbitrations               int              `json:"max_arbitrations,omitempty"`
	FreshQCAfterArbitration       bool             `json:"fresh_qc_after_arbitration"`
	RequireHumanConfirmOnOverride bool             `json:"require_human_confirm_on_override"`
	Expert1                       wireExpertConfig `json:"expert1"`
	Expert2                       wireExpertConfig `json:"expert2"`
}

// MarshalJSON flattens `duo_review` into its four planned fields.
func (d DuoReviewConfig) MarshalJSON() ([]byte, error) {
	expert1, err := expertWire(d.Expert1)
	if err != nil {
		return nil, err
	}
	expert2, err := expertWire(d.Expert2)
	if err != nil {
		return nil, err
	}
	return json.Marshal(wireDuoReviewConfig{
		TriggerAfterRound:             d.TriggerAfterRound,
		MaxArbitrations:               d.MaxArbitrations,
		FreshQCAfterArbitration:       d.FreshQCAfterArbitration,
		RequireHumanConfirmOnOverride: d.RequireHumanConfirmOnOverride,
		Expert1:                       expert1,
		Expert2:                       expert2,
	})
}

// UnmarshalJSON restores the `duo_review` protocol configuration.
func (d *DuoReviewConfig) UnmarshalJSON(data []byte) error {
	var wire wireDuoReviewConfig
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	expert1, err := expertFromWire(wire.Expert1)
	if err != nil {
		return err
	}
	expert2, err := expertFromWire(wire.Expert2)
	if err != nil {
		return err
	}
	*d = DuoReviewConfig{
		TriggerAfterRound:             wire.TriggerAfterRound,
		MaxArbitrations:               normalizeMaxArbitrations(wire.MaxArbitrations),
		FreshQCAfterArbitration:       wire.FreshQCAfterArbitration,
		RequireHumanConfirmOnOverride: wire.RequireHumanConfirmOnOverride,
		Expert1:                       expert1,
		Expert2:                       expert2,
	}
	return nil
}

type wireArbitratorConfig struct {
	Address   string               `json:"address"`
	Type      string               `json:"type"`
	Name      string               `json:"name"`
	DuoReview *wireDuoReviewConfig `json:"duo_review,omitempty"`
}

// MarshalJSON serializes the arbitrator snapshot; the protocol payload stays nested so
// future arbitrator types can add their own wire representation.
func (c ArbitratorConfig) MarshalJSON() ([]byte, error) {
	wire := wireArbitratorConfig{Address: c.Address, Type: c.Type, Name: c.Name}
	if c.DuoReview != nil {
		expert1, err := expertWire(c.DuoReview.Expert1)
		if err != nil {
			return nil, err
		}
		expert2, err := expertWire(c.DuoReview.Expert2)
		if err != nil {
			return nil, err
		}
		wire.DuoReview = &wireDuoReviewConfig{
			TriggerAfterRound:             c.DuoReview.TriggerAfterRound,
			MaxArbitrations:               c.DuoReview.MaxArbitrations,
			FreshQCAfterArbitration:       c.DuoReview.FreshQCAfterArbitration,
			RequireHumanConfirmOnOverride: c.DuoReview.RequireHumanConfirmOnOverride,
			Expert1:                       expert1,
			Expert2:                       expert2,
		}
	}
	return json.Marshal(wire)
}

// UnmarshalJSON restores the arbitrator snapshot produced by MarshalJSON.
func (c *ArbitratorConfig) UnmarshalJSON(data []byte) error {
	var wire wireArbitratorConfig
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	result := ArbitratorConfig{Address: wire.Address, Type: wire.Type, Name: wire.Name}
	if wire.DuoReview != nil {
		expert1, err := expertFromWire(wire.DuoReview.Expert1)
		if err != nil {
			return err
		}
		expert2, err := expertFromWire(wire.DuoReview.Expert2)
		if err != nil {
			return err
		}
		result.DuoReview = &DuoReviewConfig{
			TriggerAfterRound:             wire.DuoReview.TriggerAfterRound,
			MaxArbitrations:               normalizeMaxArbitrations(wire.DuoReview.MaxArbitrations),
			FreshQCAfterArbitration:       wire.DuoReview.FreshQCAfterArbitration,
			RequireHumanConfirmOnOverride: wire.DuoReview.RequireHumanConfirmOnOverride,
			Expert1:                       expert1,
			Expert2:                       expert2,
		}
	}
	*c = result
	return nil
}

// normalizeMaxArbitrations keeps pre-Issue-90 JSON snapshots (which omit the field) on the
// documented default while preserving every valid explicit budget.
func normalizeMaxArbitrations(value int) int {
	if value == 0 {
		return DefaultMaxArbitrations
	}
	return value
}

func expertWire(expert ExpertConfig) (wireExpertConfig, error) {
	harness, err := encodeCtyValue(expert.Harness)
	if err != nil {
		return wireExpertConfig{}, fmt.Errorf("arbitrator expert harness: %w", err)
	}
	modelProvider, err := encodeCtyValue(expert.ModelProvider)
	if err != nil {
		return wireExpertConfig{}, fmt.Errorf("arbitrator expert model_provider: %w", err)
	}
	return wireExpertConfig{
		Harness:          harness,
		HarnessName:      expert.HarnessName,
		ModelProvider:    modelProvider,
		ModelProviderSet: expert.ModelProviderSet,
		Model:            expert.Model,
		Profile:          expert.Profile,
		ReasoningEffort:  expert.ReasoningEffort,
		Permission:       expert.Permission,
		ToolIDs:          expert.ToolIDs,
		ToolCallQuota:    expert.ToolCallQuota,
		AllowedTools:     expert.AllowedTools,
		DisallowedTools:  expert.DisallowedTools,
		SkillDirectories: expert.SkillDirectories,
		Skills:           expert.Skills,
		DisabledSkills:   expert.DisabledSkills,
		Retry:            encodeRetryOverride(expert.Retry),
	}, nil
}

func expertFromWire(wire wireExpertConfig) (ExpertConfig, error) {
	harness, err := decodeCtyValue(wire.Harness)
	if err != nil {
		return ExpertConfig{}, fmt.Errorf("arbitrator expert harness: %w", err)
	}
	modelProvider, err := decodeCtyValue(wire.ModelProvider)
	if err != nil {
		return ExpertConfig{}, fmt.Errorf("arbitrator expert model_provider: %w", err)
	}
	return ExpertConfig{
		Harness:          harness,
		HarnessName:      wire.HarnessName,
		ModelProvider:    modelProvider,
		ModelProviderSet: wire.ModelProviderSet,
		Model:            wire.Model,
		Profile:          wire.Profile,
		ReasoningEffort:  wire.ReasoningEffort,
		Permission:       wire.Permission,
		ToolIDs:          wire.ToolIDs,
		ToolCallQuota:    wire.ToolCallQuota,
		AllowedTools:     wire.AllowedTools,
		DisallowedTools:  wire.DisallowedTools,
		SkillDirectories: wire.SkillDirectories,
		Skills:           wire.Skills,
		DisabledSkills:   wire.DisabledSkills,
		Retry:            decodeRetryOverride(wire.Retry),
	}, nil
}
