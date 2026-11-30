# Tasks: Vue 3 Security Dashboard & Single-Binary `go:embed` Human Decision Workbench (`031-vue3-dashboard`)

## Phase 1: Setup & Embedded Router Foundation (Go TDD Red -> Green)
- [X] T001 Create `internal/webui/dist/.keep` and write failing Tier 1 tests in `internal/webui/handler_test.go` covering:
  - Unbuilt `distFS` (no `index.html`) returning `200 text/html` status page with `go run ./scripts/build-webui.go` instructions
  - Built SPA `distFS` serving `/runs/123` History route fallback as `200 text/html`
  - Built SPA `distFS` serving `/assets/app.js` with JavaScript MIME type and `/assets/app.css` with `text/css`
  - Missing static asset `/assets/missing.js` returning `404`
  - Reserved prefixes (`/api/v1/unknown`, `/actors/foo`, `/dapr/config`, `/healthz`) returning `404`
  - `NewHandler()` embedded handler smoke check
- [X] T002 Run `go test ./internal/webui/...` to confirm Red failure before implementation
- [X] T003 Implement `internal/webui/handler.go` (`NewHandler`, `NewHandlerFromFS`, `//go:embed all:dist`) and wire default `webui.NewHandler()` in `internal/cli/server_cmd.go` when `opts.UIHandler == nil`
- [X] T004 Run `go test ./internal/webui/... ./internal/cli/...` to verify Green pass

## Phase 2: Frontend Workspace Setup & Failing Vitest Specs (Vue TDD Red First)
- [X] T005 Initialize `web/` project configuration (`package.json`, `tsconfig.json`, `vite.config.ts`, `index.html`) and install dependencies via `npm.cmd --prefix web install`
- [X] T006 [P] Write failing Vitest spec `web/src/__tests__/sandbox-preview.spec.ts` asserting `ArtifactSandboxPreview.vue` mints preview ticket, sets `src` to ticketed `/content?ticket=...` URL, and renders `<iframe sandbox="allow-scripts" referrerpolicy="no-referrer">` strictly without `allow-same-origin`, `allow-top-navigation`, or `allow-popups`
- [X] T007 [P] Write failing Vitest spec `web/src/__tests__/run-dag-ws.spec.ts` verifying `Sec-WebSocket-Protocol: sofa.v1, sofa.bearer.<base64url>` negotiation from `sessionStorage`, live `sofa.run.events` status/epoch badge updates on `RunDetailView` / `DagGraph`, and live `sofa-events` log appending in `NodeInspectorDrawer`
- [X] T008 [P] Write failing Vitest spec `web/src/__tests__/decisions-and-secrets.spec.ts` verifying `human_approval` Approve & Return Upstream Fallback payloads bind exact `(commit_sha, artifact_ids)`, `SettingsView.vue` renders secret input as `type="password"` and secret list without plaintext values, and token storage uses `window.sessionStorage` exclusively (never `localStorage`)
- [X] T009 Run `npm.cmd --prefix web test -- --run` to confirm Red failure before Vue implementation

## Phase 3: Frontend Implementation & Build Sync Script (Green)
- [X] T010 Implement `web/src/api/types.ts` and `web/src/api/client.ts` (`sessionStorage` token, Bearer `fetch`, WS `sofa.v1` + `sofa.bearer.<base64url>`, `mintPreviewUrl`, REST helpers)
- [X] T011 Implement `web/src/router.ts`, `web/src/style.css`, `web/src/main.ts`, and `web/src/App.vue` (top nav bar, token session dialog, WS status pill)
- [X] T012 Implement `web/src/components/ArtifactSandboxPreview.vue` (strict `<iframe sandbox="allow-scripts" referrerpolicy="no-referrer">`), `DagGraph.vue`, `NodeInspectorDrawer.vue`, and `DecisionCardItem.vue`
- [X] T013 Implement `web/src/views/RunsView.vue`, `RunDetailView.vue`, `DecisionsView.vue`, and `SettingsView.vue`
- [X] T014 Run `npm.cmd --prefix web test -- --run` to verify all Vitest specs turn Green
- [X] T015 Implement `scripts/build-webui.go` (invoking `npm.cmd --prefix web run build` on Windows, atomically syncing `web/dist/` into `internal/webui/dist/` while keeping `.keep`)

## Phase 4: Full Verification Gates
- [X] T016 Run `go run ./scripts/build-webui.go` to build and embed the Vue 3 SPA into `internal/webui/dist/`
- [X] T017 Verify `npm.cmd --prefix web test -- --run`, `gofmt -l .`, `go vet ./...`, `go test ./... -count=1`, and `git status`

