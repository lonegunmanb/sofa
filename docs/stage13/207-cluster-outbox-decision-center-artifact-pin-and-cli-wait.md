# 分片 207：集群消息 Outbox/Inbox、通用 Decision Center、`ArtifactPin` 与确认式 CLI Wait

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 F（异构插件 `ProcessExecutor`、Outbox/决策、纯资源调度与 UDS 网关）
> **前置依赖**：`206`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  重构并补全 `nib` 集群态消息可靠性、通用人机决策与制品托管生命周期底座：
  1. **集群态 Redis Streams Pub/Sub + 写前预挂 Reminder Outbox / 幂等 Inbox**：
     - 集群态启用 `pubsub.redis`（Redis Streams）；
     - 校验并强化 Actor Outbox（写前预挂持久 Reminder、容量上限 `MaxPendingOutboxEvents = 1024`、`ErrOutboxBackpressure`、独立 `EventID` 禁止合并、Turn 锁内空队列同步 `UnregisterReminder`）与消费端幂等 Inbox 去重；
  2. **无空 Task 的通用 Decision Center**：
     - 按 `OwnerRef` 路由人机提问与回答，既支持关联活跃 `TaskActor` 的决策（回答后严格驱动 Task 从 `WAITING_HUMAN` 转入静止态 `DECISION_ANSWERED`，绝不自动入队，等待上层带 `(ControlVersion, DecisionID)` 显式 `ResumeTask`），也支持不创建空 Task 的纯控制面 Human Trap 决策；
  3. **`ArtifactPin` 完整生命周期与 GC 协作**：
     - 在 `nib/artifact` 与 `nib/blob` 落地完整的 `ArtifactPin` 挂载、查询、解锁与 GC 保护（区分系统托管锁 `Holder = "nib.terminal:" + TaskID` 与上层自有业务 Pin，确保任何被 Pin 引用的制品不会被 GC 清扫）；
  4. **服务端确认式 CLI Wait**：
     - 在 `nib/client` 与 `cmd/nib` 实现断线重连不丢终态的服务端确认式 `wait`（基于 `TerminalReceipt` 与事件流 Subscribe-Before-Snapshot，断线重连后精准读回终态）。
- **严禁触碰的禁区**：
  - 严禁违背铁律 7（`RegisterReminder` 失败提交状态，或在锁外/异步 goroutine 中注销 Reminder）；
  - 严禁让 Decision Center 在收到回答后直接将 Task 自动重新入队（铁律 8）；
  - 严禁在 `nib/` 引入任何 `sofa/internal` 或 HCL/`cty` 依赖。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify/Create | `nib/actorrt/*.go`、`nib/actor/relay/*.go`、`nib/daprhost/*.go` | 集群态 `pubsub.redis` 装配、写前预挂 Outbox 与幂等 Inbox 消费封装 |
| Create/Modify | `nib/server/decisions.go`、`nib/actor/task/*.go` | 无空 Task 通用 Decision Center（按 `OwnerRef` 路由）与 `DECISION_ANSWERED` 双键流转对接 |
| Create/Modify | `nib/artifact/pin.go`、`nib/blob/gc*.go` | `ArtifactPin` 完整生命周期管理与 GC 保护门禁 |
| Modify | `nib/client/*.go`、`cmd/nib/*.go` | 服务端确认式 `wait` 与断线重连恢复 |
| Modify | `tests/chaos/pending_scenarios_test.go` | 将 Outbox 首次崩溃恢复与 `toxi_redis` 闪断混沌用例转绿并移入通过集 |

---

## 3. 核心契约与验收标准

1. Outbox 首次 `SaveState` 后崩溃恢复测试、`toxi_redis` 闪断重连混沌用例与 CLI `wait` 断线重连测试 100% 转绿。
2. Decision Center 在人类回答后仅驱动关联 Task 进入 `DECISION_ANSWERED`，且支持无关联 Task 的纯控制面 Human Trap 决策。
3. 持有任意活跃 `ArtifactPin`（含 `nib.terminal:<TaskID>` 或上层自有 Pin）的制品在 GC 运行时 100% 不被误删。
4. 门禁验收：`go run ./cmd/nibboundary ./nib/...` 与 `go run scripts/check-go-quality.go` 全绿。
