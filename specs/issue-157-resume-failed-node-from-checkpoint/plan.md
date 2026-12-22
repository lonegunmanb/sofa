# Issue #157 — Implementation Plan (in progress)

## Critical Findings (verified)

### Nib task identity & checkpoints
- `internal/actor/run/nib_task_bridge.go:339-387` `buildWorkerNibRequest`: owner from
  `nibTaskOwnerForRequest`, `taskID := model.TaskID(owner, generation)`, builds
  `nibworker.AssignedTask{TaskID, Generation, Spec}`, encodes `SofaWorkerTaskPayload` via
  `runner.EncodeSofaWorkerTaskPayload(runner.NewSofaWorkerTaskPayload(assigned, execReq))`.
  `assigned` has zero Checkpoint* fields here; the worker later gets the REAL assigned task
  (with checkpoint fields) from nib's dispatcher `buildStartTaskReq` (nib/server/dispatcher.go ~505).
- Because TaskActor is keyed by taskID = sha256(owner+generation), bumping generation makes a NEW
  TaskActor with no checkpoint. `nib/actor/task/domain/submit.go` rejects different generation on
  same identity. So to resume from checkpoint with a new generation, the checkpoint must be
  carried in the TaskSpec payload (`SofaWorkerTaskPayload`) OR nib must accept seeding checkpoint
  info on SubmitTask.

### Worker executor checkpoint restore
- `internal/worker/runner/sofa_worker_executor.go:1881`: `request.RequiredCheckpointSeq = task.CheckpointSeq`
  (where `task` is the runtime `AssignedTask` from nib).
- `sofa_worker_executor.go:2174-2210` `importAssignedCheckpoint`: loads blob from
  `task.CheckpointBlobKey`, verifies `task.CheckpointDigest`, requires `StatusComplete` and
  `record.Seq == task.CheckpointSeq`.
- `internal/worker/runner/run_state.go:588-598`: if `req.RequiredCheckpointSeq > 0`, requires
  restore to succeed and match exact seq; sets `st.restoredCheckpointSeq`.
- `run_state.go:739-752`: verifies restored checkpoint against bootstrap timeline/control plane.
- `run_state.go:760`: `s.qcRound = s.resumeRound` (resumeRound from arbitration directive
  TriggerRound, normally 0).

### RunActor dispatch
- `run_actor.go:3781`: `resp, taskID, err := bridge.DispatchWorker(ctx, act.generation, act.epoch, act.req)`
  — this is where a worker task gets submitted. `act.req` is `*StartOrResumeReq`
  (`internal/actor/run/node_types.go:461-511`). Need to inspect caller to see how `act.req` is built
  and whether to inject resume-checkpoint/QC-budget fields there.
- `startNode` / `dispatch` builds `StartOrResumeReq`; add fields to `StartOrResumeReq` and thread
  through `nibNodeExecutionRequest` / `NewSofaWorkerTaskPayload` / `NodeExecutionRequest`.
- `StatusQueuedSlot` sites: run_actor.go:3292,3344,4237,4288,4454,4702,8469,8764,9326,9465.
- `WakeFailedNode` at run_actor.go:9271; `ResumeRun` 8345; `resumeNodeRecord` ~8507; `RerunNode` 8843.

## Proposed Design

1. Carry a resumed checkpoint reference + QC budget config inside `SofaWorkerTaskPayload`
   (and `NodeExecutionRequest`), since a new generation's TaskActor has no checkpoint:
   - Add `ResumeCheckpoint *checkpoint_ref` to `StartOrResumeReq` / `SofaWorkerTaskPayload`
     (Seq, Digest, BlobKey; maybe Branch/CommitSHA) and a flag/values
     `ResetQCRounds bool`, `ExtraQCRounds int`.
   - In `SofaWorkerExecutor` execution (around where `task` AssignedTask is used, before
     `request.RequiredCheckpointSeq = task.CheckpointSeq` at line 1881): if `task.CheckpointSeq == 0`
     and payload has `ResumeCheckpoint`, synthesize an effective AssignedTask pointing at that
     checkpoint (or extend `importAssignedCheckpoint` to accept payload fallback) and set
     `request.RequiredCheckpointSeq = seq`.
   - In `buildNodeExecutionRequest` (line 2214): apply QC budget reset/extra: e.g. mutate
     `payload.Worker.QC.MaxQCRounds` = configured + ExtraQCRounds and pass `ResetQCRounds` in
     `NodeExecutionRequest`; in `run_state.go` init (`s.qcRound = s.resumeRound`) reset qcRound to
     0 and possibly reset QCLedger round counter when `req.ResetQCRounds`.
