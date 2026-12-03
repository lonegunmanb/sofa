# Contract — `serialized_worker` HCL grammar

## 1. Block

```hcl
serialized_worker "<name>" {
  upstream = <upstream reference>   # required

  workers = [                        # required, index order = slice order
    {
      name          = "<element name>"  # required, unique
      sandbox       = sandbox.<n>       # optional, inherited singleton
      harness       = harness.<n>       # optional, inherited singleton
      model_provider = model_provider.<n> # optional, inherited singleton
      model         = "<model>"
      system_prompt = "..."
      prompt        = "..."
      # ... any other `worker` body attribute/nested-block member
    },
  ]

  for_each   = ...                  # golden meta attribute, optional
  depends_on = [...]                # golden meta attribute, optional
  precondition { ... }              # golden meta nested block, optional
}
```

- Exactly one name label (`AddressLength() == 2`).
- `upstream` follows the §2.2.3 upstream reference contract and may itself be `source`,
  `worker`, `merge` or `serialized_worker`, or a `{ source, ref }` fallback literal.
- `workers` is a `list(object)` or `tuple`. Index order is the slice order.
- Each element is a `worker` body **without** `upstream`.

## 2. Allowed attributes

Only `upstream`, `workers`, plus `golden.MetaAttributeNames` (`for_each`, `depends_on`).

| Attribute | Error |
|-----------|-------|
| `parallelism` | `serialized_worker "<name>" does not accept parallelism; slices always run strictly one after another` |
| `serial` | `serialized_worker "<name>" does not accept serial; slices always run strictly one after another` |
| anything else | `unsupported argument "<name>" in serialized_worker block` |

## 3. Allowed nested blocks

Only `golden.MetaNestedBlockNames` (`precondition`, and golden-native `dynamic` expansion).

| Block | Error |
|-------|-------|
| `dynamic "worker" { ... }` | `serialized_worker "<name>" no longer supports dynamic "worker" blocks; declare workers = [for ... : { ... }] instead` |
| anything else (`fallback`, `qc`, ...) | `unsupported block type "<type>" in serialized_worker block` |

## 4. Required fields

| Missing | Error |
|---------|-------|
| `upstream` | `serialized_worker "<name>" upstream is required` |
| `workers` | `serialized_worker "<name>" workers is required` |

## 5. Element inheritance rule

Every element omits `upstream`; the serialized upstream expression text is spliced in
verbatim as that element's `upstream`. This means:

- a plan-time-known upstream resolves `UpstreamURL`/`UpstreamRef`/`UpstreamSHA` per element;
- a deferred `module.*` / `local.*` upstream stays deferred and is re-evaluated at Apply time;
- no placeholder URL/branch is ever fabricated.

An element that **sets** `upstream` (the key is present, even with `null`) is rejected:

```
serialized_worker "<name>" workers[<i>] must not set upstream; slices automatically chain from the preceding slice
```

Duplicate element names are rejected:

```
serialized_worker "<name>" declares duplicate worker name "<dup>"
```

Singleon inheritance (`sandbox`, `harness`, `model_provider`) is identical to
`dynamic_worker`: omitted fields inherit the unique module singleton, ambiguous modules
require an explicit value, and `model_provider = null` opts out.

## 6. Read-only exposure (`Value()`)

```
{
  address       = "serialized_worker.<name>"
  kind          = "serialized_worker"
  name          = "<name>"
  url           = <resolved upstream URL | unknown>
  work_branch   = unknown string
  commit_sha    = unknown string
  workers       = unknown map(worker_item)
  work_branches = unknown list(string)
}
```

At plan time `work_branch`, `commit_sha`, `workers` and `work_branches` are always unknown:
each slice's base is the preceding slice's final commit (slice 0 starts from `upstream`).
The rolling runtime that fills them is slice 054b.
