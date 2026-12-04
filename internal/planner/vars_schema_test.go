package planner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
)

func writeVariableFixture(t *testing.T, directory, name, source string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(directory, name), []byte(source), 0o600); err != nil {
		t.Fatalf("write fixture %s: %v", name, err)
	}
}

func scanFanout(t *testing.T, schemas []VariableSchema) map[string]VariableSchema {
	t.Helper()
	byName := make(map[string]VariableSchema, len(schemas))
	for _, schema := range schemas {
		byName[schema.Name] = schema
	}
	return byName
}

func TestScanVariableSchemasAllTypesDefaultsAndOrder(t *testing.T) {
	// Filename order (a < b), variable-name lexical order, and within-file
	// declaration order all differ, so only true source order can pass.
	directory := t.TempDir()
	writeVariableFixture(t, directory, "a-vars.sofa.hcl", `
variable "settings" {
  type    = object({ count = optional(number, 2), tag = string })
  default = { tag = "v1" }
}

variable "enabled" {
  type    = bool
  default = true
}

variable "project_name" {
  type        = string
  description = "Human readable project name."
  default     = "sofa"
}
`)
	writeVariableFixture(t, directory, "b-vars.sofa.hcl", `
variable "tags" {
  type    = list(string)
  default = ["alpha", "beta"]
}

variable "replicas" {
  type    = number
  default = 3
}
`)

	schemas, err := ScanVariableSchemas(context.Background(), directory)
	if err != nil {
		t.Fatalf("ScanVariableSchemas: %v", err)
	}

	wantOrder := []string{"settings", "enabled", "project_name", "tags", "replicas"}
	if len(schemas) != len(wantOrder) {
		t.Fatalf("got %d schemas, want %d", len(schemas), len(wantOrder))
	}
	gotOrder := make([]string, 0, len(schemas))
	for _, schema := range schemas {
		gotOrder = append(gotOrder, schema.Name)
	}
	for index, want := range wantOrder {
		if schemas[index].Name != want {
			t.Fatalf("order = %v, want %v (filename order a<b and lexical order must not win)", gotOrder, wantOrder)
		}
	}

	wantKinds := map[string]VariableUIKind{
		"project_name": VariableKindString,
		"replicas":     VariableKindNumber,
		"enabled":      VariableKindBool,
		"tags":         VariableKindComplex,
		"settings":     VariableKindComplex,
	}
	byName := scanFanout(t, schemas)
	for name, want := range wantKinds {
		if got := byName[name].Kind; got != want {
			t.Errorf("variable %q kind = %q, want %q", name, got, want)
		}
	}

	if got := byName["project_name"].TypeExpr; got != "string" {
		t.Errorf("project_name type_expr = %q, want %q", got, "string")
	}
	if got := byName["tags"].TypeExpr; got != "list(string)" {
		t.Errorf("tags type_expr = %q, want %q", got, "list(string)")
	}
	objectTypeExpr := byName["settings"].TypeExpr
	if !strings.HasPrefix(objectTypeExpr, "object(") || !strings.Contains(objectTypeExpr, "optional(number, 2)") {
		t.Errorf("settings type_expr = %q, want authored object expression preserved", objectTypeExpr)
	}
	if got := byName["project_name"].Description; got != "Human readable project name." {
		t.Errorf("project_name description = %q", got)
	}
	if !byName["project_name"].Nullable {
		t.Error("nullable must default to true when the attribute is omitted")
	}

	defaults := map[string]string{
		"project_name": `"sofa"`,
		"replicas":     `3`,
		"enabled":      `true`,
		"tags":         `["alpha","beta"]`,
		"settings":     `{"count":2,"tag":"v1"}`,
	}
	for name, want := range defaults {
		schema := byName[name]
		if !schema.HasDefault {
			t.Errorf("variable %q has_default = false, want true", name)
			continue
		}
		if got := string(schema.DefaultValue); got != want {
			t.Errorf("variable %q default_value = %s, want %s", name, got, want)
		}
	}
}

