# 分片 279b：补齐 `RunGenericPhase` 全生命周期能力并剥离 `Work` 阶段驱动与 Git 工具接口

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§1、§2）与前置分片 [279a-extract-arbitrator-and-generic-protocol-tools.md](./279a-extract-arbitrator-and-generic-protocol-tools.md)。
> **所属阶段**：Stage 17 Track A（`nib` 去 `sofa` 领域化清理）
> **前置依赖**：`279a`。
> **工作量预算**：`C=3, B=2, L=3 (nib/session/{runner.go(~1,750), protocol_tools.go(~820)} + internal/session/{git_chmod.go(290), previous_epoch_tools.go(390)} ≈ 3,250 LOC), S=2, G=0 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **补齐 `nib/session/runner.go` 中 `GenericPhaseConfig` / `GenericPhaseResult` / `RunGenericPhase` 的完整 Work 生命周期对等能力（零回归保护 `qc_runner.go` 与 `arbitrator_runner.go`）**：
     - **`GateControllerConfig` 透传字段补齐**：在 `GenericPhaseConfig` 新增并透传 `CheckpointEveryRounds`、`CheckpointToolCalls`、`CheckpointInterval`、`NoChangeCheckpointSoftThreshold`、`NoChangeCheckpointHardThreshold`、`ReadOnlyCallCap`、`PostCommitStallSoftThreshold`、`PostCommitStallHardThreshold`、`WritablePaths`（同时传给 `buildCustomAndMCPTools`，不再传 `nil`）、`InitialRecentDiaries`、`InitialUnrepliedHumanCount`、`BoardHooks`、`PauseRequested`；当 `!cfg.ReadOnly` 时透传 `cfg.BaseSession.PermissionMode`；
     - **自定义终止工具顺序与 `NativeTerminalTool` 覆写规则**：在 `prepareGenericPhase`（非 `NegotiationOnly`）中**先调用 `buildCustomAndMCPTools`** 获得 `hasCustomTerminate`，新增可选回调 `BuildProtocolToolsWithContext func(gates *GateController, ptCtx ProtocolToolsContext) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler)`（`type ProtocolToolsContext struct { HasCustomTerminate bool }`，非空时优先于既有 `BuildProtocolTools`）；将 `HasCustomTerminate` 透传给 `turnLoopParams`；`opened.terminalTool` 初始取 `cfg.NativeTerminalTool`，**当 `setup.hasTerminate` 为真时无条件覆写为 `customTerminateToolName(cfg.ToolBindings)`**，并将 `opened.terminalTool` 传入 `turnLoopParams.NativeTerminalTool`；
     - **返回值与恢复摘要解析（保护只读角色零泄漏）**：
       - `GenericPhaseResult` 新增 `Diaries []DiaryInput`（由 `setup.gates.Diaries()` 填充，**即使 `err != nil` 也必须填充 `SessionID`/`Diaries`/`QuotaRemaining`**）；
       - 保留领域无关的 `effectiveDiarySummary(gates *GateController, role, fallback string) string` 在 `nib/session/runner.go` 内（复用包内 `isReadOnlyCheckpointRole` 与 `gates.isReadOnlyRole()`，与 `sessionRecovery.latestDiarySummary()` 保持单一真源，严防 `qc`/`expert1`/`expert2` 泄漏回退摘要）；`GenericPhaseConfig` 新增 `DiarySummary string` 与可选覆写 `BuildDiarySummary func(gates *GateController, role, fallback string) string`（为 `nil` 时默认调用 `effectiveDiarySummary`），由 `openGenericPhaseSession` 统一注入 `OpenWithRetry`、`DiarySummaryInSystemPrompt`、`newSessionRecovery` 与 `newSessionReopenerWithSummary`；
     - **基线探针、被动压缩与水位切换导出**：
       - `GenericPhaseConfig` 新增 `SeedWorkspaceBaseline bool`、`EnablePassiveCompactionRecovery bool`、`AllowHumanPause bool`、`BuildContinuationPrompt func(gates *GateController, acc TurnAccounting, hasCustomTerminate bool) string`、`BuildHandoffPromptWithContext func(ctx context.Context, gates *GateController, forcedLedgerHandoff bool) string`；
       - 在 `openGenericPhaseSession` 中严格保证 **`setup.relay.set(emit)` 在 `if cfg.SeedWorkspaceBaseline { setup.gates.SeedWorkspaceBaseline(ctx) }` 之前执行**，避免基线探针警告被静默丢弃；
       - `newPhaseSessionEmitter` 增加 `enablePassiveCompaction bool` 参数，使**初始会话与水位切换后的新会话**在 `ObserveSessionEvent` 返回 `true` 时均调用 `setup.gates.EnqueueCompactionRecoverySnapshot()`；
       - `RunGenericPhase` 在 `cfg.BuildHandoffPromptWithContext != nil || cfg.BuildHandoffPrompt != nil` 时绑定 `RotateForContextHandoff`（优先调用 `BuildHandoffPromptWithContext`）；
       - 导出 `BuildWatermarkHandoffPrompt(initialPrompt string, gates *GateController, snap WorkspaceSnapshot, forcedLedgerHandoff bool) string`（保留其内部 `handoffFactsSection`/`handoffWorkspaceChangesSection`/`handoffStatusSection` 为活跃代码，避免 `unused` linter 报错并供 `work_runner.go` 与单测直接复用；注：`(*GateController).SampleHandoffWorkspaceSnapshot` 已在 `nib/session/gates.go:960` 导出，无需重复导出）；按需导出 `FormatInterjectionsContext`；
     - **续跑提示优先级与 `InterjectionPolicy` 负向默认值（零回归 `qc_runner.go`）**：
       - `defaultContinuationPromptForTurn` 明确三级优先级：`p.ProtocolReminder`（原样返回）→ `p.BuildContinuationPrompt`（返回后再经 `appendGateRecentDiarySummary(..., p.Gates)` 包装）→ 领域中立兜底文案（零 `sofa_*` 字样，同样经 `appendGateRecentDiarySummary` 包装）；
       - `GenericPhaseConfig` 新增负向默认结构体 `InterjectionPolicy`（零值 `SuppressWaitForConfirmation == false` 表示默认开启确认门控，与 `SuppressHumanBoardGate` 一致）：
         ```go
         type InterjectionPolicy struct {
             SuppressWaitForConfirmation bool
             ScopeGuidance               string
         }
         ```
         在 `RunGenericPhase` 中为未改动的 `internal/session/qc_runner.go` 保留过渡规则：当 `cfg.IsQC == true && policy.ScopeGuidance == ""` 时，自动解析为 `SuppressWaitForConfirmation = true` 及既有 QC 审查范围文案（直至分片 `280` 移除 `IsQC`），并将解析后的 `InterjectionPolicy` 经 `turnLoopParams` 透传给全部 3 处 `mergePreTurnInterjections` 调用点（`firstTurnPrompt`、`nextTurnPromptAfterResult`、`outputTruncationContinuationPrompt`）。
  2. **将 `Work` 协议工具组、Git 主机接口与 `RunWorkPhase` 整体迁出 `nib/session` 至 `internal/session`**：
     - 从 `nib/session/protocol_tools.go` 移除 `WorkProtocolOptions`、`WorkProtocolTools`、`baseWorkProtocolTools`、`WorkProtocolExtension`、`RegisterWorkProtocolExtension`、`registeredWorkProtocolExtensions`、`workProtocolExtensionMu`、`workProtocolExtensions`、`GitExecutableModeSetter`、`GitignoreHost` 及由此不再使用的 `sync`/`nibspec` import；
     - 新建 `internal/session/work_protocol_tools.go` 承接上述符号（`WorkProtocolTools` 调用 `279a` 引入的 `nibsession.New*Tool` 与既有 `ToolSofa*` 常量，并显式传入 `sofa` 专属描述如 `"Signal that all requested work is complete and ready for gatekeeper/QC verification."`）；
     - 将 `GitExecutableModeSetter` 与 `GitignoreHost`（返回类型使用已导入的 `git.GitignoreReadResult` / `git.GitignoreUpdateResult`）直接定义在 `internal/session/git_chmod.go`（移除旧 `nibsession` 别名），并将 `internal/session/git_chmod.go:287` 与 `internal/session/previous_epoch_tools.go:90` 中的 `nibsession.RegisterWorkProtocolExtension(...)` 改为本地 `RegisterWorkProtocolExtension(...)`；
     - 从 `nib/session/runner.go` 移除 `WorkSessionConfig`、`WorkResult`、`RunWorkPhase`、`driveWorkPhase`、`prepareWorkPhase`、`openWorkPhaseSession`、`newWorkSessionEmitter`、`rotateSessionForContextHandoff`、`openFreshHandoffSession`、`workPhaseResult`、`workContinuationPrompt` 及 `collectAgentEscalatedFallbacks`；
     - 新建 `internal/session/work_runner.go` 承接 `WorkSessionConfig`、`WorkResult`、`collectAgentEscalatedFallbacks`、`workContinuationPrompt` 与基于 `nibsession.RunGenericPhase` 的 `RunWorkPhase`：保留 `if cfg.Opener == nil { return WorkResult{}, errors.New("work session opener is required") }`，完整映射 `AllowHumanPause: true`、`EnableRecovery: true`、`RecoveryRole: cfg.SessionRole`、`SeedWorkspaceBaseline: true`、`EnablePassiveCompactionRecovery: true`、`NativeTerminalTool: ToolSofaCompleteWork`、`DiarySummary: cfg.DiarySummary`、`BuildProtocolToolsWithContext`、`BuildContinuationPrompt`、`BuildHandoffPromptWithContext`（调用 `gates.SampleHandoffWorkspaceSnapshot(ctx)` + `nibsession.BuildWatermarkHandoffPrompt`），并在 `err != nil` 时完整回填 `WorkResult{SessionID, Diaries, QuotaRemaining}`；
     - 清理 `internal/session/protocol_tools.go` 中已迁回的 `WorkProtocolOptions`/`WorkProtocolTools` 别名，并 **Delete** 已清空的过渡文件 `internal/session/runner.go`。
  3. **完整迁移剩余 `RunWorkPhase` / `WorkProtocolTools` 单测**：
     - 迁移 `nib/session` 中 8 个单测文件至 `RunGenericPhase` / `prepareGenericPhase` / `openGenericPhaseSession` / `New*Tool`（其中 `issue82`/`issue100`/`recent_diary` 相关用例必须显式设置 `EnableRecovery: true`）：
       - `nib/session/gates_read_budget_test.go` 全部 4 处：`L168`（`WorkProtocolTools` -> `NewCheckpointTool`）、`L411`（`prepareWorkPhase` -> `prepareGenericPhase`）、`L1791`（`RunWorkPhase` -> `RunGenericPhase` with `SeedWorkspaceBaseline: true`）、`L2385`（适配 `preempt_turn_test.go` 通用 helper）；
       - `nib/session/issue82_orphaned_tool_output_test.go` 全部 `RunWorkPhase` 用例及 `L623`（`WorkProtocolTools` -> `NewCompleteTool`）；
       - `nib/session/close_timeout_test.go`、`context_handoff_test.go`、`issue100_max_output_tokens_test.go`、`recent_diary_test.go`、`turn_gate_regression_test.go`、`preempt_turn_test.go`；
     - 新增 `internal/session/work_runner_test.go` 验证 `RunWorkPhase` 端到端闭环（`WorkProtocolExtension` 挂载 `git_chmod`/`previous_epoch`、基线探针警告、`SESSION_NOT_FOUND` 摘要回退、80% 水位切换、被动压缩恢复及 `err != nil` 返回体保留）。
- **严禁触碰的禁区**：
  - 严禁在本片修改 `internal/session/qc_runner.go`（保留 `GenericPhaseConfig.IsQC` 与 `qcTurnPrompt` 兼容直至分片 `280` 统一替换）；
  - 严禁在本片大规模改动 `nib/session/gates.go`、`context_governor.go`、`path_scope.go`、`previous_epoch.go`（留待分片 `280`）；
  - 严禁触碰 `nib/session/gen/turngate` 或 TLA+ 模型，严禁 `nib/...` 导入 `internal/...`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/session/runner.go` | 补齐 `GenericPhaseConfig`/`GenericPhaseResult`/`RunGenericPhase` 对等能力并导出 `BuildWatermarkHandoffPrompt`；移除全部 `Work*` 阶段驱动与 `collectAgentEscalatedFallbacks` |
