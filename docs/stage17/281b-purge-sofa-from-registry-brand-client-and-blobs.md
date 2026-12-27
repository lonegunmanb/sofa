# 分片 281b：`nib/actor/registry`、`nib/brand`、`nib/client` 与 `nib/server/blobs` 去 `sofa` 残留与事件主题防脑裂

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§1、§2）。
> **所属阶段**：Stage 17 Track A（`nib` 去 `sofa` 领域化清理）
> **前置依赖**：无。
> **工作量预算**：`C=3, B=2, L=3 (核心修改面 nib/brand/config.go(81) + nib/actor/registry/types.go(882) + nib/actor/registry/domain/events.go(126) + nib/client/{client.go(278), task_events.go(59)} + nib/server/{host.go(86), server.go(581), dispatcher.go 局部(L830), blobs.go(398)} + internal/server/{ws_hub.go, nib_task_events.go} 局部接线 ≈ 2,700 有效 LOC), S=2, G=0 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **去 `sofa` 化 `nib/actor/registry/types.go` 与 `domain/events.go`（零 TLA+ 改动、零 Dapr 状态破坏）**：
     - 从 `nib/actor/registry/types.go:118-121` 删除 4 个 `sofa` 专属常量 `TaskKindWorker`、`TaskKindMerge`、`TaskKindAction`、`TaskKindTrapPoll`（非排队语义已完全由 `ClaimSlotReq.NoQueue bool` 表达），并同步清理 `L416` 注释（`Empty defaults to TaskKindWorker.` → `Empty defaults to "task".`）；
     - 更新 `nib/actor/registry/domain/events.go:117-126`（新增 `"strings"` import）中的 `normalizeTaskKind(kind string) string` 为：`trimmed := strings.TrimSpace(kind); if trimmed == "" { return "task" }; return trimmed`（保留任意不透明调用方字符串）；
     - 更新 `nib/server/dispatcher.go:830`：`TaskKind: "task"`（因 `model.TaskSpec` 尚无 `TaskKind` 字段，待分片 `289`/`294` 扩展后再透传）；同步更新 3 个引用旧常量的测试文件：`nib/server/dispatcher_test.go:91,269`、`nib/actor/gen/registry/registry_test.go:2444,2457` 与 `nib/actor/gen/registry/scheduler_test.go:1986`（改用中性字面量 `"task"` / `"probe"` 并保持 `NoQueue: true`）；
     - 为 `SlotLease`、`PendingClaim`、`DrainReservation` 新增可选通用投影字段 `GroupID string \`json:"group_id,omitempty"\`` 与 `SlotLabel string \`json:"slot_label,omitempty"\``，保留既有 `RunID`/`NodeAddr`（标注 `// compat: legacy sofa JSON tags`），并定义统一签名的辅助方法（`SlotLease` 与 `PendingClaim` 使用值接收者，`*DrainReservation` 使用 **nil 安全指针接收者**）：
       - `EffectiveGroupID() string`：先取 `strings.TrimSpace(GroupID)`，为空则回落 `strings.TrimSpace(RunID)`；
       - `EffectiveSlotLabel() string`：先取 `strings.TrimSpace(SlotLabel)`，为空则回落 `strings.TrimSpace(NodeAddr)`；
       **明确约定 `domain/scheduler.go` 的 `ownerIdentityFrom*` 仍绑定既有字段，本片不改变超发/覆盖判定逻辑、零 TLA+ 漂移**；新增 `nib/actor/registry/types_test.go` 与 `nib/actor/registry/domain/events_test.go` 完整覆盖 JSON `omitempty` 往返、`Effective*()` 优先级/nil 安全与 `normalizeTaskKind` 边界。
  2. **统一 `nib/brand` Worker 事件主题并消除 `Config`/`ActorHostConfig` 及 `--dev`/`--nib-endpoint` 脑裂**：
     - 在 `nib/brand/config.go` 新增 `DefaultNib() Config`（`AppName: "nib"`, `PubSubName: "nib-pubsub"`, `EventTopicPrefix: "nib"`, `EnvVarPrefix: "NIB_VAR_"`, `PlanExtension: ".nibplan"`, `ToolPrefix: "nib_"`, `ContainerRootDir: "/.nib"`）与 `func (c Config) WorkerEventsTopic() string`（返回 `strings.TrimSpace(c.WithDefaults().EventTopicPrefix) + ".worker.events"`；零值 `Config{}` 经 `WithDefaults()` 保持向后兼容回落至 `DefaultSofa()`，故 `DefaultSofa().WorkerEventsTopic() == "sofa.worker.events"`，`DefaultNib().WorkerEventsTopic() == "nib.worker.events"`）；
     - 将 `nib/actor/registry/types.go:109` 中的 `DefaultWorkerEventsTopic` 更新为 `"nib.worker.events"`；
     - **`nib/server/host.go` 与 `nib/server/server.go` 单一主题真源传播契约**：
       - `nib/server/host.go:21-28,59`：`ActorHostConfig` 新增可选 `WorkerEventsTopic string`，`RegisterActors` 在空白时默认回落 `registry.DefaultWorkerEventsTopic`；
       - `nib/server/server.go`：`Config` 新增可选 `WorkerEventsTopic string`；实现 `func (s *Server) workerEventsTopic() string` 按严格优先级解析：`strings.TrimSpace(s.cfg.WorkerEventsTopic)` → 若 `s.cfg.ActorHost != nil` 则 `strings.TrimSpace(s.cfg.ActorHost.WorkerEventsTopic)` → `registry.DefaultWorkerEventsTopic`（若两处同时显式设置且不一致，在 `server.New` 返回校验错误防静默脑裂）；
       - `registerActorHost`（`L240-255`）自动将 `actorCfg.WorkerEventsTopic = s.workerEventsTopic()` 回填至 `ActorHostConfig`；`pubSubSubscriptions`（`L274-283`）将解析后的 `topic := s.workerEventsTopic()` **同时**传入 `sub.topic` 与 `s.hub.HandleWorkerLifecycle(topic, event.RawData)`，并将内部回调路由更新为 `"/pubsub/nib-worker-events"`；同步清理 `nib/server/ws.go:137` 过时注释；
     - **`nib/client` 多主题订阅与 `sofa` 双模式零脑裂桥接**：
       - 在 `nib/client/client.go:26-30` 为 `Client` 新增可选字段 `WorkerEventsTopics []string` 与内部辅助 `workerEventsTopics() []string`（去空白/去重，为空时默认 `[]string{TopicWorkerEvents}`）；`nib/client/task_events.go:17,26-33` 保持 `const TopicWorkerEvents = registry.DefaultWorkerEventsTopic`（`"nib.worker.events"`），并让 `WatchTaskEvents` 与 `WatchWorkerEvents` 均订阅 `c.workerEventsTopics()`；更新 `nib/client/task_events_test.go:88` 验证 `"nib.worker.events"` 默认值及多主题覆盖；
       - `internal/cli/server_cmd.go` 同步接线：嵌入式 `newEmbeddedNibServer`（`L815`）与 `registerEmbeddedNibActors`（`L1844`）显式传入 `WorkerEventsTopic: brand.DefaultSofa().WorkerEventsTopic()`；外置与混合 `nibClient` 构造点（`L770`、`L784`、`L1539`）配置 `WorkerEventsTopics: []string{registry.DefaultWorkerEventsTopic, brand.DefaultSofa().WorkerEventsTopic()}`，确保无论远端 `nib server` 发 `"nib.worker.events"` 还是 `"sofa.worker.events"` 均不会被远端 `WSHub` 过滤丢弃；
       - `internal/server/ws_hub.go`（`L267, 481, 685-686`，同步 `L682-684` 注释）与 `internal/server/ws_hub_test.go`（完整范围 **`L302-408`**，含 `L385/391/400`）改用 `brand.DefaultSofa().WorkerEventsTopic()` 保持 `sofa` 公共 WebSocket 主题恒为 `"sofa.worker.events"`；
       - `internal/server/nib_task_events.go`（**`L272, 278, 282`**）在接收远端 `nib` 帧时同时接受 `"nib.worker.events"` 与 `"sofa.worker.events"`，并在调用 `s.HandlePubSubEvent` 前统一规范化为 `brand.DefaultSofa().WorkerEventsTopic()`；更新 `internal/server/nib_task_events_test.go`（**`L1224-1284`**）覆盖双主题归一化与嵌入式 `--dev` 跳过场景。
  3. **标准化 `nib/server/blobs.go` 校验响应头**：
     - 在 `nib/server/blobs.go` `L302`（`GET`）与 `L318`（`HEAD`）同时输出规范头 `X-Nib-Sha256` 与兼容头 `X-Sofa-Sha256`（`// compat:`）；
     - 更新 `nib/server/blobs_test.go` 在 `GET`（`L136`）与 `HEAD`（`L151`）两处同时断言 `X-Nib-Sha256` 与 `X-Sofa-Sha256`。