## Phase 5: Session-Attributed, Line-Buffered Execution Logs (`006-webui-execution-logs`)

### Spec-first (before any production edit)
- [X] T018 Add User Story 4 (P1) with acceptance scenarios to `spec.md`, matching FR-007..FR-010 and SC-004..SC-005
- [X] T019 Document `runtime.Event` / `LogEvent` additions and the derived `LogLine` model in `data-model.md`
- [X] T020 Author `contracts/execution-logs.md` (metadata, prefix, coalescing, snapshot, housekeeping, sticky-scroll invariants)

### Failing tests first (Red)
- [X] T021 [P] Go `internal/session` test: fake opener asserts work/QC events are forwarded with role, round, model, and non-empty session ID
- [X] T022 [P] Go `internal/worker/runner` test: scripted harness asserts worker round 1, QC round 1 + model inheritance, and gatekeeper lifecycle events tagged `gatekeeper`
- [X] T023 [P] Go `internal/worker/daemon` test: fake PubSub + blob store asserts identical `LogEvent` metadata in both published payloads and archived JSONL; legacy untagged events still round-trip
- [X] T024 [P] Vitest `web/src/__tests__/execution-logs.spec.ts`: exhaustive `buildLogLines` helper tests plus drawer component tests (badges, live dedupe, sticky-scroll pause/resume)
- [X] T025 Run the failing tests and capture the exact Red failure output

### Backend implementation (Green)
- [X] T026 Add host-only `SessionRole`, `Round`, `SessionID`, `Model` to `runtime.Event` (zero values preserve behavior)
- [X] T027 Add `SessionRole`/`Round`/`Model` to session configs and stamp role/round/model + `sess.ID()` on forwarded events
- [X] T028 Pass `worker`/attempt round and `qc`/QC round/resolved model from `worker_runner.go`; emit gatekeeper lifecycle events tagged `gatekeeper`
- [X] T029 Extend `daemon.LogEvent` and `nodeLogPipeline.Emit` to carry the metadata into PubSub + JSONL

### Frontend implementation (Green)
- [X] T030 Extend `web/src/api/types.ts` `LogEvent` and propagate new fields in `RunDetailView.vue`
- [X] T031 Implement pure `web/src/lib/logStream.ts` (`buildLogLines` + types)
- [X] T032 Render `buildLogLines` output with prefix badge + tool tag and add sticky auto-scroll in `NodeInspectorDrawer.vue`

### Full verification gates
- [X] T033 `npm --prefix web ci`, `npm --prefix web run typecheck`, `npm --prefix web test -- --run`
- [X] T034 `go run ./scripts/build-webui.go`, `gofmt -l .`, `go vet ./...`, `go test ./... -count=1`
- [X] T035 Write `specs/031-vue3-dashboard/summaries/006-webui-execution-logs.md` with Red/Green evidence, gate tails, and deviations

## Phase 6: Execution Log QC Round 1 Remediation (QC-001 … QC-007)

### Failing tests first (Red)
- [X] T036 [P] Add `web/src/__tests__/execution-logs.spec.ts` regressions: snapshot suffix must not reopen a closed delta line (intervening event + trailing newline), repeated-snapshot suppression resets when a new delta buffer starts, empty `assistant_message` / `assistant_reasoning` snapshots still close the family buffer
- [X] T037 [P] Add `RunDetailView sofa-events metadata mapping` suite asserting `session_role` / `round` / `session_id` / `model` / `usage` / `tool_call_id` / `tool_name` propagate from WS payloads via the pure `web/src/lib/liveLog.ts` helper
- [X] T038 [P] Extend `internal/worker/runner/runner_log_metadata_test.go`: rework round 2 attribution for worker and QC, explicit `qc.model` override, gatekeeper failure and gatekeeper execution-error lifecycle events
- [X] T039 [P] Extend `internal/worker/daemon/daemon_log_metadata_test.go`: full `TokenUsage` event, byte-identical published/archived payload parity, snake_case usage wire shape, legacy wire shape omitting attribution keys
- [X] T040 Run the new tests and capture genuine behavioural Red output (pre-fix `logStream.ts` at `3b240f3`; neutered `worker_runner.go`; metadata-dropping and payload-diverging `daemon.go` variants) before restoring Green

### Implementation (Green)
- [X] T041 Fix `web/src/lib/logStream.ts`: track open lines (`open.get(streamKey) === buffered.line`), scope repeated-snapshot suppression to the current family buffer, close family buffer + open line on empty snapshots; extract `web/src/lib/liveLog.ts` and rewire `RunDetailView.vue`

