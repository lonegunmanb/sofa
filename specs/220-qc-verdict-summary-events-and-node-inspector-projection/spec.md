# Slice 220: Per-Round QC Verdict Summary Events (`sofa.qc.verdict`) and `NodeDetail` / WebUI Projection

**Issue**: #126
**Stage**: Stage 13 — Phase I (QC reliability & observability)
**Predecessor dependencies**: none (file-isolated from Slice 219; zero Actor / TLA+ / `wontonsched` changes)
**Scope**: strictly `internal/worker/runner/`, `internal/mcpserver/`, `internal/server/`, `internal/cli/`, `web/`

## Goal

After every QC round completes cleanly (`qcErr == nil`), emit one compact structured
`qc_verdict_summary` node log event carrying the round verdict (`pass`/`revise`), summary,
blocker/nit counts and the trimmed open-issues list. Project that event into:

1. A first-class SEP-3415 event `sofa.qc.verdict` (mirrored into `sofa.control.event`).
2. `GET /api/v1/runs/{run_id}/nodes/{node_id}` via a new `qc_verdicts` slice on
   `NodeDetailResponse` (projected from persisted node-log shards, surviving restart and
   cross-epoch).
3. A compact collapsible **QC Verdicts** bar at the top of `NodeInspectorDrawer.vue`.

## Functional Requirements

### FR-220-1 `QCRoundVerdictSummary` contract
- `internal/worker/runner/qc_verdict_summary.go` defines:
  - `QCRoundVerdictIssueSummary`: `id`, `criterion`, `code`, `severity`, `message`, `path`.
  - `QCRoundVerdictSummary`: `round`, `decision`, `summary`, `blocker_count`, `nit_count`,
    `issues`, `timestamp`.
  - `BuildQCRoundVerdictSummary(round int, verdict session.QCVerdict, openIssues []session.QCIssue) QCRoundVerdictSummary`.
  - `ParseQCRoundVerdictSummary(text string) (QCRoundVerdictSummary, bool)`.
- `blocker_count` counts open issues with `severity == "blocker"` or empty; `nit_count`
  counts non-blockers (`"nit"` / `"suggestion"`).
- `issues` only includes open (unresolved) issues, trimmed to the six fields.

### FR-220-2 Runner event emission
- `runQCRoundPhase` (`internal/worker/runner/run_phases.go`) emits `kind = "qc_verdict_summary"`
  through `st.req.OnEvent` when `qcErr == nil`, after the QC ledger is persisted.
- JSON-encoded summary is written to `Text`; redaction is applied downstream by the existing
  log sink / redact pipeline.
- Emission order/behavior must not change existing verdict handling.

### FR-220-3 SEP-3415 event catalog + idempotent ingestion
- `internal/mcpserver/event_ingestor.go`:
  - `EventQCVerdict = "sofa.qc.verdict"`.
  - Registered in `events/list` catalogue with filter schema (`run_id`, `node_addr`,
    `decision`).
  - Included in `sofa.control.event` aggregate.
  - `QCVerdictEventInput` + `RecordQCVerdict(ctx, ev)` writes one journal entry with
    deterministic `eventId = evt_qcverdict_<run_id>_<node_addr>_e<epoch>_r<round>`, so
    duplicate observations dedup in the journal.
  - `data` includes `run_id`, `node_addr`, `epoch`, `round`, `decision`, `summary`,
    `blocker_count`, `nit_count`, `issues`.

### FR-220-4 WSHub bridge
- `internal/server/ws_hub.go`: on node-log frames (`runner.EventsTopic`) whose `kind ==
  "qc_verdict_summary"`, asynchronously (non-blocking, without holding any lock and without
  calling `RunActor` RPC) parse the event text and invoke an `onQCVerdict` hook registered on
  the hub that forwards to `EventIngestor.RecordQCVerdict`.

### FR-220-5 REST projection
- `NodeDetailResponse` gains `QCVerdicts []runnerpkg.QCRoundVerdictSummary`
  (`json:"qc_verdicts,omitempty"`).
- `handleGetNode` projects all `qc_verdict_summary` log records across epochs, sorts by
  `(epoch, round)` ascending, deduplicates by `(epoch, round)`, and fills `QCVerdicts`.
- Nodes with no QC rounds omit the field (backward compatible).

### FR-220-6 Production wiring
- `internal/cli/server_cmd.go`: wire the `WSHub` QC verdict callback to
  `EventIngestor.RecordQCVerdict` on both server assembly paths.

### FR-220-7 Frontend
- `web/src/api/types.ts`: add `QCRoundVerdictIssueSummary`, `QCRoundVerdictSummary`, and
  optional `qc_verdicts?: QCRoundVerdictSummary[]` on `NodeDetailResponse`.
- `web/src/components/NodeInspectorDrawer.vue`: render a compact collapsible QC Verdicts bar
  when `qc_verdicts?.length`, showing the latest round's `PASS`/`REVISE` badge,
  blocker/nit counts, summary preview, and expandable per-issue one-liners. No render when empty.

## Non-Goals / Guardrails
- No edits to `internal/actor/*`, `nib/actor/*`, `nib/session/*`, `internal/session/*`,
  or `wontonsched`.
- Existing `LogEvent` serialization and `sofa.node.*` / `sofa.decision.*` / `sofa.worker.*`
  contracts unchanged.
- No synchronous `RunActor` RPC from WSHub callbacks.
