# Contract — `action` `Value()` cty objects

**Slice**: 048a
**Authority**: `docs/stage5/048-two-label-addressing-and-action-schema.md` §3.2

An action block implements `golden.SingleValueBlock`, publishing one typed object under its
`Type()`. Downstream expressions such as `action.git_push.push.result` therefore type-check at
plan time. Every run-time-only attribute is `cty.UnknownVal(<type>)`.

## 1. Common conventions

- `kind` is always **known** and equals the action type label.
- `name` is always **known** and equals the block's name label.
- Every other attribute is unknown.
- `Value()` returns `cty.DynamicVal` when the block has not been planned yet (mirrors
  `MergeBlock.Value()`).

## 2. `tool`

Input references: `tool = <tool id>`; `result` type is the referenced tool's `OutputType`
when the id resolves at plan time (via the tool registry), otherwise
`cty.DynamicPseudoType`. Full tool input/output validation belongs to 048b.

`cty.Object`:

| attribute | type |
|-----------|------|
| `kind` | `cty.String` |
| `name` | `cty.String` |
| `tool_id` | `cty.String` |
| `result` | `OutputType` or `cty.DynamicPseudoType` |
| `artifact` | `cty.Map(cty.DynamicPseudoType)` |

Example value for `action "tool" "list_files" { tool = go_tool.list_files.id }`:

```go
cty.ObjectVal(map[string]cty.Value{
    "kind":     cty.StringVal("tool"),
    "name":     cty.StringVal("list_files"),
    "tool_id":  cty.UnknownVal(cty.String),
    "result":   cty.UnknownVal(outputType),          // or cty.DynamicVal
    "artifact": cty.UnknownVal(cty.Map(cty.DynamicPseudoType)),
})
```

**Type**: `object({kind=string, name=string, tool_id=string, result=<OutputType|dynamic>, artifact=map(dynamic)})`

## 3. `git_push`

`cty.Object`:

| attribute | type |
|-----------|------|
| `kind` | `cty.String` |
| `name` | `cty.String` |
| `from` | `cty.String` |
| `into` | `cty.String` |
| `ref` | `cty.String` |
| `commit_sha` | `cty.String` |
| `remote_ref` | `cty.String` |
| `pushed` | `cty.Bool` |

**Type**: `object({kind=string, name=string, from=string, into=string, ref=string, commit_sha=string, remote_ref=string, pushed=bool})`

## 4. `github_pr`

`cty.Object`:

| attribute | type |
|-----------|------|
| `kind` | `cty.String` |
| `name` | `cty.String` |
| `from` | `cty.String` |
| `into` | `cty.String` |
| `head_branch` | `cty.String` |
| `base_branch` | `cty.String` |
| `number` | `cty.Number` |
| `url` | `cty.String` |
| `draft` | `cty.Bool` |

**Type**: `object({kind=string, name=string, from=string, into=string, head_branch=string, base_branch=string, number=number, url=string, draft=bool})`

## 5. Assertions

`TestToolActionValueContract`, `TestGitPushValueContract` and `TestGitHubPRValueContract`
assert, per type:

1. `Value().Type().IsObjectType()` and that the attribute-type map equals the table above.
2. `kind` and `name` are known (`IsKnown()`), all other attributes are unknown.
3. `Value()` on an unplanned block returns `cty.DynamicVal`.
