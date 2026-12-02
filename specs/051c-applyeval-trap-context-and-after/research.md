# Research & decisions — Slice 051c

## R1. Where trap values must come from

`plan.Context()` carries only `var`, `local`, and `path`. The trap objects golden publishes
(`trap.<type>.<name>`) are therefore not available at Apply time from the plan context.
`BuildEvalContext` already synthesizes `action` values from `plan.NodeSpec{Kind:"action"}`
nodes, so trap values are synthesized the same way from `Kind:"trap"` nodes using the
`Config` produced by `encodeTrapConfig`. This avoids widening `internal/plan` or the planner.

## R2. Mirror `TrapConfig.Value()`, omit `id`

`051a`'s `TrapConfig.Value()` (frozen) emits exactly the contract keys; golden additionally
adds `id` when publishing through `BaseValues()`. `buildActionValue` deliberately omits `id`,
so `buildTrapValue` does the same. Tests compare the synthesized object against
`trapspec.TrapConfig{...}.Value()` to prevent drift.

## R3. Re-evaluate `*_expr` at Apply time

`051a` evaluates `prompt`, `bind_sha`, and `artifacts` with `actionspec.CallerPlaceholder()`,
so `prompt` may be unknown/placeholder at plan time. The `prompt_expr`/`bind_sha_expr`/
`artifacts_expr` strings are the only reliable Apply-time sources, so the evaluator parses
and evaluates them against the real child context. Stored values are used only as a fallback
when an expression is blank.

## R4. Generalize, do not duplicate, the tree patcher

`050a`'s `findActionNode`/`splitActionTree`/`patchActionTree` are action-specific but only by
a literal. They are parameterized by `kind` so both `action` and `trap` roots share one
implementation. This preserves the `050a` action path while satisfying `051c` without a
second copy.

## R5. Patch both roots for every step

Whether the step is an action or a trap, the child context exposes patched `action` **and**
`trap` roots containing only the host's earlier steps of the matching kind. This is required
by the blueprint example where a human trap prompt reads a preceding `action.*` output and a
later action reads a preceding `trap.*` output (`docs/stage5/051` §4).

## R6. Non-human traps return metadata only

`probe`/`github_pr` expression evaluation (`input_expr`, `pr_number_expr`, `source_expr`) is
owned by `052`, so `051c` returns only `address`/`kind`/`type`/`name` for them. This keeps
the slice minimal (anti-monolith) and avoids prematurely freezing `052` semantics.

## R7. Diagnostics and article correctness

`findAfterNode` must say "is not an action block" for action steps and "is not a trap block"
for trap steps. A small article helper avoids "an trap". Existing `050a` action messages are
kept byte-for-byte; only the element kind/address messages change to admit `trap`.

## R8. `github_pr.pr_number` normalization

`encodeTrapConfig` normalizes `cty.NilVal` to `cty.NullVal(cty.Number)`. At Apply time a
present, non-null planned number (known or unknown) is published as-is; a missing/null value
becomes `cty.UnknownVal(cty.Number)`, matching `TrapConfig.Value()` for the unset case.
