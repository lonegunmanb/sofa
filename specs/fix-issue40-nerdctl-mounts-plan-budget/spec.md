# Feature Specification: Plan-time nerdctl mount-label budget for writable_paths (Issue #40)

**Feature Directory**: `specs/fix-issue40-nerdctl-mounts-plan-budget/`

**Issue**: GitHub Issue #40 — `bug(planner,sandbox): validate writable_paths mount budget at Plan time for nerdctl/gvisor/katacontainer sandboxes (containerd 4096-byte nerdctl/mounts label limit)`

## Problem

`nerdctl`-backed runtimes (`nerdctl`, and `katacontainer` which runs through
`nerdctl` + `io.containerd.kata.v2`) serialize every container bind mount into the containerd
container label `nerdctl/mounts` as one JSON array. containerd enforces a hardcoded
`len(key) + len(value) <= 4096` limit on every label (`labels.Validate`); it is not configurable
through `nerdctl.toml` or `config.toml`.

sofa's node container already contributes a fixed mount set (bundle, imports, artifacts, plugin
socket, and the ten work/qc role mounts) plus `/workspace`, `/workspace/.git`, and one rw bind
mount per distinct top-level `writable_paths` entry. With realistic host paths each writable entry
adds roughly 280–350 bytes, so a workflow with ~20 `writable_paths` entries passes `sofa plan` but
fails at `sofa apply` during container creation:

```text
create container failed validation: containers.Labels: label key and value length (7918 bytes)
greater than maximum size (4096 bytes), key: nerdctl/mounts: invalid argument
```

`gvisor` was removed by `worker.issue44` (`specs/fix-issue44-remove-gvisor/`), so the validation
covers the two surviving nerdctl-backed runtimes: `nerdctl` and `katacontainer`.

## Scope

In scope:

- `internal/sandbox/spec` — a pure estimator/validator for the serialized `nerdctl/mounts` label:
  the fixed node-container mount set, the user `sandbox.mount` blocks, the workspace mounts, and
  one rw mount per distinct top-level `writable_paths` directory, using a documented worst-case
  host path budget.
- `internal/planner` — invoke the validator after the golden plan walk in `RunPlan`, for `worker`,
  `dynamic_worker`, and `serialized_worker` blocks whose bound sandbox is known at Plan time.
- Tier 1 unit tests in `internal/sandbox/spec` and `internal/planner`.

Out of scope:

- No runtime/apply-path changes: this is a fail-fast Plan-time guard only. Apply-time evaluation of
  dynamic `writable_paths` (`internal/applyeval`) is not in this slice.
- No restriction of `docker`, `podman`, `host`, or `kirk`, which do not use the containerd label.
- No changes to `nerdctl`/`katacontainer` mount rendering, the `katacontainer` isolated-kernel
  sidecar, the HCL schema, or suspended Stage 7 Track A (`082`–`093`).

## Requirements

- **FR-1** The estimator counts containerd's validation unit: `len("nerdctl/mounts") + len(JSON)`,
  marshalling `[]dockercompat.MountPoint` with nerdctl's exact field set
  (`Type`, `Name`, `Source`, `Destination`, `Driver`, `Mode`, `RW`, `Propagation`) and bind mount
  values (`Type = "bind"`, `Mode = "rw"|"ro"`, `RW` matching, empty `Name`/`Driver`/`Propagation`).
- **FR-2** The estimated mount set mirrors the node container layout: bundle, imports, artifacts,
  and (for `nerdctl` on Linux) the plugin socket directory; the ten work/qc role mounts
  (harness/skills/tools/session-store/tool-ipc); `katacontainer` replaces the plugin socket with
  its isolated-kernel TLS client directory and temporary volume; then the workspace mounts
  (`/workspace`, one rw submount per distinct top-level `writable_paths` directory, `.git:ro`).
- **FR-3** Host paths are estimated from a documented worst-case budget
  (`WorstCaseMountHostPathBytes = 110`, calibrated against the Windows/WSL paths observed in the
  issue) plus the known fixed suffix/target, so Plan-time estimation needs no real filesystem.
  Absolute `sandbox.mount` sources use their real length.
- **FR-4** `writable_paths` top-level directories are deduplicated exactly like
  `ComputeWorkspaceMounts`; a glob/`.` root wildcard falls back to the writable `/workspace`
  mount plus the protective `.git:ro` mount and does not inflate the estimate.
- **FR-5** `sofa plan` fails when the estimate exceeds 4096 bytes for a `nerdctl` or
  `katacontainer` sandbox. The diagnostic names the sandbox runtime, the estimated and maximum
  bytes, the `nerdctl/mounts` label, the mount count, and tells the user to reduce or broaden
  `writable_paths` or switch to `runtime = "docker"` / `runtime = "podman"`.
- **FR-6** The same oversized `writable_paths` on `docker`, `podman`, `host`, or `kirk` still
  plans successfully, and their estimator result reports no limit.
- **FR-7** Validation also covers `dynamic_worker` and `serialized_worker` items whose evaluated
  sandbox reference and `writable_paths` are known during Plan.

## Success Criteria

- Tier 1 tests prove an under-budget nerdctl/katacontainer plan succeeds, an over-budget plan fails
  with the actionable diagnostic, and docker/podman/host/kirk are unaffected.
- `go run ./scripts/check-go-quality.go` passes.
- `go test ./... -count=1` passes.
