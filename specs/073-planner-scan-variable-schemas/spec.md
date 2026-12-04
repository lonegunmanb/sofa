# Feature Specification: `internal/planner.ScanVariableSchemas` Root Variable Metadata Extractor

**Feature Directory**: `specs/073-planner-scan-variable-schemas/`

**Created**: 2026-12-04

**Status**: Implemented by this slice

**Blueprint**: `docs/stage6/073-planner-scan-variable-schemas.md` (verbatim authority)

**Depends on**: `072`

## Goal

Provide a read-only pure function `planner.ScanVariableSchemas(ctx, configDir)` that scans every
top-level `variable "<name>"` declaration across a configuration directory's `*.sofa.hcl` files
and returns a stable, declaration-ordered `[]VariableSchema` suitable for rendering typed form
controls in the Web UI `Input Variables` panel.

## User Scenarios & Testing

### User Story 1 - Type-Classified Variable Form Metadata (Priority: P1)

An operator points the dashboard at a configuration directory. The UI renders one form control per
declared root variable, choosing the control from `kind` (`string` / `number` / `bool` / `complex`),
showing the preserved HCL `type_expr`, description, nullability, and any non-sensitive literal default.

**Acceptance Scenarios**:

1. **Given** a directory with `string`, `number`, `bool`, `list(string)` and
   `object({ count = optional(number, 2), tag = string })` variables, **When**
   `ScanVariableSchemas` runs, **Then** the returned kinds are `string`, `number`, `bool`, `complex`,
   `complex` in source declaration order, each `type_expr` preserves its authored text, and the object
   default marshals to exactly `{"count":2,"tag":"v1"}` after `optional` defaults are applied.
2. **Given** an empty/default-free variable, **When** scanned, **Then** `has_default` is `false` and
   `default_value` is omitted from JSON.
3. **Given** `nullable` omitted, **When** scanned, **Then** `nullable` is `true`.

### User Story 2 - Zero-Clue Sensitive Default Redaction (Priority: P1)

A `sensitive = true` variable may still carry a literal default in HCL. The dashboard must never
receive that plaintext, nor any length/prefix/suffix hint.

**Acceptance Scenarios**:

1. **Given** `variable "api_key" { type = string, sensitive = true, default = "sk-super-secret-12345" }`,
   **When** scanned, **Then** `sensitive` is `true`, `has_default` is `true`, `default_value` is `nil`
   (omitted from JSON), and the marshalled result contains neither the secret nor any distinguishable
   prefix/suffix.
2. **Given** a non-sensitive sibling variable with a default, **When** scanned, **Then** its value is
   exposed, proving redaction is conditional.

### User Story 3 - Real Self-Host Example Compatibility (Priority: P1)

The real repository example `examples/copilot-agy-self-host` contains `validation` nested blocks and
`null` defaults; scanning must succeed and report every top-level variable.

**Acceptance Scenarios**:

1. **Given** `examples/copilot-agy-self-host`, **When** scanned, **Then** it succeeds, returns all
   top-level declarations (`repo_url`, `git_token_ref`, `work_api_key`, `enable_pr_delivery`,
   `writable_paths`, `plan_human_approval`, …) in declaration order, and `work_api_key` is sensitive
   with `has_default = true` and `default_value = nil`.

### User Story 4 - Deterministic Rejection of Invalid Declarations (Priority: P2)

Malformed or ambiguous variable declarations fail loudly rather than producing misleading UI.

**Acceptance Scenarios**:

1. **Given** a variable without `type`, **When** scanned, **Then** the error is
   `variable %q MUST declare a concrete type`.
2. **Given** `type = any`, **When** scanned, **Then** `spec.ValidateType` rejects the dynamic type.
3. **Given** two variables with the same name, **When** scanned, **Then** the error is
   `duplicate variable %q`.
4. **Given** an unsupported attribute (e.g. `foo = 1`), **When** scanned, **Then** an error names the
   variable and the offending attribute.
5. **Given** `validation` nested blocks, **When** scanned, **Then** they are tolerated/ignored.

## Functional Requirements

- **FR-001**: Export `VariableUIKind` with constants `VariableKindString`, `VariableKindNumber`,
  `VariableKindBool`, `VariableKindComplex` valued `"string"`, `"number"`, `"bool"`, `"complex"`.
- **FR-002**: Export `VariableSchema` with exactly `name`, `kind`, `type_expr`, `description`
  (`omitempty`), `sensitive`, `nullable`, `has_default`, `default_value` (`omitempty`).
- **FR-003**: Export `ScanVariableSchemas(ctx context.Context, configDir string) ([]VariableSchema, error)`.
- **FR-004**: Load via `config.LoadDirectoryContext`; propagate loader errors and error diagnostics.
- **FR-005**: Allowed attributes are exactly `type`, `default`, `description`, `sensitive`,
  `nullable`; unknown attributes are rejected; nested blocks are ignored.
- **FR-006**: Duplicate variable names are rejected with `duplicate variable %q`.
- **FR-007**: Type parsing uses `typeexpr.TypeConstraintWithDefaults` followed by
  `internal/spec.ValidateType`.
- **FR-008**: `DefaultValue` is populated only when the variable is not sensitive and the converted
  default is non-null, using `cty/json.Marshal`.
- **FR-009**: Source declaration order is preserved (no alphabetization).
- **FR-010**: No Actor, HTTP server, or other package changes.

## Success Criteria

- Focused suite `go test ./internal/planner/ -run 'ScanVariableSchemas' -count=1` is green.
- `gofmt -l .` empty, `go vet ./...` clean, `go test ./... -count=1` green.
- Only `internal/planner/vars_schema.go`, `internal/planner/vars_schema_test.go`, and this spec
  directory change.
