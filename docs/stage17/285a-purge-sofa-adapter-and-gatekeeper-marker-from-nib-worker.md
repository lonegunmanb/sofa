# 分片 285a：`nib/worker` 去 `SofaTaskAdapter` / `PutMarker` / `qc_verdict_summary` 并迁出 `nib/checkpoint/gatekeeper.go`

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§1、§2）及前置分片 [281a-purge-git-and-qc-from-nib-checkpoint.md](./281a-purge-git-and-qc-from-nib-checkpoint.md)、[281b-purge-sofa-from-registry-brand-client-and-blobs.md](./281b-purge-sofa-from-registry-brand-client-and-blobs.md)。
> **所属阶段**：Stage 17 Track A（`nib` 去 `sofa` 领域化清理）
> **前置依赖**：`281a`、`281b`。
> **工作量预算**：`C=3, B=2, L=3 (nib/checkpoint/gatekeeper.go(60) + nib/worker/{types.go(341), execute.go(853), events.go(659), node_log_archive.go(456), checkpoint_key.go(80)} = 2,449 LOC), S=2, G=0 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **整体迁出 `nib/checkpoint/gatekeeper.go`（全部 6 个导出符号）至 `internal/checkpoint/gatekeeper.go`**：
     - **Delete** `nib/checkpoint/gatekeeper.go`（60 LOC：`GatekeeperMarkerSuffix`、`GatekeeperVerification`、`GatekeeperMarkerKey`、`EncodeGatekeeperVerification`、`DecodeGatekeeperVerification`、**`GatekeeperVerificationMatches`**），迁至 `internal/checkpoint/gatekeeper.go`（直接调用本地 `internal/checkpoint.IsValidCommitSHA`）；
     - 更新全部 3 处 `internal/` 生产调用点与相关单测改调 `internal/checkpoint`：
       - `internal/worker/runner/sofa_worker_executor.go`（移除不再使用的 `nibcheckpoint` import，`L1742`/`L1753` 改调 `internal/checkpoint`）；
       - `internal/actor/run/force_succeed.go`（`L395` 等 `Gatekeeper*` 改调 `internal/checkpoint`，保留 `nibcheckpoint` 仅用于 `L451` `CloneObjectMeta`）；
       - `internal/server/nib_node_projection.go`（`L539` 等 `Gatekeeper*` 改调 `internal/checkpoint`，保留 `nibcheckpoint` 仅用于 `L494-514` `Candidate`/`OrderedCandidates`）。
  2. **以通用扩展钩子彻底消除 `nib/worker` 中的 `SofaTaskAdapter`、`TaskBlobStore`、`node_log_archive`、`checkpoint_key`、`PutMarker` 门禁校验与 `events.go` 内置 `qc_verdict_summary` 逻辑**：
     - 在 `nib/worker/types.go` 移除 `SofaTaskAdapter bool` 与旧 `TaskBlobStore`，新增领域中立接口与 6 项可选 `Options` 钩子：
       ```go
       // TaskEventArchiver 嵌入 executor.EventSink，直接接入 newTaskRuntimeEventSink，
       // 在 r.events.Finalize(ctx) 冲刷流尾部后由 r.archive.Finalize(ctx) 完成归档上传。
       type TaskEventArchiver interface {
           executor.EventSink
           Finalize(ctx context.Context) error
       }

       // Options 通用扩展钩子：
       TaskBlobStoreForTask      func(ctx context.Context, task executor.AssignedTask) (blob.Store, error)
       TaskEventArchiverFactory  func(store blob.Store, clock func() time.Time, task executor.AssignedTask) TaskEventArchiver
       CheckpointKeyFunc         func(task executor.AssignedTask, seq uint64) string
       CheckpointMarkerValidator func(key string, data []byte) error
       EventPayloadScrubber      func(originalType string, raw json.RawMessage, scrubStrict func(string) string) (scrubbed json.RawMessage, handled bool)
       OutcomeEventType          string // 空默认 "nib.worker.outcome"；sofa 显式注入 "sofa.worker.outcome"
       ```
     - **`nib/worker/execute.go` 精确围栏与 DoS 安全校验**：
       - 调用 `w.opts.TaskBlobStoreForTask(resolveCtx, act.assign)` 时**必须继续保持 `contextWithTaskAssignmentScope(ctx, act.assign.Generation, act.assign.Attempt, act.assign.LeaseID)` 注入**（保护 `internal/cli` 预签名解析器的 `TaskAssignmentScopeFromContext` 围栏；`nib/worker/task_scope.go` 仅清理 `L5-7` 过时 `TaskBlobStore` 注释）；
       - `TaskEventArchiverFactory` 使用 `act.assign.ProcessID`，当 `store == nil` 或上层路由键缺失时返回 `nil`；保留 `r.events.Finalize(ctx)` → `r.archive.Finalize(ctx)` 执行顺序（`execute.go:601-614`）；
       - **无条件 DoS 前置校验（`PutMarker` `L785-816`）**：在调用 `w.opts.CheckpointMarkerValidator` **之前**，强制校验 `s != nil`、`strings.TrimSpace(key) != ""`、`blob.ValidateKey(key) == nil`、`len(data) > 0 && len(data) <= 64<<10`（`maxCheckpointMarkerBytes`），不通过即返回 `fmt.Errorf("%w: invalid checkpoint marker", ErrCheckpointRejected)`；通过后再调用 `CheckpointMarkerValidator(key, data)`（非空时）并包装错误为 `fmt.Errorf("%w: invalid checkpoint marker: %w", ErrCheckpointRejected, err)`；移除 `"invalid gatekeeper marker"` / `"gatekeeper marker missing persisted key"` 硬编码；
       - **默认检查点键保持安全兼容**：**Delete** `nib/worker/checkpoint_key.go`（80 LOC 全为 `sofa` `runs/<run>/checkpoints/<node>/...` 辅助函数，整体迁入 `internal/worker/runner/sofa_worker_hooks.go`）；默认检查点键沿用既有 `execute.go:841` 的安全格式 `fmt.Sprintf("%s/g%d-a%d/checkpoints/%d.json", assign.TaskID, assign.Generation, assign.Attempt, seq)`（避免空 Namespace 产生双斜杠 `//` 触发 `blob.ValidateKey` 拒绝；当 `CheckpointKeyFunc == nil` 或返回空白时自动回落此格式）。
     - **清理 `nib/worker/events.go`（659 LOC）中 ~80 行 `qc_verdict_summary` 逻辑与 `L345-355` `"sofa.worker.outcome"`**：
       - 从 `nib/worker/events.go` 移除 `L229`/`L252-254`/`L265-343` 的 `harnessQCVerdictSummaryType`、`qcVerdictSummaryKind`、`isQCVerdictSummaryEvent`、`isQCVerdictSummaryPayload`、`scrubQCVerdictSummaryPayload`、`scrubQCVerdictSummaryResult`（整体迁至 `internal/worker/runner/sofa_worker_hooks.go` 经 `EventPayloadScrubber` 注入）；
       - 在 `scrubbingEventSink` 上保存 `outcomeEventType`（空默认 `"nib.worker.outcome"`）与 `customScrubber`，将 `L345-355`（`L346`）的 `isSuccessfulOutcomePayload` 升级为 `*scrubbingEventSink` 方法；新增 `newScrubbingEventSinkWithOptions(sink, sec, outcomeEventType, customScrubber)` 并保留 `newScrubbingEventSink(sink, sec)` 为薄包装（确保 `nib/worker/secrets_integration_test.go:658` 零破坏）。
     - **迁出 `nib/worker/node_log_archive.go`（456 LOC）**：整文件迁至 `internal/worker/runner/node_log_archive.go`（导出 `Finalize(ctx context.Context) error` 实现 `nibworker.TaskEventArchiver`）并 **Delete** `nib/worker/node_log_archive.go`；因 `nib/worker` 移除对 `nib/harness/runtime` 与 `nib/worker/daemon` 的导入，通过 `go test ./tests/arch -run TestNibDependencyGraphSnapshot -update` 同步刷新 `tests/arch/testdata/nib_dependency_snapshot.json`。
  3. **在 `internal/worker/runner/sofa_worker_hooks.go` 与 `internal/cli/worker_cmd.go` 完成 `sofa` 零回归接线**：
     - 新建 `internal/worker/runner/sofa_worker_hooks.go` 定义精确签名：
       ```go
       type SofaTaskBlobStoreFunc func(ctx context.Context, runID, nodeAddr string, epoch uint64) (blob.Store, error)

       func ApplySofaWorkerOptions(opts *nibworker.Options, taskBlobStore SofaTaskBlobStoreFunc)
       ```
       内部包含本地 `sofaAssignmentRouting(task executor.AssignedTask) (runID, nodeAddr string, epoch uint64)`（严格镜像既有 `assignmentRouting`：**优先解码 `task.Spec.Payload` JSON 中的 `run_id`/`node_addr`/`epoch`**，仅在缺失时回退 `Owner.ID`/`Owner.SubID`；绝不错误依赖不存在的 `OwnerRef.Epoch`），并注入：
       - `TaskBlobStoreForTask`（调用 `sofaAssignmentRouting` 后委派 `taskBlobStore`）
       - `TaskEventArchiverFactory`（构造本地 `nodeLogArchiveSink`）
       - `CheckpointKeyFunc`（调用迁入的 `checkpointBlobKey(runID, nodeAddr, epoch, seq)`）
       - `CheckpointMarkerValidator`（强校验 `strings.HasSuffix(strings.TrimSpace(key), checkpoint.GatekeeperMarkerSuffix)` 且 `_, ok := checkpoint.DecodeGatekeeperVerification(data)` 为真）
       - `EventPayloadScrubber`（承接迁入的 `qc_verdict_summary` 专用脱敏逻辑）
       - `OutcomeEventType = "sofa.worker.outcome"`
     - 仅修改 **`internal/cli/worker_cmd.go:509-567`**（`newTaskWorkerFromRuntimeOptions` 调用 `runner.ApplySofaWorkerOptions(&workerOpts, taskBlobStore)`，保留 `workerRuntimeOptions.TaskBlobStore` 供 `worker_one_shot_routes.go:41,62` 使用；`internal/cli/server_cmd.go` 无需修改）。
