# Tasks: `078a` Log Table, Inline Panel & Stream Accumulator

**Feature Directory**: `specs/078a-webui-log-table-and-node-inline-panel/`

**Blueprint**: `docs/stage6/078a-webui-log-table-and-node-inline-panel.md`

TDD order is mandatory (AGENTS.md §4): every story lists the failing test task before its
implementation task. `RED` tasks were executed and observed failing before the matching `GREEN`
task was started.

## Story 1 — `O(1)` log stream accumulator (`web/src/lib/logStream.ts`)

- [x] T1.1 RED — write `web/src/lib/logStream.spec.ts`: incremental `push` over a growing source,
      bounded `maxLines` with unique keys, unclosed-delta buffering, `reset()`, and tail-object
      identity replacement.
- [x] T1.2 RED — run `npx vitest run src/lib/logStream.spec.ts` and confirm
      `createLogStreamAccumulator is not a function`.
- [x] T1.3 GREEN — extract the existing delta/snapshot state machine into a private engine and add
      `FormattedLogLine`, `LogStreamAccumulator`, `createLogStreamAccumulator({ maxLines = 5000 })`
      with a cursor, `string[]` chunk buffers, in-place truncation and tail-only object replacement.
- [x] T1.4 GREEN — keep `LogLine`, `formatLogPrefix`, `buildLogLines` exports behaviourally
      unchanged (`buildLogLines` = unbounded accumulator).
- [x] T1.5 VERIFY — `npx vitest run src/lib/logStream.spec.ts src/__tests__/execution-logs.spec.ts`
      (8 + 32 tests green).

## Story 2 — Bounded windowed `LogTable.vue`

- [x] T2.1 RED — write `web/src/components/LogTable.spec.ts`: table markup + per-cell test ids,
      `301`-row bound for 2000 lines with `log-load-older` expansion, `+60px` tool resizer with an
      `80px` clamp, independent prefix resizer, and no scroll mutation when `active === false`.
- [x] T2.2 RED — run it and confirm `Failed to resolve import "./LogTable.vue"`.
- [x] T2.3 GREEN — implement the root `data-testid="node-log-viewer"` + `.custom-scroll` viewer,
      `table.log-table` (`table-layout: fixed`, sticky `thead`), `<colgroup>` widths
      (`220 / 110 / rest`), and the three ellipsis/pre-wrap cells.
- [x] T2.4 GREEN — implement the windower (`visibleCount` init `windowSize`, banner row with
      `Show older logs (N hidden)`, `+500` per click, capped at the total) so DOM rows stay bounded.
- [x] T2.5 GREEN — implement `window`-level pointer resizers (min `80px`, `stopPropagation` so the
      DAG canvas does not pan, listener cleanup in `onUnmounted`).
- [x] T2.6 GREEN — implement rAF-coalesced auto-scroll gated on `active` and a `32px` follow
      threshold, plus the `max-width: 639px` two-line mobile block layout with hidden resizers.
- [x] T2.7 VERIFY — `npx vitest run src/components/LogTable.spec.ts` (7 tests green).

## Story 3 — Streaming cutoff in `ArtifactTextPreview.vue`

- [x] T3.1 RED — write `web/src/__tests__/artifact-text-preview-streaming.spec.ts`: a fake
      `ReadableStream` over 300 KiB must call `cancel()` exactly once, never `JSON.parse` a string
      larger than the cap, and render plain text; a complete small JSON document must be
      pretty-printed; a body without `getReader` must fall back to `resp.text()`.
- [x] T3.2 RED — run it and confirm the old implementation fails (`cancel` never called, no `pre`).
- [x] T3.3 GREEN — add `MAX_PREVIEW_BYTES = 200 * 1024`, chunked `getReader()` reading with a
      single `cancel()`, UTF-8 boundary back-off on the capped tail, and `JSON.parse` only when
      `!truncated && isJson`; keep `mintPreviewUrl`, the generation guard and error paths intact.
- [x] T3.4 GREEN — reconcile with the frozen QC-003 rule: the pretty-printed rendering is capped
      again at 200 KiB (`truncateToUtf8Bytes`) so a complete compact JSON that expands past the cap
      still truncates on the rendered bytes (research R7).
- [x] T3.5 VERIFY — `npx vitest run src/__tests__/artifact-text-preview-streaming.spec.ts
      src/__tests__/waiting-human-contract.spec.ts` (3 + 19 tests green).

