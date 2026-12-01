# Feature Specification — Slice 048a: `action` block registry, HCL decoding and plan-time `caller` injection

**Feature directory**: `specs/048a-action-spec-registry-and-decoding/`
**Status**: Implemented by this slice
**Blueprint**: `docs/stage5/048-two-label-addressing-and-action-schema.md` §1.2, §2, §3.2, §4 (verbatim authority)
**Follow-up slices**: 048b (tool IO validation & sandbox defaults), 048c (`applyeval` three-segment addressing), 048d (actor ref extraction / preflight), 048e/048f (`after`), 049 (runtime), 048g (`docs/hcl-contract.md`)

## 1. Summary

Stage 5 introduces a first-class `action` declaration surface so a workflow can call an
operation (`tool`, `git_push`, `github_pr`) as a two-label addressed vertex in the DAG,
independent of a `worker`.

This slice freezes **only** the declaration surface and its plan snapshot:

```hcl
action "tool" "list_files" {
  timeout  = "30s"
  env_refs = { GITHUB_TOKEN = "GH_TOKEN" }
  tool     = go_tool.list_files.id
  sandbox  = sandbox.go_dev

  retry {
    lifecycle_retries = 2
  }

  config {
    pattern = "*.go"
  }
}
```

```hcl
action "git_push" "push" {
  for_each = local.branches
  depends_on = [worker.implement]
  config {
    from = worker.implement
    into = sandbox.go_dev
    ref  = "refs/heads/${each.key}"
  }
}
```

## 2. User stories

### US1 — Declaring an action is a two-label block

**As** a workflow author **I want** `action "<type>" "<name>" { ... }` **so that** actions are
addressed by a stable three-segment address (`action.<type>.<name>`) like every other golden
block, without inventing a new addressing scheme.

**Acceptance**
- `action "tool" "list_files" {}` plans to a node whose `Kind` is `action` and whose `Address`
  is `action.tool.list_files`.
- With `for_each`, the address becomes `action.<type>.<name>[<key>]` (canonical golden
  instance address), and the for_each key participates in evaluation exactly as for `worker`.
- The declaration surface accepts only the frozen attribute/nested-block allowlist (§4).
- An unregistered type label is rejected with exactly `unregistered action: <type>`.

### US2 — Plan-time `caller` injection

**As** a workflow author **I want** to reference the calling vertex's identity, commit and
result inside `config {}` **so that** I can parameterise an action from its upstream without
duplicating values.

`caller` is seeded into the `config {}` evaluation context as an **unknown** placeholder
object:

| attribute | type at plan time | meaning at run time (049) |
|-----------|-------------------|---------------------------|
| `caller.kind` | `cty.String` (unknown) | node kind of the calling vertex |
| `caller.name` | `cty.String` (unknown) | name label of the calling vertex |
| `caller.url` | `cty.String` (unknown) | vcs URL of the caller workspace |
| `caller.work_branch` | `cty.String` (unknown) | branch checked out by the caller |
| `caller.commit_sha` | `cty.String` (unknown) | commit the caller produced |
| `caller.result` | `cty.DynamicPseudoType` | the caller's published result |
| `caller.artifact` | `cty.Map(cty.DynamicPseudoType)` | the caller's published artifacts |

Because the placeholder object is unknown, every expression in `config {}` type-checks
offline but never yields a known value during planning; `caller.nope` is a static type error.

### US3 — Lossless plan snapshot

**As** the runtime (049) **I want** the planned action to carry its decoded configuration and
the **raw** `config {}` source **so that** 049 can re-evaluate a single attribute set against a
concrete `caller` without re-parsing the whole workflow.

## 3. Grammar (frozen)

```
action "<type>" "<name>" {
  timeout    = "<duration>"           # optional, positive, e.g. "30s"
  env_refs   = { ENVNAME = "ENVNAME" } # optional map of valid env-var names
  tool       = <tool id>              # required for type "tool", rejected otherwise
  sandbox    = <sandbox ref>          # type "tool" only
  depends_on = [...]                  # golden meta attribute
  for_each   = <expr>                 # golden meta attribute

  retry { ... }                       # optional, at most one
  config { ... }                      # optional, at most one
  precondition { condition = ..., error_message = ... }  # golden meta nested block
}
```

