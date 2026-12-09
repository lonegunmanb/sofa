# Feature Specification — Slice 152: `arbitrator "duo_review" "<name>"` root block, registry and `.sofaplan` export

**Feature directory**: `specs/152-arbitrator-duo-review-root-block-and-schema/`
**Status**: Implemented by this slice
**Blueprint**: `docs/stage10/152-arbitrator-duo-review-root-block-and-schema.md` §1, §2, §3 (verbatim authority)
**Upstream**: `docs/stage10/README.md` (contract 1 / 2), `docs/stage10/qc-duo-review-arbitration-design.md` §3.1
**Follow-up slices**: 153 (`qc.arbitrator` binding + Plan-time heterogeneous validation + `diverge` export), 154 (`sofa_arbitrator_submit_opinion` + `EvaluateDuoReview`), 155–159 (container roles, expert execution, `DecisionKindArbitration`, UI)

## 1. Summary

Stage 10 introduces a top-level, pluggable arbitration surface so a `worker` QC can defer a
disputed `revise` verdict to two independent read-only experts:

```hcl
arbitrator "duo_review" "default" {
  trigger_after_round               = 2
  fresh_qc_after_arbitration        = true
  require_human_confirm_on_override = false

  expert1 {
    harness = harness.claude
    model   = "claude-opus-4-6"
  }

  expert2 {
    harness = harness.codex
    model   = "gpt-5.3-codex"
  }
}
```

This slice freezes **only** the declaration surface, its registry, and its plan snapshot. It
adds zero new Dapr Actors, touches zero scheduler code, and does not yet let any `worker`
reference the block (`qc.arbitrator` binding is slice 153).

## 2. User stories

### US1 — An arbitrator is a three-label addressed vertex

**As** a workflow author **I want** `arbitrator "<type>" "<name>" { ... }` **so that** an
arbitration protocol is addressed exactly like `action "<type>" "<name>"` and
`trap "<type>" "<name>"` without inventing a new addressing scheme.

**Acceptance**
- `ArbitratorBlock.AddressLength() == 3`; `arbitrator "duo_review" "default"` plans to a node
  whose `Kind` is `"arbitrator"` and whose `Address` is `arbitrator.duo_review.default`.
- The address stays a `policy`-free, side-effect-free declaration: it never owns a run node
  record and never gates `SUCCEEDED` (§6).
- `for_each`, `depends_on`, `precondition` and `dynamic` are served by `golden` natively; the
  block only whitelists them through `golden.MetaAttributeNames` / `golden.MetaNestedBlockNames`.
- An unregistered type label is rejected with exactly `unregistered arbitrator: <type>`.

### US2 — `duo_review` is the only registered protocol and requires both experts

**As** the plan engine **I want** a frozen `duo_review` schema **so that** a half-declared
arbitration can never reach the runtime.

**Acceptance**
- Registry contains exactly one entry, `duo_review`, in a stable order (`Types()`).
- `expert1 {}` and `expert2 {}` are each **required exactly once**; neither accepts labels.
- Top-level attributes are limited to `trigger_after_round`, `fresh_qc_after_arbitration`,
  `require_human_confirm_on_override`; `enabled` and `sandbox` are rejected like any other
  unknown argument, and `config` / `expert` nested blocks are rejected.
- Expert attributes are limited to the read-only session subset of §4.2; `sandbox` is rejected at
  both levels because experts always inherit the host worker's sandbox.

### US3 — Root singleton derivation for `harness` / `model_provider`

**As** a workflow author **I want** `expert1` / `expert2` to inherit the Root singleton
`harness` / `model_provider` **so that** a single-provider workflow needs no repetition, and
**as** a reviewer **I want** the injection to happen in the AST **so that** golden records a real
DAG dependency edge instead of relying on evaluation order.

**Acceptance**
- `harness` per expert: 0 harness blocks ⇒ error, exactly 1 ⇒ auto-bound, ≥2 with the attribute
  omitted ⇒ error; an explicit `harness = harness.<name>` always wins and skips injection.
