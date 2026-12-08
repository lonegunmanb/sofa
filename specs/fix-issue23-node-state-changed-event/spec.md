# Feature Specification: `sofa.node.state_changed` for Every Node Status Transition (`fix-issue23-node-state-changed-event`)

**Feature Branch**: `fix-issue23-node-state-changed-event`

**Created**: 2026-12-08

**Status**: Approved

**Input**: GitHub Issue #23; `internal/mcpserver/event_ingestor.go`, `internal/mcpserver/events_rpc.go`, `internal/server/ws_hub.go`, `internal/cli/events_cmd.go`, `docs/stage8/mcp-and-sep3415-events-design.md` §4.2.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Deterministic Node Status Transition Events (Priority: P1)

`EventIngestor.ObserveRun` diffs each run snapshot against its previous observation. Today it only emits `sofa.node.attention_needed` for failures/fallbacks/rework. Operators watching a run through SEP-3415 cannot see the ordinary node lifecycle (`PENDING` → `QUEUED_SLOT` → `RUNNING` → `WAITING_HUMAN` → `PAUSED` → `SUCCEEDED` / `FAILED` / `FALLBACK_TRIGGERED` / `ARMED`).

The ingestor MUST append one `sofa.node.state_changed` journal entry for **every** observed node status transition:

- The first observation of a run is the baseline. It seeds the per-node status/epoch/ordinal state and emits nothing, so a client that subscribes later never receives replayed history.
- A node that appears only after the baseline is a transition with `prev_status: ""` (a node born after the subscription baseline). This is documented wire behavior, not an error.
- A status change emits. An epoch-only change with an unchanged status does **not** emit a state transition: `sofa.node.attention_needed` (`reason: rework`) already owns that signal, and emitting both would double-report a single rework.
- Statuses are forwarded verbatim from the run snapshot; no status allowlist is hard-coded (`PENDING`, `QUEUED_SLOT`, `RUNNING`, `WAITING_HUMAN`, `PAUSED`, `SUCCEEDED`, `FAILED`, `FALLBACK_TRIGGERED`, `ARMED`, and any future status the node actor introduces).

**Payload** (JSON object inside `data`):

| Field | Type | Meaning |
| :--- | :--- | :--- |
| `run_id` | string | Run identifier |
| `namespace` | string | Run namespace |
| `node_addr` | string | Canonical node address |
| `node_kind` | string | Declared node kind (`worker`, `dynamic_worker`, `merge`, `module`, `preserve`, ...) |
| `prev_status` | string | Previous status, `""` when the node appeared after the baseline |
| `status` | string | New status |
| `epoch` | number | Node execution epoch at the time of the transition |
| `work_branch` | string | Node work branch when known |
| `error_message` | string | Bounded, single-line failure summary; `""` when the node has none |

No question text, decision context, widget HTML, artifact bytes, or stack traces may appear in the payload.

**Deterministic identity**: every entry uses the idempotent journal with a deterministic id
`evt_node_<run_id>_<node_addr>_<status>_<ordinal>`. The ordinal is **derived from the shared ledger,
never from a process-local counter**: at publish time the ingestor takes 1 + the highest ordinal
already committed for that `(run_id, node_addr, status)` in the journal, so the id is a pure function
of committed state. Four invariants keep it a shared identity across replicas and restarts:

1. **Ordinals survive snapshot membership.** A cascade reset removes dynamic and serialized instances
   from run state, so an address can vanish from a snapshot and later return. The per-status ordinal
   ledger is run-scoped and is seeded from the journal for addresses already absent when a restarted
   ingestor seeds its baseline, so a second birth at the same address mints the next ordinal instead
   of colliding with the first birth's id and being silently deduplicated. A reappearing address is a
   fresh birth, so its `prev_status` is `""`.
