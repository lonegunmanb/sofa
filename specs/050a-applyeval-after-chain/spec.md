# Feature Spec — Slice 050a: `internal/applyeval` host `after`-chain evaluator (pure core)

**Slice**: `050a-applyeval-after-chain`
**Parent blueprint**: `docs/stage5/050-after-action-chain-in-worker-and-merge.md` §2/§3(2.1,2.3)/§4
**Status**: Implemented (core-only)

## 1. Purpose

Provide the pure-core evaluation layer of Stage 5 Slice `050`: resolve the ordered
`after = [...]` chain of a `worker`, a `dynamic_worker` instance, or a `merge` host
against the latest `hcl.EvalContext`, and evaluate a single `action` step's `config {}`
body with a real `caller` object and the host instance's already-completed predecessor
outputs injected.

This slice intentionally stops at pure functions in `internal/applyeval`. It does **not**
wire the chain into any Actor, daemon, server, or planner; persistence, epoch fencing,
pause/resume, dispatch and UI are owned by `050b`/`050c`.

## 2. Mandatory reading (cited)

- `AGENTS.md` §2 (anti-monolith sizing), §3 (Spec-First, no spec/no code), §4 (mandatory
  TDD, Tier 1/Tier 2), §5 (tech stack, never re-implement `golden`).
- `.specify/memory/constitution.md` Principles I (Spec-First), II (strict TDD), III (pure
  core & real-dependency boundaries), IV (runtime enforcement), VI (research-first &
  surgical sizing).
- `docs/stage5/README.md` and `docs/stage5/050-after-action-chain-in-worker-and-merge.md`
  §2 (deliverables name `internal/applyeval/{after.go,after_test.go}`), §3.2 sub-steps 1
  and 3, §4 test bullet 1.
- `docs/hcl-contract.md` §7 (frozen `after` semantics: list/tuple of action references,
  indexed `action.<type>.<name>[<key>]`, strict serial execution, no outputs before the
  step runs).
- `docs/stage5/051-trap-schema-and-human-timer-traps.md` §2 (later `kind = "trap"`), so
  `AfterStepSpec.Kind` is preserved verbatim.
- `specs/048e-worker-and-merge-after-schema/{spec.md,data-model.md,contracts/after-list.md}`
  (the normalized `after` this slice consumes).
- `specs/048c-applyeval-three-segment-addressing/{spec.md,contracts/eval-address.md}`
  (`action.<type>.<name>` nesting and `[<key>]` instance shape).
- Reused existing code: `internal/applyeval/context.go` (`parseNodeAddress`,
  `insertBlockValue`, `mergeKindValues`, `buildWorkerArtifactsObject`,
  `dynamicWorkerElementByName`, `hasAttr`, `readStringAttr`, `readBoolAttr`,
  `nodeSimpleName`, `ArtifactRuntimeState`, `WorkerRuntimeResult`, `MergeRuntimeResult`),
  `internal/action/spec/schema.go` (`ConfigExpr`, `CallerPlaceholder` shape),
  `internal/planner/export.go` (`action` exports `type`/`name`/`config_expr`/`has_config`;
  `worker`/`merge` export `after`; `dynamic_worker` exports raw `workers`),
  `internal/planner/action_after.go` (plan-time R1/R2 ordering is already validated).

## 3. User stories

### US1 — Ordered/conditional `after` chain resolution

As the Run Actor (a future `050b` consumer), I can resolve a host's `after` list into an
ordered `[]AfterStepSpec`, re-evaluating a conditional raw expression, so that the chain
runs strictly in declared order for `worker`, every `dynamic_worker` instance, and
`merge`.

**Acceptance**
- Given `after = var.push ? [action.tool.notify, action.github_pr.open] : []` and
  `var.push = true`, when `EvalAfterChain` runs, then it returns two specs with
  `Index` 0/1 and the addresses in the declared (non-sorted) order.
- Given the same plan with `var.push = false`, then the result is empty and no error.
- Given a stored worker/merge `after` tuple, then the specs carry the same order and
  index.
- Given `dynamic_worker` with `Instance = "blue"`, then only that element's `after`
  resolves; `Instance = "green"` yields its own (possibly empty) chain.
- Given an absent or `cty.EmptyTupleVal` `after`, then the result is empty, no error.

### US2 — Real host `caller` injection

As an action step, I can read `caller.kind/name/url/work_branch/commit_sha/result` and
`caller.artifact.<name>`, so that it operates on the real host instance state rather
than the plan-time placeholder.

