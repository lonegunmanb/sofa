# 分片 219：Harness Proto 上下文压力、工具分类与钩子尾注协议扩展及 `nib/harness/runtime` 透传

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [anti-amnesia-and-read-loop-design.md](./anti-amnesia-and-read-loop-design.md)（尤其第 2 节）。
> **前置依赖**：无。
> **工作量预算**：`C=3, B=2, L=1 (≈750 LOC), S=1, G=2 => SWU=9`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 在 `proto/sofa/harness/v1/harness.proto` 中按上位设计第 2.1 节精确新增 `DenyFeedbackMode`、`ToolCategory`、`ContextPressure`、`SESSION_EVENT_KIND_CONTEXT_PRESSURE`、`SESSION_EVENT_KIND_COMPACTION_COMPLETED` 以及 `GetCapabilitiesResponse`、`OpenSessionRequest`、`PreToolUseRequest`、`PostToolUseRequest`、`PostToolUseAck`、`SessionEvent` 的扩展字段；
  2. 重新生成 Go（`pkg/harnessplugin/v1/`）与两套 Python 插件（`plugins/sofa-harness-claude`、`plugins/sofa-harness-agy`）的 Protobuf/gRPC 绑定文件；
  3. 在 `nib/harness/runtime/{types.go,client.go}` 中完成 Go 领域类型映射与双向流透传（通过新增可选 `PostToolUseContextHook` 保持既有 `PostToolUseHook` 100% 零签名破坏兼容）；
  4. 同步更新 `docs/harness-plugin-contract.md` 的 schema 章节。
- **严禁触碰的禁区**：
  - **严禁破坏既有签名**：严禁修改 `runtime.PostToolUseHook`（`func(context.Context, PostToolUseInput) error`）原类型定义，以免打断全仓既有调用点；必须采用新增 `PostToolUseContextHook` 优先、回退 `PostToolUseHook` 的双兼容写法；
  - **严禁抢跑下游分片**：本片不修改 `nib/session/**`、`internal/worker/**` 或 4 个插件的业务逻辑（留待 `220`–`230`）；
  - **严禁违背 `[NIB001]`/`[NIB002]`**：`nib/harness/runtime` 不得引入任何 `sofa/internal/...` 或 `hcl`/`cty`/`golden`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `proto/sofa/harness/v1/harness.proto` | 新增 `DenyFeedbackMode`、`ToolCategory`、`ContextPressure` 枚举/消息及对应字段 |
| Regenerate | `pkg/harnessplugin/v1/harness.pb.go` | `protoc` 重新生成 Go 消息绑定（`harness_grpc.pb.go` 若无 RPC 方法签名变化保持一致） |
| Regenerate | `plugins/sofa-harness-claude/src/sofa_harness_claude/proto/sofa/harness/v1/harness_pb2.py` | 重新生成 Claude Python 插件 Protobuf 绑定 |
| Regenerate | `plugins/sofa-harness-agy/src/sofa_harness_agy/proto/sofa/harness/v1/harness_pb2.py` | 重新生成 Antigravity Python 插件 Protobuf 绑定 |
| Modify | `nib/harness/runtime/types.go` | 新增 `DenyFeedbackMode`、`ToolCategory`、`ContextPressure`、`PostToolUseOutput`、`PostToolUseContextHook` 及事件常量 |
| Modify | `nib/harness/runtime/client.go` | 透传 `Capabilities`、`OpenSessionRequest`、`PreToolUse`、`PostToolUseAck` 与 `SessionEvent` 新字段 |
| Modify | `nib/harness/runtime/testdata/loopbackplugin/main.go` | 扩展 loopback 测试桩支持回显新增字段供集成单测断言 |
| Modify | `nib/harness/runtime/client_test.go` | 补齐新增能力位、上下文压力事件、`ToolCategory` 与 `PostToolUseAck.AdditionalContext` 往返单测 |
| Modify | `docs/harness-plugin-contract.md` | 同步 `harness.proto` 最新字段定义与向后兼容说明 |

---

## 3. 保姆级实现步骤与精确代码骨架

### 步骤 3.1：修改 `proto/sofa/harness/v1/harness.proto` 并重新生成多语言绑定

