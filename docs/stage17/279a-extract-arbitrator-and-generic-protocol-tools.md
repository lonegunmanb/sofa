# 分片 279a：`nib/session` 剥离 `Arbitrator` 仲裁协议并参数化通用 `New*Tool` 构造原语

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§1、§2）及既有 `internal/session/qc_runner.go`（`RunGenericPhase` 适配范式）。
> **所属阶段**：Stage 17 Track A（`nib` 去 `sofa` 领域化清理）
> **前置依赖**：无。
> **工作量预算**：`C=2, B=2, L=3 (nib/session/{arbitration_opinion.go(116), protocol_tools.go(870), runner.go Arbitrator段(~220), read_budget.go(521)} + internal/session/{arbitration.go, qc_protocol_tools.go} ≈ 2,120 LOC), S=2, G=0 => SWU=9`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **将 `Arbitrator`（`duo_review` 只读专家仲裁）完整迁回 `internal/session`**：
     - 将 `nib/session/arbitration_opinion.go`（`ArbitratorOpinionToolName`、`ArbitratorVerdictOverruleQC`、`ArbitratorVerdictUpholdQC`、`ArbitratorEvidence`、`ArbitratorOpinion`、`ValidateArbitratorOpinion`、`hasValidArbitratorEvidence`）迁至 `internal/session/arbitration_opinion.go`，**删除重复的 `normalizeFailedCriteria` 定义**（直接复用 `internal/session/arbitration.go:113-128` 既有同名函数，避免同包重定义编译错误），并删除 `nib/session/arbitration_opinion.go`；
     - 在 `internal/session/arbitrator_runner.go` 实现 `ArbitratorOpinionState`、`ArbitratorProtocolTools`、`arbitratorOpinionHandler`、`arbitratorOpinionSchemaJSON`、`ArbitratorSessionConfig`、`ArbitratorResult` 与 `RunArbitratorPhase`（底层直接调用 `nibsession.RunGenericPhase`，明确配置 `EnableRecovery: true`、`RecoveryRole: role`、`SuppressHumanBoardGate: true`、`ReadOnly: true`、`ReadOnlyExecMode: turngatedomain.ReadOnlyExecAllow`、`ProtocolReminder: arbitratorProtocolReminderPrompt(role)`、`NativeTerminalTool: ArbitratorOpinionToolName`，并在 `cfg.SessionRole` 非 `"qc"`/`"expert1"`/`"expert2"` 时将 `gateRole` 归 defaulted 为 `role`，确保 `Issue #100` / `Issue #82` 恢复与只读 exec 行为 100% 等价）；
     - 从 `nib/session/protocol_tools.go` 移除 `ArbitratorOpinionState`、`ArbitratorProtocolTools`、`arbitratorOpinionHandler`、`arbitratorOpinionSchemaJSON`，从 `nib/session/runner.go` 移除 `ArbitratorSessionConfig`、`ArbitratorResult`、`RunArbitratorPhase`、`arbitratorPhaseSetup`、`prepareArbitratorPhase`、`openArbitratorPhaseSession`、`finishArbitratorPhase`、`arbitratorProtocolReminderPrompt`；
     - 更新 `nib/session/read_budget.go:117`：将 `ArbitratorOpinionToolName` 引用替换为过渡字面量 `"sofa_arbitrator_submit_opinion"`（与该函数中既有 9 个 `"sofa_qc_*"` 字面量并列，留待分片 `280` 统一改为可注入 `ExemptProtocolTools`），并更新 `nib/session/read_budget_test.go:247`；
     - 完整清理 `internal/session/arbitration.go:9-37` 中**全部 6 个过渡别名**（`ArbitratorOpinionToolName`、`ArbitratorVerdictOverruleQC`、`ArbitratorVerdictUpholdQC`、`ArbitratorEvidence`、`ArbitratorOpinion`、`ValidateArbitratorOpinion`）并移除不再使用的 `nibsession` import；同时清理 `internal/session/protocol_tools.go`（移除 `ArbitratorOpinionState` 与 `ArbitratorProtocolTools` 别名）与 `internal/session/runner.go`（移除 `ArbitratorResult`、`ArbitratorSessionConfig`、`RunArbitratorPhase` 别名，保留 `Work*` 别名待 `279b` 删除）；
     - 适配 `nib/session` 仲裁相关单测：
       - 将 `nib/session/issue100_max_output_tokens_test.go:740-795` 中的 `TestIssue100_CrossPhaseRecovery/RunArbitratorPhase` 迁至 `internal/session/arbitrator_runner_test.go`（原位替换为 `RunGenericPhase(ReadOnly: true)` 截断恢复子用例）；
       - 更新 `nib/session/preempt_turn_test.go` 中的 `openWiredArbitratorPhase` 改用 `prepareGenericPhase`/`openGenericPhaseSession`；
       - 更新 `nib/session/gates_read_budget_test.go:1021-1047`（`TestQCAndArbitratorPhaseDefaultsExemptReadCap` 中 `arbitrator-expert1-default` 与 `arbitrator-default-role` 两个子测试）改用 `prepareGenericPhase`（`ReadOnly: true`, `ReadOnlyExecMode: turngatedomain.ReadOnlyExecAllow`），并在 `internal/session/arbitrator_runner_test.go` 补齐 `RunArbitratorPhase` 读预算豁免单测。
  2. **参数化 `nib/session/protocol_tools.go` 通用工具构造原语（去 `"gatekeeper/QC"` 硬编码、防重复包装死锁、且保持 `279b` 前 100% 可编译）**：
     - 新增领域中立、工具名与描述均可参数化的 7 个构造原语（`description == ""` 时使用无 `sofa`/`gatekeeper`/`QC` 字样的中性默认描述；所有校验/拒绝/报错文案均插值传入的 `name` 而非硬编码 `ToolSofa*` 常量）：
       ```go
       func NewCheckpointTool(name, description string, gates *GateController, writablePaths []string) (runtime.HostToolSpec, runtime.ToolHandler)
       func NewPauseTool(name, description string, gates *GateController, writablePaths []string) (runtime.HostToolSpec, runtime.ToolHandler)
       func NewCompleteTool(name, description string, gates *GateController, writablePaths []string) (runtime.HostToolSpec, runtime.ToolHandler)
       func NewRequestDecisionTool(name, description string, gates *GateController) (runtime.HostToolSpec, runtime.ToolHandler)
       func NewPauseForHumanTool(name, description string, gates *GateController) (runtime.HostToolSpec, runtime.ToolHandler)
       func NewPostMessageTool(name, description string, gates *GateController) (runtime.HostToolSpec, runtime.ToolHandler)
       func NewEscalateTool(name, description string, gates *GateController, allowedFallbacks []string) (runtime.HostToolSpec, runtime.ToolHandler)
       ```
     - **TurnGate 注册与 nil 安全铁律**：每个 `New*Tool` 返回的 `ToolHandler` 均为已完成一次 `gates.WrapHostTool(...)` 包装的 handler（`gates == nil` 时返回未包装的原始校验 handler 保持 nil 安全，兼容 `previous_epoch_tools_test.go:171`），并在 `gates != nil` 时主动调用 `gates.RegisterHostToolSpec(spec)`（确保单独挂载 `NewCheckpointTool` 等工具时，`TurnGate` 仍准确感知 `RequiresNonHostDrain: true`）；
     - **迁改 `internal/session/qc_protocol_tools.go:169-185`（严防二次包装死锁）**：在 `WorkNegotiationProtocolTools` 中改调 `nibsession.NewRequestDecisionTool(ToolSofaRequestDecision, "Pause execution to ask the human operator a structured decision question, for example scope approval when a QC blocker cannot be soundly repaired inside the frozen scope.", gates)`，并将返回的 handler **直接赋给 `handlers[ToolSofaRequestDecision]`，严禁再次套一层 `gates.WrapHostTool`**（二次包装会导致 `activeHostTools` 双重递增，触发 `hostToolCompletionGateLocked` 永久拒绝）；随后删除 `nib/session/protocol_tools.go` 中的旧 `RequestDecisionToolSpec`/`RequestDecisionHandler`；
     - 保持 `WorkProtocolTools` 在 `nib/session/protocol_tools.go` 作为调用上述 `New*Tool` 的薄过渡封装（确保 `nib/session/runner.go` 中的 `prepareWorkPhase` 在分片 `279b` 之前持续编译与全绿）；
     - 将 7 个直接测 `WorkProtocolTools` 的 `nib/session` 单测文件（`checkpoint_watchdog_test.go`、`issue74_reconcile_test.go`、`apply_patch_move_reservation_test.go`、`issues92_94_gates_test.go`、`request_decision_issue167_test.go`、`slice238_qc_regression_test.go`、`slice238_round2_regression_test.go`）改用 `New*Tool` 原语直接装配工具。
