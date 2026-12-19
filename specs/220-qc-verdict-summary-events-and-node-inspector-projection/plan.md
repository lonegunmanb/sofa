# Slice 220 Implementation Plan

## Confirmed Repository Coordinates (verified)

- `internal/worker/runner/run_phases.go`
  - `runQCRoundPhase` (lines 349-390): captures `qcRes, qcErr := r.runQCRound(...)`, persists
    `qcLedger` at ~line 375, handles `qcErr`, sets `st.lastQCSessionID = qcRes.SessionID`, then
    branches on `qcRes.Verdict.Decision != "revise"` (~line 384) and `handleQCRevise` (~line 387).
  - `emitGatekeeper` (lines 336-347) is the pattern for `st.req.OnEvent(harnessruntime.Event{...})`.
  - `harnessruntime.EventKind` is an int enum; `qc_verdict_summary` is NOT an existing EventKind.
  - `sofa_worker_executor.go` `harnessEventKindName` (line 2748-2796) maps EventKind → string and
    is used by `forwardHarnessEvents` (line ~2500) to publish `Type: "harness." + kind`.
  - To emit literal `kind = "qc_verdict_summary"` without touching `nib/harness/runtime` (forbidden),
    either: add a new `EventKind`? NO — forbidden dir. Alternative: extend `harnessEventPayload`
    / `harnessEventKindName`? `Kind` comes from `event.Kind`. We must emit a node log event with
    `kind: "qc_verdict_summary"`. Look for another path: check `forwardHarnessEvents` and whether
    `Event.Text` JSON can carry kind; OR see if `EventSessionWarning` etc. Are we allowed to add a
    kind in `internal/worker/runner` only? `harnessruntime.Event.Kind` is fixed enum. But
    `forwardHarnessEvents` computes `Kind: harnessEventKindName(event.Kind)` — we can special-case
    based on something? Actually cleanest within allowed dirs: check `nib/worker` EventSink output
    and `sofa_worker_executor.go` where OnEvent is set; we can add an exported helper / sentinel
    in runner. Possible: introduce a runner-level `EventKindQCVerdictSummary` handling by checking
    `event.SessionRole == "qc"` and text marker, OR more robustly: in `runQCRoundPhase`, if
    `st.req.OnEvent` directly corresponds to daemon bridge, we need the daemon bridge to emit
    `kind`. Since `sofa_worker_executor.go` IS in `internal/worker/runner/`, we CAN change
    `harnessEventKindName` and `forwardHarnessEvents`/`harnessEventPayloadFor` there. But
    `harnessruntime.Event` has no field for custom kind string. Check if there is an unused kind
    or add a convention: e.g. reuse `EventSessionWarning`? NO. Better: add a new exported event
    hook path: define in runner a `QCVerdictSummaryEventKind` and have `runQCRoundPhase` invoke
    `st.req.OnEvent(harnessruntime.Event{Kind: harnessruntime.EventUnspecified, ...})` then
    `harnessEventKindName(EventUnspecified)` returns "unspecified". Need to inspect how events
    reach LogEvent: find where `nibworker.Event` with Type `harness.<kind>` becomes LogEvent.Kind
    (strip "harness." prefix). Likely `strings.TrimPrefix(ev.Type, "harness.")`.
  - Next session MUST inspect: `internal/worker/runner/sofa_worker_executor.go` around 1800-1830
    and 2490-2560; search for `EventSink` / `nibworker.Event` consumer that converts to
    `LogEvent` (likely in `nib/worker/...` or `internal/worker/...`); and `internal/worker/runner/run_phases.go`
    349-395.
  - KEY CONFIRMED: `harnessEventPayload` has `Kind string` field (line ~2515). `forwardHarnessEvents`
    sets `Type: "harness." + harnessEventKindName(event.Kind)` and payload `Kind: harnessEventKindName(event.Kind)`.
    We can add a sentinel: e.g. in runner define `const EventKindQCVerdictSummary = harnessruntime.EventKind(-1)`
    and in `harnessEventKindName` return `"qc_verdict_summary"` for that sentinel. Then
    `runQCRoundPhase` emits `harnessruntime.Event{Kind: EventKindQCVerdictSummary, SessionRole:"qc", Round: st.qcRound, Text: string(json)}`.
    `forwardHarnessEvents` will produce `Type: "harness.qc_verdict_summary"` and payload `kind:
    "qc_verdict_summary"`. Verify consumer strips `harness.` to set LogEvent.Kind — likely via
    `sofa_worker_executor` -> `nibworker.Event` -> daemon `LogEvent`. Confirm in next session.

