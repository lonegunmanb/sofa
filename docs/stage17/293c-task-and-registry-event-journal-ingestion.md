# 分片 293c：`TaskActor` 防崩溃持久化日志 Outbox 与 `ProcessRegistry` 生命周期事件入库

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§4.4）与前置分片 [281b-purge-sofa-from-registry-brand-client-and-blobs.md](./281b-purge-sofa-from-registry-brand-client-and-blobs.md)、[289a-task-actor-readiness-and-worker-loss-tla.md](./289a-task-actor-readiness-and-worker-loss-tla.md)、[290c-batch-submit-api-and-depgate-wiring.md](./290c-batch-submit-api-and-depgate-wiring.md)、[291b-workers-ws-and-task-events-isolation.md](./291b-workers-ws-and-task-events-isolation.md)、[293a-event-journal-store-backends.md](./293a-event-journal-store-backends.md)、[293b-events-http-sse-dual-ws-and-client.md](./293b-events-http-sse-dual-ws-and-client.md)。
> **所属阶段**：Stage 17 Track C（外部控制器可靠游标事件日志第 3 片：`TaskActor` 原子持久化事件 Outbox 排空与 `ProcessRegistry` Worker 生命周期事件入库接线，零 TLA+ 改动）
> **前置依赖**：`281b`、`289a`、`290c`、`291b`、`293a`、`293b`。
> **工作量预算**：`C=2 (TaskActor 持久化 PendingJournalEvents 原子出队与重试排空 / Server Task+Registry 事件入库与双模式接线), B=2 (TaskActor JournalNotifier 边界 + Dapr PubSub WorkerEvents 入库边界), L=3 (实测存量改造代码: nib/actor/task/domain/state.go(186) + nib/actor/gen/task/actor.go(805) + nib/server/host.go(86) + nib/server/server.go(581) = 1,658 LOC，另含 internal/cli/server_cmd.go ~10 行精准字段透传与新建 event_journal_ingest.go), S=2 (防崩溃 At-Least-Once 持久化重试/循环排空 + EventID 幂等去重 + 存量信封 OnLoad/AckOutbox 防重发与 AdminOnly 白名单隔离), G=0 => SWU=9`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **实现零 TLA+ 改动、零域签名破坏的 `TaskActor` 防崩溃持久化 Journal Outbox（`nib/actor/task/domain/state.go`、`nib/actor/gen/task/actor.go`）**：
     - **`nib/actor/task/domain/state.go`（纯持久化元数据，零 `TaskCtrl`/TLA+ 变更，零域函数签名变更）**：
       - 在 `State` 新增 4 个 `omitempty` 字段并在 `State.Clone()` 深拷贝 `PendingJournalEvents`（复用 `cloneEvents`，杜绝回滚污染）：
         ```go
         PendingJournalEvents   []tasktypes.PendingEvent `json:"pending_journal_events,omitempty"`
         LastJournalStatus      model.TaskStatus         `json:"last_journal_status,omitempty"`
         LastJournalDecisionID  string                   `json:"last_journal_decision_id,omitempty"`
         LastJournalTerminalKey string                   `json:"last_journal_terminal_key,omitempty"`
         ```
     - **`nib/actor/gen/task/actor.go`**：
       - 导出 `type JournalNotifier func(ctx context.Context, ev tasktypes.PendingEvent) error` 并在 `Options` 与 `taskDeps` 新增 `JournalNotifier` 及并发防重入原子守卫 `drainingJournal atomic.Bool`；
       - **在 `beforeSave(ctx, env)`（`turnMu` 锁内、`SaveAtomic` 之前——`applyClosedRelease` 调用 `a.saveEnvelope` 亦会触发）**按序执行：
         1. 先运行 `290c` 的 `stageReadinessForNotifier(env)`（为 `DepGate` `ReadinessNotifier` 提取 `task.readiness_changed`）；
         2. 运行 `stageJournalEvents(ctx, env)`：
            - 从 `env.Domain.PendingEvents` 抽取所有 `TargetActorType == "nib.event_journal"` 条目（含 `289a` 的 `task.readiness_changed`）并**无条件将其从 `env.Domain.PendingEvents` 移出**（确保在 `SuppressNonDaprOutbox == false` 时也绝不进入 `env.Outbox` 被 `RelayBus` 误发至不存在的 Dapr Actor）；
            - **向后兼容快速返回**：若 `d.journalNotifier == nil`（所有存量单元测试），移出上述条目后**立即返回 `nil`**（不触碰 `NextEventSeq`/`LastJournal*`/`PendingJournalEvents`，确保既有 `task_actor_test.go` 与 `RetryReminder` 注销断言 100% 零回归）；
            - **Sweep 后水位线清零**：若 `dom.Task == nil && dom.Terminal == nil`，清零 `LastJournalStatus`/`LastJournalDecisionID`/`LastJournalTerminalKey` 为 `""`；
            - **升级前旧信封防伪重发守卫（覆盖绕过 `OnLoad` 的 `actorrt.AckOutbox` 与 `drainFallback`）**：当 `dom.Task != nil && dom.LastJournalStatus == ""` 时，通过 `actorrt.LoadEnvelope` 读取持久化旧信封 `prev`（常规回合 `LastJournalStatus != ""` 零开销）；若 `prev.Domain.Task != nil && prev.Domain.LastJournalStatus == ""`，先从 `prev.Domain` 种子化 `dom.LastJournalStatus = prev.Domain.Task.Status`（以及已有的 `PendingDecisionID` / `prev.Domain.Terminal` 对应的 `LastJournalDecisionID` 与 `LastJournalTerminalKey`）再做增量 diff；若 `prev.Domain.Task == nil`，则为真正的首次 `SubmitTask`，正常发射初始 `task.status_changed`；同时在 `normalizeTaskEnvelopeOnLoad` 保持相同种子逻辑；
            - **统一变量提升与完整 `PendingEvent` 路由字段**：在 diff 之前无条件提升 `prevStatus := dom.LastJournalStatus`；以下 3 类事件均显式填充 `TargetActorType: "nib.event_journal"`、`TargetActorID`（`rec.TaskID` / `dom.Terminal.TaskID`）、`TargetMethod`（对应事件类型名）与 `CreatedAt`（非零业务时间戳转 UTC，为空则回落 `d.clock().UTC()`）：
              - `task.status_changed`：当 `dom.Task != nil && dom.Task.Status != dom.LastJournalStatus` 时，递增 `dom.NextEventSeq++`，`EventID = fmt.Sprintf("%s/status/%d/%d/%d", rec.TaskID, rec.Generation, rec.Attempt, dom.NextEventSeq)`，`TargetMethod = "task.status_changed"`，`TargetActorID = rec.TaskID`，`CreatedAt = nonZeroUTC(rec.UpdatedAt, d.clock())`，`terminationReason` 在 `dom.Terminal != nil` 时取 `dom.Terminal.TerminationReason`，载荷 `{task_id, generation, attempt, owner, prev_status: prevStatus, status: rec.Status, termination_reason, last_attempt_reason, updated_at}`，更新 `dom.LastJournalStatus = rec.Status`；
              - `task.decision_requested`：当 `dom.Task != nil && dom.Task.Status == model.TaskStatusWaitingHuman` 时：
                - 若 `rec.PendingDecisionID != "" && rec.PendingDecisionID != dom.LastJournalDecisionID`：`EventID = fmt.Sprintf("%s/decision_requested/%d/%s", rec.TaskID, rec.Generation, rec.PendingDecisionID)`，`TargetMethod = "task.decision_requested"`，`TargetActorID = rec.TaskID`，`CreatedAt = nonZeroUTC(rec.UpdatedAt, d.clock())`，载荷 `{task_id, generation, attempt, owner, decision_id: rec.PendingDecisionID, requested_at}`，更新 `dom.LastJournalDecisionID = rec.PendingDecisionID`；
                - 否则若 `rec.PendingDecisionID == "" && prevStatus != model.TaskStatusWaitingHuman`：`EventID = fmt.Sprintf("%s/decision_requested/%d/a%d", rec.TaskID, rec.Generation, rec.Attempt)`，`TargetMethod = "task.decision_requested"`，`TargetActorID = rec.TaskID`，`CreatedAt = nonZeroUTC(rec.UpdatedAt, d.clock())`，载荷 `{task_id, generation, attempt, owner, requested_at}`；
              - `task.terminal`：当 `dom.Terminal != nil && dom.Task != nil` 且 `termKey := fmt.Sprintf("%s|%d|%s", dom.Terminal.TaskID, dom.Terminal.Generation, dom.Terminal.Status)` 不等于 `dom.LastJournalTerminalKey` 时：`EventID = fmt.Sprintf("%s/terminal/%d/%s", dom.Terminal.TaskID, dom.Terminal.Generation, dom.Terminal.Status)`，`TargetMethod = "task.terminal"`，`TargetActorID = dom.Terminal.TaskID`，`CreatedAt = nonZeroUTC(dom.Terminal.FinishedAt, d.clock())`，载荷 `{task_id, generation, owner, terminal}`，更新 `dom.LastJournalTerminalKey = termKey`；
            - **原子背压落盘**：检查 `len(dom.PendingJournalEvents) + len(staged) > tasktypes.MaxPendingOutboxEvents`（超限返 `tasktypes.ErrOutboxBackpressure` 回滚事务），否则将 `staged` 追加至 `dom.PendingJournalEvents` 随业务状态在同一 `SaveAtomic` 中原子持久化；
       - **防崩溃提醒器协同与 `applyClosedRelease` 精确重读守卫**：
         - `keepReminder` 与 `needsRetry` 均增加 `|| (d.journalNotifier != nil && len(dom.PendingJournalEvents) > 0)`；
         - **修复 `applyClosedRelease`（`actor.go:511-516`）值拷贝陈旧检查陷阱**：`a.saveEnvelope` 按值传 `dom`，`beforeSave` 追加至 `SaveAtomic` 内部副本的新 `PendingJournalEvents` 不会反映在 `applyClosedRelease` 的局部变量 `dom` 上；因此 `a.saveEnvelope` 成功后**必须在 `turnMu` 内重读已提交信封** `saved, loadErr := a.loadEnvelope(ctx)`，仅当 `loadErr == nil && len(saved.Outbox) == 0 && len(saved.Domain.PendingEvents) == 0 && !deps.keepReminder(saved.Control, saved.Domain)` 时方可调用 `deps.unregisterRetry(ctx)`；
         - `afterCommit(ctx)` 顺序执行 `d.processPendingReleases(ctx)` → **`d.drainPendingJournalEvents(ctx)`** → `d.syncTerminalSideEffects(ctx)`；
         - **`drainPendingJournalEvents(ctx)` 防并发回合停顿循环**：在 `d.drainingJournal.CompareAndSwap(false, true)` 保护下循环执行 `for { work := d.actor.pendingJournalWork(ctx); if len(work) == 0 { break } ... }`（消除单趟排空遗漏并发回合新事件导致 5s 停顿），锁外按队头顺序逐条调 `d.journalNotifier(ctx, ev)` 收集成功前缀 `ackedIDs`；若某条出错则记录 `hadErr = true` 立即跳出内层循环；只要 `len(ackedIDs) > 0` 即锁内调用 `d.actor.ackJournalEvents(ctx, ackedIDs)` 移除已落库 `EventID` 并经 `a.saveEnvelope` 持久化（`len(ackedIDs) == 0` 跳过写盘）；若 `hadErr` 则立即 `break` 外层循环交由 `RetryReminder` 重试，否则继续下一轮直至队列为空，清空且全部队列为空时调用 `deps.unregisterRetry(ctx)`。
  2. **实现控制面 `TaskActor` 与 `ProcessRegistry` 事件入库接线（新建 `nib/server/event_journal_ingest.go` + 扩展 `nib/server/{host,server}.go` + `internal/cli/server_cmd.go`）**：
     - 新建 `nib/server/event_journal_ingest.go`：
       - 导出 **`func (s *Server) TaskJournalNotifier() gentask.JournalNotifier`**：从 `ev.Payload` 抽取 `owner`（`Namespace`/`Kind`/`ID`）、`task_id`、`generation`、`run_id`（优先载荷 `run_id`，回落 `owner.ID`）及可选 `service`（供 Track D `294` 平滑透传），`TaskID` 优先 `ev.TargetActorID`、为空回落载荷 `task_id`，构造 `client.JournalEvent{EventID: ev.EventID, Type: ev.TargetMethod, Namespace: owner.Namespace, Service: service, OwnerKind: owner.Kind, OwnerID: owner.ID, RunID: runID, TaskID: taskID, Generation: gen, Timestamp: ev.CreatedAt, Payload: ev.Payload}` 并调用 `s.cfg.EventJournal.Append(ctx, je)`；
       - 实现 `handleWorkerLifecycleEvent(ctx context.Context, topic string, rawData []byte) (retry bool, err error)`：
         1. 空白载荷直接返回 `(false, nil)`；
         2. 解析 `registry.WorkerLifecycleEvent`（非法 JSON 或 `strings.TrimSpace(ev.Kind) == ""` 均返回 `(false, err)`，绝不重试毒丸或写出 `"worker."` 空类型）；
         3. 构造 `EventID`（优先 `ev.EventID`，为空时确定性合成 `fmt.Sprintf("worker:%s:%s:%d", ev.ProcessID, ev.Kind, ev.Seq)` 保障 PubSub 重复投递幂等）、`Type = "worker." + strings.TrimSpace(ev.Kind)` 与 `RunID = strings.TrimSpace(ev.RunID)`；
         4. 沿用 `291b`/`293b` 严格 3 项白名单判定 `AdminOnly`：`clusterSafe := (ev.Kind == registry.WorkerEventDrained || ev.Kind == registry.WorkerEventTaintsCleared || ev.Kind == registry.WorkerEventLivenessChanged) && ev.LeaseID == "" && ev.LeaseKey == "" && ev.RunID == "" && ev.NodeAddr == ""`，置 `je.AdminOnly = !clusterSafe`；
         5. 调用 `s.cfg.EventJournal.Append(ctx, je)`：**失败返回 `(true, err)` 驱动 Dapr PubSub 重试**；成功后调用 `s.hub.HandleWorkerLifecycle(topic, rawData)` 扇出给实时 WebSocket 订阅者；
       - **高频日志硬隔离**：`handleTaskLogsPubSub` / `EmitTaskEvent`（`TopicTaskLogs`）**严禁**写入 `EventJournal`；
     - 在 `nib/server/host.go` `ActorHostConfig` 新增 `JournalNotifier gentask.JournalNotifier` 并在 `RegisterActors` 透传给 `gentask.NewTaskActor`；
     - 在 `nib/server/server.go`：`registerActorHost` 自动组合 `s.TaskJournalNotifier()` 与调用方传入的 `actorCfg.JournalNotifier`；`pubSubSubscriptions` **严格保留 `281b` 的单一事实源 `topic := s.workerEventsTopic()`**（绝不退回硬编码 `registry.DefaultWorkerEventsTopic`），并将该解析后的 `topic` 传入 `s.handleWorkerLifecycleEvent(ctx, topic, event.RawData)`；
     - 在 `internal/cli/server_cmd.go`（镜像 `290c` 的 `readinessNotifier` 接线）：`controlPlaneActorOptions` 新增可选 `journalNotifier gentask.JournalNotifier`，`newDevServer` 在 **`plane != nil && plane.server != nil`** 守卫下注入 `plane.server.TaskJournalNotifier()`，`registerEmbeddedNibActors` 透传给 `gentask.NewTaskActor`。
  3. **全量防崩溃、幂等与隔离端到端单测**：
     - 扩展 `nib/actor/gen/task/task_actor_test.go`（注：所有配置非 nil `JournalNotifier` 的用例须提供非 nil `ReminderScheduler`，因持久化 `PendingJournalEvents` 在 `beforeSave` 无提醒器时 fail-closed 返回 `ErrNoReminderScheduler`）：覆盖完整生命周期产出的 4 类事件持久化与循环排空、`applyClosedRelease` 延迟释放收敛 `PAUSING -> WAITING_HUMAN`/`PAUSED`/`QUEUED` 时不提前注销 `RetryReminder`、`JournalNotifier` 首轮失败保留队头并在 `RetryQueues` 补投成功且 `EventID` 不变、超 `MaxPendingOutboxEvents` 回滚、旧信封经 `OnLoad` **及绕过 `OnLoad` 直接触发 `AckOutbox`** 零伪重发、以及 `JournalNotifier == nil` 存量测试 100% 零回归；
     - 新增 `nib/server/event_journal_ingest_test.go`：覆盖 `TaskActor` + `Server.TaskJournalNotifier()` + `GET /api/v1/events` 全链路（含 `EventID` 重试去重无重复 Cursor）、`handleWorkerLifecycleEvent`（含 `s.workerEventsTopic()` 品牌主题保持、`worker.drained`/`worker.liveness_changed` 对普通租户可见、`worker.task_started` 标 `AdminOnly: true` 仅集群 `admin` 可见、空 `Kind` 返 `retry=false`、`Append` 失败返 `retry=true`）与高频 `EmitTaskEvent` (`TopicTaskLogs`) 绝不污染 `EventJournal`。
