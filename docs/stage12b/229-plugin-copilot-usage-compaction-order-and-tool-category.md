# 分片 229：`sofa-harness-copilot` 主会话上下文压力、压缩与 `session.idle` 乱序防护及工具分类对齐

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [anti-amnesia-and-read-loop-design.md](./anti-amnesia-and-read-loop-design.md)（第 2、3、5 节 Copilot 专项）。
> **前置依赖**：`219`。
> **工作量预算**：`C=3, B=1, L=2 (≈1.7k LOC Go copilot server.go), S=1, G=0 => SWU=7`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在 `plugins/sofa-harness-copilot` 中落地 Copilot 上下文压力遥测、子代理用量隔离、`compaction_complete` 与 `session.idle` 乱序保护及钩子分类/尾注：
  1. **主会话 `ContextPressure` 映射与 sub-agent 过滤**：
     - 监听 `github-copilot-sdk` 的会话用量事件（如 `*sdk.SessionUsageInfoData` 的 `CurrentTokens`/`TokenLimit`，并在无 `SessionUsageInfoData` 时对主会话 `*sdk.AssistantUsageData` 按配置的 `context_window_tokens` / `auto_compact_token_limit` 回退计算）；
     - **严格过滤 sub-agent 事件**：跟踪 `*sdk.SubagentStartedData` / `*sdk.SubagentCompletedData` / `*sdk.SubagentFailedData` 活跃集合（以及 SDK 事件上的 `ParentToolCallID` 字段），凡处于活跃 sub-agent 作用域或带非空 `ParentToolCallID` 的用量事件，**一律禁止发射 `SESSION_EVENT_KIND_CONTEXT_PRESSURE`**（彻底消除 Copilot SDK 官方文档指出的主/子代理 `assistant.usage` 混流导致 `180K -> 12K` 假暴跌！）；
  2. **`session.compaction_complete` 与 `session.idle` 乱序防护**：
     - 将 SDK 的压缩完成事件（`*sdk.SessionCompactionCompleteData` 或等效 `session.compaction_complete` 事件类型）映射为 `SESSION_EVENT_KIND_COMPACTION_COMPLETED`；
     - 在 Turn 结束排空阶段：由于阻塞轮次的压缩偶发出现 `session.compaction_complete` 紧跟在 `session.idle` 之后同一微批到达的情况，插件在收到 `session.idle` 时**不得提前丢弃同批次尾随的 `compaction_complete` 事件**，若 `compaction_complete` 在两轮间隙（`activeTurn == nil`）到达，将其置位在 `managedSession.pendingCompactionNotice` 并在下一轮 `RunTurn` 首帧立即补发 `SESSION_EVENT_KIND_COMPACTION_COMPLETED`！
  3. **钩子能力位、`PostToolUse` 尾注与 `ToolCategory` 标注**：
     - `GetCapabilities` 返回 `DenyFeedbackMode: DENY_FEEDBACK_MODE_INLINE` 与 `SupportsPostToolContext: true`（注意：同时修复 `awaitPreToolUseDecision` 在 `!dec.GetAllow()` 时若 `dec.GetAdditionalContext() != ""` 且未包含在 `DenyReason` 中时的拼接兜底）；
     - `OnPostToolUse` 等待宿主 `PostToolUseAck` 时读取 `ack.GetAdditionalContext()` 并填入 `*sdk.PostToolUseHookOutput{AdditionalContext: ack.GetAdditionalContext()}`；
     - `sendPreToolUseRequest` 根据 Copilot 内置工具名准确标注 `ToolCategory`（`view`/`glob`/`grep`/`read_file` -> `READ`；`edit`/`create`/`write_file`/`apply_patch` -> `WRITE`；`bash`/`shell`/`powershell` -> `EXEC` + 提取 `command` 参数填入 `command_preview`）。
- **严禁触碰的禁区**：
  - 严禁在插件内私自断开重建 `sdkSession` 换脑（换会话 100% 由宿主 `223` 统一发起）；
  - 严禁改变 `GetCapabilities` 中既有的 `SupportsSessionFork: false` 契约（Stage 11 `168` 冻结契约）；
  - 本片只修改 `plugins/sofa-harness-copilot/**`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `plugins/sofa-harness-copilot/internal/server/telemetry.go` | 工具分类提取、主会话/sub-agent 过滤、`ContextPressure` 折算与跨轮 `pendingCompactionNotice` |
| Modify | `plugins/sofa-harness-copilot/internal/server/server.go` | `GetCapabilities` 新字段、`OnPreToolUse`/`OnPostToolUse` 透传、`fillProtoSessionEvent` 接入遥测 |
| Modify | `plugins/sofa-harness-copilot/internal/server/server_test.go` | 补齐主/子代理混流过滤、`compaction_complete` 晚于 `session.idle` 跨轮不丢、`PostToolUse` 尾注与 `ToolCategory` 单测 |

---

## 3. 保姆级实现步骤与精确代码骨架