### Traceability and reporting
- [X] T042 Add the execution-log plan section to `plan.md` covering data flow, affected files, contract decisions, tests, and traceability (QC-004)
- [X] T043 Correct `summaries/006-webui-execution-logs.md` and `/.sofa/artifacts/summary.md`: replace the invalid runner Red claim (QC-005) and remove behavior overclaims (QC-007)
- [X] T044 Re-run the full ordered gate list and rebuild embedded assets

## Phase 7: Execution Log QC Round 2 Remediation (QC-008)

### Failing test first (Red)
- [X] T045 [P] Add `web/src/__tests__/execution-logs.spec.ts` regressions: multi-line extending snapshot suffix splits into separate records, leading suffix segment still extends the open line, suffix after a newline-terminated delta, suffix after a closed line, multi-line diverged snapshot, multi-line reasoning suffix, and a global guard that no rendered `LogLine.text` ever contains `\n`
- [X] T046 Run the new tests and capture the Red output (`expected [ 'para\nsecond\nthird' ] to deeply equal [ 'para', 'second', 'third' ]`, 7 failures)

### Implementation (Green)
- [X] T047 Route snapshot suffixes and diverged snapshots through a newline-aware `emitSnapshotText` in `web/src/lib/logStream.ts`; document the line-buffering invariants in `contracts/execution-logs.md` §5

## Phase 8: Worker/QC Session Details in Node Inspector (`007-webui-session-details`, GitHub issue #7)

### Spec-first (before any production edit)
- [X] T048 Add User Story 5 (P1) with acceptance scenarios to `spec.md`, matching FR-011..FR-013 and SC-006..SC-007
- [X] T049 Document `SessionConfigSummary`, `spec.EffectiveQCSettings`, `SessionRuntimeStatus`, and the `NodeDetailResponse` wire schema in `data-model.md`
- [X] T050 Author `contracts/node-session-details.md` (wire shape, field sources, inheritance, phase vocabulary, usage aggregation, omission/failure semantics)
- [X] T051 Add the session-details plan section to `plan.md` for traceability

### Failing tests first (Red)
- [X] T052 [P] Go `internal/worker/spec` test: `EffectiveQCSettings` table (blank QC model/profile/effort inherit; explicit QC provider/harness/sandbox win; null provider clears; `QC == nil` returns worker values)
- [X] T053 [P] Go `internal/actor/node` test: `GetState` configured worker summary from a populated `Dispatch`; QC omitted when `QC == nil`; QC inheritance + `max_qc_rounds`; block-ref extraction for null/unknown/non-object values; never-dispatched → both nil
- [X] T054 [P] Go `internal/worker/runner` parity test: runner-resolved QC model/profile/effort/provider/harness/sandbox equal `spec.EffectiveQCSettings`
- [X] T055 [P] Go `internal/server` test: reader-injected runtime summarizer (multi-role → active phase, latest session id/round, per-role usage summation, malformed lines skipped, empty reader → nil)
- [X] T056 [P] Go `internal/server` handler test with fake blob store: `GET /api/v1/runs/{run_id}/nodes/{node_addr}` emits `worker_session`/`qc_session`/`active_phase`, omits `qc_session` when QC is absent, and succeeds when the log blob is missing
- [X] T057 [P] Vitest `web/src/__tests__/node-session-details.spec.ts`: populated `worker_session`/`qc_session` render both cards (configured fields, phase/round, session id, usage); no QC card when `qc_session` absent; mock `getNode` + `getNodeLogs`
- [X] T058 Run the new tests and capture the exact Red failure output in `summaries/007-webui-session-details.md`

### Backend implementation (Green)
- [X] T059 Add `SessionConfigSummary` + additive `WorkerSession`/`QCSession` to `GetNodeStateResp` and populate them in `NodeActor.GetState`
- [X] T060 Extract `spec.EffectiveQCSettings` and have `runQCRound` consume it (behavior-preserving mechanical refactor)
- [X] T061 Add `summarizeSessionRuntime(io.Reader)` and extend `NodeDetailResponse`/`handleGetNode` with `worker_session`/`qc_session`/`active_phase` (best-effort blob read)

### Frontend implementation (Green)
- [X] T062 Extend `web/src/api/types.ts` with `SessionRuntimeStatus` / `NodeSessionDetail` / `NodeDetailResponse` optional fields
- [X] T063 Add Worker Session and QC Session summary cards (with `data-testid` hooks) to `NodeInspectorDrawer.vue`

