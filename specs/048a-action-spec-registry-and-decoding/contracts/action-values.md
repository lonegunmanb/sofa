# Contract — `action` published cty objects

**Slice**: 048a
**Authority**: `docs/stage5/048-two-label-addressing-and-action-schema.md` §3.2

An `action "<type>" "<name>"` block has a three-segment address, so it implements
`golden.Valuable` (`Values() map[string]cty.Value`) instead of `golden.SingleValueBlock`.
Golden keys the returned attribute map by `Type()` (the `<type>` label) and `Name()` (the
`<name>` label) and merges in `BaseValues()` (`id`), so the published evaluation tree is
exactly

```
action.<type>.<name>            → Values() ∪ { id }
action.<type>.<name>[<key>]     → same object per `for_each` key
```

Downstream expressions such as `action.git_push.push.commit_sha` therefore type-check at plan
time. Every run-time-only attribute is unknown with a concrete static type.

## 1. Common conventions

- `address` is always **known** and equals `<kind>.<type>.<name>` (with the `[<key>]` suffix
  for `for_each`).
- `kind` is always **known** and equals `"action"`.
- `type` is always **known** and equals the block type label (`tool` / `git_push` /
  `github_pr`).
- `name` is always **known** and equals the block name label.
- Every other attribute is unknown during plan.
- `Values()` returns `nil` while the block has not been planned; golden then publishes no
  attributes for it.
- `id` is added by golden (`BaseValues()`), not by `Values()`.

## 2. `tool`

`tool = <tool id>`; `result` is the referenced tool's `OutputType` when the id resolves at
plan time, otherwise `cty.DynamicPseudoType`. Slice 048a always publishes `cty.DynamicVal`;
resolving `OutputType` and full tool input/output validation belongs to 048b.

```go
cty.ObjectVal(map[string]cty.Value{
    "address": cty.StringVal("action.tool.list_files"),
    "kind":    cty.StringVal("action"),
    "type":    cty.StringVal("tool"),
    "name":    cty.StringVal("list_files"),
    "result":  cty.DynamicVal,
})
```

**Type**: `object({address=string, kind=string, type=string, name=string, result=dynamic})`
(plus golden's `id=string`).

## 3. `git_push`

```go
cty.ObjectVal(map[string]cty.Value{
    "address":    cty.StringVal("action.git_push.push"),
    "kind":       cty.StringVal("action"),
    "type":       cty.StringVal("git_push"),
    "name":       cty.StringVal("push"),
    "url":        cty.UnknownVal(cty.String),
    "ref":        cty.UnknownVal(cty.String),
    "commit_sha": cty.UnknownVal(cty.String),
})
```

**Type**: `object({address=string, kind=string, type=string, name=string, url=string, ref=string, commit_sha=string})`
(plus golden's `id=string`).

`from` / `into` / `force_with_lease` are runtime inputs declared in `config {}` and are not
part of the published object (see `docs/stage5/049-*.md`).

## 4. `github_pr`

```go
cty.ObjectVal(map[string]cty.Value{
    "address":     cty.StringVal("action.github_pr.open"),
    "kind":        cty.StringVal("action"),
    "type":        cty.StringVal("github_pr"),
    "name":        cty.StringVal("open"),
    "pr_number":   cty.UnknownVal(cty.Number),
    "pr_url":      cty.UnknownVal(cty.String),
    "head_branch": cty.UnknownVal(cty.String),
    "base_branch": cty.UnknownVal(cty.String),
    "head_sha":    cty.UnknownVal(cty.String),
})
```

**Type**: `object({address=string, kind=string, type=string, name=string, pr_number=number, pr_url=string, head_branch=string, base_branch=string, head_sha=string})`
(plus golden's `id=string`).

## 5. Assertions

`TestToolActionValueContract`, `TestGitPushValueContract`, `TestGitHubPRValueContract` and
`TestActionAllThreeTypesPlanTogether` assert, per type:

1. The value resolves through `EvalContext().Variables["action"].GetAttr(<type>).GetAttr(<name>)`.
2. The attribute-type map equals the table above plus golden's `id`.
3. `address`, `kind`, `type` and `name` are known; every other attribute is unknown and keeps
   its declared static type (`pr_number` is `cty.Number`).
4. `for_each` publishes `action.<type>.<name>[<key>]` (asserted by
   `TestActionAcceptsGoldenMetaBlocks` and `TestPlanActionForEachIndexAddress`).