`<type>` must be one of the registered action types: `tool`, `git_push`, `github_pr`.
`<name>` must be a safe label (same rules as `worker`/`merge` names).

## 4. Attribute and nested-block allowlist

### 4.1 Outer attributes

| attribute | type | required | notes |
|-----------|------|----------|-------|
| `timeout` | string (duration) | no | positive `time.ParseDuration` |
| `env_refs` | map(string) | no | keys and values must match `^[A-Za-z_][A-Za-z0-9_]*$` |
| `tool` | string | for `tool` only | resolved against registered tools |
| `sandbox` | sandbox block reference (`sandbox.<name>`) | no | `tool` type only; validated by `ValidateBlockReference(value, "sandbox", "action sandbox")` |
| `for_each`, `depends_on` | — | no | delegated to `golden.MetaAttributeNames` |

`enabled` is **explicitly forbidden**: it is rejected as an unsupported argument (there is no
opt-out mechanism; conditional inclusion must use `for_each` or a conditional `depends_on`).

### 4.2 Nested blocks

| block | cardinality | notes |
|-------|-------------|-------|
| `retry` | 0..1 | no labels; same sub-attributes as `worker retry` |
| `config` | 0..1 | no labels; free-form body evaluated against `caller` |
| `precondition` | 0..N | `golden.MetaNestedBlockNames` |
| `dynamic` | 0..N | `golden.MetaNestedBlockNames` |

## 5. `Values()` contracts

An action block **implements `golden.Valuable`**, not `golden.SingleValueBlock`: the two labels
make the address three segments long, so a single flattened value under `Type()` is impossible.
`Values() map[string]cty.Value` returns the block's own attribute map; golden keys that map by
`Type()` and then by `Name()` and merges in `BaseValues()` (`id`) before publishing, so the
evaluation tree is exactly

```
action.<type>.<name>         → Values() ∪ { id }
action.<type>.<name>[<key>]  → the same object, per `for_each` key
```

Downstream expressions such as `action.git_push.push.commit_sha` type-check at plan time.
Every run-time-only attribute is **unknown** but keeps a concrete static type; nothing is
fabricated. `Values()` returns `nil` before the block is planned.

Every published object carries the addressing attributes `address` (known,
`action.<type>.<name>`, with the `[<key>]` suffix under `for_each`), `kind` (known,
`"action"`), `type` (known, the type label) and `name` (known, the name label). `id` is added
by golden's `BaseValues()`, never by `Values()`.

`tool` (`contracts/action-values.md` §2):

```
object({ address = string, kind = string, type = string, name = string,
         result = <referenced tool OutputType or dynamic> })
```

`result` is the referenced tool's `OutputType` when the tool id resolves at plan time, else
`cty.DynamicPseudoType`. Slice 048a always publishes `cty.DynamicVal`; tool registry resolution
and full tool input/output validation belong to 048b.

`git_push` (`contracts/action-values.md` §3):

```
object({ address = string, kind = string, type = string, name = string,
         url = string (unknown), ref = string (unknown), commit_sha = string (unknown) })
```

`from` / `into` are runtime `config {}` inputs, not published attributes.

`github_pr` (`contracts/action-values.md` §4):

```
object({ address = string, kind = string, type = string, name = string,
         pr_number = number (unknown), pr_url = string (unknown),
         head_branch = string (unknown), base_branch = string (unknown),
         head_sha = string (unknown) })
```

Assertions: `TestToolActionValueContract`, `TestGitPushValueContract`,
`TestGitHubPRValueContract`, `TestActionAllThreeTypesPlanTogether`,
`TestActionAcceptsGoldenMetaBlocks` and `TestPlanActionForEachIndexAddress`.

## 6. Error catalogue (exact messages)

