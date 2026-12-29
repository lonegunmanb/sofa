package runtime

import (
	"encoding/json"

	"github.com/lonegunmanb/sofa/nib/model"
)

// PostconditionDTO is the pure Go form of one tool postcondition assertion.
type PostconditionDTO struct {
	Expression   string `json:"expression"`
	ErrorMessage string `json:"error_message"`
}

// ToolSpecDTO is the pure Go, HCL/cty-free tool specification consumed by the
// nib tool runtime. cty types remain as opaque JSON and are interpreted by an
// injected PayloadValidator (internal/tool).
type ToolSpecDTO struct {
	ID             string             `json:"id"`
	Kind           string             `json:"kind"`
	Description    string             `json:"description,omitempty"`
	Source         string             `json:"source,omitempty"`
	Dependencies   []string           `json:"dependencies,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Program        []string           `json:"program,omitempty"`      //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	WorkingDir     string             `json:"working_dir,omitempty"`
	InputSchema    json.RawMessage    `json:"input_schema,omitempty"`
	InputType      json.RawMessage    `json:"input_type,omitempty"`
	OutputType     json.RawMessage    `json:"output_type,omitempty"`
	QuotePaths     [][]string         `json:"quote_paths,omitempty"`    //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Postconditions []PostconditionDTO `json:"postconditions,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
}

// QuoteContext carries the executor paths needed to verify quoted code excerpts.
type QuoteContext struct {
	WorkspaceDir string
	ImportsDir   string
	BundleDir    string
	SkillDirs    []string
	HostMode     bool
}

// PayloadValidator is implemented by internal/tool to keep cty schema decoding,
// constraint validation, quote-path checks and postcondition evaluation out of
// the standalone nib substrate.
type PayloadValidator interface {
	// InputSchema derives the JSON schema exposed to the LLM from InputType.
	InputSchema(spec ToolSpecDTO) (json.RawMessage, error)
	// PresetFields decodes the preset tool_use input into a JSON object map.
	PresetFields(spec ToolSpecDTO, presetInputJSON json.RawMessage) (map[string]any, error)
	// PrepareInput merges preset fields into LLM arguments and validates the typed input.
	PrepareInput(spec ToolSpecDTO, presetInputJSON, argumentsJSON json.RawMessage) (json.RawMessage, []model.Issue, error)
	// ValidateOutput validates and canonicalizes the typed tool output.
	ValidateOutput(spec ToolSpecDTO, rawOutput json.RawMessage) (json.RawMessage, error)
	// VerifyOutput evaluates quote-path and postcondition checks.
	VerifyOutput(spec ToolSpecDTO, quoteCtx QuoteContext, canonicalInput, canonicalOutput json.RawMessage) []model.Issue
}

// defaultJSONValidator is the cty-free fallback. It performs structural JSON
// validation only; production workers inject the cty implementation.
type defaultJSONValidator struct{}

func (defaultJSONValidator) InputSchema(spec ToolSpecDTO) (json.RawMessage, error) {
	if len(spec.InputSchema) > 0 {
		return spec.InputSchema, nil
	}
	return json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`), nil
}

func (defaultJSONValidator) PresetFields(_ ToolSpecDTO, presetInputJSON json.RawMessage) (map[string]any, error) {
	return parseStrictJSONObject(presetInputJSON)
}

func (defaultJSONValidator) PrepareInput(_ ToolSpecDTO, presetInputJSON, argumentsJSON json.RawMessage) (json.RawMessage, []model.Issue, error) {
	args, err := parseStrictJSONObject(argumentsJSON)
	if err != nil {
		//nolint:nilerr // invalid input is surfaced as a structured Issue, not a fatal error
		return nil, []model.Issue{{Code: "invalid_input", Message: err.Error()}}, nil
	}
	preset, err := parseStrictJSONObject(presetInputJSON)
	if err != nil {
		return nil, nil, err
	}
	for k, v := range preset {
		args[k] = v
	}
	merged, err := json.Marshal(args)
	if err != nil {
		return nil, nil, err
	}
	return merged, nil, nil
}

func (defaultJSONValidator) ValidateOutput(_ ToolSpecDTO, rawOutput json.RawMessage) (json.RawMessage, error) {
	return rawOutput, nil
}

func (defaultJSONValidator) VerifyOutput(_ ToolSpecDTO, _ QuoteContext, _, _ json.RawMessage) []model.Issue {
	return nil
}
