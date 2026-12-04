# 分片 081：前端 `DecisionCardItem.vue` 内联沙盒概念图、多选与多题表单控件

## 1. 目标与边界

1. 升级 `web/src/api/types.ts` 与 `web/src/components/DecisionCardItem.vue`（同时自动生效于 `DecisionsView.vue` 与 `078` `NodeInlinePanel.vue` 内的决策面板）：
   - **内联沙盒概念图按需挂载与隐藏休眠（防多 `iframe` 内存爆炸）**：
     - `DecisionCardItem.vue` 新增可选 `visible?: boolean` prop（默认 `true`；当嵌入在 `NodeInlinePanel.vue` 的 `v-show` 标签页内时绑定 `:visible="activeTab === 'actions'"`）；
     - 当 `card.widget_html` 非空时：**仅在 `card.status === 'PENDING' && props.visible` 下默认自动挂载**安全沙盒 `<iframe sandbox="allow-scripts" referrerpolicy="no-referrer" :srcdoc="card.widget_html">`（**严禁添加 `allow-same-origin`**，确保不可信 Agent 生成的 HTML 永远无法读取宿主 Token 或越权代签提交），并提供一键收起按钮；
     - 对于历史已归档卡片（`card.status !== 'PENDING'`，如 `ANSWERED` / `INVALIDATED`）或面板处于隐藏态时，**默认不实例化 `<iframe>` 且不注册全局 `window` `message` 监听**，仅渲染轻量折叠栏与按钮 `data-testid="btn-toggle-widget-preview"`（「展开概念图预览」），用户主动点击后才按需挂载 `iframe`，杜绝隐藏标签页或历史列表一次性启动数十个运行 JS 的沙盒上下文；
     - 仅在 `iframe` 实际挂载期间监听受限的 `postMessage` `{ type: 'sofa-widget-resize', height }`（仅允许更新 `iframe` 高度，范围钳制在 `140px`–`560px`，收起或卸载时立即移除监听器）；
   - **多选与多题分组控件**：当 `card.questions?.length` 非空时，渲染多题分组表单：
     - `multi_select === true` 渲染复选框组（`<input type="checkbox">`）；
     - `multi_select === false` 渲染单选框组（`<input type="radio">`）；
     - 每题均标注 `recommended` 徽章并保留整卡补充说明文本框，提交时打包为 `answers: Record<string, DecisionAnswer>` 发送至 `POST /api/v1/decisions/{id}/respond`；
   - **零退化兼容**：当仅存在旧版 `card.options`（无 `questions`）时，保持原有单选、`060e` `Other (Custom answer)` 自定义回答与 `selected_option` 提交逻辑 100% 不变；多题 `questions` 中每题同样支持可选自定义回答文本写入 `DecisionAnswer.text`。

**前置依赖**：`060e`, `080`。

---

## 2. 涉及包与文件清单（严格限定 3 个前端文件 + 单测）

- `web/src/api/types.ts`
- `web/src/components/DecisionCardItem.vue`
- `web/src/components/DecisionCardItem.spec.ts`（扩展 `060e` 用例）

---

## 3. 保姆级实现细则与防坑约束

### 3.1 TypeScript 类型扩展（`web/src/api/types.ts`）

```ts
export interface DecisionQuestion {
  id: string
  question: string
  multi_select?: boolean
  options?: string[]
  recommended?: string
}

export interface DecisionAnswer {
  selected_options?: string[]
  text?: string
}
```
- `DecisionCard` 新增可选字段：`widget_html?: string`、`questions?: DecisionQuestion[]`、`answers?: Record<string, DecisionAnswer>`；
- `RespondDecisionPayload` 新增可选字段：`answers?: Record<string, DecisionAnswer>`。

### 3.2 `DecisionCardItem.vue` 安全沙盒与多题状态管理

