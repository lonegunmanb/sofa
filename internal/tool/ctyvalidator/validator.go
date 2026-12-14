// Package ctyvalidator implements the cty/HCL payload validation injected into
// nib/tool/runtime. Keeping it under sofa/internal/ preserves the standalone
// nib substrate's zero-HCL boundary.
package ctyvalidator

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lonegunmanb/sofa/internal/config"
	corespec "github.com/lonegunmanb/sofa/internal/spec"
	toolspec "github.com/lonegunmanb/sofa/internal/tool/spec"
	"github.com/lonegunmanb/sofa/nib/model"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

// Validator implements toolruntime.PayloadValidator using cty and HCL.
type Validator struct{}

// New returns a stateless cty-backed payload validator.
func New() *Validator { return &Validator{} }

var _ toolruntime.PayloadValidator = (*Validator)(nil)

// InputSchema derives the JSON schema exposed to the LLM from InputType.
func (v *Validator) InputSchema(spec toolruntime.ToolSpecDTO) (json.RawMessage, error) {
	if len(bytes.TrimSpace(spec.InputSchema)) > 0 {
		return spec.InputSchema, nil
	}
	if len(bytes.TrimSpace(spec.InputType)) == 0 {
		return json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`), nil
	}
	inputType, err := ctyjson.UnmarshalType(spec.InputType)
	if err != nil {
		return nil, fmt.Errorf("unmarshal input_type: %w", err)
	}
	schema, err := toolspec.JSONSchema(inputType)
	if err != nil {
		return nil, err
	}
	return json.Marshal(schema)
}

// PresetFields decodes the preset tool_use input into a JSON object map.
func (v *Validator) PresetFields(_ toolruntime.ToolSpecDTO, presetInputJSON json.RawMessage) (map[string]any, error) {
	return parseStrictJSONObject(presetInputJSON)
}

// PrepareInput merges preset fields into LLM arguments and validates the typed input.
func (v *Validator) PrepareInput(spec toolruntime.ToolSpecDTO, presetInputJSON, argumentsJSON json.RawMessage) (json.RawMessage, []model.Issue, error) {
	inputType, err := ctyjson.UnmarshalType(spec.InputType)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid tool input_type: %w", err)
	}
	llmArgs, err := parseStrictJSONObject(argumentsJSON)
	if err != nil {
		//nolint:nilerr // invalid input is surfaced as a structured Issue, not a fatal error
		return nil, []model.Issue{{Code: "invalid_input", Message: err.Error()}}, nil
	}
	presetMap, err := parseStrictJSONObject(presetInputJSON)
	if err != nil {
		return nil, nil, err
	}
	for k, val := range presetMap {
		llmArgs[k] = val
	}
	mergedJSON, err := json.Marshal(llmArgs)
	if err != nil {
		return nil, nil, err
	}
	rawInput, err := ctyjson.Unmarshal(mergedJSON, inputType)
	if err != nil {
		return nil, []model.Issue{{Code: "invalid_input", Message: fmt.Sprintf("input does not match schema: %v", err)}}, nil
	}
	validatedInput, err := toolspec.NewConstraint(inputType).Apply(rawInput)
	if err != nil {
		return nil, []model.Issue{{Code: "invalid_input", Message: fmt.Sprintf("input constraint validation failed: %v", err)}}, nil
	}
	canonical, err := ctyjson.Marshal(validatedInput, inputType)
	if err != nil {
		return nil, nil, err
	}
	return canonical, nil, nil
}

// ValidateOutput validates and canonicalizes the typed tool output.
func (v *Validator) ValidateOutput(spec toolruntime.ToolSpecDTO, rawOutput json.RawMessage) (json.RawMessage, error) {
	outputType, err := ctyjson.UnmarshalType(spec.OutputType)
	if err != nil {
		return nil, fmt.Errorf("invalid tool output_type: %w", err)
	}
	rawOut, err := ctyjson.Unmarshal(rawOutput, outputType)
	if err != nil {
		return nil, fmt.Errorf("output type mismatch: %w", err)
	}
	validated, err := toolspec.NewConstraint(outputType).Apply(rawOut)
	if err != nil {
		return nil, fmt.Errorf("output constraint failed: %w", err)
	}
	return ctyjson.Marshal(validated, outputType)
}

// VerifyOutput evaluates quote-path and postcondition checks.
func (v *Validator) VerifyOutput(spec toolruntime.ToolSpecDTO, qc toolruntime.QuoteContext, canonicalInput, canonicalOutput json.RawMessage) []model.Issue {
	inputVal, inputErr := decodeTyped(spec.InputType, canonicalInput)
	outputVal, outputErr := decodeTyped(spec.OutputType, canonicalOutput)
	if inputErr != nil || outputErr != nil {
		return []model.Issue{{Code: "postcondition_failed", Message: "typed payload unavailable"}}
	}
	if spec.Kind == "go" && len(spec.QuotePaths) > 0 {
		if issues := verifyQuotePaths(qc, outputVal, spec.QuotePaths); len(issues) > 0 {
			return issues
		}
	}
	if len(spec.Postconditions) == 0 {
		return nil
	}
	vars := map[string]cty.Value{"input": inputVal, "output": outputVal}
	funcs := config.Functions(qc.WorkspaceDir)
	for _, cond := range spec.Postconditions {
		known, err := corespec.Condition{Expression: cond.Expression, ErrorMessage: cond.ErrorMessage}.Evaluate(vars, funcs)
		if known && err == nil {
			continue
		}
		msg := strings.TrimSpace(cond.ErrorMessage)
		if msg == "" && err != nil {
			msg = err.Error()
		}
		return []model.Issue{{Code: "postcondition_failed", Message: msg}}
	}
	return nil
}

func decodeTyped(typeJSON, raw json.RawMessage) (cty.Value, error) {
	ty, err := ctyjson.UnmarshalType(typeJSON)
	if err != nil {
		return cty.NilVal, err
	}
	return ctyjson.Unmarshal(raw, ty)
}

func parseStrictJSONObject(raw []byte) (map[string]any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, fmt.Errorf("invalid JSON object: %w", err)
	}
	if obj == nil {
		obj = map[string]any{}
	}
	return obj, nil
}
