# Feature Specification — Slice 051b: planner trap registration, export, mixed `after`, and rework validation

**Feature branch**: `051b-planner-trap-validation-and-export`
**Created**: 2026-01-01
**Status**: Implemented
**Input**: Stage 5 blueprint `docs/stage5/051-trap-schema-and-human-timer-traps.md` §2, §3.1, §4 and the
`050` `after`-chain contract. `051a` (frozen `internal/trap/spec` + `plan.validNodeKinds += "trap"`)
is already merged on `main`.

## 1. Summary

`051a` made `trap "<type>" "<name>"` a decodable golden block family. This slice wires the frozen
declaration surface into the planner:

1. `trapspec.Register()` runs in the planner registry so `trap` blocks participate in planning.
2. Every planned `trap` block becomes a `Kind == "trap"` plan node with a lossless
   `encodeTrapConfig` payload, including traps that no `after` chain references.
3. `after = [...]` accepts a mixed `action` / `trap` list on `worker`, `dynamic_worker` workers
   elements and `merge`, with the same predecessor-ordering and outside-`after` rules for both roots.
4. `probe` traps inherit the orthogonal `sandbox` singleton (`0 / 1 / >=2` rule); explicit
   `sandbox` always wins, and `human`/`timer`/`github_pr` never receive one.
5. `rework` targets are validated after the golden DAG exists: a trap mounted on a `merge` host
   must declare `target = worker.<name>` (an omitted/`caller` target is rejected), and every
   explicit `worker.<name>` target must be a positive ancestor of its host.

## 2. Non-goals / frozen boundaries

- No runtime `trap` execution: `internal/applyeval/*` (051c) and `internal/actor/*` (051d) are
  out of scope and MUST NOT be edited.
- No changes to `internal/trap/spec/*` (frozen by 051a) or `internal/plan/*`.
- No new HCL surface: the flat `trap` syntax, diagnostics and value shapes are owned by 051a.
- No re-implementation of golden: registration, `InitConfig`, DAG construction and ancestry walks
  are delegated.

## 3. User stories

### US-1 — A workflow author can plan a trap block (P1)
A `trap "human" "review"`, `trap "timer" "bake"`, `trap "probe" "health"` or
`trap "github_pr" "gate"` block is accepted by `Init`/`RunPlan`, exposed as a `trap` node with
address `trap.<type>.<name>` (plus golden `[<key>]` for `for_each`) and survives a `.sofaplan`
`Marshal`/`Unmarshal` round-trip.

### US-2 — A plan consumer can read every trap field (P1)
`encodeTrapConfig` emits the frozen key set listed in `contracts/trap-plan-export.md`, so 051c can
reconstruct `TrapConfig` without re-reading HCL. Unknown values and omitted optional fields are
preserved as typed nulls / empty tuples.

### US-3 — A workflow author can mix traps and actions in `after` (P1)
`after = [action.tool.x, trap.human.review]` is accepted on `worker`, `dynamic_worker` workers
elements and `merge`; a worker element with `after = [trap.human.review]` decodes without any
change to `object_decode.go`. Non-action/non-trap kinds are rejected. Runtime outputs of either root
may only be read by a later step in the same chain.

### US-4 — A `probe` trap gets the module sandbox default (P2)
A `trap "probe"` without `sandbox` receives the module's single `sandbox` (or inherited singleton)
exactly like a tool action; `0` candidates is an error, `>=2` is ambiguous, explicit `sandbox` wins,
and `human`/`timer`/`github_pr` never receive one.

### US-5 — Rework routing is validated (P1)
A trap mounted on `merge.after` whose `rework` omits `target` (or writes `caller`) fails plan with a
diagnostic that requires explicit `target = worker.<name>`. A trap mounted on `worker` /
`dynamic_worker` may keep the `caller` default. Every explicit `worker.<name>` (optionally
`[<key>]`) target is checked for existence and positive ancestry of the host, reusing
`ValidateWorkerFallbackTargets`.

## 4. Requirements

- **FR-1**: `RegisterBlocks()` MUST call `trapspec.Register()` exactly once alongside
  `actionspec.Register()`.