1. **沙盒 `iframe` 按需挂载、隐藏休眠与安全硬红线**：
   - 当 `card.widget_html` 非空时，渲染容器 `data-testid="decision-widget-box"`：
     - 顶部带极简安全标识栏：`Interactive Concept Widget` + `sandbox: null-origin` + 展开/收起按钮 `data-testid="btn-toggle-widget-preview"`；
     - 维护本地展开状态 `widgetExpanded = ref(props.card.status === 'PENDING')`，实际挂载条件为 `shouldMountIframe = computed(() => Boolean(props.card.widget_html) && widgetExpanded.value && props.visible !== false)`；
     - `<iframe v-if="shouldMountIframe" ref="widgetFrameRef" data-testid="decision-widget-iframe" sandbox="allow-scripts" referrerpolicy="no-referrer" :srcdoc="card.widget_html" :style="{ height: `${widgetHeight}px` }" />`；
     - **高度自适应按需监听**：仅当 `shouldMountIframe.value === true` 时在 `window` 上注册 `message` 监听器（`shouldMountIframe` 变为 `false` 或 `onUnmounted` 时立即 `removeEventListener`），校验 `event.source === widgetFrameRef.value?.contentWindow` 且 `event.origin === 'null'`，仅处理 `data?.type === 'sofa-widget-resize'` 且 `typeof data.height === 'number'` 的消息，将 `widgetHeight` 钳制在 `Math.min(560, Math.max(140, Math.round(data.height)))`；**绝不监听或接受任何来自 `iframe` 的提交/审批指令**。
2. **多题分组回答状态（`questionSelections`）**：
   - 使用 `ref<Record<string, string[]>>({})` 按 `q.id` 初始化（若 `q.recommended` 存在且在选项中，默认预选 `[q.recommended]`）；
   - 当 `q.multi_select` 为 `true` 时绑定复选框切换数组元素；为 `false` 时绑定单选并更新为 `[opt]`；
   - 点击 `Submit Decision` 时：若 `card.questions?.length` 非空，构造 `answers`（每题 `{ selected_options: questionSelections[q.id] ?? [] }`，若有统一补充说明可附于 `answer_text`），在至少有一题已选或 `answerText.trim()` 非空时允许提交。

---

## 4. 必测 TDD Red → Green 用例清单（`web/src/components/DecisionCardItem.spec.ts`）

1. **内联沙盒概念图按需挂载、历史/隐藏态休眠与防越权校验**：
   - 传入 `status: 'PENDING'` 且带 `widget_html: '<div>Wireframe</div><script>...</script>'` 的 `DecisionCard`，断言 `data-testid="decision-widget-iframe"` 直接出现在 DOM 中无需额外点击，且 `sandbox` 属性严格等于 `"allow-scripts"`（不含 `allow-same-origin`）、`srcdoc` 等于 `widget_html`；当切换 `:visible="false"` 时断言 `iframe` 立即卸载；
   - 传入 `status: 'ANSWERED'` 且带 `widget_html` 的历史卡片，断言初始 **不挂载** `decision-widget-iframe`，点击 `data-testid="btn-toggle-widget-preview"` 后才按需挂载；
   - 派发来自其他来源或含非 `sofa-widget-resize` 负载的 `message` 事件，断言不改变高度也不触发 `respond`。
2. **多选复选框 + 多题问卷提交**：
   - 传入包含 2 个问题（Q1 `multi_select: true`，Q2 `multi_select: false`）的 `DecisionCard`，勾选 Q1 的两个选项与 Q2 的一个选项，点击 `Submit Decision`；
   - 断言 `emit('respond')` 载荷中的 `answers` 精确包含 Q1 的 2 个选项与 Q2 的 1 个选项。
3. **旧版单选向后兼容**：
   - 仅传 `options: ['A', 'B']`（无 `questions`），断言仍按单选渲染并提交 `selected_option`。
4.运行 `npm --prefix web run typecheck`、`npm --prefix web test -- --run` 及 `go run ./scripts/build-webui.go` 全部通过。
