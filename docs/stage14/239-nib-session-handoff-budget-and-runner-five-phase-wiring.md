# 分片 239：`nib/session` 预算/80% 换脑收口与 `Runner` 五阶段完整接线

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [stateless-plugin-and-verified-turn-gate-design.md](./stateless-plugin-and-verified-turn-gate-design.md)。
> **所属阶段**：阶段 B（`TurnGate` 纯函数域、单规格双切点 TLC 穷举证明与 `nib` 平滑双协议接线）
> **前置依赖**：`238`。
> **工作量预算**：`C=3, B=2, L=3 (gates_read_budget.go 885 + runner.go 1,724 LOC), S=2, G=0 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  打通 `nib/session/gates_read_budget.go` 与 `nib/session/runner.go` 全生命周期到 `TurnGateMachine` 的闭环接线：
  1. **预算回滚、单次告警保全与 `HANDOFF_DRAINING` 精确抢占（`gates_read_budget.go`）**：
     - 对接 `TurnGate` 槽位唯一结算回调（确保多通道观测下只读桶扣减至多 1 次、工作树快照采样至多 1 次，`PERMISSION` 通道升级拒止时精确回滚预扣券）；
     - 修复 `!SupportsPostToolContext && EffectiveInline()` 下放行 `PreToolUse` 吞没 `pendingAdvisoryContext` 的缺陷（留存至下一次宿主工具返回或 `PreToolUse` 拒止单次送达）；
     - 修复 `#97` RC4：当 `HandoffCheckpointReady() == true` 时，`HANDOFF_DRAINING` 拒止提示明确告知“存档已完成，请立即结束当前回复以切换新上下文”，且一旦 `TurnGate` 排空至 `activeNonHost == 0`（含 `Flush` 回收上一步预检死账后）立即发出 `TurnPreemptContextHandoff`；
  2. **`Runner` 五阶段（Work / QC / Arbitrator / Negotiation / Sidecar）完整注入（`runner.go`）**：
     - 打开会话后提取 `Capabilities.BuiltinTools`、动态 `HostToolNamespace` 与 `session.Flush` 注入 `GateController`；
     - 为具备外层 `QCGuard` / `hostQC` / 容器 `:ro` 保护的 QC 与 Arbitrator 阶段显式配置 `ReadOnlyExecMode: ReadOnlyExecAllow`（保障容器与 `hostQC` 内正常跑 `go test ./...` 与 `git diff`，同时硬拦一切 `WRITE` 与未注册陌生工具）；
     - 将流上的 `SESSION_EVENT_KIND_MODEL_STEP_STARTED`、`TOOL_EXECUTION_START` 与 `TOOL_EXECUTION_COMPLETE` 实时喂入 `GateController`。
- **严禁触碰的禁区**：
  - 严禁在 `ASSISTANT_USAGE` 或 `ASSISTANT_MESSAGE` 事件上误触发 `OnObserveModelStep`（严格只认主会话 `MODEL_STEP_STARTED`，铁律 8）；
  - 严禁破坏 `RetryExecutor` 对受控抢占（`PreemptContextHandoff` / `PreemptBlindGateDeny`）不扣重试次数的既有不变量。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/session/gates_read_budget.go` | 对接 `TurnGate` 单次结算与升级回滚、修复 `pendingAdvisoryContext` 保全与 post-checkpoint 换脑文案/抢占 |
| Modify | `nib/session/runner.go` | 五阶段会话注入 `BuiltinTools`、`FlushHook`、`ReadOnlyExecAllow` 并转发 `MODEL_STEP_STARTED` 与 `STREAM` 工具事件 |
| Modify | `nib/session/context_handoff_test.go`、`preempt_turn_test.go` | 新增“第 1 步预检断链未发 `PostToolUse` -> 第 2 步 80% 水位调 `sofa_checkpoint` -> `Flush` 销账立即触发换脑”单测 |
| Modify | `nib/session/gates_read_budget_test.go`、`issues92_94_budget_test.go` | 验证双通道单次扣费/升级回滚、容器/Host QC `ReadOnlyExecAllow` 放行 `go test` 且硬拦 `WRITE`/陌生工具 |

---

## 3. 核心契约与验收标准

1. **Issue `#97` Incident A 完整复现转绿**：在 `context_handoff_test.go` 中模拟 80% 水位前一次 `apply_patch` 获批后无 `STREAM_START` 也无 `PostToolUse`，随后发出 `MODEL_STEP_STARTED` 并调用 `sofa_checkpoint`；断言仅调用 **1 次** `sofa_checkpoint` 即完成 `Flush` 孤儿回收并立即触发 `TurnPreemptContextHandoff` 旋转至新会话。
2. **QC `go test` 兼容性保证**：在 `runner.go` QC 阶段测试中，断言注册为 `EXEC` 的 `Bash`/`shell`（执行 `go test ./...`）在 `ReadOnlyExecAllow` 下正常放行，而注册为 `WRITE` 或未注册的 `EnterWorktree`/`write_to_file` 100% 被拒。
3. **质量门禁**：所有新增/修改函数 `funlen <= 80`、`gocognit <= 30`；`TestProductionFilesNeverInvokeGit`、`go test -race ./nib/session/... ./internal/worker/runner/...`、`go run ./cmd/nibboundary ./nib/...` 与 `go run ./scripts/check-go-quality.go` 全绿。