func TestScanVariableSchemasWireContract(t *testing.T) {
	directory := t.TempDir()
	writeVariableFixture(t, directory, "variables.sofa.hcl", `
variable "described" {
  type        = string
  description = "Shown in the UI."
  default     = "visible"
}

variable "sensitive_with_default" {
  type      = string
  sensitive = true
  default   = "sk-super-secret-12345"
}

variable "sensitive_null_default" {
  type      = string
  sensitive = true
  default   = null
}

variable "nullable_null_default" {
  type    = string
  default = null
}

variable "required" {
  type = string
}
`)

	schemas, err := ScanVariableSchemas(context.Background(), directory)
	if err != nil {
		t.Fatalf("ScanVariableSchemas: %v", err)
	}

	encoded, err := json.Marshal(schemas)
	if err != nil {
		t.Fatalf("marshal schemas: %v", err)
	}
	var wire []map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatalf("decode wire JSON: %v", err)
	}
	if len(wire) != len(schemas) {
		t.Fatalf("wire entries = %d, want %d", len(wire), len(schemas))
	}

	baseKeys := map[string]struct{}{
		"name": {}, "kind": {}, "type_expr": {},
		"sensitive": {}, "nullable": {}, "has_default": {},
	}
	byName := make(map[string]map[string]json.RawMessage, len(wire))
	for _, entry := range wire {
		var name string
		if err := json.Unmarshal(entry["name"], &name); err != nil {
			t.Fatalf("decode name: %v", err)
		}
		byName[name] = entry

		// Exact key set: anything beyond the documented optional keys is a contract break.
		for key := range entry {
			switch key {
			case "description", "default_value":
				continue
			}
			if _, ok := baseKeys[key]; !ok {
				t.Errorf("variable %q wire object has unexpected key %q: %v", name, key, entry)
			}
		}
		for key := range baseKeys {
			if _, ok := entry[key]; !ok {
				t.Errorf("variable %q wire object missing required key %q: %v", name, key, entry)
			}
		}

		// Typed decoding: a value of the wrong JSON type must fail the test.
		var kind string
		if err := json.Unmarshal(entry["kind"], &kind); err != nil {
			t.Errorf("variable %q kind is not a JSON string: %v", name, err)
		}
		var typeExpr string
		if err := json.Unmarshal(entry["type_expr"], &typeExpr); err != nil {
			t.Errorf("variable %q type_expr is not a JSON string: %v", name, err)
		}
		for _, boolKey := range []string{"sensitive", "nullable", "has_default"} {
			var flag bool
			if err := json.Unmarshal(entry[boolKey], &flag); err != nil {
				t.Errorf("variable %q %s is not a JSON boolean: %v", name, boolKey, err)
			}
		}
	}

	for _, name := range []string{"described", "sensitive_with_default", "sensitive_null_default", "nullable_null_default", "required"} {
		if _, ok := byName[name]; !ok {
			t.Fatalf("missing variable %q in wire payload", name)
		}
	}

	if _, ok := byName["described"]["description"]; !ok {
		t.Error(`described wire object must include "description"`)
	}
	for _, name := range []string{"required"} {
		if _, ok := byName[name]["description"]; ok {
			t.Errorf("variable %q must omit empty description", name)
		}
	}

	// default_value must be present exactly once: for the non-sensitive literal.
	mustHaveDefault := map[string]bool{
		"described":              true,
		"sensitive_with_default": false,
		"sensitive_null_default": false,
		"nullable_null_default":  false,
		"required":               false,
	}
	for name, want := range mustHaveDefault {
		_, ok := byName[name]["default_value"]
		if ok != want {
			t.Errorf("variable %q default_value present = %v, want %v (omission must be enforced by the JSON tag)", name, ok, want)
		}
	}

	var describedDefault string
	if err := json.Unmarshal(byName["described"]["default_value"], &describedDefault); err != nil {
		t.Fatalf("decode described default_value: %v", err)
	}
	if describedDefault != "visible" {
		t.Errorf("described default_value = %q, want visible", describedDefault)
	}

	var nullableNullHasDefault bool
	if err := json.Unmarshal(byName["nullable_null_default"]["has_default"], &nullableNullHasDefault); err != nil {
		t.Fatalf("decode has_default: %v", err)
	}
	if !nullableNullHasDefault {
		t.Error("nullable_null_default has_default = false, want true")
	}
}

