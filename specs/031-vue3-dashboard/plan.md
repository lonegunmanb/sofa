# Implementation Plan: Vue 3 Security Dashboard & Single-Binary `go:embed` Human Decision Workbench (`031-vue3-dashboard`)

**Branch**: `031-vue3-dashboard` | **Date**: 2026-11-27 | **Spec**: [spec.md](./spec.md)

## Summary

Implement Stage 3 Slice `031` across three coordinated parts:
1. **`internal/webui/` & `internal/cli/server_cmd.go` & `scripts/build-webui.go`**: Go `//go:embed all:dist` SPA static handler with unbuilt fallback placeholder, MIME-accurate static asset serving, missing-asset `404` protection, reserved API/Dapr prefix exclusion, default `UIHandler` wiring in `sofa server [--dev]`, and cross-platform `scripts/build-webui.go` using `npm.cmd` on Windows.
2. **`web/` (Vue 3 + TypeScript + Vite + Vitest)**: Lean, dependency-light workbench (`vue` + lightweight reactive History router, `typescript`, `vite`, `@vitejs/plugin-vue`, `vitest`, `@vue/test-utils`, `jsdom`) implementing `sessionStorage`-only auth, `Sec-WebSocket-Protocol` `sofa.v1` + `sofa.bearer.<base64url>` live streaming, Runs & DAG topology, Node Inspector drawer (checkpoints, diary, live + historical JSONL logs, interjections, rerun, artifact preview), Decisions Center (version-bound `human_approval` approve & upstream fallback), and 3-tier `Env` / write-only `Secret` settings.
3. **Security Red-Line (`ArtifactSandboxPreview.vue`)**: Ticket-minted preview URL rendered strictly inside `<iframe sandbox="allow-scripts" referrerpolicy="no-referrer" :src="previewUrl">` with zero `allow-same-origin`, `allow-top-navigation`, `allow-popups`, or `allow-forms`.

## Technical Context

- **Backend**: Go 1.27 (`embed`, `io/fs`, `mime`, `net/http`, `path`), `internal/cli/server_cmd.go`
- **Frontend**: Vue 3 (`<script setup lang="ts">`), TypeScript, Vite 6, Vitest + `@vue/test-utils` + `jsdom`
- **Windows Tooling Constraint**: Invoke `npm.cmd` / `npx.cmd` when `runtime.GOOS == "windows"` in `scripts/build-webui.go` and verification commands.

## Project Structure

```text
sofa/
├── internal/
│   ├── cli/
│   │   └── server_cmd.go                      # Default UIHandler = webui.NewHandler() when opts.UIHandler == nil
│   └── webui/
│       ├── dist/
│       │   └── .keep                          # Tracked placeholder guaranteeing //go:embed all:dist compiles
│       ├── handler.go                         # NewHandler(), NewHandlerFromFS(), SPA History + fallback + reserved prefix guard
│       └── handler_test.go                    # Tier 1 Go tests for unbuilt & built SPA modes
├── scripts/
│   └── build-webui.go                         # Runs npm(.cmd) --prefix web run build & syncs web/dist -> internal/webui/dist
└── web/
    ├── index.html
    ├── package.json
    ├── tsconfig.json
    ├── vite.config.ts
    └── src/
        ├── main.ts
        ├── style.css
        ├── App.vue                             # Top bar, History navigation, Token sessionStorage dialog, WS indicator
        ├── router.ts                           # Lightweight History API reactive router (/, /runs, /runs/:id, /decisions, /settings)
        ├── api/
        │   ├── types.ts                        # Exact REST & WS TypeScript types matching internal/server & actors
        │   └── client.ts                       # sessionStorage token, fetch Bearer client, WS subprotocol client, mintPreviewUrl
        ├── components/
        │   ├── DagGraph.vue                    # Topological layering + module/dynamic_worker grouping + edge connectors
        │   ├── NodeInspectorDrawer.vue         # Epoch/Git/Checkpoints/Diary/Logs/Artifacts/Rerun/Interjection drawer
        │   ├── ArtifactSandboxPreview.vue      # Strict <iframe sandbox="allow-scripts" referrerpolicy="no-referrer"> preview
        │   └── DecisionCardItem.vue            # request_decision / pause_for_human / version-bound human_approval card
        ├── views/
        │   ├── RunsView.vue                    # Runs table, status filter, Run actions + selected RunDetailView
        │   ├── RunDetailView.vue               # Run controls (Pause planned/immediate, Resume, Delete), DAG, Outputs (Reveal Sensitive)
        │   ├── DecisionsView.vue               # Pending & historical decision queue with WS auto-refresh
        │   └── SettingsView.vue                # Global/Namespace scope Env + write-only Secret CRUD
        └── __tests__/
            ├── sandbox-preview.spec.ts         # Security red-line iframe sandbox assertions
            ├── run-dag-ws.spec.ts              # WS subprotocol auth, live node status/epoch & log append tests
            └── decisions-and-secrets.spec.ts   # human_approval (commit_sha, artifact_ids), write-only secrets, sessionStorage tests
```

