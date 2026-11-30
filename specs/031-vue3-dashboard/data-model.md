# Data Model: Vue 3 Dashboard & Embedded WebUI (`031-vue3-dashboard`)

## 1. Go Embedded WebUI Model (`internal/webui`)

- `distFS fs.FS`: Embedded `dist` subdirectory (`//go:embed all:dist` stripped via `fs.Sub(embeddedDist, "dist")`) or injected test `fs.FS`.
- Reserved prefixes excluded from UI serving: `/api`, `/api/*`, `/actors`, `/actors/*`, `/dapr`, `/dapr/*`, `/healthz`, `/healthz/*`.
- Static asset extensions returning `404` when missing (instead of `index.html` fallback): `.js`, `.mjs`, `.css`, `.map`, `.png`, `.jpg`, `.jpeg`, `.gif`, `.svg`, `.ico`, `.woff`, `.woff2`, `.ttf`, `.eot`, `.json`, `.wasm`, `.txt`.

## 2. Frontend TypeScript Contracts (`web/src/api/types.ts`)

Matches Go server JSON payloads 1:1:

- `RunStatus`: `'PENDING' | 'RUNNING' | 'WAITING_HUMAN' | 'PAUSING' | 'PAUSED' | 'SUCCEEDED' | 'FAILED' | 'DELETED'`
- `NodeStatus`: `'PENDING' | 'QUEUED_SLOT' | 'RUNNING' | 'WAITING_HUMAN' | 'SUCCEEDED' | 'FALLBACK_TRIGGERED' | 'FAILED' | 'PAUSED'`
- `RunSummary`: `{ run_id, namespace, status, plan_blob_key?, plan_sha256?, error_message?, created_at, updated_at }`
- `NodeRunSummary`: `{ address, canonical_address, kind, module_path?, status, current_epoch, work_branch?, commit_sha?, artifacts?, merged_into_shared_branch?, dynamic_keys?, error_message?, depends_on?, parent_dynamic_addr? }`
- `RunOutputView`: `{ name, description?, sensitive, unknown?, value? }`
- `RunDetailResponse`: `{ run_id, namespace, status, manual_paused, plan_blob_key?, plan_sha256?, error_message?, nodes?, outputs?, created_at, updated_at }`
- `CheckpointRecord`: `{ seq, epoch, branch, initial_sha, final_sha, status, diary: DiaryInput }`
- `DiaryInput`: `{ completed: string[], hypotheses?: string[], decisions?: string[], test_evidence?: string[], open_questions?: string[], next_steps: string[] }`
- `InterjectionRecord`: `{ id, message, wait_for_confirmation, status, created_at, drained_at?, confirmed_at? }`
- `PublishedArtifact`: `{ id, name, type, rel_path, container_path, blob_key, sha256, size_bytes }`
- `NodeDetailResponse`: `{ run_id, node_addr, summary?, current_epoch, status, manual_paused, worker_process_id?, worker_app_id?, last_error?, checkpoints?, pending_interjections?, interjection_log?, decision_cards?, artifacts?, pending_publication?, approval?, outcome? }`
- `LogEvent`: `{ timestamp, run_id, node_addr, epoch, process_id, event_id?, kind, tool_call_id?, tool_name?, text?, error?, session_role?, round?, session_id?, model?, usage? }` — session metadata is host-only and omitted when zero/legacy, so older JSONL lines and PubSub payloads keep their exact shape.
- `WSEvent`: `{ topic, type?, run_id?, node_addr?, epoch?, timestamp, payload }`
- `DecisionCard`: `{ card_id, run_id, node_addr, epoch, kind: 'request_decision' | 'pause_for_human' | 'human_approval', status: 'PENDING' | 'ANSWERED' | 'INVALIDATED', question?, context?, options?, recommended?, pause_reason?, commit_sha?, artifact_ids?, artifacts?, selected_option?, answer_text?, approved?, returned_upstream?, return_fallback?, invalidated_reason?, created_at, updated_at, answered_at? }`
- `EnvEntry`: `{ name, value, scope, namespace?, updated_at }`
- `SecretMeta`: `{ name, scope, namespace?, updated_at }` (strictly write-only; no `value` property)

