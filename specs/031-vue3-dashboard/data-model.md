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
