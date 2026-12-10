# 分片 168：Harness Proto 扩展、`internal/harness/runtime` Fork 契约与 `copilot`/`agy` 显式拒绝

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [sidecar-ask-native-fork-design.md](./sidecar-ask-native-fork-design.md)（尤其 D1）。
> **前置依赖**：无。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 在 `proto/sofa/harness/v1/harness.proto` 中新增：
     - `GetCapabilitiesResponse.supports_session_fork = 9`（`bool`）；
     - `OpenSessionRequest.fork_from_session_id = 20`（`string`）；
  2. 重新生成 Go（`pkg/harnessplugin/v1/*.pb.go`）与 Python（`plugins/sofa-harness-agy`、`plugins/sofa-harness-claude` 内置 `harness_pb2*.py`）绑定代码；
  3. 扩展 `internal/harness/runtime`：`Capabilities.SupportsSessionFork`、`SessionConfig.ForkFromSessionID`、互斥校验（`ResumeSessionID` 与 `ForkFromSessionID` 同时非空必须拒绝）及 `OpenSession` 透传；
  4. `sofa-harness-copilot` 与 `sofa-harness-agy` 显式上报 `supports_session_fork = false`，收到非空 `fork_from_session_id` 时返回 `ERROR_CATEGORY_UNSUPPORTED_CAPABILITY`（`http_status_code = 422`）；
  5. 同步更新 `docs/harness-plugin-contract.md`。
- **严禁触碰的禁区**：
  - 严禁在本片实现 `claude` / `codex` 的真实 fork 逻辑（留给 `169`）；
  - 严禁修改 `internal/worker/**`、`internal/actor/**`、`internal/server/**`、`web/**`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `proto/sofa/harness/v1/harness.proto` | `GetCapabilitiesResponse` 字段 9、`OpenSessionRequest` 字段 20 |
| Modify | `pkg/harnessplugin/v1/harness.pb.go` | 重新生成的 Go Protobuf 代码 |
| Modify | `plugins/sofa-harness-agy/src/sofa_harness_agy/proto/sofa/harness/v1/harness_pb2.py` | 重新生成的 Python Protobuf 代码（含 `.pyi` 如有） |
| Modify | `plugins/sofa-harness-claude/src/sofa_harness_claude/proto/sofa/harness/v1/harness_pb2.py` | 重新生成的 Python Protobuf 代码（含 `.pyi` 如有） |
| Modify | `internal/harness/runtime/types.go` | `Capabilities.SupportsSessionFork`、`SessionConfig.ForkFromSessionID` |
| Modify | `internal/harness/runtime/client.go` | `Capabilities()` 映射；`Open()` 校验 `ResumeSessionID` 与 `ForkFromSessionID` 互斥并写入请求 |
| Modify | `plugins/sofa-harness-copilot/internal/server/server.go` | `GetCapabilities` 返回 `SupportsSessionFork: false`；`OpenSession` 遇非空 `ForkFromSessionId` 返回 `ERROR_CATEGORY_UNSUPPORTED_CAPABILITY` |
| Modify | `plugins/sofa-harness-agy/src/sofa_harness_agy/servicer.py` | `GetCapabilities` 返回 `supports_session_fork=False`；`OpenSession` 遇非空 `fork_from_session_id` 返回 `ERROR_CATEGORY_UNSUPPORTED_CAPABILITY` |
| Modify | `docs/harness-plugin-contract.md` | 同步新增字段与互斥语义 |
| Modify / Create | `internal/harness/runtime/*_test.go`、`plugins/sofa-harness-copilot/internal/server/server_test.go`、`plugins/sofa-harness-agy/tests/test_servicer.py` | 补齐互斥校验、能力位透传与不支持报错单测 |

---

## 3. 核心契约与验收标准

1. **字段编号与语义冻结**：
   ```protobuf
   message GetCapabilitiesResponse {
     // ... 1..8 unchanged ...
     bool supports_session_fork = 9;
   }
   message OpenSessionRequest {
     // ... 1..19 unchanged ...
     string fork_from_session_id = 20; // Mutually exclusive with resume_session_id
   }
   ```
2. **互斥校验**：`internal/harness/runtime.Client.Open` 在发 RPC 前检查：若 `strings.TrimSpace(cfg.ResumeSessionID) != "" && strings.TrimSpace(cfg.ForkFromSessionID) != ""`，直接返回明确错误（不发网络请求）。
3. **不支持错误映射**：`copilot` 与 `agy` 收到非空 `fork_from_session_id` 时返回 `ErrorDetail{Category: ERROR_CATEGORY_UNSUPPORTED_CAPABILITY, HttpStatusCode: 422, Message: "<harness> harness does not support native session fork"}`，绝不创建新 session。
4. **结构化错误码无损保留**：`internal/harness/runtime/client.go` 在 `Open` 收到非空 `resp.Error` 时构造的 `*PluginError` 必须完整保留 `Category`（包含 `ERROR_CATEGORY_UNSUPPORTED_CAPABILITY` 与 `ERROR_CATEGORY_SESSION_NOT_FOUND`）及 `HttpStatusCode`，并导出辅助判定函数 `IsUnsupportedCapability(err error) bool` 与 `IsSessionNotFound(err error) bool`，供 `170`/`171` 精确映射为 HTTP `422` 与 `404` 而无需字符串匹配。
5. **测试验证**：
   - `gofmt -l .`、`go vet ./...`、`go test ./internal/harness/... ./pkg/harnessplugin/...` 全绿；
   - `cd plugins/sofa-harness-copilot && go test ./... -count=1` 全绿；
   - `cd plugins/sofa-harness-agy && uv run pytest` 全绿；
   - `go test ./... -count=1` 全仓绿。