## Execution Log Slice Plan (`006-webui-execution-logs`, GitHub issue #6)

Additive sub-plan for Phase 5 of `tasks.md` (T018–T035). It extends the dashboard plan above; no part of Parts 1–3 is replaced.

### Objective and single purpose

Make every Execution Log line attributable to its emitting session (`worker` / `qc` / `gatekeeper`) and render the stream line-buffered, coalesced, and sticky-scrolling. Issues #7 and #8 are explicitly out of scope.

### Contract decisions (authoritative in `contracts/execution-logs.md`)

| Decision | Rule | Contract section |
| --- | --- | --- |
| Host-only attribution | `runtime.Event` gains `SessionRole`, `Round`, `SessionID`, `Model`; the struct never crosses the gRPC plugin boundary (converted host-side in `internal/harness/runtime/client.go`), so no proto change is required | §1 |
| Roles | `session_role ∈ {worker, qc, gatekeeper}`; `round` is an optional positive 1-based integer | §2 |
| Prefix | `[e<epoch> · <role>[#<round>] · <kind>]`; legacy untagged events degrade to `[e<epoch> · <kind>]` | §3 |
| Coalescing key | `(epoch, session_role, session_id, kind, tool_call_id)`; deltas append in place and only start a new line on `\n` or key/kind change | §4 |
| Snapshot reconciliation | A trailing `assistant_message` / `assistant_reasoning` snapshot reconciles only with an **open** same-session/family line: exact duplicates are dropped, an extending snapshot emits only its suffix, a closed line is never mutated | §5 |
| Buffer lifecycle | Repeated-snapshot suppression is scoped to the current family buffer; an empty snapshot still closes the family buffer and its open line | §5–§6 |
| Housekeeping | Empty / no-text rows (`assistant_usage` with no tokens, empty snapshots) never render | §6 |
| Sticky scroll | Follow by default; pause past 24px from the bottom; resume within 24px | §7 |
| Frontend propagation | `sofa-events` payload fields are mapped into live `LogEvent`s by the pure helper `web/src/lib/liveLog.ts` | §8 |

### Data flow

```text
harness plugin (gRPC RunTurn events, no metadata)
  └─ internal/harness/runtime/client.go  → host-side Event (unchanged boundary)
       ├─ internal/session/runner.go     → stampSessionEvent: SessionRole/Round/Model + SessionID = sess.ID()
       ├─ internal/worker/runner/worker_runner.go
       │      worker attempts  → role=worker,  round=attempt (1-based)
       │      QC attempts      → role=qc,      round=qcRound, model=resolved QC model
       │      gatekeeper       → role=gatekeeper, round=attempt via gatekeeper_start/failure/result
       └─ internal/worker/daemon/daemon.go → LogEvent (json:"session_role,omitempty" …)
              ├─ PubSub "sofa-events" topic          ┐ byte-identical payloads
              └─ JSONL node log archive (blob key)   ┘
                   └─ web/src/views/RunDetailView.vue → liveLog.logEventFromWSEvent
                        └─ NodeInspectorDrawer.vue → logStream.buildLogLines → rendered lines
```

### Affected files

