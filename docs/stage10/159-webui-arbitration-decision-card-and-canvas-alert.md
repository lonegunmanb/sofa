# 分片 159：Web UI 仲裁分歧干预卡片与无极画布常亮提醒（`web/`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [qc-duo-review-arbitration-design.md](./qc-duo-review-arbitration-design.md) §7。
> **前置依赖**：分片 `157`（`NodeActor` 已暴露 `kind: "arbitration"` 与 `arbitration` 结构体字段）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：
  1. 更新前端 TypeScript 类型定义（`web/src/api/types.ts`），新增 `kind: 'arbitration'` 及只读结构 `arbitration?: ArbitrationDecisionContext`（与后端 JSON 字段名 1:1 对齐，响应负载复用既有 `RespondDecisionPayload` 的 `selected_option` + `answer_text`）；
  2. 在 `web/src/components/DecisionCardItem.vue`（及挂载它的 `NodeInlinePanel.vue`、`NodeInspectorDrawer.vue` 与 `DecisionsView.vue`）中为 `card.kind === 'arbitration'` 渲染专属的**三方分歧摘要与拍板面板**，并在 **`DecisionCardItem.vue` / `NodeInlinePanel.vue` 对 `card.kind === 'arbitration'` 禁用自由文本替代选项开关（`useCustomAnswer`）**，强制从结构化按钮中择一：
     - 顶部状态标签：区分「专家意见分裂（`verdict_conflict` / `criteria_mismatch`）」与「2:1 推翻 QC 待人工确认（`is_override_confirm`）」；
     - **原 QC 拒稿摘要**：展示 `qc_summary` 与 `failed_criteria` 标签列表；
     - **`expert1` 与 `expert2` 并列诊断卡片**：各自展示 `verdict` badge（`overrule_qc` / `uphold_qc`）、`failed_criteria`、`file:line` 依据列表、`remediation_plan` 与 `summary`；
     - **一键拍板操作栏**（全部复用既有 `POST /api/v1/decisions/{id}/respond`，负载字段为 **`selected_option` + `answer_text`**，严禁自创 `feedback`）：
       - 「直接放行 `e2` 通关」→ 提交 `{ selected_option: 'approve_e2' }`；
       - 非 `is_override_confirm` 时显示「采纳 `expert1` 方案跑 `e3`」（`adopt_expert1`）与「采纳 `expert2` 方案跑 `e3`」（`adopt_expert2`）；
       - 「补充人工澄清说明后重跑」（`clarify_and_rework`）：点击后展开必填文本域，空白时禁用提交按钮并提示输入澄清说明，提交 `{ selected_option: 'clarify_and_rework', answer_text: '...' }`；
  3. 在 `web/src/components/DagCanvas.vue` 的 `dimClassOf` 中，对 `normalizedQuery.value` 非空（搜索态）分支**仅豁免 `statusOf(item) === 'WAITING_HUMAN'`**（返回 `'is-hot-live'`，**严禁**直接调用包含 `RUNNING`/`FAILED` 的 `isHot(item)`，否则会击穿存量单测 `DagCanvas.spec.ts:368-371`），使 `WAITING_HUMAN`（含 `arbitration` 决策）节点在常规、Spotlight 与搜索框非空状态下均保持 **100% 亮度常亮提醒**；
  4. 在 `web/src/components/NodeInspectorDrawer.vue`（第 359 行附近）与 `NodeInlinePanel.vue` 中，将挂起的 `card.kind === 'arbitration'` 纳入底部看板自由聊天输入框的置灰禁用条件（与 `trap_human` / `trap_pr_closed` 对齐），防止操作员误发自由消息撞上后端 409；
  5. 补全 Vitest + Vue Test Utils 单元测试（`DecisionCardItem.spec.ts` 与 `DagCanvas.spec.ts`）。
- **严禁触碰的禁区**：
  - **严禁**修改任何 Go 后端代码或新增 HTTP API；
  - **严禁**破坏现有 `request_decision`、`pause_for_human`、`trap_human`、`trap_pr_closed` 卡片的渲染与既有测试。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `web/src/api/types.ts` | 新增 `ArbitratorEvidence`、`ArbitratorOpinion`、`ArbitrationDecisionContext` 类型，`DecisionCard.kind` 联合类型加入 `'arbitration'`，新增可选字段 `arbitration?: ArbitrationDecisionContext` |