| Modify | `nib/session/protocol_tools.go` | 移除 `WorkProtocol*`、`workProtocolExtension*`、`GitExecutableModeSetter`、`GitignoreHost` 及冗余 import |
| Modify | `nib/session/gates.go` | 导出 `FormatInterjectionsContext`（若外部 handoff 组装需要，不改其他策略逻辑） |
| Create | `internal/session/work_protocol_tools.go` | 承接 `WorkProtocolOptions`、`WorkProtocolTools`（复用 `nibsession.New*Tool`）、`WorkProtocolExtension` 与 `RegisterWorkProtocolExtension` |
| Create | `internal/session/work_runner.go` | 承接 `WorkSessionConfig`、`WorkResult`、`collectAgentEscalatedFallbacks`、`workContinuationPrompt` 与基于 `nibsession.RunGenericPhase` 的 `RunWorkPhase` |
| Modify | `internal/session/git_chmod.go` | 本地定义 `GitExecutableModeSetter`/`GitignoreHost` 替换 `nibsession` 别名；第 287 行改为本地 `RegisterWorkProtocolExtension` |
| Modify | `internal/session/previous_epoch_tools.go` | 第 90 行改为本地 `RegisterWorkProtocolExtension` |
| Modify | `internal/session/protocol_tools.go` | 移除 `WorkProtocolOptions` 与 `WorkProtocolTools` 过渡别名 |
| Delete | `internal/session/runner.go` | 所有过渡别名（`Arbitrator*` + `Work*`）已迁回本地实现，整文件删除 |
| Create | `internal/session/work_runner_test.go` | 验证 `RunWorkPhase` 协议工具、扩展挂载、基线探针、摘要回退、水位切换、被动压缩与错误保留 |
| Modify | `nib/session/close_timeout_test.go` | 切换为 `RunGenericPhase` + `New*Tool` |
| Modify | `nib/session/context_handoff_test.go` | 切换为 `RunGenericPhase` + `BuildWatermarkHandoffPrompt` |
| Modify | `nib/session/issue100_max_output_tokens_test.go` | 剩余 `RunWorkPhase` 子用例切换为 `RunGenericPhase(EnableRecovery: true)` |
| Modify | `nib/session/issue82_orphaned_tool_output_test.go` | `RunWorkPhase` 切换为 `RunGenericPhase(EnableRecovery: true)`，且 `L623` `WorkProtocolTools` 切换为 `NewCompleteTool` |
| Modify | `nib/session/recent_diary_test.go` | 切换为 `RunGenericPhase(EnableRecovery: true)` + `InitialRecentDiaries` |
| Modify | `nib/session/turn_gate_regression_test.go` | 切换为 `RunGenericPhase` + `New*Tool`（保持 `-tags with_tla` 全绿） |
| Modify | `nib/session/preempt_turn_test.go` | 切换 `openWiredWorkPhase` 为 `prepareGenericPhase`/`openGenericPhaseSession` |
| Modify | `nib/session/gates_read_budget_test.go` | 全部 4 处（`L168`、`L411`、`L1791`、`L2385`）切换为 `NewCheckpointTool`/`prepareGenericPhase`/`RunGenericPhase` |

---

## 3. 实施要点与验收门禁

1. **复杂度与零回归**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；严禁在 `internal/session/work_runner.go` 复制 `driveTurnLoop` 或重试恢复循环；`qc_runner.go` 未改动下 `mergePreTurnInterjections` 与只读角色摘要隔离必须 100% 保持原行为。
2. **残留与死代码审计**：完成后 `nib/session/*.go`（非测试）中 `RunWorkPhase`、`WorkSessionConfig`、`WorkProtocolTools`、`WorkProtocolExtension`、`GitExecutableModeSetter`、`GitignoreHost` 命中数均为 **`0`**，且 `golangci-lint`（含 `unused`）零告警。
3. **验收命令**：
   - `go test -race ./nib/session/... ./internal/session/... ./internal/worker/runner/...`
   - `go test -tags with_tla -race ./nib/session/... -run TestTurnGateRegression`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
