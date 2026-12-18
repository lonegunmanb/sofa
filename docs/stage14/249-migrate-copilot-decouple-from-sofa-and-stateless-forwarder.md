# 分片 249：全量迁移一 — `sofa-harness-copilot` 解耦 `sofa` 根模块并根除 `hook-tc-*` 假 ID 与盲 FIFO

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [stateless-plugin-and-verified-turn-gate-design.md](./stateless-plugin-and-verified-turn-gate-design.md)。
> **所属阶段**：阶段 E（收官全量迁移、彻底清理 v1 遗留与独立拆仓边界锁死）
> **前置依赖**：`246`。
> **工作量预算**：`C=3, B=2, L=3 (≈2.6k LOC), S=2, G=0 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  将 `plugins/sofa-harness-copilot` 解耦为零 `sofa` 根模块依赖的独立 Go 插件，全面切换至 `nib/sdk/go` 传声筒架构，从物理源码上彻底根除引发 Issue `#93` 的 `hook-tc-*` 合成假 ID 与盲 FIFO 配对表：
  1. **解耦 `go.mod`**：更新 `plugins/sofa-harness-copilot/go.mod`，删除 `require github.com/lonegunmanb/sofa`，仅依赖独立极简模块 `nib/sdk/go`；
  2. **彻底删除合成假 ID 与本地队列**：从 `internal/server/server.go` 删除 `claimToolCallID`、`hook-tc-*` ID 生成器、`markSkippedSubagentRead`、`hasPendingStartFor` 等一切本地工具配对结构；
  3. **原样双通道上报 + 主会话 `AssistantTurnStartData` 接入**：
     - `OnPreToolUse` / `OnPostToolUse` / `OnPostToolUseFailure` 统一以 `channel = HOOK`、**`tool_call_id = ""`（无原生 ID 时绝不伪造！）**、经统一脱敏的 `arguments_json`、真实 `exit_code` + `has_exit_code` 及子代理 `subagent_id` 原样发往 `TurnForwarder`；
     - `sdk.SessionEvent` 流经 `PipeChannel` 以 `channel = STREAM`、真实 `tool_call_id = "call_xxx"` 保序发往 `TurnForwarder`，并在非子代理 `*sdk.AssistantTurnStartData` 上发出 `MODEL_STEP_STARTED`；
     - 在 `GetCapabilities` 注册 Copilot 全量 `BuiltinTools` 清单（主工具 `expects_stream_start = true`）。
- **严禁触碰的禁区**：
  - `plugins/sofa-harness-copilot/go.mod` 严禁残留 `github.com/lonegunmanb/sofa` 根模块依赖（铁律 3）；
  - 严禁生成任何合成 `tool_call_id` 或丢弃 `#96` 的 `tool_execution_start` 可读参数日志摘要（铁律 6）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `plugins/sofa-harness-copilot/go.mod`、`go.sum` | 移除 `sofa` 根模块依赖，改为引用极简 `nib/sdk/go` 子模块 |
| Modify | `plugins/sofa-harness-copilot/cmd/sofa-harness-copilot/main.go`、`plugins/sofa-harness-copilot/internal/server/errors.go` | 切换导入至 `nib/sdk/go` 与 `harnessv2` |
| Modify | `plugins/sofa-harness-copilot/internal/server/telemetry.go`、`plugins/sofa-harness-copilot/internal/server/tool_summary.go` | 注册 Copilot `BuiltinTools` 清单（含 `META` 工具）、提取真实 `exit_code` 与 `*sdk.AssistantTurnStartData` 映射 |
| Modify | `plugins/sofa-harness-copilot/internal/server/server.go` | 删除 `hook-tc-*` 与盲 FIFO 队列；接入 `TurnForwarder` + `PipeChannel` 原样转发无 ID `HOOK` 与有 ID `STREAM` |
| Modify | `plugins/sofa-harness-copilot/internal/server/server_test.go` | 连接真实 `nib` `TurnGate` 验证并发双 `bash` 乱序完成零偷占、`ModifiedArgumentsJson` `A->A'` 改写配对与 `nib/harness/verify` 静态审计 |

---

## 3. 核心契约与验收标准

1. **物理拆仓就绪验证**：在 `plugins/sofa-harness-copilot` 下执行 `go list -m all`，确认 **0 个 `github.com/lonegunmanb/sofa` 根模块依赖**。
2. **Issue `#93` 并发乱序 + 参数改写零偷占实测**：`server_test.go` 同时覆盖①并发 `bash("cat a.txt")` 与 `bash("write mutated.txt")` 乱序完成零偷占且慢写 100% 触发工作树回血；②`PreToolUseDecision` 返回 `ModifiedArgumentsJson` 后无 ID `OnPostToolUse(args=A')` 命中双指纹正常销账。
3. **质量门禁**：所有修改函数 `funlen <= 80`、`gocognit <= 30`；`plugins/sofa-harness-copilot` 与根目录 `go test -race ./...`、`nib harness verify --skip-llm-chaos` 及 `go run ./scripts/check-go-quality.go` 全绿。
