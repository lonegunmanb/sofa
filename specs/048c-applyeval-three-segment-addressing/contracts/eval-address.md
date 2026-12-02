# Contract — Apply-time address parsing and `cty` publication

**Slice**: 048c
**Authority**: `docs/stage5/048-two-label-addressing-and-action-schema.md` §3.1;
048a `contracts/action-values.md`
**Package**: `internal/applyeval`

## 1. Grammar

```bnf
address        ::= kind "." remainder
remainder      ::= name_with_key                    (* two-segment *)
                 | type_label "." name_with_key     (* three-segment *)
name_with_key  ::= name [ "[" key "]" ]
kind           ::= ident
type_label     ::= ident
name           ::= ident
key            ::= <non-empty text without '[' or ']'>
```

Behavioral rules:

1. Split at the first `.`; the prefix is `kind`.
2. If the remainder contains `.`, the segment before the next `.` is `type_label`; the rest
   is `name`. Otherwise `type_label == ""`.
3. One trailing `[...]` on `name` yields `key` and `hasKey`.
4. Empty `kind`, empty `name`, an empty consumed `type_label`, or an empty `key` is
   invalid; the caller skips that node.

Examples:

| input | kind | type_label | name | key | hasKey |
|-------|------|------------|------|-----|--------|
| `sandbox.dev` | `sandbox` | `""` | `dev` | `""` | false |
| `worker.build[0]` | `worker` | `""` | `build` | `0` | true |
| `action.tool.list_files` | `action` | `tool` | `list_files` | `""` | false |
| `action.tool.list_files[a]` | `action` | `tool` | `list_files` | `a` | true |
| `action.github_pr.upsert_pr` | `action` | `github_pr` | `upsert_pr` | `""` | false |

## 2. Publication invariant (golden isomorphism)

Let `V(kind, type, name)` denote what `golden` publishes from `Values()` at
`<kind>.<type>.<name>` (or `[<key>]`). `BuildEvalContext` MUST produce exactly:

```
vars[kind] = ObjectVal{
  name: V(kind, "", name)                                   // two-segment direct
}
vars[kind] = ObjectVal{
  name: ObjectVal{ key: V(kind, "", name, key), … }         // two-segment indexed
}
vars[kind] = ObjectVal{
  type: ObjectVal{ name: V(kind, type, name) }              // three-segment direct
}
vars[kind] = ObjectVal{
  type: ObjectVal{
    name: ObjectVal{ key: V(kind, type, name, key), … }     // three-segment indexed
  }
}
```

The internal type label `""` MUST NOT be published as an attribute. No synthetic
`""` attribute may appear at any nesting level.

## 3. Merge semantics

- Direct and indexed values are merged at the **name** level: an indexed instance set for a
  name replaces the direct value for that same name.
- An indexed name with zero keys publishes `cty.EmptyObjectVal`.
- A kind with no entries publishes `cty.EmptyObjectVal`.
- Type labels are independent; an indexed-only type label still publishes an object.

## 4. Backward compatibility

For every two-segment kind the published shape is byte-for-byte identical to the previous
implementation:

- `vars["sandbox"]["dev"]` still resolves to the sandbox object.
- `vars["worker"]["build"]["0"]` still resolves for `worker.build[0]`.
- No new attribute is added to any two-segment value.

## 5. `action` kind

- `action` is appended at the end of the ordered kind list; `trap` is not present.
- `vars["action"]` is `cty.EmptyObjectVal` when no action nodes exist.
- Action values derive only from `plan.NodeSpec` (`Address`, `Config`); `RuntimeState` is
  not consulted.
- Action nodes are marked completed because their published object is plan-known.
- Field typing is frozen by 048a `contracts/action-values.md`:

| type | fields |
|------|--------|
| `tool` | `address`, `kind="action"`, `type`, `name` (known); `result = cty.DynamicVal` |
| `git_push` | base + `url`, `ref`, `commit_sha` unknown strings |
| `github_pr` | base + `pr_number` unknown number, `pr_url`, `head_branch`, `base_branch`, `head_sha` unknown strings |

## 6. Test mapping

| test | asserts |
|------|---------|
| `TestParseNodeAddressThreeSegments` | three-segment parse → `action`/`tool`/`list_files`, no key |
| `TestParseNodeAddressThreeSegmentsForEachKey` | `action.tool.list_files[a]` → key `a` |
| `TestParseNodeAddressTwoSegmentUnchanged` | `sandbox.dev` and `worker.build[0]` unchanged |
| `TestBuildEvalContextNestsActionByTypeAndName` | `vars["action"]["github_pr"]["upsert_pr"]` object + unknown `pr_number` |
| `TestBuildEvalContextActionForEachIndexed` | `vars["action"]["tool"]["scan"]["a"]` exists |
| `TestBuildEvalContextTwoSegmentKindsStillFlat` | `vars["sandbox"]["dev"]` regression |
| `TestBuildEvalContextActionKindEmpty` | `vars["action"] == cty.EmptyObjectVal` |
| `TestActionValueShapeMatchesGoldenValues` | kind → type → name → instance nesting is isomorphic to golden `Values()` |
