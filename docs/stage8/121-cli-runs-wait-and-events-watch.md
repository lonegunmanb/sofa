# 分片 121：CLI `sofa runs wait` 与 `sofa events watch` 管道事件命令

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [mcp-and-sep3415-events-design.md](./mcp-and-sep3415-events-design.md) §5。

## 1. 目标与边界

复用分片 `118` 的 `/mcp` `SEP-3415`（`events/stream` + `events/poll`）与分片 `115b` 的 `Cache-Control: no-cache` 直通快照，交付面向 Unix/PowerShell 管道的零竞态阻塞等待命令 `sofa runs wait` 与通用事件流命令 `sofa events watch`：

1. **退出码扩展与防重复打印机制（`internal/cli/command.go`）**：
   - 新增常量 `ExitTimeout = 124`，定义专用错误类型 `type timeoutError struct { err error }` 并在 `ExitCode(err)` 中映射为 `ExitTimeout`（保持 `SIGINT` `context.Canceled -> ExitInterrupt = 130` 优先级不变）；
   - 新增常量 `ExitWaitingHuman = 3` 与专用错误类型 `waitingHumanError`（issue #24）：Run 停在人工决策上时，结算后的快照已写入 `stdout`，退出码 `3` 只表达“需要人介入”，与成功 `0`、失败 `1`、用法错误 `2`、超时 `124`、中断 `130` 全部区分；`cli.Run` 对该哨兵错误**不得**再向 `stderr` 打印 `error:` 行；
   - 遵循 `cli.Run`（`command.go:99-110`）统一将非 nil `err` 写入 `stderr` 的约定：命令内部切勿在打印错误后再返回同文 `err` 造成 `stderr` 双重输出。
2. **`sofa runs wait [run_id]`（线性化 Subscribe-Before-Snapshot 与语义退出码）**：
   - 挂载于 `sofa runs` 下（`ops_cmd.go`），复用 `bindClientFlags`（`--server` / `SOFA_SERVER_ADDR`、`--token` / `SOFA_API_TOKEN`），支持 `<run_id>` 位置参数或省略/传 `-` 时从非空管道 `stdin` 读取首行 `run_id`（兼容纯文本 ID 或 `{"run_id": "..."}` JSON）；
   - 支持 `--output json|outputs`（默认 `json`）、`--reveal-sensitive`（仅透传给人类本机直调的 REST 快照 `?reveal_sensitive=true`）、`--timeout <duration>` 与 `--ignore-waiting-human`（默认 `false`，见下）；
   - **`WAITING_HUMAN` 立即结算（issue #24）**：Run 停在人工决策上不再无限阻塞。启动快照即为 `WAITING_HUMAN`（此时不建流）、`sofa.run.state_changed` 事件携带 `status: "WAITING_HUMAN"`、`sofa.decision.requested` 事件（携带 `run_id`；卡片本身不作为权威状态，必须复核 Run 快照）、或心跳/截断/轮询回退触发的复核快照发现 `WAITING_HUMAN` 时，均先向 `stdout` 写入结算后的单行 JSON，再以 `ExitWaitingHuman = 3` 返回且不写 `stderr`；为消除两类事件（Run 投影与决策卡片）的到达顺序不确定，等待改用 `sofa.control.event` 聚合订阅并以 `event_names: ["sofa.run.state_changed", "sofa.decision.requested"]` 过滤，保持单一连续 `cursor`；
   - `--ignore-waiting-human` 为 `true` 时忽略上述全部 `WAITING_HUMAN` 结算点（决策卡片事件也不再触发复核），继续等到 `SUCCEEDED` / `FAILED` / `DELETED` 或 `--timeout` 到期，与旧行为一致；
   - **四步无竞态协议**：
     1. 调用 `/mcp` `events/poll`（`name: "sofa.control.event"`, `arguments: {"run_id": runID, "event_names": ["sofa.run.state_changed", "sofa.decision.requested"]}`, `cursor: null`）获取当前尾部 `cursor`；
     2. 携带 `Cache-Control: no-cache` 请求 `GET /api/v1/runs/{run_id}`：若返回 `404` 说明启动时 `run_id` 不存在，不写 `stdout` 直接返回错误（退出码 `1`）；若已处于终态（`SUCCEEDED` / `FAILED` / `DELETED`）或 `WAITING_HUMAN`，无需建流直接进入结算；
     3. 否则从步骤 1 的 `cursor` 启动 `events/stream`（断线或流不可用时自动携最新 `cursor` 重连或回退 `events/poll`；每收到心跳或 `truncated: true` 时做一次 `no-cache` 状态复核）；
     4. 观测到终态（或等待中途复核返回 `404` 视同已被 `DeleteRun` 清理）后，拉取最终 `no-cache` 快照（中途被删 `404` 时输出 `{"run_id": runID, "status": "DELETED"}` 或 `{}` outputs）：向 `stdout` 写入单行紧凑 JSON 并换行，`SUCCEEDED` 返回 `nil`（退出码 `0`），`FAILED` / `DELETED` 返回错误交由 `cli.Run` 写 `stderr`（退出码 `1`），`WAITING_HUMAN` 返回 `&waitingHumanError{...}`（退出码 `3`，不写 `stderr`），超时返回 `&timeoutError{...}`（退出码 `124`）。
