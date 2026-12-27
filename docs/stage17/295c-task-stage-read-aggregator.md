# 分片 295c：`nib.task.stage` 只读阶段聚合器（`TaskStageAggregator`）与 `/topology` 快照接线

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§5.2）与前置分片 [294b-runs-api-hybrid-topology-and-client.md](./294b-runs-api-hybrid-topology-and-client.md)、[295a-schema-dtos-and-schema-store.md](./295a-schema-dtos-and-schema-store.md)。
> **所属阶段**：Stage 17 Track D（插件 Schema 与阶段协议第 3 片：`nib.task.stage` DTO、防幽灵旧 Attempt 围栏聚合器与 `EmitTaskEvent`/`StageSnapshotProvider` 只读接线，零 `TaskActor`/TLA+ 变动）
> **前置依赖**：`294b`、`295a`。
> **工作量预算**：`C=2 (TaskStage DTO+TaskStageAggregator 围栏聚合与清洗 / EmitTaskEvent+StageSnapshotProvider 接线), B=1 (TaskEvent->Topology 只读边界), L=1 (实测存量非测试代码: nib/client/types.go(232) + nib/server/task_events.go(107) + nib/server/server.go(581) = 920 LOC，叠加前置增量后仍 <= 1,500 LOC；另新建 nib/server/stage_aggregator.go), S=2 (防旧 Attempt 幽灵残留跨事件重置、UTF-8 安全截断/确定性 Metrics 裁剪与围栏淘汰), G=0 => SWU=6`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **冻结 `nib.task.stage` 阶段事件与快照 DTO（`nib/client/types.go`）**：
     - 在 `nib/client/types.go` 新增标准常量与线协议结构体（可选 map/slice 响应字段按惯例加 `//nolint:tmgocheck`）：
       ```go
       const (
           TaskEventStage       = "nib.task.stage"
           StageStatusRunning   = "RUNNING"
           StageStatusSucceeded = "SUCCEEDED"
           StageStatusFailed    = "FAILED"
           StageStatusSkipped   = "SKIPPED"
       )

       type TaskStageEvent struct {
           StageID    string             `json:"stage_id"`
           Iteration  uint32             `json:"iteration,omitempty"`
           Status     string             `json:"status"` // RUNNING | SUCCEEDED | FAILED | SKIPPED
           Summary    string             `json:"summary,omitempty"`
           StartedAt  time.Time          `json:"started_at,omitempty"`
           FinishedAt time.Time          `json:"finished_at,omitempty"`
           Metrics    map[string]float64 `json:"metrics,omitempty"`
       }

       type TaskStageEntry struct {
           StageID    string             `json:"stage_id"`
           Iteration  uint32             `json:"iteration,omitempty"`
           Status     string             `json:"status"`
           Summary    string             `json:"summary,omitempty"`
           StartedAt  time.Time          `json:"started_at,omitempty"`
           FinishedAt time.Time          `json:"finished_at,omitempty"`
           Metrics    map[string]float64 `json:"metrics,omitempty"`
           UpdatedAt  time.Time          `json:"updated_at"`
       }

       type TaskStageSnapshot struct {
           TaskID       string           `json:"task_id"`
           Generation   uint64           `json:"generation"`
           Attempt      uint64           `json:"attempt"`
           CurrentStage string           `json:"current_stage,omitempty"`
           Stages       []TaskStageEntry `json:"stages"`
           UpdatedAt    time.Time        `json:"updated_at"`
       }
       ```
  2. **实现防旧 Attempt 幽灵残留的有界 `TaskStageAggregator`（新建 `nib/server/stage_aggregator.go`）**：
     - 有界并发安全聚合器 `NewTaskStageAggregator(maxTasks, maxStagesPerTask int)`（默认 `maxTasks = 512` LRU 淘汰、`maxStagesPerTask = 64`）；
     - **防旧 Attempt 幽灵残留的 `Observe(ev task.TaskEvent)` 围栏机制**：
       - 对**任意已被 `TaskEventBuffer` 受理的 `TaskEvent`**（包含非 stage 事件如 `task_started`）：
         1. 若 `ev.TaskID` 已有缓存桶 `b`，且出现严格更新的代际或重试（`ev.Generation > b.generation || (ev.Generation == b.generation && ev.Attempt > b.attempt)`）：**立即清空 `b.stages = nil` 并推进 `(b.generation, b.attempt, b.leaseID)`**（彻底消除 Attempt 1 挂掉后 Attempt 2 尚未发 `nib.task.stage` 时 `/topology` 仍显示 Attempt 1 幽灵 `RUNNING` 阶段的故障）；
         2. 若 `ev.Type != client.TaskEventStage`：直接返回，**绝不为非 stage 事件分配新桶**（避免无关高频日志污染 `maxTasks` LRU）；
       - 当 `ev.Type == client.TaskEventStage` 时：
         - 应用与 `TaskEventBuffer` 一致的 `(Generation, Attempt, LeaseID)` 围栏（`nib/actor/task/task_event.go:121-152`）：旧代际/旧 attempt 或不匹配 `LeaseID` 忽略；
         - 解码 `client.TaskStageEvent`：校验 `stage_id` 非空（`1..64`、无首尾空白、ASCII `[A-Za-z0-9._:-]`）与 `status ∈ {RUNNING, SUCCEEDED, FAILED, SKIPPED}`；非法 JSON 或非法字段静默忽略，**绝不中断 `EmitTaskEvent` 主链路**；
         - **UTF-8 安全截断与确定性 `Metrics` 清洗**：
           - `Summary`：先检查 UTF-8 有效性（非法字节用 `strings.ToValidUTF8` 规范化），再按 **UTF-8 字符（rune）边界**安全截断至 `<= 512` 字节（绝不从多字节中文字符中间截断）；
           - 导出包内可单测助手 `sanitizeStageMetrics(in map[string]float64) map[string]float64`：过滤空/超 `64B`/非法 UTF-8 键以及 `math.IsNaN(v) || math.IsInf(v, 0)` 浮点值，对剩余键按 `slices.Sort` 确定性排序后取前 `16` 项（无有效项返回 `nil`）；
         - **精确 `(stage_id, iteration)` 合并与 `CurrentStage` 重算**：
           - 命中已有 `(stage_id, iteration)` 时原地更新：保留首个非零 `StartedAt`（此前为零且本次非零时补填），更新 `Status`、`UpdatedAt = ev.CreatedAt`、`Summary`（本次非空时覆盖）、`FinishedAt`（本次非零时覆盖）与 `Metrics`（清洗后非空时全量替换）；
           - 未命中时追加至 `b.stages`（`StartedAt` 为零时默认填 `ev.CreatedAt`），超 `maxStagesPerTask` 淘汰最旧项；
           - 每次更新/淘汰后均通过扫描 `b.stages` 重算 `CurrentStage`（取最后一条 `Status == RUNNING` 的 `StageID`；若无 `RUNNING` 取最后一条的 `StageID`；为空则 `""`），杜绝淘汰后遗留悬空 `CurrentStage`；
     - **`Snapshot` 与 `SnapshotJSON` 精确语义**：
       - `Snapshot(taskID string, generation uint64) (client.TaskStageSnapshot, bool)`：`generation == 0` 返回最新保留代际；若桶不存在、`generation != 0 && generation != b.generation` 或 `len(b.stages) == 0` 返回 `(zero, false)`；返回完整深拷贝（含每条 `TaskStageEntry.Metrics` 克隆）且 `Stages` 为非 nil 切片；
       - `SnapshotJSON(taskID string, generation uint64) json.RawMessage`：调用 `Snapshot`，不存在返回 `nil`，否则返回合法 JSON 编码字节。
  3. **只读主路径接线与全量单测（`nib/server/task_events.go`、`nib/server/server.go` + 新建 `nib/server/stage_aggregator_test.go`）**：
     - **`nib/server/task_events.go`（`L19-44` `EmitTaskEvent`）**：在 `stored, accepted := s.taskEventLog().Append(event, s.now())` 返回 `accepted == true` **之后**调用 `s.stageAggregator().Observe(stored)`（确保被围栏拒绝或重复 `EventID` 的陈旧事件绝不进入聚合器）；
     - **`nib/server/server.go`**：新增 `stages *TaskStageAggregator` 与 `stagesOnce sync.Once` 及懒初始化 `s.stageAggregator()`（镜像 `s.taskEventLog()`）；在 `Server.New` 分配 `s := &Server{...}` **之后**（绝不在 `applyServerDefaults` 内）绑定默认钩子 `if s.cfg.StageSnapshotProvider == nil { s.cfg.StageSnapshotProvider = s.stageAggregator().SnapshotJSON }`；
     - 新增 `nib/server/stage_aggregator_test.go`：覆盖多阶段有序时间线、同 `(stage_id, iteration)` 合并保留 `StartedAt`、不同 `iteration` 独立成条、**旧 Attempt 幽灵残留防护（Attempt 1 阶段 → Attempt 2 `task_started` 立刻清零 Snapshot）**、非 stage 事件不污染 LRU、`maxStagesPerTask` 淘汰重算 `CurrentStage`、中文多字节 UTF-8 安全截断、`sanitizeStageMetrics` 过滤 `NaN`/`Inf` 并确定性截断至 16 键、非法 JSON 载荷容错，以及 `EmitTaskEvent(nib.task.stage)` → `GET /api/v1/runs/{run_id}/topology` 端到端返回真实 `StageSnapshot`（含深拷贝防并发竞态）。