- **严禁触碰的禁区**：
  - 严禁修改 `nib/checkpoint`（由 `281a` 处理）或删除 `nib/spec/gatekeeper.go`（随 `284` 迁出）；
  - 严禁触碰 `contracts/actors/registry_spec.go`、`nib/actor/registry/domain/scheduler.go` 或任何 TLA+ 生成文件；
  - 严禁 `nib/...` 导入 `internal/...`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/brand/config.go` | 新增 `DefaultNib()` 与 `WorkerEventsTopic()`（trim 前缀且零值经 `WithDefaults()` 兼容 `DefaultSofa`） |
| Create | `nib/brand/config_test.go` | 验证 `DefaultNib()`、`DefaultSofa()`、零值 `Config{}` 与 `WorkerEventsTopic()` |
| Modify | `nib/actor/registry/types.go` | 删除 `L118-121` 4 个 `TaskKind*` 并更新 `L416` 注释；`L109` 改 `"nib.worker.events"`；新增 `GroupID`/`SlotLabel` 及 `Effective*()` |
| Create | `nib/actor/registry/types_test.go` | 覆盖 `SlotLease`/`PendingClaim`/`*DrainReservation` JSON `omitempty`、`Effective*()` 优先级与 nil 安全 |
| Modify | `nib/actor/registry/domain/events.go` | `L117-126` `normalizeTaskKind` 保留任意非空不透明调用方字符串、空则回落 `"task"` |
| Create | `nib/actor/registry/domain/events_test.go` | 覆盖 `normalizeTaskKind` 空白、裁剪与任意不透明业务名用例 |
| Modify | `nib/actor/gen/registry/registry_test.go` | `L2444`/`L2457` 将 `TaskKindTrapPoll` 改为中性 `"probe"`（保持 `NoQueue: true`） |
| Modify | `nib/actor/gen/registry/scheduler_test.go` | `L1986` 将 `TaskKindTrapPoll` 改为中性 `"probe"`（保持 `NoQueue: true`） |
| Modify | `nib/client/client.go` | `Client` 新增 `WorkerEventsTopics []string` 与 `workerEventsTopics()` 解析辅助 |
| Modify | `nib/client/task_events.go` | `WatchTaskEvents`/`WatchWorkerEvents` 订阅 `c.workerEventsTopics()`（默认 `TopicWorkerEvents`） |
| Modify | `nib/client/task_events_test.go` | `L88` 断言 `"nib.worker.events"` 默认值，并验证自定义单/多主题覆盖 |
| Modify | `nib/server/dispatcher.go` | `L830` 将 `registry.TaskKindWorker` 替换为 `"task"` |
| Modify | `nib/server/dispatcher_test.go` | `L91`/`L269` 将 `registry.TaskKindWorker` 替换为 `"task"` |
| Modify | `nib/server/host.go` | `L21-28`/`L59` `ActorHostConfig` 新增可选 `WorkerEventsTopic` 透传至 `ProcessRegistryActor` |
| Modify | `nib/server/server.go` | `Config` 新增 `WorkerEventsTopic`、冲突校验、向 `registerActorHost` 传播，并在 `L274-283` 统一主题与 `"/pubsub/nib-worker-events"` 路由 |
| Modify | `nib/server/ws.go` | 更新 `L137` 过时 `sofa.worker.events` 注释 |
| Create | `nib/server/worker_events_topic_test.go` | 验证 `Config` 与 `ActorHostConfig` 主题传播、冲突报错与 `/pubsub/nib-worker-events` 广播 |
| Modify | `nib/server/blobs.go` | `L302`（GET）与 `L318`（HEAD）同时输出 `X-Nib-Sha256` 与 `X-Sofa-Sha256`（`// compat:`） |
| Modify | `nib/server/blobs_test.go` | `L136`（GET）与 `L151`（HEAD）同时断言 `X-Nib-Sha256` 与 `X-Sofa-Sha256` |
| Modify | `internal/cli/server_cmd.go` | `L815`/`L1844` 注入 `DefaultSofa().WorkerEventsTopic()`；`L770`/`L784`/`L1539` 为 `nibClient` 配置双主题订阅 |
| Modify | `internal/server/ws_hub.go` | `L267`/`L481`/`L685-686` 改用 `brand.DefaultSofa().WorkerEventsTopic()` 并更新 `L682-684` 注释 |
| Modify | `internal/server/ws_hub_test.go` | `L302-408`（含 `L385`/`L391`/`L400`）切换为 `brand.DefaultSofa().WorkerEventsTopic()` |
| Modify | `internal/server/nib_task_events.go` | `L272`/`L278`/`L282` 同时接收 `"nib.worker.events"` 与 `"sofa.worker.events"` 并归一化投递至 `"sofa.worker.events"` |
| Modify | `internal/server/nib_task_events_test.go` | `L1224-1284` 覆盖外置双主题归一化与嵌入式 `--dev` 跳过场景 |

---

## 3. 实施要点与验收门禁

1. **零脑裂与零 TLA+ 漂移**：`server.New` 必须拦截 `Config.WorkerEventsTopic` 与 `ActorHostConfig.WorkerEventsTopic` 同时非空且不一致的配置；外置独立 `nib server` 与 `sofa` 品牌化服务器均能无缝被 `sofa` 的 `nibClient` 订阅并归一化至 `"sofa.worker.events"`；不修改 `domain/scheduler.go`。
2. **残留审计**：完成后 `nib/actor/registry/types.go` 与 `nib/actor/registry/domain/events.go` 中 `TaskKindWorker`、`TaskKindMerge`、`TaskKindAction`、`TaskKindTrapPoll`、`"sofa.worker.events"` 命中数均为 **`0`**。
3. **验收命令**：
   - `go test -race ./nib/brand/... ./nib/actor/registry/... ./nib/actor/gen/registry/... ./nib/client/... ./nib/server/... ./internal/server/... ./internal/cli/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
