# 分片 173：CLI `sofa runs ask` 流式旁路提问命令（`internal/cli`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [sidecar-ask-native-fork-design.md](./sidecar-ask-native-fork-design.md)（尤其 D8）。
> **前置依赖**：`172`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 在 `sofa runs` 子命令组下新增 **`sofa runs ask <run_id> <node_id> [question]`**：
     - 常规提问模式：`sofa runs ask <run_id> <node_id> "<question>" [--role work|qc] [--reset] [--json] [--timeout 5m]`
       - **Subscribe-Before-Send**：先建立 WebSocket 连接到 `/api/v1/runs/{run_id}/ws?topics=sofa.node.sidecar`（复用现有 CLI WS 鉴权与重连工具），连接就绪后再发 `POST /api/v1/runs/{run_id}/nodes/{node_id}/sidecar-ask`；
       - 按 `turn_id` 过滤事件流：默认模式实时将 `sidecar.delta` 流式打印到 `stdout`，只读工具起止（`sidecar.tool_start` / `sidecar.tool_complete`）打印简洁进度到 `stderr`；`--json` 模式每条事件原样输出一行 NDJSON；
       - 收到 `sidecar.turn_completed` 以退出码 `0` 退出；收到 `sidecar.turn_failed` / `sidecar.session_closed` 输出错误并以退出码 `1` 退出；超时以退出码 `124` 退出；
       - 遇 `422 UNSUPPORTED_CAPABILITY` 或 `409 SIDECAR_BUSY` / `NODE_NOT_RUNNING` 打印清晰原因并以退出码 `2` 退出。
     - 状态/历史查看模式：`sofa runs ask <run_id> <node_id> --status [--json]` → 调用 `GET .../sidecar-ask`，展示各角色是否支持 fork、当前旁路会话状态与历史问答。
     - 主动关闭/重置模式：`sofa runs ask <run_id> <node_id> --close` → 调用 `DELETE .../sidecar-ask` 回收当前旁路会话。
- **严禁触碰的禁区**：
  - 严禁修改 `internal/server/**`、`internal/worker/**`、`internal/actor/**`、`web/**`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `internal/cli/runs_ask.go` | `sofa runs ask` Cobra 命令、Subscribe-Before-Send WS 流消费、`--role`/`--reset`/`--status`/`--close`/`--json`/`--timeout` 与退出码处理 |
| Modify | `internal/cli/runs.go`（或 `runs` 子命令注册文件） | 挂载 `newRunsAskCmd()` |
| Create | `internal/cli/runs_ask_test.go` | 基于 `httptest` + WS mock server 的全路径测试（流式输出、NDJSON、`--status`、`--close`、`422`/`409` 退出码 `2`、超时退出码 `124`） |

---

## 3. 核心契约与验收标准

1. **零丢首包**：测试验证 WS 订阅确认先于 `POST .../sidecar-ask` 发出，首个 `sidecar.delta` 不丢失；若在 WS 收到完成前断连，回退调用一次 `GET .../sidecar-ask` 核对目标 `turn_id` 终态。
2. **退出码契约**：`0`（成功）、`1`（执行/传输失败）、`2`（能力不支持 / 节点未运行 / 旁路繁忙 / 参数错误）、`124`（超时）。
3. **测试验证**：`gofmt` + `go vet ./...` + `go test ./internal/cli/... -count=1` + 全仓 `go test ./... -count=1` 全绿。
