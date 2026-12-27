# 分片 280a：`nib/session` 剥离 `QC` / `Negotiation` / `Handoff` 角色与提示词策略为注入接口

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§1、§2）与前置分片 [279b-extract-work-runner-and-work-protocol-from-nib-session.md](./279b-extract-work-runner-and-work-protocol-from-nib-session.md)。
> **所属阶段**：Stage 17 Track A（`nib` 去 `sofa` 领域化清理）
> **前置依赖**：`279b`。
> **工作量预算**：`C=3, B=2, L=3 (核心策略注入面 gates.go(2570) + context_governor.go(328) + checkpoint_watchdog.go(252) + recovery.go(286) + runner.go IsQC段(~200) + qc_runner.go(410) ≈ 3,846 LOC，另有 1–2 行调用点适配，预估净 Diff ~550–650 LOC), S=2, G=0 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **将 `nib/session/gates.go`、`gates_read_budget.go`、`context_governor.go`、`checkpoint_watchdog.go`、`recovery.go` 中的 QC / Handoff / Negotiation 硬编码策略改为注入配置**：
     - 在 `GateControllerConfig` 新增 `HandoffPolicy`、`NegotiationPolicy`、`ReadOnlyCheckpointRole bool` 与 `NoChangeGuidanceNote string`：
       ```go
       type HandoffPolicy struct {
           // StructuredHandoffOnly 表示角色通过专用结构化交接工具完成 80% 水位交接；
           // 为 true 时强制 governor.SetExemptReadOnly(false)（即使 ReadOnlyCheckpointRole 或 PermissionMode=="read_only" 亦允许触发水位切换）。
           StructuredHandoffOnly    bool
           // MaxRotations 覆写 ContextGovernor 最大交接轮换次数（<=0 时沿用 governor 默认值）。
           MaxRotations             int
           // 以下 5 项提示/拒绝文案为空时全部回落到领域中立默认文案（严禁包含 sofa_* 或 QC 字样）：
           DrainingAdvisory         string
           TurnPromptGuidance       string // 为空时默认回落至 DrainingAdvisory
           ReadOnlyDenyReason       string
           GraceExhaustedDenyReason string
           CheckpointReadyDenyReason string
           // ExemptTools 允许在排空阶段继续调用的工具名白名单（同时作用于 preToolHandoffGateLocked 与 hostToolHandoffGateLocked）。
           ExemptTools              []string
       }

       type NegotiationPolicy struct {
           // ToolLockDenialReason 为 PreToolUse 拒绝文案（为空使用中性默认文案）。
           ToolLockDenialReason     string
           // HostToolLockDenialReason 为 WrapHostTool 拒绝文案模板/前缀（为空使用包含 "negotiation phase active" 的中性默认文案）。
           HostToolLockDenialReason string
           // AllowedHostTools 在 NegotiationOnly 模式下允许调用的宿主工具名白名单；
           // 重要安全约束：为空时仅放行 kind == HostToolNegotiation（绝不可放行 HostToolHandoff，防止漏放 pause_for_human / pause / escalate）。
           AllowedHostTools         []string
       }
       ```
     - 在 `GateController` 提供：
       - nil 安全的 `IsReadOnlyCheckpointRole() bool`、`SetReadOnlyCheckpointRole(readOnly bool)`（在 `SetSessionRole` 中移除 `isQCHandoffRole`/`isReadOnlyCheckpointRole` 分支，改为 `SetReadOnlyCheckpointRole(true)` 清空 `recentDiaries` 与切换策略）；
       - `StructuredHandoffOnly() bool`、`SetNoChangeGuidanceNote(note string)`（取代 `qcListIssuesAvailable`/`SetQCListIssuesAvailable`）；
       - `HandoffPromptGuidance() string`（取代 `QCHandoffPromptGuidance()`：当 `StructuredHandoffOnly && handoffDrainingLocked() && !governor.HandoffCheckpointReady()` 时，取 `TurnPromptGuidance` 默认 `DrainingAdvisory`，**并在 `governor.HandoffGraceRemaining() <= 0` 时追加 `"\n" + GraceExhaustedDenyReason`**，保留宽限耗尽升级语义）；
       - 将 `isHostToolExemptFromHandoff` 改为持锁方法，联合检查 `g.handoffPolicy.ExemptTools`、`isExemptProtocolTool(toolName)` 与豁免 `HostToolKind`；同步在 `preToolHandoffGateLocked` 放行 `ExemptTools`；
       - 在 `nib/session/gates_read_budget.go:175-177` 改调 `g.negotiationToolLockDenialReasonLocked()`；在 `L775-785`（`removePendingHandoffAdvisoryLocked`）改为清除当前生效的 `g.handoffDrainingAdvisoryLocked()` 及中性默认文案（防止压缩/代际推进后泄漏注入的 `DrainingAdvisory`）；
       - 在 `nib/session/checkpoint_watchdog.go:109` 改为检查 `g.readOnlyCheckpointRole`，在 `L172-177`（`noChangeGuidance`）改为在 `strings.TrimSpace(g.noChangeGuidanceNote) != ""` 时拼接 `" " + g.noChangeGuidanceNote`（移除硬编码 `sofa_qc_list_issues` 字符串）；
       - 在 `nib/session/recovery.go:266`（`latestDiarySummary`）改调 `r.gates.IsReadOnlyCheckpointRole()`；
       - **过渡边界声明**：`nib/session/checkpoint_watchdog.go:71-78` 的私有 `isReadOnlyCheckpointRole` 仍被 `nib/session/read_budget.go:89` 调用，本片**暂留该私有函数专供 `read_budget.go:89` 编译**，由紧邻分片 `280b` 随 `read_budget.go` 一并彻底删除；
       - 在 `nib/session/context_governor.go` 移除 `DefaultMaxQCHandoffRotations`、`qcHandoffDrainingAdvisory` 与含 `sofa_checkpoint` 的 `handoffDrainingAdvisory`，改为中性默认常量；从 `nib/session/gates.go` 与 `protocol_tools.go` 移除 `NegotiationToolLockDenialReason`、`isReadOnlyQCSessionRole`、`IsReadOnlyQCSessionRole`、`isQCHandoffRole`、`SetQCListIssuesAvailable`、`QCHandoffPromptGuidance` 及 2 条 `qcHandoff*` 常量（保留已领域中立的 `handoffCheckpointReadyDenyReason` 并将 `handoffReadOnlyDenyReason`/`handoffGraceExhaustedDenyReason` 改为不含 `sofa_checkpoint` 的中性默认文案，确保 `issues92_94_gates_test.go:121,134` 零破坏）。
  2. **彻底移除 `nib/session/runner.go` 中的 `IsQC`（全部 5 处调用点）**：
     - 在 `GenericPhaseConfig` 新增 `PreTurnPrompt func(gates *GateController, prompt string) string` 与 `OutputTruncationGuidance string`，并透传 `ReadOnlyCheckpointRole`、`HandoffPolicy`、`NegotiationPolicy`、`NoChangeGuidanceNote`；
     - 同步处理 `runner.go` 全部 5 处 `IsQC` 逻辑：
       1. `qcTurnPrompt` / `appendQCHandoffPromptGuidance` → 替换为调用 `p.PreTurnPrompt`（保留 `p.seedPrompt` 首次重试重放逻辑）；
       2. `outputTruncationPhaseGuidance`（`L1133-1139` 含硬编码 `sofa_qc_submit_verdict`）→ 改为优先使用 `p.OutputTruncationGuidance`，删除 `case p.IsQC:`；
       3. `handleTurnPreemption`（`L1218-1220`）→ 在 `TurnPreemptContextHandoff` 分支无条件设置 `p.seedPrompt = prompt`（首次 turn 成功后即在 `L1022` 清空，同时保护 Work 与 QC 切换重试）；
       4. `firstTurnPrompt`（`L1247`）与 `continuationPromptForGateState`（`L1288`）→ 将 `!p.IsQC` 改为 `!(p.Gates != nil && p.Gates.IsReadOnlyCheckpointRole())`；
       5. 删除 `279b` 在 `RunGenericPhase` 中为 `qc_runner.go` 保留的临时 `if cfg.IsQC && policy.ScopeGuidance == ""` 过渡分支，并删除 `GenericPhaseConfig.IsQC` 与 `turnLoopParams.IsQC`。
  3. **将 `sofa` 专属 QC / Negotiation / Handoff 策略迁回 `internal/session` 并保持 100% 行为等价**：
     - 在 `internal/session/gates.go` 本地定义 `DefaultMaxQCHandoffRotations = 2`、`NegotiationToolLockDenialReason`、`IsReadOnlyQCSessionRole(role string) bool`、`SofaWorkHandoffPolicy()`、`SofaQCHandoffPolicy()`、`SofaWorkNegotiationPolicy()`（精确保留含 `ToolSofaQCRespondReview` 的拒绝文案与白名单 `[ToolSofaQCRespondReview, ToolSofaRequestDecision]`）；更新 `internal/session/git_chmod.go:47,78`、`gitignore.go:22,50`、`qc_runner.go:154` 改调本地 `IsReadOnlyQCSessionRole`；
     - 更新 `internal/session/qc_runner.go`：
       - `RunQCPhase` 移除 `IsQC: true`，注入 `ReadOnlyCheckpointRole: true`、`HandoffPolicy: SofaQCHandoffPolicy()`（含 `StructuredHandoffOnly: true`、`MaxRotations: DefaultMaxQCHandoffRotations` 与原 QC 排空/宽限/完成文案）、`InterjectionPolicy{SuppressWaitForConfirmation: true, ScopeGuidance: sofaQCInterjectionScopeGuidance}`、`PreTurnPrompt`（拼接 `gates.HandoffPromptGuidance()`）与 `OutputTruncationGuidance`（原含 `sofa_qc_submit_verdict` 的 QC 截断续跑文案）；
       - `RunWorkNegotiationTurn`（`qc_runner.go:254-308`）注入 `NegotiationPolicy: SofaWorkNegotiationPolicy()`；
       - `RunQCNegotiationTurn`（`qc_runner.go:310-360`）注入 `ReadOnlyCheckpointRole: true` 与 `InterjectionPolicy{SuppressWaitForConfirmation: true}`；
     - 更新 `internal/session/qc_protocol_tools.go:114`（`QCListIssuesWorkExtraTools`）：`ledger != nil` 时调用 `gates.SetNoChangeGuidanceNote("If you are reworking QC findings, call `sofa_qc_list_issues` to re-fetch the current issue list instead of re-reading files.")`，`ledger == nil` 时调用 `gates.SetNoChangeGuidanceNote("")`；
     - 更新 `internal/session/work_runner.go` 注入 `HandoffPolicy: SofaWorkHandoffPolicy()`；更新 `internal/session/arbitrator_runner.go` 注入 `ReadOnlyCheckpointRole: true` 与 `InterjectionPolicy{SuppressWaitForConfirmation: true}`。
- **严禁触碰的禁区**：
  - 严禁在本片修改 `nib/session/path_scope.go`、`read_budget.go`、`previous_epoch.go`、`diary.go`、`remediation.go`、`pseudo_tool.go`，且**严禁改动 `checkpoint_watchdog.go` 中的 `ToolSofa*` 字符串或删除供 `read_budget.go:89` 使用的 `isReadOnlyCheckpointRole`**（全部留待分片 `280b`）；
  - 严禁触碰 `nib/session/gen/turngate` 或 TLA+ 模型，严禁 `nib/...` 导入 `internal/...`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/session/gates.go` | 新增 `HandoffPolicy`/`NegotiationPolicy`/`ReadOnlyCheckpointRole`/`NoChangeGuidanceNote` 与 `HandoffPromptGuidance()`；移除全部 QC/Negotiation 硬编码文案与分支 |