### Full verification gates
- [X] T064 `npm --prefix web run typecheck`, `npm --prefix web test -- --run`, `go run ./scripts/build-webui.go`
- [X] T065 `gofmt -l .`, `go vet ./...`, `go vet -tags integration ./...`, `go test ./... -count=1`, plus `go test ./internal/worker/runner/... ./internal/session/...`
- [X] T066 Write `specs/031-vue3-dashboard/summaries/007-webui-session-details.md` with Red/Green evidence, gate tails, and scope/non-claims

## Phase 9: Session Details QC Remediation (QC-001 … QC-003)

### QC Round 1 — QC-001: runtime edge coverage (tests first, then fix)
- [X] T067 [P] Go `internal/server` test: failing/mid-stream-failing `io.Reader` yields `(nil, err)` with no partial digest; `readSessionRuntime` degrades to `nil` (Red-verified by removing the `scanner.Err()` branch)
- [X] T068 [P] Go `internal/server` handler test: unreadable current-epoch log still returns `200` with configured `worker_session`/`qc_session` and no `runtime`/`active_phase`
- [X] T069 [P] Go `internal/server` test: later blank/whitespace `session_id` and `round: 0` must not erase the latest non-empty id or non-zero round
- [X] T070 Fix `summarizeSessionRuntime` to trim `session_id` before treating it as non-empty (the preservation test caught real whitespace-overwrite behaviour)

### QC Round 2 — QC-002: out-of-scope lockfile churn
- [X] T071 Restore `web/package-lock.json` to slice base `e49cb3b` (revert npm's 39 metadata-only `libc` deletions); no lockfile change ships with this slice

### QC Round 2 — QC-003: nested `runtime.active_phase` wire coverage (Red first)
- [X] T072 [P] Go `internal/server` handler test: assert `WorkerSession.Runtime.ActivePhase` and `QCSession.Runtime.ActivePhase` plus raw-JSON `worker_session.runtime.active_phase` / `qc_session.runtime.active_phase` (expected last attributed phase); Red-verified by mutating `applySessionRuntime`
- [X] T073 Re-run every gate (`gofmt`, both `go vet`s, `go test ./...`, runner/session tests, WebUI typecheck + Vitest, `build-webui.go` idempotence) and record the tails in `summaries/007-webui-session-details.md` §9

## Phase 10: Pending WAITING_HUMAN Artifacts, Inline Node Approval & Safe Text Preview (`008-webui-waiting-human-preview-approval`, GitHub issue #8)

### Spec-first (before any production edit)
- [X] T074 Add User Story 6 (P1) with six acceptance scenarios to `spec.md`, matching FR-014..FR-017 and SC-008..SC-010, restating the unchanged HTML sandbox red-line
- [X] T075 Document `pending_publication.artifacts`, node-scoped pending decisions, the `ArtifactTextPreview` state machine, and the top-bar count in `data-model.md` §5
- [X] T076 Author `contracts/pending-artifacts-and-inline-approval.md` (badge semantics, §4 payload parity, preview allowlist, `v-html` prohibition, iframe red-line, top-bar badge)

### Failing tests first (Red)
- [X] T077 [P] Write `web/src/__tests__/node-pending-artifacts.spec.ts`: pending-only and published+pending badge rendering, inline approval payload + reload, escaped `summary.md` preview with truncation and download links, HTML sandbox red-line, and `App` pending-decisions badge
- [X] T078 [P] Write `web/src/__tests__/waiting-human-contract.spec.ts` against the **real** API client with `globalThis.fetch` intercepted at the HTTP boundary covering selection fencing (QC-001/QC-011), artifact-identity fencing (QC-002), UTF-8 byte cap (QC-003), badge re-auth & ordering (QC-004/QC-005), non-previewable links (QC-006), and cross-node state reset

### Implementation (Green)
- [X] T079 Add `web/src/lib/artifactKind.ts`, `web/src/components/ArtifactTextPreview.vue`, `web/src/components/ArtifactLinkActions.vue`, export `apiRequest` from `web/src/api/client.ts`
- [X] T080 Add **Pending Approval Artifacts**, **Pending Decisions** (with selection-fenced `currentDetail`), and inline respond/reload to `web/src/components/NodeInspectorDrawer.vue`, route text/non-previewable artifacts in `DecisionCardItem.vue`, and add pending-decision count badge + WS refresh to `web/src/App.vue`
- [X] T081 Run `npm --prefix web run typecheck`, `npm --prefix web test -- --run`, `go run ./scripts/build-webui.go`, `go vet ./...`, `go vet -tags integration ./...`, `go test ./... -count=1`, and write `specs/031-vue3-dashboard/summaries/008-webui-waiting-human-preview-approval.md`