| # | Condition | Diagnostic |
|---|-----------|------------|
| E1 | `action "tool" {}` (one label) | `Missing action block name` (golden `validateBlockLabels`) |
| E2 | `action "nope" "x" {}` | `unregistered action: nope` (golden `wrapBlock`) |
| E3 | `action "tool" "x" { enabled = true }` | `unsupported argument "enabled" in action block` |
| E4 | unknown outer attribute `action "tool" "x" { bogus = 1 }` | `unsupported argument "bogus" in action block` |
| E5 | `env_refs = { "1bad" = "OK" }` | `action env_refs key "1bad" is not a valid environment variable name` |
| E6 | `env_refs = { OK = "1bad" }` | `action env_refs value "1bad" for key "OK" is not a valid environment variable name` |
| E7 | two `retry {}` blocks | `action block allows at most one retry block` |
| E8 | two `config {}` blocks | `action block allows at most one config block` |
| E9 | `retry "x" { }` with labels | `retry block does not accept labels` |
| E10 | `config "x" { }` with labels | `config block does not accept labels` |
| E11 | unknown nested block `foo {}` | `unsupported block type "foo" in action block` |
| E12 | `timeout = "0s"` | `action timeout must be a positive duration: "0s" is not positive` |
| E13 | `timeout = ""` | `action timeout must not be empty` |
| E14 | `tool` type without `tool` attribute | `action type "tool" requires the tool argument` |
| E15 | `tool` attribute on `git_push` / `github_pr` | `action type "git_push" does not accept the tool argument` |
| E16 | `sandbox` attribute on `git_push` / `github_pr` | `action type "git_push" does not accept the sandbox argument` |
| E17 | `config { from = caller.nope }` | HCL: `Unsupported attribute` / `This object has no attribute named "nope"` |
| E18 | `timeout` / `env_refs` not known at plan time | `action timeout must be known during plan` / `action env_refs must be known during plan` |
| E19 | unknown attribute inside `retry {}` | `unsupported argument "<name>" in retry block` |
| E20 | nested block inside `retry {}` | `retry block does not allow nested blocks` |
| E21 | non-integer / non-numeric retry counters | `action retry lifecycle_retries must be a finite whole integer` / `... must be an integer` |
| E22 | `interval_seconds = -5` | `action retry interval_seconds is out of range` |
| E23 | retry override rejected by `provider.MergeRetry` | `action retry: <policy error>` (e.g. `lifecycle retries must not be negative`, `retry interval must be positive`, `maximum retry interval must not be less than retry interval`, `compile error message regex "<re>": <detail>`) |
| E24 | blank `error_message_regex` entry | `action retry error_message_regex must not contain blank entries` |
| E25 | `sandbox = "sandbox.go_env"` (not an object) | `action sandbox must reference a sandbox object` |
| E26 | `sandbox` object without `address`/`kind` | `action sandbox must reference a sandbox block` |
| E27 | `sandbox` object with blank address | `action sandbox reference address must be a non-empty string` |
| E28 | `sandbox` object whose `kind` is not a string | `action sandbox reference kind must be "sandbox"` |
| E29 | `sandbox` referencing another block kind | `action sandbox must reference a sandbox block (got "worker")` |

A `config {}` body that only reads `caller` attributes (`from = caller`,
`body = caller.artifact.summary`, `summary = caller.name`, `sha = caller.commit_sha`,
`output = caller.result`, `branch = caller.work_branch`) produces **no** diagnostic: the
placeholder is unknown but fully typed.

E1 and E2 are produced by golden itself and must not be re-implemented. E17 is produced by
`hclsyntax` during `config {}` evaluation against the `caller` placeholder object. E25–E29 are
produced by the shared `workerspec.ValidateBlockReference` helper, reused verbatim.

Resolving `tool = "<id>"` against the tool registry, and static validation of tool input/output
types, are deferred to slice **048b**. This slice records the `tool` id verbatim and only falls
back to `cty.DynamicVal` for `result` when the referenced tool cannot be resolved at plan time.

## 7. Out of scope

- `tool` sandbox `0/1/>=2` auto-defaulting and tool input/output static validation → 048b
- three-segment addressing handled by `internal/applyeval` → 048c
- actor reference extraction and `sofa server` preflight → 048d
- `worker`/`merge` `after = [...]` → 048e/048f
- any runtime execution of actions → 049
- `docs/hcl-contract.md` updates → 048g

## 8. Success criteria

1. `internal/action/spec` exists with an ordered, idempotent type registry (`Register`,
   `Lookup`, `Types`) registering exactly `tool`, `git_push`, `github_pr`.
2. All `internal/action/spec/schema_test.go` tests pass.
3. All `internal/planner/action_test.go` tests pass, including lossless `.sofaplan` round-trip.
4. `internal/plan` accepts node kind `action` and keeps rejecting unknown kinds.
5. `gofmt -l .` prints nothing; `go vet ./...` and `go test ./... -count=1` are green.
