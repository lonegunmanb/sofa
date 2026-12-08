# 分片 149：SEP-3415 事件目录扩展（四类 Worker 生命周期事件）与 WebSocket `sofa.worker.events` 实时桥接

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [worker-taints-tolerations-and-lifecycle-events-design.md](./worker-taints-tolerations-and-lifecycle-events-design.md) §2.5。
> **前置依赖**：`145`（`ProcessRegistryActor` 向 `sofa.worker.events` 主题发布 `WorkerLifecycleEvent`）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：在**零修改 `MCPEventJournalActor`（`internal/actor/mcpjournal`）**的前提下，把 `ProcessRegistryActor` 发布的 `sofa.worker.events` 完整接入 `sofa` 控制面双事件通道（WebSocket `/api/v1/ws` + SEP-3415 `/mcp` 事件引擎）：
  1. **SEP-3415 事件目录扩展（`internal/mcpserver/{event_ingestor,events_rpc}.go`）**：
     - 新增 4 个事件名常量并注册进 `eventsCatalog()`（使 `events/list` 返回 `10 + 1` 目录，全部声明 `"delivery": ["poll", "push", "webhook"]`，并自动纳入聚合流 `sofa.control.event`）：
       1. `EventWorkerTaskStarted = "sofa.worker.task_started"`：`inputSchema` 支持 `process_id` (`string`)、`run_id` (`string`)、`task_kinds` (`string[]`)、`tainted_only` (`boolean`)；
       2. `EventWorkerDrained = "sofa.worker.drained"`：`inputSchema` 支持 `process_id` (`string`)、`reasons` (`string[]`)、`tainted_only` (`boolean`)；
       3. `EventWorkerTaintsCleared = "sofa.worker.taints_cleared"`：`inputSchema` 支持 `process_id` (`string`)；
       4. `EventWorkerLivenessChanged = "sofa.worker.liveness_changed"`：`inputSchema` 支持 `process_id` (`string`)、`target_statuses` (`string[]`)；
     - `EventControlAggregate`（`sofa.control.event`）的 `inputSchema` 同步增加可选过滤参数 `process_id` (`string`) 与 `tainted_only` (`boolean`)，使单游标多事件订阅（如分片 `150` 的 `wait-idle` 同时监听 `drained` + `taints_cleared` + `liveness_changed`）可以直接在服务端按 `process_id` 精确过滤（注：`taints_cleared` 载荷显式包含 `"taints": []` 与 `"tainted": false`；开启 `tainted_only: true` 时严格仅匹配 `data.tainted == true` 的事件，因此 `wait-idle` 订阅 `sofa.control.event` 时**只传 `process_id` 而不传 `tainted_only: true`**，以免滤掉 `taints_cleared`）；
     - **修复 `ObserveCapacity` 被污点节点致盲漏洞（`event_ingestor.go:527-545`）**：`ProcessObservation` 新增 `Taints []string`（由 `capacityFromRegistry` 填充）；`ObserveCapacity` 累加通用 `freeSlots` 时**仅统计无污点（`len(proc.Taints) == 0`）的 `HEALTHY` 节点空闲槽位**，确保当集群仅剩空闲维护态污点机器而普通无容忍任务阻塞在 `PendingQueue` 时，仍能准确触发 `sofa.cluster.capacity_alert(queue_blocked)` 告警！
     - 在 `EventIngestor` 新增 `ObserveWorkerEvent(ctx context.Context, ev registry.WorkerLifecycleEvent) error`：
       - 将 `WorkerEventTaskStarted` / `WorkerEventDrained` / `WorkerEventTaintsCleared` / `WorkerEventLivenessChanged` 映射为对应 SEP-3415 事件名与确定性幂等 `EventID`（`evt_wtask_<pid>_<seq>`、`evt_wdrain_<pid>_<seq>`、`evt_wtclear_<pid>_<seq>`、`evt_wlive_<pid>_<seq>`），写入 `MCPEventJournalActor` 并同步刷新进程内只读镜像（`MCPWebhookDispatcher` 已内置 `250ms` 独立轮询协程自动投递新序号事件，**无需修改 `webhook_dispatcher.go`**）。
  2. **Server Dapr PubSub 订阅与 WebSocket 扇出（`internal/server/ws_hub.go`、`internal/cli/server_cmd.go`）**：
     - `registerPubSubHandlers` 新增订阅 `{topic: registry.DefaultWorkerEventsTopic, route: "/pubsub/sofa-worker-events"}`；
     - `Server.HandlePubSubEvent`：
       - `WSHub` 向订阅了 `"sofa.worker.events"`（或全主题）的 `/api/v1/ws` 客户端实时推送 `WSEvent{Topic: "sofa.worker.events", Type: ev.Kind, RunID: ev.RunID, NodeAddr: ev.NodeAddr, Timestamp: ev.Timestamp, Payload: raw}`（边界约定：带 `?run_id=<id>` 的单 Run 连接按 `WSHub.Publish` 既有规则仅接收 `ev.RunID == <id>` 的 `task_started` 帧，不带 `run_id` 的集群级 `drained`/`taints_cleared`/`liveness_changed` 仅向未限定 `run_id` 的全局连接推送）；
       - `observeForEvents` 新增 `case registry.DefaultWorkerEventsTopic:` 解码 `registry.WorkerLifecycleEvent` 并调用 `s.mcpEvents.ObserveWorkerEvent(ctx, ev)`；
     - 在 `internal/cli/server_cmd.go` 构建线上生成版 `ProcessRegistryActor`（`internal/actor/gen/registry`，import 别名 `genregistry`）时，将与 `RunActor` 相同的 Dapr/内存 `EventPublisher` 注入 `genregistry.Options.EventPublisher`（及测试宿主 `server_integration_test.go`），完成单机 `--dev` 与分布式 `daprd` 100% 同构闭环！
