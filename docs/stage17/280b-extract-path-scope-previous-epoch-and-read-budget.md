# 分片 280b：`nib/session` 剥离 `PathScope`、`PreviousEpoch`、`InterjectionTarget` 与 `ReadBudget` 豁免策略

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§1、§2）与前置分片 [280a-extract-qc-negotiation-handoff-policies-from-nib-session.md](./280a-extract-qc-negotiation-handoff-policies-from-nib-session.md)。
> **所属阶段**：Stage 17 Track A（`nib` 去 `sofa` 领域化清理）
> **前置依赖**：`280a`。
> **工作量预算**：`C=3, B=2, L=3 (核心改动面 path_scope.go(383) + read_budget.go(521) + gates_read_budget.go(1009) + previous_epoch.go(52) + diary.go(823) + checkpoint_watchdog.go(252) ≈ 3,040 LOC，另有 gates.go/runner.go/protocol_tools.go 局部接线), S=2, G=0 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **剥离 `PreviousEpochReference` 与 `PathScope` 中的 `sofa`/Git/QC 语义（含 `DecisionRequest` 控制目录防绕过闭环）**：
     - 将 `nib/session/previous_epoch.go`（52 LOC：`ToolSofaPrevious{ChangedFiles,File,Diff,Artifact}`、`commitSHALowerPattern`、`isValidCommitSHA`、`PreviousEpochReference` 及 `Valid()`）整体迁至 `internal/session/previous_epoch_tools.go`（移除 `type PreviousEpochReference = nibsession.PreviousEpochReference` 别名），并 **Delete** `nib/session/previous_epoch.go`；
     - 泛化 `nib/session/path_scope.go`（383 LOC）：
       - 保留既有单数 `ArtifactsRoot string` 字段（确保 `internal/session/qc_protocol_tools.go:283,305` 与 `qc_ledger.go:278` 零破坏），并新增可选 `ArtifactsRoots []string`、`RelativeArtifactsPrefixes []string`、`CanonicalArtifactsTarget string`（中性默认值 `/.nib/artifacts`、`.nib/artifacts/`、`.nib/artifacts`，彻底移除硬编码 `/.sofa/artifacts`）；
       - 导出 `ResolvePathScope(rawPath string, roots PathScopeRoots) (relPath string, artifact bool, ok bool)` 与 `CanonicalScopedPath(rawPath string, roots PathScopeRoots) (string, bool)`，并将全部内部 `qc*` 标识符（`qcPathLineSuffixPattern`、`isAbsoluteQCPath`、`qcRootCandidates`、`isQCAbsoluteUnderAnyRoot`、`qcRelativeUnderRoot`、`isQCRelativeArtifactPath`）重命名为中性 `scopedPath*`；移除 `QCCanonicalArtifactsTarget`、`ResolveQCPathScope`、`CanonicalQCPath`；
       - 泛化 `ValidateWritablePathGrant`（`L244-245` 原硬编码 `.sofa`）：新增 `ValidateWritablePathGrantWithControlDirs(paths []string, forbiddenControlDirs []string) ([]string, error)`，`ValidateWritablePathGrant` 默认拦截 `[".git", ".nib"]`；
       - **防 `sofa_request_decision` 控制目录校验绕过**：在 `nib/session/diary.go` 为 `DecisionRequest` 新增 `NormalizeAndValidateWithControlDirs(forTrap, allowEmptyContext bool, forbiddenControlDirs []string) error`（`NormalizeAndValidate` 委派至 `[".git", ".nib"]`）；在 `GateControllerConfig` / `GenericPhaseConfig` 新增 `ForbiddenControlDirs []string`（由 `GateController.ForbiddenControlDirs()` 暴露），`nib/session/protocol_tools.go` 中的 `requestDecisionHandler` 调用 `req.NormalizeAndValidateWithControlDirs(false, false, gates.ForbiddenControlDirs())`；
     - 新建 `internal/session/path_scope.go`：封装 `sofa` 双根（`/.sofa/rw/artifacts`、`/.sofa/artifacts` 及相对 `.sofa/rw/artifacts/`、`.sofa/artifacts/`）与 `SofaForbiddenControlDirs = []string{".git", ".sofa"}`，本地导出 `QCCanonicalArtifactsTarget`、`ResolveQCPathScope`、`CanonicalQCPath` 与 `ValidateWritablePathGrant`；在 `internal/session/{work_runner.go, qc_runner.go}` 注入 `ForbiddenControlDirs: SofaForbiddenControlDirs`（确保 `sofa_request_decision` 端到端持续拦截 `.sofa` 路径）；移除 `internal/session/protocol_tools.go:36`、`internal/session/qc_types.go:16`（及冗余 `nibsession` import）、`internal/session/qc_test_helpers_test.go:22` 的旧别名，并将 `internal/session/qc_protocol_tools.go:284` 改调本地 `CanonicalQCPath`。
  2. **迁移全部 9 个 `InterjectionTarget*` 符号至 `internal/session/diary.go`**：
     - 保持 `nib/session/diary.go` 中 `HumanInterjection.Target string` 为不透明字符串，将以下 **9 个精确符号**从 `nib/session/diary.go:99-174` 迁回 `internal/session/diary.go`（移除对应过渡别名，保证 `internal/worker/runner/{types.go, worker_runner.go}` 与 `internal/server` 零调用点破坏）：
       `InterjectionTargetWorker`、`InterjectionTargetQC`、`InterjectionTargetBoth`、`ErrInvalidInterjectionTarget`、`NormalizeInterjectionTarget`、`InterjectionDeliveryRoles`、`InterjectionTargetIncludesRole`、`InterjectionTargetsFullyDelivered`、`FilterConversationForRole`。
  3. **清理 `ReadBudget` 豁免策略并删除过渡函数 `isReadOnlyCheckpointRole`（严防 `HostToolReadOnly` 绕过读预算）**：
     - 删除 `nib/session/checkpoint_watchdog.go:71-78` 留存的过渡私有函数 `isReadOnlyCheckpointRole`，并将 `nib/session/runner.go` 中的 `effectiveDiarySummary` 改为只检查 `gates.IsReadOnlyCheckpointRole()`；
     - 改造 `nib/session/read_budget.go` 与 `nib/session/gates_read_budget.go`：
       - **会话级豁免统一**：`GateControllerConfig` 与 `GenericPhaseConfig` 新增 `ReadOnlyBudgetExempt bool`；`IsExemptSession(permissionMode string, readOnlyBudgetExempt bool) bool` 仅在 `readOnlyBudgetExempt || strings.EqualFold(strings.TrimSpace(permissionMode), readOnlyPermissionMode)` 时返回 `true`（彻底删除 `"qc-negotiation"` 字面量与 `isReadOnlyCheckpointRole` 依赖）；`turnGateAdapterConfig.ReadOnly` 使用 `cfg.ReadOnlyCheckpointRole || IsExemptSession(cfg.PermissionMode, cfg.ReadOnlyBudgetExempt)`；`SetReadOnlyCheckpointRole(bool)` 同步更新 `readBucket.SetExemptSession(...)` 与 `turnGate.setReadOnly(...)`（`SetSessionRole` 不再基于角色名隐式切换只读豁免）；
       - **工具级豁免精确白名单（严禁自动豁免所有 `RegisterHostToolSpec` 工具）**：`CappedReadOnlyBucket` 新增 `SetExemptProtocolTools(names []string)`（同步透传至 `GateControllerConfig.ExemptProtocolTools` 与 `GenericPhaseConfig.ExemptProtocolTools`）；`isExemptProtocolToolLocked(toolName)` 仅豁免：(a) 当前协议工具名（本片仍过渡包含 7 个 `ToolSofa*`，留待 `280c` 切换为 `ProtocolToolNames`），(b) 显式注入的 `ExemptProtocolTools`，(c) 协议控制类 `HostToolKind`（`HostToolCheckpoint`/`HostToolHandoff`/`HostToolCompleteWork`/`HostToolCustomTerminate`/`HostToolBoardReply`/`HostToolNegotiation`）——**严格排除 `HostToolReadOnly` 与 `HostToolBusiness`**，确保 `TestGateController_HostReadOnlyToolConsumesReadBucket` 100% 有效；删除 `read_budget.go` 中硬编码的 9 个 `"sofa_qc_*"` 与 `"sofa_arbitrator_submit_opinion"` 字面量；
       - 更新 `nib/session/gates_read_budget.go` `L153`/`L442` 与 `nib/session/gates.go` `isHostToolExemptFromHandoff` 改调 `g.isExemptProtocolToolLocked(toolName)`、`L586` 改调 `b.isExemptSessionLocked()`；
       - 在 `internal/session/gates.go` 提供 `SofaQCExemptProtocolTools()`（返回 `sofa_qc_*` 与 `sofa_arbitrator_submit_opinion` 列表），由 `internal/session/qc_runner.go`（含 `RunQCPhase`、`RunQCNegotiationTurn` 设置 `ReadOnlyBudgetExempt: true`）与 `internal/session/arbitrator_runner.go` 显式注入。
- **严禁触碰的禁区**：
  - 严禁在本片删除 7 个 `ToolSofa*` 常量、`OutcomeQCCompleted`、`IgnoreRuleToolName` 或改造 `remediation.go`/`pseudo_tool.go`/其余仅引用 `ToolSofa*` 的单测（全部留待紧邻分片 `280c` 一并收口）；
  - 严禁触碰 `nib/session/gen/turngate` 或 TLA+ 模型，严禁 `nib/...` 导入 `internal/...`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Delete | `nib/session/previous_epoch.go` | 整体迁回 `internal/session/previous_epoch_tools.go` |
| Modify | `nib/session/path_scope.go` | 泛化为 `ResolvePathScope`/`CanonicalScopedPath`、`ArtifactsRoots` 与 `ValidateWritablePathGrantWithControlDirs`；重命名内部 `qc*` 函数 |
| Modify | `nib/session/diary.go` | 移除 9 个 `InterjectionTarget*` 常量/函数；新增 `DecisionRequest.NormalizeAndValidateWithControlDirs` |
| Modify | `nib/session/protocol_tools.go` | `requestDecisionHandler` 改调 `req.NormalizeAndValidateWithControlDirs(false, false, gates.ForbiddenControlDirs())` |
| Modify | `nib/session/checkpoint_watchdog.go` | 删除过渡私有函数 `isReadOnlyCheckpointRole` |
| Modify | `nib/session/read_budget.go` | 移除 `"qc-negotiation"` 与 10 个 `sofa_qc_*`/`arbitrator` 字面量；新增 `SetExemptSession`/`SetExemptProtocolTools` |
| Modify | `nib/session/gates_read_budget.go` | `L153`/`L442` 改调 `g.isExemptProtocolToolLocked`；`L586` 改调 `b.isExemptSessionLocked` |
| Modify | `nib/session/gates.go` | 接入 `ReadOnlyBudgetExempt`、`ExemptProtocolTools`、`ForbiddenControlDirs` 并更新 `isHostToolExemptFromHandoff` 与 `turnGate.setReadOnly` 联动 |
| Modify | `nib/session/runner.go` | `GenericPhaseConfig` 透传 `ReadOnlyBudgetExempt`/`ExemptProtocolTools`/`ForbiddenControlDirs`；`effectiveDiarySummary` 只查 `gates.IsReadOnlyCheckpointRole()` |
| Create | `internal/session/path_scope.go` | 封装 `sofa` 双根 `/.sofa/{rw/,}artifacts` 与 `SofaForbiddenControlDirs`，导出 `QCCanonicalArtifactsTarget`/`ResolveQCPathScope`/`CanonicalQCPath`/`ValidateWritablePathGrant` |
| Modify | `internal/session/previous_epoch_tools.go` | 承接 `ToolSofaPrevious*`、`isValidCommitSHA` 与 `PreviousEpochReference`（移除 `nibsession` 别名） |
| Modify | `internal/session/diary.go` | 本地承接全部 9 个 `InterjectionTarget*` 符号并移除 `nibsession` 别名 |
| Modify | `internal/session/protocol_tools.go` | 移除 `ResolveQCPathScope` 与 `ValidateWritablePathGrant` 过渡别名 |
| Modify | `internal/session/qc_types.go` | 移除 `L16` `QCCanonicalArtifactsTarget` 过渡别名及冗余 `nibsession` import |
| Modify | `internal/session/qc_protocol_tools.go` | `L284` 改调本地 `CanonicalQCPath` |
| Modify | `internal/session/gates.go` | 新增 `SofaQCExemptProtocolTools()` 返回 `sofa_qc_*` 与 `sofa_arbitrator_submit_opinion` 列表 |
| Modify | `internal/session/work_runner.go` | 注入 `ForbiddenControlDirs: SofaForbiddenControlDirs` |
| Modify | `internal/session/qc_runner.go` | 注入 `ReadOnlyBudgetExempt: true`、`ExemptProtocolTools: SofaQCExemptProtocolTools()` 与 `ForbiddenControlDirs`（含 `RunQCNegotiationTurn`） |
| Modify | `internal/session/arbitrator_runner.go` | 注入 `ReadOnlyBudgetExempt: true` 与 `ExemptProtocolTools: []string{ArbitratorOpinionToolName}` |
| Modify | `internal/session/qc_test_helpers_test.go` | 移除 `L22` `CanonicalQCPath` 过渡别名 |
| Create | `internal/session/path_scope_test.go` | 验证 `/.sofa/rw/artifacts`、`/.sofa/artifacts` 及 `DecisionRequest`/工具拒绝 `.sofa` 控制路径边界 |
| Modify | `internal/session/qc_scope_and_hint_test.go` | 保持既有 `sofa` 路径用例与本地 `ResolveQCPathScope` 对齐 |
| Modify | `nib/session/path_scope_issue167_test.go` | 改测通用 `ResolvePathScope`/`CanonicalScopedPath` 与 `ValidateWritablePathGrantWithControlDirs`（含 `L196` `.nib` 默认控制目录） |
| Modify | `nib/session/request_decision_issue167_test.go` | `L93` 切换为中性 `.nib` 控制目录默认校验 |
| Modify | `nib/session/read_budget_test.go` | 改用 `IsExemptSession(mode, exempt)` 与 `ExemptProtocolTools` 验证豁免逻辑 |
| Modify | `nib/session/gates_read_budget_test.go` | 适配 `ReadOnlyBudgetExempt`/`ExemptProtocolTools` 并验证 `HostToolReadOnly` 仍消耗读预算 |
| Modify | `nib/session/issues92_94_gates_test.go` | `L833`/`L862`/`L899` 补齐 `ReadOnlyCheckpointRole: true`（或 `ReadOnlyBudgetExempt: true`）以维持 `turnGate.ReadOnly` 语义 |
| Modify | `nib/session/turn_gate_regression_test.go` | `L79`/`L215`/`L298` `SessionRole: "qc"` 补齐 `ReadOnlyCheckpointRole: true` / `ReadOnlyBudgetExempt: true` |

---

## 3. 实施要点与验收门禁

1. **复杂度与读预算/控制目录安全约束**：所有修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`isExemptProtocolToolLocked` **严禁**按 `RegisterHostToolSpec` 全量豁免（`HostToolReadOnly` 与 `HostToolBusiness` 必须继续消耗读预算）；`sofa_request_decision` 必须经 `ForbiddenControlDirs` 端到端持续拦截 `.sofa` 与 `.git`。
2. **本片定向残留审计**：完成后 `nib/session/{path_scope.go, read_budget.go, gates_read_budget.go, diary.go, checkpoint_watchdog.go}` 中 `isReadOnlyCheckpointRole`、`qc-negotiation`、`sofa_qc_`、`sofa_arbitrator_`、`ResolveQCPathScope`、`CanonicalQCPath`、`QCCanonicalArtifactsTarget`、`InterjectionTargetQC`、`PreviousEpochReference` 命中数均为 **`0`**（剩余 7 个 `ToolSofa*`、`OutcomeQCCompleted` 及提示词由 `280c` 清零）。
3. **验收命令**：
   - `go test -race ./nib/session/... ./internal/session/... ./internal/worker/runner/... ./internal/server/...`
   - `go test -tags with_tla -race ./nib/session/... -run TestTurnGateRegression`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
