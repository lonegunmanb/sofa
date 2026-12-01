# Contract — `action` block HCL surface and diagnostics

**Slice**: 048a
**Authority**: `docs/stage5/048-two-label-addressing-and-action-schema.md` §1.2, §2, §4

## 1. Surface

```
action "<type>" "<name>" {
  timeout    = "<duration>"
  env_refs   = { <ENVNAME> = "<ENVNAME>" }
  tool       = "<tool id>"        # type "tool" only, required there
  sandbox    = "<sandbox ref>"    # type "tool" only
  for_each   = <expr>             # golden meta
  depends_on = [<refs>]           # golden meta

  retry {                          # 0..1, no labels
    lifecycle_retries      = <int>
    model_call_retries     = <int>
    interval_seconds       = <int>
    max_interval_seconds   = <int>
    error_message_regex    = "<re>"
  }

  config { ... }                   # 0..1, no labels, caller-scoped

  precondition {                   # golden meta
    condition     = <bool>
    error_message = "<msg>"
  }
}
```

### 1.1 Registered types

| type | registered | extra outer attributes |
|------|------------|------------------------|
| `tool` | yes | `tool` (required), `sandbox` |
| `git_push` | yes | none |
| `github_pr` | yes | none |

### 1.2 Address

| shape | example |
|-------|---------|
| plain | `action.tool.list_files` |
| `for_each` | `action.git_push.push[main]` |

`AddressLength() == 3` (`action`, `<type>`, `<name>`); golden renders the `for_each` key
suffix itself.

## 2. `config {}` scope

`config {}` is evaluated in a child of the block's `hcl.EvalContext` that additionally binds:

```hcl
caller = {                                 # whole object is UNKNOWN at plan time
  kind        = <string>
  name        = <string>
  url         = <string>
  work_branch = <string>
  commit_sha  = <string>
  result      = <dynamic>
  artifact    = map(dynamic)
}
```

Consequences
- `config { from = caller }` type-checks: `from` receives the unknown object.
- `config { body = caller.artifact.summary }` type-checks: dynamic map element.
- `config { x = caller.name }`, `config { x = caller.commit_sha }`,
  `config { x = caller.result }` type-check.
- `config { x = caller.nope }` fails with HCL `Unsupported attribute`
  ("This object has no attribute named \"nope\"").
- No value in `config {}` becomes known during planning; the raw source is persisted in
  `config_expr` for 049.

## 3. Diagnostics (exact messages)

| # | Trigger | Message |
|---|---------|---------|
| E1 | `action "tool" {}` | `Missing action block name` |
| E2 | `action "nope" "x" {}` | `unregistered action: nope` |
| E3 | `enabled = true` | `unsupported argument "enabled" in action block` |
| E4 | any other unknown attribute | `unsupported argument "<name>" in action block` |
| E5 | bad `env_refs` key | `action env_refs key "<key>" is not a valid environment variable name` |
| E6 | bad `env_refs` value | `action env_refs value "<value>" for key "<key>" is not a valid environment variable name` |
| E7 | two `retry {}` | `action block allows at most one retry block` |
| E8 | two `config {}` | `action block allows at most one config block` |
| E9 | `retry "x" {}` | `retry block does not accept labels` |
| E10 | `config "x" {}` | `config block does not accept labels` |
| E11 | `foo {}` | `unsupported block type "foo" in action block` |
| E12 | `timeout = "0s"` / `"abc"` | `action timeout must be a positive duration: "0s" is not positive` / `... "abc" is not a valid duration` |
| E13 | `timeout = ""` | `action timeout must not be empty` |
| E14 | `action "tool" "x" {}` (no `tool`) | `action type "tool" requires the tool argument` |
| E15 | `tool = ...` on `git_push`/`github_pr` | `action type "<type>" does not accept the tool argument` |
| E16 | `sandbox = ...` on `git_push`/`github_pr` | `action type "<type>" does not accept the sandbox argument` |
| E17 | `caller.nope` in `config {}` | `Unsupported attribute` (HCL) |
| E18 | `timeout` / `env_refs` not known at plan time | `action timeout must be known during plan` / `action env_refs must be known during plan` |
| E19 | unknown attribute inside `retry {}` | `unsupported argument "<name>" in retry block` |
| E20 | nested block inside `retry {}` | `retry block does not allow nested blocks` |
| E21 | non-integer / non-numeric retry counters | `action retry lifecycle_retries must be a finite whole integer` / `... must be an integer` |
| E22 | `interval_seconds < 0` | `action retry interval_seconds is out of range` |
| E23 | retry override rejected by `provider.MergeRetry` | `action retry: <policy error>` (e.g. `lifecycle retries must not be negative`, `retry interval must be positive`, `maximum retry interval must not be less than retry interval`, `compile error message regex "<re>": <detail>`) |
| E24 | blank `error_message_regex` entry | `action retry error_message_regex must not contain blank entries` |
| E25 | `sandbox` is not an object (e.g. `sandbox = "sandbox.go_env"`) | `action sandbox must reference a sandbox object` |
| E26 | `sandbox` object lacks `address`/`kind` | `action sandbox must reference a sandbox block` |
| E27 | `sandbox` object address blank | `action sandbox reference address must be a non-empty string` |
| E28 | `sandbox` object kind not a string | `action sandbox reference kind must be "sandbox"` |
| E29 | `sandbox = sandbox.<other kind>` | `action sandbox must reference a sandbox block (got "<kind>")` |

> Resolving `tool = "<id>"` against the tool registry (and its `OutputType` / IO schema) is
> deferred to slice **048b**; this slice records `ToolID` verbatim and only falls back to a
> dynamic `result` type when the referenced tool cannot be resolved at plan time.

### 3.1 Diagnostics produced by golden (not re-implemented)

E1 comes from `golden.validateBlockLabels` and E2 from `golden.wrapBlock`. Both are asserted
by tests to prove isomorphism rather than duplicating the check in this package. E25–E29 come
from the shared `workerspec.ValidateBlockReference` helper (`internal/spec/upstream_ref.go`),
reused verbatim rather than re-implemented for actions.

### 3.2 Wrapping

Decode-time failures surface as `action.<type>.<name> Decode error: <message>`.
`ExecuteDuringPlan` failures surface as `action.<type>.<name>(<key>) exec error: <message>`.

## 4. Rejections that are intentionally *not* errors

- No `config {}` block → `config_expr` stays empty; the action still plans.
- No `retry {}` block → default retry policy (`provider.DefaultRetryPolicy()`).
- No `timeout` → `Timeout == nil`, `TimeoutRaw == ""`.
- `for_each` producing zero instances → zero nodes, no error.