| Modify | `nib/session/gates_read_budget.go` | `L175` 改调 `negotiationToolLockDenialReasonLocked`；`L775` `removePendingHandoffAdvisoryLocked` 改为清除当前配置 `DrainingAdvisory` |
| Modify | `nib/session/context_governor.go` | 移除 `DefaultMaxQCHandoffRotations` 与 QC/sofa 排空文案，改为中性默认常量 |
| Modify | `nib/session/checkpoint_watchdog.go` | `L109` 改用 `g.readOnlyCheckpointRole`；`L172` `noChangeGuidance` 改为拼接 `g.noChangeGuidanceNote`（保留 `isReadOnlyCheckpointRole` 供 `read_budget.go:89` 过渡） |
| Modify | `nib/session/recovery.go` | `L266` `latestDiarySummary` 改为调用 `r.gates.IsReadOnlyCheckpointRole()` |
| Modify | `nib/session/protocol_tools.go` | 移除 `IsReadOnlyQCSessionRole` 导出函数 |
| Modify | `nib/session/runner.go` | 新增 `PreTurnPrompt` 与 `OutputTruncationGuidance` 并透传策略；彻底删除 `IsQC` 全部 5 处逻辑 |
| Modify | `internal/session/gates.go` | 本地定义 `DefaultMaxQCHandoffRotations`、`NegotiationToolLockDenialReason`、`IsReadOnlyQCSessionRole` 及 `Sofa{Work,QC}HandoffPolicy`/`SofaWorkNegotiationPolicy` |
| Modify | `internal/session/qc_runner.go` | `RunQCPhase`/`RunWorkNegotiationTurn`/`RunQCNegotiationTurn` 切换为注入新策略与回调（`L154` 改调本地 `IsReadOnlyQCSessionRole`） |
| Modify | `internal/session/qc_protocol_tools.go` | `L114` `SetQCListIssuesAvailable` 切换为 `SetNoChangeGuidanceNote`（含 `ledger==nil` 清零） |
| Modify | `internal/session/work_runner.go` | 注入 `HandoffPolicy: SofaWorkHandoffPolicy()` |
| Modify | `internal/session/arbitrator_runner.go` | 注入 `ReadOnlyCheckpointRole: true` 与 `InterjectionPolicy{SuppressWaitForConfirmation: true}` |
| Modify | `internal/session/git_chmod.go` | `L47`/`L78` 改调本地 `IsReadOnlyQCSessionRole` |
| Modify | `internal/session/gitignore.go` | `L22`/`L50` 改调本地 `IsReadOnlyQCSessionRole` |
| Modify | `internal/session/qc_test_helpers_test.go` | `L18` 移除 `DefaultMaxQCHandoffRotations = nibsession.DefaultMaxQCHandoffRotations` 别名 |
| Modify | `internal/session/negotiation_test.go` | `L17` 传入 `NegotiationPolicy: SofaWorkNegotiationPolicy()` 验证协商锁与 `ToolSofaPauseForHuman` 拦截 |
| Modify | `nib/session/close_timeout_test.go` | `L172`/`L407` 移除 `IsQC: true`，改用 `ReadOnlyCheckpointRole: true` |
| Modify | `nib/session/preempt_turn_test.go` | `L261` 移除 `IsQC: true`，改用 `ReadOnlyCheckpointRole: true` + `HandoffPolicy` |
| Modify | `nib/session/issue100_max_output_tokens_test.go` | `L708` 移除 `IsQC: true`，改用 `OutputTruncationGuidance` 验证通用截断续跑 |
| Modify | `nib/session/checkpoint_watchdog_test.go` | `L237-269` `TestCheckpointWatchdogExemptsReadOnlyRoles` 传入 `ReadOnlyCheckpointRole: true` |
| Modify | `nib/session/context_handoff_test.go` | 切换为注入 `HandoffPolicy` 验证通用与结构化 80% 水位交接 |
| Modify | `nib/session/gates_read_budget_test.go` | 适配 `ReadOnlyCheckpointRole` 与 `HandoffPolicy` 断言 |
| Modify | `nib/session/recent_diary_test.go` | 更新全部 3 处只读角色用例（含 `L196-225` 调 `SetReadOnlyCheckpointRole(true)`、`L261-271` 与 `TestReadOnlyRolesNeverReceiveRecentDiarySummaries`） |

