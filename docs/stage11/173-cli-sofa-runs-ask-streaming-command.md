# 分片 173：CLI `sofa runs ask` 流式旁路提问命令（`internal/cli`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [sidecar-ask-native-fork-design.md](./sidecar-ask-native-fork-design.md)（尤其 D8）。
> **前置依赖**：`172`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 在 `internal/cli/ops_cmd.go` 的 `newRunsCommand`（`runsCmd.AddCommand(...)`）中挂载 **`sofa runs ask <run_id> <node_id> [question]`**：
     - **严格参数互斥校验**：`--status`、`--close` 与位置参数 `[question]` 三者互斥；同时传入、或均未传入、或 `--status`/`--close` 搭配 `--reset`/`--role` 时，直接返回 `usageErrorf(...)`（退出码 `2`）。
     - **常规提问模式**：`sofa runs ask <run_id> <node_id> "<question>" [--role work|qc] [--reset] [--reasoning] [--json] [--timeout 5m]`
       - **无竞态 Subscribe-Before-Send 与双层信封解包**：复用既有 `dialWS` 建连控制面真实 WebSocket 路由 **`/api/v1/ws?run_id=<url.QueryEscape(run_id)>&topics=sofa.node.sidecar`**；握手成功后**先启动后台读取 goroutine 读取外层 `server.WSEvent`，当 `wsEv.Topic == daemon.SidecarEventsTopic` 时将 `wsEv.Payload` 二次反序列化为 `daemon.SidecarEvent`（`scEv`）并写入带缓冲 channel**，随后再发 `POST /api/v1/runs/{run_id}/nodes/{node_id}/sidecar-ask` 获取 `turn_id`；主循环从缓冲 channel 顺序消费并按 `scEv.TurnID == resp.TurnID` 过滤，彻底消除首包竞态；
       - **流式输出与推理静默**：默认终端模式将 `sidecar.delta`（`scEv.Text`）实时打印到 `stdout`，将 `sidecar.tool_start`/`sidecar.tool_complete` 简洁进度打印到 `stderr`，**默认静默忽略 `sidecar.reasoning_delta`**（仅在显式传 `--reasoning` 时向 `stderr` 打印推理流）；`--json` 模式将匹配 `turn_id` 的解包后 `daemon.SidecarEvent`（`scEv`）逐行输出 NDJSON 到 `stdout`；
       - **背压补齐兜底**：收到 `sidecar.turn_completed` 时，若因背压丢弃了部分 `sidecar.delta` 导致累计已打印文本短于 `scEv.Text`（完整最终 `answer`），自动补齐剩余后缀（或在未收到任何 delta 时直接打印 `scEv.Text`）；若 WS 意外断连，回退调用一次 `GET .../sidecar-ask` 核对目标 `turn_id` 终态；
       - **结构化错误码解析与标准退出码映射（复用 `ExitCode(err)`）**：在 `internal/cli/client.go` 的 `APIError` 中新增 `Code string` 字段并在 `decodeHTTPError` 中解析 `json:"code"`：
         - `0`（`ExitSuccess`）：`sidecar.turn_completed` 或 `--status`/`--close` 成功；
         - `2`（`ExitUsage`，必须经 `usageErrorf(...)` 包装 `*usageError` 并附带 `apiErr.Code`）：参数错误（`400`）、`404`（`RUN_NOT_FOUND` / `NODE_NOT_FOUND` / `SESSION_NOT_FOUND`）、`409`（`SIDECAR_BUSY` / `NODE_NOT_RUNNING`）、`422`（`UNSUPPORTED_CAPABILITY`）；
         - `124`（`ExitTimeout`，经 `*timeoutError` 包装）：超过 `--timeout`；
         - `1`（`ExitFailure`）：`sidecar.turn_failed`、`sidecar.session_closed`、`503` 或其他传输错误。
     - **状态/历史查看模式**：`sofa runs ask <run_id> <node_id> --status [--json]` → 调用 `GET .../sidecar-ask`。
     - **主动关闭/重置模式**：`sofa runs ask <run_id> <node_id> --close` → 调用 `DELETE .../sidecar-ask`。
- **严禁触碰的禁区**：
  - 严禁修改 `internal/server/**`、`internal/worker/**`、`internal/actor/**`、`web/**`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `internal/cli/runs_ask.go` | `newRunsAskCommand(opts)`、Subscribe-Before-Send 预缓冲 WS 消费、`--role`/`--reset`/`--reasoning`/`--status`/`--close`/`--json`/`--timeout`、互斥校验与 `*usageError` / `*timeoutError` 退出码映射 |
| Modify | `internal/cli/ops_cmd.go` | 在 `newRunsCommand` 中挂载 `newRunsAskCommand(opts)` |
| Modify | `internal/cli/client.go` | `APIError` 新增 `Code string`；`decodeHTTPError` 解析服务端错误响应中的 `json:"code"` |
| Create | `internal/cli/runs_ask_test.go` | 基于 `httptest` + `/api/v1/ws` mock server 的全路径测试（预缓冲零丢包、推理流默认静默与 `--reasoning`、背压 `turn_completed` 补齐、NDJSON、`--status`、`--close`、`404`/`409`/`422` 退出码 `2`、超时退出码 `124`） |

---

## 3. 核心契约与验收标准

1. **真实路由与零丢首包**：断言 WS 请求路径精确为 `/api/v1/ws?run_id=...&topics=sofa.node.sidecar`，且即便 mock server 在返回 `POST 202` 之前就推送首个 `sidecar.delta`，CLI 仍能完整输出。
2. **退出码契约**：单测通过 `ExitCode(err)` 逐一验证 `0`、`1`、`2`（含 `404`/`409`/`422`/参数冲突）、`124`。
3. **测试验证**：`gofmt` + `go vet ./...` + `go test ./internal/cli/... -count=1` + 全仓 `go test ./... -count=1` 全绿。