Backend:
- `internal/harness/runtime/types.go` — host-only `Event` attribution fields and `EventGatekeeper*` kinds.
- `internal/session/runner.go` — `SessionRole` / `Round` / `Model` on work & QC configs; `stampSessionEvent` wrapper around `cfg.OnEvent`.
- `internal/worker/runner/worker_runner.go` — worker/QC round attribution, resolved QC model inheritance, gatekeeper lifecycle events. Gatekeeper exit-code gating is unchanged.
- `internal/worker/daemon/daemon.go` — `LogEvent` metadata + `nodeLogPipeline.Emit` copying into both sinks. Event ordering, blob keys, size caps, and checkpoint uploads unchanged.

Frontend:
- `web/src/api/types.ts` — `session_role?`, `round?`, `session_id?`, `model?`, `usage?`.
- `web/src/lib/logStream.ts` — pure `buildLogLines` (no Vue/DOM dependency).
- `web/src/lib/liveLog.ts` — pure `logEventFromWSEvent` WS→`LogEvent` mapper used by `RunDetailView.vue`.
- `web/src/views/RunDetailView.vue` — delegates `sofa-events` mapping to the helper.
- `web/src/components/NodeInspectorDrawer.vue` — historical + live de-duplication, prefix badge / tool tag rendering, sticky auto-scroll (`nextTick` after updates, listener added on mount, removed on unmount).

### Test plan (TDD: failing test first, then implementation)

| Layer | File | Covers |
| --- | --- | --- |
| Session (Go) | `internal/session/session_log_metadata_test.go` | Work and QC events forwarded with role, round, model, non-empty session ID |
| Worker runner (Go) | `internal/worker/runner/runner_log_metadata_test.go` | Worker round 1, QC round 1 + inherited model, explicit `qc.model` override, rework round 2 for both roles, gatekeeper success/failure/error lifecycle at increasing rounds |
| Daemon (Go) | `internal/worker/daemon/daemon_log_metadata_test.go` | Metadata present in PubSub **and** JSONL, byte-identical payload parity, snake_case `usage` wire shape, legacy events omit attribution keys |
| Frontend helper | `web/src/__tests__/execution-logs.spec.ts` | Prefix fallback, per-key coalescing, newline splitting, kind-change flush, snapshot duplicate/suffix/closed-line/empty-snapshot reconciliation, per-buffer dedupe scoping, housekeeping skip |
| Frontend components | `web/src/__tests__/execution-logs.spec.ts` | `RunDetailView` `sofa-events` metadata mapping, historical + live badges, live de-duplication, sticky-scroll pause/resume |

Tier 1 only: no containers, network, or external processes.

### Verification gates

```
npm --prefix web ci
npm --prefix web run typecheck
npm --prefix web test -- --run
go run ./scripts/build-webui.go
gofmt -l .
go vet ./...
go test ./... -count=1
```

### Traceability

- Spec: `spec.md` User Story 4 (P1), FR-007…FR-010, SC-004…SC-005.
- Data model: `data-model.md` §3.1–§3.3.
- Contract: `contracts/execution-logs.md` §1–§8.
- Tasks: `tasks.md` Phase 5 (T018–T035).
- Summary: `summaries/006-webui-execution-logs.md`.

## Session Details Slice Plan (`007-webui-session-details`, GitHub issue #7)

Additive sub-plan for Phase 8 of `tasks.md` (T048–T066). It extends the dashboard plan above; no part
of Parts 1–3 or the `006` execution-log slice is replaced. Issue #8 is out of scope.

### Objective and single purpose

Show the node's configured Worker and QC session settings (model, profile, reasoning effort, model
provider, harness, sandbox, and QC `max_qc_rounds`) plus best-effort runtime status (active phase,
latest session id/round, token usage) in the Node Inspector. Log viewer, sticky scroll, checkpoints,
diary, and interjection behavior are untouched.

### Contract decisions (authoritative in `contracts/node-session-details.md`)