- **严禁触碰的禁区**：
  - 严禁修改 `contracts/actors/task_spec.go`、`TaskCtrl`、任何 `*.gen.go`、`nib/actorrt` 或 `nib/actor/task/domain/` 既有方法签名（零 TLA+ 改动）；
  - 严禁退回覆盖 `281b` 的 `s.workerEventsTopic()` 单一主题事实源；
  - 严禁将 `TopicTaskLogs` 高频日志流写入 `EventJournal`，或在 `d.journalNotifier == nil` 时写入 `PendingJournalEvents`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/actor/task/domain/state.go` | `State` 新增 `PendingJournalEvents` 与 3 个 `LastJournal*` 水位线字段并在 `Clone()` 深拷贝 |
| Modify | `nib/actor/gen/task/actor.go` | 新增 `JournalNotifier`、`beforeSave` 原子暂存/旧信封 `LoadEnvelope` 防重发、`applyClosedRelease` 重读守卫与 `afterCommit` 循环排空 |
| Create | `nib/server/event_journal_ingest.go` | 实现 `Server.TaskJournalNotifier()` 与 `handleWorkerLifecycleEvent`（3 项白名单 `AdminOnly`、空 `Kind` 拒绝与失败 `retry=true`） |
| Modify | `nib/server/host.go` | `ActorHostConfig` 新增 `JournalNotifier` 并在 `RegisterActors` 透传给 `gentask.NewTaskActor` |
| Modify | `nib/server/server.go` | `registerActorHost` 注入 `TaskJournalNotifier`；`pubSubSubscriptions` 保持 `281b` `s.workerEventsTopic()` 并接入 `handleWorkerLifecycleEvent` |
| Modify | `internal/cli/server_cmd.go` | `controlPlaneActorOptions`/`newDevServer`（守卫 `plane != nil && plane.server != nil`）/`registerEmbeddedNibActors` 透传 `journalNotifier` |
| Modify | `nib/actor/gen/task/task_actor_test.go` | 覆盖 `PendingJournalEvents` 全生命周期、`applyClosedRelease` 提醒器保活、`RetryQueues` 重试、`AckOutbox` 旧信封防重发与背压回滚 |
| Create | `nib/server/event_journal_ingest_test.go` | 覆盖 `TaskActor` 与 `WorkerLifecycleEvent`（含 `workerEventsTopic` 与空 `Kind`）入库、`EventID` 幂等、`AdminOnly` 隔离、失败 `retry=true` 与 `TopicTaskLogs` 零污染 |

---

## 3. 实施要点与验收门禁

1. **防崩溃、零 TLA+ 扰动与主题一致铁律**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30` 且通过 `hookspurity`；`TargetActorType == "nib.event_journal"` 必须在 `materializeOutbox` 前无条件剥离；`applyClosedRelease` 必须重读已提交信封再判定是否注销 `RetryReminder`；`stageJournalEvents` 必须对 `dom.LastJournalStatus == ""` 检查持久化前态防止 `AckOutbox` 伪重发；`pubSubSubscriptions` 必须保持 `s.workerEventsTopic()` 单一事实源；高频 `TopicTaskLogs` 绝不进入 `EventJournal`。
2. **验收命令**：
   - `go test -race ./nib/actor/task/... ./nib/actor/gen/task/... ./nib/server/... ./internal/cli/...`
   - `go run ./cmd/hookspurity ./nib/actor/task/domain/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
