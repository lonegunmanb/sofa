# 分片 157：`NodeActor` 仲裁决策卡片（`DecisionKindArbitration`）、`SubmitDecision` 校验与恢复指令透传

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [qc-duo-review-arbitration-design.md](./qc-duo-review-arbitration-design.md) §6.1。
> **前置依赖**：分片 `154`、`156`。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：
  1. 在 `internal/actor/node` 新增决策卡片类型 **`DecisionKindArbitration = "arbitration"`**，并在 `DecisionCard` 中增加可选持久化字段 `Arbitration *ArbitrationDecisionContext`；
  2. 当 `NodeActor.ReportNodeOutcome` 收到 `StatusWaitingHuman` 且 `Outcome.ArbitrationDecision != nil` 时，通过 `buildDecisionCard` 自动构造 `Kind = DecisionKindArbitration` 的卡片（填充固定选项列表与 `Arbitration` 详情，同时兼容既有 `GET /api/v1/decisions`、WebSocket 广播与 `TimelineSeq` 决策记录）；
  3. 在 `NodeActor.SubmitDecision` 新增 `case DecisionKindArbitration:` 分支：
     - 严格校验 `SelectedOption` 属于允许集合：
       - `IsOverrideConfirm == true` 时仅允许 `approve_e2`、`clarify_and_rework`；
       - `IsOverrideConfirm == false` 时允许 `approve_e2`、`adopt_expert1`、`adopt_expert2`、`clarify_and_rework`；
     - 选择 `clarify_and_rework` 时**强制要求**既有协议字段 `strings.TrimSpace(req.AnswerText) != ""`（**复用 `AnswerText`，严禁自创 `Feedback` 字段**）；所有校验失败错误必须同时包装 `ErrInvalidInput` 与 `ErrInvalidDecision`（保证 HTTP 返回 `400 Bad Request`）；
     - 校验通过后，将结构化的 **`ArbitrationResumeDirective`**（含 `e2` 的 `ResultJSON`）持久化至 `NodeState.PendingArbitrationDirective`，同时置 `NodeState.ArbitrationCompleted = true`，标记卡片 `ANSWERED`，并按既有 `SubmitDecision` 恢复路径触发新 epoch；
  4. **防看板自由发言绕过与防脏重放**：
     - 挂起期间将 `DecisionKindArbitration` 纳入必须经 `SubmitDecision` 解决的门禁（拦截 `EnqueueInterjection` / `answerPendingCardsWithMessageLocked` 自动代答，同时注意 `SubmitDecision` 唤醒走正常 Epoch 推进，不走 Trap 零槽位路径）；
     - `PendingArbitrationDirective` 在收到新 `StatusWaitingHuman`（如 `e3` 途中 Work 再次提问暂停）、`isTerminalStatus(state.Status)`、`ResetForRerun`、`AdvanceForRework` 时**立即清零**（仅 `OnWorkerDead` 崩溃重试时保留）；`ArbitrationCompleted` 仅在 `ResetForRerun` / `AdvanceForRework` 时清零；
  5. 将 `PendingArbitrationDirective` 与 `ArbitrationCompleted` 经 `daemon.StartNodeReq` 透传至 `runner.NodeExecutionRequest`。
- **严禁触碰的禁区**：
  - **严禁**新增任何 Dapr Actor 或修改 `RunActor`、`MergeActor`、`ProcessRegistryActor`、`MCPEventJournalActor`；
  - **严禁**新增新的 HTTP 路由——必须 100% 复用既有 `POST /api/v1/decisions/{id}/respond` 与 `GET /api/v1/decisions`；
  - **严禁**修改 `WorkerRunner` 消费 `ArbitrationDirective` 的业务执行逻辑（在分片 `158` 独立完成）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/worker/runner/types.go` | 新增 `ArbitrationDirectiveAction` 常量（`approve_e2`、`adopt_expert1`、`adopt_expert2`、`clarify_and_rework`）、`ArbitrationResumeDirective` 结构体（含 `Action`、`SelectedExpertRole`、`SelectedPlan`、`HumanFeedback`、`TriggerRound`、`ResultJSON`），并在 `NodeExecutionRequest` 新增 `ArbitrationDirective *ArbitrationResumeDirective` 与 `ArbitrationCompleted bool` |
| Modify | `internal/worker/daemon/daemon.go` | `StartNodeReq` 增加 `ArbitrationDirective *runner.ArbitrationResumeDirective` 与 `ArbitrationCompleted bool` 并在派发执行时透传给 `NodeExecutionRequest` |
| Modify | `internal/actor/node/actor.go`、`types.go` | 新增 `DecisionKindArbitration = "arbitration"`、`ArbitrationDecisionContext`、`DecisionCard.Arbitration`、`NodeState.PendingArbitrationDirective`、`NodeState.ArbitrationCompleted`；更新 `buildDecisionCard`、`SubmitDecision`（复用 `req.AnswerText` + 双包装 `ErrInvalidInput`/`ErrInvalidDecision`）、拦截看板自由发言代答、正确清理时机与 `StartNodeReq` 组装 |
| Modify | `internal/actor/node/node_integration_test.go`（或新建 `arbitration_decision_test.go`） | 覆盖 `ReportNodeOutcome` 建卡、`SubmitDecision` 全部 4 种选项正反例（`AnswerText` 校验 + HTTP 400）、看板自由发言拦截、`e3` 途中新 `WAITING_HUMAN` 清空指令但保留 `ArbitrationCompleted`、`OnWorkerDead` 保留指令与 `StartNodeReq` 透传测试 |

---

## 3. 核心契约与保姆级 TDD 执行步骤

### 3.1 `ArbitrationResumeDirective` 冻结结构

```go
type ArbitrationDirectiveAction string

