# Contract — Actor reference extraction (three-segment addresses)

**Slice**: 048d
**Authority**: `specs/048d-actor-three-segment-refs-and-preflight/spec.md`
**Blueprint**: `docs/stage5/048-two-label-addressing-and-action-schema.md` §3.1

## 1. Expression block reference (ordered)

Package: `internal/actor/run`

```go
// collectExprBlockRefsOrdered returns block references in first-appearance order.
func collectExprBlockRefsOrdered(p *plan.Plan, rawExpr string) []string
```

### 1.1 Grammar

| input variable traversal | output element |
|--------------------------|----------------|
| `action.<type>.<name>` | `action.<type>.<name>` |
| `action.<type>.<name>.<output>` | `action.<type>.<name>` |
| `action.<type>.<name>["k"].<output>` | `action.<type>.<name>` |
| `trap.<type>.<name>` | `trap.<type>.<name>` |
| `action.<type>` | *(ignored)* |
| `source.repo.url` | `source.repo` |
| `sandbox.dev` | `sandbox.dev` |
| `worker.build` | `worker.build` |
| `local.alias` | expanded in place before classification |

### 1.2 Guarantees

1. Order is first-appearance in the parsed expression, with `local.*` expanded at the point of
   first use.
2. Each address appears at most once (`seen` de-duplication).
3. Non-`action` / non-`trap` roots are byte-identical to pre-048d behaviour.

## 2. Plan reference extraction

Package: `internal/actor/config`

```go
func ExtractPlanEnvRefs(p *plan.Plan) []string
func ExtractNodeEnvRefs(p *plan.Plan, nodeAddr string) ([]string, error)
```

### 2.1 Node dispatch

`collectNodeRefs` and `collectReferencedBlockRefs` route `kind == "action"` to
`collectActionRefs`.

### 2.2 `collectActionRefs` semantics

For an action node with config `cfg`:

1. **Own env refs**: every known, non-empty string value of `cfg.env_refs` is added to `dst`.
2. **Sandbox**: if `cfg.sandbox` is an object with a non-empty `address`, the target node is
   resolved (`resolveRefAddr`) and `extractResourceNodeRefs` runs on it. Sandboxes add no refs
   today.
3. **Tool**: if `cfg.tool_id` is a non-empty string, `lookupToolSpec` then `resolveToolNode`
   locate the `go_tool` / `external_tool` node and `extractResourceNodeRefs` runs on it.
   `external_tool` contributes its `env_refs`; `go_tool` contributes none.
4. **Fallback**: if neither `sandbox` nor `tool_id` is explicit, iterate
   `NodeSpec.Dependencies` and run `extractResourceNodeRefs` on any `source`, `model_provider`,
   `harness`, `mcp_server` or `external_tool` dependency (mirrors `collectWorkerRefs`).

### 2.3 `extractResourceNodeRefs`

Adds:

```go
case "action":
    collectEnvRefsMapAttr(cfg, "env_refs", dst)
```

so `ExtractPlanEnvRefs` (which walks every node) surfaces action env refs without a special case.

## 3. Block-address traversal

Package: `internal/actor/config`

```go
func referencedBlockAddress(traversal hcl.Traversal) (string, bool)
```

| traversal | result |
|-----------|--------|
| `action.<type>.<name>` | `("action.<type>.<name>", true)` |
| `action.<type>.<name>["k"]` | `("action.<type>.<name>", true)` |
| `trap.<type>.<name>` | `("trap.<type>.<name>", true)` |
| `action.<type>` | `("", false)` |
| `source.repo.url` | `("source.repo", true)` |
| `worker.build` | `("worker.build", true)` |

Existing roots (`source`, `sandbox`, `harness`, `model_provider`, `go_tool`, `mcp_server`,
`external_tool`, `worker`, `merge`, `dynamic_worker`) keep the two-segment result.

## 4. Server preflight / host guard

| check | expectation |
|-------|-------------|
| non-dev run, root `host` sandbox via action | HTTP 422, `sandbox runtime "host" is only allowed in single-node "sofa server --dev" mode`, zero `StartRun` |
| non-dev run, nested-module `host` sandbox via action | HTTP 422, same message, zero `StartRun` |
| action `env_refs` / reached external tool `env_refs` | included in `RequiredKeys` |
| dev mode, action-referenced host sandbox | accepted (HTTP 201) |

`planHasHostSandbox` remains a whole-plan scan; no change is required for these checks.