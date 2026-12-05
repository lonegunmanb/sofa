# Research — 067 Workers API, CLI & WebUI Observability

## R-1 Why pure HTML/CSS proportional segments beat a chart library

**Decision**: Render each lease as an absolutely simple `<div>` whose inline `width` is a
computed percentage; stack them in a flex row; paint the drain reservation as a second,
hatched layer.

**Rationale**

1. The visual is a *share-of-a-single-bar* (part-to-whole, one dimension per row), not a
   time series or a scatter. A chart library would add 40–150 KB gzipped for a `<div>`.
2. The dashboard already ships CodeMirror and a DAG canvas; adding a chart engine would
   grow the shell chunk for a page most operators open once per incident.
3. `min-width: 6px` per segment — required so that a 0.3-core lease is still *tappable* — is
   trivial in CSS and awkward with SVG/canvas scales.
4. Testing is numeric: Vitest asserts `style="width: 25%"` directly, with no canvas
   snapshotting or `getBoundingClientRect` fudging (jsdom reports zeros).
5. The drain ghost must overlap the used bar as a translucent hatch of
   `min(remaining, reserved)`, which is a CSS `background-image: repeating-linear-gradient`
   over an absolutely positioned layer — no library models this natively.

**Rejected alternatives**: ECharts (heavy, canvas, inaccessible), Chart.js (canvas,
tooltip-driven, no touch ownership strip), inline SVG (scales fine but events still need the
same handlers; more markup than a `div`).

## R-2 Why 5s visibility-aware polling beats WebSocket

**Decision**: `setInterval(loadWorkers, 5000)` guarded by `document.hidden` and an in-flight
flag; one immediate refresh on `visibilitychange → visible`; `clearInterval` on unmount.

**Rationale**

1. **Payload character**: the fleet snapshot is a full, small (single-digit KB) projection
   that is already cheap to compute (`ListProcesses` is an in-memory actor call). Polling a
   whole snapshot is simpler and inherently free of state-reconciliation bugs.
2. **No global WS**: the existing `sofa-events` socket is *run-scoped* and its topic filter
   already costs control-plane work. Opening it unfiltered for a fleet view would fan out
   every run event to every dashboard tab — explicitly forbidden by the blueprint.
3. **Battery / mobile**: a 5s timer that stops when the tab is hidden costs nothing on a
   phone that has been backgrounded; a WebSocket keeps a TCP connection and reconnection
   logic alive.
4. **Backpressure**: the in-flight guard means a slow control plane degrades to a longer
   effective interval instead of queueing requests.
5. **Observability consistency**: CLI and WebUI read the same endpoint, so behaviour
   differences between the two clients are structurally impossible.

**Rejected alternatives**: WS topic `workers` (needs new fan-out, new auth path, new
backpressure rules, and a new event type — a much larger slice); Server-Sent Events (same
new server machinery, no benefit over polling for a 5s cadence); `fetch` on focus only (too
stale during an incident).

## R-3 How `used_*` is derived from leases

`ProcessRegistryActor.ListProcesses` returns the *whole* fleet: `Processes`, `Leases`, and
`PendingQueue`. The handler groups leases by `SlotLease.ProcessID` once (single pass,
`O(leases)`), then per process:

```text
used_milli_cpu    = Σ lease.MilliCPU        for lease.ProcessID == process.ProcessID
used_memory_bytes = Σ lease.MemoryBytes     for lease.ProcessID == process.ProcessID
active_leases     = sorted(leases where ProcessID == process.ProcessID, by AcquiredAt, LeaseKey)
```

Important properties:

- `allocatable_*` is **passed through** from `ProcessRecord`. Recomputing it from usage
  would mask a mis-registered node and break the "fleet is full vs. fleet is broken"
  distinction.
- `active_slots` and `max_concurrency` are passed through too; they can legitimately
  disagree with the lease count during a probe interval, and surfacing that disagreement is
  the point of the view.
- Device ownership is derived from `SlotLease.DeviceIDs` (already allocated), not from
  `AllocatedDevices`, so the view reflects *committed* GPU holding. A device listed in
  `DeviceIDs` whose tile is currently `Healthy == false` still shows as leased and red —
  both facts matter during triage.
- `requested_gpu_count` for a drain reservation or pending claim is
  `Σ RequestedDevices[i].Count`, so a mixed request (`2 × nvidia/gpu`, `1 × nvidia/mig`)
  reports `3`.
- `Reserved for Queue #1` is set only on the process whose `ProcessID` equals
  `ActiveDrain.TargetProcessID`; every other worker renders no reservation, which prevents
  the "everything looks drained" misread.

## R-4 Attribute allow-list

`ProcessRecord.Attributes` is populated by `internal/sysinfo` with `os`, `arch`, `hostname`,
`cpu.cores`, `cpu.model`, `memory.total`, `runtime`, and `meta.<key>`. The handler copies
only `os`, `arch`, `hostname`, `runtime`, and `meta.*`. `runtime` is a comma-joined string
(e.g. `docker,podman` or `host`), so the UI splits it into individual pills and derives a
`host-sandbox` pill from `AllowHostSandbox` rather than from the string — the string is
advisory, the boolean is the gate that placement actually enforces.

## R-5 CLI formatting decisions

- **Cores with one decimal**: scheduler math is in milli-CPU; operators reason in cores.
  `3.5 / 16.0` is unambiguous and avoids `3500m` noise in a fleet table.
- **GiB with one decimal**: memory is bytes on the wire; GiB matches `kubectl describe node`
  muscle memory. One decimal keeps the column width stable.
- **GPUs as `used/healthy/total`**: three numbers on one token answer both "is anything
  running" and "is anything broken" at a glance.
- **Notes** are derived, not free-form: `reserved-queue-#1` and `host-enabled` are the two
  facts that change placement, joined with `,` and rendered as `-` when empty.
- **Tabwriter** with two spaces of padding keeps the block copy-pasteable into an incident
  channel; tests assert on substrings rather than exact column positions so padding changes
  are not brittle.
- **Funnel summary** reuses `registry.PlacementRejections.Summary()` verbatim
  (`unhealthy_or_dead=… host_disabled=… constraint=… cpu_memory=… device=… active_drain=…`)
  so the CLI and the control-plane logs speak the same vocabulary.

## R-6 Touch vs. desktop detection

`window.matchMedia('(hover: hover)')` is the standards-based signal. `hover: none` (phones,
tablets, some kiosks) takes the two-step path: first tap selects a lease and expands an
inline ownership strip, second explicit tap on `跳转节点 ↗` navigates. This prevents the
classic mobile misfire where a scroll gesture is interpreted as a card tap and the operator
loses their place. Tests stub `matchMedia` (the same pattern already used by
`NodeDivergeModal.spec.ts`) so both branches are exercisable in jsdom.
