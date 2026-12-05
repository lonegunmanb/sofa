# Quickstart: 081a Decision Card Brief, Widget & Forms

## Prerequisites

- Node 20+ (Vite 6 / Vitest 3) and Go 1.24+.
- `web/node_modules` is not committed; install once:

```bash
npm --prefix web ci
```

## Run the unit tests

```bash
# Targeted slice suite (the five TDD cases + security guards)
npm --prefix web test -- --run src/components/DecisionCardItem.spec.ts

# Full frontend suite (proves DecisionsView/NodeInlinePanel consumers still work)
npm --prefix web test -- --run

# TypeScript
npm --prefix web run typecheck
```

## See the brief, forms and widget locally

1. Build the embedded dashboard and start the server:

```bash
go run ./scripts/build-webui.go
go run ./cmd/sofa serve            # or the existing local serve command you use
```

2. Open `http://127.0.0.1:8080/decisions` (or the dashboard route that hosts
   `DecisionsView.vue`) while a run has a pending decision card.

3. A card with `context`, `category`, `tags`, `snapshot` and `blocking_nodes` renders the brief at
   the top. A card with `questions[]` renders the multi-question form; a legacy card keeps the 060e
   radio list and `Other (Custom answer)`.

4. A card with `has_widget: true` shows the `sandbox: null-origin · connect-src 'none'` badge. Click
   `Toggle Concept Widget` to mint a 5-minute ticket and load the sandboxed iframe. The widget may
   post `{type: 'sofa-widget-resize', height}` to size itself between 140 and 560 px.

5. To iterate on the Vue source without rebuilding Go assets:

```bash
npm --prefix web run dev          # Vite proxies /api to 127.0.0.1:8080
```

## Verify the sandbox by hand

- Inspect the iframe in DevTools: sandbox must read exactly `allow-scripts`, and
  `referrerpolicy` must be `no-referrer`.
- In the widget console, `fetch('/api/v1/runs')` must be blocked by CSP (`connect-src 'none'`).
- In the dashboard console, the widget cannot read `window.parent` because the origin is `"null"`.

## Full gates

```bash
go run ./scripts/build-webui.go
go test ./internal/webui/... ./cmd/... -count=1
gofmt -l .
go vet ./...
go test ./... -count=1
```
