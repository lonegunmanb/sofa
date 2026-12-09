# 分片 154：专家协议工具 `sofa_arbitrator_submit_opinion`、确定性三方分流引擎与提示词构造（`internal/session`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [qc-duo-review-arbitration-design.md](./qc-duo-review-arbitration-design.md) §5、§6.2。
> **前置依赖**：无（纯 `internal/session` 领域包，零容器 / Actor / HTTP 依赖，可与 `152`–`153` 独立开发测试）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：
  1. 在 `internal/session/arbitration.go` 定义只读专家结论结构体（`ArbitratorEvidence`、`ArbitratorOpinion`）、校验函数 `ValidateArbitratorOpinion(op, criteria)` 与 `sofa_arbitrator_submit_opinion` 协议工具处理器；
  2. 实现零额外 LLM 调用的确定性三方分流纯函数 **`EvaluateDuoReview(in DuoReviewInput) (DuoReviewOutcome, error)`**（硬门禁否决权 + 场景 2 2:1 放行/高危人工确认 + 场景 1 双 `uphold_qc` 且归一化 `failed_criteria` 集合完全一致 + 场景 3 一挺一反或 `failed_criteria` 集合不一致）；
  3. 在 `internal/session/arbitration_prompts.go` 实现三个确定性提示词构造纯函数：
     - **`FormatArbitratorExpertPrompt(...)`**：喂入 Spec（`prompt` + `criteria`）、最近一次 Gatekeeper 通过态真实输出摘要、原 QC 拒稿账本（不含另一位专家信息，确保独立诊断）与调用 `sofa_arbitrator_submit_opinion` 的硬指令；
     - **`FormatArbitrationReworkPrompt(...)`**：用于场景 1 或人类选择方案进入 `e3` 时构造 Work 提示词——**物理剥离全部 `QCIssue.RepairHint`**，只保留未达标条款清单（`ID`、`Criterion`、`Message`、`Path`、`Evidence`），并注入专家修复方案或人类澄清说明；
     - **`FormatFreshQCArbitrationNotice(...)`**：用于 `e3` 无记忆新 QC 验收——仅喂入 Spec + 最新 Gatekeeper 通过态摘要 + `BaseSHA..HEAD` 最终 Git Diff（带截断上限），并在存在人类拍板方案（`adopt_expert1` / `adopt_expert2` / `clarify_and_rework`）时**明确写入「人类已拍板按以下方案执行，请严格按人类方案验收」**。
  4. 在 `internal/session/qc_ledger.go` 新增 **`SupersedeAllOpenIssues(reason string, round int) int`**（将所有 `open` 状态 Issue 标记为已由仲裁替代并记录 `ResolutionEvidence = reason`，解除 `e3` 无记忆新 QC `pass` 死锁），并在跨 Epoch 持久化结构体 `qcLedgerSnapshot` 上新增 **`ArbitrationExecuted bool`** 与 **`PendingFreshQC bool`**（附带 `MarkArbitrationExecuted(pendingFreshQC bool)` / `ArbitrationExecuted() bool` / `PendingFreshQC() bool` 方法，`SupersedeAllOpenIssues` 执行后自动清零 `PendingFreshQC`），保证场景 1（`proceed_e3`）跨 Epoch 崩溃或普通暂停恢复后绝不二次触发双专家且不丢失无记忆新 QC 标记；
  5. 在 `internal/session/runner.go` 新增 `RunArbitratorPhase(...)`（与 `RunQCPhase` 对齐——不套用仅用于 Gate 1 冻结的 `isReadOnlyBuiltInTool`，而是靠只读系统提示词契约 + 工作区隔离克隆/篡改报错保障只读，允许专家调用只读检查命令与注册工具，并强制要求在 `max_protocol_attempts` 内调用 `sofa_arbitrator_submit_opinion` 提交合法结论）。
- **严禁触碰的禁区**：
  - **严禁**修改 `QCIssue` 的 JSON 字段名或破坏现有 `sofa_qc_report_issue` / `sofa_qc_submit_verdict` 行为；
  - **严禁**修改 `internal/worker/runner/*`、`internal/actor/*`、`internal/sandbox/*`、`web/*`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `internal/session/arbitration.go` | `ArbitratorEvidence`、`ArbitratorOpinion`、`ArbitrationAction`、`DuoReviewInput`、`DuoReviewOutcome`、`ValidateArbitratorOpinion`、`EvaluateDuoReview`、`ArbitratorOpinionToolName = "sofa_arbitrator_submit_opinion"` |