1. 打开 `proto/sofa/harness/v1/harness.proto`，严格核对字段编号（绝不可与既有编号冲突）：
   - `GetCapabilitiesResponse`：保留 `1..9`，新增 `DenyFeedbackMode deny_feedback_mode = 10;`、`bool supports_post_tool_context = 11;`；
   - `OpenSessionRequest`：保留 `1..20`，新增 `int64 context_window_tokens = 21;`、`int64 auto_compact_token_limit = 22;`；
   - `PostToolUseAck`：保留 `hook_call_id = 1`，新增 `string additional_context = 2;`；
   - `PreToolUseRequest`：保留 `1..4`，新增 `ToolCategory tool_category = 5;`、`string command_preview = 6;`；
   - `PostToolUseRequest`：保留 `1..5`，新增 `string command_preview = 6;`、`int32 exit_code = 7;`、`bool has_exit_code = 8;`；
   - `SessionEventKind`：保留 `0..15`，新增 `SESSION_EVENT_KIND_CONTEXT_PRESSURE = 16;`、`SESSION_EVENT_KIND_COMPACTION_COMPLETED = 17;`；
   - `SessionEvent`：保留 `1..13`，新增 `ContextPressure context_pressure = 14;`。
2. **注意 `buf.gen.yaml` 历史路径坑**：仓库根目录 `buf.gen.yaml` 中残留了早期目录名 `sofa-harness-antigravity`，**不要直接盲跑 `buf generate`**，请使用以下精确命令重新生成三处绑定：
   ```bash
   # 1) 生成 Go 绑定
   protoc -I proto \
     --go_out=. --go_opt=module=github.com/lonegunmanb/sofa \
     --go-grpc_out=. --go-grpc_opt=module=github.com/lonegunmanb/sofa \
     proto/sofa/harness/v1/harness.proto

   # 2) 生成 sofa-harness-claude Python 绑定
   (cd plugins/sofa-harness-claude && uv run python -m grpc_tools.protoc \
     -I ../../proto \
     --python_out=src/sofa_harness_claude/proto \
     --grpc_python_out=src/sofa_harness_claude/proto \
     ../../proto/sofa/harness/v1/harness.proto)

   # 3) 生成 sofa-harness-agy Python 绑定
   (cd plugins/sofa-harness-agy && uv run python -m grpc_tools.protoc \
     -I ../../proto \
     --python_out=src/sofa_harness_agy/proto \
     --grpc_python_out=src/sofa_harness_agy/proto \
     ../../proto/sofa/harness/v1/harness.proto)
   ```

### 步骤 3.2：扩展 `nib/harness/runtime/types.go`

在 `nib/harness/runtime/types.go` 中按如下精确结构新增（保持既有字段名一字不改）：

```go
// DenyFeedbackMode reports whether PreToolUse deny_reason reaches the active LLM turn inline.
type DenyFeedbackMode int

const (
	DenyFeedbackUnspecified DenyFeedbackMode = iota // Treated as Inline on the host for backward compatibility
	DenyFeedbackInline
	DenyFeedbackBlind
)

// EffectiveInline reports whether the harness delivers PreToolUse deny_reason inline in the active turn.
func (m DenyFeedbackMode) EffectiveInline() bool {
	return m != DenyFeedbackBlind
}

// ToolCategory classifies a non-host tool invocation at the PreToolUse boundary.
type ToolCategory int

const (
	ToolCategoryUnspecified ToolCategory = iota
	ToolCategoryRead
	ToolCategoryWrite
	ToolCategoryExec
)

// PostToolUseOutput carries optional context appended by the host after a non-host tool completes.
type PostToolUseOutput struct {
	AdditionalContext string
}

// PostToolUseContextHook extends PostToolUseHook with trailing additional-context injection.
// When SessionConfig.PostToolUseContextHook is non-nil, it takes precedence over PostToolUseHook.
type PostToolUseContextHook func(ctx context.Context, input PostToolUseInput) (PostToolUseOutput, error)

// ContextPressure reports normalized single-request context window pressure from a harness plugin.
type ContextPressure struct {
	Known                     bool    `json:"known"`
	CurrentContextTokens      int64   `json:"current_context_tokens"`
	ReportedWindowTokens      int64   `json:"reported_window_tokens"`
	EffectiveAutoCompactLimit int64   `json:"effective_auto_compact_limit"`
	FillRatio                 float64 `json:"fill_ratio"`
}
```

