# 分片 280c：`nib/session` 引入 `ProtocolToolNames`、迁出 `ToolSofa*`/`OutcomeQCCompleted` 并完成零命中清零

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§1、§2）与前置分片 [280b-extract-path-scope-previous-epoch-and-read-budget.md](./280b-extract-path-scope-previous-epoch-and-read-budget.md)。
> **所属阶段**：Stage 17 Track A（`nib` 去 `sofa` 领域化清理 —— `nib/session` 最终清零片）
> **前置依赖**：`280b`。
> **工作量预算**：`C=2, B=2, L=3 (nib/session 机械参数替换面 protocol_tools.go + checkpoint_watchdog.go(252) + remediation.go(193) + pseudo_tool.go(85) + read_budget.go + gates/gates_read_budget/turn_gate_adapter/path_scope/runner/recovery/diary 局部字面量与注释替换，预估净 Diff ~550–750 LOC), S=2, G=0 => SWU=9`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **在 `nib/session` 引入 `ProtocolToolNames` 并彻底删除 7 个 `ToolSofa*` 常量、`OutcomeQCCompleted` 与全部 `sofa_*`/`QC`/`.sofa` 硬编码字面量与注释**：
     - 在 `nib/session/protocol_tools.go` 定义领域中立 `ProtocolToolNames`、`DefaultProtocolToolNames()` 与 `(ProtocolToolNames).WithDefaults() ProtocolToolNames`（任意空字段自动补齐中性默认名，严禁空字符串逃逸），清理 `L401` 注释中的 `sofa_checkpoint`，删除全部 7 个 `ToolSofa*` 常量：
       ```go
       type ProtocolToolNames struct {
           Checkpoint      string // default "checkpoint"
           Pause           string // default "pause"
           Complete        string // default "complete"
           RequestDecision string // default "request_decision"
           PauseForHuman   string // default "pause_for_human"
           Escalate        string // default "escalate"
           PostMessage     string // default "post_message"
       }
       ```
     - 将 `ToolNames ProtocolToolNames` 接入 `GateControllerConfig` 与 `GenericPhaseConfig`；在 `NewGateController` 内规范化 `toolNames := cfg.ToolNames.WithDefaults()` 并同步调用 `readBucket.SetToolNames(toolNames)`；导出 nil 安全的 `(*GateController).ToolNames() ProtocolToolNames`（nil 时返回 `DefaultProtocolToolNames()`）；
     - 对齐 `279b` 导出签名：将 `FormatInterjectionsContext` 签名为 `FormatInterjectionsContext(items []HumanInterjection, pauseForHumanTool string) string`（`pauseForHumanTool == ""` 时回退 `DefaultProtocolToolNames().PauseForHuman`）；
     - 机械替换 `nib/session` 全部生产文件中的残余字面量、代码路径与注释：
       - `nib/session/gates.go`：删除 `L24` `OutcomeQCCompleted` 与 `L2478` `"sofa_read_mcp_resource"`（`L2474` 已放行 `HostToolReadOnly`）；将 `L56-57`（`unansweredHumanBoardMessageRejection` 常量改方法读 `g.toolNames.PostMessage`）、`L1505`/`L1522`/`L1587`（包级 `isExemptProtocolTool` → `g.isExemptProtocolToolLocked`）、`L1705`/`L1724`/`L2228`（`ToolSofaCheckpoint`/`ToolSofaPause` → `g.toolNames.*`）、`L1756`/`L2247`/`L2547`（`preToolHumanGateLocked`/`hostToolHumanGateLocked`/`FormatInterjectionsContext` → `g.toolNames.*`）、`L2458-2465`（`isExemptFromCheckpointGate` → `g.isExemptFromCheckpointGateLocked`）、`L2472-2479`（`isAllowedDuringHumanPause` → `g.isAllowedDuringHumanPauseLocked`）全部参数化；清理 `L17, 76, 87, 104, 113, 1557, 1564, 1570, 2208, 2227, 2392, 2455` 注释中的 `QC`/`sofa_*` 字样；
       - `nib/session/gates_read_budget.go`：`L509`（`recordFactActionLocked`）由 `isExemptProtocolTool` 改为 `g.isExemptProtocolToolLocked(input.ToolName)`；`L715, 718`（`postCommitStallAdvisoryLocked`）调用参数化后的 `g.postCommitStallHardWarning(calls)` / `g.postCommitStallSoftWarning(calls)`；
       - `nib/session/turn_gate_adapter.go`：由 `gates.go:1779`（`recordAllowedPreToolLocked`）将 `exemptProtocol := g.isExemptProtocolToolLocked(input.ToolName)` 透传给 `addPreToolSlot`/`buildPreToolMeta`（`L336` 不再调用包级 `isExemptProtocolTool`）；
       - `nib/session/checkpoint_watchdog.go`：全部 `ToolSofa*`（含 `L208-235` `postCommitStall{Hard,Soft}Warning`）切换为读取 `g.toolNames.*`；
       - `nib/session/read_budget.go`：新增 `SetToolNames(ProtocolToolNames)`；`isExemptProtocolToolLocked` 与 `formatProbationLockedDeny`（`L395-406`）改读 `b.toolNames.WithDefaults()`（防零值桶空串误匹配，且 `strings.TrimSpace(toolName) == ""` 恒返回 `false`）；包级 `IsExemptProtocolTool(toolName string)` 仅匹配 `DefaultProtocolToolNames()`；
       - `nib/session/remediation.go`：`L54` `IgnoreRuleToolName` 默认值改为 `"gitignore"`（保留 `internal/session/git_chmod.go:288` 覆写为 `ToolSofaGitignore`）；将全部 6 处包级常量/字面量文案（`L25` `remediationEscalationGuidance`、`L32` `remediationGraceDenialReason`、`L36` `pauseEscalationGuidance`、`L43` `pauseRequestedDenialReason`、`L47` `pauseRemediationGraceDenialReason`、`L186` `checkpointRequiredDenialReason` 裸 `"sofa_checkpoint"`）及 `L154`/`L158`/`L161-183` 全部改为基于 `ProtocolToolNames.WithDefaults()` 渲染；为 `RemediationOutcome` 新增私有 `toolNames ProtocolToolNames`（由 `RecordRemediableWorkspaceFailure` 自动填入）与导出 `GuidanceWithToolNames(names ProtocolToolNames) string`（`Guidance()` 委派至 `o.toolNames.WithDefaults()`）；清理 `L13, 31, 52, 68, 104` 注释中的 `sofa_*`/`Sofa` 字样；
       - `nib/session/pseudo_tool.go`：`pseudoToolCallNudgePrompt` 接收 `ProtocolToolNames` 替换全部 `ToolSofa*`；
       - `nib/session/runner.go`：`L539`（`handoffStatusSection`）改调 `FormatInterjectionsContext(pending, gates.ToolNames().PauseForHuman)`；`L1265`（`nextTurnPromptAfterResult`）向 `pseudoToolCallNudgePrompt` 透传 `p.Gates.ToolNames()`；`L1893`（`customTerminateToolName`）接收 `fallback string`（`toolNames.Complete`）；`mergePreTurnInterjections`（`L1920, 1929, 1931`）与 `pauseReminderPrompt`（由 `const` 改函数）/`checkpointReminderPrompt`/`humanPauseReminderPrompt` 及其全部调用点（`L1149, 1152, 1155, 1168, 1171, 1245, 1281, 1287, 1296`）改读 `toolNames.*`；清理 `L958`、`L1903-1906` 注释；
       - `nib/session/recovery.go`：`L258` 改调 `FormatInterjectionsContext(pending, r.gates.ToolNames().PauseForHuman)`；
       - `nib/session/path_scope.go`：清理 `L35, 37, 192, 299` 注释中的 `QC`/`/.sofa`/`.sofa` 字样；
       - `nib/session/diary.go`：清理 `L18, 275, 520` 注释中的 `sofa_*` 字样。
  2. **将 7 个 `ToolSofa*` 常量、`OutcomeQCCompleted` 与默认包装迁回 `internal/session`（零破坏存量 `sofa` 调用方与单测）**：
     - 在 `internal/session/protocol_tools.go` 本地定义全部 7 个 `ToolSofa*` 常量（替换原 `nibsession.ToolSofa*` 别名）；
     - 在 `internal/session/gates.go` 本地定义 `const OutcomeQCCompleted OutcomeStatus = "qc_completed"`（替换原 `nibsession.OutcomeQCCompleted` 别名）、导出 `SofaProtocolToolNames() nibsession.ProtocolToolNames`，并包装本地 `NewGateController(cfg)` 在 `cfg.ToolNames == (nibsession.ProtocolToolNames{})` 时自动填入 `SofaProtocolToolNames()`（确保 `internal/session/{gates_test.go, session_test.go, remediation_test.go}` 与 `internal/worker/runner` 全量调用方零回归）；
     - 在 `internal/session/work_runner.go`、`internal/session/arbitrator_runner.go` 以及 **`internal/session/qc_runner.go` 全部 3 处 `RunGenericPhase` 入口**（`buildQCGenericPhaseConfig` `L171`、`RunWorkNegotiationTurn` `L254`、`RunQCNegotiationTurn` `L310`）显式透传 `ToolNames: SofaProtocolToolNames()`；
     - 更新 `internal/session/remediation_test.go:196-205` 直接结构体字面量用例改调 `GuidanceWithToolNames(SofaProtocolToolNames())`。
  3. **迁移 `nib/session` 中全部 16 个受影响单测文件改用中性 `DefaultProtocolToolNames()` 与自定义只读 `OutcomeStatus`**：
     - 覆盖 `read_budget_test.go`（`L191`, `L237-243` + 补充 `SetToolNames` 与 `formatProbationLockedDeny` 自定义工具名断言）及以下其余 15 个单测文件，保持 `-tags with_tla` 全绿。
