# Implementation Plan: Plan-time nerdctl mount-label budget (Issue #40)

**Feature Directory**: `specs/fix-issue40-nerdctl-mounts-plan-budget/`

## Approach

Add one pure package-level estimator next to the sandbox schema (no filesystem or runtime access),
then call it from the planner's existing post-plan validation hook. `SofaConfig.RunPlan` already
runs `validateTrapReworkChains()` after `golden.BaseConfig.RunPlan()` returns, when every block is
decoded and `GetVertices()` is fully populated, which is exactly the information the budget needs:
the worker's evaluated `writable_paths`, its sandbox reference address, and the sandbox block's
evaluated `mount` blocks and `runtime`.

## Files

- `internal/sandbox/spec/mount_budget.go` (new)
  - `ContainerdMountLabelByteLimit = 4096`,
    `ContainerdNerdctlMountsLabelKey = "nerdctl/mounts"`,
    `WorstCaseMountHostPathBytes = 110`.
  - `nerdctlMountPoint` mirrors `dockercompat.MountPoint` field-for-field and is marshalled with
    `encoding/json` so the byte count matches what nerdctl writes.
  - `NerdctlMountBudget(runtime, sandboxMounts, writablePaths, hostPathBytes) MountBudget` builds
    the fixed node-container mounts + role mounts + sandbox mounts + workspace mounts and returns
    the serialized `len(key)+len(value)`.
  - `ValidateNerdctlMountBudget(...)` returns `*MountBudgetExceededError` (runtime, estimate,
    limit, mount count, writable count) when a nerdctl-backed runtime is over budget, and nil for
    every other runtime.
  - `NerdctlMountBudgetApplies(runtime)` is the single source of truth for which runtimes ride the
    containerd label.
- `internal/sandbox/spec/mount_budget_test.go` (new): estimator/validator Tier 1 tests.
- `internal/planner/mount_budget.go` (new): iterate `c.GetVertices()`, collect
  `worker` / `dynamic_worker` / `serialized_worker` configs, resolve the referenced
  `*sandboxspec.SandboxBlock` by `workerspec.BlockAddress(cfg.Sandbox)`, and validate in a
  deterministic (sorted address) order.
- `internal/planner/config.go`: `RunPlan` calls the new validation after
  `validateTrapReworkChains()`.
- `internal/planner/mount_budget_test.go` (new): end-to-end `sofa plan` tests across runtimes.

## Mount model

Fixed node-container mounts (source = `hostPathBytes + suffix`, target/mode fixed):

| Source suffix | Target | Mode |
|---|---|---|
| `/bundle` | `/.sofa/bundle` | ro |
| `/imports` | `/.sofa/imports` | ro |
| `/artifacts` | `/.sofa/artifacts` | rw |
| `/plugin-sock` (`nerdctl` only) | `/.sofa/plugin` | rw |
| `/harness/work`, `/harness/qc` | `/.sofa/harness/{work,qc}` | ro |
| `/skills/work`, `/skills/qc` | `/.sofa/skills/{work,qc}` | ro |
| `/tools/work`, `/tools/qc` | `/.sofa/tools/{work,qc}` | ro |
| `/work-session-store`, `/qc-session-store` | `/.sofa/session-store/{work,qc}` | rw |
| `/tool-ipc/work`, `/tool-ipc/qc` | `/.sofa/tool-ipc/{work,qc}` | rw |

`katacontainer` drops `/plugin-sock` (its plugin port is published over TCP) and adds the
isolated-kernel sidecar mounts: the TLS client directory (`hostPathBytes + "/nesting-tls-client"`,
`/.sofa/nesting-tls-client`, ro) and the short named temporary volume (`/tmp`, rw).

Workspace mounts follow `ComputeWorkspaceMounts` for the non-empty `writable_paths` branch:
`/workspace:ro`, one `:rw` sub-mount per distinct first path segment, and `/workspace/.git:ro`.
A root-level glob / `.` entry collapses to a single `/workspace` mount.

## Calibration

With `hostPathBytes = 110` the estimator returns:

| Runtime | 0 writable | 1 writable | 2 writable | 3 writable | 20 writable |
|---|---|---|---|---|---|
| `nerdctl` | 3353 B | 3786 B | 4004 B | 4222 B (over) | **7928 B (over)** |
| `katacontainer` | 3477 B | 3910 B | 4128 B (over) | 4346 B (over) | 8052 B (over) |

The 20-entry `nerdctl` estimate (7928 bytes) reproduces the reported 7918-byte failure in
`run-eb45e55d-ab1c-4e9c-8c2b-5bb5daaf58b8` within 0.13%, validating the mount model and the
110-byte worst-case host path budget.

## Testing (Red → Green → Refactor)

1. Red: write `mount_budget_test.go` and `planner/mount_budget_test.go`; the planner tests fail
   because `RunPlan` never rejects the over-budget workflow, and the sandbox tests fail to compile
   until the estimator exists.
2. Green: add `mount_budget.go` and the planner wiring.
3. Refactor: keep the fixed mount table and error text in one place; no behavior change.

## Risks

- Estimation can reject a config that would fit if the deployment's host paths are much shorter
  than 110 bytes; that is the intended conservative direction and the diagnostic offers
  `docker`/`podman` as an escape hatch.
- `dynamic_worker` / `serialized_worker` whose `workers` value is unknown at Plan time cannot be
  validated until apply; they are skipped (preserving current behavior).
