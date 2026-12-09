# Feature Specification: CLI Worker Taint Control and Zero-Race Drain Wait

Feature branch: `150-cli-workers-taint-untaint-wait-idle-and-events-watch`
Blueprint: `docs/stage9/150-cli-workers-taint-untaint-wait-idle-and-events-watch.md`
Upstream design: `docs/stage9/worker-taints-tolerations-and-lifecycle-events-design.md` §2.7
Prerequisites: slice `148` (`PUT` / `PATCH /api/v1/workers/{process_id}/taints`, `taints` + `tainted`
projections on `GET /api/v1/workers`) and slice `149` (four `sofa.worker.*` SEP-3415 events).

## Summary

Ops and automation need to drain a machine without racing the control plane. This slice ships a
single-package, wire-only CLI surface:

1. `sofa workers list` gains a `TAINTS` column and a `tainted=<N>` placement-funnel dimension;
2. `sofa workers taint` / `sofa workers untaint` write the taint set over the REST API shipped by
   `148`, optionally blocking until drained;
3. `sofa workers wait-idle` implements the linearizable **Subscribe-Before-Snapshot** drain wait with
   a dedicated exit code `3` (`ExitTaintsCleared`); and
4. `sofa events watch` can subscribe to the four worker lifecycle events with `--worker` and
   `--tainted-only` filters.

The whole slice lives in `internal/cli/` (plus the four new event-name constants it needs). It never
imports `internal/mcpserver` (the CLI stays a wire-protocol client), never touches `internal/actor/*`,
`internal/third_party/wontonsched`, `ConfigActor`, `MCPEventJournalActor`, `web/*`, or the suspended
Stage 7 Track A (`082`–`093`) IM types.

## User Stories

### US1 — `workers list` taint visibility (P2)

As an operator I see at a glance which machines are under maintenance and how many queued claims the
taint funnel is holding back.

- The table header puts `TAINTS` immediately right of `STATUS`. Slice `141` has **not** landed in this
  branch, so the exact header is
  `PROCESS_ID HOST/OS IP STATUS TAINTS CPU (USED/ALLOC) MEMORY (USED/ALLOC) GPUS (USED/HEALTHY/TOTAL) NOTES`.
  A later `141` merge keeps `TAINTS` left of `RUNTIMES`, which this ordering already satisfies.
- A tainted worker renders its taints as an ascending comma-joined token list (`canary,upgrading`);
  an untainted worker renders `-`.
- `Pending Queue` renders `placementRejectionsEntry.Tainted` (`json:"tainted"`) and `Summary()` emits
  `unhealthy_or_dead=%d host_disabled=%d tainted=%d constraint=%d cpu_memory=%d device=%d active_drain=%d`,
  matching `registry.PlacementRejections.Summary`.

### US2 — `sofa workers taint` / `untaint` (P1)

As an operator I mutate one worker's taint set without hand-crafting HTTP requests.

- `sofa workers taint <process_id> <taint>... [--replace] [--wait] [--timeout <dur>] [--json]`
  - Positional taints may also be comma-separated (`w1 upgrading,canary`).
  - Every token is pre-validated client-side with `spec.NormalizeTaintSet`; an invalid token is a
    usage error (exit `2`) raised before any network call.
  - Default is `PATCH /api/v1/workers/{id}/taints` with `{"add": [...]}`; `--replace` is
    `PUT /api/v1/workers/{id}/taints` with `{"taints": [...]}` (the normalized ascending set).
  - Without `--wait` the command prints one human-readable confirmation line carrying the resulting
    `taints` and `active_slots`, or one compact JSON object with `--json`.
  - With `--wait` the command goes straight into the `wait-idle` protocol and prints exactly one
    settlement JSON line.
- `sofa workers untaint <process_id> [<taint>...] [--all] [--json]`
  - `--all` and positional taints are mutually exclusive; supplying both, or neither, is exit `2`.
  - `--all` is `PUT {"taints": []}`; named taints are `PATCH {"remove": [...]}`.
- Server-side failures (400/404/409/503) surface as ordinary errors (exit `1`) with the API message.

### US3 — `sofa workers wait-idle` zero-race drain wait (P1)

As a pipeline step I block until a machine is drained, and I can distinguish "drained" from "someone
cleared the taints underneath me".

- The target comes from `<process_id>` or from the first non-empty stdin line — either a plain
  `process_id` or `{"process_id": "..."}` — so
  `sofa workers taint w1 upgrading --json | sofa workers wait-idle` composes.
- **Step 1 (subscribe):** `events/poll` on `sofa.control.event` with
  `arguments = {"process_id": id, "event_names": ["sofa.worker.drained", "sofa.worker.taints_cleared", "sofa.worker.liveness_changed"]}`
  and `cursor: null` anchors the journal tail. `tainted_only` must **never** be sent, because the
  server would then filter `taints_cleared` away.
- **Step 2 (snapshot):** `GET /api/v1/workers?include_dead=true`, first matching `process_id`:
  - absent → `{"process_id": id, "settled": false, "aborted_reason": "not_found"}`, exit `1`;
  - `DEAD` → `{"process_id": id, "status": "DEAD", "settled": false, "aborted_reason": "worker_dead"}`, exit `1`;
  - untainted and not `--allow-untainted` →
    `{"process_id": id, "status": status, "taints": [], "active_slots": n, "settled": false, "aborted_reason": "taints_cleared"}`, exit `3`;
  - `active_slots == 0` →
    `{"process_id": id, "status": status, "taints": [...], "active_slots": 0, "drained": <taints non-empty>, "settled": true}`, exit `0`.
- **Step 3 (stream → poll):** follow `events/stream` from the anchored cursor, falling back to
  `events/poll` on disconnect/refusal; a `truncated: true` notice or a stream heartbeat re-runs Step 2.
  - `sofa.worker.drained` → re-read the snapshot; a still-busy machine (`active_slots > 0`, a new
    tolerating task grabbed the slot) keeps waiting for the next `drained` instead of exiting `0`.
  - `sofa.worker.taints_cleared` (without `--allow-untainted`) → abort with `taints_cleared`, exit `3`.
  - `sofa.worker.liveness_changed` → `SUSPECT` keeps waiting for self-healing; `DEAD` aborts with
    `worker_dead`, exit `1`.
- `--timeout` prints `{"process_id": id, "settled": false, "aborted_reason": "timeout"}` on stdout and
  then exits `124`, so a downstream `jq` pipeline always gets one legal JSON line.
- Exit codes: `0` drained, `1` not found / dead / API failure, `2` usage, `3` taints cleared, `124`
  timeout, `130` SIGINT. Diagnostics go to stderr only.

### US4 — `sofa events watch` worker filters (P2)

As an automation client I watch exactly the worker lifecycle stream I care about.

- `knownEventName` accepts `sofa.worker.task_started`, `sofa.worker.drained`,
  `sofa.worker.taints_cleared`, `sofa.worker.liveness_changed`.
- `--worker <process_id>` maps to `arguments["process_id"]`; `--tainted-only` maps to
  `arguments["tainted_only"] = true`. Both survive the existing aggregate/fine-grained subscription
  selection and cursor semantics.

## Non-goals

- No server, actor, MCP-tool, sandbox or Web UI change (slices `148`, `149`, `151` own those).
- No new machinery for relaying events: `wait-idle` reuses `eventStreamClient` (`tail`, `consume`,
  `events/poll` fallback), which already implements the cursor contract.