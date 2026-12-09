# Feature Spec 144 — Action & Poll-Trap `tolerations` Schema and Apply-Time Evaluation

Stage 9 Track E, Slice 144 (blueprint: `docs/stage9/144-action-and-trap-tolerations-schema-and-applyeval.md`).

## 1. Problem

Slice 143 introduced the worker-taint / toleration vocabulary (`internal/spec/taints.go`) and wired
`tolerations` into `worker`, `dynamic_worker` element objects, `serialized_worker` and `merge`.
Task-level blocks (`action` and polling `trap`) could not yet declare tolerations, so a run could not
steer an individual task onto a tainted worker pool (for example: keep an image build on
`os=linux` + `gpu` workers while everything else stays on generic workers).

Without this slice the taint vocabulary is unusable for task scheduling: `NodeActor`/`MergeActor`
(146) have nothing to read, `sofa.worker` claim requests can never carry `Tolerations`, and
`scheduled_worker` placement is limited to the coarse run-level declaration.

## 2. Goal

Allow an optional `tolerations` argument on:

* every `action` type — `tool`, `git_push`, `github_pr`;
* polling traps — `trap "probe"` and `trap "github_pr"`.

Reject it on `trap "human"` and `trap "timer"` (control-plane only, never scheduled onto a worker).
Export `tolerations` / `tolerations_expr` to `.sofaplan` for determinism and replay, and provide the
apply-time evaluators the runtime actor slice (146) will call.

## 3. User stories

### US1 — Static task-level toleration (P1)

As a workflow author I write

```hcl
action "git_push" "push_branch" {
  tolerations = ["os=linux", "gpu"]
}
```

and the plan records `tolerations = ["gpu", "os=linux"]` (normalised: sorted, deduplicated) together
with the verbatim `tolerations_expr` source text.

**Acceptance**: decoding succeeds for `tool`, `git_push` and `github_pr`; `Tolerations` is normalised
and `TolerationsExpr` preserves the expression text.

### US2 — Dynamic (caller/predecessor derived) toleration (P1)

As a workflow author I write

```hcl
tolerations = action.tool.decide_target.target_taints
```

or

```hcl
tolerations = jsondecode(caller.result).probe_tolerations
```

Because the value is not known at plan time, decoding must not fail and must not cache a partial
list: `Tolerations` stays empty and `TolerationsExpr` holds the source text. `applyeval` resolves it
at apply time.

**Acceptance**: `Tolerations` empty, `TolerationsExpr` non-empty, no error.

### US3 — Apply-time resolution (P1)

`applyeval.EvalAfterActionTolerations` / `EvalPollTrapTolerations` resolve the recorded expression in
the `caller` + predecessor + `each` context, validate tokens against the taint grammar, and return a
normalised list. An unknown or invalid token at apply time is a hard error (fail closed).

**Acceptance**: sorted/deduplicated result; invalid token raises an error mentioning `tolerations`.

### US4 — Traps that never schedule reject tolerations (P2)

`tolerations` on `trap "human"` / `trap "timer"` is a plan-time error:

```
unsupported argument "tolerations" in trap "human" block: human traps run on the control plane without scheduling onto a worker
```

**Acceptance**: exact message asserted; `probe` / `github_pr` accept the same argument.

### US5 — Tool input protection (P2)

A tool whose `config {}` block contains `tolerations` still fails the existing input-type check, but
the diagnostic now tells the author what to do:
`unsupported attribute "tolerations" (move tolerations to the top level of the action block)`.
A tool that genuinely declares a `tolerations` input keeps working unchanged.

**Acceptance**: hint present; tool-declared input unaffected.

### US6 — Documented contract (P2)

`docs/hcl-contract.md` documents the complete task-level `tolerations` contract (all declaration
levels, grammar, cap, subset admission rule, static vs deferred evaluation).

## 4. Functional requirements

* **FR-1** `ActionConfig` gains `Tolerations []string` and `TolerationsExpr string`, both deep-copied
  by `Clone()`.
* **FR-2** `tolerations` is a shared (all-types) action attribute and is decoded with the caller-bound
  child context so `caller.*` references do not fail.
* **FR-3** Action static token validation reuses `spec.EvalTolerationsValue(..., allowUnknown = true)`
  so partially-unknown values are deferred, not rejected.
* **FR-4** `TrapConfig` gains `Tolerations []string` and `TolerationsExpr string`, deep-copied by
  `Clone()`.
* **FR-5** `tolerations` is accepted on `probe` and `github_pr` and rejected on `human` / `timer` with
  the exact message in US4 (checked before the generic "known attribute not accepted" branch).
* **FR-6** `internal/planner/export.go` emits `tolerations` (list of strings) and `tolerations_expr`
  (string) for every action and trap config; the frozen trap key set test is extended accordingly.
* **FR-7** `applyeval` exposes
  `EvalAfterActionTolerations(baseCtx, planned, step, caller, predecessors) ([]string, error)` and
  `EvalPollTrapTolerations(...)` with identical semantics: empty `tolerations_expr` returns the static
  `tolerations`; otherwise evaluate strictly (`allowUnknown = false`) and normalise.
* **FR-8** `validateToolActionConfig` appends the "move tolerations to the top level" hint only for
  the attribute name `tolerations`; all other diagnostics are byte-identical.
* **FR-9** `docs/hcl-contract.md` gains a task-level `tolerations` section and per-block mentions.

## 5. Out of scope / forbidden zones

* No changes to `internal/actor/**` (including `internal/actor/gen/{merge,registry}` and its
  `types.go` DTOs) — slot lifecycle wiring is Slice 146.
* No changes to `internal/server/**`, `internal/cli/**`, `web/**`, `internal/mcp**`.
* Zero changes to `internal/third_party/wontonsched`, `ConfigActor`, `MCPEventJournalActor`, or any
  suspended Stage 7 Track A (`082`–`093`) IM type.
* No new taint grammar, no runtime scheduling behaviour, no slot leases, no `--taint` flags.

## 6. Acceptance criteria

1. `go test ./internal/action/spec/... ./internal/trap/spec/... ./internal/planner/... ./internal/applyeval/... -count=1` passes.
2. `go run ./scripts/check-go-quality.go` passes (gofmt, `go vet ./...`, full `go test ./... -count=1`).
3. `tolerations` is exported in `.sofaplan` for actions and polling traps and absent from
   `human`/`timer` traps (rejected at plan time).
4. Every error message quoted in this spec is asserted by a unit test.