2. `RunActor.ResumeFailedNode(ctx, ResumeFailedNodeReq)`:
   - Req: `RunID?` (actor method receiver is runID), `NodeAddr string`, `ResetQCRounds *bool`,
     `ExtraQCRounds int`, `Message string`.
   - Load state; reject deleting/deleted/not-found.
   - Find node rec by address/canonical; reject if status != `StatusFailed` (ErrCodeConflict).
   - Determine latest valid checkpoint for the failed node: from persisted node fields or by
     calling nib bridge `GetTask(ctx, rec.TaskID, rec.Generation)` and reading
     `CheckpointSeq/CheckpointDigest/CheckpointBlobKey/CheckpointHistory` (validate record blob
     exists/reached via nib). If none -> ErrCodeConflict with code `NO_CHECKPOINT` and message
     advising full `rerun`.
   - Compute `qcRoundBudget`: configured `MaxQCRounds` from node config (start req / plan config)
     + extra; persist on node record (`ResumeQCBudget` / `ResumeCheckpoint`).
   - Append operator board message atomically if `Message != ""` (use existing board message /
     interjection storage, e.g. `EnqueueInterjection` path used by `WakeFailedNode` at 9271; see
     also conversation persistence used by server `handlePostBoardMessage`).
   - Bump nib generation (`bumpNibTaskGenerationIfOwned`), clear `ErrorMessage`, set
     `Status = StatusQueuedSlot`, stamp checkpoint + resume budget fields.
   - Set Run status `RunStatusRunning`, clear ErrorMessage; leave SUCCEEDED siblings untouched.
   - Persist state; `syncOperatorAndEvents`; publish `run_status` + `node_status: QUEUED_SLOT`
     events; schedule/reconcile dispatch (asynchronous mode via `scheduleAsyncRerun`-like helper,
     sync mode `Reconcile`).
   - Response: `Resumed bool`, `RunID`, `NodeAddr`, `Status`, `Generation`, `QCRoundBudget`,
     `CheckpointRef`.
3. REST: route `POST /api/v1/runs/{run_id}/nodes/{node_addr}/resume` in `internal/server/server.go`
   (find route table); handler in `handlers.go` mirroring `handleRerunNode` (line 2160) with
   optional JSON body; map errors -> 409, `NO_CHECKPOINT` code; invalidate run cache; backend
   interface adds `ResumeFailedNode`.
4. MCP: `internal/mcpserver/tools_write.go` add `ToolResumeFailedNode = "sofa_resume_failed_node"`
   + registration + tool handler; `types.go` service interface + query/result; port impl in
   `internal/server/mcp_write_port.go`.
5. CLI: `internal/cli/ops_cmd.go` add `nodes` command group + `resume` subcommand
   `sofa nodes resume <run_id> <node_addr> [--extra-qc-rounds N] [--message "..."]`; register in root
   command file (find root registration).
6. WebUI: `web/src/components/NodeInlinePanel.vue` add "Resume from Checkpoint" button for FAILED
   nodes with valid checkpoint; modal for message + extra rounds; call API; `RunDetailView.vue`
   handles response/WS live update. Locate API client module & tests.

## Open questions to resolve in next session
- Exact board message storage API usable from RunActor for nib tasks (inspect
  `WakeFailedNode` at run_actor.go:9271 and `NodeController.EnqueueInterjection`).
