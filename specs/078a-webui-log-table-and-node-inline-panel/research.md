# Research: `078a` Log Windsurfing, Panel I/O & Preview Streaming

**Feature Directory**: `specs/078a-webui-log-table-and-node-inline-panel/`

## R1 — How to read the `X-Sofa-Logs-Truncated` signal without editing `client.ts`

**Finding.** The logs REST endpoint returns `X-Sofa-Logs-Truncated: true` when the caller's
`?tail_lines=N` window dropped older events, and `getNodeLogs()` intentionally returns only
`LogEvent[]` (it discards response headers). `client.ts` is out of bounds for this slice.

**Decision.** `NodeInlinePanel` issues the tail request with the already-exported
`apiRequest(path)` helper and decodes the body with the exported `parseNDJSON(raw)`. Both are part of
the frozen public API of `client.ts`, so no client edit is required, and the panel can inspect
`resp.headers.get('X-Sofa-Logs-Truncated') === 'true'`.

**Consequence.** The panel must build the URL itself:
`/api/v1/runs/{id}/nodes/{addr}/logs?tail_lines=500`. The "Load full archive" button refetches the
same URL without `tail_lines` and replaces the accumulator history.

**Rejected alternative.** Adding an optional `{ withMeta: true }` return shape to `getNodeLogs` —
forbidden by the slice boundaries and would have changed an API used by `NodeInspectorDrawer`.

## R2 — Why an accumulator instead of calling `buildLogLines` on every frame

**Finding.** `buildLogLines(events)` is pure over its whole input; calling it per delta frame would
re-parse and re-reconcile the complete history (O(N) per token, O(N²) per response) and allocate a
fresh array of every line each time, which defeats Vue's reference-based patching.

**Decision.** Extract the existing state machine into a private `createStreamEngine()` and expose
`createLogStreamAccumulator({ maxLines = 5000 })`. The accumulator keeps:

- `cursor`: number of events already consumed; `push(events)` processes `events.slice(cursor)` only
  (and self-heals by resetting if the caller passes a shorter array, e.g. after a history replace);
- one open-line record per stream key holding a `string[]` chunk buffer;
- the emitted `LogLine[]` array, mutated only by appending or by replacing **the tail object at its
  stored index** (`lines[index] = { ...line, text }`). No already-emitted object is mutated in place;
- in-place `splice(0, excess)` truncation at `maxLines` (keys come from a monotonic sequence, so
  uniqueness survives truncation).

`buildLogLines` becomes `engine(maxLines: 0).push(events)` — byte-for-byte identical output for the
existing tests (verified by the untouched `execution-logs.spec.ts` suite).

**Complexity.** Per pushed chunk: O(chunk + open-line length) for the tail materialization only;
zero work on the history baseline. Per push batch: O(new events). Truncation: O(dropped).

## R3 — Why the tests were added beyond the two blueprint specs

The blueprint lists two component specs, but the constitution mandates tests for every new pure
unit. This slice adds two pure/behavioural units that the component specs cannot cover cleanly:

- `web/src/lib/logStream.spec.ts` — accumulator cursor, bounded `maxLines`, unclosed buffering,
  reset, and tail-identity semantics.
- `web/src/__tests__/artifact-text-preview-streaming.spec.ts` — the `200 KiB` cutoff, single
  `cancel()`, and the "never `JSON.parse` a truncated JSON document" rule.

Both are required by AGENTS.md §4 ("Tests Are NEVER Optional", every unit has RED before GREEN).

## R4 — `LogTable` bounded DOM math

- `lines.length <= windowSize` → render every row (no banner), so existing small-scale assertions
  keep working.
- `lines.length > windowSize` → render the newest `visibleCount` rows plus one banner row
  (`colspan="3"`), giving `visibleCount + 1` `tbody tr` nodes, strictly bounded.
- Each "Show older logs" click adds `500` rows, capped at the total.

## R5 — Teleport modality

`DagCanvas` applies `transform: translate(...) scale(...)` to its world container, which makes any
`position: fixed` descendant relative to the transformed box. Both the fullscreen terminal and the
artifact preview overlays are therefore inside `<Teleport to="body">`.

## R6 — Tab switching

`v-show` (not `v-if`) preserves `scrollTop` of the log table and any draft text/checkbox state in the
interject and rerun forms. It also keeps `form.interject-form` present in the DOM, which the
blueprint explicitly relies on for tests.

## R7 — Streaming cutoff vs. the pre-existing pretty-print cap (`waiting-human-contract` QC-003)

**Finding.** `web/src/__tests__/waiting-human-contract.spec.ts` already freezes a rule the blueprint
does not restate: when a *complete* JSON artifact is pretty-printed, the 200 KiB cap applies to the
**rendered** text, not to the compact payload (a 120 KB compact document expands past 200 KiB after
`JSON.stringify(..., null, 2)`).

**Decision.** Two-stage cap, no contract violation:

1. The reader stops at `MAX_PREVIEW_BYTES` on raw decoded bytes, cancels the stream once, and marks
   the result truncated. A truncated body is **never** `JSON.parse`d (blueprint §3.4), so it renders
   as plain text.
