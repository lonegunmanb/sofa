# Feature Specification: Distributed `runtime = "host"` Dual-Sided `--allow-host-sandbox` Safety Gate

**Feature Directory**: `specs/061-distributed-host-sandbox-dual-guard/`

**Created**: 2026-12-04

**Status**: Implemented by this slice

**Blueprint**: `docs/stage6/061-distributed-host-sandbox-dual-guard.md` (verbatim authority)

**Depends on**: `038` (host sandbox schema + single-node dev guard), `060` (sandbox HCL), `062` (host capacity probe & `AllowHostSandbox` capability advertisement)

## Goal

Slice `038` froze `sandbox { runtime = "host" }` as a **single-node, `sofa server --dev`
only** capability. Stage 6 introduces a distributed topology in which a control-plane-only
`sofa server` schedules work onto remote `sofa worker` processes. Distributed host
sandboxes therefore need an **explicit, dual-sided opt-in** so that neither side can
silently execute untrusted agent workloads directly on a machine's operating system:

1. **Control plane (server) side**: `POST /api/v1/runs` rejects a host-runtime plan with
   HTTP 422 unless the operator enabled the capability.
2. **Worker side**: every host-sandbox dispatch path (`start_node`, `run_merge_candidate`,
   `execute_action` tool actions, `poll_trap` probes) rejects host sandboxes unless the
   operator enabled the capability on that worker; the tool runtime must also permit the
   host engine, and the worker advertises the `host` runtime capability in the process
   registry only when it is allowed.
3. **Scheduling**: only workers that advertise the capability may receive host tasks; the
   container platform arch filter must not exclude native host workers.

`sofa server --dev` keeps behaving exactly as before: the co-located dev worker and the
embedded API server both implicitly allow host sandboxes (100 % backward compatible).

## Frozen Invariants

- **INV-1 (dev backward compatibility)**: `sofa server --dev` MUST behave exactly as before
  this slice. The effective `AllowHostSandbox` is forced to `true` for both the embedded
  worker daemon and the embedded API server. No existing `--dev` workflow may regress.
- **INV-2 (dual gate, never widened)**: A distributed deployment requires the flag on
  **both** sides. Enabling only the server cannot dispatch to a default worker; enabling
  only the worker cannot create a run through a default server.
- **INV-3 (no silent fallback)**: A host-slot claim MUST NEVER be granted to a worker whose
  `AllowHostSandbox` is `false`. When no capable worker exists the claim returns
  `Granted: false` with an actionable reason so the caller retries on the next poll; it
  MUST NOT degenerate into a container-only placement. This predicate applies to
  **every** grant path, including the idempotent `lease_key` reuse path: a lease
  granted before the capability was withdrawn must not be handed back for a host claim.
- **INV-4 (arch semantics)**: A host-sandbox claim MUST send an empty `RequiredArch` so a
  native `darwin/arm64`, `linux/amd64`, or `windows/amd64` host worker can serve it. The
  container platform arch (`linux/amd64` from the resolved Podman platform) continues to
  gate non-host work unchanged.
- **INV-5 (exact API message)**: The control-plane rejection body is exactly
  `sandbox runtime "host" requires "sofa server --dev" or "--allow-host-sandbox"` with
  HTTP 422. No other 422 semantics change.
- **INV-6 (golden untouched)**: No HCL schema, decoding, meta-attribute, or DAG capability
  is re-implemented. This slice only reads already-decoded `sandbox` runtime values.

## Stories

### Story 1 — API entry gate (`internal/server`)

- `server.Config` gains `AllowHostSandbox bool`.
- `handleCreateRun` rejects a plan that declares a host sandbox (in the root plan or any
  nested module plan) with HTTP 422 and the exact INV-5 message when
  `!DevMode && !AllowHostSandbox`.
- When `DevMode` is `true` **or** `AllowHostSandbox` is `true`, the normal `201` create
  flow runs untouched.
- All other 422/400/409/404 run-create semantics are unchanged.

### Story 2 — Registry scheduling gate (`internal/actor/registry`)

- `ProcessRecord` and `RegisterProcessReq` gain `AllowHostSandbox bool`, persisted in actor
  state on both create and refresh.