### 步骤 3.1：新建 `telemetry.go` 隔离遥测与分类（保持 `server.go` 函数简短）

1. `classifyCopilotTool(toolName string, argsBytes []byte) (harnessv1.ToolCategory, string)`：
   - 归一化小写 `name := strings.ToLower(strings.TrimSpace(toolName))`；
   - `case "view", "read", "read_file", "glob", "grep", "ls", "list_dir":` → `(TOOL_CATEGORY_READ, "")`；
   - `case "edit", "create", "write", "write_file", "multi_edit", "apply_patch", "patch":` → `(TOOL_CATEGORY_WRITE, "")`；
   - `case "bash", "sh", "shell", "powershell", "pwsh", "cmd", "run_command":` → 解析 `argsBytes` JSON 中的 `"command"`（回退 `"cmd"` / `"script"`）截断至 4096 字节作为 `preview`，返回 `(TOOL_CATEGORY_EXEC, preview)`；
   - `default:` → `(TOOL_CATEGORY_UNSPECIFIED, "")`。
2. **Sub-agent 作用域跟踪器**：
   - 在 `activeTurn`（或 `managedSession`）维护 `activeSubagents map[string]struct{}`（由 `SubagentStartedData.ToolCallID` 加入，`SubagentCompletedData` / `SubagentFailedData` 移除）；
   - 同时检查 SDK 事件（或 `RawSdkEventJson` 反序列化的轻量元数据）是否携带非空 `parentToolCallId` / `subagentName`：凡携带非空 `parentToolCallId` 或当前存在活跃 sub-agent 且该事件归属 sub-agent 调用的，只发普通计费 `SESSION_EVENT_KIND_ASSISTANT_USAGE`，**绝不发 `SESSION_EVENT_KIND_CONTEXT_PRESSURE`**。
3. **`ContextPressure` 构造规则**：
   - 若 SDK 提供 `SessionUsageInfoData`（或 `session.usage_info` 事件含 `CurrentTokens`, `TokenLimit`）：
     - `reportedWindow = m.configuredContextWindow`（`<= 0` 时取 `TokenLimit`）；
     - `effectiveLimit = m.configuredAutoCompactLimit`（`<= 0` 时取 `TokenLimit` 或 `reportedWindow`）；
     - 若 `effectiveLimit > 0 && currentTokens > 0`：发 `SESSION_EVENT_KIND_CONTEXT_PRESSURE`（`Known: true, FillRatio: float64(currentTokens)/float64(effectiveLimit)`）。
   - 若仅收到主会话 `AssistantUsageData`：当会话配置了 `m.configuredContextWindow > 0` 或 `m.configuredAutoCompactLimit > 0` 时，以 `curr = InputTokens + CacheReadTokens + CacheWriteTokens` 计算并发出 `CONTEXT_PRESSURE`；未配置分母时发出 `Known: false, CurrentContextTokens: curr` 供宿主 L1 骤降兜底使用。
4. **`compaction_complete` 乱序不丢保障**：
   - 当收到压缩完成事件时：若当前有活跃 `turn` 流尚未关闭，立即向流发送 `SESSION_EVENT_KIND_COMPACTION_COMPLETED`；
   - 若此时 `session.idle` 已经结束当前 `RunTurn`（`currentTurn() == nil` 或 `stream.Send` 已关闭），原子置 `m.pendingCompactionCompleted.Store(true)`；
   - 在下一次 `RunTurn` 建立流后的第一件事：若 `m.pendingCompactionCompleted.Swap(false)` 为 `true`，立即补发一条 `SESSION_EVENT_KIND_COMPACTION_COMPLETED`！

---

## 4. 必过单测清单与精确验收命令

1. `TestCopilotServer_ContextPressureFiltersSubagentUsage`：主会话报 `160,000 / 200,000`（`FillRatio = 0.80`），随后发出 `SubagentStarted(tc-sub)` → `AssistantUsage(10,000)` → `SubagentCompleted(tc-sub)` → 断言 sub-agent 期间没有发出 `10,000` 的 `CONTEXT_PRESSURE`。
2. `TestCopilotServer_CompactionCompleteArrivingAfterSessionIdleNotLost`：模拟 SDK 先发 `SessionIdleData` 结束第 1 轮 `RunTurn`，紧接着延迟 5ms 发出 `compaction_complete` 事件，再开启第 2 轮 `RunTurn` → 断言第 2 轮首帧立即收到补发的 `SESSION_EVENT_KIND_COMPACTION_COMPLETED`！
3. `TestCopilotServer_PostToolUseAdditionalContextAndToolCategory`：验证 `bash` 调用携带 `TOOL_CATEGORY_EXEC` 与 `command_preview="go test ./..."`，且宿主 `PostToolUseAck.AdditionalContext` 准确传入 `*sdk.PostToolUseHookOutput.AdditionalContext`。

### 本片验收门禁命令

```bash
(cd plugins/sofa-harness-copilot && go test ./... -count=1)
go run ./scripts/check-go-quality.go
```