- `internal/mcpserver/event_ingestor.go`
  - Event constants lines 22-35. Add `EventQCVerdict = "sofa.qc.verdict"`.
  - `ObserveBoardMessage` (lines ~839-885) is template: locks `i.mu`, builds data map, calls
    `i.appendLocked(ctx, []mcpjournal.AppendEntry{{EventID, Name, Namespace, RunID, NodeAddr,
    Timestamp, Data}})`.
  - `appendLocked` (line 1225) requires non-empty EventID and calls `journal.Append`;
    `absorbAppendLocked` handles idempotent replay (returns without moving tail when no fresh
    entries). Journal actor itself dedups by EventID.
  - `events_rpc.go` `eventsCatalog()` (line 55) appends descriptors from
    `eventEventSchemaBuilder` methods: `runEventDescriptors`, `decisionEventDescriptors`,
    `nodeEventDescriptors`, `workerEventDescriptors`, `aggregateEventDescriptor` (lines 55-225).
    Add `qcVerdictEventDescriptor()` into catalog (and maybe add `decision` filter to aggregate
    schema if desired). `matchesEventFilter` (line ~1402) handles per-name filters;
    `matchesEventNameFilter` (line ~1462) add `case EventQCVerdict: return listMatches(args,
    "decision", asString(data["decision"]))`. `EventControlAggregate` already passes any
    entry.Name (only filters if `event_names` given), so adding to catalog + RecordQCVerdict is
    enough for aggregate; no `entry.Name` whitelist in appendLocked.
  - Need `QCVerdictEventInput` struct (RunID, Namespace, NodeAddr, Epoch, Round, Decision,
    Summary, BlockerCount, NitCount, Issues) + `RecordQCVerdict(ctx, ev)` with deterministic
    eventId `fmt.Sprintf("evt_qcverdict_%s_%s_e%d_r%d", ev.RunID, ev.NodeAddr, ev.Epoch, ev.Round)`
    (sanitize? spec says exactly `evt_qcverdict_<run_id>_<node_addr>_e<epoch>_r<round>`).
    Lock `i.mu`; write data keys `run_id`, `node_addr`, `epoch`, `round`, `decision`, `summary`,
    `blocker_count`, `nit_count`, `issues`; set Namespace, RunID, NodeAddr on entry so common
    filters work.

- `internal/server/ws_hub.go`
  - `WSHub` struct lines 58-64: `mu`, `clients`, `closed`, `bufferSize`. Add `onQCVerdict func(ctx, mcpserver.QCVerdictEventInput)` or similar.
  - `HandlePubSubEvent` (lines 202-243): decodes generic `meta` incl. `Kind`, `RunID`, `NodeAddr`,
    `Epoch`, `Timestamp`, then `h.Publish(...)`. Node log events arrive on `runner.EventsTopic`
    with JSON `{"kind":"qc_verdict_summary","text":"<json>","run_id":...,"node_addr":...,"epoch":...}`.
  - Requirement: detect `kind == "qc_verdict_summary"` in node log broadcast path, parse text
    asynchronously non-blocking, invoke registered callback WITHOUT holding lock and WITHOUT
    RunActor RPC.
  - Design: add `SetOnQCVerdict(func(context.Context, mcpserver.QCVerdictEventInput))` on WSHub
    with internal lock (store callback). In `HandlePubSubEvent`, for topic == runner.EventsTopic,
    if meta.Kind == "qc_verdict_summary" and callback non-nil: spawn goroutine (or call async
    enqueue) that parses record's Text with `runner.ParseQCRoundVerdictSummary` and invokes
    callback with `context.Background()` + timeout. Must not hold `h.mu`. Note `observeForEvents`
    in server.go HandlePubSubEvent runs earlier but is separate; the spec explicitly wants WSHub
    callback wired in `server_cmd.go`. So add `hub.SetOnQCVerdict(...)` after `server.New(...)`
    reading `srv.Events()` (there is `srv.Events()` returning `s.mcpEvents` at server.go:500 —
    confirmed grep "mcpEvents" line 500 `return s.mcpEvents`). In server_cmd both `newDevServer`
    (around line 1344-1380) and distributed server (around 1654-1690) create `srv`; after
    `server.New(...)` returns `srv, err := ...`, add:
    `if ing := srv.Events(); ing != nil { srv.Hub().SetOnQCVerdict(func(ctx context.Context, ev mcpserver.QCVerdictEventInput) { _ = ing.RecordQCVerdict(ctx, ev) }) }`
    Ensure ctx import present. (Verify `srv.Events()` signature at server.go ~500.)

