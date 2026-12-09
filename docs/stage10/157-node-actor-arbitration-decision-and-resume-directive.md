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
     - 选择 `clarify_and_rework` 时**强制要求** `strings.TrimSpace(Feedback) != ""`（否则返回 `ErrInvalidInput`）；
     - 校验通过后，将结构化的 **`ArbitrationResumeDirective`** 持久化至 `NodeState.PendingArbitrationDirective`，标记卡片 `ANSWERED`，并按既有 `SubmitDecision` 恢复路径触发新 epoch；
  4. 将 `PendingArbitrationDirective` 经 `daemon.StartNodeReq` 透传至 `runner.NodeExecutionRequest.ArbitrationDirective`（执行完毕进入终态后清零）。
- **严禁触碰的禁区**：
  - **严禁**新增任何 Dapr Actor 或修改 `RunActor`、`MergeActor`、`ProcessRegistryActor`、`MCPEventJournalActor`；
  - **严禁**新增新的 HTTP 路由——必须 100% 复用既有 `POST /api/v1/decisions/{id}/respond` 与 `GET /api/v1/decisions`；
  - **严禁**修改 `WorkerRunner` 消费 `ArbitrationDirective` 的业务执行逻辑（在分片 `158` 独立完成）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/worker/runner/types.go` | 新增 `ArbitrationDirectiveAction` 常量（`approve_e2`、`adopt_expert1`、`adopt_expert2`、`clarify_and_rework`）、`ArbitrationResumeDirective` 结构体（含 `Action`、`SelectedExpertRole`、`SelectedPlan`、`HumanFeedback`、`TriggerRound`、`ArbitrationCompleted: true`），并在 `NodeExecutionRequest` 新增 `ArbitrationDirective *ArbitrationResumeDirective` |
| Modify | `internal/worker/daemon/types.go`（或对应 `StartNodeReq` 所在文件） | `StartNodeReq` 增加 `ArbitrationDirective *runner.ArbitrationResumeDirective` 并在派发执行时透传给 `NodeExecutionRequest` |
| Modify | `internal/actor/node/actor.go`（及相关类型文件） | 新增 `DecisionKindArbitration = "arbitration"`、`ArbitrationDecisionContext`、`DecisionCard.Arbitration`、`NodeState.PendingArbitrationDirective`；更新 `buildDecisionCard`、`SubmitDecision`、`isTrapDecisionKind`/门禁检查（`DecisionKindArbitration` 同样只能通过 `SubmitDecision` 解决，不能被普通 board 消息绕过）与 `StartNodeReq` 组装 |
| Modify | `internal/actor/node/node_integration_test.go`（或新建 `arbitration_decision_test.go`） | 覆盖 `ReportNodeOutcome` 建卡、`SubmitDecision` 全部 4 种选项正反例、防普通消息绕过与恢复透传 `StartNodeReq.ArbitrationDirective` 的单测 |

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
    HumanFeedback      string                     `json:"human_feedback,omitempty"`       // 人类补充澄清或备注
    TriggerRound       int                        `json:"trigger_round"`
}
```

### 3.2 `buildDecisionCard` 选项映射规范

- 当 `IsOverrideConfirm == true`：
  - `Options = ["approve_e2", "clarify_and_rework"]`
  - `Recommended = "approve_e2"`
- 当 `IsOverrideConfirm == false`（场景 3 分裂）：
  - `Options = ["approve_e2", "adopt_expert1", "adopt_expert2", "clarify_and_rework"]`
  - `Recommended = ""`（分裂场景不替人类偏袒任何一方）
- `Category = "arbitration"`，自动附带 `Tags = ["qc", "duo_review"]`。

### 3.3 `SubmitDecision` 校验清单

1. 卡片 `Kind == DecisionKindArbitration` 时：
   - `SelectedOption` 不在 `card.Options` 中 → 返回 `ErrInvalidInput`：`invalid arbitration option %q`；
   - `SelectedOption == "clarify_and_rework"` 且 `strings.TrimSpace(req.Feedback) == ""` → 返回 `ErrInvalidInput`：`clarify_and_rework requires non-empty feedback`；
   - `SelectedOption == "adopt_expert1"` → `PendingArbitrationDirective.SelectedExpertRole = "expert1"`，`SelectedPlan = card.Arbitration.Expert1.RemediationPlan`；
   - `SelectedOption == "adopt_expert2"` → `PendingArbitrationDirective.SelectedExpertRole = "expert2"`，`SelectedPlan = card.Arbitration.Expert2.RemediationPlan`；
   - `SelectedOption == "approve_e2"` → `PendingArbitrationDirective.Action = "approve_e2"`；
2. 节点进入 `SUCCEEDED` / `FAILED` / `CANCELLED` / `FALLBACK_TRIGGERED` 时清零 `PendingArbitrationDirective`；
3. 挂起期间若有普通 board 消息到达，不得自动跳过 `DecisionKindArbitration` 卡片（同 `trap "human"` 保护语义）。

### 3.4 Step 1（Red）→ Step 2（Green）→ Step 3（Verify & Commit）

```powershell
gofmt -w internal/worker/runner internal/worker/daemon internal/actor/node
go vet ./...
go test ./internal/actor/node/... ./internal/worker/daemon/... ./internal/server/... -count=1
go test ./... -count=1
```
全绿后原子 `git commit` & `git push`。
