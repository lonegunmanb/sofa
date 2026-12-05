# Feature Specification — 067 Workers API, CLI & WebUI Observability

**Feature Branch**: `067-workers-api-cli-and-webui-observability`
**Slice Key**: `067-workers-api-cli-and-webui-observability`
**Status**: Implemented
**Input**: `docs/stage6/067-workers-api-cli-and-webui-observability.md`

## 1. Overview

Operators currently have no read-only view of the `ProcessRegistryActor` fleet. Placement
failures are only observable by tailing control-plane logs, and the `WAITING_HUMAN`/`FAILED`
symptoms of a drained or unhealthy worker are indistinguishable from an agent bug.

This slice exposes exactly one new read-only surface and two thin clients over it:

1. `GET /api/v1/workers` — a single REST snapshot derived from
   `ProcessRegistryActor.ListProcesses`.
2. `sofa workers list` — a terminal table (plus `--json`) over the same endpoint.
3. `WorkersView.vue` — a responsive, polling dashboard page for SRE and mobile operators.

No writes, no new actors, no new persisted state. The registry remains the single source of
truth; this slice is a projection.

## 2. Operator Stories

### Story A — SRE sees fleet capacity in the dashboard

As an SRE on call, I open `/#/workers` on a laptop and immediately see, per machine:
total/allocatable/used CPU and memory, active slots vs. max concurrency, which leases are
running which `run_id`/`node_addr`, the GPU group occupancy with unhealthy cards called out,
and whether a queue-#1 drain reservation is shadowing free capacity — so that I can tell
"fleet is full" apart from "fleet is broken" without reading logs.

### Story B — Terminal operator lists capacity

As an operator over SSH, I run `sofa workers list` (or `--all`, or `--json`) against the
control plane and get the same information as a stable, aligned table, including a
`Pending Queue` section with the six-dimension rejection funnel, so that I can diagnose a
stuck run from a terminal.

### Story C — Mobile touch flow

As an operator on a phone (`hover: none`), I tap a lease segment and get an inline ownership
strip with an explicit `跳转节点 ↗` button instead of an accidental navigation; I can expand
`Active Leases (N)` and tap a row for touch-precision selection.

## 3. Functional Requirements

- **FR-1** The endpoint MUST require the existing bearer token and MUST be registered inside
  the authenticated group of `buildPublicRouter` (`bearerAuthMiddleware`).
- **FR-2** A nil/absent `WorkerLister` MUST return HTTP `503` with a JSON error body, never a
  panic and never an empty `200`.
- **FR-3** By default the response MUST contain only `HEALTHY` and `SUSPECT` processes.
  `DEAD` records MUST appear only when `?include_dead=true` is supplied.
- **FR-4** `workers[]` MUST be sorted ascending by `process_id` (byte-wise), and each
  `active_leases[]` MUST be sorted ascending by `acquired_at`, tie-broken by `lease_key`, so
  that repeated snapshots are byte-identical for an unchanged fleet.
- **FR-5** `resources.used_milli_cpu` / `used_memory_bytes` MUST be the sum of the leases
  owned by that process only. `allocatable_*` MUST be passed through verbatim, never
  recomputed from usage.
- **FR-6** `devices[]` MUST be expanded one entry per
  `wontonsched.NodeDeviceGroup.Instances` entry, carrying `memory_bytes`/`is_mig` from the
  group `attributes` (`memory`, `is_mig`) and `leased_by_key`/`run_id`/`node_addr` only for
  device IDs actually held by one of that process's leases.
- **FR-7** The token `Reserved for Queue #1` MUST be used for a drain reservation. The bare
  word `Draining` MUST NOT appear as a status label. No fake locked GPU UUID may be invented.
- **FR-8** The endpoint MUST NOT expose environment variables, credentials, tokens, or any
  `attributes` key other than `os`, `arch`, `hostname`, `runtime`, and `meta.*`.
- **FR-9** The CLI MUST print the fixed header
  `PROCESS_ID  HOST/OS  STATUS  CPU (USED/ALLOC)  MEMORY (USED/ALLOC)  GPUS (USED/HEALTHY/TOTAL)  NOTES`,
  CPU as `<used> / <alloc>` in cores with one decimal, memory as GiB with one decimal.
- **FR-10** The CLI MUST print a `Pending Queue` section (with each claim and the six
  rejection counters) whenever `pending_queue_depth > 0`.
- **FR-11** `WorkersView` MUST poll every `5000 ms`, MUST never overlap requests, MUST pause
  while `document.hidden`, MUST refresh once on visibility restore, and MUST fully clean up
  on unmount. It MUST NOT open the global `sofa-events` WebSocket.
- **FR-12** The dashboard MUST render proportional per-lease CPU/memory segments with
  `min-width: 6px`, an amber hatched drain-reservation ghost of
  `min(remaining_pct, reserved_pct)`, a `Reserved for Queue #1` badge, a GPU group header
  `已占 X / 健康 Y · 队首预留需 Z 卡（顺风车可借余量: max(0, Y - X - Z) 卡）`, red
  `Unhealthy` tiles with `health_desc`, and runtime capability pills separated from `meta.*`.