- `internal/server/handlers.go`
  - `NodeDetailResponse` struct lines 445-481: add
    `QCVerdicts []runnerpkg.QCRoundVerdictSummary `json:"qc_verdicts,omitempty"`` (runnerpkg alias
    already imported/used for NodeOutcome — confirmed `runnerpkg.NodeOutcome` at line ~473).
  - `handleGetNode` lines 1293-1360: after `applyNodeActorState`/`applyNibTaskRuntime` etc. and
    before `writeJSON`, project QCVerdicts from persisted log shards.
  - Need helper reading shards for epochs. `readNodeLogShard(ctx, runID, canonical, epoch)` exists
    at handlers.go:1845; `splitNDJSONLines` at 1789. To enumerate epochs: determine max epoch from
    `detail.CurrentEpoch` (or `summary.CurrentEpoch`), iterate 1..maxEpoch; read each shard (skip
    not-found errors via errors.Is(err, blob.ErrNotFound?) — check BlobStore Get error type used
    elsewhere, maybe `os.ErrNotExist` or `blob.ErrNotFound`; grep in next session). Parse each
    line into a minimal struct `{Kind string; Text string; Epoch uint64; Round int}`; for lines
    with Kind == "qc_verdict_summary", call `runnerpkg.ParseQCRoundVerdictSummary(line.Text)`;
    if ok: set summary timestamp if zero from line timestamp? Spec: QCRoundVerdictSummary includes
    timestamp (built by runner at emit time); parse should preserve it. Dedup by (epoch, round)
    sorted ascending by (epoch, round). Determine epoch for summary: use shard epoch (or line
    epoch). Note `QCRoundVerdictSummary` has no epoch field per spec (only round, decision,
    summary, blocker_count, nit_count, issues, timestamp). The projection sorts/dedups by
    (epoch, round); store epoch transiently in a helper struct then emit sorted values.
  - Guard: only project when not boardOnly? Board projection skips archive reads
    ("never opens current epoch's log archive"), so skip when `boardOnly` true, and when
    `s.cfg.BlobStore == nil` or canonical empty.
  - Be careful of `detail.CurrentEpoch` possibly updated by `applyNodeActorState`; maxEpoch should
    be at least `detail.CurrentEpoch`, and possibly shards exist for older epochs 1..maxEpoch.

- `internal/cli/server_cmd.go`
  - `newDevServer` around lines 1334-1410; distributed server around lines 1650-1720. Both call
    `server.New(...)`. Need to wire `srv.Hub().SetOnQCVerdict` to `srv.Events().RecordQCVerdict`
    after server creation. `server.Server.Hub()` confirmed at server.go:678; `srv.Events()`
    (grep showed line 500 `return s.mcpEvents`) — verify method name near server.go:495-505.

- `internal/worker/runner/qc_verdict_summary.go` (new)
  - `QCRoundVerdictIssueSummary` fields: ID `json:"id"`, Criterion `json:"criterion"`,
    Code `json:"code"`, Severity `json:"severity"`, Message `json:"message"`,
    Path `json:"path,omitempty"`.
  - `QCRoundVerdictSummary` fields: Round `json:"round"`, Decision `json:"decision"`,
    Summary `json:"summary"`, BlockerCount `json:"blocker_count"`, NitCount `json:"nit_count"`,
    Issues `[]QCRoundVerdictIssueSummary `json:"issues,omitempty"`` (or non-omitempty? Spec data
    json has issues; use `json:"issues"` maybe with non-nil empty slice — decide; use
    `json:"issues"` so data always includes issues array). Timestamp `time.Time
    `json:"timestamp"`` (or RFC3339; field name per spec `timestamp`).
  - `BuildQCRoundVerdictSummary(round int, verdict session.QCVerdict, openIssues []session.QCIssue) QCRoundVerdictSummary`:
    - Only open issues (`!issue.Resolved`).
    - severity default/empty or "blocker" counts blocker; others ("nit","suggestion", etc.)
      count nit. Spec: blocker_count counts severity=="blocker" or empty; nit_count counts
      non-blockers ("nit"/"suggestion"). Treat anything not blocker as nit.
    - Map each to QCRoundVerdictIssueSummary (ID, Criterion, Code, Severity (default "blocker"
      if empty? keep original or normalize? Spec issues item includes severity; keep normalized
      maybe "blocker" when empty), Message, Path).
    - Timestamp: time.Now().UTC() (runner production code; not domain pkg; allowed). Tests may
      prefer deterministic but pure function spec includes timestamp. Could accept now? Spec
      signature fixed: `BuildQCRoundVerdictSummary(round int, verdict, openIssues)`. Use
      time.Now().UTC(). Tests can assert non-zero/within window.
  - `ParseQCRoundVerdictSummary(text string) (QCRoundVerdictSummary, bool)`: trim; json.Unmarshal;
    require non-empty Decision or Round > 0? Return false on invalid JSON or empty decision.
  - Export helper to build `QCVerdictEventInput`? server WS parsing needs run/node/epoch from
    log record plus summary from text.

