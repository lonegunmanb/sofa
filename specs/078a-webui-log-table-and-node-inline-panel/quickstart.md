# Quickstart: `078a`

## Prerequisites

- Node 18+ (Node 20 recommended), npm.
- No backend required: every suite mocks `web/src/api/client` or `fetch`.

## Setup

```bash
cd web
npm ci
```

## Run the slice suites (RED first, then GREEN)

```bash
cd web
npm test -- --run src/lib/logStream.spec.ts
npm test -- --run src/components/LogTable.spec.ts
npm test -- --run src/components/NodeInlinePanel.spec.ts
npm test -- --run src/__tests__/artifact-text-preview-streaming.spec.ts
```

## Full verification

```bash
cd web
npm test -- --run        # whole frontend suite
npm run typecheck        # tsc --noEmit
npm run build            # vite build
cd ..
gofmt -l .               # must print nothing
go vet ./...
go test ./... -count=1
```

## Manual smoke (after `078b` wires the panel)

1. Open a running run with a multi-epoch worker.
2. Expand the worker card → the inline panel opens on the **Live Logs** tab.
3. Scroll up more than 32 px → auto-follow stops; scroll back to the bottom → it resumes.
4. Click **Show older logs (N hidden)** → 500 more rows mount; the DOM stays bounded.
5. Click **Fullscreen terminal** → the modal renders at `document.body`, unaffected by canvas zoom.
6. Switch to **Diary & Artifacts** → checkpoints, branch copy, artifact previews.
7. Switch to **Actions** → conversation in `timeline_seq` order, inline pending decision card,
   interject form, rerun form with a required reason.

## Troubleshooting

| Symptom | Cause |
|---------|-------|
| `Cannot find module '../api/client'` in a spec | the mock factory must export every imported binding (`getNode`, `apiRequest`, `parseNDJSON`, `postBoardMessage`, `rerunNode`, `respondDecision`, `listDecisions`, `mintPreviewUrl`) |
| Modal appears clipped inside a card | the overlay is not inside `<Teleport to="body">` |
| `NaN` col width after resize | `clientX` was not defined on the dispatched `Event` (jsdom has no `PointerEvent`) |
