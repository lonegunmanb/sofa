# Quickstart — 078b

## Prerequisites
- Node 20+, npm 10+
- From the repo root: `cd web`

## Install (once)
```bash
npm ci    # or npm install when no lockfile is present
```

## Targeted TDD loop
```bash
npx vitest run src/__tests__/run-dag-ws.spec.ts
```

## Full gates
```bash
npm test -- --run
npm run typecheck
npm run build
```

## Manual smoke
1. `npm run dev` (proxies `/api` to `127.0.0.1:8080`).
2. Open `/runs`; the global socket URL in devtools must be
   `ws://127.0.0.1:5173/api/v1/ws?topics=sofa.run.events` — no `sofa-events` deltas.
3. Open `/runs/<id>?node=<addr>`; the node is centered (`focusNode`), expanded, and its inline panel
   streams logs. The socket URL for this view must be exactly `.../api/v1/ws?run_id=<id>`.
4. Expand two parallel cards and confirm each panel only shows its own node's lines.
5. Press `轮巡运行中` repeatedly; focus cycles over `RUNNING` nodes and the address bar follows.
6. Resize below 768px (or use device emulation); click a node → bottom sheet `data-testid="mobile-node-sheet"`
   appears at 78dvh; tap the handle to toggle 94dvh; `✕` closes; controls live inside `操作 ▾`.
7. On `/runs`, rows become cards; `Inspect` stays primary and the other actions sit under `更多 ▾`.
8. Check the network panel: the badge requests only `/api/v1/decisions?status=PENDING&count_only=true`.