2. **Ordinals do not depend on the observation path.** Because the ordinal counts committed entries
   rather than observed steps, two live replicas that saw a different number of intermediate states
   (one missed `QUEUED_SLOT`) still mint the *same* id for the same later transition, so the journal
   stores one copy. Nothing is reconciled only at baseline.
3. **Suppression is authoritative, not heuristic.** The journal scan records, per address, the
   `(prev_status, status, epoch)` identity of the newest committed transition. The baseline itself
   records the observed snapshot status verbatim — freshness is never inferred from status
   inequality, which would turn an unchanged snapshot into a phantom transition and swallow a real
   return to a previously committed status. A transition is skipped only when its own triple matches
   the committed one *and* the address existed in the previous snapshot; a birth, a reappearance, or
   a genuine recurrence (which differs in `prev_status` or `epoch`) is always published.
4. **State suppression never suppresses attention.** `sofa.node.attention_needed` is an independent
   judgement, so a suppressed state append still falls through to attention detection, which keeps
   its own content-derived id and journal dedup. A replica that observed the epoch bump therefore
   cannot lose the rework attention to another replica's redundant state append.

A commit whose acknowledgement was lost still replays with the same id, because the baseline is only
committed after a successful append. Replaying an observation whose append failed re-emits the same id
and is deduplicated by the journal, so a transition is never lost and never duplicated.

**Retention boundary (explicit contract limit)**: node ids are unique **within the journal retention
window** (`MaxJournalAge` / `MaxJournalEntries`). When an address has no retained ledger entry, its
ordinal floor is one above the highest ordinal still retained for the run, so a rebirth after that
address's own entries aged out mints a fresh id rather than reusing ordinal 1. If *every* node
occurrence of a run has been truncated out of the journal, the floor is unknowable from the ledger and
a rebirth may reuse an earlier id; the journal's dedup record then suppresses that new record. This is
a documented retention limit, not a silent guarantee: closing it requires a durable
per-`(run_id, node_addr)` high-water mark exposed by the journal (`MCPEventJournalActor`), which is a
separate slice outside this one. No consumer loses the event today: `events/list`, `events/poll`,
`events/stream`, the SEP-3415 subscription and the webhook dispatcher are all cursor/watermark driven
and never dedupe by event id across retention windows.

**Independent Test**: `internal/mcpserver` unit tests drive every status through `ObserveRun` and
assert the exact ordered transition stream, baseline suppression, new-node `prev_status: ""`, payload
fields, ordinal stability across a failed append and a simulated restart.

---

### User Story 2 - Observation Projection Carries Node Kind, Branch, and Error (Priority: P1)

`internal/server/ws_hub.go` builds `mcpserver.NodeObservation` from `run.NodeRunSummary`. It MUST add
`NodeKind` (`Kind`), `WorkBranch`, and `ErrorMessage` to the observation (and to the exported
`mcpserver.NodeObservation` struct), while continuing to omit decision question/context/widget data.

**Independent Test**: `internal/server/mcp_event_observation_test.go` asserts the projection exposes
kind/branch/error for a failing node and that no private card text reaches the projection.

---

### User Story 3 - Catalogue, Poll, Stream, Umbrella, and Webhook Delivery (Priority: P1)

`sofa.node.state_changed` MUST be a first-class catalogue entry reachable through every SEP-3415
delivery path:

- `events/list` advertises it with an `inputSchema` of `namespace?`, `run_id?`, `node_addr?`,
  `target_states?[]` and `delivery: ["poll", "push", "webhook"]`.
- `events/poll` and `events/stream` return it (and it appears inside the `sofa.control.event`
  umbrella with `event_name` merged into the payload).
- Webhook subscriptions (`MCPWebhookDispatcher`, which polls the same ingestor filter) deliver it,
  including `node_addr` and `target_states` filtering.

**Independent Test**: an `internal/mcpserver` HTTP test covers `events/list`, `events/poll`,
`events/stream`, and an internal webhook test covers filtered webhook delivery.

---