- `model_provider` per expert: 0 ⇒ nothing inherited, exactly 1 ⇒ inherited, ≥2 with the
  attribute omitted ⇒ error, explicit `model_provider = null` ⇒ exempt (decoded as
  `ModelProviderSet == true` with a null value).
- Injection rewrites the **syntax and write** blocks of the omitted `expert1`/`expert2` so the
  exported `.sofaplan` and `sofa fmt` output both show the resolved reference.

### US4 — Lossless plan snapshot and skill packaging

**As** the runtime (156) **I want** the planned arbitrator carried through `.sofaplan` **so
that** the two experts can be launched from the snapshot alone.

**Acceptance**
- `plan.validNodeKinds` accepts `"arbitrator"`; `planner.ExportPlan` emits one node per planned
  instance with the complete, frozen config key set (§5).
- The snapshot survives `plan.Marshal`/`plan.Unmarshal` and `plan.SaveArchive`/`LoadArchive`
  with `RawEquals` fidelity.
- `plan.NormalizeSkillDirectories` rewrites `expert1.skill_directories` and
  `expert2.skill_directories` using the same classification as `worker.qc`: in-bundle
  `config/...` paths are require-checked, escaped/absolute directories are packed under
  `external_skills/<hash>`.

### US5 — Declarative, non-executable resource

**As** the run orchestrator **I want** `"arbitrator"` registered beside `"action"` / `"trap"`
in the declarative-resource whitelists **so that** a `worker` referencing
`arbitrator.duo_review.<name>` is not stuck in `PENDING` forever.

**Acceptance**
- `run_actor.go` lists `"arbitrator"` in `seedPlanNodesRecursive`, `reconcilePlanNodesLocked`,
  `exprBlockAddr` and `isLocalDepSucceeded` — nothing else changes in `RunActor`.
- A run whose plan contains an `arbitrator` block plus an `after` chain succeeds without ever
  creating a node record for the arbitrator and without requiring it to "complete".

## 3. Grammar (frozen)

```
arbitrator "<type>" "<name>" {
  trigger_after_round               = <positive integer>   # optional, default 2
  fresh_qc_after_arbitration        = <bool>               # optional, default true
  require_human_confirm_on_override = <bool>               # optional, default false
  for_each   = <expr>        # golden meta attribute
  depends_on = [...]         # golden meta attribute

  expert1 { ... }            # required, exactly one, no labels
  expert2 { ... }            # required, exactly one, no labels
  precondition { ... }       # golden meta nested block
  dynamic "expert1" { ... }  # golden meta block: expansion still obeys the at-most-one rule
}
```

`<type>` must be a registered arbitrator type (`duo_review`); `<name>` must be a safe label.

## 4. Attribute and nested-block allowlist

### 4.1 Outer attributes

| attribute | type | default | notes |
|-----------|------|---------|-------|
| `trigger_after_round` | number (whole) | `2` | must be `> 0` |
| `fresh_qc_after_arbitration` | bool | `true` | |
| `require_human_confirm_on_override` | bool | `false` | |
| `for_each`, `depends_on` | — | — | delegated to `golden.MetaAttributeNames` |

`enabled` and `sandbox` are explicitly forbidden and fall through to the unknown-argument
diagnostic.

### 4.2 `expert1` / `expert2` attributes

| attribute | type | required | notes |
|-----------|------|----------|-------|
| `harness` | harness block reference | no | omitted ⇒ Root singleton via `defaults.go`; `null` ⇒ explicit none |
| `model_provider` | model_provider block reference | no | omitted ⇒ Root singleton; explicit `null` exempt |
| `model` | string | **yes** | must be non-blank after `TrimSpace` |
| `profile` | string | no | |
| `reasoning_effort` | string | no | |
| `permission` | string | no | omitted ⇒ `approve_all`; any other value rejected |
| `tool_ids` | list(string) | no | every id must be a registered tool |
| `tool_call_quota` | map(number) | no | non-negative integers |
| `allowed_tools` | list(string) | no | non-empty ⇒ must include `sofa_arbitrator_submit_opinion` |
| `disallowed_tools` | list(string) | no | must not contain `sofa_arbitrator_submit_opinion` |
| `skill_directories` | list(string) | no | normalized/packaged by `plan/skills.go` |
| `skills` | list(string) | no | |
| `disabled_skills` | list(string) | no | |
| `retry` | nested block, 0..1 | no | `lifecycle_retries`, `model_call_retries`, `interval_seconds`, `max_interval_seconds`, `error_message_regex` |

