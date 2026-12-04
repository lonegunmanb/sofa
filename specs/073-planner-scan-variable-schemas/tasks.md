# Tasks: `internal/planner.ScanVariableSchemas`

**Legend**: RED tasks create or extend failing tests and MUST run before the matching GREEN task.

## Phase 1 - RED (tests first)

- [x] T001 Write `internal/planner/vars_schema_test.go` with
      `TestScanVariableSchemasAllTypesDefaultsAndOrder` covering `string`, `number`, `bool`,
      `list(string)`, `object({ count = optional(number, 2), tag = string })`: kinds, preserved
      `TypeExpr`, declaration order, and exact object default `{"count":2,"tag":"v1"}`.
- [x] T002 Add `TestScanVariableSchemasNeverLeaksSensitiveDefault`: `sensitive = true` +
      literal secret → `Sensitive`, `HasDefault`, `DefaultValue == nil`, marshalled slice free of
      secret and any prefix/suffix, plus a non-sensitive sibling proving conditional exposure.
- [x] T003 Add `TestScanVariableSchemasRealSelfHostExample` scanning
      `../../examples/copilot-agy-self-host`: real declarations (`repo_url`, `git_token_ref`,
      `work_api_key`, `enable_pr_delivery`, `writable_paths`, `plan_human_approval`), total count,
      and number-kind coverage via temp fixture (the example has no number variable).
- [x] T004 Add `TestScanVariableSchemasRejectsInvalidTypeOrDuplicate`: missing `type`, `type = any`,
      duplicate name, and unknown attribute.
- [x] T005 Run `go test ./internal/planner/ -run 'ScanVariableSchemas' -count=1` and confirm the
      suite fails because the API does not exist yet (compile error), then because behavior is missing.

## Phase 2 - GREEN (minimal implementation)

- [x] T006 Create `internal/planner/vars_schema.go` with `VariableUIKind` + four constants and the
      exact `VariableSchema` struct/JSON tags from the blueprint.
- [x] T007 Implement `ScanVariableSchemas`: load via `config.LoadDirectoryContext`, propagate errors
      and `diags.HasErrors()`, select `variable` blocks with two labels, reject duplicates.
- [x] T008 Enforce `allowedVariableAttrs` (`type`, `default`, `description`, `sensitive`, `nullable`)
      and reject unknown attributes while ignoring nested `validation` blocks.
- [x] T009 Parse `type` with `typeexpr.TypeConstraintWithDefaults`, validate with
      `spec.ValidateType`, derive `Kind`, and derive `TypeExpr` from `savedExpressionSource` with
      `FriendlyName()` fallback.
- [x] T010 Parse `description` (optional known non-null string), `sensitive` (default false) and
      `nullable` (default true) as known non-null booleans with clear errors.
- [x] T011 Parse `default`: `UnmarkDeep`, null/nullable guard, `Defaults.Apply`, `convert.Convert`,
      `HasDefault = true`, and populate `DefaultValue` only when `!Sensitive && !IsNull()`.
- [x] T012 Run the focused suite until green.

## Phase 3 - REFACTOR

- [x] T013 Extract only small helpers (attribute readers, kind classification); keep focused suite
      green.
- [x] T014 Run `gofmt -l .`, `go vet ./...`, `go test ./... -count=1`.

## Phase 4 - Closure

- [x] T015 Record verification results in `specs/073-planner-scan-variable-schemas/` and write
      `.sofa/artifacts/summary.md` (host-managed artifact path).

## Phase 5 - QC Round 1 repairs

- [x] T016 [QC-001] Sensitive default evaluation failures return `variable %q default is invalid`
      without HCL diagnostics; regression test proves the synthetic secret is absent from the error
      while the non-sensitive twin still receives the leaking diagnostic text.
- [x] T017 [QC-003] Multi-file ordering fixture (`a-vars.sofa.hcl` / `b-vars.sofa.hcl`) where filename,
      lexical and within-file orders differ; `TestScanVariableSchemasWireContract` decodes
      `json.Marshal` output and asserts the required key set plus `default_value` presence/omission for
      literal, sensitive, sensitive-null, absent and non-sensitive-null defaults;
      `TestScanVariableSchemasNoVariableBlocksReturnsEmptySlice` asserts a non-nil empty slice.
- [x] T018 [QC-004] `TestScanVariableSchemasErrorPaths` covers loader errors (missing directory, no
      `*.sofa.hcl`), HCL parse diagnostics (`errors.As` → `hcl.Diagnostics`), invalid type syntax,
      non-string `description`, non-boolean `sensitive`/`nullable`, non-sensitive default evaluation
      error, null default with `nullable = false`, incompatible default conversion, and a positive
      `nullable = false` declaration proving the flag is read.
- [x] T019 [QC-005] `unsupportedVariableAttrs` sorts unsupported names and reports the first, with
      `TestScanVariableSchemasDeterministicUnknownAttribute` asserting `"bar"` over 50 scans.

## Phase 6 - QC Round 2 repairs

- [x] T020 [QC-003] `TestScanVariableSchemasWireContract` now asserts the exact wire key set per
      element (only `description` / `default_value` may appear beyond the six required keys) and
      decodes `kind`, `type_expr` as JSON strings and `sensitive`, `nullable`, `has_default` as JSON
      booleans, so an extra field or a mistyped value fails.
- [x] T021 [QC-004] `TestScanVariableSchemasErrorPaths` adds a cancelled-context case asserting
      `errors.Is(err, context.Canceled)` and an unreadable-file case asserting `os.ErrPermission`
      (skipped when the platform/privileges cannot enforce the permission).
- [x] T022 [QC-006] Sensitive variables render `type_expr` from `typeexpr.TypeString(varType)` only
      (no `optional(..., <literal>)` member defaults); the same sanitized text is used in the
      incompatible-default error. `TestScanVariableSchemasSensitiveTypeExprOmitsOptionalDefaults`
      asserts the whole marshalled payload and the error are free of the synthetic member default
      while a non-sensitive control preserves authored text.
