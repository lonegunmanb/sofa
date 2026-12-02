# Data Model — Slice 048c

## 1. `nodeAddress`

```go
type nodeAddress struct {
    kind      string // "action", "sandbox", "worker", …
    typeLabel string // "" for two-segment addresses, "<type>" for three-segment
    name      string // last name segment (key suffix stripped)
    key       string // for_each instance key, "" when hasKey is false
    hasKey    bool
}
```

Invariants:

- `kind != ""` and `name != ""` for a valid address.
- `typeLabel != ""` implies the original address contained at least two dots.
- `hasKey` implies `key != ""`; the key text is stored verbatim (golden's
  `worker.build[0]` → `"0"`).
- `key` never appears inside `name` after parsing.

## 2. Insertion maps

```go
byKind        map[string]map[string]map[string]cty.Value
// kind → typeLabel → name → direct value

indexedByKind map[string]map[string]map[string]map[string]cty.Value
// kind → typeLabel → name → key → instance value
```

- Two-segment nodes always use `typeLabel == ""`.
- Three-segment nodes always use a non-empty `typeLabel`.
- `typeLabel == ""` is an internal fold key; it never appears in a published object.

## 3. Published shapes per case

### 3.1 Direct, two-segment (`sandbox.dev`)

```go
cty.ObjectVal(map[string]cty.Value{
    "dev": <sandbox object>,
})
```

### 3.2 Indexed, two-segment (`worker.build[0]`)

```go
cty.ObjectVal(map[string]cty.Value{
    "build": cty.ObjectVal(map[string]cty.Value{
        "0": <worker object>,
    }),
})
```

### 3.3 Direct, three-segment (`action.github_pr.upsert_pr`)

```go
cty.ObjectVal(map[string]cty.Value{
    "github_pr": cty.ObjectVal(map[string]cty.Value{
        "upsert_pr": cty.ObjectVal(map[string]cty.Value{
            "address":     cty.StringVal("action.github_pr.upsert_pr"),
            "kind":        cty.StringVal("action"),
            "type":        cty.StringVal("github_pr"),
            "name":        cty.StringVal("upsert_pr"),
            "pr_number":   cty.UnknownVal(cty.Number),
            "pr_url":      cty.UnknownVal(cty.String),
            "head_branch": cty.UnknownVal(cty.String),
            "base_branch": cty.UnknownVal(cty.String),
            "head_sha":    cty.UnknownVal(cty.String),
        }),
    }),
})
```

### 3.4 Indexed, three-segment (`action.tool.scan[a]`)

```go
cty.ObjectVal(map[string]cty.Value{
    "tool": cty.ObjectVal(map[string]cty.Value{
        "scan": cty.ObjectVal(map[string]cty.Value{
            "a": <tool action object>,
        }),
    }),
})
```

## 4. Action value fields (plan-known)

| field | type | known | source |
|-------|------|-------|--------|
| `address` | `cty.String` | yes | `node.Address` |
| `kind` | `cty.String` | yes | literal `"action"` |
| `type` | `cty.String` | yes | `Config["type"]`, else parsed type label |
| `name` | `cty.String` | yes | `Config["name"]`, else `nodeSimpleName` |

Per type:

| type | extra fields |
|------|--------------|
| `tool` | `result`: `cty.DynamicVal` |
| `git_push` | `url`, `ref`, `commit_sha`: `cty.UnknownVal(cty.String)` |
| `github_pr` | `pr_number`: `cty.UnknownVal(cty.Number)`; `pr_url`, `head_branch`, `base_branch`, `head_sha`: `cty.UnknownVal(cty.String)` |

## 5. Ordered kind list

```
["source", "preserve", "sandbox", "harness", "model_provider", "mcp_server",
 "go_tool", "external_tool", "worker", "dynamic_worker", "merge", "module", "action"]
```

Each kind is always present in `vars`; kinds with no nodes publish `cty.EmptyObjectVal`.