func TestScanVariableSchemasNoVariableBlocksReturnsEmptySlice(t *testing.T) {
	directory := t.TempDir()
	writeVariableFixture(t, directory, "locals.sofa.hcl", `
locals {
  name = "sofa"
}
`)

	schemas, err := ScanVariableSchemas(context.Background(), directory)
	if err != nil {
		t.Fatalf("ScanVariableSchemas: %v", err)
	}
	if schemas == nil {
		t.Fatal("schemas = nil, want non-nil empty slice")
	}
	if len(schemas) != 0 {
		t.Fatalf("got %d schemas, want 0", len(schemas))
	}
}

func TestScanVariableSchemasNeverLeaksSensitiveDefault(t *testing.T) {
	const secret = "sk-super-secret-12345"
	directory := t.TempDir()
	writeVariableFixture(t, directory, "variables.sofa.hcl", `
variable "api_key" {
  type      = string
  sensitive = true
  default   = "`+secret+`"
}

variable "region" {
  type    = string
  default = "us-east-1"
}
`)

	schemas, err := ScanVariableSchemas(context.Background(), directory)
	if err != nil {
		t.Fatalf("ScanVariableSchemas: %v", err)
	}
	byName := scanFanout(t, schemas)

	apiKey := byName["api_key"]
	if !apiKey.Sensitive {
		t.Error("api_key sensitive = false, want true")
	}
	if !apiKey.HasDefault {
		t.Error("api_key has_default = false, want true")
	}
	if apiKey.DefaultValue != nil {
		t.Fatalf("api_key default_value = %s, want nil for sensitive variables", string(apiKey.DefaultValue))
	}

	region := byName["region"]
	if region.Sensitive {
		t.Error("region sensitive = true, want false")
	}
	if string(region.DefaultValue) != `"us-east-1"` {
		t.Errorf("region default_value = %s, want %q (redaction must be conditional)", string(region.DefaultValue), `"us-east-1"`)
	}

	encoded, err := json.Marshal(schemas)
	if err != nil {
		t.Fatalf("marshal schemas: %v", err)
	}
	payload := string(encoded)
	for _, forbidden := range []string{secret, "sk-super", "super-secret", "12345", "sk-"} {
		if strings.Contains(payload, forbidden) {
			t.Errorf("marshalled schemas leak sensitive default fragment %q: %s", forbidden, payload)
		}
	}
}

func TestScanVariableSchemasRealSelfHostExample(t *testing.T) {
	schemas, err := ScanVariableSchemas(context.Background(), "../../examples/copilot-agy-self-host")
	if err != nil {
		t.Fatalf("ScanVariableSchemas on real example: %v", err)
	}

	const wantTotal = 22
	if len(schemas) != wantTotal {
		names := make([]string, 0, len(schemas))
		for _, schema := range schemas {
			names = append(names, schema.Name)
		}
		t.Fatalf("got %d variables, want %d: %v", len(schemas), wantTotal, names)
	}
	if schemas[0].Name != "repo_url" {
		t.Errorf("first variable = %q, want repo_url (declaration order)", schemas[0].Name)
	}

	byName := scanFanout(t, schemas)
	repoURL, ok := byName["repo_url"]
	if !ok {
		t.Fatal("repo_url missing")
	}
	if repoURL.Kind != VariableKindString {
		t.Errorf("repo_url kind = %q, want string", repoURL.Kind)
	}
	if repoURL.HasDefault {
		t.Error("repo_url has_default = true, want false")
	}
	if repoURL.DefaultValue != nil {
		t.Errorf("repo_url default_value = %s, want nil", string(repoURL.DefaultValue))
	}

	gitTokenRef, ok := byName["git_token_ref"]
	if !ok {
		t.Fatal("git_token_ref missing")
	}
	if gitTokenRef.Kind != VariableKindString {
		t.Errorf("git_token_ref kind = %q, want string", gitTokenRef.Kind)
	}

	workAPIKey, ok := byName["work_api_key"]
	if !ok {
		t.Fatal("work_api_key missing")
	}
	if !workAPIKey.Sensitive {
		t.Error("work_api_key sensitive = false, want true")
	}
	if !workAPIKey.HasDefault {
		t.Error("work_api_key has_default = false, want true")
	}
	if workAPIKey.DefaultValue != nil {
		t.Errorf("work_api_key default_value = %s, want nil", string(workAPIKey.DefaultValue))
	}

	enablePR, ok := byName["enable_pr_delivery"]
	if !ok {
		t.Fatal("enable_pr_delivery missing")
	}
	if enablePR.Kind != VariableKindBool {
		t.Errorf("enable_pr_delivery kind = %q, want bool", enablePR.Kind)
	}
	if string(enablePR.DefaultValue) != "false" {
		t.Errorf("enable_pr_delivery default_value = %s, want false", string(enablePR.DefaultValue))
	}

	writablePaths, ok := byName["writable_paths"]
	if !ok {
		t.Fatal("writable_paths missing")
	}
	if writablePaths.Kind != VariableKindComplex {
		t.Errorf("writable_paths kind = %q, want complex", writablePaths.Kind)
	}
	if !strings.Contains(string(writablePaths.DefaultValue), `"internal/**"`) {
		t.Errorf("writable_paths default_value = %s, want list containing internal/**", string(writablePaths.DefaultValue))
	}

	planApproval, ok := byName["plan_human_approval"]
	if !ok {
		t.Fatal("plan_human_approval missing")
	}
	if planApproval.Kind != VariableKindBool {
		t.Errorf("plan_human_approval kind = %q, want bool", planApproval.Kind)
	}

	t.Run("number kind", func(t *testing.T) {
		directory := t.TempDir()
		writeVariableFixture(t, directory, "variables.sofa.hcl", `
variable "parallelism" {
  type    = number
  default = 2
}
`)
		numberSchemas, err := ScanVariableSchemas(context.Background(), directory)
		if err != nil {
			t.Fatalf("ScanVariableSchemas: %v", err)
		}
		if len(numberSchemas) != 1 {
			t.Fatalf("got %d schemas, want 1", len(numberSchemas))
		}
		if numberSchemas[0].Kind != VariableKindNumber {
			t.Errorf("parallelism kind = %q, want number", numberSchemas[0].Kind)
		}
		if string(numberSchemas[0].DefaultValue) != "2" {
			t.Errorf("parallelism default_value = %s, want 2", string(numberSchemas[0].DefaultValue))
		}
	})
}