- **严禁触碰的禁区**：
  - 严禁触碰 `nib/session/gen/turngate`（已形式化验证）或任何 TLA+ 模型；
  - 严禁修改 `nib/tool/runtime/mcp_resource.go` 或 `nib/{checkpoint,spec,sandbox,worker}`（留待 `281`–`285`）；
  - 严禁 `nib/...` 导入 `internal/...`（死守 `[NIB001]`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/session/protocol_tools.go` | 新增 `ProtocolToolNames`/`DefaultProtocolToolNames()`/`WithDefaults()`；删除 7 个 `ToolSofa*` 常量并清理 `L401` 注释 |
| Modify | `nib/session/gates.go` | 接入 `ToolNames`、导出 nil 安全 `ToolNames()` 与新签名 `FormatInterjectionsContext`；删除 `OutcomeQCCompleted` 与 `"sofa_read_mcp_resource"`，清理全部 6 处代码与 12 处注释 |
| Modify | `nib/session/gates_read_budget.go` | `L509` 改调 `g.isExemptProtocolToolLocked`；`L715`/`L718` 改调参数化 `postCommitStall{Hard,Soft}Warning` |
| Modify | `nib/session/turn_gate_adapter.go` | `L336` 改用 `gates.go:1779` 透传的 `exemptProtocol` 布尔值，不再调包级 `isExemptProtocolTool` |
| Modify | `nib/session/checkpoint_watchdog.go` | 全部 `ToolSofa*`（含 `L208-235`）切换为读取 `g.toolNames.*` |
| Modify | `nib/session/read_budget.go` | 新增 `SetToolNames`；`isExemptProtocolToolLocked` 与 `formatProbationLockedDeny` 改读 `b.toolNames.WithDefaults()` |
| Modify | `nib/session/remediation.go` | `IgnoreRuleToolName` 默认改 `"gitignore"`；全部 6 处文案函数化读取 `ProtocolToolNames`；新增 `GuidanceWithToolNames` 并清理注释 |
| Modify | `nib/session/pseudo_tool.go` | `pseudoToolCallNudgePrompt` 接收 `ProtocolToolNames` 替换全部 `ToolSofa*` |
| Modify | `nib/session/runner.go` | 透传 `ToolNames`；更新 `L539`/`L1265`/`L1893` 及全部提醒文案调用点并清理 `L958`/`L1903-1906` 注释 |
| Modify | `nib/session/recovery.go` | `L258` 改调 `FormatInterjectionsContext(pending, r.gates.ToolNames().PauseForHuman)` |
| Modify | `nib/session/path_scope.go` | 清理 `L35`/`L37`/`L192`/`L299` 注释中的 `QC`/`/.sofa`/`.sofa` 字样 |
| Modify | `nib/session/diary.go` | 清理 `L18`/`L275`/`L520` 注释中的 `sofa_*` 字样 |
| Modify | `internal/session/protocol_tools.go` | 本地定义 7 个 `ToolSofa*` 常量替换 `nibsession` 别名 |
| Modify | `internal/session/gates.go` | 本地定义 `OutcomeQCCompleted`、`SofaProtocolToolNames()` 与默认填充 `ToolNames` 的 `NewGateController` 包装 |
| Modify | `internal/session/work_runner.go` | 显式透传 `ToolNames: SofaProtocolToolNames()` |
| Modify | `internal/session/qc_runner.go` | 全部 3 处入口（`L171`/`L254`/`L310`）显式透传 `ToolNames: SofaProtocolToolNames()` |
| Modify | `internal/session/arbitrator_runner.go` | 显式透传 `ToolNames: SofaProtocolToolNames()` |
| Modify | `internal/session/remediation_test.go` | `L196-205` 直接结构体字面量用例改调 `GuidanceWithToolNames(SofaProtocolToolNames())` |
| Modify | `nib/session/read_budget_test.go` | `L191`/`L237-243` 切换为 `DefaultProtocolToolNames()`，新增 `SetToolNames` 与 `formatProbationLockedDeny` 自定义名断言 |
| Modify | `nib/session/checkpoint_watchdog_test.go` | `ToolSofa*` 切换为 `DefaultProtocolToolNames()` |
| Modify | `nib/session/gates_read_budget_test.go` | `ToolSofa*` 切换为 `DefaultProtocolToolNames()` |
| Modify | `nib/session/issues92_94_gates_test.go` | `ToolSofa*` 切换为 `DefaultProtocolToolNames()` |
| Modify | `nib/session/request_decision_issue167_test.go` | `ToolSofaRequestDecision` 切换为 `DefaultProtocolToolNames().RequestDecision` |
| Modify | `nib/session/issue74_reconcile_test.go` | `ToolSofaCompleteWork` 切换为 `DefaultProtocolToolNames().Complete` |
| Modify | `nib/session/apply_patch_move_reservation_test.go` | `ToolSofaCompleteWork` 切换为 `DefaultProtocolToolNames().Complete` |
| Modify | `nib/session/slice238_qc_regression_test.go` | `ToolSofaCompleteWork` 切换为 `DefaultProtocolToolNames().Complete` |
| Modify | `nib/session/slice238_round2_regression_test.go` | `ToolSofaCompleteWork` 切换为 `DefaultProtocolToolNames().Complete` |
| Modify | `nib/session/close_timeout_test.go` | `ToolSofa*` 切换为 `DefaultProtocolToolNames()`，`OutcomeQCCompleted` 换中性只读态 |
| Modify | `nib/session/context_handoff_test.go` | `ToolSofa*` 切换为 `DefaultProtocolToolNames()` |
| Modify | `nib/session/recent_diary_test.go` | `ToolSofaCheckpoint` 切换为 `DefaultProtocolToolNames().Checkpoint` |
| Modify | `nib/session/issue82_orphaned_tool_output_test.go` | `ToolSofa*` 切换为 `DefaultProtocolToolNames()` |
| Modify | `nib/session/issue100_max_output_tokens_test.go` | `ToolSofa*` 切换为 `DefaultProtocolToolNames()`，`OutcomeQCCompleted` 换中性只读态 |
| Modify | `nib/session/turn_gate_regression_test.go` | `ToolSofa*` 切换为 `DefaultProtocolToolNames()`（保持 `-tags with_tla` 全绿） |
| Modify | `nib/session/pseudo_tool_test.go` | 适配 `ProtocolToolNames` 参数 |

---

## 3. 实施要点与验收门禁

1. **复杂度与默认值安全**：所有修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`ProtocolToolNames.WithDefaults()` 与空串早退（`strings.TrimSpace(toolName) == ""` 恒返 `false`）确保零值桶或未配置工具名绝不误匹配。
2. **`nib/session` 100% 领域清零终审门禁**：完成后对 `nib/session/*.go`（排除 `*_test.go`）执行大小写不敏感 grep：`sofa_`、`ToolSofa`、`/.sofa`、`\.sofa`、`qc`、`Arbitrator`、`expert1`、`expert2`、`OutcomeQCCompleted`、`InterjectionTargetQC` 命中数必须全部为 **`0`**。
3. **验收命令**：
   - `go test -race ./nib/session/... ./internal/session/... ./internal/worker/runner/... ./internal/server/...`
   - `go test -tags with_tla -race ./nib/session/... -run TestTurnGateRegression`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
