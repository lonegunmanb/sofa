# Contract — `trap` block surface

Authoritative blueprint: `docs/stage5/051-trap-schema-and-human-timer-traps.md` §3.1/§4 and
`docs/stage5/052-trap-polling-probe-and-github-pr.md` §3.2–§3.3. This file freezes the surface and
the diagnostics implemented by `internal/trap/spec`.

## 1. Registry

| Constant | Value |
| --- | --- |
| `BlockName` / `Kind` | `trap` |
| `TypeHuman` | `human` |
| `TypeTimer` | `timer` |
| `TypeProbe` | `probe` |
| `TypeGitHubPR` | `github_pr` |

`Register()` registers `human`, `timer`, `probe`, `github_pr` in that order, exactly once, through
`sync.Once`. `Lookup(type)` and `Types()` expose the registry; `Types()` returns a clone.
Every block has `AddressLength() == 3`, `BlockType() == "trap"`, `CanExecutePrePlan() == false`,
and implements `golden.Valuable` — never `golden.SingleValueBlock`.

## 2. Common rules

- Two labels: `trap "<type>" "<name>"`. The name label is validated with
  `workerspec.ValidateSafeLabel(name, "trap <type> block name", false)`.
- `timeout` is optional for all four types and must be a positive Go duration.
- Allowed for every type, delegated to golden and never re-implemented:
  `for_each`, `depends_on` (`golden.MetaAttributeNames`), `precondition`, `dynamic`
  (`golden.MetaNestedBlockNames`).
- `enabled` is never accepted; `config {}` is never accepted.
- Nested-block types are validated on the pre-expansion block (meta names skipped), then
  `dynamic` is expanded with `workerspec.HasDynamicBlocks` + `ExpandDynamicBlocks`.

## 3. Per-type surface

### `human`

| Name | Kind | Requirement |
| --- | --- | --- |
| `prompt` | attribute | required; evaluated with `caller` + parent variables (may reference `action.*`); known value must be a non-empty string |
| `bind_sha` | attribute | optional string (unknown allowed) |
| `artifacts` | attribute | optional list/tuple/set of objects with non-empty `name` and `path`; a wholly unknown value is accepted |
| `pass_on` | attribute | required non-empty list/tuple of declared option ids |
| `option "<id>"` | block | at least one; `label` required, `require_feedback` optional bool (default `false`); no nested blocks; ids unique |
| `rework "<name>"` | block | optional; see §4 |

### `timer`

| Name | Kind | Requirement |
| --- | --- | --- |
| `duration` | attribute | required positive Go duration |

`timer` does not accept `pass_on`, `option`, `rework`, `prompt`, `bind_sha`, `artifacts`, `tool`,
`sandbox`, `input`, `source`, `pr_number`, `env_refs`, `poll_interval` or `checks_fail_fast`.

### `probe`

| Name | Kind | Requirement |
| --- | --- | --- |
| `tool` | attribute | required non-empty string (registry resolution is `051b`/`052`) |
| `sandbox` | attribute | optional `sandbox` block reference |
| `input` | attribute | optional object (unknown value allowed) |
| `env_refs` | attribute | optional map/object of env-var-name → env-var-name matching `^[A-Za-z_][A-Za-z0-9_]*$` |
| `poll_interval` | attribute | optional positive Go duration, default `DefaultPollInterval` (`1m`) |
| `pass_on` | attribute | required non-empty list/tuple of non-blank strings, no enum |
| `rework "<name>"` | block | optional; `on` entries have no enum |

### `github_pr`

| Name | Kind | Requirement |
| --- | --- | --- |
| `source` | attribute | required `source` block reference |
| `pr_number` | attribute | required; known integer > 0, or a plan-unknown number |
| `env_refs` | attribute | optional map/object of env-var-name → env-var-name |
| `poll_interval` | attribute | optional positive Go duration, default `1m` |
| `checks_fail_fast` | attribute | optional bool, default `false` |
| `pass_on` | attribute | required; subset of `merged`, `approved`, `checks_passed` |
| `rework "<name>"` | block | optional; `on` subset of `changes_requested`, `checks_failed` |