### User Story 4 - CLI `sofa events watch` Node Scoping (Priority: P1)

`sofa events watch` MUST support:

- `--event sofa.node.state_changed` (fine-grained direct subscription).
- `--node <node_addr>`: restricts the subscription to node-scoped events. The selection is validated
  as a whole: `--event` accepts any selection that contains at least one node-scoped event or
  explicitly includes `sofa.control.event`, so a mixed selection such as
  `--event sofa.run.state_changed,sofa.node.state_changed --node worker.alpha` is valid (the server
  drops the run occurrence and delivers the node transition). With no `--event`, the
  watch subscribes to the aggregate event filtered to `sofa.node.state_changed`,
  `sofa.node.attention_needed`, and `sofa.node.board_replied`.
- `--target-state` still filters `sofa.run.state_changed` by run status and now also filters
  `sofa.node.state_changed` by node status.

Invalid filter combinations are usage errors (exit `2`) before any network call:

- `--node` together with an event selection that contains neither a node-scoped event nor the
  aggregate (e.g. `--event sofa.run.state_changed`).
- `--target-state` together with an event selection that contains no state-bearing event — neither
  `sofa.run.state_changed`, `sofa.node.state_changed`, nor the aggregate.

**Filtering location**: the CLI validates locally and passes the filters as SEP-3415 subscription
`arguments` (`node_addr`, `target_states`, `event_names`). The server applies them in
`EventIngestor`'s `matchesEventFilter` for poll, stream, and webhook. The CLI never re-filters
delivered lines client-side.

**Independent Test**: `internal/cli/events_cmd_node_test.go` (new focused test file) asserts the exact
subscription name/arguments for each flag combination, `--once` NDJSON output, and exit `2` with no
network call for invalid combinations.

### Edge Cases

- A run snapshot arrives with an empty `node_addr`: the node is ignored safely (no event, no panic).
- Two replicas observe the same transition: identical deterministic id → journal dedup, single entry.
- A run is deleted (`DELETING`/`DELETED`): no node transitions (state or attention) are synthesized
  from the retained node summaries such a snapshot may still carry, and the retained baseline never
  replays while the run-level lifecycle event keeps flowing.
- A dynamic node disappears (cascade reset removes it from run state) and returns at the same
  address: it is a new birth with `prev_status: ""` and the next ordinal, never a re-used id.
- A node address is already gone when a restarted ingestor seeds its baseline: the ledger still
  seeds the ordinal, so the eventual reappearance cannot reuse an id.
- A failure reason carries raw stdout/stderr or a stack trace: the payload publishes only the
  leading prose header, never the captured output or frames — including when the whole reason fits
  inside the 200-character bound, because the cut is structural rather than length-based.
- A fresh ingestor's first snapshot is *newer* than the ledger (the node advanced unobserved): the
  observed status is the baseline, so repeating it emits nothing and a later return to the
  previously committed status is still a real transition.
- A fresh ingestor's first snapshot is *older* than the ledger and the matching transition was
  committed **after** its baseline: the entry is ordered above the process's watermark, so the
  observation is a provable catch-up and the append is skipped; the same snapshot observed again is
  still silent while a genuine recurrence is published at the next ordinal.
- A fresh ingestor's first snapshot is *older* than the ledger but the matching transition was
  committed **before** its baseline: identity matches and no ordering evidence distinguishes the
  observation from a recurrence, so it is published with a new ordinal. Duplicates are preferred to
  a silently dropped transition (at-least-once, same boundary as `sofa.run.state_changed`).
- Two live replicas observe a different number of intermediate states (one missed `QUEUED_SLOT`)
  before the same later transition: both derive the same ordinal from the committed ledger and the
  journal stores a single entry.
- A replica's state append is suppressed while another replica observed an epoch bump: attention
  detection still runs, so `sofa.node.attention_needed` is journaled exactly once.
