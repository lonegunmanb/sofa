package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/nib/redact"
)

// The variable/JSON/redaction helpers below are domain-agnostic: they only touch cty values, the
// shared scope vocabulary and the canonical redactor. They live in the substrate so the generic MCP
// tools and any product handler scrub and parse values identically (slice 191).

// ParseVarsScope parses the wire spelling of a variable scope.
func ParseVarsScope(raw string) (config.Scope, error) { return parseVarsScope(raw) }

// RedactText scrubs every occurrence of the given secrets from text.
func RedactText(text string, secrets []string) string { return redactText(text, secrets) }

// ParseJSONValue decodes one JSON value into a cty value of its implied type.
func ParseJSONValue(raw json.RawMessage) (cty.Value, error) { return parseJSONValue(raw) }

// CollectStringLeaves flattens every known string leaf so nested sensitive structures are scrubbed.
func CollectStringLeaves(value cty.Value) []string { return collectStringLeaves(value) }

func parseVarsScope(raw string) (config.Scope, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(config.ScopeNamespace):
		return config.ScopeNamespace, nil
	case string(config.ScopeGlobal):
		return config.ScopeGlobal, nil
	case string(config.ScopeRun):
		return config.ScopeRun, nil
	default:
		return "", fmt.Errorf("%w: %q", config.ErrInvalidScope, raw)
	}
}

// collectStringLeaves flattens every known string leaf so nested sensitive structures are scrubbed.
func collectStringLeaves(value cty.Value) []string {
	if value == cty.NilVal || !value.IsKnown() || value.IsNull() {
		return nil
	}
	unmarked, _ := value.UnmarkDeep()
	if unmarked.Type() == cty.String {
		if text := unmarked.AsString(); strings.TrimSpace(text) != "" {
			return []string{text}
		}
		return nil
	}
	if !unmarked.CanIterateElements() {
		return nil
	}
	var leaves []string
	for _, element := range unmarked.AsValueSlice() {
		leaves = append(leaves, collectStringLeaves(element)...)
	}
	return leaves
}

func redactText(text string, secrets []string) string {
	if len(secrets) == 0 {
		return text
	}
	return redact.New(secrets).Scrub(text)
}

func parseJSONValue(raw json.RawMessage) (cty.Value, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return cty.NilVal, errors.New("empty JSON value")
	}
	// ctyjson.Unmarshal with DynamicPseudoType only accepts JSON objects, so infer the concrete
	// type first; scalars (strings, numbers, bools) are the common case for variable values.
	valueType, err := ctyjson.ImpliedType([]byte(trimmed))
	if err != nil {
		return cty.NilVal, err
	}
	return ctyjson.Unmarshal([]byte(trimmed), valueType)
}
