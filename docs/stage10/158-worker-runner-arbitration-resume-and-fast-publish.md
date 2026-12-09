# 分片 158：`WorkerRunner` 仲裁恢复执行（`approve_e2` 直通发布 + 人类方案同步告知无记忆新 QC）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [qc-duo-review-arbitration-design.md](./qc-duo-review-arbitration-design.md) §6.2。
> **前置依赖**：分片 `156`、`157`。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：
  1. 在 `WorkerRunner.Run`（`internal/worker/runner/worker_runner.go`）完整消费 `req.ArbitrationDirective`：
     - **分支 A：`Action == "approve_e2"`（轻量直通发布模式）**：
       - 强制校验 `e2` 暂停 checkpoint 恢复成功：**若 `recErr != nil`（包括 `checkpoint.ErrNoAlignedCheckpoint`）或 `restoredCheckpointSeq == 0`，必须立即返回 `StatusFailed`**，严禁走常规回退 `PrepareWorkspace(..., baseSHA, ...)` 把空白 `BaseSHA` 当成功代码误发布；
       - 将 `artifactDecls := sortedArtifactDecls(req.Worker.Artifacts)` 提前到容器启动前初始化，并**在 `newNestingWorkspace`、`artSvc.StageImports` 与 `startNodeContainerForEpoch` 之前短路**——完全不启动容器/嵌套 Sidecar，也不准备 4 套 Harness；
       - 还原 `req.ArbitrationDirective.ResultJSON`（保证下游 `worker.<name>.result` 完整无损），**完全跳过 Work 会话与 QC 会话**（零 LLM 调用）；
       - 直接进入 Step 3：校验必需 `artifacts` 并发布至 `BlobStore`，推送 `work_branch`，返回 `NodeOutcome{Status: StatusSucceeded, Result: restoredResultJSON, ...}`；
     - **分支 B：`Action == "adopt_expert1"` / `"adopt_expert2"`**：
       - 置 `arbitrationExecuted = req.ArbitrationCompleted || req.ArbitrationDirective != nil || (qcLedger != nil && qcLedger.ArbitrationExecuted())`（保证本节点含后续二次暂停恢复到 `e4` 均绝不二次触发双专家会诊），将 `qcRound` 起始值对齐为 `directive.TriggerRound`（使接下来的一次迭代即为 `e3`）；
       - 使用 `session.FormatArbitrationReworkPrompt` 构造 `e3` Work 提示词：物理剥离原 QC 的 `RepairHint`，保留未达标条款清单，注入人类选定的 `SelectedExpertRole` 及其 `SelectedPlan`（以及可选 `HumanFeedback`）；
       - 置 `forceFreshNextQC = true`（若配置 `fresh_qc_after_arbitration`）：进入 `e3` 新 QC 前先调用 **`qcLedger.SupersedeAllOpenIssues("superseded_by_arbitration", qcRound)` 并持久化快照**（防旧 Blocker 死锁 `pass`），再把**人类拍板采纳该专家方案的决定与方案正文**通过 `session.FormatFreshQCArbitrationNotice` 注入 `e3` 的无记忆新 QC 提示词，明确要求新 QC **严格按照人类选定的方案验收**；
     - **分支 C：`Action == "clarify_and_rework"`**：
       - 同分支 B，置 `arbitrationExecuted = true`、`qcRound = directive.TriggerRound`；
       - 剥离原 QC `RepairHint`，将人类补充澄清说明 `HumanFeedback` 注入 `e3` Work 提示词；
       - 进入 `e3` 新 QC 前同样 `SupersedeAllOpenIssues` + 持久化快照，并将人类澄清说明通过 `session.FormatFreshQCArbitrationNotice` 注入 `e3` 的无记忆新 QC 提示词，要求新 QC **严格按人类澄清标准验收**；
  2. 端到端闭环验证：如果 `e3` 仍被无记忆新 QC 打回并耗尽 `max_qc_rounds`，不再次拉起专家，按既有 `fallback(on = ["qc_exhausted"])` 或 `FAILED` 收敛。