const (
    ArbitrationDirectiveApproveE2        ArbitrationDirectiveAction = "approve_e2"
    ArbitrationDirectiveAdoptExpert1     ArbitrationDirectiveAction = "adopt_expert1"
    ArbitrationDirectiveAdoptExpert2     ArbitrationDirectiveAction = "adopt_expert2"
    ArbitrationDirectiveClarifyAndRework ArbitrationDirectiveAction = "clarify_and_rework"
)

type ArbitrationResumeDirective struct {
    Action             ArbitrationDirectiveAction `json:"action"`
    SelectedExpertRole string                     `json:"selected_expert_role,omitempty"` // "expert1" | "expert2"
    SelectedPlan       string                     `json:"selected_plan,omitempty"`        // 采纳专家的 RemediationPlan 快照
    HumanFeedback      string                     `json:"human_feedback,omitempty"`       // 来自 req.AnswerText 的人类澄清或备注
    TriggerRound       int                        `json:"trigger_round"`
    ResultJSON         json.RawMessage            `json:"result_json,omitempty"`          // 持久化 e2 终止工具输出，供 approve_e2 还原
}
```

### 3.2 `buildDecisionCard` 选项映射规范

- 当 `IsOverrideConfirm == true`：
  - `Options = ["approve_e2", "clarify_and_rework"]`
  - `Recommended = "approve_e2"`
- 当 `IsOverrideConfirm == false`（场景 3 分裂）：
  - `Options = ["approve_e2", "adopt_expert1", "adopt_expert2", "clarify_and_rework"]`
  - `Recommended = ""`（分裂场景不替人类偏袒任何一方）
- **`Category = session.DecisionCategoryReleaseGate`（`"release-gate"`，复用既有宿主专属最高优枚举，零 `DecisionsView` 分类枚举改动）**，`Tags = ["qc", "duo-review"]`（**必须用连字符 `"duo-review"`，符合 `DecisionTagPattern = ^[a-z0-9][a-z0-9-]{0,23}$`，严禁下划线**）。

### 3.3 `SubmitDecision` 校验与清理清单

1. 卡片 `Kind == DecisionKindArbitration` 时：
   - `SelectedOption` 不在 `card.Options` 中 → 返回同时包装 `ErrInvalidInput` 与 `ErrInvalidDecision` 的错误：`invalid arbitration option %q`；
   - `SelectedOption == "clarify_and_rework"` 且 `strings.TrimSpace(req.AnswerText) == ""` → 返回同时包装 `ErrInvalidInput` 与 `ErrInvalidDecision` 的错误：`clarify_and_rework requires non-empty answer_text`；
   - `SelectedOption == "adopt_expert1"` → `PendingArbitrationDirective.SelectedExpertRole = "expert1"`，`SelectedPlan = card.Arbitration.Expert1.RemediationPlan`，`HumanFeedback = strings.TrimSpace(req.AnswerText)`；
   - `SelectedOption == "adopt_expert2"` → `PendingArbitrationDirective.SelectedExpertRole = "expert2"`，`SelectedPlan = card.Arbitration.Expert2.RemediationPlan`，`HumanFeedback = strings.TrimSpace(req.AnswerText)`；
   - `SelectedOption == "approve_e2"` → `PendingArbitrationDirective.Action = "approve_e2"`，`ResultJSON = card.Arbitration.ResultJSON`；
   - 以上任一成功提交均置 `state.ArbitrationCompleted = true`；
2. 清理时机：
   - `ReportNodeOutcome` 进入新 `StatusWaitingHuman` 或任意终态（`isTerminalStatus(state.Status)`）时清零 `PendingArbitrationDirective`（`OnWorkerDead` 崩溃重派发时保留）；
   - `ResetForRerun` / `AdvanceForRework` 时同时清零 `PendingArbitrationDirective` 与 `ArbitrationCompleted`；
3. 挂起期间若有普通 board 消息到达，必须在 `EnqueueInterjection` 与 `PostBoardMessage` 两条入口均拦截并要求通过 `SubmitDecision` 解决（严禁触发 `answerPendingCardsWithMessageLocked` 自动代答），同时保持 `SubmitDecision` 的 `case DecisionKindArbitration:` 走正常 `state.CurrentEpoch++` 重派发（绝不混入 `DecisionKindTrapHuman` 的零槽位分支）。

### 3.4 Step 1（Red）→ Step 2（Green）→ Step 3（Verify & Commit）

```powershell
gofmt -w internal/worker/runner internal/worker/daemon internal/actor/node
go vet ./...
go test ./internal/actor/node/... ./internal/worker/daemon/... ./internal/server/... -count=1
go test ./... -count=1
```
全绿后原子 `git commit` & `git push`。
