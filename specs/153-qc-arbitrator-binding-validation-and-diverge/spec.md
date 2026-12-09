# Feature Specification — Slice 153: `qc.arbitrator` binding, Plan-time trio heterogeneity/no-negotiation validation, `applyeval` and `diverge` support

**Feature directory**: `specs/153-qc-arbitrator-binding-validation-and-diverge/`
**Status**: Implemented by this slice
**Blueprint**: `docs/stage10/153-qc-arbitrator-binding-validation-and-diverge.md` (verbatim authority)
**Upstream**: `docs/stage10/README.md`, `docs/stage10/qc-duo-review-arbitration-design.md` §3.2
**Depends on**: slice 152 (`internal/arbitrator/spec`)

## 1. Summary

Slice 152 froze the `arbitrator "duo_review" "<name>"` root block. This slice lets a `worker`
(and the single-element objects of `dynamic_worker` / `serialized_worker`) bind it through an
optional `qc.arbitrator` attribute and enforces five hard invariants at Plan time and again at
Apply time (including lazily expanded workers):

1. the value must be an `arbitrator` block reference;
2. worker ↔ QC negotiation is disabled: omitting `max_qc_negotiation_rounds` resolves it to
   `0`, an explicit `0` is accepted and an explicit value `> 0` is rejected;
3. `qc.criteria` must be non-empty;
4. `qc.max_qc_rounds >= arbitrator.trigger_after_round + 1`;
5. the resolved `(harness_name, model)` pairs of `qc`, `expert1` and `expert2` must be pairwise
   distinct.

The slice also exports `qc.arbitrator` plus an inlined `qc.arbitrator_config` snapshot into
`.sofaplan`, rewrites nested expert skill directories for remote workers, extends zero-trust
credential collection to both experts, teaches `applyeval`/`diverge` about the new binding, and
keeps every existing behaviour identical when `qc.arbitrator` is null or omitted.

## 2. User stories

### US1 — Bind an arbitrator from QC

**As** a workflow author **I want** `qc { arbitrator = arbitrator.duo_review.default }` **so
that** a disputed QC verdict can be escalated to two independent experts.

**Acceptance**
- `arbitrator` is an allowed `qc` attribute; omitting it or writing `null` leaves every existing
  default untouched (`max_qc_negotiation_rounds` stays `10`).
- A non-`arbitrator` reference (e.g. `worker.other`, `harness.local`) fails with
  `qc arbitrator must reference an arbitrator block`.
- The check inspects the evaluated `cty.Value` (`kind`/`address`), never AST root names, so
  `dynamic_worker` / `serialized_worker` leaf variables (`__sofa_leaf_N`) are never misreported.

### US2 — Negotiation is disabled automatically

**As** a workflow author **I want** negotiation disabled automatically when an arbitrator is
configured **so that** an escalated round can never loop forever.

**Acceptance**
- `max_qc_negotiation_rounds` omitted → effective value `0` (mutated by `ValidateQCArbitrator`).
- explicit `0` → accepted.
- explicit `> 0` → `qc max_qc_negotiation_rounds must be 0 or omitted when arbitrator is configured`.

### US3 — Round budget and criteria guards

**Acceptance**
- `qc.max_qc_rounds < trigger_after_round + 1` →
  `qc max_qc_rounds (%d) must be at least trigger_after_round + 1 (%d) when arbitrator is configured`.
- a `qc` with only gatekeepers (empty criteria) →
  `qc arbitrator requires non-empty qc criteria`.

### US4 — Three-way heterogeneity

**Acceptance**
- `expert1`/`expert2` are compared with the *resolved* QC `(harness_name, model)`; a `qc` that
  omits `harness`/`model` inherits the owning worker's effective values.
- equality is tested after `strings.TrimSpace` on the model.
- frozen messages: `qc arbitrator %q expert1 (%s, %s) must differ from qc (%s, %s)`,
  the `expert2` twin, and
  `qc arbitrator %q expert1 and expert2 must not use identical (harness, model): (%s, %s)`.

### US5 — Deferred workers and `.sofaplan`

**Acceptance**
- `writeDeferredQC` always emits `max_qc_negotiation_rounds_set` and never injects the default
  `10` when `arbitrator` is declared.
- `encodeWorkerConfig` exports `qc.arbitrator` (address reference) and `qc.arbitrator_config`
  (full inline snapshot with both experts) plus `max_qc_negotiation_rounds_set`.
- `internal/plan/skills.go` rewrites `qc.arbitrator_config.{expert1,expert2}.skill_directories`
  exactly like every other node-level skill directory.
- `applyeval` re-runs all five validations when a deferred worker/dynamic/serialized element is
  materialized.

### US6 — Zero-trust credentials and `diverge`

**Acceptance**
- `internal/actor/config/plan_refs.go` treats `arbitrator` as a three-segment root and collects
  each expert's `harness.env_refs`, `model_provider.api_key_ref`/`bearer_token_ref` and
  `tool_ids` from both the referenced node and the inline snapshot.
- `diverge` exposes `arbitrator` in `AvailableSymbols`/`self.qc`, exports the attribute losslessly
  and rejects overrides that would violate the five invariants (e.g. setting
  `max_qc_negotiation_rounds = 5`, or making `qc.model` equal `expert1.model`).

## 3. Non-goals / guardrails

- Zero new Dapr Actors; zero changes to `MergeActor`, `ProcessRegistryActor`,
  `MCPEventJournalActor`, `wontonsched`, `NodeActor`/`RunActor` beyond the 152 whitelist.
- No edits to `internal/session/*`, `internal/sandbox/*`, `internal/worker/runner/*`, `web/*`,
  or Stage 7 Track A (`082`–`093`).
- `qc.arbitrator == null` behaviour is byte-for-byte unchanged.
