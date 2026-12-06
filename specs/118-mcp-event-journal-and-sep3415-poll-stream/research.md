# Research: Slice 118

## R1 — go-sdk v1.8.0 capability surface

`mcp.ServerOptions.Capabilities *mcp.ServerCapabilities` exists and exposes `Extensions map[string]any`
plus `Experimental map[string]any`. `mcp.ServerCapabilities.AddExtension` also exists. The extension
object is therefore declared once and mirrored, satisfying the design's compatibility requirement.

## R2 — server→client notifications

The SDK exposes `ServerSession.NotifyProgress`, `Log`, `NotifyElicitationComplete` and resource-updated
helpers, but no generic `Notify(method, params)`. SEP-3415 needs arbitrary
`notifications/events/{active,event,heartbeat}` frames on an SSE response. Consequence: `events/stream`
is served by the HTTP handler, not by an SDK tool. Requests are standard JSON-RPC `POST /mcp` bodies,
so clients see a single endpoint and a single protocol version.

## R3 — request interception point

`Handler.ServeHTTP` is the only place that sees the raw POST body before the transport. It reads a
bounded body (4 MiB), decodes `{jsonrpc,id,method,params}`, dispatches `events/*`, and restores the
body for every other method. `events/list` and `events/poll` are answered immediately; `events/stream`
upgrades the response to `text/event-stream`.

## R4 — `Mcp-Name` validation

The design mandates `Mcp-Name == params.name` for every event method. Validation happens before
dispatch: mismatch → HTTP `400` with `{"code": -32020, "message": "HeaderMismatch: ..."}`. A request
without `Mcp-Name` is accepted (the header is optional for Streamable HTTP).

## R5 — Journal cursor and truncation

Cursor `v1:<epoch>:<seq>`. `cursor: null`/absent means "start at the current tail": empty page plus
`cursor = v1:<epoch>:<nextSeq>`. A decode failure is `-32602`. A different epoch, a `seq` past
the tail, or a gap caused by expired records returns `truncated: true` and starts from the oldest
retained entry (or parks at the real tail when nothing is retained) instead of erroring. Retention
(`MaxJournalAge = 72h`) is enforced on reads, not only on appends: an idle journal never evicts, so a
read-time cutoff is the only thing that stops week-old records from replaying.

## R5b — Lock-free read mirror

The mirror is an immutable `mirrorSnapshot` behind an `atomic.Pointer`, not a pair of fields guarded
by the producer mutex. A poll that finds the snapshot untrusted (older than a `30s` trust window) or
discontinuous performs a refresh/rebuild; a hole or an epoch change always rebuilds from
`v1:<epoch>:0`. This is what makes a warm replica correct for remote-only appends and epoch
rotation, and it keeps `Journal.Append` off the poll path.

## R5c — Transition identity across restarts

`sofa.run.state_changed` ids are `evt_run_<run>_<ordinal>` with `ordinal` seeded from the **durable
ledger**, not a process-local counter, so a restarted or handing-off ingestor cannot reuse ordinal `1`
and have the idempotent journal suppress a genuine transition. The new baseline is committed only
after the append succeeds, so a retry after a transient write failure still emits, and a failed
`ListDecisions` read is treated as "observation unavailable" rather than "no pending decisions".

## R6 — Bounded state size

Each entry carries a small JSON data object (well under 300 bytes). `2048` entries stay far below the
`600 KB` budget. `RecentDedup` is kept in lockstep with the retained window, so it cannot grow without
bound.

## R7 — Zero-intrusion diff source

`Backend.GetRunState` and `Backend.ListDecisions` already back the REST projections and are cached by
slice `112`'s `CachingBackend`. `sofa.run.events` fires after a run state mutation, so re-reading those
two projections is enough to derive run/node/decision deltas without touching `RunActor`.

`WorkerLister.ListProcesses` already returns processes, leases, pending queue and drain state, which is
the exact input for capacity alerts.

## R8 — Board message classification

`WorkerDaemon.LogEvent` carries `Kind` and is published to `sofa-events`. `eventKindLabel` renders the
harness board event as `board_message`. Decoding only `{kind, run_id, node_addr, epoch, event_id}` is
sufficient to reject every streaming frame; optional `timeline_seq`, `entry_id` and
`wait_for_confirmation` fields are read only after the `kind` check succeeds. `LogEvent` has no
`timeline_seq`, so the dedup key falls back to `evt_reply_<run>_<node>_evt<event_id>` whenever the
timeline position is absent; otherwise a node could only ever emit one `board_replied` event.

## R9 — Shutdown determinism

`Handler.Close` already cancels per-session request contexts. Event streams are tracked separately with
their own cancel funcs and a `done` channel. `Close` cancels all of them and waits up to `80ms`, which
keeps `StopPublic` under the `100ms` budget while still flushing the final `StreamEventsResult`.

## R10 — Test seams

- Journal: in-package test with a memory `actor.StateManagerContext`, exactly like `config_test.go`.
- Ingestor: exported constructor accepting `JournalPort`, a `RunObserver` func pair, and a
  `WorkerLister`, so the test drives observations and clock without Dapr.
- Wire: existing `newMCPFixture` + bearer transport; raw `POST /mcp` with a JSON body is enough to
  exercise `Mcp-Name`, poll and SSE without an SDK client.

## R9b — Exclusivity of stream admission (QC-009)

`(Mcp-Session-Id, typed requestId)` makes cancellation *session-scoped*, but keying alone does not
make admission *exclusive*: `h.streams[key] = stream` silently replaces an existing entry, and
`Close` drains only the snapshot it takes. The first stream then keeps running with no registry
entry, so it is unreachable by `StopPublic`, `notifications/cancelled` and disconnect and never
receives its final `StreamEventsResult` — a leaked SSE goroutine that also bypasses the 80ms drain
budget.

Rejecting is correct rather than replacing or preemptively cancelling: JSON-RPC ids must be unique
while pending, so a same-key request is a client protocol violation, and cancelling the incumbent to
admit the newcomer would break a healthy client whose retry merely raced. `admitEventStream` therefore
returns `errDuplicateEventStream` / `errStreamAdmissionClosed` from one atomic section that also reads
the shutdown flag, and the refusal is written as `-32600` before any SSE byte exists. Duplicate
detection without pointer-aware retirement would be incomplete: `unregisterEventStream` now deletes
the key only when the retiring stream is still the registered owner, so a late `defer` cannot remove
a successor.