## Story 4 — Tri-tab `NodeInlinePanel.vue`

- [x] T4.1 RED — write `web/src/components/NodeInlinePanel.spec.ts`: request surface
      (`getNode` + one tail fetch, never `listDecisions`, never `/api/v1/decisions`), `log-load-all`
      refetch on `X-Sofa-Logs-Truncated`, timeline-ordered conversation with a joined
      `DecisionCardItem` and a read-only unjoined bubble, generation fence, 100-delta aggregation
      without baseline reprocessing, interject form, rerun form, `Teleport` fullscreen modal, and the
      `150ms` board refresh debounce.
- [x] T4.2 RED — run it and confirm `Failed to resolve import "./NodeInlinePanel.vue"`.
- [x] T4.3 GREEN — implement the mount-time `getNode` + tail-log load (`apiRequest` +
      `parseNDJSON` + `X-Sofa-Logs-Truncated`), `detailGen`/`logGen` fences bumped on unmount, and
      the `log-load-all` full-archive replacement.
- [x] T4.4 GREEN — implement the monotonic `eventLog` ingestion so live frames are O(new events)
      and the fetched baseline is never reprocessed (research R9).
- [x] T4.5 GREEN — implement the three `v-show` tabs (logs / diary & artifacts / actions) with
      matching `data-testid`s, the embedded `LogTable`, and the `Teleport`ed fullscreen modal reusing
      `<LogTable :active="false" />`.
- [x] T4.6 GREEN — implement the diary tab (checkpoints, work-branch copy, artifact previews inside
      a `Teleport` modal) and the actions tab (timeline-ordered conversation, joined
      `DecisionCardItem` → `respondDecision` + refresh, read-only unjoined bubbles, rerun divider,
      archived `<details>` toggle).
- [x] T4.7 GREEN — implement the interject form (`postBoardMessage` + wait flag, draft reset,
      refresh) and the rerun form (`rerunNode` with required reason + `clearConversation`).
- [x] T4.8 GREEN — implement the `150ms` debounced `getNode(..., { projection: 'board' })` refresh
      when appended frames contain `board_message` / `human_interjection`, cancelled on unmount.
- [x] T4.9 VERIFY — `npx vitest run src/components/NodeInlinePanel.spec.ts` (11 tests green; 14 after the round-1 QC repairs in Story 4b).

## Story 4b — Round-1 QC repairs (accepted blockers)

- [x] QC-001 RED — extend `NodeInlinePanel.spec.ts` with "keeps archived entries in a collapsed
      details disclosure outside the stream" (asserts a `details[data-testid="inline-archived-toggle"]`
      with no `open` attribute is absent from the live stream) and observe it fail against the
      `<button>` implementation.
- [x] QC-001 GREEN — replace `showArchived`/`visibleConversation` with `streamConversation` +
      `archivedConversation`, render the archived rows inside
      `<details class="archived-section" data-testid="inline-archived-toggle"><summary>…</summary>`
      (no `open`), and restyle the rule from `.archived-toggle` to `.archived-section`.
- [x] QC-002 RED — add "does not auto-scroll when the panel itself is inactive" and
      "auto-scrolls the embedded table when the panel is active" to `NodeInlinePanel.spec.ts`; the
      first fails while `active` is ignored.
- [x] QC-002 GREEN — pass `:active="activeTab === 'logs' && active !== false"` to the embedded
      `LogTable` so an inactive panel never schedules `requestAnimationFrame` scroll work.
- [x] QC-003 RED — assert `[data-testid="inline-decision-dec-1"]` on the joined conversation card and
      observe it fail.
- [x] QC-003 GREEN — emit `:data-testid="`inline-decision-${row.entry.card_id}`"` alongside the
      retained `:data-decision-id` so both frozen selectors resolve.
- [x] QC-xxx REFACTOR — share one `ConversationRow`/`rowsOf` descriptor plus
      `bubbleClass`/`bubbleTestId`/`bubbleMeta`/`bubbleText`/`bubbleWaits` helpers across the stream
      and archived sites, and add the contract's `timeline_seq → created_at → id` sort tie-break.
- [x] QC-xxx VERIFY — `npx vitest run src/components/NodeInlinePanel.spec.ts` (14 green),
      `npm test -- --run` (198 green), `npm run typecheck`, `npm run build`, plus the Go gates.

