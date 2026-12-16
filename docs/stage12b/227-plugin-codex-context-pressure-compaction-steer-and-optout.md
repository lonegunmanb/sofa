# 分片 227：`sofa-harness-codex` 窗口透传、`ContextPressure` 双格式遥测、压缩竞态栅栏与推理流降噪

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [anti-amnesia-and-read-loop-design.md](./anti-amnesia-and-read-loop-design.md)（第 2、3、5 节 Codex 专项）。
> **前置依赖**：`219`。
> **工作量预算**：`C=3, B=2, L=2 (≈1.4k LOC server+config+protocol+hook), S=2, G=0 => SWU=9`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在 `plugins/sofa-harness-codex` 中完整落地 Codex 上下文压力遥测、静默压缩竞态保护、钩子分类/尾注透传与推理流协议层降噪（插件内部严禁私自切换 `thread/start`，换会话 100% 由宿主 `223` 统一发起 `CloseSession`/`OpenSession`）：
  1. **`config.toml` 与 `-c` 覆盖下推窗口上限（破除第三方模型假 `272K` 崩溃坑）**：支持从 `OpenSessionRequest.{context_window_tokens, auto_compact_token_limit}`（回退 `harness_options_json` 的 `model_context_window` / `model_auto_compact_token_limit`）向 `config.toml` 与 Host 模式 `-c` flags 同步写入 `model_context_window` 与 `model_auto_compact_token_limit`；
  2. **双格式兼容 `thread/tokenUsage/updated` 与主 Thread 过滤（破除 `total` 累计误用与 camelCase/snake_case 失配坑）**：兼容 `{last, total, modelContextWindow}` 与 `{last_token_usage, model_context_window}` 两种 JSON 标签，仅对 `usage.ThreadID == "" || usage.ThreadID == s.id`（主 Thread）取 **`last.TotalTokens`**（若为 `0` 回退 `last.InputTokens + last.OutputTokens`，**严禁取 `total` 累加账单，也严禁重复叠加已含在 `InputTokens` 内的 `CachedInputTokens`**），按 `0.90` 系数（或显式 `auto_compact_token_limit`）上报 `SESSION_EVENT_KIND_CONTEXT_PRESSURE`；
  3. **`contextCompaction` 竞态栅栏与钩子全能力对齐**：
     - 严格区分 `item/started`（置 `s.compacting = true`，**期间严禁发送任何 `turn/steer`**）与 `item/completed`（置 `s.compacting = false`，立即上报 `SESSION_EVENT_KIND_COMPACTION_COMPLETED`）；
     - `GetCapabilities` 上报 `DenyFeedbackMode: DENY_FEEDBACK_MODE_INLINE` 与 `SupportsPostToolContext: true`；`bridge/hook.go` 在 `PostToolUse` 收到非空 `resp.Context` 时输出 `{"hookSpecificOutput":{"hookEventName":"PostToolUse","additionalContext":...}}`（`PreToolUse` allow 且无参数改写时继续严禁附加多余的 `permissionDecision`/`updatedInput`，且保留 `filepath.EvalSymlinks` `CODEX_HOME` 信任哈希！）；
     - `PreToolUse` / `PostToolUse` 准确填充 `ToolCategory`（`apply_patch`/`fileChange` -> `WRITE`，`shell`/`commandExecution`/`exec_command` -> `EXEC` + `command_preview`）与 `exit_code`；
  4. **协议层逐 Token 推理增量降噪**：`initialize` 默认传入 `capabilities.optOutNotificationMethods: ["item/reasoning/textDelta"]`（可通过 `options.stream_raw_reasoning_deltas == "true"` 关闭降噪），同时新增消费 `"item/reasoning/summaryTextDelta"` 与完成态 `"reasoning"` Item，在不降 `reasoning_effort = "high"` 服务端思考质量的前提下彻底消除数万帧逐 Token JSON-RPC 刷屏。
- **严禁触碰的禁区**：
  - **严禁在插件内偷偷调 `thread/start` 换会话（铁律 3）**：换新会话统一由宿主调 `CloseSession` + `OpenSession`；
  - **严禁在 `compacting == true` 期间发 `turn/steer`**：避免打断正在进行的底层压缩导致白扣双倍费用或服务端报错；
  - **严禁破坏 `hookTrustHash` 与 `CODEX_HOME` 符号链接规范化**。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `plugins/sofa-harness-codex/internal/appserver/protocol.go` | `InitializeCapabilities.OptOutNotificationMethods`、`TurnSteerParams`、双标签兼容 `TokenUsageNotification` |