func TestScanVariableSchemasRejectsInvalidTypeOrDuplicate(t *testing.T) {
	t.Run("missing type", func(t *testing.T) {
		directory := t.TempDir()
		writeVariableFixture(t, directory, "variables.sofa.hcl", `
variable "no_type" {
  default = "value"
}
`)
		_, err := ScanVariableSchemas(context.Background(), directory)
		if err == nil {
			t.Fatal("expected error for missing type, got nil")
		}
		if want := `variable "no_type" MUST declare a concrete type`; err.Error() != want {
			t.Errorf("error = %q, want %q", err.Error(), want)
		}
	})

	t.Run("dynamic type", func(t *testing.T) {
		directory := t.TempDir()
		writeVariableFixture(t, directory, "variables.sofa.hcl", `
variable "bad" {
  type = any
}
`)
		_, err := ScanVariableSchemas(context.Background(), directory)
		if err == nil {
			t.Fatal("expected error for dynamic type, got nil")
		}
		if !strings.Contains(err.Error(), `variable "bad"`) || !strings.Contains(err.Error(), "dynamic") {
			t.Errorf("error = %q, want variable-scoped dynamic type rejection", err.Error())
		}
	})

	t.Run("duplicate variable", func(t *testing.T) {
		directory := t.TempDir()
		writeVariableFixture(t, directory, "variables.sofa.hcl", `
variable "dup" {
  type = string
}

variable "dup" {
  type = number
}
`)
		_, err := ScanVariableSchemas(context.Background(), directory)
		if err == nil {
			t.Fatal("expected error for duplicate variable, got nil")
		}
		if want := `duplicate variable "dup"`; err.Error() != want {
			t.Errorf("error = %q, want %q", err.Error(), want)
		}
	})

	t.Run("unknown attribute", func(t *testing.T) {
		directory := t.TempDir()
		writeVariableFixture(t, directory, "variables.sofa.hcl", `
variable "weird" {
  type = string
  foo  = "bar"
}
`)
		_, err := ScanVariableSchemas(context.Background(), directory)
		if err == nil {
			t.Fatal("expected error for unknown attribute, got nil")
		}
		if !strings.Contains(err.Error(), `variable "weird"`) || !strings.Contains(err.Error(), `"foo"`) {
			t.Errorf("error = %q, want variable name and offending attribute", err.Error())
		}
	})
}

