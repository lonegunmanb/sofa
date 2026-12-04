# Quickstart: 076 Router Deep-Link + `dagLayout`

## Install

`web/node_modules` is not committed:

```bash
cd /workspace/web && npm ci
```

## Run only the two new specs

```bash
cd /workspace/web && npm test -- --run src/router.spec.ts src/lib/dagLayout.spec.ts
```

## Run the whole frontend suite (includes legacy `src/__tests__/*`)

```bash
cd /workspace/web && npm test -- --run
```

## Type-check

```bash
cd /workspace/web && npm run typecheck
```

## Try it by hand

```ts
import { parsePath, buildRunNodeShareUrl } from './router'
import { buildDagLayout, buildDagGeometryKey } from './lib/dagLayout'

parsePath('/runs/run-99', '?node=dynamic_worker.s%5B%2201%22%5D')
// => { name: 'run-detail', runId: 'run-99', nodeAddr: 'dynamic_worker.s["01"]' }

buildRunNodeShareUrl('run-99', 'worker.a')
// => 'http://127.0.0.1:8080/runs/run-99?node=worker.a'

const layout = buildDagLayout(nodes, new Set(['worker.a']), false)
layout.boxes.get('worker.a') // => { x: 80, y: …, w: 456, h: 336, rank: 0, … }
buildDagGeometryKey(nodes, new Set(['worker.a']), false)
```

## Repo-wide gates

```bash
cd /workspace && gofmt -l . && go vet ./... && go test ./... -count=1
```
