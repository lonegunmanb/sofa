# Feature Spec — Slice 051c: trap values in Apply context + trap-aware `after` evaluation

**Slice**: `051c-applyeval-trap-context-and-after`
**Parent blueprint**: `docs/stage5/051-trap-schema-and-human-timer-traps.md` §2/§3.1/§4
**Depends on (read-only)**: `051a` (`internal/trap/spec`), `051b` (planner trap export)
**Status**: Implemented (pure core only)

## 1. Purpose

Extend the existing pure-core `internal/applyeval` layer so an Apply-time evaluator:

1. publishes `trap.<type>.<name>` objects in the `hcl.EvalContext` built by
   `BuildEvalContext`, synthesized from planned `Kind == "trap"` nodes (trap values are
   **not** present in `plan.Context()`), using exactly the key/type table frozen by
   `specs/051a-trap-spec-registry-and-schema/contracts/trap-values.md`; and
2. resolves and evaluates `trap` steps inside a host's `after = [...]` chain, alongside
   the existing `action` steps, injecting `caller`, patched `action`, and patched `trap`
   roots into both kinds of step.

This slice changes only `internal/applyeval/{context.go,after.go,after_test.go}`. It does
**not** implement any runtime wait/rework/timer/decision-card behaviour (owned by `051d`),
probe/github_pr expression evaluation (owned by `052`), or planner changes.

## 2. Mandatory reading (cited)

- `AGENTS.md` §2 (investigate-before-deciding, anti-monolith), §3 (Spec-First, no
  spec/no code), §4 (mandatory TDD, Tier 1 tests), §5 (never re-implement `golden`).
- `.specify/memory/constitution.md` Principles I (Spec-First), II (strict TDD), III (pure
  core & real-dependency boundaries), VI (research-first & surgical sizing).
- `docs/stage5/051-trap-schema-and-human-timer-traps.md` §2 (file list), §3.1 (flat trap
  syntax, `Value()` contract, human fields), §4 (`worker.after = [trap.human.review,
  action.github_pr.open, trap.timer.bake]`).
- `specs/051a-trap-spec-registry-and-schema/contracts/trap-values.md` (authoritative
  published-value key/type tables; golden adds `id`, `TrapConfig.Value()` does not).
- `specs/051a-trap-spec-registry-and-schema/contracts/trap-block.md` (attribute semantics).
- `specs/051b-planner-trap-validation-and-export/contracts/trap-plan-export.md` and
  `internal/planner/export.go` (`encodeTrapConfig` key names: `address`, `type`, `name`,
  `prompt`, `prompt_expr`, `bind_sha`, `bind_sha_expr`, `artifacts`, `artifacts_expr`,
  `pr_number`, …).
- `internal/trap/spec/schema.go` → `TrapConfig.Value()` (frozen contract mirrored here).
- `specs/050a-applyeval-after-chain/contracts/after-eval.md` (the `EvalAfterChain` /
  `EvalAfterStepConfig` contract this slice extends).
- Existing code: `internal/applyeval/{context.go,after.go}`.

## 3. User stories

### US1 — Read trap values at Apply time

As an Apply-time evaluator, I can read `trap.human.review.outcome`,
`trap.timer.bake.completed_at`, `trap.probe.health.outcome`, and
`trap.github_pr.gate.pr_number`, including `for_each` instance variants
(`trap.human.review[blue]`), so that locals and after-step expressions can be authored
against trap outcomes without the plan having to carry runtime values.

**Acceptance**
- Given a plan with a `trap "human" "review"` node, `BuildEvalContext(...).Variables["trap"]`
  contains `human.review` with `address`, `kind == "trap"`, `type`, `name`, unknown
  `outcome`, and unknown `feedback` — and **no** `id`, no `*_expr` key.
- `for_each` instances publish as `trap.<type>.<name>` an object keyed by instance, and each
  instance carries its own bracketed `address`.
- A plan with no trap nodes publishes `trap == cty.EmptyObjectVal`.
- Locals that read a trap output resolve to an unknown value rather than erroring.

### US2 — `after` chains may mix trap and action steps

As the future `051d` Run Actor, I can resolve
`worker.after = [trap.human.review, action.github_pr.open, trap.timer.bake]` into ordered
`[]AfterStepSpec`s with verbatim kinds/indices, so a host chain can interleave actions and
traps.

