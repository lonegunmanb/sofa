# 分片 171：WorkerDaemon 单旁路会话管理器、流式 PubSub 与 3 个 Dapr RPC（`internal/worker/daemon`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [sidecar-ask-native-fork-design.md](./sidecar-ask-native-fork-design.md)（尤其 D3、D4、D5、D8）。
> **前置依赖**：`170`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 定义独立 PubSub 主题常量 `SidecarEventsTopic = "sofa.node.sidecar"` 与结构化事件 DTO `SidecarEvent`（`run_id`、`node_addr`、`epoch`、`sidecar_session_id`、`source_role`、`source_session_id`、`turn_id`、`kind`、`text`、`tool_call_id`、`tool_name`、`error`、`timestamp`）：
     - `kind` 枚举：`sidecar.turn_started`、`sidecar.delta`、`sidecar.reasoning_delta`、`sidecar.tool_start`、`sidecar.tool_complete`、`sidecar.turn_completed`、`sidecar.turn_failed`、`sidecar.session_closed`；
     - 所有 `text` / `error` 在入内存与发布 PubSub 前均经过 `redact.Redactor` 脱敏。
  2. 新增 **`SidecarManager`**（归属 `WorkerDaemon`，按 `(run_id, node_addr, epoch)` 索引）：
     - **每节点单旁路会话**：同一 `(run_id, node_addr, epoch)` 至多维护 1 个活跃 `SidecarSession`；
     - **串行防重入**：正在执行 `RunTurn` 时收到新提问立即返回 `ErrSidecarBusy`；
     - **切角色与重置**：目标 `session_role` 与当前旁路会话源角色不同，或请求携带 `reset: true` 时，先安全 `Close` 旧会话并清空内存历史，再按新目标重新 fork；
     - **异步执行**：`Ask(...)` 完成状态校验、能力校验与（必要时的）fork 握手后，在后台 goroutine 跑 `RunTurn` 并**立即返回** `{turn_id, sidecar_session_id, source_role, source_session_id}`；
     - **内存历史**：保留当前活跃旁路会话的 `[]SidecarTurnRecord`（含 `turn_id`、`question`、`status`、`answer`、`tool_events`、`error`、`started_at`、`completed_at`），供 `Get(...)` 返回；
     - **自动回收**：空闲计时器（默认 `10m`，可注入测试时钟/短超时）到期自动 `Close` 并发布 `sidecar.session_closed`；主节点 Epoch 结束或 `WorkerDaemon` 关闭时强制调用 `CleanupNode(runID, nodeAddr, epoch)` 清理。
  3. 在 `WorkerDaemon` 注册 3 个 Dapr Service Invocation 处理器：
     - `sidecar_ask` → `SidecarAskRequest` / `SidecarAskResponse`
     - `sidecar_get` → `SidecarGetRequest` / `SidecarGetResponse`
     - `sidecar_reset` → `SidecarResetRequest` / `SidecarResetResponse`
  4. 同步扩展控制面调用侧接口（如 `WorkerDispatcher` / Dapr client 封装）以支持调用上述 3 个 RPC。
- **严禁触碰的禁区**：
  - 严禁向 `nodeLogPipeline`、BlobStore 主日志、`sofa.events` 或 `NodeActor` 写入任何旁路事件；
  - 严禁修改 `internal/actor/**`、`internal/server/**`（留给 `172`）、`internal/cli/**`、`internal/mcpserver/**`、`web/**`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `internal/worker/daemon/sidecar_types.go` | `SidecarEventsTopic`、`SidecarEvent`、`SidecarTurnRecord`、3 组 RPC Request/Response DTO 与结构化错误码常量（`NODE_NOT_RUNNING`、`SESSION_NOT_FOUND`、`UNSUPPORTED_CAPABILITY`、`SIDECAR_BUSY`） |
| Create | `internal/worker/daemon/sidecar_manager.go` | `SidecarManager`（单会话约束、串行锁、异步 `RunTurn`、脱敏、PubSub 发布、内存历史、空闲回收、`CleanupNode`） |
| Modify | `internal/worker/daemon/daemon.go` | `nodeTask` 挂接 `LiveSessionRegistry`；注册 `sidecar_ask` / `sidecar_get` / `sidecar_reset` 处理器；节点退出/abort/daemon 停止时调用 `SidecarManager.CleanupNode` |
| Modify | `internal/worker/daemon/dispatcher.go`（或现有 `WorkerDispatcher` 所在文件） | 增加 `SidecarAsk` / `SidecarGet` / `SidecarReset` 接口与 Dapr invocation 实现 |
| Create | `internal/worker/daemon/sidecar_manager_test.go` | 覆盖全部关键路径的 Tier 1 单测（见 §3） |

---

## 3. 必测场景与验收标准

1. **单会话 + 多轮追问**：第 1 次提问触发 1 次 `Open(ForkFromSessionID)`；第 2 次同角色提问复用同一个 `SidecarSession`，`Get` 返回 2 条完整 turn 记录。
2. **串行防重入**：Turn 1 阻塞中并发发第 2 次 `Ask` → 立即返回 `SIDECAR_BUSY`，不启动新会话。
3. **切角色 / `reset: true`**：先关闭旧会话并发布 `sidecar.session_closed`，再从新角色重新 fork，活跃会话数始终 `<= 1`。
4. **空闲超时与 Epoch 结束回收**：空闲到期自动 `Close`；节点退出时 `CleanupNode` 立即取消在途 turn 并 `Close` 容器。
5. **脱敏与零主线污染**：旁路输出中的密钥被 `Redactor` 脱敏；断言 `EventsTopic`（`sofa.events`）收到 0 条旁路事件，所有旁路事件只发往 `sofa.node.sidecar`。
6. **测试验证**：`gofmt` + `go vet ./...` + `go test ./internal/worker/... -count=1` + 全仓 `go test ./... -count=1` 全绿。
