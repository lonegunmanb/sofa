# Tasks: slice 113 — node worker config projection & inline Config panel

**Feature**: `specs/113-node-worker-config-projection-and-webui-panel/`
**Blueprint**: `docs/stage7/113-node-worker-config-projection-and-webui-panel.md`

Legend: `[x]` done. TDD order: every RED test task precedes its implementation task.

Scope is limited to the files named by the blueprint plus this spec directory. No git command
(`add`/`commit`/`push`/`checkout`/`reset`/`clean`) was run by the agent; the host captures the
workspace.

## Phase 1 — Spec-first artifacts

- [x] T001 Author `spec.md` (problem statement, US1–US4, in/out-of-scope files, FR-001..FR-010, success criteria, zero-secret red line).
- [x] T002 Author `plan.md` (Constitution Check, exact files, DTO/helper signatures, dispatch vs static-plan data flow, frontend composition, D1–D6 decisions).
- [x] T003 Author `research.md` (R1–R7: dispatch projection source of truth, cty mark survival, static plan resolution, scope-local resource catalogs, redaction strategy, board-projection cost, frontend lazy HCL race handling).
- [x] T004 Author `data-model.md` (all 11 DTOs field-by-field, JSON shape, redaction invariants, `source` semantics, session backfill rules, transitions).
- [x] T005 Author `contracts/node-config-api.md` (C1 response shape, C2 dispatch projection, C3 static plan projection, C4 board projection guarantee, C5 degradation, C6 zero-secret invariants).
- [x] T006 Author `quickstart.md` (focused RED/GREEN commands and full gate evidence).
- [x] T007 Author `tasks.md` (this file).

## Phase 2 — RED: failing backend tests before production edits

- [x] T008 Add `internal/actor/node/config_summary_test.go` with `TestGetState_WorkerConfigSummaryFromDispatch` (full `DispatchSpec`: `Resources`/`Mounts`/`ContainerNesting`, harness `EnvRefs` + sensitive `Options`, provider inline `APIKey`/`BearerToken`/`Headers`, QC `Criteria`/`Gatekeepers`, `Fallbacks`, `Tools`/`Skills`/`Retry`; asserts exact projection, `Source == "dispatch"`, JSON free of secret plaintext, `HasInlineAPIKey == true`, `HeaderKeys` keys only, sensitive option `[REDACTED]`).
- [x] T009 Add `TestGetState_WorkerConfigNilBeforeDispatch` to the same file.
- [x] T010 Add `internal/server/node_config_test.go` with `TestGetNode_ReturnsWorkerConfigFromDispatch`, `TestGetNode_PendingNodeFallsBackToPlanStaticConfig` (real `.sofaplan` in an in-memory `BlobStore`, `sensitive = true` interpolation, `PENDING` node → `source == "plan"`, backfilled sessions, no secret plaintext), `TestGetNode_BoardProjectionSkipsPlanArchiveForPendingNode` (`BlobStore.Get` zero calls), and `TestGetNode_MissingPlanArchiveDegradesGracefully` (`200 OK`).
- [x] T011 Run the focused RED gate and record the failure evidence below.

RED evidence — `go test ./internal/actor/node/ ./internal/server/` (symbols do not exist yet):

```text
internal/actor/node/config_summary_test.go: undefined: WorkerConfigSummary
internal/actor/node/config_summary_test.go: undefined: BuildWorkerConfigSummary
internal/actor/node/actor_test.go: undefined: WorkerConfigSummary
internal/server/node_config_test.go: undefined: NodeDetailResponse.WorkerConfig
```

## Phase 3 — GREEN: backend implementation

- [x] T012 `internal/actor/node/config_summary.go`: all 11 DTOs exactly as blueprint §4.1, `BuildWorkerConfigSummary(source, cfg, sandboxes, harnesses, providers, opts...)`, `workerConfigSummaryFromDispatch`, `sanitizeCtyToAny`, deterministic sorting.
- [x] T013 `sanitizeCtyToAny` redaction: marks-sensitive values → `[REDACTED]`, unknown values → `(known after apply)`, key-name regex (`secret|token|password|api_key|bearer|credential|private_key`) → `[REDACTED]`; never truncate.
- [x] T014 `internal/actor/node/types.go`: add `GetNodeStateResp.WorkerConfig *WorkerConfigSummary` and `DispatchSpec.SystemPromptSensitive` / `PromptSensitive`.
- [x] T015 `internal/actor/node/actor.go`: `GetState` projects `state.Dispatch` via `workerConfigSummaryFromDispatch`; `buildDispatchSpec` captures prompt sensitivity marks (marks do not survive actor state JSON round-trip).
- [x] T016 `internal/applyeval/eval.go`: export `DecodeWorkerConfigFromPlanVal(val cty.Value, scope string) (workerspec.Config, error)` delegating to `decodeWorkerConfigFromPlanVal`.
- [x] T017 `internal/server/node_config.go`: `resolveStaticWorkerConfig(ctx, runState, summary, canon)` using `loadPlanArchive` + `locatePlanNode`, `dynamicWorkerItem`, `applyeval.EvalSerializedWorkerSlice`, `DecodeWorkerConfigFromPlanVal`, scope-local sandbox/harness/model_provider decoding, `redact.Redactor` pass, synthesized `worker_session` / `qc_session` (`Configured: true`, `Runtime: nil`); best-effort (`nil, nil, nil` on any failure).
- [x] T018 `internal/server/handlers.go`: `NodeDetailResponse.WorkerConfig`; `handleGetNode` passes `ns.WorkerConfig` for `sum.Kind == "worker"`, and only when `!boardOnly && WorkerConfig == nil && (worker || ParentDynamicAddr != "")` calls `resolveStaticWorkerConfig` plus session backfill; always `redactWorkerConfigSummary` when a redactor exists.
- [x] T019 Re-run the focused backend gate → GREEN.

