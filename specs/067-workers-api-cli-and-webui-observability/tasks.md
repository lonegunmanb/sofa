# Tasks: 067 Workers API, CLI and WebUI Observability

Legend: every story lists **RED** (failing test) tasks before **GREEN** (implementation) tasks. RED
is confirmed by running the targeted command and recording the actual failure text below. GREEN
means the same command passes. `[x]` = complete.

**Observed RED evidence (before implementation, `go test ./internal/server/ -run TestListWorkers -count=1`):**

```
# github.com/lonegunmanb/sofa/internal/server_test [github.com/lonegunmanb/sofa/internal/server.test]
internal/server/workers_test.go:173:73: undefined: server.WorkersResponse
internal/server/workers_test.go:177:18: undefined: server.WorkersResponse
internal/server/workers_test.go:182:43: undefined: server.WorkersResponse
internal/server/workers_test.go:182:85: undefined: server.WorkerView
internal/server/workers_test.go:190:16: undefined: server.WorkerView
internal/server/workers_test.go:195:5: c.Workers undefined (type *server.Config has no field or method Workers)
internal/server/workers_test.go:272:26: undefined: server.PlacementRejectionsView
FAIL	github.com/lonegunmanb/sofa/internal/server [build failed]
```

**Observed RED evidence (before implementation, `go test ./internal/cli/ -run TestWorkersList -count=1`):**

```
--- FAIL: TestWorkersListTable (0.00s)
    workers_cmd_test.go:150:
        	expected: 0
        	actual  : 1
        	Messages: 	error: unknown command "workers" for "sofa"
        	            	Did you mean this?
        	            		worker
```

**Observed RED evidence (before implementation, `npm --prefix web test -- --run src/views/WorkersView.spec.ts`):**

```
Error: Failed to resolve import "./WorkersView.vue" from "src/views/WorkersView.spec.ts". Does the file exist?
  Plugin: vite:import-analysis
  File: /workspace/web/src/views/WorkersView.spec.ts:4:24
 Test Files  1 failed (1)
      Tests  no tests
```

`src/router.spec.ts` and `src/api/client.spec.ts` were RED for the same run in the same command
(`parsePath('/workers')` fell through to `{ name: 'runs' }`; `listWorkers` was not exported).

All of the above turned GREEN after the implementation steps below.

## Story 1 — `GET /api/v1/workers` read-only projection

- [x] T1.1 RED: `internal/server/workers_test.go` — `TestListWorkersSnapshot` over a multi-machine
      fixture (`cpu-1` with two leases, one of them a `MergeActor` slot; `gpu-1` with one healthy
      and one unhealthy card plus an active drain reservation; one pending claim carrying all six
      rejection counters).
- [x] T1.2 RED: `TestListWorkersDeadFiltering` (DEAD hidden by default, present with
      `?include_dead=true`), `TestListWorkersUnauthorized` (401 without bearer token),
      `TestListWorkersRegistryUnconfigured` (503), `TestListWorkersRegistryError` (500),
      `TestListWorkersEmptyFleet`.
- [x] T1.3 Confirm RED: `go test ./internal/server/ -run TestListWorkers -count=1` fails to build
      for the reasons quoted above.
- [x] T1.4 GREEN: `internal/server/workers_handlers.go` — consumer-owned `WorkerLister` interface,
      `WorkersResponse`/`WorkerView`/`ResourcesView`/`LeaseView`/`DeviceView`/
      `ReservedForDrainView`/`PlacementRejectionsView`/`PendingClaimView`/`ActiveDrainView`,
      `handleListWorkers`, and the pure projection helpers (`buildWorkersResponse`,
      `sanitizedAttributes`, `requestedDeviceCount`, `parseDeviceMemory`).
- [x] T1.5 GREEN: `internal/server/server.go` — `Config.Workers WorkerLister` and
      `authed.Get("/workers", s.handleListWorkers)` inside the bearer-auth group.
- [x] T1.6 GREEN: `internal/cli/server_cmd.go` — both `server.New(...)` call sites (dev co-located
      and distributed) inject the registry client adapter.
      **Deviation from the blueprint (verified against source):** `registry.ClientStub` exposes
      `ListProcesses` as a *function field* (`ImplActorClientStub` populates it), so
      `*registry.ClientStub` does not satisfy a method-set interface. The repository already has
      `daprControlPlaneAdapter.ListProcesses` delegating to `daemon.ListSlotLeases`, which is the
      object the registry stub is assigned into, so that adapter is injected instead.
- [x] T1.7 GREEN: `go test ./internal/server/ -run TestListWorkers -count=1` → `ok`.

## Story 2 — `sofa workers list`