并在既有结构体上补充字段：
- `Capabilities`：新增 `DenyFeedbackMode DenyFeedbackMode`、`SupportsPostToolContext bool`；
- `SessionConfig`：新增 `ContextWindowTokens int64`、`AutoCompactTokenLimit int64`、`PostToolUseContextHook PostToolUseContextHook`；
- `PreToolUseInput`：新增 `Category ToolCategory`、`CommandPreview string`；
- `PostToolUseInput`：新增 `CommandPreview string`、`ExitCode int32`、`HasExitCode bool`；
- `EventKind`：在 `EventBoardMessage` 之后新增 `EventContextPressure`、`EventCompactionCompleted`；
- `Event`：新增 `ContextPressure *ContextPressure`。

### 步骤 3.3：在 `nib/harness/runtime/client.go` 中拆分小辅助函数完成映射（严守 `funlen <= 80`）

为防止 `client.go` 中 `Open`、`handlePostToolUse` 或 `convertSessionEvent` 超过 80 行限制，**必须将枚举/结构体转换拆为独立纯函数**：
1. `fromProtoDenyFeedbackMode(m harnessv1.DenyFeedbackMode) DenyFeedbackMode` 与 `fromProtoToolCategory(c harnessv1.ToolCategory) ToolCategory`；
2. `fromProtoContextPressure(p *harnessv1.ContextPressure) *ContextPressure`（`p == nil` 返回 `nil`；复制 5 个字段并调用 `sanitizeUTF8` / 数值透传）；
3. 在 `Open` 构造 `harnessv1.OpenSessionRequest` 时填入 `ContextWindowTokens: cfg.ContextWindowTokens` 与 `AutoCompactTokenLimit: cfg.AutoCompactTokenLimit`（若两者均 `> 0` 且 `cfg.AutoCompactTokenLimit > cfg.ContextWindowTokens`，在发 RPC 前直接返回参数校验 `error`）；
4. 在处理 `PluginTurnFrame_PostToolUse` 的分支中封装 `invokePostToolHook(ctx, sessionCfg, input) (string, error)`：
   - 若 `sessionCfg.PostToolUseContextHook != nil`，调用它并取 `out.AdditionalContext`（经 `sanitizeUTF8` 清理）；
   - 否则若 `sessionCfg.PostToolUseHook != nil`，调用它并返回 `"", err`；
   - 发送 `&harnessv1.PostToolUseAck{HookCallId: req.GetHookCallId(), AdditionalContext: additionalCtx}`。

---

## 4. 必过单测清单与精确验收命令

按 **Red → Green → Refactor** 先在 `nib/harness/runtime/client_test.go` 编写以下单测：
1. `TestCapabilitiesDenyFeedbackAndPostToolContextMapping`：验证 `UNSPECIFIED`（`EffectiveInline() == true`）、`INLINE`、`BLIND` 与 `SupportsPostToolContext` 精确映射。
2. `TestOpenSessionContextWindowValidationAndForwarding`：验证 `ContextWindowTokens=128000, AutoCompactTokenLimit=115200` 正确透传至 gRPC 请求；当 `AutoCompactTokenLimit > ContextWindowTokens` 时本地立即报错阻断。
3. `TestRunTurnContextPressureCompactionAndPostToolContextRoundTrip`：通过 ` FakeAgentHarnessServer` 或 `loopbackplugin` 验证：
   - `PreToolUseRequest{ToolCategory: EXEC, CommandPreview: "go test ./..."}` 完整抵达 `PreToolUseHook`；
   - `PostToolUseContextHook` 返回的 `AdditionalContext` 完整写入 `PostToolUseAck.AdditionalContext`，且未设置 `PostToolUseContextHook` 时旧 `PostToolUseHook` 100% 正常工作；
   - `SESSION_EVENT_KIND_CONTEXT_PRESSURE` 与 `SESSION_EVENT_KIND_COMPACTION_COMPLETED` 正确转换为 `EventContextPressure`（携带非空 `*ContextPressure`）与 `EventCompactionCompleted`。

### 本片验收门禁命令

```bash
go test ./pkg/harnessplugin/... ./nib/harness/runtime/... -count=1
(cd plugins/sofa-harness-codex && go test ./... -count=1)
(cd plugins/sofa-harness-copilot && go test ./... -count=1)
(cd plugins/sofa-harness-claude && uv run pytest)
(cd plugins/sofa-harness-agy && uv run pytest)
go run ./scripts/check-go-quality.go
```
