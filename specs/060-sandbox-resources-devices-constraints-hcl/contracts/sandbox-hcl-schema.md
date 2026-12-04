# Contract: `sandbox` scheduling HCL schema

**Feature Directory**: `specs/060-sandbox-resources-devices-constraints-hcl/`

## Scope

This contract freezes the external surface of:

- `sandbox` top-level `constraint {}` / `affinity {}` blocks;
- OUTER `sandbox.resources { device "<name>" {} }`;
- host-runtime resource/constraint/affinity declarations;
- the `.sofaplan` node-config encoding for all the above.

It does NOT change `sandbox.<name>.Value()`.

## 1. HCL syntax

```hcl
sandbox "gpu_env" {
  runtime = "podman"
  image   = "ghcr.io/lonegunmanb/sofa-go:1.27"
  network = "none"

  constraint {
    attribute = "os"
    operator  = "="       # optional, default "="
    value     = "linux"
  }

  affinity {
    attribute = "meta.pool"
    operator  = "="       # optional, default "="
    value     = "gpu-ci"
    weight    = 50        # required, non-zero, [-100, 100]
  }

  resources {
    cpus   = "8"
    memory = "32g"

    device "nvidia/gpu" {
      count = 2           # optional, default 1, >= 1

      constraint {
        attribute = "memory"
        operator  = ">="
        value     = "40g"
      }

      affinity {
        attribute = "model"
        operator  = "regexp"
        value     = "H100"
        weight    = 80
      }
    }
  }
}
```

```hcl
sandbox "host_dev" {
  runtime = "host"
  network = "host"

  constraint {
    attribute = "os"
    value     = "darwin"
  }

  resources {
    cpus   = "8"
    memory = "32g"

    device "apple/gpu" {
      count = 1
    }
  }
}
```

## 2. Block grammar

| Context | Block | Cardinality | Labels |
| --- | --- | --- | --- |
| `sandbox` | `constraint` | 0..N | none |
| `sandbox` | `affinity` | 0..N | none |
| `sandbox.resources` | `device` | 0..N | exactly 1 (`<name>`) |
| `sandbox.resources.device` | `constraint` | 0..N | none |
| `sandbox.resources.device` | `affinity` | 0..N | none |
| `sandbox.container_nesting.resources` | `device` | 0 | rejected |

Attributes:

- `constraint`: `attribute` (required), `operator` (optional), `value` (optional).
- `affinity`: `attribute` (required), `operator` (optional), `value` (optional),
  `weight` (required `int`).
- `device`: `count` (optional `int`, default `1`), plus nested blocks above.

`dynamic "device"` is **not supported**: `golden` expands dynamic blocks without the
surrounding label, so the required `device "<name>"` name would be lost and planning fails.
Devices must be written as static labeled blocks. `dynamic "constraint"` and
`dynamic "affinity"` remain supported because those blocks carry no label.

## 3. Attribute allowlists

| Scope | Allowed |
| --- | --- |
| node (`sandbox`, host or container) | `os`, `arch`, `hostname`, `cpu.model`, `cpu.cores`, `memory.total`, `runtime`, `meta.<non-empty-key>` |
| device (`resources.device`) | `vendor`, `type`, `model`, `memory`, `is_mig` |

`attribute` must be non-empty and contain no whitespace. Any `${` substring is rejected
with a message directing the operator to the bare name.

## 4. Operator set

Exactly `wontonsched.SupportedOperators`:

`=`, `!=`, `>`, `>=`, `<`, `<=`, `regexp`, `set_contains`, `version`, `is_set`,
`is_not_set`.

Additional sofa rules:

- `is_set` / `is_not_set`: `value` must be omitted or empty.
- every other operator: `value` must be non-empty.
- `regexp` is compiled and `version` is parsed at plan time.
- omitted `operator` becomes `"="`.

## 5. Device name grammar

Exactly one of:

1. `gpu`
2. `<vendor>/gpu`
3. `<vendor>/gpu/<model>`

Rules:

- 1–3 `/`-separated segments.
- No empty segment (`""`, `/gpu`, `nvidia//gpu` rejected).
- 4+ segments rejected.
- The type segment must be `gpu`.

## 6. Host runtime matrix

| Declaration | Host verdict |
| --- | --- |
| `constraint {}` / `affinity {}` | allowed |
| outer `resources {}` (incl. `device`) | allowed |
| `image` | rejected: `sandbox with runtime "host" must not set image` |
| `mount {}` | rejected: `sandbox with runtime "host" must not declare mount blocks` |
| non-`"host"` `network` | rejected: `sandbox with runtime "host" only supports network = "host"` |
| `container_nesting {}` | rejected: `sandbox container_nesting is only supported with runtime podman, docker, or nerdctl (got "host")` |
| two `resources {}` | rejected: `sandbox must have at most one resources block` |

## 7. `.sofaplan` encoding

Top-level sandbox node config gains:

| Key | Type |
| --- | --- |
| `constraints` | `list(object({attribute=string, operator=string, value=string}))` |
| `affinities` | `list(object({attribute=string, operator=string, value=string, weight=number}))` |
| `resources` | `object({cpus=string, memory=string, devices=list(deviceSpec)})` or typed null |
| `deviceSpec.constraints` / `deviceSpec.affinities` | typed lists (empty list, never null) |

`container_nesting.resources` remains `object({cpus=string, memory=string})`.

Legacy plans without these keys MUST decode to empty/nil slices without error.

## 8. Frozen `Value()`

```text
sandbox.<name> = object({
  address = string
  kind    = string   # "sandbox"
  name    = string
  runtime = string
  image   = string
  network = string
})
```

No scheduling attribute is ever added to this object.

## 9. Determinism

Constraint, affinity and device order in the exported plan is exactly the HCL declaration
order; no sorting or map iteration affects it.