- **FR-13** Desktop (`hover: hover`) MUST show a hover tooltip, cross-card highlight for
  leases sharing `run_id`, and click-through to
  `/runs/<run_id>?node=<node_addr>` (both URL-encoded). Touch (`hover: none`) MUST NOT
  navigate on first tap: it selects the lease and expands an inline ownership strip with a
  `跳转节点 ↗` button.
- **FR-14** The dashboard MUST NOT depend on a chart library; all visuals are pure HTML/CSS.

## 4. Deterministic Invariants

| # | Invariant |
|---|-----------|
| I-1 | `DEAD` records are hidden unless `include_dead=true`. |
| I-2 | `workers[]` and `active_leases[]` ordering is stable and total (`process_id`, then `acquired_at` + `lease_key`). |
| I-3 | `Reserved for Queue #1` is the only drain-reservation label; `Draining` never appears. |
| I-4 | No device tile ever invents a locked GPU UUID that is not in `devices[].id`. |
| I-5 | No unfiltered global WebSocket is opened by the workers view. |
| I-6 | No write path: the endpoint is `GET`-only and the CLI has no mutating flag. |

## 5. Failure Cases

| Case | Expected behaviour |
|------|--------------------|
| Missing/invalid bearer token | `401` JSON error; CLI exits non-zero with the existing `APIError` formatting. |
| Registry not configured (`Config.Workers == nil`, distributed mode without sidecar) | `503` JSON error, no panic. |
| Registry call fails | `500` JSON error with the failure message. |
| Empty fleet | `200` with `workers: []`, `pending_queue_depth: 0`, `pending_claims: []`, `active_drain: null`; CLI prints the header only; dashboard shows an empty state. |
| Fleet fully drained but nothing queued | `active_drain` present, `pending_queue_depth: 0`, no funnel panel. |

## 6. Acceptance Criteria → Test Mapping

| AC | Criterion | Test |
|----|-----------|------|
| AC-1 | Multi-machine snapshot contains CPU-only machine with two leases (`MergeActor` + `NodeActor`), GPU machine with healthy + unhealthy card, active drain reservation, and one pending claim with funnel counts. | `internal/server/workers_test.go: TestListWorkersSnapshot` |
| AC-2 | `DEAD` hidden by default, visible with `?include_dead=true`. | `TestListWorkersDeadFiltering` |
| AC-3 | Unknown/invalid token yields `401`. | `TestListWorkersUnauthorized` |
| AC-4 | Nil lister yields `503`. | `TestListWorkersRegistryUnconfigured` |
| AC-5 | Stable ordering by `process_id` and by `acquired_at`. | `TestListWorkersSnapshot` |
| AC-6 | Default table matches the frozen header, CPU/memory/GiB formatting, and notes. | `internal/cli/workers_cmd_test.go: TestWorkersListTable` |
| AC-7 | `--json` emits the raw envelope. | `TestWorkersListJSON` |
| AC-8 | `--all` sends `include_dead=true`. | `TestWorkersListAll` |
| AC-9 | `Pending Queue` section lists claims and six funnel counters. | `TestWorkersListPendingQueueFunnel` |
| AC-10 | CLI 401 exits non-zero with API error formatting. | `TestWorkersListUnauthorized` |
| AC-11 | Router parses `/workers` to `{ name: 'workers' }`. | `web/src/router.spec.ts` |
| AC-12 | `listWorkers()` hits `/api/v1/workers` and appends `?include_dead=true` on demand. | `web/src/api/client.spec.ts` |
| AC-13 | Proportional segments, `min-width: 6px`, and ghost width = `min(remaining, reserved)`. | `web/src/views/WorkersView.spec.ts: proportional segments` |
| AC-14 | `Reserved for Queue #1` present, no `Draining`, GPU header math correct. | `WorkersView.spec.ts: drain reservation terminology` |
| AC-15 | Desktop hover cross-card highlight + click-through URL encoding. | `WorkersView.spec.ts: desktop interaction` |
| AC-16 | Touch (`hover: none`) selects and expands ownership strip with `跳转节点 ↗`. | `WorkersView.spec.ts: touch interaction` |
| AC-17 | Funnel panel renders per-claim six-dimension badges and links back to the run node. | `WorkersView.spec.ts: placement funnel` |
| AC-18 | Capability pills separate `runtime`/`allow_host_sandbox` from `meta.*`; keyword/runtime filters and `Include Dead` toggle work. | `WorkersView.spec.ts: capability pills and filters` |
| AC-19 | Polling pauses on `document.hidden`, refreshes once on restore, cleans up on unmount, no WebSocket. | `WorkersView.spec.ts: visibility-aware polling` |

## 7. Out of Scope

- Mutating registry state (drain scheduling, claim cancellation, forced placement).
- Per-core/per-NUMA topology, historical time series, or Prometheus export.
- Any change to `ProcessRegistryActor` placement logic.
- Any new database, cache, or persisted projection.