| Modify | `plugins/sofa-harness-codex/internal/server/config.go` | `codexConfig` 新增 `ModelContextWindow`、`ModelAutoCompactTokenLimit`（同步覆盖 `render()` 与 `overrideArgs()`） |
| Modify | `plugins/sofa-harness-codex/internal/serverproto/proto.go` | 控制套接字 `Request`/`Response` 增加 `Category`、`CommandPreview`、`ExitCode`、`HasExitCode` |
| Modify | `plugins/sofa-harness-codex/internal/bridge/hook.go` | 提取 `ToolCategory` 与 `command_preview`；`PostToolUse` 支持输出 `hookSpecificOutput.additionalContext` |
| Modify | `plugins/sofa-harness-codex/internal/server/bridge.go`、`plugins/sofa-harness-codex/internal/server/server.go` | 上报新 `Capabilities`、`ContextPressure`、`CompactionCompleted`、`compacting` 栅栏与推理降噪/摘要帧映射 |
| Modify | `plugins/sofa-harness-codex/internal/server/config_test.go`、`plugins/sofa-harness-codex/internal/bridge/bridge_test.go` | 验证 `model_context_window = 128000` 渲染/覆盖与 `PostToolUse` `additionalContext` 输出格式 |
| Modify | `plugins/sofa-harness-codex/internal/server/server_test.go`、`plugins/sofa-harness-codex/internal/server/fakecodex_test.go` | 验证双格式 `tokenUsage`、`0.90` 有效分母、`contextCompaction` `started`/`completed` 栅栏与 `optOutNotificationMethods` |

---

## 3. 保姆级实现步骤与精确代码骨架

### 步骤 3.1：双格式兼容 `TokenUsageNotification` 与 `InitializeCapabilities`（`protocol.go`）

1. `InitializeCapabilities` 增加：
   ```go
   type InitializeCapabilities struct {
   	ExperimentalAPI           bool     `json:"experimentalApi"`
   	OptOutNotificationMethods []string `json:"optOutNotificationMethods,omitempty"`
   }
   ```
2. `TokenUsageBreakdown` 与 `TokenUsageNotification` 兼容 camelCase 与 snake_case：
   ```go
   type TokenUsageBreakdown struct {
   	InputTokens           int64 `json:"inputTokens"`
   	OutputTokens          int64 `json:"outputTokens"`
   	ReasoningOutputTokens int64 `json:"reasoningOutputTokens"`
   	CachedInputTokens     int64 `json:"cachedInputTokens"`
   	TotalTokens           int64 `json:"totalTokens"`
   }

   // CurrentWindowTokens returns the single-step context occupancy (never multi-turn cumulative billing).
   func (b TokenUsageBreakdown) CurrentWindowTokens() int64 {
   	if b.TotalTokens > 0 {
   		return b.TotalTokens
   	}
   	return b.InputTokens + b.OutputTokens
   }
   ```
   在 `TokenUsageNotification.TokenUsage` 中同时声明：
   - `Last *TokenUsageBreakdown` (`json:"last,omitempty"`) 与 `LastSnake *TokenUsageBreakdown` (`json:"last_token_usage,omitempty"`)；
   - `ModelContextWindow *int64` (`json:"modelContextWindow,omitempty"`) 与 `ModelContextWindowSnake *int64` (`json:"model_context_window,omitempty"`)；
   并提供辅助方法 `EffectiveLast() TokenUsageBreakdown` 与 `EffectiveModelContextWindow() (int64, bool)` 优先取非 nil 项！

### 步骤 3.2：`config.toml` 与 `-c` 覆盖（`config.go`）

1. 在 `codexConfig` 中新增 `ModelContextWindow int64` 与 `ModelAutoCompactTokenLimit int64`。
2. 解析优先级：先取 `req.GetContextWindowTokens()` / `req.GetAutoCompactTokenLimit()`；若为 `0`，再从 `req.GetHarnessOptionsJson()` 解析整数或数字字符串 `"model_context_window"` / `"model_auto_compact_token_limit"`。
3. 在 `writeScalarConfig`（生成临时 `CODEX_HOME/config.toml`）**以及** Host 模式不改用户 `CODEX_HOME` 的 `overrideArgs()`（`-c model_context_window=128000`）两处同步输出，确保容器模式与 `runtime = "host"` 模式 100% 一致覆盖 Codex 默认的 `272000` 假窗口！

### 步骤 3.3：`ContextPressure` 计算、`contextCompaction` 栅栏与推理摘要（`server.go`）

