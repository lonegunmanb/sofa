# Contract — published `trap` values

`golden` publishes each planned trap object at `trap.<type>.<name>` in `Config.EvalContext()`.
The block implements `golden.Valuable` (`Values() map[string]cty.Value`); it must never implement
`golden.SingleValueBlock` (`Value() cty.Value`), which would collapse addressing to
`trap.<name>`.

## 1. Contract keys

`kind` is `"trap"`; `type` and `name` come from the block labels; `address` is the golden block
address (equal to `trap.<type>.<name>`, including a `for_each` key when present).

### `human`

| Key | Type |
| --- | --- |
| `address` | known string |
| `kind` | `"trap"` |
| `type` | `"human"` |
| `name` | known string |
| `outcome` | unknown string |
| `feedback` | unknown string |

### `timer`

| Key | Type |
| --- | --- |
| `address`, `kind`, `type`, `name` | as above |
| `completed_at` | unknown string |

### `probe`

| Key | Type |
| --- | --- |
| `address`, `kind`, `type`, `name` | as above |
| `outcome` | unknown string |
| `summary` | unknown string |
| `payload` | `cty.DynamicVal` |

### `github_pr`

| Key | Type |
| --- | --- |
| `address`, `kind`, `type`, `name` | as above |
| `pr_number` | the decoded `pr_number` value (may be an unknown number) |
| `outcome` | unknown string |
| `state` | unknown string |
| `merge_commit_sha` | unknown string |
| `url` | unknown string |
| `branch` | unknown string |
| `commit_sha` | unknown string |

## 2. Golden `id`

`golden.baseConfig` merges `BaseValues()` (`{"id": <block address>}`) into every published block
object, so the eval-context object carries one extra key, `id`, beyond the contract keys above:

- `TrapConfig.Value()` exposes **exactly** the contract keys;
- `trap.<type>.<name>` exposes the contract keys **plus** `id == address`.

Tests assert both shapes with `requireValueKeys`.

## 3. Never published

`TimeoutRaw`, `PromptExpr`, `BindSHAExpr`, `ArtifactsExpr`, `InputExpr`, `SourceExpr`,
`PRNumberExpr`, `PassOn`, `Reworks`, `Options`, `EnvRefs`, `ChecksFailFast`, and every other
`TrapConfig` field are plan-time only. `internal/plan/display.go` additionally strips the six
`*_expr` keys from display payloads for node kind `trap`.