- An address's occurrences have aged out of the journal while other node occurrences of the run
  remain and the address itself has no retained entry: the rebirth ordinal floors above the run's
  retained high-water mark, so no id is reused.
- An address keeps a retained entry for one status while another status's occurrence has expired
  (partial retention): recovery comes from the retained ledger only, so the expired status ordinal
  can be minted again and the journal's dedup record may swallow that single append. This is the
  documented retention boundary — the deferred repair is a durable per-`(run_id, node_addr)`
  high-water mark exposed by the journal actor, a separate subsystem and therefore its own slice.
- *Every* node occurrence of a run has been truncated (beyond the retention window): no durable
  ordinal survives at all and the same boundary applies.
- `node_addr` filtering never matches run-level events (they carry no `node_addr`), which is why
  `--node` with no event restricts `event_names` to the node-scoped set rather than silently
  widening and then dropping everything.
- An explicit aggregate is combined with `--node`: the resolved subscription keeps the node-scoped
  `event_names`, so a decision occurrence carrying the same `node_addr` cannot satisfy a `--once`
  watch before any node event arrives.
- A transition whose payload values are empty strings (`work_branch`, `error_message`) still emits
  the keys, so consumers can rely on a stable schema.

## Requirements *(mandatory)*

- **FR-001**: Add `EventNodeStateChanged = "sofa.node.state_changed"` to the event catalogue.
- **FR-002**: Emit one event per observed node status transition; never on baseline; new nodes use
  `prev_status: ""`; epoch-only changes do not emit.
- **FR-003**: Payload fields exactly: `run_id`, `namespace`, `node_addr`, `node_kind`, `prev_status`,
  `status`, `epoch`, `work_branch`, `error_message`.
- **FR-004**: Deterministic ids `evt_node_<run>_<node>_<status>_<ordinal>`. The ordinal is derived
  from the shared journal at publish time — 1 + the highest ordinal already committed for that
  `(run_id, node_addr, status)` — so it never depends on a process-local counter or on how many
  intermediate states a given replica happened to observe; two live replicas therefore mint the same
  id for the same later transition. Per-status ordinals are run-scoped and are never pruned when an
  address leaves a snapshot. When an address has no retained entry its ordinal floors at one above
  the run's retained high-water mark, so a rebirth after that address's entries aged out mints a
  fresh id. Failed appends (including a commit whose acknowledgement was lost) replay the same id and
  the journal dedups. Baseline freshness is never inferred from status inequality: the snapshot
  status is recorded verbatim, so an unchanged snapshot cannot mint a phantom transition and a real
  return to a previously committed status is not swallowed. Suppression is authoritative instead:
  the ingestor compares its `(prev_status, status, epoch)` identity with the newest transition the
  ledger committed for that `(run_id, node_addr)`, **and orders that entry against its own baseline**:
  the ledger sequence carried by the matching entry must be greater than the highest sequence the
  process had already seen for that address when it took its baseline. Only that ordering proves the
  observation is a catch-up of a transition the ledger holds and this replica has not yet accounted
  for. Identity alone is not proof — the same triple legitimately recurs (a node can return to
  `RUNNING` unobserved and go `PAUSED` again) — so an entry at or below the watermark is published
  instead of dropped: the contract is at-least-once, never at-most-once. The address must likewise
  have existed in the previous snapshot, so a birth or a reappearance is always published.
  Suppressing a state append never suppresses attention detection. This is the consistency boundary
  the event contract shares with `sofa.run.state_changed`: identity is a pure function of the shared
  journal, while suppression needs local ordering evidence, so a replica whose baseline already
  contains the commit may deliver an indistinguishable occurrence twice rather than lose it. Node ids
  are unique **within the journal retention window**; once an address's own occurrences have been
  truncated (wholly or partially, so the retained ledger no longer shows the status being re-minted)
  an id may repeat and the journal dedup may suppress the new entry — the documented retention
  boundary, deliberately not closed in this slice (a durable per-`(run_id, node_addr)` high-water mark
  in `MCPEventJournalActor` would be a separate journal subsystem change).
