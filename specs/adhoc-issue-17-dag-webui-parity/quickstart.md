# Quickstart: manual reproduction and verification of Issue #17

## 0. Prerequisites

```bash
npm --prefix web ci
go version   # module github.com/lonegunmanb/sofa
```

## 1. Backend live node events (D1)

```bash
go test ./internal/actor/run/ -run TestRunEvents -count=1 -v
```

Expected: `PASS`. Then a live smoke test:

1. Start the server and open a run whose plan contains a `dynamic_worker`:
   `GET /api/v1/runs/{run_id}` in the browser, DevTools → WS frames.
2. Assert frames with `"kind":"node_status"` and `"prior_status"` arrive while the run stays
   `RUNNING`, plus exactly one `"kind":"topology_changed"` per expansion with a non-empty `added`.
3. `"epoch":0` is present literally for a merge node before it merges (never omitted).

## 2. Serialized chain and edge styling (D2)

```bash
npm --prefix web run test -- --run src/lib/dagLayout.spec.ts
```

Manual: open a run with `serialized_worker "chain"` over three slices and a merge.
Expected lane: `chain -> chain[s0] -> chain[s1] -> chain[s2] -> merge` (no edge from `chain` straight
to the merge). Edges out of a `dynamic_worker` are green and dashed; edges along a serialized chain are
orange and solid; a live target animates a running flow; every edge ends in an arrow head.

## 3. Scroll chain (D3)

Manual: open the inline panel on a node with thousands of log lines, then scroll the page.
Expected: the log table scrolls internally; the page height does not grow; `.log-viewer` has
`min-height: 0` and `max-height: var(--log-viewer-max-height, 420px)`.

```bash
npm --prefix web run test -- --run src/components/LogTable.spec.ts
```

## 4. Inline panel (D4)

Manual checks:

1. Trigger a board message for the selected node: only the board projection refetches (Network tab
   shows `GET /nodes/{id}?projection=board`), never the node logs.
2. Select a `worker` node: no `/decisions` request at all (NFR-6).
3. Reply to a decision whose option is `Approve` and whose text is `ship it`: the read-only bubble
   shows `Approve — ship it`.
4. The interject form is visible without switching tabs, and switching tabs preserves scroll
   position (`v-show`).

```bash
npm --prefix web run test -- --run src/components/NodeInlinePanel.spec.ts
```

## 5. Canvas markers and cards (D5)

```bash
npm --prefix web run test -- --run src/components/DagCanvas.spec.ts
```

Manual: no `<path>` exists inside `<defs>`; every card shows `kind`, `status`, `e{epoch}`
(including `e0`), a status colour class, and a three-line summary. Compound folding, `#URL`, expand
toggle, zoom bar and minimap keep working.

## 6. Run detail header and live refresh (D6)

Manual:

1. The header shows the **full** run id; the copy button writes it to the clipboard and shows
   "Copied"; with `navigator.clipboard` undefined the fallback still copies (no exception thrown).
2. Fire a burst of WS frames: exactly one `GET /api/v1/runs/{id}` in the debounce window.
3. Clicking a card opens `node-inline-panel`; `node-inspector-drawer` never appears.
4. The WS URL contains no `topics=` parameter.

```bash
npm --prefix web run test -- --run src/views/RunDetailView.spec.ts src/__tests__/run-dag-ws.spec.ts
```

## 7. Stable canvas suite (F3)

```bash
for i in 1 2 3 4 5; do npx --prefix web vitest run src/components/DagCanvas.spec.ts || break; done
```

Expected: 5/5 green.

## 8. Full gate

```bash
go test ./internal/actor/run/... ./internal/server/... -count=1
npm --prefix web test -- --run
npm --prefix web run typecheck
go run ./scripts/build-webui.go
go test ./internal/webui/... ./cmd/... -count=1
gofmt -l .
go vet ./...
go test ./... -count=1
```