- **严禁触碰的禁区**：
  - 严禁修改 `TaskActor` 任何状态机、持久化文档或 TLA+ 模型；
  - 严禁让 `Observe` 对非法 `nib.task.stage` 载荷返回错误阻断 `EmitTaskEvent`；
  - 严禁在本片修改 `executor.proto` 或 `nib/worker/*`（由紧邻分片 `295d` 完成）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/client/types.go` | 冻结 `TaskEventStage`/`StageStatus*` 常量及 `TaskStageEvent`/`TaskStageEntry`/`TaskStageSnapshot` |
| Create | `nib/server/stage_aggregator.go` | 实现有界防幽灵 `TaskStageAggregator`、UTF-8 截断、`sanitizeStageMetrics` 与 `Snapshot`/`SnapshotJSON` |
| Modify | `nib/server/task_events.go` | `L19-44` `EmitTaskEvent` 在 `TaskEventBuffer.Append` 受理后向 `stageAggregator().Observe(stored)` 投递 |
| Modify | `nib/server/server.go` | 新增懒初始化 `stageAggregator()`，在 `Server.New` 分配 `s` 后默认绑定 `StageSnapshotProvider` |
| Create | `nib/server/stage_aggregator_test.go` | 覆盖阶段合并、Attempt 切换防幽灵清零、UTF-8/`NaN`/`Inf`/LRU 淘汰与 `/topology` 端到端快照透传 |

---

## 3. 实施要点与验收门禁

1. **只读无侵入、防幽灵与编码安全铁律**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`TaskStageAggregator.Observe` 必须在任意更新 `(Generation, Attempt)` 事件到达时清零已有桶的旧阶段，且绝不为非 stage 事件分配新桶；`Summary` 必须按 UTF-8 rune 边界截断；`Metrics` 必须剔除 `NaN`/`Inf` 并排序截断确保 `SnapshotJSON` 永远产出合法 JSON。
2. **验收命令**：
   - `go test -race ./nib/server/... ./nib/client/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