- **严禁触碰的禁区**：
  - **严禁**在 `approve_e2` 模式下跳过必需 `artifacts` 发布或 `work_branch` 推送（下游节点依赖二者）；
  - **严禁**修改 `internal/actor/*`、`internal/planner/*`、`web/*`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/worker/runner/worker_runner.go` | 在 checkpoint 恢复后检查 `req.ArbitrationDirective`：实现 `approve_e2` 直通 Step 3 发布；实现 `adopt_expert1`/`adopt_expert2`/`clarify_and_rework` 的 `e3` Work 提示词、单次仲裁锁死（`arbitrationExecuted = true`）与无记忆新 QC 人类拍板方案注入 |
| Modify | `internal/worker/runner/arbitration.go` | 辅助函数：根据 `req.ArbitrationDirective` 构造 `e3` Work 初始提示词与无记忆新 QC 附加契约段 |
| Create | `internal/worker/runner/arbitration_resume_test.go` | 覆盖全部 4 种恢复指令及防二次仲裁重入的 Tier 1 单测 |

---

## 3. 核心契约与保姆级 TDD 执行步骤

### 3.1 `approve_e2` 直通发布关键不变量

1. `req.ArbitrationDirective != nil && req.ArbitrationDirective.Action == ArbitrationDirectiveApproveE2` 时：
   - **严禁空白回退**：若 `ckptMgr.RecoverLatestAligned` 返回错误（含 `checkpoint.ErrNoAlignedCheckpoint`）或 `restoredCheckpointSeq == 0`，**必须立即返回 `StatusFailed`**，绝不回退检出 `baseSHA`；
   - 正常恢复 `e2` 暂停 checkpoint 工作树，并还原 `resultJSON = req.ArbitrationDirective.ResultJSON`；
   - 将 `artifactDecls := sortedArtifactDecls(req.Worker.Artifacts)` 提前初始化，并**在 `newNestingWorkspace` / `artSvc.StageImports` / `startNodeContainerForEpoch` 之前直接短路**：不启动容器/嵌套 Sidecar、不准备 Harness、不启动 Work/QC/Expert 会话；
   - 直接跳至 Step 3（终态 checkpoint、不可变 `artifacts` 发布、`work_branch` 推送），产出完整的 `CommitSHA`、`WorkBranch`、`Result` 与 `Artifacts` 返回 `StatusSucceeded`。

### 3.2 `adopt_expert1` / `adopt_expert2` / `clarify_and_rework` 无记忆新 QC 契约

在 `runQCRound` 中，当存在 `freshQCArbitrationNotice != ""` 时：
- `SessionID` 强制为空字符串（全新无记忆会话）；
- 在 QC 提示词显眼位置插入 `freshQCArbitrationNotice`，内容明确包含：
  - 人类最终选择（例如 `Human decision: adopted expert1 remediation plan` 或 `Human clarification provided`）；
  - 方案正文 / 人类澄清原文；
  - 硬约束指令：`You MUST evaluate the implementation strictly against the human-approved plan/clarification above; do NOT reject the implementation for following the human decision.`

### 3.3 Step 1（Red）：编写失败单测（`arbitration_resume_test.go`）

1. **`approve_e2` 轻量直通发布 & 缺失 checkpoint 拦截**：
   - 正常用例：传入 `ArbitrationDirective{Action: "approve_e2", TriggerRound: 2, ResultJSON: json.RawMessage(`{"ok":true}`)}`；断言 **`startNodeContainerFn` 调用次数为 0**、Work/QC/Expert harness 调用次数**均为 0**；断言必需 `artifact` 已发布、`work_branch` 已推送、`outcome.Result` 完整保留 `{"ok":true}`、返回 `StatusSucceeded`；
   - 负向用例：模拟 `RecoverLatestAligned` 返回 `checkpoint.ErrNoAlignedCheckpoint` → 断言立即返回 `StatusFailed`，绝不推送空白 `baseSHA`！
2. **`adopt_expert1` 恢复跑 `e3`**：
   - 传入 `ArbitrationDirective{Action: "adopt_expert1", SelectedExpertRole: "expert1", SelectedPlan: "EXPERT1_PLAN_ABC", TriggerRound: 2}`；
   - 断言 `e3` Work prompt 包含 `"EXPERT1_PLAN_ABC"` 且**不包含**恢复的 `QCLedger` 中旧 QC `RepairHint`；
   - 断言 `e3` QC 使用全新空 `SessionID`，且 **QC prompt 包含 `"EXPERT1_PLAN_ABC"` 以及按人类方案验收指令**；
   - `e3` QC 返回 `pass` → 节点收敛 `StatusSucceeded`。
3. **`clarify_and_rework` 恢复跑 `e3`**：
   - 传入 `ArbitrationDirective{Action: "clarify_and_rework", HumanFeedback: "HUMAN_SPEC_RULE_42", TriggerRound: 2}`；
   - 断言 `e3` Work prompt 与 `e3` 无记忆新 QC prompt **均包含** `"HUMAN_SPEC_RULE_42"`。
4. **`e3` 仍被打回不二次触发专家**：
   - 恢复后 `e3` QC 返回 `revise` → 断言不会再次调用 `expert1`/`expert2`，直接按 `qc_exhausted`（触发 `fallback` 或返回 `StatusFailed`）收敛。

### 3.4 Step 2（Green）& Step 3（Verify & Commit）

```powershell
gofmt -w internal/worker/runner
go vet ./...
go test ./internal/worker/runner/... -count=1
go test ./... -count=1
```
全绿后原子 `git commit` & `git push`。
