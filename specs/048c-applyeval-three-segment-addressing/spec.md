# Feature Specification — Slice 048c: `applyeval` three-segment addressing

**Feature directory**: `specs/048c-applyeval-three-segment-addressing/`
**Status**: Implemented by this slice
**Blueprint**: `docs/stage5/048-two-label-addressing-and-action-schema.md` §3.1, §4 (verbatim authority)
**Parent slice**: 048a (frozen `action.<type>.<name>` addresses and per-type `Values()` shapes)

## 1. Summary

`golden` renders a two-label block as the canonical address
`<kind>.<type>.<name>` (or `<kind>.<type>.<name>[<key>]` under `for_each`). Slice 048a
introduced the first such block family, `action "<type>" "<name>"`, with
`AddressLength() == 3`.

`internal/applyeval` still assumed every plan node address had exactly two segments
(`<kind>.<name>`), so it flattened `action.tool.list_files` into a single map key. This
slice generalizes node-address parsing and `cty` insertion so the Apply-time variable tree
is **structurally isomorphic** to the tree `golden` publishes through `Values()`:

```
action.<type>.<name>            → vars["action"][<type>][<name>]
action.<type>.<name>[<key>]     → vars["action"][<type>][<name>][<key>]
<kind>.<name>                   → vars[<kind>][<name>]              (unchanged)
<kind>.<name>[<key>]            → vars[<kind>][<name>][<key>]      (unchanged)
```

The slice is strictly scoped to `internal/applyeval/context.go` (plus tests and these
artifacts). Runtime action results (`RuntimeState`) belong to slice 049; `trap` belongs to
Stage 8; `internal/plan`, `internal/planner`, `internal/action/spec`, and `internal/actor`
are untouched.

## 2. User stories

### US1 — `action` values resolve through three-segment addressing

**As** an Apply-time evaluator **I want** `vars["action"]["<type>"]["<name>"]` to resolve
to the planned action object **so that** downstream expressions such as
`action.github_pr.upsert_pr.pr_number` type-check and evaluate exactly as they do inside
`golden` at plan time.

Acceptance:
- A planned node addressed `action.github_pr.upsert_pr` publishes
  `vars["action"]` → object with attribute `github_pr` → object with attribute
  `upsert_pr` → the action object.
- `vars["action"]["github_pr"]` is an object, **not** a flat map keyed by
  `github_pr.upsert_pr`.
- The action object contains the known fields `address`, `kind`, `type`, `name` and the
  per-type plan-known unknown leaves frozen by 048a `contracts/action-values.md`.

### US2 — `for_each` action instances nest one level deeper

**As** an Apply-time evaluator **I want** indexed action instances published as
`vars["action"]["<type>"]["<name>"]["<key>"]` **so that** `for_each` key selection behaves
identically to every other indexed block kind.

Acceptance:
- Nodes `action.tool.scan[a]` and `action.tool.scan[b]` produce
  `vars["action"]["tool"]["scan"]["a"]` and `["b"]`, each an object.
- Indexed instances override a same-named direct instance exactly as the existing
  two-segment merge does.
- An empty instance set still yields `cty.EmptyObjectVal` for that name.

### US3 — Two-segment kinds are byte-for-byte unchanged

**As** an existing consumer of the Apply-time context **I want** `sandbox.dev`,
`worker.build[0]`, `source.project`, etc. to keep their current shapes **so that** this
slice introduces no observable regression.

Acceptance:
- `vars["sandbox"]["dev"]` still resolves; no synthetic `""` type level appears.
- `vars["worker"]["build"]["0"]` still resolves for `worker.build[0]`.
- The existing `internal/applyeval` test suite passes unchanged.

### US4 — `action` is a first-class eval-context kind

**As** an Apply-time evaluator **I want** `action` added to the ordered kind set with
plan-derived values **so that** `vars["action"]` is always defined (empty object when no
action nodes exist).

Acceptance:
- `vars["action"]` is `cty.EmptyObjectVal` when the plan has no action nodes.
- Action values derive **only** from `plan.NodeSpec` (`Address` + `Config`), never from
  `RuntimeState`.