- `internal/server/ws_hub.go` callback must avoid blocking: publish remains sync; callback in
  goroutine. Also ensure `HandlePubSubEvent` parses text only when kind matches; keep normal
  publish path unchanged.

- Frontend:
  - `web/src/api/types.ts` around line 622 `NodeDetailResponse`: add interfaces + optional field.
  - `web/src/components/NodeInspectorDrawer.vue`: template begins line 661; header lines 661-700;
    add compact collapsible section near top (after drawer header/status, before QC Session or
    Board Conversation). Need to read template lines 661-760 in fresh session. Use local ref
    `showQCVerdicts = ref(false)`; computed `latestQCVerdict` (last item in `detail.qc_verdicts`,
    or sort by round/timestamp); computed `qcVerdictIssues` etc. Render only when
    `currentDetail?.qc_verdicts?.length`. Badge PASS (decision==='pass') / REVISE else; counts
    blocker/nit; summary; expandable issue list single-line (`path: message` or criterion/code).
    Add data-testid hooks e.g. `qc-verdicts`, `qc-verdict-badge`, `qc-verdict-toggle`.

## Old-Path Parity Table

| Existing behavior / flag / field | Production caller | Preserved? | Verification |
|---|---|---|---|
| `qcRes.Verdict.Decision != "revise"` returns loopNext unchanged | `runQCRoundPhase` run_phases.go | Yes — emission added before branch, no control flow change | existing `qc_negotiation_test.go` + new test |
| `persistQCLedger` before verdict handling | `runQCRoundPhase` run_phases.go | Yes — emission occurs after persist, before error/verdict branch | existing tests |
| `NodeDetailResponse` JSON fields (all existing) | `handleGetNode` handlers.go | Yes — only additive `qc_verdicts,omitempty` | existing server tests + new compat test |
| `EventControlAggregate` / `sofa-node-events` contracts | `events_rpc.go`, `event_ingestor.go` | Yes — additive event only | existing sep3415 tests + new |
| `HandlePubSubEvent` publish path and topic routing | `ws_hub.go` | Yes — normal Publish untouched; QC callback only for `qc_verdict_summary` | ws_hub_test + new |
| `NodeInspectorDrawer` layout when no QC verdicts | NodeInspectorDrawer.vue | Yes — section not rendered when `qc_verdicts` absent/empty | existing web tests + new |
| `server.New` / `newDevServer` / distributed server wiring | server_cmd.go | Yes — callback optional, no-op when ingestor absent | cli tests + new wiring assertion |

## Next Steps (fresh session)
1. Inspect `sofa_worker_executor.go` lines 2490-2560 + consumer mapping `nibworker.Event` → `LogEvent` to confirm sentinel EventKind → `kind: "qc_verdict_summary"` flow. If not viable, find actual OnEvent→LogEvent conversion point within allowed dirs (`internal/worker/runner/` only; nib/worker is outside allowed writable paths? Wait allowed paths `**`, but user says stay strictly within internal/worker/runner, internal/mcpserver, internal/server, internal/cli, web — so do NOT edit nib/worker. Must solve inside internal/worker/runner: configurable kind mapping in `harnessEventKindName` with sentinel kind is inside runner; consumer likely in nib/worker but generic prefix stripping should yield kind).
2. Confirm `Events()` method name in server.Server and blob not-found error type.
3. Implement production changes + tests; run targeted tests, frontend build; write tasks.md all `[x]`; write summary.md.
