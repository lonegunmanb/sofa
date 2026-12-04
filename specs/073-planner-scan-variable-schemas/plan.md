# Implementation Plan: `internal/planner.ScanVariableSchemas`

**Feature Directory**: `specs/073-planner-scan-variable-schemas/`

**Blueprint**: `docs/stage6/073-planner-scan-variable-schemas.md`

## Constitution Check

| Principle | Check | Status |
|-----------|-------|--------|
| I. Spec-First Delivery | `spec.md`/`plan.md`/`research.md`/`data-model.md`/`contracts/`/`quickstart.md`/`tasks.md` authored before code | PASS |
| II. Strict TDD | `vars_schema_test.go` authored and observed failing before `vars_schema.go` | PASS |
| III. Pure Core | Function is deterministic, in-memory, no daemons, no Actor coupling | PASS |
| IV. Runtime Enforcement | Redaction is enforced in code (`DefaultValue = nil`), never by UI trust | PASS |
| V. Parity & Traceability | Pure planner helper shared by future REST/standalone surfaces | PASS |
| VI. Research-First | Reuses `config.LoadDirectoryContext`, `typeexpr`, `spec.ValidateType`, `savedExpressionSource`, `cty/convert`, `cty/json` | PASS |

No complexity exceptions required.

## Technical Approach

1. **Load**: `config.LoadDirectoryContext(ctx, configDir)` gives filename-sorted `loaded.Blocks`.
2. **Select**: keep `block.Type == "variable" && len(block.Labels) == 2`; name is `Labels[1]`.
3. **Validate**: duplicate-name map, allowed attribute set `{type, default, description, sensitive,
   nullable}`, unknown attribute error; ignore nested blocks (`validation`) entirely.
4. **Type**: `typeexpr.TypeConstraintWithDefaults(typeAttr.Expr)` → `spec.ValidateType`; `TypeExpr`
   via `savedExpressionSource(typeAttr)` with `FriendlyName()` fallback; `Kind` via
   `Equals(cty.String/Number/Bool)` else `complex`.
5. **Flags**: `description` known non-null `cty.String`; `sensitive` default false, `nullable`
   default true, both known non-null `cty.Bool`.
6. **Default**: `UnmarkDeep`; null + `!nullable` → error; non-null + defaults → `defaults.Apply`;
   `convert.Convert`; `HasDefault = true`; `ctyjson.Marshal` only when `!sensitive && !IsNull()`.
7. **Order**: append in scan order, return as-is.

## Files

| File | Change |
|------|--------|
| `internal/planner/vars_schema_test.go` | New RED tests (TDD first) |
| `internal/planner/vars_schema.go` | New GREEN implementation |
| `specs/073-planner-scan-variable-schemas/**` | Spec artifacts |

## Verification

```sh
go test ./internal/planner/ -run 'ScanVariableSchemas' -count=1
gofmt -l .
go vet ./...
go test ./... -count=1
```

## Out of Scope

Caching, HTTP handlers, Actor wiring, `.sofavars` values, client-side rendering.