- Where RunActor builds `StartOrResumeReq` before `bridge.DispatchWorker` at run_actor.go:3781.
- How node config/max_qc_rounds is accessible at resume time (node rec / plan/node config).
- Server route table location & cache invalidation helper.
- CLI root command registration file.
- WebUI API client and checkpoint validity field exposed by node detail.

## Resolved Design (Session 2)

- Worker production wiring uses `runner.SofaWorkerExecutor{}` with nil `ControlPlane`, so `resolveControlPlane` builds a fresh `LocalNodeControlPlane` per attempt. Board messages do not reach a resumed attempt automatically.
- Resume context rides the task payload:
  - `run.ResumeFailedNodeReq{NodeAddr, ResetQCRounds *bool, ExtraQCRounds int, Message string, BoardConversation []session.ConversationEntry, BoardNextTimelineSeq uint64, BoardPendingUnreplied int, BoardInterjections []session.HumanInterjection}`.
  - `nodeStateRecord` gets transient resume fields: `ResumeCheckpointSeq/Digest/BlobKey`, `ResumeResetQCRounds`, `ResumeQCRoundBudget`, `ResumeGuidance`, `ResumeConversation`, `ResumeInterjections`, `ResumeNextTimelineSeq`, `ResumePendingUnreplied`; plus `WorkerMaxQCRounds int` cached at dispatch.
  - `StartOrResumeReq` -> `nibNodeExecutionRequest` -> `NodeExecutionRequest` -> `SofaWorkerTaskPayload` carry: checkpoint seq/digest/blobKey, ResetQCRounds, QCRoundBudget, ResumeGuidance (human message), ResumeConversation, ResumeInterjections, ResumeNextTimelineSeq, ResumePendingUnreplied.
- Worker executor:
  - `prepareRun`: if `task.CheckpointSeq == 0 && payload.ResumeCheckpointSeq > 0`, copy payload checkpoint into a local `task` copy before `RequiredCheckpointSeq = task.CheckpointSeq`.
  - If payload ResetQCRounds/QCRoundBudget set: set `request.ResetQCRounds`, and override `request.Worker.QC.MaxQCRounds = QCRoundBudget` when QC != nil.
  - `resolveControlPlane`: after creating base CP and before wrapping, call a seeding helper that type-asserts `*LocalNodeControlPlane` (and optional interface `SeedResumeContext`) to install conversation/interjections/next seq/pending count; fallback `EnqueueInterjection` for guidance message.
  - `run_state.go`: after restore/applyResumeDirective/restoreQCLedgerSnapshot, when `req.ResetQCRounds` set, zero `resumeRound`/`qcRound` and reset QCLedger current round to 0 (find QCLedger setter; `SetCurrentRound` used at run_phases.go:361).
