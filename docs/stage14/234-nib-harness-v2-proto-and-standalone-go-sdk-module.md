# 分片 234：定义独立 `nib.harness.v2` 传声筒协议与零依赖独立 Go 插件 SDK 子模块（`nib/sdk/go`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [stateless-plugin-and-verified-turn-gate-design.md](./stateless-plugin-and-verified-turn-gate-design.md)。
> **所属阶段**：阶段 A（`nib` 独立形式化工具链与独立 `nib.harness.v2` 协议基石）
> **前置依赖**：无。
> **工作量预算**：`C=3, B=2, L=1 (≈600 LOC), S=1, G=2 => SWU=9`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  彻底摆脱 `nib -> sofa/pkg/harnessplugin` 与外部插件 `require sofa` 的历史包袱，在 `nib/` 内部建立面向物理拆仓的 `nib.harness.v2` 协议真源与独立极简 Go 插件 SDK 模块 `nib/sdk/go`：
  1. **新建 `nib/proto/nib/harness/v2/harness.proto`（`package nib.harness.v2`）**：
     - `ToolCategory` 含 `TOOL_CATEGORY_META = 4`；`BuiltinToolSpec{name, category, path_arg_keys, expects_stream_start}`；`GetCapabilitiesResponse.builtin_tools = 12`（`protocol_version = 2`）；
     - `OpenSessionRequest.host_tool_namespace = 23`（默认 `"nib_host"`）与 `HostToolSpec.requires_non_host_drain = 4`；
     - `ObservationChannel`（`HOOK`/`STREAM`/`PERMISSION`）、`PreToolUseRequest`（`channel = 7`、`subagent_id = 8`）、`PostToolUseRequest`（`channel = 9`、`subagent_id = 10`、`arguments_json = 11`）、`SESSION_EVENT_KIND_MODEL_STEP_STARTED = 18`；
     - 双向冲刷帧 `HostTurnFrame.flush_request = 5`（`FlushRequest{flush_id}`）与 `PluginTurnFrame.flush_ack = 6`（`FlushAck{flush_id}`）；
  2. **新建独立 Go Module `nib/sdk/go`（`nib/sdk/go/go.mod`）**：仅依赖 `google.golang.org/grpc`、`google.golang.org/protobuf` 与 `github.com/hashicorp/go-plugin`（**零 `sofa` 依赖、零 Dapr 依赖**），承载生成的 `nib/sdk/go/harnessv2/*.pb.go` 与 AutoMTLS 握手底座（**RSA-4096** 服务端证书、`grpc.health.v1` `"plugin"`、`GRPCController/Shutdown`、无 `=` 填充 DER 握手行、容器 `0.0.0.0:<port>` TCP、中性握手 Cookie `NIB_HARNESS_PLUGIN=nib-harness-v2` 封装与 `ScrubPluginEnv`）；
  3. 根仓库 `go.mod` 与 `scripts/check-go-quality.go` 接入 `nib/sdk/go` 本地 `replace` 与质量检查。
- **严禁触碰的禁区**：
  - `nib/sdk/go/go.mod` 严禁 `require github.com/lonegunmanb/sofa` 或任何 `dapr`/`hcl`/`cty` 库（铁律 3）；
  - 服务端证书严禁使用 ECDSA P-256（强制 **RSA-4096**，铁律 10）；
  - 本片暂不删除旧 `pkg/harnessplugin`（留给 `237`–`250` 过渡并在 `251` 封死 `[NIB003]`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/proto/nib/harness/v2/harness.proto` | 定义归属 `nib` 的独立 v2 无状态传声筒 gRPC 协议 |
| Create | `nib/sdk/go/go.mod`、`nib/sdk/go/go.sum` | 独立极简 Go SDK 模块定义（仅 `grpc`、`protobuf`、`go-plugin`、`hclog`） |
| Create | `nib/sdk/go/harnessv2/harness.pb.go`、`harness_grpc.pb.go` | 由 `protoc` 生成的 `nib.harness.v2` Go 桩代码 |
| Create | `nib/sdk/go/plugin.go`、`nib/sdk/go/plugin_test.go` | RSA-4096 AutoMTLS `Serve`、容器 TCP `0.0.0.0:<port>`、`"plugin"` 健康检查、`NIB_HARNESS_PLUGIN` 握手与环境擦除 |
| Modify | `go.mod`、`go.sum` | 添加 `nib/sdk/go` 依赖与本地 `./nib/sdk/go` `replace` 映射 |
| Modify | `scripts/check-go-quality.go` | 纳入 `nib/sdk/go` 子模块的 `gofmt`、`go vet`、`golangci-lint` 与 `go test` 检查 |

---

## 3. 核心契约与验收标准

1. **物理独立性硬断言**：在 `nib/sdk/go` 目录内独立执行 `go list -m all` 与 `go test -race ./...`，确认依赖树中 **0 个 `github.com/lonegunmanb/sofa`** 条目且 **0 个 `dapr`** 条目。
2. **RSA-4096 与 `go-plugin` 握手自检**：`plugin_test.go` 启动真实 `go-plugin.NewClient`（含 Unix Socket 与模拟容器 TCP 双模式）完成 AutoMTLS 握手、`Ping()`（`Health` `"plugin"`）与 `GetCapabilities` 调用，验证子进程环境中 `NIB_HARNESS_PLUGIN` 与 `PLUGIN_*` 已 100% 擦除。
3. **质量门禁**：所有函数 `funlen <= 80`、`gocognit <= 30`；`go run ./cmd/nibboundary ./nib/...` 与 `go run ./scripts/check-go-quality.go` 全绿。