- Action nodes are treated as completed for the purpose of local evaluation, because the
  published object is a plan-known description.

## 3. Address grammar (frozen)

```bnf
address        ::= kind "." remainder
remainder      ::= name_with_key                     (* two-segment *)
                 | type_label "." name_with_key      (* three-segment *)
name_with_key  ::= name [ "[" key "]" ]
kind           ::= ident
type_label     ::= ident
name           ::= ident
key            ::= <non-empty text without '[' or ']'>
```

Parsing rules:

1. Split at the **first** `.`; the prefix is `kind`. A missing or empty `kind` is invalid.
2. If the remainder contains a `.`, the segment before the next `.` is `type_label` and the
   rest (which may itself contain dots) is `name`. Otherwise `type_label == ""` and the
   whole remainder is `name`.
3. A single trailing `[...]` on `name` yields `key` + `hasKey`; the bracket group is
   stripped from `name`.
4. Empty `kind`, empty `type_label` when a dot separator was consumed, empty `name`, or an
   empty `key` makes the address invalid; callers skip invalid nodes.

Examples:

| address | kind | type_label | name | key | hasKey |
|---|---|---|---|---|---|
| `sandbox.dev` | `sandbox` | `""` | `dev` | `""` | false |
| `worker.build[0]` | `worker` | `""` | `build` | `0` | true |
| `action.tool.list_files` | `action` | `tool` | `list_files` | `""` | false |
| `action.tool.list_files[a]` | `action` | `tool` | `list_files` | `a` | true |
| `action.github_pr.upsert_pr` | `action` | `github_pr` | `upsert_pr` | `""` | false |

## 4. Published `cty` shapes (frozen)

| case | `vars[<kind>]` subtree |
|------|------------------------|
| two-segment direct | `cty.ObjectVal{ <name>: val }` |
| two-segment indexed | `cty.ObjectVal{ <name>: cty.ObjectVal{ <key>: val, … } }` |
| three-segment direct | `cty.ObjectVal{ <type_label>: cty.ObjectVal{ <name>: val } }` |
| three-segment indexed | `cty.ObjectVal{ <type_label>: cty.ObjectVal{ <name>: cty.ObjectVal{ <key>: val, … } } }` |
| kind with no nodes | `cty.EmptyObjectVal` |

The `""` type label is an internal merge key only and MUST NOT appear as an attribute in
any published object.

## 5. Per-type action value typing

Derived exclusively from `plan.NodeSpec.Config`:

| type | known fields | unknown fields and static types |
|------|--------------|---------------------------------|
| `tool` | `address`, `kind="action"`, `type`, `name` | `result = cty.DynamicVal` |
| `git_push` | same | `url`, `ref`, `commit_sha` = `cty.UnknownVal(cty.String)` |
| `github_pr` | same | `pr_number = cty.UnknownVal(cty.Number)`; `pr_url`, `head_branch`, `base_branch`, `head_sha` = `cty.UnknownVal(cty.String)` |
| any other label | same | none (base object only) |

`type` is read from `Config["type"]`; when absent it falls back to the parsed type label.
`name` falls back to `nodeSimpleName`, which returns the last name segment of a
three-segment address.

## 6. Ordered kind list (frozen)

```
source, preserve, sandbox, harness, model_provider, mcp_server,
go_tool, external_tool, worker, dynamic_worker, merge, module, action
```

`action` is appended at the end. `trap` is deliberately absent until Stage 8.

## 7. Non-goals

- No runtime action results (`RuntimeState` unchanged; 049 owns them).
- No tool `OutputType` resolution (048b/049); `result` stays `cty.DynamicVal`.
- No `trap` support.
- No changes to `internal/plan`, `internal/planner`, `internal/action/spec`, or
  `internal/actor`.

## 8. Acceptance tests

See `tasks.md` Phase 2. All tests live in `internal/applyeval/eval_test.go` and use only
the existing helpers plus `plan.New` for hand-built plans (pure Tier 1).