2. Only when the body arrived complete (`!truncated && isJson`) is it parsed and pretty-printed, and
   the rendered string is then passed through `truncateToUtf8Bytes(..., 200 KiB)`.

This keeps the blueprint's "JSON.parse only when `!truncated`" rule, keeps hostile 100 MB payloads
off the main thread (cancelled at 200 KiB), and keeps QC-003 green (`204800` bytes, `"items": [`
visible, truncation badge rendered).

## R8 — Why the unmount-fence assertion changed from `wrapper.html() === ''`

**Finding.** `@vue/test-utils@2` `html()` returns `getRootNodes(vnode).map(stringifyNode)`; after
`unmount()` the wrapper still holds the last rendered element tree, so `html()` returns the final
markup instead of `''`. Asserting `=== ''` therefore fails for *any* component and cannot express
"the stale response was discarded".

**Decision.** The `discards stale responses after unmount` spec now asserts the meaningful
invariants: `html()` is byte-identical before and after the late resolution, the late payload's text
(`hello`) never appears, and no `console.error` (Vue's update-after-unmount diagnostic) is emitted. A
second spec (`keeps the newest load when an older detail response resolves late`) exercises the
generation fence directly with two out-of-order deferred responses, which is the behaviour the fence
actually exists for.

## R9 — Live-frame ingestion keeps one monotonic event array

**Finding.** Feeding `props.liveLogs` (the canvas' growing slice) straight into
`accumulator.push()` conflicts with the accumulator's cursor: the live array is much shorter than the
already-consumed history, so `push` treated it as "caller replaced the source" and reset the state,
dropping the fetched history.

**Decision.** `NodeInlinePanel` owns `eventLog: LogEvent[]` — history is loaded into it once, live
frames are appended to it, and `accumulator.push(eventLog)` is called on every flush. Because
`eventLog` only ever grows, the accumulator cursor is monotonic and each flush stays O(new events).
The panel also exposes only a shallow copy (`accumulator.lines().concat(extra)`) to `LogTable`,
because the accumulator deliberately keeps its own array identity stable. To bound memory a
compaction step keeps the newest 10 000 events (and resets the engine) once 20 000 accumulate.

## R10 — Round-1 QC repairs: native `<details>`, panel-level `active`, contracted card selector

Three accepted blockers were genuine contract/implementation divergences, not spec noise:

1. **QC-001 (`078A-ARCHIVED-DETAILS`).** `contracts/node-inline-panel-contract.md` freezes archived
   entries as `<details data-testid="inline-archived-toggle">` collapsed by default; the first pass
   filtered them out of `visibleConversation` and re-admitted them into the *same* stream through a
   `<button>`, which has no disclosure semantics. `NodeInlinePanel` now splits the sorted
   conversation into `streamConversation` (non-archived) and `archivedConversation`, and renders the
   latter inside a native `<details>` with a `<summary>` and **no** `open` attribute. The markup
   cannot be factored into a shared component because this slice may only create `LogTable.vue` and
   `NodeInlinePanel.vue`, so both sites iterate the same `ConversationRow` descriptor
   (`rowsOf`/`bubbleClass`/`bubbleTestId`/`bubbleMeta`/`bubbleText`/`bubbleWaits`) — one small block
   per site instead of six duplicated entry-kind branches.
2. **QC-002 (`078A-ACTIVE-GATING`).** `active?: boolean` was declared but never read, so an inactive
   in-DAG panel still let the embedded `LogTable` schedule `requestAnimationFrame` scroll work. The
   table now receives `activeTab === 'logs' && active !== false`, exactly as the contract states, and
   two regressions pin both directions (inactive ⇒ `scrollTop` untouched; active ⇒ scrolled to
   bottom).
3. **QC-003 (`078A-DOM-CONTRACTS`).** The joined `decision_request` wrapper only emitted
   `data-decision-id`, so the contracted `data-testid="inline-decision-<card_id>"` selector did not
   exist. Both attributes are now emitted; `data-decision-id` is retained because the pre-existing
   spec asserts it.

Two adjacent contract clauses were honoured in the same edit rather than deferred:
`timeline_seq → created_at → id` sort tie-break, and keeping archived rows out of the live stream
entirely (the previous button did not).

## R11 — Bounded accumulator: truncating an open line must never orphan it (QC-004)

QC-004 claimed that `truncateHistory` leaves an open record pointing at `index = -1`, so a later
contiguous delta writes through `state.lines[-1]` and its text is lost. The mechanism was checked
before changing any code, and it is **not reachable** in the current engine:

1. `state.open` holds at most one record and only for the *current contiguous delta run*: the family
   branch (`state.open.clear()` after the snapshot's `lineStillOpen` test), the non-family branch
   (`state.open.clear()` before `pushLine`) and a changed stream key (`lastStreamKey !== streamKey`)
   all close it. A non-empty `open` map therefore means the last processed event was a delta.
2. That record is always the newest row: it is the record `pushLine` just appended (or the one a
   newline-separated part re-created), and no newer row can be appended afterwards without an
   intervening event that clears `state.open`.
3. `truncateHistory` is only called at the end of `push`, and drops `state.lines.length - maxLines`
   rows from the front. Truncation is skipped for `maxLines <= 0`, so `dropped <= length - 1` and
   the open record's adjusted index is always `>= 0`; `state.lines[rec.index] === rec.line` still
   holds and `writeBack` replaces the tail row as intended.

Empirically the exact QC repro yields `["x","y"]` after truncation and `["y","b"]` after the next
`delta('b')` — the chunk is materialised — and 400 randomised mixes of deltas (including embedded
newlines), tool-output deltas, plain rows and family snapshots at `maxLines` 1–3 never lost a tail
chunk. The finding was therefore handled as **hardening**, not as a lost-chunk repair: records that
would fall off the bound are now deleted from `state.open` and their `FamilyBuffer.open` reference is
cleared (the buffer keeps its `text` so snapshot de-duplication is unaffected), which makes the
safe path independent of the ordering invariant instead of relying on it. `logStream.spec.ts` pins
the behaviour with `maxLines=2; [delta('a'), x, y] → delta('b') ⇒ ['y','b']`.

## R10 — Accumulator batch materialisation (QC-005)

`appendChunk` used to call `writeBack` per chunk, and `writeBack` does `rec.chunks.join('')`. One
`push` carrying `k` contiguous deltas therefore ran `k` joins over a growing buffer — measured with a
join spy, 1,000 one-character deltas cost 999 joins and 500,499 chunk visits, so the initial archive
batch was `O(k²)` instead of the contracted `O(k)`. The engine now keeps a `dirty: Set<OpenLine>`:
`appendChunk` only pushes the part, and `flushDirty()` materialises each dirty record once after the
event loop inside `push()`. The same push now costs exactly one join (pinned by two spec assertions
that count `Array.prototype.join` calls, the only join site in the module).

The panel had the same shape of problem: every sync published
`accumulator.lines().concat(extraLines)`, a fresh copy of the retained history per frame, and
compaction reset and replayed the whole baseline. `publishLogs()` now mutates a stable
`shallowReactive` array in place — trimming the front when the engine shrank, walking back over
changed identities, and inserting only new rows — so a frame touches `O(changed)` rows and retained
row objects keep their identity.

## R11 — Full archive vs bounded tail (QC-006)

A full-log reload and the live tail share an accumulator shape but not a bound: the tail is capped
at 5,000 formatted rows (that is what `X-Sofa-Logs-Truncated` is about), while an explicit full
archive that reported truncation must expose *every* fetched row. Two changes keep that honest:
`maxLines <= 0` disables truncation, and the panel's archive load uses `maxLines: 0` with
`archiveMode` suppressing live compaction, so recovery from trunk compaction does not splice the
archive either. `LogTable`'s `windowSize` + `log-load-older` then page the full array, which is why a
5,001-row archive still reaches `history 0` (pinned with a 30 s-timeout regression).

## R12 — Archive/live reconciliation and in-place live batches (QC-007)

Appending the live buffer after the fetched archive duplicated any event both delivered, and the
live watch was reference-only so a parent pushing into a reactive bucket never delivered a frame.
The panel now keys events by `epoch|kind|session_id|tool_call_id|event_id|timestamp|text|error` with
an occurrence count per fetch (`rememberArchive` fills it, `consumeArchived` decrements), resets
`liveCursor` on each load so re-ingesting the bucket cannot duplicate the archive, dedupes formatted
extras by their own `key`, and watches a `revision|length|lastKey` signature so an in-place `push` or
a revision-only shallow batch is consumed. Dedupe is a map lookup, never a history rescan.

## R13 — Tail observation, scroll gating and single-follower ownership (QC-009)

Watching `lines.length` misses the two cases that matter: a growing open delta line (length pinned)
and a capped buffer (length pinned at `maxLines`). The watch key is now
`length:lastKey:lastTextLength`. Gating only at scheduling time also left a queued frame able to
scroll after the table became inactive or after the operator scrolled away, so the frame callback
re-checks `active`/`follow` and the `active` watcher cancels a pending frame; `onScroll` no longer
measures while inactive (which used to re-arm following on a paused table). Finally, opening the
fullscreen terminal used to leave the embedded table active, so two tables followed one stream: the
panel now passes `activeTab === 'logs' && active !== false && !fullscreen`.

## R14 — Preview cutoff assertion strength (QC-011)

The cutoff spec only rejected `JSON.parse` arguments *longer* than the cap, so an implementation that
parsed the exact capped (invalid) prefix and swallowed the `SyntaxError` passed. It now asserts the
parse spy is never reached, and additionally replays every recorded argument through the real parser
(which throws for the truncated prefix) as a second line of defence. A `ReaderDouble` records the
call order so the body is provably abandoned (`read×4 → cancel`, one `cancel`, `releaseLock`
exercised under the platform's already-released semantics), and a euro sign straddling the byte cap
pins the strict-decoder back-off. Each assertion was verified to fail in isolation against a
deliberately broken implementation.
