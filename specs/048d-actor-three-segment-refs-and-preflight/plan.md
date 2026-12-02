# Implementation Plan — Slice 048d

**Spec**: `specs/048d-actor-three-segment-refs-and-preflight/spec.md`
**Blueprint**: `docs/stage5/048-two-label-addressing-and-action-schema.md` §3.1, §4
**Testing**: Tier 1 only (pure unit tests). No integration build tags, containers or network.

## 1. Investigation

- `internal/actor/run/run_actor.go::collectExprBlockRefsOrdered` (~L4099) builds a ref from the
  root plus `traversal[1]` only, collapsing `action.github_pr.upsert_pr` to `action.github_pr`.
  It is unexported and called from `collectExprBlockRefs` and merge candidate ordering.
- `internal/actor/config/plan_refs.go`:
  - `referencedBlockAddress` (~L265) is the traversal-grammar sibling used by deferred
    `dynamic_worker` `workers_expr` resolution.
  - `collectNodeRefs` dispatches per node kind to `collect*Refs`.
  - `collectReferencedBlockRefs` dispatches referenced nodes and falls back to
    `extractResourceNodeRefs`.
  - `extractResourceNodeRefs` has no `action` case, so action `env_refs` never reach
    `ExtractPlanEnvRefs`.
  - `collectWorkerRefs` shows the `hasExplicitResourceCfg` fallback pattern for minimal test
    plans wired only through `NodeSpec.Dependencies`.
  - `lookupToolSpec` + `resolveToolNode` resolve a `tool_id` to the registered tool node.
- `internal/server/handlers.go::planHasHostSandbox` already iterates every node and recurses
  into nested module plans, so a host sandbox reached only by an action is already detected.
  This slice is therefore expected to be **test-only** for the server.

## 2. Change set

### 2.1 `internal/actor/run/run_actor.go`

Add `exprBlockAddr(tr hcl.Traversal) (string, bool)`:

- roots `action` / `trap`: require `len(tr) >= 3` with `tr[1]` and `tr[2]` both
  `hcl.TraverseAttr` → `root.<type>.<name>`; later index/attribute steps are ignored.
- all other roots: return `root + "." + tr[1].Name` exactly as today.

Replace the inline `if len(tr) >= 2 { attr := tr[1]; ... }` block in `collectExprBlockRefsOrdered`
with a call to the helper. Ordering, `seen` de-duplication and `local.*` expansion are unchanged.

### 2.2 `internal/actor/config/plan_refs.go`

- `referencedBlockAddress`: add `case "action", "trap":` requiring two `TraverseAttr` steps and
  returning `root + "." + type + "." + name`; leave all existing kinds untouched.
- `collectNodeRefs`: add `case "action": idx.collectActionRefs(entry, node.Config, dst)`.
- `collectReferencedBlockRefs`: add `case "action": idx.collectActionRefs(target, target.node.Config, dst)`.
- New `collectActionRefs(entry, cfg, dst)`:
  1. `collectEnvRefsMapAttr(cfg, "env_refs", dst)` for the action's own refs;
  2. resolve the `sandbox` object's `address` with `resolveRefAddr` and run
     `extractResourceNodeRefs` on the target;
  3. resolve `tool_id` with `lookupToolSpec` + `resolveToolNode` and run
     `extractResourceNodeRefs` on the resolved tool node;
  4. when neither `sandbox` nor `tool_id` is explicit, fall back to
     `NodeSpec.Dependencies` (same shape as `collectWorkerRefs`).
- `extractResourceNodeRefs`: add `case "action": collectEnvRefsMapAttr(cfg, "env_refs", dst)`.

`sandbox` node handling is untouched (sandboxes expose no env refs).

### 2.3 `internal/server/server_test.go` (test-only, expected)

Add:
- `TestRuns_HostSandboxViaToolActionRequiresDevMode`
- `TestRuns_HostSandboxViaToolActionInNestedModuleRequiresDevMode`
- `TestPreflightCollectsToolActionEnvRefs`

They use the existing `buildTestSofaplanBytes` / `buildTestSofaplanBytesWithFiles` helpers and
follow `TestRuns_HostSandboxGuardRequiresDevMode`. HCL always sets `sandbox = sandbox.dev`
explicitly and a real `go_tool`, so they pass on 048a alone and do not depend on 048b defaults.

`handlers.go` is changed **only** if a test fails for a production reason; no such change is
anticipated because `planHasHostSandbox` already scans all sandbox nodes.

### 2.4 Tests (Red first)

`internal/actor/config/plan_refs_internal_test.go` (new, `package config`) for the unexported
traversal grammar — `config_test.go` is `package config_test` and cannot call it:

- `TestReferencedBlockAddressThreeSegments`
- `TestReferencedBlockAddressReservesTrap`
- `TestReferencedBlockAddressTwoSegmentUnchanged`

`internal/actor/config/config_test.go` (`package config_test`) for public behaviour:

- `TestCollectReferencedBlockRefsIncludesActionEnvRefs`
- `TestCollectReferencedBlockRefsFollowsToolActionResources`

`internal/actor/run/expr_refs_internal_test.go` (new, `package run`) because
`collectExprBlockRefsOrdered` is unexported:

- `TestCollectExprBlockRefsOrderedThreeSegments`

Each test is written and run before the production change and its failure recorded in
`tasks.md`.

## 3. Order of work

1. Spec artifacts (this directory).
2. Red tests (2.4) — confirm each fails.
3. Production changes (2.1, 2.2).
4. Server regression tests (2.3) — confirm green against unchanged `handlers.go`.
5. `gofmt -l .`, `go vet ./...`, `go test ./... -count=1`, targeted verbose run.

## 4. Risks

- Accidental behaviour change for non-action roots: mitigated by factoring `exprBlockAddr` so the
  non-three-segment branch is byte-identical, and by an explicit regression assertion on
  `source.repo`.
- Tool resolution in minimal plans: mitigated by the `hasExplicitResourceCfg` fallback.
- `trap` has no plan kind yet, so its grammar is exercised only through the unexported helper.