- **严禁触碰的禁区**：
  - **严禁**修改 `internal/actor/mcpjournal/*`！
  - **严禁**将 Worker 生命周期事件标为 `isDroppableStreamingFrame`（它们是低频高价值控制面状态事件，绝不可在背压下静默丢弃）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/mcpserver/event_ingestor.go`、`events_rpc.go` | 4 个事件常量、`ObserveWorkerEvent`、`matchesEventFilter`（新增 `process_id`/`task_kinds`/`reasons`/`tainted_only`/`target_statuses` 过滤）、`eventsCatalog()` 扩展 |
| Modify | `internal/mcpserver/event_ingestor_internal_test.go`、`sep3415_events_test.go`、`webhook_test.go` | 更新原事件目录条数断言（由 `7` 更新为 `11`），新增 4 类 Worker 事件的 `poll` / `stream` / `webhook` / `sofa.control.event` 过滤与幂等去重单测 |
| Modify | `internal/server/ws_hub.go`、`ws_hub_test.go`、`mcp_event_observation_test.go` | 订阅 `/pubsub/sofa-worker-events`、WebSocket `?topics=sofa.worker.events` 扇出与 `observeForEvents` 联动测试 |
| Modify | `internal/cli/server_cmd.go` | 将 `EventPublisher` 注入线上生成版 `genregistry.NewProcessRegistryActor(genregistry.Options{..., EventPublisher: ...})` |

---

## 3. 保姆级 TDD 执行步骤

### Step 1（Red）：先写失败单测（注意同步更新既有目录长度断言）

1. 先用 `Select-String -Path "internal\mcpserver\*_test.go" -Pattern "events/list","Len\(.*7"` 检查既有对 `events/list` 返回 `7` 个描述符的固定长度断言，将其更新为 `11`，并新增对 4 个新描述符 Schema 的断言。
2. 在 `internal/mcpserver/sep3415_events_test.go` 新增端到端用例：
   - 依次调用 `ingestor.ObserveWorkerEvent` 喂入 `task_started`（`w1`, `tainted: false`）、`drained`（`w1`, `reason: "tainted_while_idle"`, `tainted: true`）、`drained`（`w2`, `reason: "tasks_completed"`, `tainted: false`）、`taints_cleared`（`w1`）、`liveness_changed`（`w1`, `status: "DEAD"`）；
   - 验证 `events/poll` 订阅 `sofa.worker.drained` + `{"tainted_only": true}` **仅命中 `w1` 的排干事件**（过滤掉未打污点的 `w2` 自然空闲事件！）；
   - 验证 `events/stream` 订阅 `sofa.control.event` + `{"process_id": "w1", "event_names": ["sofa.worker.drained", "sofa.worker.taints_cleared", "sofa.worker.liveness_changed"]}` 按严格因果顺序流式收到 `w1` 的 3 条事件且每帧携带推进后的 `cursor`；
   - 验证重复喂入相同 `(ProcessID, Seq)` 的事件被 `MCPEventJournalActor` 幂等去重，游标与镜像长度不重复增长；
   - 验证 `ObserveCapacity`：当集群仅有 1 台 16 槽位空闲污点机器（`Taints: ["maint"]`）且 `PendingQueueDepth == 2` 时，`freeSlots == 0`，正常产出 `queue_blocked` 容量告警！
3. 在 `internal/server/ws_hub_test.go` 验证全局 `/api/v1/ws?topics=sofa.worker.events` 实时收到 `Type == "drained"` 的 WebSocket 帧，而 `?topics=sofa-events` 或限定了 `?run_id=run-1` 的连接不会混入无 `run_id` 的 `drained` 帧。

运行红灯验证：
```powershell
go test ./internal/mcpserver/... ./internal/server/... -count=1
```

---

### Step 2（Green）：实现 `ObserveWorkerEvent`、`matchesEventFilter` 与 `Server` 总线桥接

- 在 `matchesEventFilter` 中补齐 `process_id` 过滤（`firstNonEmpty(asString(data["process_id"])) == value`）与布尔参数辅助函数 `boolArg(args map[string]any, key string) (bool, bool)`：当 `tainted_only == true` 时，严格要求 `asBool(data["tainted"]) == true`（当 `tainted_only == false` 或未传时不作限制）。
- `MCPWebhookDispatcher` 自带每订阅 `250ms` 轮询循环消费 `EventIngestor` 账本，无需修改 `webhook_dispatcher.go`，仅在 `webhook_test.go` 验证订阅 `sofa.worker.drained` 的 Webhook 能自动收到签名回调即可。

---

### Step 3（Verify）：全套验收命令

```powershell
gofmt -s -w internal/mcpserver internal/server internal/cli
go vet ./...
go test ./... -count=1
```