- **FR-005**: Extend `mcpserver.NodeObservation` with `NodeKind`, `WorkBranch`, `ErrorMessage` and
  populate them in `internal/server/ws_hub.go` without leaking card question/context/widget data.
- **FR-006**: Register the descriptor in `events/list` (with `node_addr`/`target_states` filters) and
  add `node_addr` to the aggregate descriptor schema.
- **FR-007**: `matchesEventFilter` applies `target_states` to node state events (fine-grained and
  aggregate) and generic `node_addr` to all node-bearing entries.
- **FR-008**: CLI adds `--node`, validates invalid combinations with exit `2`, and passes filters as
  subscription arguments (filtering is server-side in the subscription arguments, never in the
  client handler); `--node` alone narrows the aggregate to node-scoped events. When `--node` is
  combined with an explicit `sofa.control.event` aggregate, the subscription is resolved to the
  aggregate stream carrying `node_addr` **and** `event_names` set to the node-scoped subset
  (`sofa.node.state_changed`, `sofa.node.attention_needed`, `sofa.node.board_replied`): forwarding
  only the names selected alongside the aggregate would match nothing, while omitting `event_names`
  would be over-broad because decision events also carry a `node_addr` and would satisfy a `--once`
  watch with an event `--node` never selects.
- **FR-009**: No changes to suspended Stage 7 Track A IM code, `internal/cli/command.go`, or
  `internal/worker/daemon/*`.
- **FR-010**: `error_message` carries a bounded, single-line summary produced by a pure, *content
  aware* projection helper, so gatekeeper diagnostics never reach the journal or any delivery path.
  The projection keeps only the leading human-readable prose and stops at the first structural
  diagnostic boundary (blank separator, indented stack frame, `stdout:`/`stderr:`/`output:` marker,
  `panic:`, `Traceback`, `goroutine `, `---`/`===`/code fence) — length is not the isolation
  boundary, so short captured output and early stack frames are excluded too. When a reason opens
  straight into diagnostics and no prose survives, a fixed safe reason is published instead. The
  complete published string — truncation marker included — is at most 200 characters; the key is
  always present (empty when the node has no error). Scope of this requirement is the projection
  itself: it removes diagnostics that are structurally separable from the prose. Reasons that embed
  captured output with no structural boundary are a producer-side concern, and normalising every
  `ErrorMessage` producer in the repository is explicitly out of scope for this slice.
- **FR-011**: A `DELETING` or `DELETED` run snapshot is not a node-transition snapshot: no
  `sofa.node.state_changed` and no `sofa.node.attention_needed` occurrence is synthesized from the
  retained node summaries it may still carry, so retained baseline state never replays. The
  run-level lifecycle event continues to be journaled.

## Success Criteria *(mandatory)*

- **SC-001**: Every status transition observed by the ingestor yields exactly one
  `sofa.node.state_changed` (asserted for at least `PENDING`, `QUEUED_SLOT`, `RUNNING`,
  `WAITING_HUMAN`, `PAUSED`, `SUCCEEDED`, `FAILED`).
- **SC-002**: Baseline and epoch-only snapshots yield zero node state events.
- **SC-003**: The same transition replayed after a transient append failure and after a restart yields
  exactly one journal entry.
- **SC-004**: The event is visible through `events/list`, `events/poll`, `events/stream`, the
  `sofa.control.event` umbrella, and a filtered webhook subscription.
- **SC-005**: `sofa events watch --event sofa.node.state_changed --node <addr> --once` streams the
  event as one cursor-tagged NDJSON line; invalid flag combinations exit `2` with no HTTP call.
- **SC-006**: `go run ./scripts/check-go-quality.go`, the focused package suites, and
  `go test ./... -count=1` pass.
