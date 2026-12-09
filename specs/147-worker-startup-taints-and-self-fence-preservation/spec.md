# Feature Specification: `sofa worker --taint` Startup Taints and `WorkerDaemon` `selfFenceAndRotate` Preservation

Feature branch: `147-worker-startup-taints-and-self-fence-preservation`
Blueprint: `docs/stage9/147-worker-startup-taints-and-self-fence-preservation.md`

## Summary

Slice 147 freezes the worker-process taint lifecycle:

1. **A real OS restart always starts from the declared startup taints.** `sofa worker` and the
   embedded `sofa server --dev` worker gain `--taint` (repeatable / comma-separated) with the
   `SOFA_WORKER_TAINTS` environment fallback. A fresh process allocates a fresh UUID
   `process_id`; without `--taint`/`SOFA_WORKER_TAINTS` its `InitialTaints` is `nil`, so a
   restarted worker is untainted by construction.
2. **A live process preserves dynamic taints across `selfFenceAndRotate`.** When the control
   plane declares the current `process_id` `DEAD` (network partition), the daemon rotates to a
   new `process_id`. The taints the operator applied through REST/MCP/CLI in the meantime must
   survive that rotation, because the OS process never restarted.

Dynamic taints are deliberately **never persisted to disk**: writing them to the host filesystem
would make them reappear after a genuine restart and violate "restart without `--taint` means no
taints".

Nothing in `internal/server/*`, `internal/mcpserver/*`, `web/*`, `internal/third_party/wontonsched`,
`ConfigActor`, `MCPEventJournalActor`, or the suspended Stage 7 Track A IM types is touched.

## User Stories

### US1 — Startup taint resolution with Fail-Closed parsing (P1)

As an operator I can start a worker with `--taint upgrading` (or `SOFA_WORKER_TAINTS`) so that a
machine boots straight into a drainable maintenance state.

- `sofa worker --taint` and `sofa server --dev --taint` accept repeated flags and/or comma-separated
  values (`--taint a --taint b,c`).
- `SOFA_WORKER_TAINTS` is the environment fallback. An explicit `--taint` always wins, including an
  explicitly empty value.
- Resolution runs **before** connecting Dapr or opening the BlobStore, and uses
  `internal/spec.NormalizeTaintSet` (token grammar + `<= 64` entries).
- Fail-Closed: `--taint ""`, `--taint "a,,b"`, `--taint "a,"` and an invalid token such as
  `--taint "bad taint"` are usage errors (exit code `2`). An environment value whose trimmed form
  is empty (unset or all whitespace) is an empty set.
- A non-`--dev` `sofa server --taint …` is a usage error (exit code `2`); only the dev stack embeds
  a worker that could carry startup taints.
- The resolved set flows into `daemon.Options.InitialTaints`. The first `RegisterProcess` carries it
  atomically, so a tainted idle worker immediately reports `drained` (`tainted_while_idle`) from the
  control plane.

### US2 — Startup taints are literal, never inherited from a previous process (P1)

As an operator, restarting a worker without `--taint` clears its taints even if the previous
process had dynamic taints.

- `New` seeds `currentTaints` from `slices.Clone(opts.InitialTaints)` (nil when none).
- `Start` sends `Taints: slices.Clone(currentTaints)` on the first `RegisterProcess`.
- Constructing a brand-new `WorkerDaemon` (a real restart allocates a new UUID) without
  `InitialTaints` registers **no** taints — nothing is read back from disk.

### US3 — Live-process `selfFenceAndRotate` inherits dynamic taints (P1)

As an operator my `PUT/PATCH /api/v1/workers/{id}/taints` survives a transient network partition
that made the control plane declare the worker `DEAD`.

- `heartbeatLoop` syncs `currentTaints = slices.Clone(resp.Taints)` whenever
  `resp != nil && resp.TaintsKnown` — on healthy heartbeats **and** on the `FenceRequired` DEAD
  heartbeat that triggers rotation.
- `TaintsKnown == false` (unknown `process_id`, e.g. the first re-registration after rotation
  timed out) must never overwrite `currentTaints`.
- `selfFenceAndRotate` re-registers `newPID` with `Taints: inheritedTaints` read under `d.mu`.
- A worker started with `InitialTaints` whose taints were cleared at runtime rotates to an
  **empty** taint set; the boot taint never resurrects.

## Functional Requirements

- **FR-1**: `ResolveWorkerTaints(flagValues []string, flagChanged bool, lookup func(string) (string, bool)) ([]string, error)`
  implements the precedence and Fail-Closed rules above and returns a normalized, deduplicated,
  ascending set (`nil` for an empty set).
- **FR-2**: `EnvWorkerTaints = "SOFA_WORKER_TAINTS"` is exported.
- **FR-3**: `daemon.Options.InitialTaints []string` seeds the in-memory authoritative set.
- **FR-4**: The daemon never writes taints to disk and never re-reads them on startup.
- **FR-5**: `HeartbeatResp.{Taints,TaintsKnown}` is the only runtime source of truth for
  `currentTaints`.
- **FR-6**: All new startup validation is a usage error (`exit 2`) before any side effect.

## Out of Scope

- REST/MCP taint writers (slice `148`), lifecycle event fan-out (`149`), CLI `workers taint` /
  `wait-idle` (`150`) and Web UI (`151`).
- Any change to `ProcessRegistryActor` (slice `145` already ships
  `HeartbeatResp.{Taints,TaintsKnown}`).
