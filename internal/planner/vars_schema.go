package planner

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2/ext/typeexpr"
	"github.com/lonegunmanb/golden"
	"github.com/lonegunmanb/sofa/internal/config"
	specpkg "github.com/lonegunmanb/sofa/internal/spec"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

// VariableUIKind classifies a validated HCL variable type into one of the four Web UI form controls.
type VariableUIKind string

const (
	VariableKindString  VariableUIKind = "string"
	VariableKindNumber  VariableUIKind = "number"
	VariableKindBool    VariableUIKind = "bool"
	VariableKindComplex VariableUIKind = "complex" // list / set / map / tuple / object
)

// VariableSchema describes one root-module HCL `variable "<name>"` declaration.
type VariableSchema struct {
	Name         string          `json:"name"`
	Kind         VariableUIKind  `json:"kind"`
	TypeExpr     string          `json:"type_expr"` // e.g. "string", "number", "list(string)"
	Description  string          `json:"description,omitempty"`
	Sensitive    bool            `json:"sensitive"`
	Nullable     bool            `json:"nullable"` // HCL default is true when omitted
	HasDefault   bool            `json:"has_default"`
	DefaultValue json.RawMessage `json:"default_value,omitempty"` // ALWAYS nil when Sensitive == true or HasDefault == false
}

var allowedRootVariableAttrs = map[string]struct{}{
	"type":        {},
	"default":     {},
	"description": {},
	"sensitive":   {},
	"nullable":    {},
}

// ScanVariableSchemas inspects every top-level `variable "<name>"` block declared by the
// `*.sofa.hcl` files in configDir and returns a declaration-ordered schema list for the
// Web UI `Input Variables` panel. Sensitive defaults are always redacted: DefaultValue
// stays nil so no plaintext, length, or prefix/suffix hint can reach the client.
func ScanVariableSchemas(ctx context.Context, configDir string) ([]VariableSchema, error) {
	loaded, diags, err := config.LoadDirectoryContext(ctx, configDir)
	if err != nil {
		return nil, err
	}
	if diags.HasErrors() {
		return nil, diags
	}

	schemas := make([]VariableSchema, 0)
	seen := make(map[string]struct{})
	for _, block := range loaded.Blocks {
		if block == nil || block.Type != "variable" || len(block.Labels) != 2 {
			continue
		}
		name := block.Labels[1]
		if _, exists := seen[name]; exists {
			return nil, fmt.Errorf("duplicate variable %q", name)
		}
		seen[name] = struct{}{}

		schema, scanErr := scanVariableSchema(block)
		if scanErr != nil {
			return nil, scanErr
		}
		schemas = append(schemas, schema)
	}
	return schemas, nil
}