1. **分母计算辅助函数 `s.computeContextPressure(usage appserver.TokenUsageNotification) ( *harnessv1.ContextPressure, bool)`**：
   - **主 Thread 过滤**：若 `strings.TrimSpace(usage.ThreadID) != "" && strings.TrimSpace(usage.ThreadID) != s.id`，直接返回 `(nil, false)`（严防子代理或旁路 Thread 混入制造假暴跌！）；
   - `curr := usage.TokenUsage.EffectiveLast().CurrentWindowTokens()`；
   - `reportedWindow := s.configuredContextWindow`；若底层 `w, ok := usage.TokenUsage.EffectiveModelContextWindow(); ok && w > 0` 且 `s.configuredContextWindow <= 0`，取 `reportedWindow = w`；
   - **注意假 `272K` 防护**：若 `s.configuredContextWindow <= 0 && !s.isNativeOpenAIAuth`（即第三方自定义 `model_provider`）且底层报出硬编码默认值 `272000` 而用户未显式配置窗口，应将 `Known` 置为 `false`（除非用户配置了 `context_window` 或底层报出了非 272K 的明确窗口），或者当配置了 `s.configuredContextWindow` 时由于已写入 `config.toml`，`reportedWindow` 即为真实窗口！
   - `effectiveLimit := s.configuredAutoCompactLimit`；若 `effectiveLimit <= 0 && reportedWindow > 0`，取 `effectiveLimit = int64(float64(reportedWindow) * 0.90)`；
   - 若 `effectiveLimit > 0`：`Known = true`, `FillRatio = float64(curr) / float64(effectiveLimit)`；否则 `Known = false`。
2. **`contextCompaction` 生命周期处理（修改 `handleItem`）**：
   - 在 `handleItem(started bool, item appserver.ThreadItem)` 中显式增加 `if item.Type == "contextCompaction"` 分支：
     - `started == true`：加锁置 `s.compacting = true` 并直接 `return`；
     - `started == false`：加锁置 `s.compacting = false`，并发射 `&harnessv1.SessionEvent{Kind: harnessv1.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED, Text: "codex context compaction completed"}`！
3. **推理摘要映射**：
   - 在 `handleNotification` 中新增 `case "item/reasoning/summaryTextDelta":`（映射为 `SESSION_EVENT_KIND_ASSISTANT_REASONING_DELTA`）；
   - 在 `handleItem` 完成态 `item.Type == "reasoning"` 且 `item.Text != ""` 时发射 `SESSION_EVENT_KIND_ASSISTANT_REASONING`；
   - `openSession` 调用 `initialize` 时，若 `options["stream_raw_reasoning_deltas"] != "true"`，设置 `OptOutNotificationMethods: []string{"item/reasoning/textDelta"}`。

### 步骤 3.4：钩子分类与 `PostToolUse` 尾注（`bridge/hook.go`）

- 根据 `input.ToolName` 与 `input.ToolInput` 解析：
  - `toolFamily == "apply_patch"` → `TOOL_CATEGORY_WRITE`；
  - `toolFamily == "shell"` → `TOOL_CATEGORY_EXEC`，并从 `ToolInput` 提取 `"command"`（兼容字符串如 `"go test ./..."` 或字符串数组 `["sh", "-c", "go test ./..."]` 拼接）填入 `CommandPreview`；
- `PostToolUse` 分支：当 `resp.Context != ""` 时，返回：
  ```go
  writeJSONLine(out, map[string]any{
      "hookSpecificOutput": map[string]any{
          "hookEventName":     "PostToolUse",
          "additionalContext": resp.Context,
      },
  })
  ```
  当 `resp.Context == ""` 时保持返回 `{}`。

---

## 4. 必过单测清单与精确验收命令

1. `TestCodexConfig_ContextWindowAndAutoCompactLimitRenderAndOverrideArgs`：验证 `128000` 正确渲染进 `config.toml` 与 `-c model_context_window=128000`。
2. `TestCodexServer_ContextPressureUsesLastNotTotalAndApplies090Factor`：模拟 `total.totalTokens = 1500000`, `last.totalTokens = 92160`, `context_window = 128000` → 断言上报 `CurrentContextTokens == 92160`、`EffectiveAutoCompactLimit == 115200`、`FillRatio == 0.80`，且非主 `threadId` 的通知被忽略；同时覆盖 camelCase 与 snake_case 两种载荷。
3. `TestCodexServer_ContextCompactionFenceStartedVsCompleted`：模拟活跃 Turn 中先后发 `item/started(contextCompaction)` 与 `item/completed(contextCompaction)` → 断言 `started` 期间 `s.isCompacting() == true` 且不发 `COMPACTION_COMPLETED`，`completed` 到达后 `s.isCompacting() == false` 并准确发出 `SESSION_EVENT_KIND_COMPACTION_COMPLETED`。
4. `TestCodexHookBridge_PostToolUseAdditionalContextAndCleanPreToolAllow`：验证 `PostToolUse` 非空 `Context` 输出 `hookSpecificOutput.additionalContext`；`PreToolUse` allow 无改写时**绝不包含** `permissionDecision` 或 `updatedInput`；`EXEC` 工具准确提取 `CommandPreview`。

### 本片验收门禁命令

```bash
(cd plugins/sofa-harness-codex && go test ./... -count=1)
go run ./scripts/check-go-quality.go
```