## 3. Session-Attributed Execution Log Model (`006-webui-execution-logs`)

### 3.1 Host-only `runtime.Event` metadata (`internal/harness/runtime/types.go`)

`Event` gains four host-side fields, never serialized across the gRPC harness plugin boundary (events are converted host-side in `client.go`):

- `SessionRole string` — `"worker"`, `"qc"`, or `"gatekeeper"`; empty for legacy/unrelated events.
- `Round int` — 1-based attempt round; `0` means absent.
- `SessionID string` — the opened harness session `sess.ID()`; empty for host-only lifecycle events.
- `Model string` — resolved model id for the session; empty when unset.

Zero values preserve every existing behavior: `internal/session` wraps `cfg.OnEvent` only when at least one of role/round/model is set.

### 3.2 `daemon.LogEvent` wire schema (`internal/worker/daemon/daemon.go`)

Additive, `omitempty` fields copied into both the `sofa-events` PubSub payload and the JSONL archive:

- `session_role?: string` (`session_role`)
- `round?: int` (`round`)
- `session_id?: string` (`session_id`)
- `model?: string` (`model`)
- `usage?: { model?, api_call_id?, input_tokens?, output_tokens?, reasoning_tokens?, cache_read_tokens?, cache_write_tokens? }`

### 3.3 Derived frontend `LogLine` (`web/src/lib/logStream.ts`)

`buildLogLines(events: LogEvent[]): LogLine[]` is pure (no Vue/DOM) and deterministic:

- `LogLine.key: string` — unique deterministic Vue render key (`<streamKey>#<seq>`).
- `LogLine.streamKey: string` — coalescing identity `(epoch, session_role, session_id, kind, tool_call_id)`.
- `LogLine.prefix: string` — `[e<epoch> · <role>[#<round>] · <kind>]`, degrading to `[e<epoch> · <kind>]` when `session_role` is absent.
- `LogLine.text: string` — coalesced paragraph text (falls back to `error` when no `text`).
- `LogLine.toolName?: string` — tool tag rendered beside the prefix.
- `LogLine.role?`, `LogLine.round?`, `LogLine.epoch`, `LogLine.kind` — retained for badge styling/tests.

## 4. Session Detail Model (`007-webui-session-details`)

### 4.1 `node.SessionConfigSummary` (`internal/actor/node/types.go`)

Configured, dispatch-time session settings derived from the persisted `DispatchSpec`. JSON fields are snake_case with `omitempty`:

- `model?: string`
- `profile?: string`
- `reasoning_effort?: string`
- `model_provider?: string` — the referenced `model_provider` block `address` (empty when unset/null/unknown/non-object)
- `harness?: string` — the referenced `harness` block `address`
- `sandbox?: string` — the referenced `sandbox` block `address`
- `max_qc_rounds?: int` — QC summaries only; absent for the worker summary

`GetNodeStateResp` gains additive `worker_session?: SessionConfigSummary` and `qc_session?: SessionConfigSummary`. Both are `nil`-able and omitted when absent. The snapshot is a deep copy, consistent with the rest of `GetState`.

Derivation (source: `state.Dispatch`):

| Node condition | `worker_session` | `qc_session` |
|---|---|---|
| `Dispatch == nil` | `nil` | `nil` |
| `Dispatch != nil`, `Worker.QC == nil` | populated from `Dispatch.Worker` (+ worker block refs) | `nil` |
| `Dispatch != nil`, `Worker.QC != nil` | populated from `Dispatch.Worker` | populated via `spec.EffectiveQCSettings` + `QC.MaxQCRounds` |

### 4.2 `spec.EffectiveQCSettings` (`internal/worker/spec`)

Single pure source of truth for QC inheritance, shared by `worker_runner.runQCRound` and the node summary:

- `Model` / `Profile` / `ReasoningEffort`: QC value when non-blank, else the worker value.
- `ModelProvider`: QC-declared reference when `QC.ModelProviderSet`, else the worker reference (an explicitly null QC reference resolves to `""`).
- `Harness` / `Sandbox`: QC reference when a non-empty address is declared, else the worker reference.
- Flags (`ModelProviderScoped`, `HarnessOverridden`, `SandboxOverridden`) let the runner keep its exact catalog-lookup behavior.

