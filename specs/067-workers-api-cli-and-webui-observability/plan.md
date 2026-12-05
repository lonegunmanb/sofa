# Implementation Plan — 067 Workers API, CLI & WebUI Observability

**Feature**: `067-workers-api-cli-and-webui-observability`
**Branch**: `067-workers-api-cli-and-webui-observability`
**Spec**: [spec.md](./spec.md)

## 1. Technical Context

| Layer | Technology | Notes |
|-------|-----------|-------|
| Backend | Go 1.x, `net/http`, `encoding/json` | New `internal/server/workers_handlers.go`; no new dependency. |
| Registry boundary | `internal/actor/registry` (`ListProcesses`, `ListProcessesReq/Resp`) | Consumed through a consumer-owned `WorkerLister` interface. |
| CLI | `spf13/cobra` + `text/tabwriter` | New `internal/cli/workers_cmd.go`; flags via `clientFlags`. |
| Frontend | Vue 3 `<script setup>` + TypeScript + Vite | New `web/src/views/WorkersView.vue`; pure HTML/CSS. |
| Frontend tests | Vitest + Vue Test Utils (jsdom, `css: true`) | New `WorkersView.spec.ts`. |
| Bundling | `go run ./scripts/build-webui.go` → `internal/webui/dist` | Async chunk keeps the shell small. |

### 1.1 Layer flow

```
ProcessRegistryActor.ListProcesses  (frozen wire types)
        │  registry.NewClientStub(cpClientProvider())
        ▼
server.Config.Workers : server.WorkerLister          ← consumer-owned boundary
        ▼
GET /api/v1/workers?include_dead=true                ← JSON DTO projection
        ├── internal/cli/workers_cmd.go  (table / --json)
        └── web/src/api/client.ts#listWorkers → WorkersView.vue (5s poll)
```

## 2. Injected Interface Design

`internal/server/workers_handlers.go` owns the interface it consumes:

```go
type WorkerLister interface {
    ListProcesses(ctx context.Context, req *registry.ListProcessesReq) (*registry.ListProcessesResp, error)
}
```

- `registry.ClientStub` already satisfies it structurally, so no adapter is required.
- `server.Config` gains `Workers WorkerLister`; a nil value is a first-class `503` state
  (distributed mode where the Dapr sidecar/actor is unavailable).
- No `os/exec`, container CLI, or Dapr transport type leaks into the handler: the handler
  only sees `context.Context` + registry DTOs.
- The CLI shares nothing with the server package; it decodes the REST JSON into local DTOs,
  preserving the process boundary.

## 3. Constitution Check

| Principle | Status | Evidence |
|-----------|--------|----------|
| I — Spec-Driven Development | PASS | `specs/067-…/` created before production code; every task maps to an AC. |
| II — Library-First / No Re-implementation | PASS | `ListProcesses` is used verbatim; processes/leases/pending claims are read, never recomputed or re-sorted by the handler beyond the documented deterministic ordering. No `golden` capability is touched. |
| III — Test-First (Red → Green → Refactor) | PASS | Each story has a failing test captured in `tasks.md` before implementation. |
| IV — Integration & Real Dependencies | PASS | Backend tests use `httptest` against the real router/middleware; CLI tests use a real `httptest` server; no CLI stdout mocking for Git/runtime. |
| V — Observability & Operability | PASS | This slice *is* observability: capacity, leases, devices, drain reservations, and the six-dimension rejection funnel. No secrets are exposed (FR-8). |
| VI — Simplicity / Anti-Monolith | PASS | One endpoint, one command, one view. New files keep `handlers.go` and `App.vue` from growing; `WorkersView` is async-loaded. |

**Complexity Tracking**: none. No violations.

## 4. Phase Plan

### Phase 0 — Specification (this directory)

`spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/workers-api.md`,
`quickstart.md`, `tasks.md`.

### Phase 1 — Server (TDD)

1. Write `internal/server/workers_test.go` (RED: package does not compile / 404).
2. Add `internal/server/workers_handlers.go`: `WorkerLister`, DTOs, `handleListWorkers`,
   pure projection helpers (`buildWorkerView`, `buildDeviceViews`, `buildPendingClaimViews`).
3. `internal/server/server.go`: add `Workers WorkerLister` to `Config` and
   `authed.Get("/workers", s.handleListWorkers)`.
4. `internal/cli/server_cmd.go`: wire both `server.New` call sites with
   `Workers: registry.NewClientStub(cpClientProvider())`.

### Phase 2 — CLI (TDD)

1. Write `internal/cli/workers_cmd_test.go` (RED: `unknown command "workers"`).
2. Add `apiClient.listWorkers(includeDead bool, out any) error` in `client.go`.
3. Add `internal/cli/workers_cmd.go`: `newWorkersCommand`, `newWorkersListCommand`,
   table renderer, pending-queue/funnel footer.
4. Register `newWorkersCommand(flags)` in `internal/cli/command.go`.

### Phase 3 — Web (TDD)

1. Extend `web/src/router.spec.ts`, `web/src/api/client.spec.ts`; add
   `web/src/views/WorkersView.spec.ts` (RED).
2. `web/src/api/types.ts` + `web/src/api/client.ts`: `WorkersResponse` and `listWorkers`.
3. `web/src/router.ts`: `'workers'` route name + `/workers` parse.
4. `web/src/App.vue`: `Workers` nav entry + `defineAsyncComponent` + render branch.
5. `web/src/views/WorkersView.vue`: polling, filters, card grid, segments, ghost, GPU
   tiles, funnel panel, touch ownership strip.

### Phase 4 — Verification & Documentation

1. `go test ./internal/server/... ./internal/cli/... -count=1`
2. `gofmt -l .`
3. `go vet ./...`
4. `go test ./... -count=1`
5. `npm --prefix web run typecheck`
6. `npm --prefix web test -- --run`
7. `go run ./scripts/build-webui.go` + dist equivalence check
8. `git status --short` (inspection only)
9. Update `docs/architecture-contract.md` §7.
10. Write `/.sofa/artifacts/summary.md`.

## 5. Risk Register

| Risk | Mitigation |
|------|-----------|
| `internal/server` gains a `registry` import, risking import cycles. | `registry` does not import `server`; verified by `go build ./...`. |
| Async `WorkersView` chunk changes shell bundle size. | `defineAsyncComponent` + Vite `manualChunks`; existing App-level tests assert shell still renders. |
| Token/secret leakage via `attributes`. | Explicit allow-list in `sanitizedAttributes` + test asserting sensitive keys are dropped. |
| Poll storms while tab hidden. | `document.hidden` guard + in-flight guard + `clearInterval` on unmount, asserted in specs. |
| CSS-only proportional segments drift from data. | Percentages computed in one helper, asserted numerically in `WorkersView.spec.ts`. |

## 6. Definition of Done

- All tasks in `tasks.md` checked with captured RED evidence.
- The eight verification gates pass with recorded output.
- `internal/webui/dist` matches a fresh build.
- `docs/architecture-contract.md` documents the endpoint and CLI.
- `/.sofa/artifacts/summary.md` written.