`sandbox` is **not** in the allowlist; both `expert1 { sandbox = ... }` and
`arbitrator "duo_review" "x" { sandbox = ... }` fail.

Anti-self-lock: the protocol cannot terminate if the experts are denied
`sofa_arbitrator_submit_opinion`, so the plan fails when `allowed_tools` is non-empty and does
not wildcard/name it, or when `disallowed_tools` names or wildcards it.

## 5. `Value()` and plan-config contracts

The block implements `golden.Valuable` (`Values()`), **not** `golden.SingleValueBlock`.

Published value (`arbitrator.duo_review.<name>`):

```
object({ address = string, kind = string, type = string, name = string })
# address = "arbitrator.duo_review.<name>", kind = "arbitrator",
# type = "duo_review", name = "<name>"
```

Exported `.sofaplan` node config key set (frozen, follows the `action`/`trap` convention —
`kind`/`depends_on`/`for_each` live on `plan.NodeSpec`, not inside `Config`):

```
address, each, expert1, expert2, fresh_qc_after_arbitration, name,
require_human_confirm_on_override, trigger_after_round, type
```

`expert1` / `expert2` object keys:

```
allowed_tools, disallowed_tools, disabled_skills, harness, model, model_provider,
model_provider_set, permission, profile, reasoning_effort, retry, skill_directories,
skills, tool_call_quota, tool_ids
```

## 6. Error catalogue (exact messages)

| # | Condition | Diagnostic |
|---|-----------|------------|
| E1 | `arbitrator "duo_review" {}` | `Missing arbitrator block name` |
| E2 | `arbitrator "nope" "x" {}` | `unregistered arbitrator: nope` |
| E3 | unknown outer attribute (incl. `enabled`, `sandbox`) | `unsupported argument "<attr>" in arbitrator block` |
| E4 | unknown outer nested block (incl. `config`, `expert`) | `unsupported block type "<blk>" in arbitrator block` |
| E5 | `expert1 "x" {}` | `expert1 block does not accept labels` |
| E6 | only `expert1` (or only `expert2`) declared | `arbitrator "duo_review" "<name>" requires both expert1 and expert2 blocks` |
| E7 | two `expert1` (or two `expert2`) blocks | `arbitrator "duo_review" "<name>" allows at most one expert1 block` |
| E8 | unknown expert attribute (incl. `sandbox`) | `unsupported argument "<attr>" in expert1 block` |
| E9 | expert missing/blank `model` | `arbitrator "duo_review" "<name>" expert1 model is required` |
| E10 | `trigger_after_round <= 0` or non-integer | `arbitrator "duo_review" "<name>" trigger_after_round must be a positive integer` |

Additional (self-designed, style-consistent) diagnostics: unknown nested block inside an expert
(`unsupported block type %q in %s block`), `permission` other than `approve_all`, unregistered
`tool_id` (`... tool_id %q is not registered`), and the anti-self-lock messages.

## 7. Non-goals (explicitly out of scope)

- `qc.arbitrator` attribute, `qc.arbitrator_config` inlining, heterogeneous `(harness, model)`
  validation, `max_qc_negotiation_rounds` forcing and `diverge` export → slice 153.
- `sofa_arbitrator_submit_opinion`, `EvaluateDuoReview`, `RepairHint` stripping → slice 154.
- Expert container roles, plugin ports, concurrent execution, decision cards, UI → 155–159.
- Any change to `MergeActor`, `ProcessRegistryActor`, `NodeActor`, `MCPEventJournalActor`,
  `ConfigActor`, `internal/third_party/wontonsched`, `internal/session/*`,
  `internal/worker/*`, `internal/sandbox/*`, or `web/*`.