### 4.3 `server.SessionRuntimeStatus` (`internal/server` DTO)

Reuses `harnessruntime.TokenUsage` for the wire token shape (no new token struct):

- `active_phase?: SessionPhase` — `work` | `gatekeeper` | `qc`; emitted both top-level on `NodeDetailResponse` and inside each `runtime`, mirroring the last attributed event
- `session_id?: string` — latest non-empty id for that role
- `round?: int` — latest/current round for that role
- `usage?: harnessruntime.TokenUsage` — summed `input_tokens`, `output_tokens`, `reasoning_tokens`, `cache_read_tokens` from `assistant_usage` events with non-nil `usage`

### 4.4 `NodeDetailResponse` wire schema (additive)

- `worker_session?: NodeSessionDetail`
- `qc_session?: NodeSessionDetail` — absent when the node declares no `qc` block (never `{}`)
- `active_phase?: string`

`NodeSessionDetail` = `SessionConfigSummary` fields (configured, snake_case) + `runtime?: SessionRuntimeStatus` + `configured?: bool`. All new fields are optional so existing clients are unaffected.

### 4.5 Frontend TypeScript mirror (`web/src/api/types.ts`)

- `SessionPhase`: `'work' | 'gatekeeper' | 'qc'`
- `SessionRuntimeStatus`: `{ active_phase?: SessionPhase, session_id?, round?, usage?: LogUsage }`
- `NodeSessionDetail`: `{ model?, profile?, reasoning_effort?, model_provider?, harness?, sandbox?, max_qc_rounds?, runtime?: SessionRuntimeStatus, configured?: boolean }`
- `NodeDetailResponse` gains `worker_session?`, `qc_session?`, `active_phase?`.

## 5. Pending Approval, Inline Decision & Text Preview Model (`008-webui-waiting-human-preview-approval`)

### 5.1 Pending artifact rendering source

`NodeDetailResponse.pending_publication?: PendingPublication` is the sole source of "awaiting approval" artifacts:

- `PendingPublication`: `{ commit_sha, base_sha?, artifact_ids?, artifacts?: PublishedArtifact[] }`
- `detail.pending_publication.artifacts` and `decision_cards[].artifacts` share the exact `PublishedArtifact` shape (`id`, `name`, `type`, `rel_path`, `container_path`, `blob_key`, `sha256`, `size_bytes`), so the same badge / routing helpers apply to both.
- The Inspector renders published `detail.artifacts` and pending `detail.pending_publication.artifacts` as two independent collections: the pending section appears whenever the pending array is non-empty, even when `detail.artifacts` is empty or `undefined`.

### 5.2 Inline node decision source

- Source: `listDecisions({ run_id, status: 'PENDING' })` → `DecisionCard[]`, filtered client-side by `card.node_addr === selectedNodeAddr || card.node_addr === detail.node_addr`. The server exposes no node-scoped decisions query, so filtering is a presentation concern only.
- The `detail.node_addr` / `detail.summary.canonical_address` aliases only participate in the filter when the loaded detail belongs to the **current selection** (`detailSelectionKey === \`${runId}::${nodeAddr}\``), so an abandoned node's detail can never widen the filter.
- Rendering: one `DecisionCardItem` per matching card; the existing `detail.decision_cards` block is untouched.
- Response: `respondDecision(card_id, payload)` → `POST /api/v1/decisions/{card_id}/respond`; on success the drawer re-runs `loadInspector()` (a second `GET /api/v1/runs/{run_id}/nodes/{node_addr}`) and emits `mutated` to the parent run view. No route change.

### 5.3 Text preview state machine (`ArtifactTextPreview.vue`)

| State | Trigger | Rendered |
| :--- | :--- | :--- |
| `idle` | component mounted with ids | header only |
| `minting` | `mintPreviewUrl(runId, artifactId)` in flight | "Minting…" |
| `fetching` | ticket resolved, `apiRequest(previewUrl)` in flight | Download / Open links already active |
| `ready` | text available | escaped `<pre>` via `{{ content }}`; truncation notice when the final text exceeds 200 KiB |
| `error` | mint or fetch rejected | error text; Download / Open links remain only when a ticket for the *current* identity was minted |

