# Implementation Plan: `078a` Log Table, Inline Panel & Stream Accumulator

**Feature Directory**: `specs/078a-webui-log-table-and-node-inline-panel/`

**Blueprint**: `docs/stage6/078a-webui-log-table-and-node-inline-panel.md`

## Technical Context

- Vue 3.5 `<script setup>` + TypeScript, Vitest 3 + `@vue/test-utils`, jsdom.
- Existing pure log projection: `web/src/lib/logStream.ts` (`buildLogLines`).
- `web/src/api/client.ts` already exports `apiRequest`, `parseNDJSON`, `getNode`,
  `postBoardMessage`, `rerunNode`, `respondDecision`, `mintPreviewUrl`. It is **read-only** in this
  slice, so the tail-log header (`X-Sofa-Logs-Truncated`) is read by issuing the request through
  `apiRequest` directly.

## Design Decisions

1. **Accumulator = stateful engine.** The delta/snapshot state machine currently inline in
   `buildLogLines` is extracted into a private `createStreamEngine()`. `buildLogLines` becomes a
   one-shot engine run with `maxLines: 0` (unbounded) so existing behaviour and exports are
   unchanged. `createLogStreamAccumulator` wraps the same engine with a cursor, `maxLines = 5000`
   in-place truncation, and `reset()`.
2. **Tail-only object replacement.** Open delta lines keep their chunk list; appending a chunk
   replaces only that line at its stored index with a fresh shallow object (`lines[index] = next`);
   every previously emitted object stays reference-identical. `maxLines` truncation uses
   `Array.prototype.splice` so the returned array identity also stays stable.
3. **Windowed DOM in `LogTable`.** `visibleCount` starts at `windowSize`; hidden rows collapse into
   a single banner row; each click adds 500 rows. No virtual spacer is required.
4. **Panel I/O.** One `Promise.all([getNode, tailLogs])` on mount; `apiRequest` + `parseNDJSON` +
   `X-Sofa-Logs-Truncated` header for truncation; `?tail_lines=500`. No `listDecisions`, no
   `/api/v1/decisions`.
5. **Fencing.** `let loadGen = 0`; bump before every load; discard when `gen !== loadGen`; bump on
   unmount.
6. **Rows are read-only if unjoined.** `decision_request` entries are joined to
   `detail.decision_cards` by `card_id`; unmatched entries render as read-only bubbles.
7. **Streaming preview.** `ArtifactTextPreview` reads `resp.body.getReader()` in chunks, caps at
   200 KiB, calls `cancel()` once, trims a partial UTF-8 tail, and only pretty-prints JSON when the
   document is complete.

## Constitution Gates

- TDD: RED tests written and executed before implementation (see `tasks.md`).
- No spec → no code: this feature directory is the active contract.
- Untrusted artefact isolation stays delegated to `ArtifactSandboxPreview` (`sandbox="allow-scripts"`,
  no `allow-same-origin`); this slice adds no new HTML rendering path.
- Verification: `npm ci`, `npm test -- --run`, `npm run typecheck`, `npm run build`, plus the
  unaffected Go gates (`gofmt -l .`, `go vet ./...`, `go test ./... -count=1`).

## Project Structure

```
web/src/lib/logStream.ts                                  # accumulator + unchanged pure exports
web/src/components/LogTable.vue                           # new bounded table
web/src/components/NodeInlinePanel.vue                    # new tri-tab node terminal
web/src/components/ArtifactTextPreview.vue                # streaming cutoff
web/src/components/LogTable.spec.ts                        # new
web/src/components/NodeInlinePanel.spec.ts                 # new
web/src/lib/logStream.spec.ts                              # new
web/src/__tests__/artifact-text-preview-streaming.spec.ts   # new
```

## Phase Plan

1. Spec artefacts + contracts.
2. RED: all four suites fail for the expected reason.
3. GREEN: `logStream.ts` → `LogTable.vue` → `ArtifactTextPreview.vue` → `NodeInlinePanel.vue`.
4. Full `npm test -- --run` + typecheck + build, then Go gates.
