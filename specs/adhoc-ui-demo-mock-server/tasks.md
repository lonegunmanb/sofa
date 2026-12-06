# Tasks: Local UI Demo Mock Server

**Input**: `specs/adhoc-ui-demo-mock-server/spec.md`, `specs/adhoc-ui-demo-mock-server/plan.md`  
**Mandatory TDD**: Every implementation task is preceded by failing Tier 1 tests verified in the Red phase.

## Phase 1: Core In-Memory Storage & Backend Contracts

- [x] T001 Write failing unit tests in `internal/uidemo/demo_test.go` covering `MemBlobStore` (Put/Get/Stat/Delete/DeletePrefix + SHA-256 verification) and `DemoServer` startup/shutdown + `/healthz` + SPA root `/`
- [x] T002 Implement `internal/uidemo/memblob.go` (`blob.Store` in-memory implementation)
- [x] T003 Implement `internal/uidemo/backend.go` (`server.Backend` in-memory implementation with thread-safe state and interactive mutations)

## Phase 2: Preset Fixtures, Real `.sofaplan` Archive & Fleet Data

- [x] T004 Write failing unit tests in `internal/uidemo/demo_test.go` verifying all 4 preset runs (`GET /api/v1/runs`, `GET /api/v1/runs/{id}`): full-spectrum complex topology, 30+ node scale/compound-folding DAG, rich interactive/logs/decisions run, and diverged run (`reused_from` / `overridden`)
- [x] T005 Write failing unit tests in `internal/uidemo/demo_test.go` verifying real `.sofaplan` unpacking (`GET /api/v1/runs/{id}/vars` and `GET /api/v1/runs/{id}/nodes/{node}/hcl`), multi-epoch logs (`GET .../logs`, `?epoch=`, `?tail_lines=`), artifact preview ticket + CSP content, decision widget ticket + CSP content, and `/api/v1/workers`
- [x] T006 Implement `internal/uidemo/plan_archive.go` (builds valid `.sofaplan` zip with `manifest.json`, `plan.json`, and HCL source files)
- [x] T007 Implement `internal/uidemo/workers.go` (realistic CPU/GPU/MIG/drain/pending-claim `server.WorkerLister`)
- [x] T008 Implement `internal/uidemo/fixtures.go` (4 preset runs, rich multi-epoch logs, board conversations, pending/answered decisions with HTML widgets and artifacts, envs/secrets/vars)

## Phase 3: Interactive Mutations, Live WebSocket Streaming & CLI Entrypoint

- [x] T009 Write failing unit tests in `internal/uidemo/demo_test.go` verifying interactive mutations (`POST .../messages` with simulated agent reply, `POST /api/v1/decisions/{id}/respond`, `POST .../pause` & `/resume`, `POST .../rerun`) and WebSocket delivery (`sofa.run.events` + `sofa.daemon.logs` live ticker)
- [x] T010 Implement `internal/uidemo/server.go` (`DemoServer` wrapping `server.Server` + configurable live WS log streamer)
- [x] T011 Write failing tests in `cmd/sofa-ui-demo/main_test.go` verifying CLI flag parsing (`--addr`, `--ui-dir`, `--live-logs`, `--log-interval`) and clean context-cancelled shutdown
- [x] T012 Implement `cmd/sofa-ui-demo/main.go`

## Phase 4: Verification & Demo Launch

- [x] T013 Run `gofmt`, `go vet ./...`, and `go test ./... -count=1` to confirm full green build
- [x] T014 Commit and push the completed slice cleanly (`git status` clean except user's unrelated untracked files)
- [x] T015 Launch `cmd/sofa-ui-demo` locally so the user can immediately inspect the DAG UI in their browser