- Displayed-text cap: `TextEncoder().encode(text).length <= 204_800` (200 KiB) applied **after** the optional JSON pretty-print, cutting on a UTF-8 character boundary (a strict decoder retries one byte shorter until the prefix decodes, so `U+FFFD` can never appear). `204_800` bytes renders untouched; `204_801` bytes renders 204,800 bytes plus the truncation notice.
- Identity fencing: each load captures `(runId, artifactId)` plus a monotonically increasing generation; a response whose generation is stale (identity changed or component unmounted) writes nothing. On identity change the content and both links are cleared before the next load starts.

- Allowlist deciding `ArtifactTextPreview`: `.md`, `.markdown`, `.txt`, `.json`, `.yaml`, `.yml`, `.csv`, `.log` (case-insensitive on `rel_path || name`).
- HTML (`ArtifactSandboxPreview`) allowlist is unchanged: `.html`, `.htm`, `type === 'directory'`.
- `.json` is pretty-printed with `JSON.stringify(JSON.parse(raw), null, 2)` inside `try/catch`; failure falls back to raw text. Markdown is rendered as escaped read-only text inside `<pre class="markdown">`.

### 5.4 Top-bar pending-decision count

- `App.vue` holds `pendingDecisionCount: number` (default `0`).
- Loaded on mount from `listDecisions({ status: 'PENDING' })`, refreshed on any `sofa.run.events` WebSocket frame via `connectWS(undefined, …)`; the handle is closed on unmount.
- Failures are swallowed and leave the count at `0`; the badge renders only when `pendingDecisionCount > 0`.
- `countGeneration` fences ordering: every request takes a new generation and only the newest one may write the count, so a slow success **or** a slow failure cannot overwrite/reset a newer value.
- `saveToken()` / `removeToken()` call `refreshDecisionFeed()`: bump the generation, reset the count to `0`, close the previous socket, reconnect with the current credentials and refetch. This is what lets an initially unauthenticated mount recover the badge after the operator saves a token.

### 5.5 Inspector selection generation (`NodeInspectorDrawer.vue`)

- `selectionGeneration: number` increments at the start of every `loadInspector()`.
- `getNode` / `getNodeLogs` / `listDecisions` responses are applied only when their captured generation is still current; `pendingDecisions` is cleared synchronously on selection change.
- `handleRespondDecision` refuses any `card_id` not present in the currently rendered `pendingDecisions`, and re-issues the inspector load only if the selection did not change during submission — a late approval click for node A cannot publish while node B is selected.
- `detailSelectionKey: string` records the `(run_id, node_addr)` that produced the current `detail` payload. `currentDetail` exposes the payload **only** while that key still matches `currentSelectionKey()`; every detail-derived view (`status`, `current_epoch`, checkpoints, diary, published artifacts, `pending_publication.artifacts`, `work_branch`, `effectiveCommitSHA`, `selectedAddresses`) reads `currentDetail`, so a retained stale payload is unreachable.
- The selection `watch` synchronously resets `detail`, `historicalLogs`, `errorMessage`, `previewArtifact`, `textPreviewArtifact`, `linkArtifact`, `pendingDecisions`, `decisionError`, `actionStatus` and `detailSelectionKey` before starting the new load. A rejected load for node B therefore cannot leave node A's `Pending Approval` badge on screen, and a successful artifact-free load for node B cannot leave node A's prepared download links on screen.

### 5.6 Non-previewable artifact links (`ArtifactLinkActions.vue`)

- Props `{ runId, artifactId, title? }`; state `{ previewUrl, loading, errorMessage }` with a per-identity generation.
- `Get Download Links` → `mintPreviewUrl(runId, artifactId)`; on success renders `<a download data-testid="artifact-download">` and `<a target="_blank" rel="noopener noreferrer" data-testid="artifact-open">`.
- Mint failure renders `data-testid="artifact-link-error"` text and no anchors; no `window.open`/popup is involved, so a blocked popup cannot hide the artifact.
- Used by both the inspector drawer and `DecisionCardItem`, giving identical link semantics on both surfaces.
