# 分片 060e（P0 最高优）：前端 `DecisionCardItem.vue` 支持「Other / 自定义回答」与已答复状态展示

## 1. 背景调查结论与边界

1. **后端与 CLI 现状（已原生支持，零后端改动）**：
   - `NodeActor.SubmitDecision`（`internal/actor/node/actor.go`）在 `DecisionKindRequestDecision` / `DecisionKindPauseForHuman` 分支中已原生支持 `SelectedOption == ""` 且 `AnswerText != ""` 的纯自定义回答，并专门格式化为 `Human response (<question>): <answer_text>` 注入恢复会话上下文；
   - CLI `sofa decisions respond <id> --comment "..."`（不传 `--choice`）亦已原生支持；
   - 唯一阻碍在前端 `web/src/components/DecisionCardItem.vue`：`initialOption` 强制预选第 1 个（或 `recommended`）`<input type="radio">`，用户无法取消单选，列表末尾也没有「Other / 自定义回答」单选项，导致即使在文本框输入了替代方案，提交载荷仍会错误带上预设选项 ID。
2. **本微切片目标（严格限定前端 `DecisionCardItem.vue`）**：
   - 对非 `trap` 决策卡（`card.kind === 'request_decision'` 且存在预设 `options` 时），在单选列表末尾自动追加一项 **`Other (Custom answer)`** 单选项（内部哨兵值 `'__sofa_custom__'`，`data-testid="decision-option-custom-${card.card_id}"`）：
     - 选中任一预设选项时：提交 `{ selected_option: selectedOption, answer_text: answerText }`（文本框为可选补充说明）；
     - 选中 **`Other (Custom answer)`** 时：文本框变为**必填**自定义答案输入（空串时禁用 `Submit Decision` 按钮并提示需输入自定义回答），提交时将 `selected_option` 置为 `undefined`、仅携带 `answer_text: answerText.trim()`，100% 对接后端 `Human response (...)` 自定义回答分支；
   - **严守 `trap` 确定性路由红线**：当 `isTrap === true`（`trap_human` / `trap_pr_closed`）时，宿主 `after` 链依赖声明的 `trap_options` ID 进行分支路由，**绝不渲染 `Other (Custom answer)` 项**；
   - 补齐 `card.status === 'ANSWERED'` / `'INVALIDATED'` 的只读结果回显区（展示已选选项 + 补充说明，或纯自定义回答 `Custom answer: ...`），直接供 `DecisionsView.vue` 与 `060d` 看板对话流复用。

**前置依赖**：Stage 5（`055`；文件与 `060b`、`060c`、`060d` 100% 物理正交，**可与 `060b` 完全并行开发**）。

---

## 2. 涉及包与文件清单（严格限定 2 个文件）

- `web/src/components/DecisionCardItem.vue`
- `web/src/components/DecisionCardItem.spec.ts`（新增）

> **严禁越界修改**：本分片不修改任何后端 Go 文件、`web/src/api/*` 或 `NodeInspectorDrawer.vue`（与 `060b`–`060d` 零文件交集）。

---

## 3. 保姆级实现细则与防坑约束

1. **内部哨兵常量与合法性防止冲突**：
   - 定义 `const CUSTOM_OPTION_ID = '__sofa_custom__'`（即使极端情况下 Agent 传入了字面量同名选项也可区分，或使用独立布尔/模式态 `useCustomAnswer = computed(() => !isTrap.value && selectedOption.value === CUSTOM_OPTION_ID)`）；
   - 仅当 `!isTrap.value && trapOptions.value.length > 0` 时，在 `options-list` 末尾渲染：
     ```html
     <label class="row option-item">
       <input
         v-model="selectedOption"
         type="radio"
         :name="`opt-${card.card_id}`"
         :value="CUSTOM_OPTION_ID"
         :data-testid="`decision-option-custom-${card.card_id}`"
       />
       <span :data-testid="`decision-option-custom-label-${card.card_id}`">Other (Custom answer)</span>
     </label>
     ```
2. **校验与提交载荷组装**：
   - 新增 `const customAnswerMissing = computed(() => useCustomAnswer.value && !answerText.value.trim())`；
   - `canSubmit` 在 `customAnswerMissing.value === true` 时返回 `false`，并展示轻提示（`data-testid="custom-answer-required-${card.card_id}"`）：`Please enter your custom answer before submitting.`；
   - `submitChoice()` 中：当 `useCustomAnswer.value` 为真时，`emit('respond', props.card.card_id, { run_id: props.card.run_id, node_addr: props.card.node_addr, selected_option: undefined, answer_text: answerText.value.trim() })`！
3. **非 `PENDING` 卡片只读结论展示**：
   - 当 `card.status === 'ANSWERED'` 时，渲染 `data-testid="decision-answered-summary-${card.card_id}"`：
     - 若 `card.selected_option` 非空：展示所选选项标签/ID，若有 `card.answer_text` 一并展示；
     - 若 `card.selected_option` 为空且 `card.answer_text` 非空：展示 `Custom answer` 徽标与 `card.answer_text` 正文；
   - 当 `card.status === 'INVALIDATED'` 且 `card.invalidated_reason` 非空时，展示失效原因。

---

## 4. 必测 TDD Red → Green 用例清单（`web/src/components/DecisionCardItem.spec.ts`）

1. **`request_decision` 二选一切换自定义答案提交**：
   - 传入 `kind: 'request_decision'`、`options: ['Option A', 'Option B']`、`recommended: 'Option A'`，初始默认选中 `Option A`；
   - 切换选中 `data-testid="decision-option-custom-<id>"`，断言未填文本时 `submit-decision-<id>` 处于 `disabled` 且显示必填提示；
   - 在 `feedback-<id>` 输入 `"Neither A nor B; use streaming parser"` 后点击提交，断言 `respond` 事件载荷中 `selected_option` 为 `undefined`、`answer_text` 为 `"Neither A nor B; use streaming parser"`。
2. **`trap_human` / `trap_pr_closed` 严禁出现自定义答案单选项**：
   - 传入 `kind: 'trap_human'`（含 `approve` / `reject` 两个 `trap_options`），断言 DOM 中**不存在** `decision-option-custom-<id>`，保持原有 `require_feedback` 校验 100% 不变。
3. **已答复（`ANSWERED`）卡片回显**：
   - 分别传入带 `selected_option: 'Option B'` 与纯自定义回答（`selected_option: ''`, `answer_text: 'Use plan C'`）的 `ANSWERED` 卡片，断言只读摘要区准确渲染对应结论且隐藏提交表单。
4. 运行 `npm --prefix web run typecheck`、`npm --prefix web test -- --run` 及 `go run ./scripts/build-webui.go` 全部通过。