- **FR-2**: `exportPlan` MUST collect every vertex implementing
  `interface { golden.Block; TrapConfig() trapspec.TrapConfig }` (a local planner interface) and
  `exportNode` MUST map it to `Kind: "trap"`.
- **FR-3**: `encodeTrapConfig` MUST emit exactly the keys frozen in
  `contracts/trap-plan-export.md`, with `cty.NilVal` normalized to typed nulls and empty lists to
  typed empty lists.
- **FR-4**: Unreferenced `trap` blocks MUST still be exported as pure declaration nodes.
- **FR-5**: `applyModuleDefaults` MUST apply the `0 / 1 / >=2` sandbox rule to `trap "probe"` only,
  using `resolveDimensionDefault(..., required=true, allowNull=false)` and
  `cloneBlockWithTraversalAttribute`; diagnostics MUST name `trap "probe" "<name>"`.
- **FR-6**: `OptionalAfterList` MUST accept `kind == "action"` and `kind == "trap"` element objects
  and validate each via `corespec.ValidateBlockReference(unmarked, kind, elementScope)`.
- **FR-7**: The non-list diagnostic MUST read
  `<scope> after must be a list or tuple of action or trap block references, got <type>`.
- **FR-8**: The wrong-kind diagnostic MUST keep the existing `must reference an action block, got
  kind %q` prefix (asserted by frozen action tests) and add `; only action and trap block
  references are accepted`.
- **FR-9**: Planner `after` validation MUST index `action` and `trap` blocks, resolve bare
  references rooted at either kind, collect runtime-output reads of both roots from action and trap
  blocks (including nested blocks), skip the outside-`after` rule for both roots, and enforce
  same-chain predecessor ordering for both roots.
- **FR-10**: `SofaConfig.RunPlan` MUST run `c.validateTrapReworkChains()` after `golden.BaseConfig.RunPlan()` succeeds (trap blocks decode during the golden plan walk, so rework targets are only readable then).
- **FR-11**: A trap on a `merge` host with any `ReworkConfig.Target == "caller"` MUST fail with
  `trap <addr> rework "<name>" is mounted on <merge> and must declare an explicit target =
  worker.<name>; rework targets may only default to caller on worker or dynamic_worker hosts`.
- **FR-12**: For every explicit `worker.<name>[<key>]` rework target,
  `c.validateReworkTargetAncestor(hostAddress, target)` MUST reuse
  `ValidateWorkerFallbackTargets(hostAddress, []string{target})` and wrap failures as
  `trap rework target <target> is not a positive ancestor of <host>: <cause>`.
- **FR-13**: `docs/hcl-contract.md` §7 MUST describe mixed `action`/`trap` `after`, and a new §8 MUST
  document the flat `trap` syntax, shared attributes, per-type fields, `Value()` shapes, the probe
  sandbox default and the merge-host rework rule.

## 5. Acceptance scenarios

1. `trap "human" "review" { ... }` alone in a config exports one `trap.human.review` node with
   `Kind == "trap"` and all 29 contract keys.
2. A `for_each` trap exports instance addresses carrying `[<key>]`, and the instance node
   round-trips unchanged.
3. `worker "w" { after = [action.tool.a, trap.human.review] }` plans, and the exported `after`
   tuple preserves `kind`/`address` per element.
4. `dynamic_worker` workers element `after = [trap.human.review]` plans without editing
   `object_decode.go`.
5. A trap action reading `trap.human.review.outcome` at a later/self/unlisted position fails with
   the existing precise ordering formulation naming the trap address.
6. A `worker` prompt reading `trap.human.review.outcome` outside `after` fails.
7. `trap "probe"` without `sandbox` inherits the single root sandbox; two root sandboxes fail with
   a `trap "probe" "<name>"` diagnostic.
8. `merge.after = [trap.human.review]` where the rework omits `target` fails; writing
   `target = worker.upstream` plans when `worker.upstream` is an ancestor, and fails when it is not.

## 6. Key entities

- **Trap plan node** — `Kind == "trap"`, `Address == trap.<type>.<name>[<key>]`, `Config` produced by
  `encodeTrapConfig`.
- **Host** — the `worker`, `dynamic_worker` or `merge` block whose `after` chain mounts the trap.
- **Rework route** — `caller` or `worker.<name>[<key>]`, validated for host-relative ancestry.