**Acceptance**
- Given `CallerState`, `CallerValue` yields a plain object with exactly the seven
  attributes, `result` null when unset, and `artifact` as an object (empty object when
  no artifacts).
- `WorkerCaller`/`MergeCaller` name the node; `DynamicWorkerCaller` names the
  **instance**, not the node, and prefers the element's `source_url`.

### US3 — Same-chain predecessor output injection with per-host isolation

As an action step, I can read `action.<type>.<name>` outputs of earlier steps in my own
host's chain, so that step N can chain from step N-1 without ever observing another
host's outputs.

**Acceptance**
- Given predecessor `action.github_pr.open` output and a `tool.notify` config
  `path = action.github_pr.open.pr_url`, then `EvalAfterStepConfig` returns the
  predecessor's URL and a wholly-known object.
- Given two hosts evaluate the same notify config with distinct predecessor outputs, then
  each sees only its own URL.
- Given no predecessors, then reading an action output is not wholly known and errors
  with the isolation message.
- The parent `ctx.Variables["action"]` is never mutated, so a re-evaluation still sees
  the original unknown values.

## 4. Functional requirements

- **FR-001** `EvalAfterChain` validates a non-nil context and rejects any host kind other
  than `worker`/`dynamic_worker`/`merge`.
- **FR-002** `EvalAfterChain` prefers a non-blank `AfterHost.AfterExpr` raw expression,
  parsed and evaluated against `ctx`; otherwise it reads the decoded stored value.
- **FR-003** Stored `after` is read from `worker`/`merge` config, and from the named
  `dynamic_worker` workers element (requiring a non-blank instance).
- **FR-004** `after` is normalized: absent/null → empty; unknown whole value → error;
  non-list/tuple → error; empty → empty; slice order and index are preserved.
- **FR-005** Each element must yield a known `kind == "action"` and a valid three-segment
  `action.<type>.<name>([key])` address. `Kind`/`Address`/`Index` are preserved verbatim
  for a future `trap` kind (only `action` is admitted today).
- **FR-006** `CallerValue` always emits `kind`, `name`, `url`, `work_branch`,
  `commit_sha`, `result`, `artifact` as a plain object, with `result` null when unset and
  `artifact` an object (empty when none).
- **FR-007** `WorkerCaller`/`DynamicWorkerCaller`/`MergeCaller` build host state from
  runtime results; dynamic instances are named by element name.
- **FR-008** `EvalAfterStepConfig` validates context/plan/step kind, finds the exact
  action node, returns `cty.EmptyObjectVal` when there is no `config {}` or a blank body.
- **FR-009** `EvalAfterStepConfig` evaluates the config in a child context that overrides
  only `caller` and `action`, injecting only predecessors with `0 <= Index < step.Index`;
  the parent context is never mutated.
- **FR-010** The evaluated config must be a wholly-known object; otherwise a clear error
  is returned. All diagnostics use the verbatim wordings in
  `contracts/after-eval.md`.

## 5. Clarifications

- **`AfterExpr` override trade-off**: the plan stores only the decoded `after` value, not
  the raw expression. A conditional `after` therefore cannot be re-decided from the plan
  alone when the controlling variable changes at apply time. `AfterHost.AfterExpr` is an
  optional caller-supplied raw expression that is preferred over the decoded value; when
  absent the decoded value is authoritative. This keeps the API plan-agnostic without
  widening `050a` into the planner.
- **`map(string)` after elements**: HCL type unification collapses a conditional that
  mixes different action object types into `map(string)`. `EvalAfterChain` reads
  `kind`/`address` from either an object or a map element; known string attributes
  survive the conversion. Covered by
  `TestEvalAfterChainConditionalExpansion` and the explicit
  `TestEvalAfterChainNormalizesMapStringElements`.
- **Indexed references**: `action.<type>.<name>[<key>]` entries resolve to a spec
  carrying the bracketed address, and an indexed predecessor is injected only under its
  own `[<key>]` instance (`TestEvalAfterChainResolvesIndexedAddress`,
  `TestEvalAfterStepConfigInjectsIndexedPredecessor`). Sibling instance keys stay
  unknown.
- **`Instance` on `worker`/`merge`** is ignored (documented, harmless).

## 6. Non-goals

- `050b`: runtime `AfterChainState` state machine, cursor persistence, `ExecuteAction`
  dispatch, epoch fencing, pause/resume, DB records.
- `050c`: REST node-detail `after_steps`, dashboard/UI.
- Plan-time `after` ordering validation (already owned by `048e`/`internal/planner`).
- Persisting the raw `after` expression in the plan.
- Any `trap` evaluation (Stage 8 `051`), beyond preserving `Kind` for it.