- `ClaimSlotReq` gains `RequireHostSandbox bool`.
- Worker selection skips any `Status != HEALTHY`, full, or arch-mismatched process, and
  additionally skips processes with `AllowHostSandbox == false` when the request requires a
  host sandbox.
- When no candidate survives, `ClaimSlot` returns `Granted: false` with a reason that names
  the host capability so operators can distinguish "no healthy worker" from "no
  host-capable worker".
- Existing lease idempotency (`LeaseKeys`), `ReleaseSlot`, and heartbeat logic are
  untouched.

### Story 3 — Actor claim wiring (`internal/actor/node`, `internal/actor/merge`)

- `NodeActor` resolves the worker's selected `sandbox` block address through
  `workerspec.BlockAddress(req.Worker.Sandbox)` into the `StartOrResumeReq.Sandboxes`
  catalog and sets `RequireHostSandbox: true` plus `RequiredArch: ""` on the
  `ClaimSlotReq` when that sandbox's `Runtime` is `sandboxspec.HostRuntime`.
- `MergeActor` does the same from `ticket.Sandbox.Runtime`.
- All existing lease keys, idempotency, and release paths are preserved verbatim.

### Story 4 — Worker execution gate (`internal/worker/daemon`)

- `daemon.Options` gains `AllowHostSandbox bool`.
- A single helper predicate `hostSandboxAllowed() == DevMode || AllowHostSandbox` gates:
  `rejectHostSandboxes` (used by `start_node` and `run_merge_candidate`), the
  `execute_action` tool sandbox gate, the `poll_trap` probe sandbox gate, and the
  `AllowHost` option handed to the tool handler in both `execute_action` and `poll_trap`.
- Both `registry.RegisterProcessReq` literals (`Start` and `selfFenceAndRotate`) forward
  `AllowHostSandbox`.
- Rejection messages stay descriptive but must reference the new flag.

### Story 5 — CLI flags and env resolution (`internal/cli`)

- `sofa server` gains `--allow-host-sandbox` (default `false`) and honours
  `SOFA_ALLOW_HOST_SANDBOX` (`strconv.ParseBool`). Precedence: explicit flag `true` >
  env `true` > `false`. `--dev` then forces the effective value to `true`.
- The effective value flows into `devServerConfig`/`distributedServerConfig`, into the
  embedded dev `daemon.Options`, into both `server.Config` values, and (in dev mode) into
  the host-capacity probe so the dev worker advertises `runtime = host`.
- `sofa worker` gains `--allow-host-sandbox` (default `false`), wired into
  `hostCapacityFlags.AllowHostSandbox` (so `internal/sysinfo.Probe` appends `host` to the
  `runtime` attribute) and into `daemon.Options.AllowHostSandbox`.
- The standalone worker does **not** read `SOFA_ALLOW_HOST_SANDBOX` implicitly; the
  capability is a per-machine safety decision that must be stated on the worker command
  line (the server env variable is a control-plane convenience only). Documented in
  `research.md`.

## Non-Goals

- No `web/` change of any kind.
- No HCL schema/attribute change; `runtime = "host"` already decodes.
- No change to `wontonsched` scoring or to any scheduling dimension other than the new
  host-capability predicate.
- No change to container platform detection or to the container `RequiredArch` value.
- No change to lease TTL/heartbeat/fencing semantics.
- Not slice `066` (full placement planner) and not slice `063` (GPU devices).

## Acceptance Criteria

- A default distributed server rejects a host plan with 422 + the exact message; a server
  with `AllowHostSandbox: true` and `DevMode: false` creates the run (201); `DevMode: true`
  remains allowed.
- The registry grants a `RequireHostSandbox` claim only to a capable worker even when an
  incapable worker is less loaded, and never grants it when only incapable workers exist.
- `RegisterProcess` round-trips `AllowHostSandbox` through persistence and refresh.
- The daemon rejects/permits host `start_node`, `run_merge_candidate`, `execute_action`
  tool, and `poll_trap` probe exactly per `DevMode || AllowHostSandbox`.
- `--dev` forces the effective server flag to `true`; distributed `--allow-host-sandbox`
  and `SOFA_ALLOW_HOST_SANDBOX=true` set it; worker default stays `false` and the flag both
  advertises `host` in `runtime` and reaches `daemon.Options`.
- `gofmt -l .`, `go vet ./...`, `go test ./... -count=1` all pass; no `web/` diff.