- **严禁触碰的禁区**：
  - 严禁在本片删除 `WorkProtocolTools`、`WorkProtocolOptions`、`WorkProtocolExtension`、`GitExecutableModeSetter`、`GitignoreHost` 或 `RunWorkPhase`（留待 `279b` 配合 `RunGenericPhase` 生命周期对等升级一并迁出）；
  - 严禁在本片改动 `nib/session/gates.go`、`context_governor.go`、`path_scope.go`、`previous_epoch.go` 的 QC/Negotiation/ToolSofa* 策略（留待 `280`）；
  - 严禁触碰 `nib/session/gen/turngate` 或 TLA+ 模型，严禁 `nib/...` 导入 `internal/...`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Delete | `nib/session/arbitration_opinion.go` | 整体迁回 `internal/session/arbitration_opinion.go` |
| Modify | `nib/session/protocol_tools.go` | 移除 `Arbitrator*` 与 `RequestDecisionToolSpec`/`Handler`；新增 7 个 nil 安全且自动 `RegisterHostToolSpec` 的参数化 `New*Tool` 并让过渡 `WorkProtocolTools` 委派调用 |
| Modify | `nib/session/runner.go` | 移除 `ArbitratorSessionConfig`、`ArbitratorResult`、`RunArbitratorPhase` 及全部 `arbitrator*` 私有辅助函数 |
| Modify | `nib/session/read_budget.go` | 第 117 行移除 `ArbitratorOpinionToolName` 常量引用，改为过渡字面量 `"sofa_arbitrator_submit_opinion"`（待 `280` 注入化） |
| Create | `internal/session/arbitration_opinion.go` | 承接 `ArbitratorOpinion`、`ArbitratorEvidence`、`ValidateArbitratorOpinion`（复用 `arbitration.go` 既有 `normalizeFailedCriteria`） |
| Create | `internal/session/arbitrator_runner.go` | 承接 `ArbitratorOpinionState`、`ArbitratorProtocolTools`、`ArbitratorSessionConfig`、`ArbitratorResult` 与基于 `RunGenericPhase` 的 `RunArbitratorPhase` |
| Modify | `internal/session/arbitration.go` | 移除第 9–37 行全部 6 个 `Arbitrator*` 过渡别名及冗余 `nibsession` import |
| Modify | `internal/session/protocol_tools.go` | 移除 `ArbitratorOpinionState` 与 `ArbitratorProtocolTools` 过渡别名 |
| Modify | `internal/session/runner.go` | 移除 `ArbitratorResult`、`ArbitratorSessionConfig`、`RunArbitratorPhase` 过渡别名（保留 `Work*` 待 `279b` 删除） |
| Modify | `internal/session/qc_protocol_tools.go` | 改用 `nibsession.NewRequestDecisionTool` 保留协商文案并去除外层重复 `gates.WrapHostTool` |
| Create | `internal/session/arbitrator_runner_test.go` | 覆盖 `ValidateArbitratorOpinion`、`RunArbitratorPhase` 正反例、读预算豁免及迁入的 `Issue100` 截断恢复用例 |
| Modify | `nib/session/read_budget_test.go` | 第 247 行移除对 `ArbitratorOpinionToolName` 常量引用，改用中性/字面量工具名 |
| Modify | `nib/session/gates_read_budget_test.go` | 第 1021–1047 行将两个 `prepareArbitratorPhase` 子测试切换为 `prepareGenericPhase(ReadOnly: true)` |
| Modify | `nib/session/issue100_max_output_tokens_test.go` | 移除 `RunArbitratorPhase` 子测试（迁至 `internal/session`），原位改为 `RunGenericPhase(ReadOnly: true)` 截断恢复验证 |
| Modify | `nib/session/preempt_turn_test.go` | 移除 `ArbitratorSessionConfig`/`prepareArbitratorPhase`/`openArbitratorPhaseSession` 引用，改用通用只读 phase 构造 |
| Modify | `nib/session/checkpoint_watchdog_test.go` | 从 `WorkProtocolTools` 改用 `NewCheckpointTool`/`NewCompleteTool` 直接构造 |
| Modify | `nib/session/issue74_reconcile_test.go` | 从 `WorkProtocolTools` 改用 `New*Tool` 直接构造 |
| Modify | `nib/session/apply_patch_move_reservation_test.go` | 从 `WorkProtocolTools` 改用 `New*Tool` 直接构造 |
| Modify | `nib/session/issues92_94_gates_test.go` | 从 `WorkProtocolTools` 改用 `New*Tool` 直接构造 |
| Modify | `nib/session/request_decision_issue167_test.go` | 从 `WorkProtocolTools` 改用 `NewRequestDecisionTool` 直接构造 |
| Modify | `nib/session/slice238_qc_regression_test.go` | 从 `WorkProtocolTools` 改用 `New*Tool` 直接构造 |
| Modify | `nib/session/slice238_round2_regression_test.go` | 从 `WorkProtocolTools` 改用 `New*Tool` 直接构造 |

---

## 3. 实施要点与验收门禁

1. **复杂度与语义等价**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`New*Tool` 中拒绝消息必须插值传入的 `name` 而非 `ToolSofa*`；`NewCompleteTool` 默认描述严禁包含 `"gatekeeper"` 或 `"QC"`；`qc_protocol_tools.go` 严禁双重 `WrapHostTool`。
2. **残留审计**：完成后 `nib/session/*.go`（非测试）中 `ArbitratorOpinion`、`ArbitratorProtocolTools`、`RunArbitratorPhase`、`ArbitratorSessionConfig` 及 `"gatekeeper/QC"` 命中数均为 **`0`**。
3. **验收命令**：
   - `go test -race ./nib/session/... ./internal/session/... ./internal/worker/runner/... ./internal/actor/run/... ./internal/server/...`
   - `go test -tags with_tla -race ./nib/session/... -run TestTurnGateRegression`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