- RunActor.ResumeFailedNode:
  - Under lock validate run exists/not deleting, node exists, node.Status == FAILED (else ErrCodeConflict), ManualPaused conflict.
  - Unlock, `bridge.GetTask(ctx, rec.TaskID, rec.Generation)`; require CheckpointSeq>0, CheckpointBlobKey != "", CheckpointDigest != "" (else `ErrCodeNoCheckpoint`, 409). Optionally validate blob when `opts.BlobStore != nil`.
  - Re-lock, reload & re-validate same TaskID/Generation/Status.
  - Compute budget = max(rec.WorkerMaxQCRounds or 3) + extra; ResetQCRounds default true.
  - Bump nib generation (`bumpNibTaskGenerationIfOwned`), clear terminal/pending fields via prepare identity, set rec.Status = StatusQueuedSlot, epoch++? (Requirement only new fenced TaskActor generation; RerunNode bumps epoch via NodeController. For direct dispatch, keep/increment epoch carefully. Since `OnNodeEvent`/dispatch requires epoch fencing; use rec.CurrentEpoch+1? Need check how RerunNode bump happens through NodeController.ResetForRerun. New Task generation uses `nibNodeGeneration(rec)`. We'll set rec.CurrentEpoch = rec.CurrentEpoch + 1 if nodes dispatch expects epoch to change? Check dispatch path; worker payload epoch used for control plane InitialEpoch. New LocalNodeControlPlane uses payload.Epoch, so bumping epoch is fine and fencing-safe.)
  - Persist resume fields; set run.Status=RunStatusRunning, ErrorMessage=""; save.
  - Unlock; `syncOperatorAndEvents`; publish WS run_status + node_status QUEUED_SLOT; trigger Reconcile (sync) or scheduleAsyncRerun. In sync mode call `Reconcile(ctx, &ReconcileReq{Reason: "resume-failed:"+addr})` which dispatches QUEUED_SLOT node using resume fields; downstream PENDING proceeds on success.
- Server service layer (`*Server`): read board store snapshot, synthesize new interjection/conversation entry, pass into backend request; after backend success append interjection to board store (atomically persisted for UI). Both REST handler and MCP port call one helper.

## Resolved Design (Session 3 — implementation coordinates)

### Confirmed interfaces
- `QCLedger` interface in `nib/session/qc_ledger.go:13` already exposes `SetCurrentRound(round int)`; `runState.qcLedger` uses it.
- `runState` setup order in `prepareRunState`: `recoverRunCheckpoint` (562) → `restoreQCLedgerSnapshot` (632) → `applyResumeDirective` (672) → `initRecoveredQCPrompt` → `loadBootstrapTimeline` → `initLoopState` (759). Insert QC reset right after `restoreQCLedgerSnapshot` (or inside `initLoopState`): when `req.ResetQCRounds`, set `st.resumeRound = 0`, `st.qcRound = 0`, `st.qcLedger.SetCurrentRound(0)`.
- `RunActor` events: `syncOperatorAndEvents(ctx, st)` at `run_actor.go:863` handles OperatorActor upsert + run_status WS event; `publishNodeStateEvent(ctx, runID, rec, status, priorStatus, priorErr, errMsg)` at `run_actor.go:1114` publishes node_status WS event (`publishSyntheticWake` uses it).
- Error codes: `ErrCodeNotFound`, `ErrCodeConflict`, etc. at `internal/actor/run/types.go:55-56`; add `ErrCodeNoCheckpoint = "NO_CHECKPOINT"`. Client decoders map via `DecodeResumeRunError` at `types.go:1060`.
- REST error helper `decodeRunBackendError` at `internal/server/handlers.go:491`; `writeJSONError(w, status, msg)` writes `{"error": msg}` (line 487). `writeJSON` writes `&resp` accepted=false payload with `error_code/error_message`.
- MCP write tools registered in `registerNodeWriteTools` (`internal/mcpserver/tools_write.go:70-100`); `writeAnnotations` helper; service interface in `internal/mcpserver/types.go:47-78`; port implementations in `internal/server/mcp_write_port.go:246` (`MCPRerunNode` pattern, `mcpBackendError`).
- CLI root commands in `internal/cli/command.go:183-205` — no `nodes` group yet; add `newNodesCommand(opts)` with `resume <run_id> <node_addr> [--extra-qc-rounds N] [--message "..."]` in `ops_cmd.go` following `newRerunCommand` (264).
- WebUI API client `rerunNode` at `web/src/api/client.ts:296`, returns `apiJSON`; add `resumeNode(runId, nodeAddr, opts)` returning `ResumeNodeResponse`. `NodeDetailResponse` at `web/src/api/types.ts:622` (has `checkpoints?: CheckpointRecord[]`, `status`, `last_error`). Panel button/form pattern in `web/src/components/NodeInlinePanel.vue:1069-1082` (`.rerun-form` with `data-testid="inline-rerun"`); status switches around lines 687-798.

### Exact next edits (recommended order)
1. `internal/actor/run/types.go`: add `ErrCodeNoCheckpoint`; `ResumeFailedNodeReq/Resp` structs; client interfaces + direct/dapr client methods + error decode.
2. `internal/actor/run/node_types.go`: add resume fields to `StartOrResumeReq`; `nodeStateRecord` resume fields in `run_actor.go:175-315`.
3. `internal/actor/run/run_actor.go`: `ResumeFailedNode` (validate FAILED + checkpoint; bump nib generation; set QUEUED_SLOT + new epoch; persist resume checkpoint/budget/guidance/conversation; run → RUNNING; save/unlock; `syncOperatorAndEvents`; `publishNodeStateEvent`; trigger dispatch/reconcile). Store `WorkerMaxQCRounds` at dispatch (`prepareWorkerDispatchLocked`).
4. `internal/actor/run/nib_task_bridge.go`: map resume fields into `nibNodeExecutionRequest` (603-635) and `buildWorkerNibRequest` (339-387) payload.
5. `internal/worker/runner/sofa_worker_executor.go`: payload fields (343/385); in `prepareRun` ~1881 fallback checkpoint from payload when `task.CheckpointSeq == 0`; override QC budget; seed control plane in `resolveControlPlane` (2126) before `NewAttemptScopedControlPlane`.
6. `internal/worker/runner/types.go`: `NodeExecutionRequest` fields; `LocalNodeControlPlane.SeedResumeContext`.
7. `internal/worker/runner/run_state.go`: reset `qcRound`/`resumeRound`/ledger when `req.ResetQCRounds`.
8. REST server: `Backend.ResumeFailedNode`, `daprBackend`, `CachingBackend` (invalidate run), `Server.ResumeFailedNode` helper (board message append + checkpoint validation + call backend), route in `server.go:421-436`, handler in `handlers.go`.
9. MCP: `MCPResumeFailedNode` port + `sofa_resume_failed_node` tool/types + tests.
10. CLI `newNodesCommand` + tests.
11. WebUI client/types/panel + Vitest.
12. Backend E2E + guard tests; `go test`, `go vet`, `gofmt`, `check-go-quality`; write `/.sofa/artifacts/summary.md`; `sofa_complete_work`.

### Last test result
No tests run yet this session (investigation-only so far; baseline previously green before edits — no production files modified).

## Resolved Design (Session 4 — checkpoint mirroring facts & direct-edit plan)

### Verified facts
- `nib/server/dispatcher.go:512-525` populates `worker.StartTaskReq.CheckpointSeq/Digest/BlobKey` from `task.GetTaskResp`; new nib generation resets TaskActor `CheckpointSeq=0` (`nib/actor/gen/task/task_actor.gen.go:164`).
- `SofaWorkerExecutor.mirrorCheckpoint` (`sofa_worker_executor.go:1546-1585`) saves via nib `Checkpoints().Save` with `Seq: 0` and `BlobKey = c.checkpointBlobKey(seq)` (attempt-scoped: `g{gen}-a{attempt}/runs/{run}/checkpoints/{node}/seq-%06d.json`). `nib/worker/execute.go:673-708` assigns `nextSeq = assign.CheckpointSeq+1`. So on a new generation nib seq restarts at 1 while local runner checkpoint seq continues (e.g. 6); acceptable for completion. Never set nib `CheckpointSeq` to old seq; only set local `task.CheckpointSeq` copy in `prepareRun` for `RequiredCheckpointSeq` + `loadAssignedCheckpoint` validation (`record.Seq == task.CheckpointSeq`).
- `GetTaskResp.CheckpointBlobKey` is the fully-scoped blob key; `RunActor` can validate existence via `a.opts.BlobStore.Get(ctx, key, digest)` (same as `Server.readNibCheckpointBlob` in `nib_node_projection.go:~490`). Server checkpoint history reader: `loadNibCheckpointHistory` (`nib_node_projection.go:521`).
- `nib/worker/execute.go:665-678` `taskCheckpointStore.Save` rejects non-zero mismatched seq.
- `run_state.go:759-785 initLoopState` sets `s.qcRound = s.resumeRound`; `applyResumeDirective` (672) may set `resumeRound`; reset must happen after `applyResumeDirective` (line ~505) and before `initLoopState`: if `req.ResetQCRounds` set `st.resumeRound=0` and `st.qcLedger.SetCurrentRound(0)` (if ledger non-nil). `initRecoveredQCPrompt` runs after; consider resetting before `initRecoveredQCPrompt` too.
- Dispatch chain: `Reconcile` (2405) → reconcile iteration → `plan.dispatches` → `dispatchNodes` (3711/3355) → `startOrResumeNode` (3734) → `startNibTaskNode` (3746) → `bridge.DispatchWorker(ctx, act.generation, act.epoch, act.req)`. Setting rec.Status=QUEUED_SLOT + Reconcile triggers dispatch (same as WakeFailedNode path). Clear transient Resume* fields in `foldDispatchAcceptedLocked` (`run_actor.go:3304`) after dispatch accepted; also clear in RerunNode reset path.
- `newWorkerDispatchAction` (`run_actor.go:6214-6305`) maps rec -> StartOrResumeReq; add resume fields there. `prepareNibWorkerIdentity` clears identity when taskID changes (6310-6338). `bumpNibTaskGenerationIfOwned` (`nib_terminal_ack.go:607`) bumps Generation by 1 and clears TaskID/terminal markers.
- `prepareWorkerDispatchLocked` (`run_actor.go:5989`) receives `mat WorkerConfig`; cache `rec.WorkerMaxQCRounds` from `mat.QC.MaxQCRounds` (check `type WorkerConfig` in run package: likely alias of `workerspec.Config`; fallback `workerspec.DefaultMaxQCRounds` / `run.DefaultMaxQCRounds` = 3).
- `prepareRun` (`sofa_worker_executor.go:1821-1904`): `resolveControlPlane` at ~1871; `buildNodeExecutionRequest` at ~1873; `request.RequiredCheckpointSeq = task.CheckpointSeq` at 1881. Make local `task` copy before resolveControlPlane: if `task.CheckpointSeq == 0 && payload.ResumeCheckpointSeq > 0`, set task.CheckpointSeq/Digest/BlobKey from payload. Then set `request.ResetQCRounds = payload.ResetQCRounds` and override `request.Worker.QC.MaxQCRounds = payload.QCRoundBudget` (copy qc struct to avoid mutating shared). `loadAssignedCheckpoint(ctx, task, rt)` reads `rt.Artifacts().Get(ctx, key, digest)`; normal nib resume across attempts already reads previous attempt keys, so scoped Get should accept fully-scoped key; verify in test.
- `LocalNodeControlPlane` (`internal/worker/runner/types.go:472-552`) fields: interjections, conversation, nextTimelineSeq, pendingUnrepliedCount, interjectionDelivered, checkpointTimelineSeqs, statePath. Add `SeedResumeContext(conversation []session.ConversationEntry, interjections []session.HumanInterjection, nextTimelineSeq uint64, pendingUnreplied int)` under `c.mu`, setting fields directly (avoid EnqueueInterjection timeline duplication), then `commitLocked` if statePath. In `resolveControlPlane` (`sofa_worker_executor.go:2126`), if `base` is `*LocalNodeControlPlane`, seed with payload Resume fields; if payload.ResumeGuidance != "" and not already in interjections, call `EnqueueInterjection(session.HumanInterjection{Message: guidance, Target: session.InterjectionTargetWorker, Source: session.CallerSource{Kind: session.CallerKindOperator...}})` (verify exact types next session; simplest: only pass Message and use `EnqueueInterjection` without seeding when no Board fields). Simplify: skip Board* payload fields; carry only `ResumeCheckpointSeq/Digest/BlobKey`, `ResetQCRounds`, `QCRoundBudget`, `ResumeGuidance`. Server appends board message via board store + passes `Message`; worker `resolveControlPlane` calls `base.EnqueueInterjection` on guidance so first turn sees it. This avoids conversation/seed duplication and reduces surface. (Keep `ResumeConversation` omitted unless needed.)

### Next edits (start editing immediately, no more exploration unless a compile error requires it)
1. `internal/actor/run/types.go`: `ErrCodeNoCheckpoint = "NO_CHECKPOINT"`; `ResumeFailedNodeReq{NodeAddr string; ResetQCRounds *bool; ExtraQCRounds int; Message string}`; `ResumeFailedNodeResp{Accepted bool; RunID, NodeAddr string; Status NodeStatus; Generation uint64; QCRoundBudget int; CheckpointRef string; RunStatus RunStatus; ErrorCode, ErrorMessage string}`; `DecodeResumeFailedNodeError` mapping `NO_CHECKPOINT` to `ErrNoCheckpoint` (new sentinel `ErrNoCheckpoint = errors.New("run: failed node has no resumable checkpoint")`); add to `RunClientStub` + `directRunClient` + `daprRunClient`.
2. `internal/actor/run/node_types.go`: add fields to `StartOrResumeReq`: `ResumeCheckpointSeq uint64`, `ResumeCheckpointDigest string`, `ResumeCheckpointBlobKey string`, `ResetQCRounds bool`, `QCRoundBudget int`, `ResumeGuidance string`.
3. `internal/actor/run/run_actor.go`: add nodeStateRecord fields `WorkerMaxQCRounds int`, `ResumeCheckpointSeq uint64`, `ResumeCheckpointDigest string`, `ResumeCheckpointBlobKey string`, `ResumeResetQCRounds bool`, `ResumeQCRoundBudget int`, `ResumeGuidance string`. Cache max QC in `prepareWorkerDispatchLocked`. Map fields in `newWorkerDispatchAction`. Clear resume fields in `foldDispatchAcceptedLocked`. Implement `ResumeFailedNode` + helper `finishResumeFailedNode`. Use `bumpNibTaskGenerationIfOwned(rec)` after snapshotting generation; set `rec.Status = StatusQueuedSlot`, `rec.ErrorMessage = ""`, `rec.CurrentEpoch++` (or keep epoch? new epoch needed for checkpoint recovery branch fencing; checkpoint manager `fenceRecoveryBranch` uses newEpoch), `st.Status = RunStatusRunning`, `st.ErrorMessage = ""`; `syncOperatorAndEvents(ctx, st)` after save/unlock; publish node event via `publishNodeStateEvent(ctx, st.RunID, rec, rec.Status, StatusFailed, "", "")` or through `OnNodeEvent`; then `Reconcile` or `scheduleAsyncRerun(ctx, "resume-failed:"+addr)` pattern (respect `a.isAsyncMode()`).
4. `internal/actor/run/nib_task_bridge.go`: map new StartOrResumeReq fields into `runner.NodeExecutionRequest` in `nibNodeExecutionRequest` (603-635).
5. `internal/worker/runner/types.go`: add fields to `NodeExecutionRequest`: `ResumeCheckpointSeq uint64`, `ResumeCheckpointDigest`, `ResumeCheckpointBlobKey string`, `ResetQCRounds bool`, `QCRoundBudget int`, `ResumeGuidance string`.
6. `internal/worker/runner/sofa_worker_executor.go`: add payload fields (343-383), copy in `NewSofaWorkerTaskPayload` (385-417), copy in `buildNodeExecutionRequest` (2214); in `prepareRun` (1849-1885) adjust local task + request; in `resolveControlPlane` (2126) enqueue guidance interjection on base before scoped wrapper (only for `*LocalNodeControlPlane` via small interface `{ EnqueueInterjection(session.HumanInterjection) error }`).
7. `internal/worker/runner/run_state.go`: after `applyResumeDirective` in `prepareRunState` (~505), if `req.ResetQCRounds` { st.resumeRound = 0; if st.qcLedger != nil { st.qcLedger.SetCurrentRound(0) } }.
8. REST/MCP/CLI/WebUI as in Session 3 list; keep `Message` propagation and board append via existing helper.
9. Tests (E2E RunActor+nib, guards, REST, MCP, CLI, Vitest), summary, complete.
