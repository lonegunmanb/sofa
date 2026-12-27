# 分片 294b：`POST/GET /api/v1/runs`、混合拓扑导出 `/topology`、隐式建组与 `nib/client` SDK

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§4.2、§5.1）与前置分片 [290c-batch-submit-api-and-depgate-wiring.md](./290c-batch-submit-api-and-depgate-wiring.md)、[291a-multi-principal-auth-and-endpoint-isolation.md](./291a-multi-principal-auth-and-endpoint-isolation.md)、[293b-events-http-sse-dual-ws-and-client.md](./293b-events-http-sse-dual-ws-and-client.md)、[294a-task-run-ref-and-run-store.md](./294a-task-run-ref-and-run-store.md)。
> **所属阶段**：Stage 17 Track D（轻量 `Run` 分组与混合拓扑第 2 片：只读时间戳投影、控制面 REST/拓扑导出端点、单任务与批量提交隐式建组接线、`nib/client` SDK 与服务端 CLI 配置）
> **前置依赖**：`290c`、`291a`、`293b`、`294a`。
> **工作量预算**：`C=3 (Runs+Topology REST 混合并集与边去重 / 单任务与 :batch 隐式建组接线 / nib/client Runs SDK 与 CLI 接线), B=2 (nib/server REST 与 TaskActor 只读投影边界 + nib/client 与 cmd/nib 入口), L=3 (实测存量非测试代码: nib/actor/task/types.go(467) + nib/actor/task/domain/query.go(50) + nib/server/server.go(581) + handlers.go(1,241) + cmd/nib/server_cmd.go(318) = 2,657 LOC，另含前置 290c 的 nib/server/batch.go 与 nib/client/batch.go ~280 LOC，总计 ~2,937 LOC <= 4,000；另新建 nib/server/runs.go 与 nib/client/runs.go), S=2 (跨 Namespace Run 归属前置防劫持与零存在性侧信道、scheduling 优先于 logical 边去重与派生聚合状态), G=0 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **补齐 `GetTaskResp` 只读时间戳投影并实现 `POST/GET /api/v1/runs` 与混合拓扑导出 `GET /api/v1/runs/{run_id}/topology`（`nib/actor/task/types.go`、`nib/actor/task/domain/query.go`、`nib/server/server.go` + 新建 `nib/server/runs.go`）**：
     - **纯只读时间戳投影（零 `TaskActor` 状态机/TLA+ 变动）**：在 `nib/actor/task/types.go`（`L354-377`）为 `GetTaskResp` 新增 `IssuedAt time.Time \`json:"issued_at,omitempty"\`` 与 `UpdatedAt time.Time \`json:"updated_at,omitempty"\``，并在 `nib/actor/task/domain/query.go`（`L17-48`）`Project` 中从 `rec.IssuedAt`/`rec.UpdatedAt` 透传填充；
     - **`nib/server/server.go`**：
       - `Config` 新增 `Runs RunStore`（为空时默认 `NewMemoryRunStore(RunStoreConfig{Clock: cfg.Clock})`）与只读扩展钩子 `StageSnapshotProvider func(taskID string, generation uint64) json.RawMessage`（本片默认 `nil`，供紧邻分片 `295` 零入侵挂载阶段快照）；
       - 导出 `func (s *Server) Runs() RunStore`，在 `mountAuthedRoutes` 挂载 `POST /api/v1/runs`、`GET /api/v1/runs`、`GET /api/v1/runs/{run_id}` 与 `GET /api/v1/runs/{run_id}/topology`；
       - 在 `Stop(ctx)`（与 `293b` 的 `EventJournal.Close()` 同处 `if !notStarted` 之外且在 `actorBus.Shutdown()` 之后）幂等调用 `s.cfg.Runs.Close()`；
     - **新建 `nib/server/runs.go` 冻结鉴权顺序、统一错误映射、混合拓扑并集、边去重与派生聚合状态**：
       - **统一错误映射助手 `writeRunStoreError(w, principal, err)`**：`s.cfg.Runs == nil -> 503 RUN_STORE_UNAVAILABLE`、`ErrInvalidRunRecord -> 400 INVALID_RUN`、`ErrRunPayloadTooLarge -> 413 RUN_PAYLOAD_TOO_LARGE`、`ErrRunNamespaceConflict` 对非通配主体返 `403 FORBIDDEN_NAMESPACE`（**使用固定泛化错误文案，绝不泄露已归属 Namespace 名称**）且对通配主体返 `409 RUN_NAMESPACE_CONFLICT`、其余存储错返 `502 RUN_STORE_ERROR`；
       - **`POST /api/v1/runs`**：`requireMutateRole`（`403 FORBIDDEN_ROLE`）→ 严格解码 `client.UpsertRunRequest`（`DisallowUnknownFields` + 尾随 EOF + `maxJSONBodyBytes` → `400 INVALID_INPUT`）→ **早于 `RunStore` 访问执行 `requireNamespace(w, r, req.Namespace)`** → 调 `s.cfg.Runs.Upsert(r.Context(), req, true)` → 返 `200 OK` + `client.RunRecord`；
       - **`GET /api/v1/runs`**：`principal := principalFromContext(r.Context())`（`nil -> 401 UNAUTHORIZED`）→ 经 `parseRequestQuery(w, r)` 解析 `namespace`/`service`/`run_kind`/`status`/`limit`（`0` 默认 `100`，允许 `1..500`，其余 `400 INVALID_INPUT`）→ 若显式非空 `namespace` 越权立即返 `403 FORBIDDEN_NAMESPACE` → 从 `RunStore.List` 过滤 `principal.AllowsNamespace(rec.Namespace)` 与 `namespace`/`service`/`run_kind`（`status == ""` 时先按 `limit` 截断再扇出 `GetTask`；`status != ""` 时凑满 `limit` 立即停止扫描），`GetTask` RPC 错返 `502 TASK_SERVICE_ERROR`，始终返回非 nil `Runs: []client.RunSummary{}`；
       - **`GET /api/v1/runs/{run_id}`** 与 **`GET /api/v1/runs/{run_id}/topology`**：先验 `principal != nil`（`401`）与非空 `run_id`（`400 INVALID_RUN_ID`）→ 查 `RunStore.Get`（`502` / `!found -> 404 RUN_NOT_FOUND`）→ **立即校验 `requireNamespace(w, r, rec.Namespace)`（`403`）早于任何 `GetTask` 扇出**；
       - **混合拓扑构造规则（仅 `/topology` 调用 `StageSnapshotProvider`，`/runs` 与 `/runs/{run_id}` 不调用）**：
         - **`schemaRef(service, executor)` 规范格式**：对两者 `strings.TrimSpace` 后若任一为空返回 `""`，否则返回 `service + "/" + executor`（与 `295` `/api/v1/schemas/{service}/{executor}` 严格对齐）；
         - **`StageSnapshotProvider` 防御性清洗**：仅对已通过同 Namespace 核验的真实任务调用（绝不对 `PlannedNodes` 调用）；对返回值执行 `trimmed := bytes.TrimSpace(raw)`，仅当 `len(trimmed) > 0 && json.Valid(trimmed)` 时深拷贝写入 `append(json.RawMessage(nil), trimmed...)`，否则置 `nil`（防止 `writeJSON` 写头后编码失败截断响应或数据竞争）；
         - **混合节点并集（`PlannedNodes ∪ 真实 TaskRecord`，同 `task_id` 真实任务优先）**：先载入 `rec.PlannedNodes`（`Planned: true`, `Status: RunNodeStatusPlanned`, `SchemaRef: schemaRef(rec.Service, pn.Executor)`）；再遍历 `rec.TaskIDs`：当 `s.cfg.Tasks != nil` 时调 `GetTask`（RPC 错返 `502 TASK_SERVICE_ERROR`；`snap == nil || !snap.Found` 容忍跳过；**若 `snap.Spec.Owner.Namespace != rec.Namespace` 则该任务在节点与边构建中均被跳过**），写入真实节点：`Planned: false`、`Generation`/`Attempt`、`Executor: firstNonEmpty(snap.Spec.Executor, planned.Executor)`、`TaskKind: firstNonEmpty(snap.Spec.TaskKind, planned.TaskKind)`、`DisplayName: firstNonEmpty(snap.Spec.DisplayName, planned.DisplayName)`、`Status: string(snap.Status)`、`Ready`/`ReadinessMessage`/`TerminationReason`（`snap.Terminal != nil` 时取 `snap.Terminal.TerminationReason`）/`LastAttemptReason`/`StatusAnnotations`（深拷贝）/`SchemaRef: schemaRef(firstNonEmpty(runService(snap.Spec.Run), rec.Service), firstNonEmpty(snap.Spec.Executor, planned.Executor))`、`StageSnapshot`、`CreatedAt: snap.IssuedAt`、`UpdatedAt: snap.UpdatedAt`；按 `TaskID` 升序返回非 nil `[]client.TopologyNode{}`；
         - **混合边并集与确定性去重（`scheduling` 严格优先于 `logical`）**：以 `(from, to)` 为键，跳过空端点或自环 `from == to`：(a) 同 NS 真实任务 `Spec.DependsOn` 写入 `EdgeKind: TopologyEdgeScheduling` + `Condition`（恒覆盖 `logical`）；(b) 同 NS 真实任务 `Spec.ParentTaskIDs` 在未占有时写入 `TopologyEdgeLogical`；(c) `PlannedNodes` 的 `DependsOn`/`ParentTaskIDs` 在未占有时写入 `TopologyEdgeLogical`；按 `(From, To, EdgeKind)` 升序返回非 nil `[]client.TopologyEdge{}`；
         - **派生聚合状态 `deriveRunStatus(nodes)`**：统计 `TaskCounts` 并按固定优先级归约：无节点或全 `PLANNED` → `"PLANNED"`；任一 `WAITING_HUMAN` → `"WAITING_HUMAN"`；任一活跃态（`RUNNING`/`LAUNCHING`/`CLAIMING`/`QUEUED`/`DECISION_ANSWERED`/`WAITING_DEPS`/`PAUSING`）→ `"RUNNING"`；任一 `PAUSED` → `"PAUSED"`；任一 `FAILED` → `"FAILED"`；任一 `CANCELED` → `"CANCELED"`；仍存在未提交 `PLANNED` 节点 → `"RUNNING"`；其余 → `"SUCCEEDED"`。
  2. **打通 `POST /api/v1/tasks` 与 `POST /api/v1/tasks:batch` 隐式建组与跨 NS 零侧信道预检（`nib/server/handlers.go`、`nib/server/batch.go`、`nib/client/batch.go`）**：
     - **`POST /api/v1/tasks`（`nib/server/handlers.go`）**：
       - 当 `req.Spec.Run != nil` 时：**必须位于 `requireMutateRole` 与 `requireNamespace(req.Spec.Owner.Namespace)` 之后，且早于 `DepGate.RegisterBatch` / `Tasks.SubmitTask`** 执行：校验 `req.Spec.Run.Validate()` 与有效 `req.Spec.Owner.Namespace`（对通配主体空/非法 NS 亦返 `400 INVALID_RUN`），再查 `s.cfg.Runs.Get(ctx, req.Spec.Run.RunID)`（RPC/存储错返 `502 RUN_STORE_ERROR`），若已存在且 `existing.Namespace != req.Spec.Owner.Namespace` 立即经 `writeRunStoreError` 拒绝（非通配 `403 FORBIDDEN_NAMESPACE` 无归属泄露、通配 `409 RUN_NAMESPACE_CONFLICT`）；
       - `SubmitTask` 受理后调 `s.cfg.Runs.AttachTasks(ctx, *req.Spec.Run, req.Spec.Owner.Namespace, []string{resp.TaskID})`（失败统一经 `writeRunStoreError` 返回，客户端可安全重放幂等 `SubmitTask`）；
     - **`POST /api/v1/tasks:batch`（`nib/client/batch.go`、`nib/server/batch.go`）**：
       - 在 `nib/client/batch.go` 为 `SubmitTasksRequest` 新增 `Run *UpsertRunRequest \`json:"run,omitempty"\``，冻结签名 **`func (c *Client) SubmitTasksWithRun(ctx context.Context, specs []model.TaskSpec, run *UpsertRunRequest, opts SubmitTaskOptions) (*SubmitTasksResponse, error)`**（既有 `SubmitTasks(ctx, specs, opts)` 签名零改动并委托 `SubmitTasksWithRun(ctx, specs, nil, opts)`）；
       - 在 `nib/server/batch.go` **Step 1（位于 `requireMutateRole` + 同 `batchNS` 校验 + `requireNamespace(batchNS)` 之后，早于 Step 2 `GetTask` 与 Step 3 `DepGate.RegisterBatch`）**：
         - 先校验每条 `spec.Run != nil`（早于 `spec.Validate()` 以统一返回 `400 INVALID_RUN`）；
         - 若 `req.Run != nil`：`req.Run.Namespace == ""` 时补填为 `batchNS`，非空且 `!= batchNS` 返 `400 MIXED_NAMESPACE`；运行 `294a` 共享 `UpsertRunRequest` 全量校验（含 `Labels`/`PlannedNodes`，失败返 `400 INVALID_RUN`）；若任一任务携带不同 `spec.Run.RunID` 返 `400 INVALID_RUN`；**对批内 `spec.Run == nil` 的任务自动回填 `spec.Run = &model.RunRef{RunID: req.Run.RunID, Service: req.Run.Service, RunKind: req.Run.RunKind, DisplayName: req.Run.DisplayName}`**（不改变 `TaskID(Owner, Generation)`，且让任务携带 `Run` 元数据供 `293c` 事件日志投影）；
         - 对本次涉及的全部去重排序后 `RunID` 执行 `s.cfg.Runs.Get` 跨 NS 归属预检（冲突经 `writeRunStoreError` 拦截）；
       - **Step 4 提交成功后**：若 `req.Run != nil` 调 `Runs.Upsert(ctx, *req.Run, true)` + `Runs.AttachTasks(ctx, ..., allTaskIDs)`；若 `req.Run == nil` 则按 `RunID` 字典序分组（同组取首个非空 `Service`/`RunKind`/`DisplayName` 合并为 `RunRef`）依次调 `Runs.AttachTasks`；若发生确定性错误（`ErrInvalidRunRecord`/`ErrRunPayloadTooLarge`/`ErrRunNamespaceConflict`）走 `writeRunStoreError`，瞬时存储错误统一返回 `503 BATCH_PARTIAL_RETRYABLE` 供客户端幂等重放。
  3. **实现 `nib/client/runs.go` SDK、`cmd/nib/server_cmd.go` 启动配置接线及全量分层测试**：
     - 新建 `nib/client/runs.go` 实现 `UpsertRun`、`ListRuns`（`RunFilter` 编码规则：非空去空白的 `namespace`/`service`/`run_kind`/`status`，`Limit != 0` 用 `strconv.Itoa` 透传）、`GetRun`（`url.PathEscape(runID)`）与 `GetRunTopology`；
     - 在 `cmd/nib/server_cmd.go` 新增 `--run-store-backend`（默认 `"file"`）与 `--run-store-max-runs`（默认 `1000`）：
       - 在 `runServerCommand`（`ensureStateDir`/`BlobStore`/`daprhost` 之前）严格校验 `backend ∈ {"file","dapr"}` 且 `maxRuns > 0`；
       - 在 `newServerBundle` 中保持零值单测兼容（`backend == ""` 默认 `"file"`、非法非空值报错，`maxRuns <= 0` 默认 `1000`，`backend == "file" && strings.TrimSpace(base.stateDir) == ""` 回落 `NewMemoryRunStore` 镜像 `decisionStore`），**并在后续任意存储初始化或 `server.New` 失败时按序关闭已打开的 `eventJournal` 与 `runStore`** 杜绝 Windows 句柄泄漏；
     - 扩展 `nib/actor/task/domain/state_test.go` 验证 `Project` 输出 `IssuedAt`/`UpdatedAt`，并新增三份测试：
       - `nib/server/runs_test.go`：覆盖 `/runs*` 鉴权与零侧信道、`schemaRef` 空值边界、`StageSnapshotProvider` 非法/空 JSON 清洗、混合并集（含跨 NS 任务节点/边双跳过）、`scheduling` 覆盖 `logical` 边、`deriveRunStatus` 8 种状态、`Tasks == nil` 降级与 `GetTask` `502`、以及 `/tasks`/`:batch` 隐式建组与 `req.Run` 回填 `spec.Run`；
       - `nib/client/runs_test.go`：覆盖 `UpsertRun`/`ListRuns`（含 `RunFilter` 编码）/`GetRun`/`GetRunTopology`/`SubmitTasksWithRun` 与 `*APIError` 还原；
       - `cmd/nib/server_cmd_runs_test.go`（`package main`）：覆盖 `runServerCommand` 非法参数快失败、`newServerBundle` 零值兼容/`"file"`/`"dapr"` 注入与失败关闭零泄漏。