## 4. `rework` block

| Name | Kind | Requirement |
| --- | --- | --- |
| `on` | attribute | required non-empty list/tuple of non-blank strings; human: declared option ids; github_pr: its enum; probe: no enum |
| `target` | attribute | optional; omitted or explicit `caller` normalizes to `Target == "caller"`; otherwise `worker.<name>` or `worker.<name>[<key>]`, as a quoted string or a traversal |
| `max_reworks` | attribute | optional positive integer, default `DefaultMaxReworks` (`5`); `MaxReworksSet` records explicit declaration |

Rework names are unique per trap. For every type that declares both attributes, `rework.on` entries
must be disjoint from `pass_on` — an outcome listed in both would be classified twice by the runtime,
so the overlap is rejected before any type-specific enum check. For `human`, every `rework.on` entry
must additionally be a declared option id. DAG ancestry validation (`ValidateWorkerFallbackTargets`) is
planner-side and deferred to `051b`.

## 5. Frozen diagnostics

`<q>` = `trap "<type>" <name>` (type quoted, name bare).
`<f>` = `trap <type> <name>` (both bare).
`<r>` = a `rework` block name.

| Diagnostic (verbatim) | Raised when |
| --- | --- |
| `unsupported argument "<name>" in trap block` | attribute outside the type allowlist and not `for_each`/`depends_on` (e.g. `enabled`) |
| `unsupported block type "<type>" in trap block` | nested block outside the type allowlist and not `precondition`/`dynamic` (`config`) |
| `<q> does not accept the <attr> argument` | known trap attribute not allowed for this type |
| `<q> does not accept the <block> block` | known trap nested block not allowed for this type |
| `<q> requires the prompt argument` | `human` without `prompt` |
| `<q> requires the pass_on argument` | `human`/`probe`/`github_pr` without `pass_on` |
| `<q> requires at least one option block` | `human` with zero `option` blocks |
| `<q> requires the duration argument` | `timer` without `duration` |
| `<q> requires the tool argument` | `probe` without `tool` |
| `<q> requires the source argument` | `github_pr` without `source` |
| `<q> requires the pr_number argument` | `github_pr` without `pr_number` |
| `<q> pr_number must be a positive integer` | known `pr_number` not a whole number > 0 |
| `<f> timeout must be a positive Go duration` | `timeout` unparseable, `<= 0`, non-string or unknown |
| `<f> duration must be a positive Go duration` | `timer.duration` unparseable, `<= 0`, non-string or unknown |
| `<f> poll_interval must be a positive Go duration` | `poll_interval` unparseable, `<= 0`, non-string or unknown |
| `<f> prompt must be a string` / `<f> prompt must not be empty` | `human.prompt` wrong type / known blank |
| `<f> bind_sha must be a string` / `<f> bind_sha must not be empty` | `human.bind_sha` wrong type / known blank |
| `<f> artifacts must be a list of artifact objects` | `human.artifacts` not a list/tuple/set |
| `<f> artifacts entry must be an object with non-empty string name and path` | known element missing `name`/`path` |
| `<f> pass_on must be a list of non-empty strings` | `pass_on` not a list/tuple or element not a non-blank string |
| `<f> pass_on must not be empty` | `pass_on` is an empty list/tuple |
| `<f> pass_on entry "<x>" is not a declared option id` | `human.pass_on` entry not declared by an `option` |
| `<f> pass_on entry "<x>" is not a valid github_pr outcome` | `github_pr.pass_on` outside its enum |
| `<f> option block requires exactly one id label` | `option` with neither a label nor an `id` argument, or with more than one label |
| `<f> option block must use either a id label or the id argument, not both` | `option "<id>" { id = ... }` |
| `<f> option block id argument must be a string` / `... must not be empty` | dynamic-expanded `option` with a bad `id` argument |
| `<f> option "<x>" does not allow nested blocks` | nested block inside `option` |
| `<f> option id "<x>" is declared more than once` | duplicate `option` id |
| `<f> option "<x>" requires the label argument` | `option` without `label` |
| `<f> option "<x>" label must be a string` / `label must not be empty` | wrong type / known blank |
| `<f> option "<x>" require_feedback must be a bool` | `require_feedback` not a known bool |
| `unsupported argument "<name>" in option block` | unknown attribute inside `option` |
| `<f> rework block requires exactly one name label` | `rework` with neither a label nor a `name` argument, or with more than one label |
| `<f> rework block must use either a name label or the name argument, not both` | `rework "<r>" { name = ... }` |
| `<f> rework block name argument must be a string` / `... must not be empty` | dynamic-expanded `rework` with a bad `name` argument |
| `<f> rework "<r>" does not allow nested blocks` | nested block inside `rework` |
| `<f> rework name "<r>" is declared more than once` | duplicate `rework` name |
| `<f> rework "<r>" requires the on argument` | `rework` without `on` |
| `<f> rework "<r>" on must be a list of non-empty strings` / `on must not be empty` | bad / empty `on` |
| `<f> rework "<r>" on entry "<x>" is not a declared option id` | `human` `on` entry not declared |
| `<f> rework "<r>" on entry "<x>" is also listed in pass_on` | `on`/`pass_on` overlap, for every type that declares both (`human`, `probe`, `github_pr`) |
| `<f> rework "<r>" on entry "<x>" is not a valid github_pr rework outcome` | `github_pr` `on` outside its enum |
| `<f> rework "<r>" target must be "caller" or "worker.<name>"` | any other `target` |
| `<f> rework "<r>" max_reworks must be a positive integer` | known value not a whole number > 0 |
| `unsupported argument "<name>" in rework block` | unknown attribute inside `rework` |
| `<q> sandbox must reference a sandbox block ...` | `probe.sandbox` not a `sandbox` reference (wording from `workerspec.ValidateBlockReference`) |
| `<q> source must reference a source block ...` | `github_pr.source` not a `source` reference (wording from `workerspec.ValidateBlockReference`) |
| `<f> env_refs must be a map of strings` | `env_refs` not map/object |
| `<f> env_refs key "<k>" is not a valid environment variable name` | bad key |
| `<f> env_refs value "<v>" for key "<k>" is not a valid environment variable name` | bad value |
| `<f> tool must be a string` / `<f> tool must not be empty` | `probe.tool` wrong type / known blank |
| `<f> input must be an object` | `probe.input` known non-object |
| `<f> checks_fail_fast must be a bool` | `github_pr.checks_fail_fast` not a known bool |
| `unregistered trap: <type>` | golden: no factory registered for the type label |
| `Missing trap block name` | golden: fewer than two labels |

Note: `prompt` on `timer` is a *known* trap attribute, so it produces
`trap "timer" <name> does not accept the prompt argument`, while `enabled` is unknown everywhere
and produces `unsupported argument "enabled" in trap block`.

## 6. Identifiers of `dynamic`-expanded nested blocks

`golden` expands a `dynamic` block by cloning its `content` body and rewriting the clone's type to
the dynamic block's target type; the clone keeps the `content` block's labels, which are always empty.
An expanded `option` / `rework` therefore cannot carry its label, so both blocks accept an identifier
argument as a documented fallback:

```hcl
dynamic "option" {
  for_each = ["reject"]

  content {
    id               = option.value
    label            = "Reject"
    require_feedback = true
  }
}
```

- `option` accepts `id`; `rework` accepts `name`.
- The argument is only consulted when the block has **no** label. Declaring both is rejected.
- The identifier still goes through `workerspec.ValidateSafeLabel` and duplicate detection.
- Attributes of expanded blocks are literal values by the time `Decode` runs (`golden` evaluates
  `content` inside the dynamic iteration context), so `${option.value}` / `${rework.value}` are safe.