- [x] T2.1 RED: `internal/cli/workers_cmd_test.go` — `TestWorkersListTable` (aligned header and
      `4.5 / 16.0` CPU, GiB memory, `reserved-queue-#1` notes), `TestWorkersListPendingQueueFunnel`
      (footer with six-dimension summary), `TestWorkersListJSON` (`--json`), `TestWorkersListAll`
      (`--all` → `include_dead=true`), `TestWorkersListUnauthorized` (401 → `APIError` text,
      non-zero exit).
- [x] T2.2 Confirm RED: `go test ./internal/cli/ -run TestWorkersList -count=1` fails with
      `unknown command "workers" for "sofa"` (quoted above).
- [x] T2.3 GREEN: `internal/cli/client.go` — `apiClient.listWorkers(includeDead bool, out any) error`
      following `doJSON`.
- [x] T2.4 GREEN: `internal/cli/workers_cmd.go` — command, flags, table renderer, pending-queue
      footer; `internal/cli/command.go` registers it in `NewCommand`.
- [x] T2.5 GREEN: `go test ./internal/cli/ -run TestWorkersList -count=1` → `ok`.

## Story 3 — Vue `WorkersView` and shell wiring

- [x] T3.1 RED: `web/src/router.spec.ts` — `/workers` and `/workers/` parse to `{ name: 'workers' }`
      and drop query parameters.
- [x] T3.2 RED: `web/src/api/client.spec.ts` — `listWorkers()` GETs `/api/v1/workers` with no
      `method` override; `listWorkers(true)` GETs `/api/v1/workers?include_dead=true`.
- [x] T3.3 RED: `web/src/views/WorkersView.spec.ts` — proportional segments, drain ghost,
      `Reserved for Queue #1` wording, GPU header arithmetic, unhealthy card, capability/meta pill
      separation, keyword/runtime/Include Dead controls, desktop hover + click navigation, touch
      first-tap strip, Active Leases list, placement-funnel badges, empty-queue funnel, 5s
      visibility-aware polling, non-overlapping requests, cleanup, and no `sofa-events` WebSocket.
- [x] T3.4 Confirm RED: `npm --prefix web test -- --run src/views/WorkersView.spec.ts` fails to
      resolve `./WorkersView.vue` (quoted above).
- [x] T3.5 GREEN: `web/src/api/types.ts` — eight DTO interfaces mirroring the server JSON exactly.
- [x] T3.6 GREEN: `web/src/api/client.ts` — `listWorkers(includeDead = false)` normalizing absent
      `workers`/`pending_claims` to `[]`.
- [x] T3.7 GREEN: `web/src/router.ts` — `'workers'` in `RouteName` and the `parsePath` branch.
- [x] T3.8 GREEN: `web/src/App.vue` — `Workers` nav entry,
      `defineAsyncComponent(() => import('./views/WorkersView.vue'))` so the view stays out of the
      shell chunk, and the `currentRoute.name === 'workers'` render branch.
- [x] T3.9 GREEN: `web/src/views/WorkersView.vue` — pure HTML/CSS proportional bars (no chart
      library), responsive grids, polling with `document.hidden` gating.
- [x] T3.10 GREEN: `npm --prefix web test -- --run` → `26 passed`, `397 passed`.

## Story 4 — Documentation

- [x] T4.1 `docs/architecture-contract.md` §7 documents `GET /api/v1/workers` (auth,
      `?include_dead`, ordering guarantees) and `sofa workers list [--all] [--json]`.

## Verification gates

| # | Command | Observed output | Result |
|---|---------|-----------------|--------|
| 1 | `go test ./internal/server/... ./internal/cli/... -count=1` | `ok github.com/lonegunmanb/sofa/internal/server 1.229s`, `ok github.com/lonegunmanb/sofa/internal/cli 10.390s` | PASS |
| 2 | `gofmt -l .` | no output | PASS |
| 3 | `go vet ./...` | no output, exit 0 | PASS |
| 4 | `go test ./... -count=1` | every package `ok` (incl. `internal/server 1.890s`, `internal/webui 0.016s`) | PASS |
| 5 | `npm --prefix web run typecheck` | `tsc --noEmit` produced no diagnostics | PASS |
| 6 | `npm --prefix web test -- --run` | `Test Files 26 passed (26)`, `Tests 397 passed (397)` | PASS |
| 7 | `go run ./scripts/build-webui.go` | `Synced /workspace/web/dist -> /workspace/internal/webui/dist`; `WorkersView` emitted as its own 12.88 kB chunk, absent from the shell chunk | PASS |
| 8 | `git status --short` | only this slice's files (`docs/architecture-contract.md`, `internal/server/workers_test.go`, `internal/webui/dist/**`, `web/src/{App.vue,router.ts,api/{types,client}.ts,views/WorkersView.{vue,spec.ts}}`, `specs/067-…/tasks.md`) | PASS |

Gate 1 was re-run after `gofmt -w internal/server/workers_test.go`, so its numbers include the
formatting fix.
