# Feature Specification: Local UI Demo Mock Server

**Feature Directory**: `specs/adhoc-ui-demo-mock-server`  
**Created**: 2026-12-06  
**Status**: Active  
**Input**: Reusable standalone Go mock server (`cmd/sofa-ui-demo` + `internal/uidemo`) mounted on the real `internal/server.Server` with rich, interactive DAG, logs, board, decision, artifact, variables/diverge, and workers fixtures for local Web UI inspection and iteration.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Inspect Full-Spectrum DAG Topologies Without Infrastructure (Priority: P1)

As a sofa developer or operator evaluating the Web UI, I want to launch a single local command that serves the real Web UI backed by rich pre-seeded runs covering every DAG node kind, status, grouping behavior, edge topology, and diverged/reused badge, without starting Dapr, Git remotes, or containers.

**Why this priority**: The primary motivation is to inspect all visual and structural details of the DAG canvas and run detail workspace immediately and repeatably.

**Independent Test**: Start the demo server against an ephemeral port and fetch `/api/v1/runs` and `/api/v1/runs/{run_id}` for each preset run; verify all preset runs exist, carry valid DAG dependencies, cover all node kinds and statuses, and serve the SPA on `/`.

**Acceptance Scenarios**:

1. **Given** the demo server is started with default settings, **When** an operator opens `/runs`, **Then** they see multiple clearly labeled preset runs covering: (a) a full-spectrum complex topology run (all node kinds, statuses, module-prefixed addresses, `dynamic_worker` expansion, `serialized_worker` slices, `after` chain with armed timer/human traps, fallback/rework history, and long labels/errors), (b) a high-density scale run (30+ nodes including a `dynamic_worker` with >6 homogeneous completed slices to trigger compound folding plus an anomaly slice), (c) an interactive detail & streaming run (rich logs, board conversation, pending decisions with HTML widget and artifacts, variables/outputs, and real `.sofaplan` archive), and (d) a diverged run showcasing `reused_from` and `overridden` node badges.
2. **Given** an operator opens any preset run in the DAG canvas, **When** they inspect nodes and edges, **Then** every dependency edge resolves to a valid node in the run, module prefixes and dynamic parent links render accurately, and clicking any node opens its detail panel without 404 or 500 errors.

---

### User Story 2 - Interactive DAG & Operator Workflows With Live Updates (Priority: P1)

As a sofa developer testing UI ergonomics, I want mutations performed in the Web UI (posting board messages, submitting decision answers, pausing/resuming a run, rerunning a node, inspecting live logs, viewing sandboxed artifact/widget previews, and opening the node HCL diverge editor) to succeed against the mock backend and emit real-time WebSocket updates.

**Why this priority**: Static screenshots hide interaction flaws; testing real state transitions, WebSocket log streaming, board replies, decision resolution, and modal editors is essential to validate the UI end to end.

**Independent Test**: Through HTTP and WebSocket clients connected to the demo server, post a board message, submit a decision answer, pause/resume a run, rerun a node, mint and fetch an artifact preview ticket and a decision widget ticket, fetch `/vars` and `/hcl`, and verify each returns 200 OK with updated state and corresponding WebSocket events.

**Acceptance Scenarios**:

1. **Given** a node with an active board conversation, **When** the operator posts a board message, **Then** the message is appended to the conversation timeline, a simulated agent reply is appended so the round-trip UX can be observed, and a run/node event is broadcast over WebSocket.
2. **Given** a pending decision card (including `request_decision` with `Other` custom option, multi-question card, `trap_human`, and HTML widget preview), **When** the operator views the widget or artifact preview and submits an answer, **Then** the sandboxed preview loads via real ticket verification, the card transitions to `ANSWERED`, the node status advances accordingly, and WebSocket subscribers receive the update.
3. **Given** a run with a `RUNNING` node and live log streaming enabled, **When** the operator watches the node's log table, **Then** persisted multi-epoch logs (including long lines, stack traces, and redacted secrets) load seamlessly and new log lines stream incrementally over WebSocket.
4. **Given** a run with a compiled `.sofaplan` archive stored in the demo blob store, **When** the operator opens the Variables/Outputs drawer or the Node Diverge HCL editor, **Then** declared variables (including sensitive masks), run outputs, and the node's HCL source load cleanly without error.

---

### User Story 3 - Fleet & Cross-Run Decision Surfaces Populated (Priority: P2)

As a sofa developer reviewing the full dashboard, I want the `/decisions` and `/workers` views to be populated with realistic data (pending/answered decisions across priorities and categories, plus heterogeneous workers with CPU/memory/GPU/MIG/drain/pending-claim details) so navigating across top-level tabs never hits empty or error states.

**Why this priority**: Top-level navigation badges (pending decision count) and sibling views are part of the overall UI experience and should remain functional during UI review.

**Independent Test**: Fetch `/api/v1/decisions` and `/api/v1/workers` from the demo server; verify non-empty, schema-valid responses including pending decisions, GPU devices, active leases, active drain reservation, and pending claims.