| Decision | Rule | Contract section |
| --- | --- | --- |
| Configured source | Persisted `DispatchSpec` (`Dispatch.Worker` + `Dispatch.Worker.QC`), never re-parsed HCL | §2 |
| Omission | `Dispatch == nil` → both nil; `QC == nil` → `qc_session` absent (never `{}`) | §2 |
| Inheritance | One pure `internal/worker/spec.EffectiveQCSettings`, shared by the runner and the summary | §3 |
| Block refs | Object `{address, kind}` → `address`; null/unknown/non-object → `""` | §2 |
| Runtime source | Current-epoch JSONL `daemon.LogEvent`; role → phase `work`/`qc`/`gatekeeper`; last attributed event wins `active_phase` | §4 |
| Usage | Sum `input_tokens`/`output_tokens`/`reasoning_tokens`/`cache_read_tokens` over `assistant_usage` events (`usage != nil`) | §4 |
| Best effort | Missing/empty/unparseable log → runtime nil, request still `200 OK` | §4 |
| Frontend | Two cards with stable `data-testid`s; QC card only when present | §5 |

### Data flow

```text
DispatchSpec (persisted NodeActor state)
  ├─ Dispatch.Worker           → node.SessionConfigSummary (worker)
  └─ Dispatch.Worker.QC        → spec.EffectiveQCSettings + MaxQCRounds → node.SessionConfigSummary (qc)
       └─ NodeActor.GetState → GetNodeStateResp.worker_session / qc_session
            └─ server.handleGetNode
                 ├─ configured fields ← GetNodeStateResp summaries
                 └─ best-effort runtime ← BlobStore.Get(NodeLogBlobKey(...))
                        └─ summarizeSessionRuntime(io.Reader) → harnessruntime.TokenUsage
                             └─ NodeDetailResponse.worker_session/qc_session/active_phase
                                  └─ NodeInspectorDrawer.vue summary cards
```

### Affected files

Backend:
- `internal/worker/spec/session_settings.go` — pure `EffectiveQCSettings` (+ address extraction helper).
- `internal/worker/runner/worker_runner.go` — `runQCRound` consumes the helper (behavior-preserving).
- `internal/actor/node/types.go` — `SessionConfigSummary`, additive `GetNodeStateResp` fields.
- `internal/actor/node/actor.go` — build summaries in `GetState` from `state.Dispatch`.
- `internal/server/handlers.go` — `NodeSessionDetail`/`SessionRuntimeStatus` DTOs, `summarizeSessionRuntime`, `handleGetNode` wiring.

Frontend:
- `web/src/api/types.ts` — `SessionRuntimeStatus`, `NodeSessionDetail`, optional `NodeDetailResponse` fields.
- `web/src/components/NodeInspectorDrawer.vue` — Worker/QC summary cards.

### Test plan (TDD: failing test first, then implementation)

| Layer | File | Covers |
| --- | --- | --- |
| Worker spec (Go) | `internal/worker/spec/session_settings_test.go` | Inheritance table, explicit overrides, null provider clear, `QC == nil` |
| Runner parity (Go) | `internal/worker/runner/qc_settings_parity_test.go` | Runner-resolved QC values equal `EffectiveQCSettings` |
| Node actor (Go) | `internal/actor/node/session_summary_test.go` | Configured summaries, QC omission, inheritance, block-ref edge cases, never-dispatched |
| Server digest (Go) | `internal/server/session_runtime_test.go` | Active phase, latest id/round, usage summation, malformed lines, empty reader |
| Server handler (Go) | `internal/server/server_test.go` | Wire `worker_session`/`qc_session`/`active_phase`, QC-absent, missing blob |
| Frontend (Vitest) | `web/src/__tests__/node-session-details.spec.ts` | Both cards, configured fields, phase/round/session id/usage, no QC card |

Tier 1 only: no containers, network, or external processes.

### Verification gates

```
npm --prefix web run typecheck
npm --prefix web test -- --run
go run ./scripts/build-webui.go
gofmt -l .
go vet ./...
go vet -tags integration ./...
go test ./... -count=1
go test ./internal/worker/runner/... ./internal/session/... -count=1
```

### Traceability

- Spec: `spec.md` User Story 5 (P1), FR-011…FR-013, SC-006…SC-007.
- Data model: `data-model.md` §4.1–§4.5.
- Contract: `contracts/node-session-details.md` §1–§5.
- Tasks: `tasks.md` Phase 8 (T048–T066).
- Summary: `summaries/007-webui-session-details.md`.