3. **`sofa events watch`（基于 `sofa.control.event` 的单游标 NDJSON 流与 `--once` 触发器）**：
   - 在 `command.go` 挂载顶层 `sofa events`（含 `watch` 子命令），复用 `bindClientFlags`；
   - 支持标志：`--event`（逗号分隔或多次指定，启动前严格校验属于 6 类细粒度事件或 `sofa.control.event`，非法名称立即返回 `&usageError{...}` 退出码 `2`）、`--namespace`、`--run`、`--target-state`、`--cursor <v1:...>`、`--once`（等价 `--count 1`）、`--count <N>`、`--timeout <duration>`；
   - **单流单游标映射**：当 `--event` 仅指定单个细粒度事件（且不含 `--target-state` 跨类组合）时直接订阅该 `name`；当默认不传 `--event`（监听全量）或指定多个事件名时，订阅 `118` 的标准聚合事件 **`sofa.control.event`**（传入 `event_names` 过滤数组），从而以单一 `events/stream` 请求维护单一连续 `cursor`；
   - 每收到一条匹配事件立即向 `stdout` 刷出一行紧凑 JSON `{eventId, name, timestamp, cursor, data}`；达到 `--once` / `--count` 条数立即返回 `nil`（退出码 `0`），超时未达条数返回 `&timeoutError{...}`（退出码 `124`）。

**前置依赖**：`118`。

---

## 2. 涉及包与文件清单（3 个生产文件 + 1 个测试文件）

| 层级 | 文件路径 | 操作类型 | 核心职责 |
| :--- | :--- | :--- | :--- |
| CLI 事件流客户端与命令 | `internal/cli/events_cmd.go` | Create | 共享 `SEP-3415` `stream -> poll` 续传客户端、`sofa events watch` 与 `runRunsWait` 实现 |
| 命令树挂载与退出码 | `internal/cli/ops_cmd.go`、`internal/cli/command.go` | Modify | 挂载 `sofa runs wait` 与顶层 `sofa events`；新增 `ExitTimeout = 124` 与 `timeoutError` 映射 |
| 单元测试 | `internal/cli/events_cmd_test.go` | Create | 覆盖预完结 `no-cache` 穿透、`stdin` 串联、启动 `404` vs 中途删 `404`、断线 `cursor` 补发、`0`/`1`/`2`/`124` 退出码及 `stderr` 单次打印 |

---

## 3. 强制实现不变量（NON-NEGOTIABLE）

1. **`stdout` 严格单行/逐行纯 JSON**：任何连接重试、回退轮询或终态失败原因禁止写入 `stdout`，确保任何条件下管道下游 `| jq` 解析不报错。
2. **强制携带 `Cache-Control: no-cache`**：`sofa runs wait` 的首尾快照查询必须携带 `Cache-Control: no-cache`，防止命中 `CachingBackend` 2 秒活跃缓存造成死等或漏读最终 `Outputs`。
3. **启动前静态校验事件名**：拼写错误的 `--event` 必须在发起网络请求前立即返回退出码 `2`。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`TestCLIRunsWait_NoCacheLinearizabilityStdinAndDeletedSemantics`**：
   - 在 `CachingBackend` 仍缓存旧 `RUNNING`、底层 `RunActor` 刚变为 `SUCCEEDED` 的瞬间执行 `echo '{"run_id":"r1"}' | sofa runs wait --output outputs`，断言借 `no-cache` 立即穿透返回退出码 `0` 且 `stdout` 为单行 `outputs` JSON；
   - 验证不存在的 `run_id` 启动即返退出码 `1` 且 `stdout` 为空；等待中途被 `DeleteRun` 清理后返回退出码 `1` 且 `stderr` 错误仅打印一次。
2. **`TestCLIRunsWait_DisconnectRecoversViaCursorAndTimeoutReturns124`**：模拟流中途被服务端掐断并在断连窗口内完结，验证客户端携上次 `cursor` 重连补收到终态事件返回 `0`；验证 `--timeout 40ms` 未完结准时返回退出码 `124`。
3. **`TestCLIEventsWatch_UmbrellaCursorOnceOnFailureAndInvalidEventExit2`**：验证 `sofa events watch --event sofa.run.state_changed --target-state FAILED --once` 在 Run 失败时向 `stdout` 输出单行含 `cursor` 的事件 JSON 并返回退出码 **`0`**；传入 `--event sofa.bad.name` 立即返回退出码 **`2`**。