---

## 3. 实施要点与验收门禁

1. **复杂度与安全门禁**：所有修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`NegotiationPolicy.AllowedHostTools` 为空时**绝不可放行 `HostToolHandoff`**，仅放行 `HostToolNegotiation`；`HandoffPolicy.StructuredHandoffOnly == true` 必须覆盖只读豁免使 `governor.SetExemptReadOnly(false)` 生效。
2. **残留审计**：完成后 `nib/session/{gates.go, gates_read_budget.go, context_governor.go, checkpoint_watchdog.go, recovery.go, runner.go}` 中 `isReadOnlyQCSessionRole`、`isQCHandoffRole`、`SetQCListIssuesAvailable`、`QCHandoffPromptGuidance`、`NegotiationToolLockDenialReason`、`DefaultMaxQCHandoffRotations`、`qcHandoffDrainingAdvisory`、`qcHandoffGraceExhaustedDenyReason`、`qcHandoffCheckpointReadyDenyReason`、`sofa_qc_handoff`、`sofa_qc_respond_review`、`sofa_qc_submit_verdict`、`sofa_qc_list_issues`、`IsQC`、`qcTurnPrompt` 命中数均为 **`0`**（仅保留 `checkpoint_watchdog.go` 私有 `isReadOnlyCheckpointRole` 专供 `read_budget.go:89` 过渡至 `280b`）。
3. **验收命令**：
   - `go test -race ./nib/session/... ./internal/session/... ./internal/worker/runner/...`
   - `go test -tags with_tla -race ./nib/session/... -run TestTurnGateRegression`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