**Acceptance Scenarios**:

1. **Given** the demo server is running, **When** the operator navigates to `/decisions`, **Then** pending and answered decision cards across multiple categories and blast-radius priorities appear, and deep-linking to a single card loads cleanly.
2. **Given** the demo server is running, **When** the operator navigates to `/workers`, **Then** multiple workers (CPU-only, multi-GPU NVIDIA/MIG, draining worker with active leases, and queued pending claims with rejection funnels) render accurately.

---

### Edge Cases

- Clicking `Rerun` on a terminal node increments its epoch, appends a new log shard for the new epoch, and emits a WebSocket event so cross-epoch log streaming can be verified.
- Clicking `Pause` / `Resume` toggles `ManualPaused` and run status cleanly without crashing.
- Starting the demo server with `--live-logs=false` disables the background log ticker for deterministic testing or quiet inspection.
- Starting the demo server with `--ui-dir <path>` serves a local built SPA directory (e.g., `web/dist`), while omitting it uses the embedded `internal/webui.NewHandler()` so it works out of the box with zero extra flags.
- The demo server MUST listen on loopback (`127.0.0.1:8080`) by default and run in `DevMode: true`, and MUST NOT be compiled into or alter the production `cmd/sofa` CLI binary.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: The system MUST provide a standalone dev binary at `cmd/sofa-ui-demo` backed by an internal package `internal/uidemo` that mounts onto the real `internal/server.Server` (`DevMode: true`) with zero modifications to production Web UI components or `cmd/sofa`.
- **FR-002**: `internal/uidemo` MUST implement `server.Backend`, `blob.Store`, and `server.WorkerLister` in memory, guaranteeing compile-time alignment with all server contracts.
- **FR-003**: The demo server MUST seed at least four distinct preset runs covering: (1) full-spectrum complex topology (all node kinds, all statuses, module prefixes, `dynamic_worker`, `serialized_worker`, `after` steps with armed timer & human traps, fallback history, long labels/errors), (2) high-density scale DAG (30+ nodes with >6 homogeneous completed dynamic children triggering compound folding), (3) rich interactive detail run (multi-epoch logs with thousands of lines, board conversation, pending decisions with artifacts and sandboxed HTML widget, variables/outputs, real `.sofaplan` archive), and (4) diverged run (`reused_from` and `overridden` badges).
- **FR-004**: The demo server MUST support interactive mutations: `PostBoardMessage` (appending human message + simulated agent reply), `SubmitDecision` (resolving card and advancing node/run status), `PauseRun` / `ResumeRun`, `RerunNode` (incrementing epoch and writing a new log shard), and config/var read/write endpoints (`envs`, `secrets`, `vars`), broadcasting corresponding WebSocket events via `Server.HandlePubSubEvent`.
- **FR-005**: The demo server MUST support optional periodic WebSocket log streaming for active `RUNNING` nodes (configurable via `--live-logs` and `--log-interval`), cleanly stopped on server shutdown.
- **FR-006**: The demo server MUST seed realistic worker fleet data (multiple processes, CPU/memory/GPU/MIG devices, leases, drain reservation, pending claims) for `/api/v1/workers`.
- **FR-007**: The demo binary MUST accept `--addr` (default `127.0.0.1:8080`), `--ui-dir` (optional filesystem SPA directory, defaulting to embedded `internal/webui.NewHandler()`), `--live-logs` (default `true`), and `--log-interval` (default `1500ms`), and shut down gracefully on `SIGINT`/`SIGTERM`.

### Key Entities

- **DemoBackend**: Thread-safe in-memory implementation of `server.Backend` holding preset runs, nodes, decisions, board conversations, envs, secrets, and vars, with an optional event publisher callback wired to `Server.HandlePubSubEvent`.
- **MemBlobStore**: Thread-safe in-memory implementation of `blob.Store` with SHA-256 verification, storing `.sofaplan` archives, multi-epoch NDJSON log shards, published artifacts (Markdown, JSON, HTML), and decision widget HTML blobs.
- **DemoWorkers**: In-memory `server.WorkerLister` returning a realistic multi-node fleet snapshot.
- **DemoServer**: Lifecycle wrapper combining `DemoBackend`, `MemBlobStore`, `DemoWorkers`, `internal/server.Server`, and an optional live log streamer goroutine.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: Starting the demo server takes under 1 second and requires zero external services (no Dapr, no Docker/Podman, no Git remote).
- **SC-002**: 100% of Web UI read surfaces (`/runs`, `/runs/{id}`, `/runs/{id}/nodes/{node}`, logs, messages, vars, hcl, artifact preview, widget preview, `/decisions`, `/workers`, `/settings`) return HTTP 200 against the preset fixtures without errors.
- **SC-003**: Automated Tier 1 unit tests verify all preset runs, interactive mutations, WebSocket event emission, artifact/widget ticketed previews, `.sofaplan` HCL/vars extraction, and graceful shutdown under `go test ./... -count=1`.