- **严禁触碰的禁区**：
  - 严禁破坏 `290c` 既有的 `Client.SubmitTasks(ctx, specs, opts)` 函数签名；
  - 严禁修改 `TaskActor` 控制投影（`TaskCtrl`）或 TLA+，严禁在 `runs.go` 中硬编码 `sofa`/`r42`/`nerv` 领域类型；
  - 严禁在本片实现 `SchemaRegistry` 或 `nib.task.stage` 聚合器（由紧邻分片 `295` 通过 `StageSnapshotProvider` 挂载）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/actor/task/types.go` | `L354-377` `GetTaskResp` 新增只读 `IssuedAt`/`UpdatedAt`（`omitempty`） |
| Modify | `nib/actor/task/domain/query.go` | `L17-48` `Project` 投影 `rec.IssuedAt` 与 `rec.UpdatedAt` |
| Modify | `nib/actor/task/domain/state_test.go` | 补充 `Project` 透传 `IssuedAt`/`UpdatedAt` 单测 |
| Create | `nib/server/runs.go` | 实现 `POST/GET /runs`、`GET /runs/{run_id}`、`GET /runs/{run_id}/topology`（鉴权、统一错误映射、混合并集、边优先级、清洗 `StageSnapshot` 与 8 态归约） |
| Modify | `nib/server/server.go` | `Config` 新增 `Runs`/`StageSnapshotProvider`、导出 `Runs()`、挂载 4 条 `/runs*` 路由并在 `Stop(ctx)` 幂等关闭 |
| Modify | `nib/server/handlers.go` | `handleSubmitTask` 在鉴权后执行 `Spec.Run` 跨 NS 归属预检与提交后 `Runs.AttachTasks` 隐式建组 |
| Modify | `nib/server/batch.go` | Step 1 校验 `req.Run`/`spec.Run`、回填 `spec.Run` 与跨 NS 预检；Step 4 执行 `Upsert`/`AttachTasks` |
| Modify | `nib/client/batch.go` | `SubmitTasksRequest` 新增 `Run *UpsertRunRequest` 并冻结 `SubmitTasksWithRun`（保持 `SubmitTasks` 签名不变） |
| Create | `nib/client/runs.go` | 实现 `UpsertRun`/`ListRuns`（含 `RunFilter` 编码）/`GetRun`/`GetRunTopology` |
| Modify | `cmd/nib/server_cmd.go` | 新增 `--run-store-{backend,max-runs}` 校验、`newServerBundle` 零值兼容双后端注入与多存储失败关闭 |
| Create | `nib/server/runs_test.go` | 覆盖 `/runs*` 鉴权隔离、混合拓扑并集/边优先级/`StageSnapshot` 清洗、8 态归约与 `/tasks`/`:batch` 隐式建组回填 |
| Create | `nib/client/runs_test.go` | 覆盖 `UpsertRun`/`ListRuns`/`GetRun`/`GetRunTopology`/`SubmitTasksWithRun` 线协议单测 |
| Create | `cmd/nib/server_cmd_runs_test.go` | `package main` 覆盖 `--run-store-*` 启动校验、`newServerBundle` 零值兼容与双后端关闭零泄漏 |

---

## 3. 实施要点与验收门禁

1. **只读聚合、跨租户零侧信道与确定性拓扑铁律**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30` 且通过 `hookspurity`；任何 `/runs*` 端点与 `/tasks`/`:batch` 隐式挂载必须在鉴权通过后方访问 `RunStore`，跨 Namespace 冲突对非通配主体必返泛化 `403 FORBIDDEN_NAMESPACE`；混合拓扑必须保证同 NS 真实任务覆盖规划节点、同 `(from, to)` `scheduling` 边覆盖 `logical` 边、清洗非法 `StageSnapshot` 并输出确定排序的非 nil 切片。
2. **验收命令**：
   - `go test -race ./nib/actor/task/... ./nib/server/... ./nib/client/... ./cmd/nib/...`
   - `go run ./cmd/hookspurity ./nib/actor/task/domain/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
