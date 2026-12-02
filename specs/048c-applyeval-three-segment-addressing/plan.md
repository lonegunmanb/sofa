# Implementation Plan — Slice 048c

**Feature**: `specs/048c-applyeval-three-segment-addressing/`
**Package**: `internal/applyeval` (only `context.go`; `eval.go` untouched because the
existing `nodeSimpleName` signature and body change are localized to `context.go`)
**Tests**: `internal/applyeval/eval_test.go` (`package applyeval_test`)

## 1. Constitution check

| Principle | Assessment |
|-----------|------------|
| I. Spec-first | `spec.md`, `data-model.md`, `contracts/eval-address.md`, `tasks.md` authored before code. |
| II. Strict TDD | All eight tests written first and confirmed red for the intended reason before `context.go` changes. |
| III. Pure core | `applyeval` remains an in-memory, deterministic package; no processes, containers, or network. |
| IV. Runtime enforcement | Not applicable (no LLM/prompt behavior). |
| V. Standalone/distributed parity | `BuildEvalContext` is shared by both modes; the shape change is in the single source of truth. |
| VI. Research-first / surgical | Scoped to address parsing + insertion in one file; no upstream `golden` capability is re-implemented. |

## 2. Current state (investigated)

- `parseNodeAddress` (context.go:295) returns `(kind, name, key, hasKey)` and treats
  everything after the first `.` as `name`, so `action.tool.list_files` becomes the single
  key `tool.list_files`.
- `byKind` is `map[string]map[string]cty.Value` (kind → name → value);
  `indexedByKind` is `map[string]map[string]map[string]cty.Value` (kind → name → key → value).
- `mergeKindValues` folds indexed instances into `<name>` and `BuildEvalContext` emits
  `vars[kind]`.
- `injectParentInheritedSingletons` writes to `byKind[dim][name]`.
- `nodeSimpleName` returns the parser's `name`.
- `plan.NodeSpec` carries `Address`, `Kind`, `Config`; 048a exports action config keys
  `type` and `name` (`internal/planner/export.go::encodeActionConfig`).

## 3. Design

### 3.1 Parser

Replace the four-return function with a package-private struct and a validity bool:

```go
type nodeAddress struct {
    kind      string
    typeLabel string
    name      string
    key       string
    hasKey    bool
}

func parseNodeAddress(addr string) (nodeAddress, bool)
```

Implementation follows `spec.md` §3: split first `.`, then split the remainder at the next
`.` to derive `typeLabel`, then peel a single trailing `[...]`. No exported helper is added;
the parser contract is exercised through `BuildEvalContext` (tests are in the external
`applyeval_test` package, and `export_test.go` is deliberately untouched).

### 3.2 Insertion maps

```go
byKind        map[string]map[string]map[string]cty.Value            // kind → typeLabel → name → val
indexedByKind map[string]map[string]map[string]map[string]cty.Value // kind → typeLabel → name → key → val
```

`insertBlockValue` writes at `[kind][typeLabel][name]` (or `…[name][key]`).

`mergeKindValues`:

1. Start from the direct map per type label (deep enough copy of the name level).
2. Fold indexed instances at the **name level** (`ObjectVal` of keys; empty instances →
   `cty.EmptyObjectVal`), overriding same-named direct entries — identical to today.
3. Publish `typeLabel == ""` names directly at the kind level; publish any other type
   label as `cty.ObjectVal{ names… }` under that label.

No `""` key is ever emitted.

### 3.3 Kind list and eval context

- Append `"action"` to the ordered list in `BuildEvalContext` (after `module`).
- `case "action":` calls a new unexported `buildActionValue(node plan.NodeSpec)` and marks
  the node `completed = true`.
- `buildActionValue` reads only `node.Config` (`type`, `name`) plus the address and emits
  the per-type object from `spec.md` §5.

### 3.4 Parent singleton inheritance

`injectParentInheritedSingletons` keeps its exact semantics but writes through
`byKind[dim][""][name]`.

## 4. Risks and mitigations

| Risk | Mitigation |
|------|------------|
| Nested module addresses accidentally treated as three-segment | HCL names cannot contain dots, so only two-label kinds (`action`) produce a dotted remainder; existing two-segment addresses are covered by a regression test. |
| Indexed/direct merge drift | Reuse the existing name-level override rule and cover it with the for_each test; existing suite covers the two-segment path. |
| `cty.ObjectVal` type instability | All action objects for a type publish the same attribute set, so `vars["action"]["<type>"]` stays an object. |
| `action` nodes never becoming "completed" and stalling output locals | Action values are plan-known descriptions; mark completed immediately. |

## 5. Verification

1. Red evidence per new test.
2. `gofmt -l .` (no output)
3. `go vet ./...`
4. `go test ./... -count=1`
5. `go test ./internal/applyeval/... -count=1 -v`

Tier 1 only.