- **严禁触碰的禁区**：
  - 严禁在本片修改 `nib/worker/sidecar*.go`、`nib/worker/executor/sessions.go` 或 `nib/proto/nib/executor/v1/executor.proto`（全部留待紧邻分片 `285b`）；
  - 严禁触碰 `nib/worker/gen/workerstate` 或 TLA+ 模型；严禁 `nib/...` 导入 `internal/...`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Delete | `nib/checkpoint/gatekeeper.go` | 整体迁回 `internal/checkpoint/gatekeeper.go`（全部 6 个导出符号含 `GatekeeperVerificationMatches`） |
| Create | `internal/checkpoint/gatekeeper.go` | 承接全部 6 个 `Gatekeeper*` 导出符号（调用本地 `IsValidCommitSHA`） |
| Create | `internal/checkpoint/gatekeeper_test.go` | 验证编解码、SHA-1/SHA-256 与 `GatekeeperVerificationMatches` 匹配逻辑 |
| Modify | `internal/actor/run/force_succeed.go` | `Gatekeeper*`（含 `L395` `GatekeeperVerificationMatches`）改调 `internal/checkpoint`，保留 `nibcheckpoint.CloneObjectMeta` |
| Modify | `internal/server/nib_node_projection.go` | `Gatekeeper*`（含 `L539` `GatekeeperVerificationMatches`）改调 `internal/checkpoint`，保留 `nibcheckpoint.{Candidate,OrderedCandidates}` |
| Modify | `internal/worker/runner/sofa_worker_executor.go` | `L1742`/`L1753` 改调 `internal/checkpoint` 并移除冗余 `nibcheckpoint` import |
| Delete | `nib/worker/node_log_archive.go` | 整体迁回 `internal/worker/runner/node_log_archive.go` |
| Delete | `nib/worker/checkpoint_key.go` | 整体迁回 `internal/worker/runner/sofa_worker_hooks.go` |
| Create | `internal/worker/runner/node_log_archive.go` | 承接 `sofa` 节点日志归档器并导出 `Finalize(ctx) error` 实现 `nibworker.TaskEventArchiver` |
| Create | `internal/worker/runner/sofa_worker_hooks.go` | 实现 `SofaTaskBlobStoreFunc`、`ApplySofaWorkerOptions`、`sofaAssignmentRouting`、`checkpointBlobKey`、`qc_verdict_summary` 脱敏与门禁校验器 |
| Modify | `nib/worker/types.go` | 移除 `SofaTaskAdapter` 与旧 `TaskBlobStore`；新增 `TaskEventArchiver`（嵌入 `executor.EventSink`）与 6 项通用 `Options` 钩子 |
| Modify | `nib/worker/execute.go` | `L493-535` 切至通用钩子（保持 `contextWithTaskAssignmentScope` 与 `r.events.Finalize -> r.archive.Finalize`）；`L785-816` 无条件 64 KiB + `blob.ValidateKey` 前置校验 + 通用错误文案 |
| Modify | `nib/worker/events.go` | 移除 `L229`/`L252-254`/`L265-343` `qc_verdict_summary` 逻辑；`L345-355` 改为 `*scrubbingEventSink` 方法接入 `OutcomeEventType`/`EventPayloadScrubber`（保留 `newScrubbingEventSink` 兼容包装） |
| Modify | `nib/worker/task_scope.go` | 清理 `L5-7` 过时 `TaskBlobStore` 注释 |
| Modify | `internal/cli/worker_cmd.go` | `L509-567`（`newTaskWorkerFromRuntimeOptions`）改调 `runner.ApplySofaWorkerOptions(&workerOpts, taskBlobStore)` |
| Modify | `tests/arch/testdata/nib_dependency_snapshot.json` | 经 `go test ./tests/arch -run TestNibDependencyGraphSnapshot -update` 同步刷新包依赖快照 |
| Create | `nib/worker/hooks_test.go` | 覆盖 `PutMarker` 无条件 64 KiB/非法 key 拒绝与自定义 validator、`CheckpointKeyFunc`、默认 `OutcomeEventType` 与 `EventPayloadScrubber` |

---

## 3. 实施要点与验收门禁

1. **安全、兼容性与复杂度不变量**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`PutMarker` 必须在自定义校验器之前无条件执行 `blob.ValidateKey` 与 `<= 64 KiB` 上限检查；`sofaAssignmentRouting` 必须优先解码 `task.Spec.Payload` 保留真实 `epoch`；同步适配 `nib/{checkpoint,worker}` 与 `internal/{actor/run,server,worker/runner,cli}` 中受影响的存量单测，确保无 `deadcode`。
2. **残留审计**：完成后 `nib/checkpoint/*.go`（非测试）中 `Gatekeeper`/`gatekeeper` 命中数为 **`0`**（`nib/checkpoint` 100% 领域清零）；`nib/worker/{types.go, execute.go, events.go, task_scope.go}` 中 `SofaTaskAdapter`、`TaskBlobStore`、`gatekeeper`、`qc_verdict_summary`、`sofa.worker.outcome`、`newNodeLogArchiveSink` 命中数均为 **`0`**。
3. **验收命令**：
   - `go test -race ./nib/checkpoint/... ./nib/worker/... ./internal/checkpoint/... ./internal/worker/... ./internal/actor/run/... ./internal/server/... ./internal/cli/... ./tests/arch/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
