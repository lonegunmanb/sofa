# Quickstart: 077 `DagCanvas.vue`

## Install

`web/node_modules` is not committed:

```bash
cd /workspace/web && npm ci
```

## Run only the new spec

```bash
cd /workspace/web && npx vitest run src/components/DagCanvas.spec.ts
```

## Run the whole frontend suite (legacy specs must stay green)

```bash
cd /workspace/web && npm test -- --run
```

## Type-check and build

```bash
cd /workspace/web && npm run typecheck && npm run build
```

## Try it by hand

```ts
// In a future view (078b) — this slice deliberately does not wire it up.
const canvas = ref<InstanceType<typeof DagCanvas>>()
canvas.value?.focusNode('merge.main')       // 380 ms ease to centre, zoom >= 0.78
canvas.value?.fitGraph(false)               // instant whole-world fit
```

Wheel over the canvas zooms around the cursor; a wheel over `.custom-scroll` inside an expanded card
scrolls the log unless `Ctrl`/`Cmd` is held.

## Repo-wide gates

```bash
cd /workspace && gofmt -l . && go vet ./... && go test ./... -count=1
```