| Modify | `web/src/components/DecisionCardItem.vue` | 新增 `card.kind === 'arbitration'` 渲染分支（三方分歧摘要、双专家 `file:line` 依据与方案、禁用 `useCustomAnswer`、三选一按钮与 `clarify_and_rework` 必填 `answer_text` 校验，复用既有 `respond` emit / API 调用） |
| Modify | `web/src/components/NodeInlinePanel.vue`、`web/src/components/NodeInspectorDrawer.vue` | 确保内联画布展开面板与侧边抽屉均原地渲染 `arbitration` 卡片、不展示自由文本替代开关，并将挂起的 `card.kind === 'arbitration'` 纳入底部看板聊天输入框禁用判定 |
| Modify | `web/src/components/DagCanvas.vue` | `dimClassOf` 在 `normalizedQuery.value` 搜索分支中**仅豁免 `statusOf(item) === 'WAITING_HUMAN'`**（返回 `'is-hot-live'`，保持 `RUNNING`/`FAILED` 仍返回 `'is-dimmed-search'` 以兼容 `DagCanvas.spec.ts:368`） |
| Modify | `web/src/components/DecisionCardItem.spec.ts`、`web/src/components/DagCanvas.spec.ts` | 新增仲裁卡片全量 Vitest 单测（分裂场景 4 按钮、2:1 高危确认 2 按钮、禁用 `useCustomAnswer`、`clarify_and_rework` 空文本拦截、正确 `{ selected_option, answer_text }` 载荷提交），以及 `DagCanvas` 搜索态 `WAITING_HUMAN`（`worker.gate`）100% 常亮且存量 `worker.live`/`worker.bad` 仍保持 `'is-dimmed-search'` 的断言 |

---

## 3. 核心契约与保姆级 TDD 执行步骤

### 3.1 前后端 JSON 字段 1:1 映射表

```ts
export interface ArbitratorEvidence {
  file: string;
  line: number;
  quote?: string;
}

export interface ArbitratorOpinion {
  expert_role: 'expert1' | 'expert2';
  verdict: 'overrule_qc' | 'uphold_qc';
  failed_criteria?: string[];
  evidence?: ArbitratorEvidence[];
  root_cause?: string;
  remediation_plan?: string;
  summary: string;
}

export interface ArbitrationDecisionContext {
  trigger_round: number;
  route_reason: string;
  split_reason?: 'verdict_conflict' | 'criteria_mismatch';
  is_override_confirm: boolean;
  failed_criteria?: string[];
  qc_summary: string;
  expert1: ArbitratorOpinion;
  expert2: ArbitratorOpinion;
}
```

### 3.2 Step 1（Red）：编写失败 Vitest 单测（`DecisionCardItem.spec.ts`）

1. 渲染 `kind: 'arbitration'`（`is_override_confirm: false`，`split_reason: 'verdict_conflict'`）：
   - 断言页面展示原 QC 摘要、`expert1` 与 `expert2` 各自的 `verdict` 与 `file:line`（如 `internal/foo.go:42`）；
   - 断言存在「直接放行 `e2` 通关」、「采纳 `expert1` 方案跑 `e3`」、「采纳 `expert2` 方案跑 `e3`」、「补充人工澄清说明后重跑」4 个操作入口；
   - 点击「直接放行 `e2` 通关」→ 断言 emit / 提交 `{ selected_option: 'approve_e2' }`；
   - 点击「采纳 `expert1` 方案跑 `e3`」→ 断言提交 `{ selected_option: 'adopt_expert1' }`；
   - 选择「补充人工澄清说明后重跑」且未输入文字 → 断言提交按钮被禁用；输入 `"按方案 X 执行"` 后提交 → 断言提交 `{ selected_option: 'clarify_and_rework', answer_text: '按方案 X 执行' }`；
   - 断言不显示普通卡片的「Other (Custom answer)」自由输入开关；
2. 渲染 `kind: 'arbitration'`（`is_override_confirm: true`）：
   - 断言**不显示** `adopt_expert1` / `adopt_expert2` 按钮，仅展示「直接放行 `e2` 通关」与「补充人工澄清说明后重跑」；
3. 回归验证：既有 `request_decision` / `trap_human` 测试全部保持通过。

### 3.3 Step 2（Green）& Step 3（Verify & Commit）

```powershell
cd d:\project\sofa\web
npm test -- --run
npm run build
```
全绿后原子 `git commit` & `git push`。