func TestScanVariableSchemasErrorPaths(t *testing.T) {
	t.Run("missing directory", func(t *testing.T) {
		_, err := ScanVariableSchemas(context.Background(), filepath.Join(t.TempDir(), "does-not-exist"))
		if err == nil {
			t.Fatal("expected loader error for missing directory, got nil")
		}
	})

	t.Run("cancelled context", func(t *testing.T) {
		directory := t.TempDir()
		writeVariableFixture(t, directory, "variables.sofa.hcl", `
variable "anything" {
  type = string
}
`)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := ScanVariableSchemas(ctx, directory)
		if err == nil {
			t.Fatal("expected cancelled-context error, got nil")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
	})

	t.Run("unreadable config file", func(t *testing.T) {
		directory := t.TempDir()
		path := filepath.Join(directory, "variables.sofa.hcl")
		writeVariableFixture(t, directory, "variables.sofa.hcl", `
variable "secret_file" {
  type = string
}
`)
		if err := os.Chmod(path, 0o000); err != nil {
			t.Skipf("cannot remove read permission: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
		if _, readErr := os.ReadFile(path); readErr == nil {
			t.Skip("running with privileges that ignore file permissions")
		}
		_, err := ScanVariableSchemas(context.Background(), directory)
		if err == nil {
			t.Fatal("expected unreadable-file error, got nil")
		}
		if !errors.Is(err, os.ErrPermission) {
			t.Fatalf("error = %v, want permission error", err)
		}
	})

	t.Run("directory without sofa config", func(t *testing.T) {
		directory := t.TempDir()
		writeVariableFixture(t, directory, "notes.txt", "not a sofa config")
		_, err := ScanVariableSchemas(context.Background(), directory)
		if err == nil {
			t.Fatal("expected loader error for directory without *.sofa.hcl, got nil")
		}
		if !strings.Contains(err.Error(), "no .sofa.hcl files found") {
			t.Errorf("error = %q, want missing-config diagnostic", err.Error())
		}
	})

	t.Run("parse diagnostics", func(t *testing.T) {
		directory := t.TempDir()
		writeVariableFixture(t, directory, "variables.sofa.hcl", `
variable "broken" {
  type = string
`)
		_, err := ScanVariableSchemas(context.Background(), directory)
		if err == nil {
			t.Fatal("expected parse diagnostics, got nil")
		}
		var diags hcl.Diagnostics
		if !errors.As(err, &diags) {
			t.Fatalf("error type = %T, want hcl.Diagnostics", err)
		}
		if !diags.HasErrors() {
			t.Fatal("diagnostics must contain errors")
		}
	})

	t.Run("invalid type syntax", func(t *testing.T) {
		directory := t.TempDir()
		writeVariableFixture(t, directory, "variables.sofa.hcl", `
variable "bad_type" {
  type = { "a" = string }
}
`)
		_, err := ScanVariableSchemas(context.Background(), directory)
		if err == nil {
			t.Fatal("expected error for invalid type syntax, got nil")
		}
		if !strings.Contains(err.Error(), `variable "bad_type" has an invalid type`) {
			t.Errorf("error = %q, want variable-scoped invalid type error", err.Error())
		}
	})

	t.Run("description must be a string", func(t *testing.T) {
		directory := t.TempDir()
		writeVariableFixture(t, directory, "variables.sofa.hcl", `
variable "bad_description" {
  type        = string
  description = 5
}
`)
		_, err := ScanVariableSchemas(context.Background(), directory)
		if err == nil {
			t.Fatal("expected error for non-string description, got nil")
		}
		if !strings.Contains(err.Error(), `variable "bad_description" description`) ||
			!strings.Contains(err.Error(), "known string") {
			t.Errorf("error = %q, want known-string rejection", err.Error())
		}
	})

	t.Run("sensitive must be a boolean", func(t *testing.T) {
		directory := t.TempDir()
		writeVariableFixture(t, directory, "variables.sofa.hcl", `
variable "bad_sensitive" {
  type      = string
  sensitive = "yes"
}
`)
		_, err := ScanVariableSchemas(context.Background(), directory)
		if err == nil {
			t.Fatal("expected error for non-boolean sensitive, got nil")
		}
		if !strings.Contains(err.Error(), `variable "bad_sensitive" sensitive`) ||
			!strings.Contains(err.Error(), "known boolean") {
			t.Errorf("error = %q, want known-boolean rejection", err.Error())
		}
	})

	t.Run("nullable must be a boolean", func(t *testing.T) {
		directory := t.TempDir()
		writeVariableFixture(t, directory, "variables.sofa.hcl", `
variable "bad_nullable" {
  type     = string
  nullable = null
}
`)
		_, err := ScanVariableSchemas(context.Background(), directory)
		if err == nil {
			t.Fatal("expected error for null nullable, got nil")
		}
		if !strings.Contains(err.Error(), `variable "bad_nullable" nullable`) ||
			!strings.Contains(err.Error(), "known boolean") {
			t.Errorf("error = %q, want known-boolean rejection", err.Error())
		}
	})

	t.Run("non-sensitive default evaluation error", func(t *testing.T) {
		directory := t.TempDir()
		writeVariableFixture(t, directory, "variables.sofa.hcl", `
variable "bad_default" {
  type    = string
  default = missing_helper()
}
`)
		_, err := ScanVariableSchemas(context.Background(), directory)
		if err == nil {
			t.Fatal("expected default evaluation error, got nil")
		}
		if !strings.Contains(err.Error(), `variable "bad_default" default is invalid`) {
			t.Errorf("error = %q, want variable-scoped default error with diagnostics", err.Error())
		}
	})

	t.Run("null default with nullable false", func(t *testing.T) {
		directory := t.TempDir()
		writeVariableFixture(t, directory, "variables.sofa.hcl", `
variable "null_when_required" {
  type     = string
  nullable = false
  default  = null
}
`)
		_, err := ScanVariableSchemas(context.Background(), directory)
		if err == nil {
			t.Fatal("expected error for null default with nullable=false, got nil")
		}
		if want := `variable "null_when_required" default cannot be null when nullable = false`; err.Error() != want {
			t.Errorf("error = %q, want %q", err.Error(), want)
		}
	})

	t.Run("incompatible default conversion", func(t *testing.T) {
		directory := t.TempDir()
		writeVariableFixture(t, directory, "variables.sofa.hcl", `
variable "not_a_number" {
  type    = number
  default = "nope"
}
`)
		_, err := ScanVariableSchemas(context.Background(), directory)
		if err == nil {
			t.Fatal("expected error for incompatible default, got nil")
		}
		if !strings.Contains(err.Error(), `variable "not_a_number" default is incompatible with number`) {
			t.Errorf("error = %q, want incompatible-default rejection", err.Error())
		}
	})

	t.Run("explicit nullable false is read", func(t *testing.T) {
		directory := t.TempDir()
		writeVariableFixture(t, directory, "variables.sofa.hcl", `
variable "pinned" {
  type     = string
  nullable = false
  default  = "value"
}
`)
		schemas, err := ScanVariableSchemas(context.Background(), directory)
		if err != nil {
			t.Fatalf("ScanVariableSchemas: %v", err)
		}
		if len(schemas) != 1 {
			t.Fatalf("got %d schemas, want 1", len(schemas))
		}
		if schemas[0].Nullable {
			t.Error("pinned nullable = true, want false")
		}
	})
}

func TestScanVariableSchemasSensitiveDiagnosticsNeverLeakDefault(t *testing.T) {
	const secret = "sk-super-secret-12345"
	// A for-expression with duplicate computed keys makes HCL embed the computed
	// key value in its diagnostic detail text.
	const leakingDefault = `{ for k in ["` + secret + `", "` + secret + `"] : k => 1 }`

	t.Run("sensitive default error hides diagnostics", func(t *testing.T) {
		directory := t.TempDir()
		writeVariableFixture(t, directory, "variables.sofa.hcl", `
variable "api_key" {
  type      = string
  sensitive = true
  default   = `+leakingDefault+`
}
`)
		_, err := ScanVariableSchemas(context.Background(), directory)
		if err == nil {
			t.Fatal("expected sensitive default evaluation error, got nil")
		}
		if got := err.Error(); got != `variable "api_key" default is invalid` {
			t.Errorf("error = %q, want variable-scoped error without expression diagnostics", got)
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error leaks sensitive default: %q", err.Error())
		}
	})

	t.Run("non-sensitive default error keeps diagnostics", func(t *testing.T) {
		directory := t.TempDir()
		writeVariableFixture(t, directory, "variables.sofa.hcl", `
variable "public_value" {
  type    = string
  default = `+leakingDefault+`
}
`)
		_, err := ScanVariableSchemas(context.Background(), directory)
		if err == nil {
			t.Fatal("expected default evaluation error, got nil")
		}
		if !strings.Contains(err.Error(), `variable "public_value" default is invalid:`) {
			t.Errorf("error = %q, want diagnostics forwarded for non-sensitive variables", err.Error())
		}
		// The fixture must genuinely embed the computed key in the HCL diagnostic;
		// otherwise the sensitive-case assertion above would be vacuous.
		if !strings.Contains(err.Error(), secret) {
			t.Errorf("fixture did not reproduce a leaking diagnostic: %q", err.Error())
		}
	})
}

func TestScanVariableSchemasDeterministicUnknownAttribute(t *testing.T) {
	directory := t.TempDir()
	writeVariableFixture(t, directory, "variables.sofa.hcl", `
variable "ambiguous" {
  type = string
  foo  = "one"
  bar  = "two"
}
`)

	for attempt := 0; attempt < 50; attempt++ {
		_, err := ScanVariableSchemas(context.Background(), directory)
		if err == nil {
			t.Fatal("expected unsupported-attribute error, got nil")
		}
		if want := `variable "ambiguous" has unsupported argument "bar"`; err.Error() != want {
			t.Fatalf("attempt %d: error = %q, want deterministic %q", attempt, err.Error(), want)
		}
	}
}

func TestScanVariableSchemasSensitiveTypeExprOmitsOptionalDefaults(t *testing.T) {
	const secret = "sk-optional-member-secret-98765"
	directory := t.TempDir()
	writeVariableFixture(t, directory, "variables.sofa.hcl", `
variable "secret_object" {
  type      = object({ token = optional(string, "`+secret+`"), count = optional(number, 2) })
  sensitive = true
  default   = {}
}

variable "public_object" {
  type    = object({ token = optional(string, "v1"), count = optional(number, 2) })
  default = {}
}
`)

	schemas, err := ScanVariableSchemas(context.Background(), directory)
	if err != nil {
		t.Fatalf("ScanVariableSchemas: %v", err)
	}
	byName := scanFanout(t, schemas)

	sensitiveExpr := byName["secret_object"].TypeExpr
	if strings.Contains(sensitiveExpr, secret) || strings.Contains(sensitiveExpr, "optional") {
		t.Errorf("sensitive type_expr leaks optional default: %q", sensitiveExpr)
	}
	if sensitiveExpr != "object({count=number,token=string})" {
		t.Errorf("sensitive type_expr = %q, want shape-only rendering", sensitiveExpr)
	}
	if byName["secret_object"].DefaultValue != nil {
		t.Errorf("sensitive default_value = %s, want nil", string(byName["secret_object"].DefaultValue))
	}

	publicExpr := byName["public_object"].TypeExpr
	if !strings.Contains(publicExpr, "optional(string, \"v1\")") {
		t.Errorf("non-sensitive type_expr = %q, want authored optional defaults preserved", publicExpr)
	}
	if got := string(byName["public_object"].DefaultValue); got != `{"count":2,"token":"v1"}` {
		t.Errorf("non-sensitive default_value = %s", got)
	}

	encoded, err := json.Marshal(schemas)
	if err != nil {
		t.Fatalf("marshal schemas: %v", err)
	}
	for _, forbidden := range []string{secret, "optional-member-secret", "optional(string, \"sk-"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Errorf("marshalled schemas leak sensitive type default %q: %s", forbidden, string(encoded))
		}
	}

	t.Run("incompatible default error is sanitized", func(t *testing.T) {
		errorDir := t.TempDir()
		writeVariableFixture(t, errorDir, "variables.sofa.hcl", `
variable "secret_object" {
  type      = object({ token = optional(string, "`+secret+`") })
  sensitive = true
  default   = 5
}
`)
		_, err := ScanVariableSchemas(context.Background(), errorDir)
		if err == nil {
			t.Fatal("expected incompatible default error, got nil")
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "optional") {
			t.Errorf("error leaks optional default: %q", err.Error())
		}
		if want := `variable "secret_object" default is incompatible with object({token=string})`; err.Error() != want {
			t.Errorf("error = %q, want %q", err.Error(), want)
		}
	})
}