| Create | `internal/session/arbitration_prompts.go` | `FormatArbitratorExpertPrompt`、`FormatArbitrationReworkPrompt`（物理剥离 `RepairHint`）、`FormatFreshQCArbitrationNotice`（无记忆新 QC + 人类拍板告知） |
| Modify | `internal/session/qc_ledger.go` | 新增 `SupersedeAllOpenIssues(reason string, round int) int`，并在 `qcLedgerSnapshot` 持久化 `ArbitrationExecuted bool` 与 `PendingFreshQC bool`（附读写方法），保障场景 1 跨 Epoch 单次仲裁锁与无记忆新 QC 状态不丢失 |
| Modify | `internal/session/protocol_tools.go` | 注册 `sofa_arbitrator_submit_opinion` 工具定义与参数 schema |
| Modify | `internal/session/runner.go` | 新增 `RunArbitratorPhase`（与 `RunQCPhase` 对齐的只读协议会话 + 要求提交合法 `ArbitratorOpinion` + 协议重试上限保护） |
| Create | `internal/session/arbitration_test.go` | 100% 分支覆盖的表驱动 Tier 1 单测（输入校验、路由表全部 6 条路径、`SupersedeAllOpenIssues` 后 `SubmitVerdict("pass")` 成功、剥离 `RepairHint` 断言、`FormatFreshQCArbitrationNotice` 断言、`RunArbitratorPhase` 协议重试测试） |

---

## 3. 核心契约与保姆级 TDD 执行步骤

### 3.1 `ValidateArbitratorOpinion` 逐条规则

给定 `op ArbitratorOpinion` 与 `criteria map[string]string`：
1. `op.Verdict` 必须是 `"overrule_qc"` 或 `"uphold_qc"`，否则报错 `verdict must be "overrule_qc" or "uphold_qc"`；
2. `strings.TrimSpace(op.Summary)` 非空，否则报错 `summary is required`；
3. 当 `op.Verdict == "overrule_qc"`：
   - `len(op.FailedCriteria)` 必须为 `0`，否则报错 `overrule_qc verdict must not include failed_criteria`；
   - `len(op.Evidence)` 必须 `> 0`，且每条 `strings.TrimSpace(ev.File) != ""` 且 `ev.Line > 0`，否则报错 `overrule_qc verdict requires at least one file:line evidence entry`；
4. 当 `op.Verdict == "uphold_qc"`：
   - `len(op.FailedCriteria)` 必须 `> 0`，每项必须存在于 `criteria` map 中（未知键报错 `unknown criterion %q in failed_criteria`），并去重升序归一化；
   - `strings.TrimSpace(op.RemediationPlan)` 必须非空，否则报错 `uphold_qc verdict requires a non-empty remediation_plan`。

### 3.2 `EvaluateDuoReview` 确定性路由表（6 条路径全覆盖）

| # | `GatekeepersPassed` | `Expert1.Verdict` | `Expert2.Verdict` | `FailedCriteria` 集合 | `RequireHumanOnOverride` | 期望输出 |
| :-: | :-: | :--- | :--- | :--- | :-: | :--- |
| 1 | `false` | 任意 | 任意 | 任意 | 任意 | 返回 error：`gatekeepers did not pass` |
| 2 | `true` | `overrule_qc` | `overrule_qc` | 均空 | `false` | `Action = pass_override` |
| 3 | `true` | `overrule_qc` | `overrule_qc` | 均空 | `true` | `Action = confirm_override_human` |
| 4 | `true` | `uphold_qc` | `uphold_qc` | 归一化后**相等** | 任意 | `Action = proceed_e3` |
| 5 | `true` | `uphold_qc` | `uphold_qc` | 归一化后**不相等** | 任意 | `Action = escalate_split_human`, `SplitReason = "criteria_mismatch"` |
| 6 | `true` | 一挺一反 | 一挺一反 | 任意 | 任意 | `Action = escalate_split_human`, `SplitReason = "verdict_conflict"` |

### 3.3 `FormatArbitrationReworkPrompt` 防回归红线

- 单元测试必须构造一个包含明显占位符（如 `RepairHint: "DO_NOT_LEAK_OLD_QC_HINT_XYZ"`）的 `[]QCIssue`，调用 `FormatArbitrationReworkPrompt` 后**显式断言**：
  - 返回文本**包含**未达标 `Criterion` 与 `Message`；
  - 返回文本**不包含** `"DO_NOT_LEAK_OLD_QC_HINT_XYZ"`；
  - 返回文本**包含**注入的专家修复方案（或人类澄清说明）。
- `FormatFreshQCArbitrationNotice` 在传入人类决策（`adopt_expert1` / `adopt_expert2` / `clarify_and_rework`）时，断言返回文本明确声明人类已拍板并包含方案正文，指示新 QC 按此方案验收。

### 3.4 Step 1（Red）→ Step 2（Green）→ Step 3（Verify & Commit）

```powershell
gofmt -w internal/session
go vet ./...
go test ./internal/session/... -count=1
go test ./... -count=1
```
全绿后原子 `git commit` & `git push`。
