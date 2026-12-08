# Implementation Plan: `sofa.node.state_changed` for Every Node Status Transition (`fix-issue23-node-state-changed-event`)

**Branch**: `fix-issue23-node-state-changed-event` | **Date**: 2026-12-08 | **Spec**: [spec.md](spec.md)

## Summary

Add a seventh fine-grained SEP-3415 event, `sofa.node.state_changed`, to the zero-intrusion
`EventIngestor` state-diff projection. Every observed node status transition appends one
deterministic journal entry; the first observation per run remains a silent baseline; a node that
appears after the baseline reports `prev_status: ""`. `mcpserver.NodeObservation` gains
`NodeKind`/`WorkBranch`/`ErrorMessage`, populated in `internal/server/ws_hub.go` from
`run.NodeRunSummary`. `events/list`, `events/poll`, `events/stream`, the `sofa.control.event`
umbrella, and webhook subscriptions all see the event because they share `matchesEventFilter`.
`sofa events watch` gains `--node` and extends `--target-state` to node statuses, with usage-error
validation before any HTTP call.

## Technical Context

- **Language**: Go 1.27, `internal/mcpserver` (pure event projection), `internal/server` (pubsub
  observation projection), `internal/cli` (wire client).
- **Touhed files**:
  - `internal/mcpserver/event_ingestor.go` — constant, `NodeObservation` fields, transition diff,
    run-scoped ordinal ledger + ledger-status baseline reconciliation, `nodeErrorSummary`,
    `matchesEventFilter` target-state handling.
  - `internal/mcpserver/events_rpc.go` — `events/list` descriptor + aggregate `node_addr` filter.
  - `internal/server/ws_hub.go` — `NodeKind`, `WorkBranch`, `ErrorMessage` projection.
  - `internal/cli/events_cmd.go` — `eventNodeStateChanged`, `--node`, filter-combination validation,
    subscription argument construction.
  - Tests: `internal/mcpserver/node_state_changed_internal_test.go`,
    `internal/mcpserver/node_state_changed_wire_test.go`,
    `internal/mcpserver/node_state_changed_webhook_test.go`,
    `internal/server/mcp_event_observation_test.go`,
    `internal/cli/events_cmd_node_test.go`; plus existing catalogue/aggregate assertions updated for
    the eighth descriptor and the mandated `error_message` payload field.
- **Not touched**: Stage 7 Track A `082`–`093` IM code, `internal/cli/command.go`,
  `internal/worker/daemon/*`, any Actor state machine.

## Design Decisions

1. **Ledger-derived ordinal identity**: node event id is `evt_node_<run>_<node>_<status>_<ordinal>`.
   The ordinal is deliberately *not* a process-local counter. A local counter is path dependent: if
   replica A observes `PENDING → QUEUED_SLOT → RUNNING → FAILED` and replica B (having missed
   `QUEUED_SLOT`) observes `PENDING → RUNNING → FAILED`, counters mint `FAILED_3` and `FAILED_2` for
   one logical transition and the journal stores both. Instead `nextNodeOrdinalLocked` computes
   `1 + max committed ordinal` for that `(run_id, node_addr, status)` from the same ledger scan that
   seeds the run-status ordinal, so the id is a pure function of committed state and is identical for
   every replica regardless of what each one happened to observe, and regardless of interleaving.
   Per-status keys (`nodeStatusKey(addr, status)`) mean a recurrence counts its own earlier
   occurrences and mints the next ordinal. The ledger is run-scoped and is never pruned when an
   address leaves the snapshot (cascade resets remove dynamic and serialized instances from run
   state), and the baseline seeds it for addresses already absent from the snapshot, so a rebirth at
   a known address continues above its recorded ordinal instead of colliding with the first birth's
   id. When an address has **no** retained entry, the ordinal floors at `nodeHighWater + 1` — the
   highest ordinal retained anywhere in the run — so a reappearance after that address's own entries
   aged out still mints a fresh id; the floor is read from the same ledger, so both replicas compute
   it identically. Retention is the honest limit of a retained-ledger scheme: once the occurrences a
   decision depends on are gone (partially, so one status ordinal disappears while a sibling entry
   keeps the address "retained", or wholly, so every occurrence of the run is truncated) the ordinal
   can be minted again and journal dedup may swallow that append. Both cases are stated as the
   documented retention boundary in `spec.md` FR-004 rather than left implied; closing them needs a
   durable per-`(run_id, node_addr)` high-water mark in the journal actor, which is a separate
   subsystem and therefore its own slice. A replay after a failed append rebuilds the same id and the journal dedups it.
2. **Replica convergence by authoritative comparison, and suppression that never hides attention**:
   the ledger scan records, per address, the `(prev_status, status, epoch)` identity of the
   **newest committed** transition (`nodeLatest`, taken from the highest `entry.Seq`, not the highest
   ordinal — ordinals are now per status). The baseline always records the observed snapshot status
   *verbatim*: choosing the "newer" of two statuses is wrong in both directions — it turns an
   unchanged snapshot into a phantom transition, and it swallows a real return to the previously
   committed status. Before publishing, the ingestor compares its own `(prev_status, status, epoch)`
   triple against `nodeLatest[addr]` and requires that the address **existed in the previous
   snapshot**: an exact match is the only case where the ledger provably already holds that logical
   transition, and a birth or a reappearance is therefore never suppressed. Identity alone is *not*
   sufficient evidence, because the same triple legitimately recurs (a node can return to `RUNNING`
   unobserved and go `PAUSED` again), so the comparison is also **ordered against this process's
   baseline**: `nodeSeed` carries the ledger sequence an entry was committed at, `nodeWatermark[addr]`
   records the highest sequence already seen for that address when the process baselined, and
   suppression additionally requires `seed.seq > watermark`. Only that proves the replica is catching
   up on a transition committed after it seeded; an entry at or below the watermark predates the
   baseline snapshot, so the observation is published and the contract is at-least-once rather than
   at-most-once. This is the same consistency boundary as `sofa.run.state_changed` — identity derives
   from the shared journal, suppression needs local ordering evidence — and it deliberately does not
   claim distributed agreement about which of two observations of the same status is newer.
   Suppression skips *only* the `sofa.node.state_changed` append — it does not `continue` the loop —
   so `attentionReason` always runs. Attention is an independent judgement (a replica may have observed the epoch bump
   that the committing replica never saw) with its own content-derived id and journal dedup, and
   suppressing it on a redundant state append loses a rework event.