## Story 4c — Round-2 QC repair (bounded accumulator, QC-004)

- [x] T4c.1 RED/GREEN — pin the truncation invariant in `web/src/lib/logStream.spec.ts`:
      `maxLines=2`, push `[delta('a'), event('x'), event('y')]` (drops the first row), then append
      `delta('b')`; assert `lines() === ['y','b']`, `length <= maxLines`, unique `key`s. The exact
      QC-004 repro was executed first and already materialised `'b'` (`["x","y"] → ["y","b"]`), and
      400 randomised event mixes (newlines, tool-output deltas, plain rows, family snapshots) never
      lost a tail chunk, so the invariant is pinned rather than “repaired”.
- [x] T4c.2 REFACTOR — `truncateHistory` no longer relies on that invariant implicitly: records whose
      adjusted index would be negative are removed from `state.open` and the matching
      `FamilyBuffer.open` back-reference is cleared (buffer `text` retained for snapshot
      de-duplication), so a trimmed line can never be reused as a write-through target.
- [x] T4c.3 VERIFY — `npx vitest run src/lib/logStream.spec.ts` (9 green),
      `src/__tests__/execution-logs.spec.ts` (32 green), then the full gates in Story 5.

## Story 4d — Round-3 QC repair (QC-005 … QC-017)

Round-3 rework. Every repair was driven from the frozen contract and pinned by a regression that was
first observed **failing** against the pre-round-3 source (restored from `6f1805b` for the RED pass:
20 of the 54 targeted tests failed, all with the expected reasons).

- [x] T4d.1 RED/GREEN QC-005 — `logStream.spec.ts`: spy `Array.prototype.join` around one `push` of
      1,000 one-character contiguous deltas and assert `joins === 1` (pre-fix: `999`, 500,499 chunk
      visits) and that a second contiguous push adds exactly one more materialisation.
- [x] T4d.2 GREEN QC-005 — `logStream.ts`: `appendChunk` only appends to the per-`streamKey` chunk
      buffer and marks the record dirty in `state.dirty`; `flushDirty(state)` materialises each dirty
      record once at the end of `push()`, so work is `O(k)` plus a single re-join per push.
- [x] T4d.3 RED/GREEN QC-006 — panel spec: a 5,001-row plain archive must keep its oldest row
      (`history 0`) reachable after the full-archive load and `log-load-older` expansion.
- [x] T4d.4 GREEN QC-006 — the explicit full archive loads with `createLogStreamAccumulator({
      maxLines: 0 })` and compaction suppressed (`archiveMode`), so the bounded live cap applies only
      to the tail; the panel publishes into a stable array the table windows over.
- [x] T4d.5 RED/GREEN QC-007 — panel spec: fetch/live overlap deduplicated on the initial load, on a
      full reload, for an in-place `reactive` bucket push, for a batch announced only by a revision
      bump, and a stable-array assertion (identical row identities, no retained-history copy).
- [x] T4d.6 GREEN QC-007 — occurrence-counted `eventKey` archive map (`rememberArchive`/
      `consumeArchived`), formatted-line identity dedupe for extras, `liveCursor` reset per load, and
      a `revision|length|lastKey` live signature that also sees in-place appends.
- [x] T4d.7 RED/GREEN QC-008 — panel spec: a request/response pair sharing one `card_id` renders
      exactly one `DecisionCardItem` plus one read-only
      `inline-conversation-decision-response`, in `timeline_seq` order.
- [x] T4d.8 GREEN QC-008 — `cardFor()` joins only `kind === 'decision_request'` entries.
- [x] T4d.9 RED/GREEN QC-009 — `LogTable.spec.ts`: tail-only text growth follows the bottom (row
      count pinned), the 32 px dead band both ways, a queued frame cancelled when `active` flips
      false, a queued frame not scrolling after the operator scrolls away, and inactive scroll events
      that cannot re-arm following; panel spec: the embedded table is paused while fullscreen is open.
- [x] T4d.10 GREEN QC-009 — `tailSignature` (`length:lastKey:lastTextLength`) drives the watch;
      `runScheduledScroll` re-gates `active`/`follow` inside the frame callback; `onScroll` returns
      early while inactive; the `active` watcher cancels a pending frame; the panel passes
      `activeTab === 'logs' && active !== false && !fullscreen`.
