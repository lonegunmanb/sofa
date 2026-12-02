# Contract — mixed `after` lists and `rework` validation

This contract freezes the `051b` `action` / `trap` `after` surface and the plan-time `rework`
routing rules. Diagnostics marked **frozen** are asserted verbatim by tests.

## 1. Accepted `after` value shapes

`after` is optional. When present and non-null it must evaluate to a list or tuple (an unknown-length
collection is preserved and deferred). `null` and omission both mean "no chain" and decode to
`cty.NilVal`; an empty list decodes to `cty.EmptyTupleVal`.

## 2. Element block references

Each known element must be an object carrying at least `kind` and `address`:

| `kind` | Accepted |
| --- | --- |
| `action` | yes |
| `trap` | yes |
| anything else (`worker`, `merge`, `source`, …) | no |
| non-object / null / unknown | rejected or deferred |

Validation delegates to `corespec.ValidateBlockReference(unmarked, kind, elementScope)` after the
kind membership check, so `address` must be the non-empty block address (`action.<type>.<name>` or
`trap.<type>.<name>`, optionally `[<key>]`).

## 3. Frozen diagnostics (`worker`, `dynamic_worker` workers elements, `merge`)

| Condition | Diagnostic |
| --- | --- |
| non-list/tuple | `<scope> after must be a list or tuple of action or trap block references, got <type>` |
| element not an object | `<scope> after element <i> must be an action block reference, got <type>` (unchanged; trap elements are objects, so this wording still applies) |
| missing/null/non-string `kind` | `<scope> after element <i> must be an action block reference (missing kind)` (unchanged) |
| wrong `kind` | `<scope> after element <i> must reference an action block, got kind "<kind>"; only action and trap block references are accepted` |
| empty address | `<scope> after element <i> reference address must be a non-empty string` (from `ValidateBlockReference`) |
| address kind mismatch | `<scope> after element <i> must reference a <kind> block (got "<other>")` |

The wrong-kind message keeps the historical `must reference an action block, got kind "<kind>"`
prefix because frozen action tests in `internal/planner/action_test.go`,
`internal/worker/spec/dynamic_test.go` and `internal/applyeval/after_test.go` assert it; the
trailing clause documents the new `trap` acceptance without weakening those assertions.

## 4. Planner ordering rules (R1) for both roots

Let `after = [step0, step1, …]`. For each known step `i` that is an `action` or `trap` block,
collect every runtime-output read inside that block (outer attributes, meta attributes and nested
blocks) of the form `<root>.<type>.<name>[.<attr>]` or `<root>.<type>.<name>[<key>][.<attr>]`
where `root` is `action` or `trap`. Then:

| Condition | Diagnostic |
| --- | --- |
| read block appears earlier | accepted |
| read block appears later at `j` | `<scope> after element <i> (<step>) reads <read> output, but <read> is declared later at position <j>; <read> must appear before position <i>` |
| read block is the step itself | `<scope> after element <i> (<step>) reads its own <read> output; runtime outputs are only readable by blocks listed before it in the same after list` |
| read block is not listed | `<scope> after element <i> (<step>) reads <read> output, but <read> is not listed in the same after list; add <read> before position <i>` |
| read block is undeclared | deferred to golden / 048e |

`<step>` and `<read>` are full addresses, so trap steps read naturally
(`worker "w" after element 0 (trap.human.review)`).

## 5. Outside-`after` ban (R2)

For every block other than `action` and `trap`, any read of an `action.*.*` or `trap.*.*` runtime
output outside `after` is rejected:

```
<scope> <path> reads <address> output outside after; action runtime outputs may only be read by an action listed later in the same after list
```

For a `trap.*` read the suffix is `trap runtime outputs may only be read by a block listed later in
the same after list`. `action` and `trap` blocks themselves are exempt because their outputs are
declared by the chain, not consumed by it (their reads are governed by R1).

## 6. Rework routing

`rework "<name>" { on = [...]; target = ...; max_reworks = 5 }` is decoded by 051a into
`ReworkConfig{Target: "caller" | "worker.<name>[<key>]", ...}`.

After `golden.BaseConfig.RunPlan()` succeeds (trap blocks decode during the golden plan walk), `c.validateTrapReworkChains()` inspects every host `after`
chain (`merge`, `worker`, `dynamic_worker` workers elements) and each mounted trap's reworks.

| Host | `Target == "caller"` (omitted or explicit) | explicit `worker.<name>` |
| --- | --- | --- |
| `merge.<name>` | **rejected** (frozen message below) | must exist and be a positive ancestor of the merge host |
| `worker.<name>` | allowed | must exist and be a positive ancestor of the worker host |
| `dynamic_worker.<name>` | allowed | must exist and be a positive ancestor of the dynamic_worker host |

Frozen diagnostics:

```
trap <trap-address> rework "<name>" is mounted on <host-address> and must declare an explicit target = worker.<name>; rework targets may only default to caller on worker or dynamic_worker hosts
```

```
trap <trap-address> rework "<name>": trap rework target <target> is not a positive ancestor of <host-address>: <cause>
```

`<cause>` is the unmodified `ValidateWorkerFallbackTargets` message, e.g.
`worker merge.integrate fallback target worker.impl is not a positive ancestor` or
`worker merge.integrate fallback target worker.impl does not exist`.

Ancestry is never re-implemented: `validateReworkTargetAncestor` calls
`c.ValidateWorkerFallbackTargets(hostAddress, []string{target})` and only wraps the error. The
generic dependency walk already covers `merge` hosts because `merge.upstream`/`merge.sources` are
ordinary positive traversals.