## Phase 4 — RED: failing frontend tests before the Vue edits

- [x] T020 Add `web/src/components/NodeConfigTab.spec.ts` (full render incl. token usage; plan badge; no `getNodeHCL` on mount; one call after manual expand; race reset on `nodeAddr` change; 422 notice; merge empty state).
- [x] T021 Extend `web/src/components/NodeInlinePanel.spec.ts` with the config-tab surfacing cases (chips render, chip click switches to Config, all four panels `v-show`, default `Logs`, no extra `listDecisions`/`getNodeHCL`).
- [x] T022 Run the focused RED gate and record the failure evidence below.

RED evidence — `npm --prefix web test -- --run src/components/NodeConfigTab.spec.ts src/components/NodeInlinePanel.spec.ts`:

```text
FAIL src/components/NodeConfigTab.spec.ts [ src/components/NodeConfigTab.spec.ts ]
Error: Failed to resolve import "./NodeConfigTab.vue" from "src/components/NodeConfigTab.spec.ts". Does the file exist?

FAIL src/components/NodeInlinePanel.spec.ts > ... > switches to the Config tab when a chip is clicked
Error: Cannot call trigger on an empty DOMWrapper.

FAIL src/components/NodeInlinePanel.spec.ts > ... > keeps four v-show panels, defaults to Logs and makes no extra requests
AssertionError: expected false to be true

Test Files  2 failed (2)
     Tests  3 failed | 45 passed (48)
```

## Phase 5 — GREEN: frontend implementation

- [x] T023 `web/src/api/types.ts`: mirror all 11 Go DTOs 1:1 (`WorkerConfigSummary`, `ResolvedSandboxSummary`, `SandboxMountSummary`, `SandboxResourcesSummary`, `ResolvedHarnessSummary`, `ResolvedProviderSummary`, `RetrySummary`, `ArtifactDeclSummary`, `ImportArtifactSummary`, `GatekeeperSummary`, `WorkerQCSummary`, `FallbackSummary`) and add `worker_config?: WorkerConfigSummary` to `NodeDetailResponse`.
- [x] T024 `web/src/components/NodeConfigTab.vue`: source badges (`config-source-plan` / `config-source-dispatch`), worker-session card with token usage, sandbox/harness/provider `<details>`, execution/tools, prompts disclosure with masked/deferred badges, QC card with criteria + gatekeepers, fallbacks, empty state for non-worker kinds.
- [x] T025 Lazy `Effective HCL` disclosure (`inline-raw-hcl-disclosure`): call `getNodeHCL` only on manual open, monotonic `hclGen`, reset + close on `(runId, nodeAddr)` change, `Copy HCL`, friendly gray 422 notice.
- [x] T026 `web/src/components/NodeInlinePanel.vue`: `Tab` union gains `config`, 4th `inline-tab-config` button, `inline-config-chips` row (`flex: 0 0 auto`, `max-width: 136px`, ellipsis, click → Config tab), 4th `inline-panel-config` section keeping `v-show` + `custom-scroll` and the single-scroll flex chain, default tab stays `logs`.
- [x] T027 Re-run the focused frontend gate → GREEN.

## Phase 6 — Refactor & gates

- [x] T028 `gofmt -l .` (empty).
- [x] T029 `go vet ./...` (clean).
- [x] T030 `go test ./... -count=1` (full Tier 1).
- [x] T031 `npm --prefix web run typecheck` (clean).
- [x] T032 `npm --prefix web test -- --run` (28 files / 504 tests passed).
- [x] T033 `go run ./scripts/build-webui.go` regenerated `internal/webui/dist/*` (no hand edits).
- [x] T034 Confirm the working tree contains only intended files (spec dir, backend projection files, `web/src` changes, regenerated `internal/webui/dist`); no git commands run by the agent.

## Verification evidence

```text
$ go test ./internal/actor/node/ -run 'TestGetState_WorkerConfig' -count=1
ok  	github.com/lonegunmanb/sofa/internal/actor/node

$ go test ./internal/server/ -run 'TestGetNode_(ReturnsWorkerConfigFromDispatch|PendingNodeFallsBackToPlanStaticConfig|BoardProjectionSkipsPlanArchiveForPendingNode|MissingPlanArchiveDegradesGracefully)' -count=1
ok  	github.com/lonegunmanb/sofa/internal/server

$ gofmt -l .
(no output)

$ go vet ./...
(no output; exit 0)

$ go test ./... -count=1
... all packages ok

$ npm --prefix web run typecheck
(no output; exit 0)

$ npm --prefix web test -- --run
Test Files  28 passed (28)
     Tests  504 passed (504)

$ go run ./scripts/build-webui.go
✓ built in 2.88s
Synced /workspace/web/dist -> /workspace/internal/webui/dist
```

## Red-line compliance

- No edit under `internal/actor/run/`, `internal/sysinfo/`, `web/src/lib/dagLayout.ts`.
- `NodeInspectorDrawer.vue` untouched; four inline panel sections still use `v-show`; default tab still `logs`.
- No `listDecisions` call added for worker nodes; the board projection path (`?projection=board`) never calls `loadPlanArchive` (proved by `TestGetNode_BoardProjectionSkipsPlanArchiveForPendingNode`).
- `internal/webui/dist/*` only produced by `go run ./scripts/build-webui.go`.
