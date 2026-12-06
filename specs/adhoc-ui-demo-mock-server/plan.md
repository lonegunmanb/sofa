# Implementation Plan: Local UI Demo Mock Server

**Feature**: `specs/adhoc-ui-demo-mock-server` | **Date**: 2026-12-06 | **Spec**: [spec.md](spec.md)

## Summary

Build a reusable, compile-time-checked local UI inspection server (`internal/uidemo` + `cmd/sofa-ui-demo`) that mounts an in-memory `server.Backend`, in-memory `blob.Store`, and in-memory `server.WorkerLister` directly onto the real `internal/server.Server` (`DevMode: true`). This exercises 100% of the production HTTP handlers, WebSocket hub, ticketed artifact/widget CSP sandboxes, and `.sofaplan` HCL/variables extraction with zero modifications to `web/` or `cmd/sofa`.

## Technical Context

- **Language / Version**: Go (existing module `github.com/lonegunmanb/sofa`)
- **Primary Dependencies**: Existing internal packages only (`internal/server`, `internal/webui`, `internal/actor/run`, `internal/actor/node`, `internal/actor/config`, `internal/actor/registry`, `internal/artifact`, `internal/blob`, `internal/plan`, `internal/session`, `internal/worker/runner`, `internal/third_party/wontonsched`, `github.com/zclconf/go-cty/cty`). Zero new third-party dependencies.
- **Testing**: Tier 1 Go unit tests (`go test ./internal/uidemo/... ./cmd/sofa-ui-demo/...`) exercising real `httptest` / ephemeral listener + WebSocket client against `uidemo.NewServer`.
- **Target Platform**: Cross-platform (Windows/Linux/macOS), loopback-only default (`127.0.0.1:8080`).

## Constitution & Workspace Compliance

- **No Spec, No Code**: Covered by `specs/adhoc-ui-demo-mock-server/`.
- **TDD**: Failing tests written before implementation for every module in `internal/uidemo` and `cmd/sofa-ui-demo`.
- **Zero `golden` Re-Implementation**: Real `.sofaplan` zip archive is constructed using the existing `internal/plan` structs (`plan.CompiledPlan` + `plan.Manifest` + source `*.sofa.hcl` files) so `internal/server`'s real `handleGetRunVars` and `handleNodeHCL` unpack and inspect it directly.
- **Zero Production Pollution**: `cmd/sofa` is untouched; `web/` is untouched.

## Project Structure

```text
internal/uidemo/
├── memblob.go          # Thread-safe in-memory blob.Store with SHA-256 verification
├── backend.go          # Thread-safe in-memory server.Backend + interactive mutations & WS hooks
├── workers.go          # Realistic server.WorkerLister fleet fixture (CPU, GPU, MIG, drain, pending)
├── plan_archive.go     # Helper to build real .sofaplan zip archives (manifest + compiled plan + HCL)
├── fixtures.go         # 4 preset runs (complex, scale, interactive/logs/decisions, diverged) + logs/artifacts
├── server.go           # DemoServer lifecycle wrapper (server.Server + optional live WS log ticker)
└── demo_test.go        # Comprehensive Tier 1 TDD suite (HTTP, WS, mutations, previews, HCL/vars, workers)

cmd/sofa-ui-demo/
├── main.go             # CLI entrypoint (--addr, --ui-dir, --live-logs, --log-interval, graceful shutdown)
└── main_test.go        # Flag parsing and startup/shutdown tests
```

## Key Design Details

1. **Blob Key Alignment**:
   - Use the exact log blob key convention expected by `internal/server/handlers.go` (`openNodeLogShard`) — we will inspect `openNodeLogShard` before writing `fixtures.go` so multi-epoch log shards and `?epoch=` / `?tail_lines=` work seamlessly.
   - Store artifacts and decision widget HTML blobs in `MemBlobStore` with verified SHA-256 digests so `POST .../preview-ticket` + `GET .../content?ticket=...` and `POST .../widget-ticket` + `GET .../widget?ticket=...` exercise the real HMAC ticket signer and sandbox CSP headers.
2. **Real `.sofaplan` Zip Archive**:
   - Pack valid HCL source files (`main.sofa.hcl` with `variable`, `worker`, `dynamic_worker`, `gatekeeper`, `merge`, `output`) + `manifest.json` + `plan.json` into a zip in `MemBlobStore`, and set `RunSummary.PlanBlobKey` / `PlanSHA256` and `GetRunStateResp.PlanBlobKey` / `PlanSHA256`.
   - This makes both `GET /api/v1/runs/{run_id}/vars` (Variables & Outputs drawer) and `GET /api/v1/runs/{run_id}/nodes/{node_id}/hcl` (CodeMirror 6 `NodeDivergeModal`) work out of the box!
3. **Interactive Mutations & WebSocket Broadcasts**:
   - `EnqueueInterjection`: appends human `ConversationEntry` (`TimelineSeq` incremented) + simulated agent reply entry, updates `PendingUnrepliedHumanCount`, and publishes a `sofa.run.events` WS notification.
   - `SubmitDecision`: marks the matching card `ANSWERED`, records `SelectedOption`/`AnswerText`/`Answers`, transitions the node from `WAITING_HUMAN` to `RUNNING` (or `SUCCEEDED` for trap approval), updates run status if no other cards are pending, and publishes `sofa.run.events`.
   - `RerunNode`: increments `CurrentEpoch`, sets node to `RUNNING`, seeds a fresh log shard for the new epoch in `MemBlobStore`, and publishes `sofa.run.events`.
   - `PauseRun` / `ResumeRun`: toggles `ManualPaused` and run status (`PAUSED` ↔ `RUNNING`/`WAITING_HUMAN`), publishing `sofa.run.events`.
   - Live log ticker: periodically appends realistic structured `LogEvent` JSON frames to the active `RUNNING` node's log shard and publishes them on `sofa.daemon.logs` via `Server.HandlePubSubEvent`.
