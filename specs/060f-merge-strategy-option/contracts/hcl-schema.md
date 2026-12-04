# Contract: `merge` HCL schema (`strategy`)

## Block

```hcl
merge "<name>" {
  upstream    = <block ref>          # required
  sources     = <block refs>         # required
  strategy    = "rebase"|"merge"|"squash"  # optional, default "rebase"
  max_reworks = <int>                # optional, default 2
  sandbox     = <sandbox ref>        # optional; required with gatekeeper
  after       = [<action/trap refs>] # optional
  gatekeeper "<name>" { ... }        # optional
}
```

## Attribute contract

| Attribute | Type | Default | Plan-time failure |
| --- | --- | --- | --- |
| `strategy` | string | `"rebase"` | any value outside the whitelist |

### Accepted values

- `"rebase"` — linear replay of candidate commits onto the target tip.
- `"merge"` — `git merge --no-ff`, producing a two-parent merge commit.
- `"squash"` — `git merge --squash` followed by exactly one commit.

### Exact error text

```
merge "<name>" strategy must be one of "rebase", "merge", or "squash"
```

### Compatibility

- Omitting the attribute keeps `"rebase"`.
- An empty value arriving from an older `.sofaplan` normalizes to `"rebase"` in
  `EvalMergeBase`, the MergeActor, the WorkerDaemon, and the worker runner.
- `golden` meta-attributes/nested blocks and all other `merge` schema rules are unchanged;
  decoding still uses `workerspec.OptionalKnownString`.

## Exported plan config

`plan.NodeSpec.Config` for a `merge` node always carries:

| Key | Value |
| --- | --- |
| `strategy` | declared value, or `"rebase"` |

Round-tripping through `plan.Marshal`/`Unmarshal` preserves the value.