func scanVariableSchema(block *golden.HclBlock) (VariableSchema, error) {
	name := block.Labels[1]
	attributes := block.Attributes()
	if unsupported := unsupportedVariableAttrs(attributes); len(unsupported) > 0 {
		return VariableSchema{}, fmt.Errorf("variable %q has unsupported argument %q", name, unsupported[0])
	}

	typeAttribute, exists := attributes["type"]
	if !exists {
		return VariableSchema{}, fmt.Errorf("variable %q MUST declare a concrete type", name)
	}
	varType, defaults, typeDiags := typeexpr.TypeConstraintWithDefaults(typeAttribute.Expr)
	if typeDiags.HasErrors() {
		return VariableSchema{}, fmt.Errorf("variable %q has an invalid type: %s", name, typeDiags.Error())
	}
	if err := specpkg.ValidateType(varType); err != nil {
		return VariableSchema{}, fmt.Errorf("variable %q: %w", name, err)
	}

	description, err := variableStringAttr(name, "description", attributes)
	if err != nil {
		return VariableSchema{}, err
	}
	sensitive, err := variableBoolAttr(name, "sensitive", false, attributes)
	if err != nil {
		return VariableSchema{}, err
	}
	nullable, err := variableBoolAttr(name, "nullable", true, attributes)
	if err != nil {
		return VariableSchema{}, err
	}

	typeExpr := variableTypeExpr(typeAttribute, varType, sensitive)

	schema := VariableSchema{
		Name:        name,
		Kind:        classifyVariableKind(varType),
		TypeExpr:    typeExpr,
		Description: description,
		Sensitive:   sensitive,
		Nullable:    nullable,
	}

	defaultAttribute, hasDefault := attributes["default"]
	if !hasDefault {
		return schema, nil
	}
	schema.HasDefault = true

	value, valueDiags := defaultAttribute.Expr.Value(nil)
	if valueDiags.HasErrors() {
		// HCL diagnostics embed expression-derived detail, so they must never be
		// forwarded for a sensitive variable or they would leak the default.
		if sensitive {
			return VariableSchema{}, fmt.Errorf("variable %q default is invalid", name)
		}
		return VariableSchema{}, fmt.Errorf("variable %q default is invalid: %s", name, valueDiags.Error())
	}
	unmarked, _ := value.UnmarkDeep()
	if unmarked.IsNull() && !nullable {
		return VariableSchema{}, fmt.Errorf("variable %q default cannot be null when nullable = false", name)
	}
	if !unmarked.IsNull() && defaults != nil {
		unmarked = defaults.Apply(unmarked)
	}
	converted, convertErr := convert.Convert(unmarked, varType)
	if convertErr != nil {
		return VariableSchema{}, fmt.Errorf("variable %q default is incompatible with %s", name, typeExpr)
	}

	// Zero-clue redaction: sensitive values never reach DefaultValue, not even a length hint.
	if !schema.Sensitive && !converted.IsNull() {
		encoded, marshalErr := ctyjson.Marshal(converted, converted.Type())
		if marshalErr != nil {
			return VariableSchema{}, fmt.Errorf("encode variable %q default: %w", name, marshalErr)
		}
		schema.DefaultValue = encoded
	}
	return schema, nil
}

// variableTypeExpr renders the authored type text for the UI. Sensitive
// variables only expose the validated type shape, because authored text can
// embed `optional(<type>, <literal>)` defaults that would leak the value.
func variableTypeExpr(typeAttribute *golden.HclAttribute, varType cty.Type, sensitive bool) string {
	if sensitive {
		return typeexpr.TypeString(varType)
	}
	typeExpr := strings.TrimSpace(savedExpressionSource(typeAttribute))
	if typeExpr == "" {
		return varType.FriendlyName()
	}
	return typeExpr
}

func classifyVariableKind(varType cty.Type) VariableUIKind {
	switch {
	case varType.Equals(cty.String):
		return VariableKindString
	case varType.Equals(cty.Number):
		return VariableKindNumber
	case varType.Equals(cty.Bool):
		return VariableKindBool
	default:
		return VariableKindComplex
	}
}

func variableStringAttr(name, attrName string, attributes map[string]*golden.HclAttribute) (string, error) {
	attribute, exists := attributes[attrName]
	if !exists {
		return "", nil
	}
	value, diags := attribute.Expr.Value(nil)
	if diags.HasErrors() {
		return "", fmt.Errorf("variable %q %s: %s", name, attrName, diags.Error())
	}
	unmarked, _ := value.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().Equals(cty.String) {
		return "", fmt.Errorf("variable %q %s MUST be a known string", name, attrName)
	}
	return unmarked.AsString(), nil
}

func variableBoolAttr(
	name, attrName string,
	defaultValue bool,
	attributes map[string]*golden.HclAttribute,
) (bool, error) {
	attribute, exists := attributes[attrName]
	if !exists {
		return defaultValue, nil
	}
	value, diags := attribute.Expr.Value(nil)
	if diags.HasErrors() {
		return false, fmt.Errorf("variable %q %s: %s", name, attrName, diags.Error())
	}
	unmarked, _ := value.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().Equals(cty.Bool) {
		return false, fmt.Errorf("variable %q %s MUST be a known boolean", name, attrName)
	}
	return unmarked.True(), nil
}

// unsupportedVariableAttrs returns the unsupported attribute names sorted
// lexicographically so rejection diagnostics stay deterministic across scans.
func unsupportedVariableAttrs(attributes map[string]*golden.HclAttribute) []string {
	var unsupported []string
	for attrName := range attributes {
		if _, allowed := allowedRootVariableAttrs[attrName]; !allowed {
			unsupported = append(unsupported, attrName)
		}
	}
	sort.Strings(unsupported)
	return unsupported
}