3. **Status-only trigger**: status changes (and post-baseline node births) emit. An epoch bump with
   the same status does not, because `sofa.node.attention_needed` already reports rework; the epoch
   is still carried in every payload so consumers can correlate.
4. **Server-side filtering**: `target_states` is applied to `EventNodeStateChanged` exactly like
   `EventRunStateChanged`; the generic `node_addr` filter already covers node entries. Because poll,
   stream, and webhook all funnel through `matchesEventFilter`, no delivery path needs its own filter.
5. **CLI filter placement**: the CLI only validates locally and forwards `node_addr`,
   `target_states`, and `event_names` as SEP-3415 subscription `arguments`; all filtering happens
   server-side in the subscription (the handler never drops events itself). `--node`/`--target-state`
   compatibility is decided over the selection as a whole (any node-scoped event or the explicit
   aggregate makes `--node` valid), not per element, so mixed selections such as
   `--event sofa.run.state_changed,sofa.node.state_changed --node x` stay usable. With `--node` and
   no `--event`, the aggregate subscription is narrowed to the three node-scoped events so run-level
   events are not silently dropped by the `node_addr` filter. When `--node` is combined with an
   **explicit** aggregate, the subscription is resolved to `sofa.control.event` + `node_addr` +
   `event_names = nodeScopedEventNames()`. Forwarding only the names selected alongside the aggregate
   is unsatisfiable — `--event sofa.control.event,sofa.run.state_changed --node x` would send
   `event_names=[sofa.run.state_changed]`, which the server rejects for the run occurrence and drops
   for every node occurrence by name — while dropping `event_names` altogether (the earlier
   resolution) is over-broad: both decision event types also carry `node_addr`, so an address match
   could satisfy a `--once` watch with an event `--node` never selects. The node-scoped subset is the
   only form that is both satisfiable for the selection and restricted to what `--node` means.
6. **Content-aware failure summary**: `error_message` is projected through `nodeErrorSummary`, a pure
   helper that is *structurally* content aware rather than length based. It normalises line endings,
   keeps only the leading human-readable prose, and stops at the first diagnostic boundary — a blank
   separator, an indented stack frame, a `stdout:`/`stderr:`/`output:` marker, `panic:`,
   `Traceback`, `goroutine `, or a `---`/`===`/code-fence rule. This matters because
   `formatGatekeeperFailurePrompt` writes a short header followed by the raw captured output under
   `- stdout:`/`- stderr:`, so short stdout and early stack frames would otherwise survive a purely
   size-based cut. When no prose survives, a fixed safe reason is published so the key stays present
   but never carries diagnostics. The surviving prose is then collapsed and truncated on a rune
   boundary with an explicit `...` marker reserved *inside* the `maxNodeErrorSummary` (200) budget,
   so the complete returned summary is never longer than the declared bound. `""` in yields `""` out.
   The boundary of this decision is the projection: it removes diagnostics that are structurally
   separable from the prose. Reasons that embed captured output with no structural boundary are a
   producer-side concern — normalising every `ErrorMessage` producer in the repository (the inline QC
   verdict summary in `worker_runner.go`, the unlabelled merge output from `integrationConflictDetails`
   in `internal/git/cli.go`) is explicitly **out of scope** for this slice, matching the agreed
   consistency boundary rather than turning one event field into a repo-wide parser.
7. **Deletion silencing**: `ObserveRun` marks `DELETING`/`DELETED` snapshots as non-node-transition
   (`nodeEventsSuppressed`). The node loop still records `cur.nodes`/`nodeOrdinals` so the diff baseline
   follows the snapshot, but it appends neither `EventNodeStateChanged` nor `EventNodeAttention`, so
   retained node summaries cannot synthesize transitions or replay rework during (or after) deletion.
   The run-status branch is untouched, so run lifecycle events keep flowing.

## Constitution Check

- **Principle I (Spec-First)**: `spec.md`, `plan.md`, `tasks.md` authored before production edits.
- **Principle II (Strict TDD)**: Red-phase tests precede every production change; the focused
  suites are executed and confirmed failing first.
- **Principle III (Pure Core & Real Boundaries)**: the diff/ordinal logic stays inside the pure
  `EventIngestor`; the server only projects `run.NodeRunSummary`; no actor or Dapr coupling added.
- **Principle V (Parity)**: the projection is identical for every replica because ordinals come from
  the shared journal, not process-local counters.
- **Principle VI (Research-First & Surgical Sizing)**: inspected `event_ingestor.go`,
  `events_rpc.go`, `ws_hub.go`, `events_cmd.go`, `run.NodeRunSummary`, and the existing test doubles
  before scoping; the slice touches only the event projection, the observation projection, and the
  watch command.

## Complexity Tracking

No constitution exceptions required.

## Verification

- `go run ./scripts/check-go-quality.go`
- `go test ./internal/mcpserver/... ./internal/server/... ./internal/cli/... -count=1`
- `go test ./... -count=1`