**Acceptance**
- Worker, `dynamic_worker` instance, and merge hosts resolve mixed chains in declared order.
- Wrong kinds and address/kind mismatches are rejected with deterministic diagnostics.
- `EvalAfterStepConfig` accepts `step.Kind ∈ {"action","trap"}`.

### US3 — Evaluate a human trap step

As the future `051d` Run Actor, I can evaluate a human trap step's `prompt`, `bind_sha`, and
`artifacts` expressions against `caller` and earlier chain steps, so the decision card is
built from Apply-time state.

**Acceptance**
- `prompt` interpolates `caller.*` and earlier `action.*` / `trap.*` outputs.
- `bind_sha` is a known string or null; `artifacts` is a tuple/list of `{name,path}` objects
  (empty tuple when unset).
- The returned trap step object is wholly known and exposes only metadata for non-human
  traps.
- Earlier `trap` outputs are readable by later action steps and later trap steps; earlier
  `action` outputs remain readable by both.
- The parent `ctx.Variables` is never mutated.

## 4. Functional requirements

- **FR-1 Trap value synthesis**: `BuildEvalContext` synthesizes `trap.<type>.<name>` objects
  for every planned `Kind == "trap"` node from `plan.NodeSpec.Config`, publishing exactly the
  keys of `trapspec.TrapConfig.Value()` for the node's type (no `id`, no `*_expr`, no
  `pass_on`/`reworks`/`options`). Plan shape is known; every runtime leaf stays unknown, so
  locals over trap outputs evaluate to unknown instead of erroring.
- **FR-2 `for_each` variants**: instance nodes publish under
  `trap.<type>.<name>` as an object keyed by instance key, each instance carrying its own
  bracketed `address` (reusing `parseNodeAddress`/`insertBlockValue`/`mergeKindValues`).
- **FR-3 Trap steps in `after`**: `EvalAfterChain` accepts `trap` elements for `worker`,
  `dynamic_worker` (per instance), and `merge` hosts, preserving declared order and index.
- **FR-4 Caller + predecessor injection**: both action and trap steps are evaluated in a
  child context overriding only `caller`, `action`, and `trap`. Predecessors with
  `0 <= Step.Index < step.Index` are injected; an action predecessor patches the `action`
  root, a trap predecessor patches the `trap` root; the predecessor's `Step.Kind` must match
  the parsed address root.
- **FR-5 Human field evaluation**: for `human` traps, re-evaluate `prompt_expr`,
  `bind_sha_expr`, and `artifacts_expr` at Apply time (the plan-time values may be unknown
  because they used the caller placeholder), requiring a known non-empty prompt string, a
  known string-or-null `bind_sha`, and a wholly-known collection of `{name,path}` objects for
  `artifacts` (empty tuple when unset).
- **FR-6 Deterministic errors**: missing trap node, address/kind mismatch, out-of-order
  predecessor, blank/unknown prompt, and malformed artifacts produce deterministic messages
  (see `contracts/after-eval.md`). Non-human traps return metadata only in this slice.

## 5. Explicit non-goals

- **`051d`** Actor/timer/decision-card/chained rework runtime, `ARMED`/`WAITING_HUMAN`
  states, persistence, epoch fencing.
- **`052`** probe/github_pr expression evaluation (`input_expr`, `pr_number_expr`,
  `source_expr`) — those traps return metadata only here.
- Planner/spec changes (`051a`/`051b` are frozen read-only dependencies).
- Any `golden` capability re-implementation (no meta-attribute/for_each handling).

## 6. Clarifications

- **Where trap values come from**: `plan.Context()` only carries `var`, `local`, `path`.
  Trap values are therefore synthesized from `plan.NodeSpec` trap nodes, exactly as the
  existing `case "action"` branch synthesizes action values.
- **`github_pr.pr_number`**: publish the planned `pr_number` when present and not null
  (known or unknown); otherwise `cty.UnknownVal(cty.Number)`.
- **Action precedent omits `id`**: `buildActionValue` deliberately omits golden's `id`, so
  `buildTrapValue` does the same.
- **Article handling**: `findAfterNode` reports `is not an action block` / `is not a trap
  block` by substituting the step kind with the correct indefinite article.
- **Non-object after element**: the historical `must be an action block reference` wording is
  retained for the non-object case (trap elements are objects), matching `051b`.

## 7. Out-of-scope drift guard

`EvalAfterChain`/`EvalAfterStepConfig` exported signatures are unchanged; action-step output
semantics are byte-for-byte unchanged. No new dependencies; `go.mod`/`go.sum` untouched.