- [x] T4d.11 RED/GREEN QC-010 — panel spec with fake timers: a two-frame burst fires ~200 ms after
      the first event and again ~60 ms after the second (a trailing debounce, not a throttle from the
      first frame), and a selection change cancels the pending read (the new selection's archive
      already contains the frame, so any board read is provably stale).
- [x] T4d.12 GREEN QC-010 — `scheduleBoardRefresh` clears and re-arms on every qualifying frame;
      `cancelBoardRefresh()` on selection change and unmount.
- [x] T4d.13 RED/GREEN QC-011 — `artifact-text-preview-streaming.spec.ts`: a `ReaderDouble` records
      the read/cancel order (`read×4 → cancel`, exactly one `cancel`, `releaseLock` exercised), the
      `JSON.parse` spy must never be reached (and every recorded argument must re-parse through the
      real parser, which is what a parse of the 200 KiB invalid prefix would fail), and a euro sign
      split by the byte cap must be dropped rather than surfaced as `\uFFFD`.
- [x] T4d.14 VERIFY QC-011 RED — the spec fails when `cancel()` is skipped (read/cancel order), when
      the truncated branch parses (`expected "parse" to not be called`), and when the strict-decoder
      back-off is removed (`expected ... not to contain '\ufffd'`), each in isolation.
- [x] T4d.15 RED/GREEN QC-013 — panel spec: a log failure survives a later detail success, a detail
      failure survives a log success, and a successful full-archive retry clears the log error.
- [x] T4d.16 GREEN QC-013 — independent `logError`/`detailError` (`inline-log-error` /
      `inline-detail-error`), each cleared only at its own retry/success.
- [x] T4d.17 RED/GREEN QC-014 — panel spec: a checkpoint carrying `completed`, `decisions`,
      `test_evidence` and `next_steps` exposes all four groups.
- [x] T4d.18 GREEN QC-014 — the diary tab renders the four inspector-parity groups.
- [x] T4d.19 RED/GREEN QC-016 — `LogTable.spec.ts` asserts `log-prefix`/`log-tool`/`log-message`
      test ids and their content; GREEN adds the contracted `data-testid`s beside the CSS classes.
- [x] T4d.20 RED/GREEN QC-017 — panel spec: a late tail response and a late full-archive response for
      the previous node are both discarded (each fails when the `logGen` fence is neutralised), and
      html/text/link artifacts each route correctly, with the HTML iframe carrying
      `sandbox="allow-scripts"` (no `allow-same-origin`) inside the body-level modal.
- [x] T4d.21 QC-015 DISPUTED — the live and archived conversation sites repeat leaf markup by design:
      one `<template v-for>` cannot open a container partway through, the contract mandates the
      archived rows inside their own collapsed `<details>`, and the slice allow-list forbids a third
      component. QC downgraded it to a non-blocking suggestion; the behavioural defect it cited is
      fixed by T4d.8. Extraction belongs to `078b`.
- [x] T4d.22 VERIFY — targeted suites green (accumulator 11, `LogTable` 12, panel 31, artifact
      preview 4); full web suite 17 files / 224 tests green.

## Story 5 — Repository gates & closure

- [x] T5.1 `cd web && npm test -- --run` → 17 files / 224 tests green (198 before the
      round-3 regressions).
- [x] T5.2 `cd web && npm run typecheck` → clean (`tsc --noEmit`).
- [x] T5.3 `cd web && npm run build` → `vite build` produced `dist/` (48 modules, no warnings).
- [x] T5.4 `gofmt -l .` (empty), `go vet ./...` (clean), `go test ./... -count=1` (all packages ok).
- [x] T5.5 Record the truncation-header, added-spec, preview-cap, fence-assertion and
      event-log decisions in `research.md` (R1–R9).
- [x] T5.6 Write `/.sofa/artifacts/summary.md` with files, test counts, verification output, and the
      bounded-DOM / no-`/api/v1/decisions` confirmations.

## Out of Scope (slice `078b`)

- Canvas/`DagCanvas.vue` in-node expansion wiring, `NodeInspectorDrawer.vue` integration,
  `App.vue` / `RunDetailView.vue` / `router.ts` changes, and any `web/src/api/client.ts`,
  `package.json` or `package-lock.json` edit.
