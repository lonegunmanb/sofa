# 分片 081a：前端 `DecisionCardItem.vue` 自包含现场简报、零外联票据沙盒概念图与多选/多题表单

> **上位规范**：执行本分片前必须先通读 [decision-command-center-design.md](./decision-command-center-design.md) §2.3、§2.4 与 §5.1，并对齐交互原型 [decision-command-center-prototype.html](./prototypes/decision-command-center-prototype.html)。

## 1. 目标与边界

1. **升级 `web/src/api/types.ts` 与 `web/src/api/client.ts`**：
   - 补齐 `DecisionCategory`、`DecisionQuestion`（含 `multi_select`、`option_hints`）、`DecisionAnswer`、`DecisionContextSnapshot` 以及 `DecisionCard` 的新增字段（`category`、`tags`、`recommended_reason`、`option_hints`、`has_widget`、`questions`、`answers`、`snapshot`、`namespace`、`priority`、`blocking_count`、`blocking_nodes`）；
   - `RespondDecisionPayload` 新增 `answers?: Record<string, DecisionAnswer>`；
   - `client.ts` 新增：
     - `getDecision(id: string, opts?: { runId?: string; nodeAddr?: string }): Promise<DecisionCard>`（调用 `GET /api/v1/decisions/{id}?run=...&node=...`）；
     - `mintDecisionWidgetTicket(runId: string, cardId: string, nodeAddr?: string): Promise<{ ticket: string; expires_at: string }>` 与 `buildDecisionWidgetUrl(runId: string, cardId: string, ticket?: string): string`；
     - 扩展 `listDecisions` 可选查询参数（`namespace`、`category`、`tag`、`priority`、`excludeWidgets`）。
2. **升级 `web/src/components/DecisionCardItem.vue`（同时服务于分诊台右舱与 `078a` `NodeInlinePanel.vue` 图内对话时间线）**：
   - **自包含现场简报（Zero-Click Context Brief）**：在标题下方渲染触发事实 `card.context`、AI 推荐理由 `card.recommended_reason` 以及双栏宿主客观微快照（左栏：`snapshot.node_kind`、`work_branch`、短 `commit_sha`、`recent_human_context`；右栏：`blocking_nodes` 下游阻塞链或 `0 下游阻塞` 提示、最新 `Checkpoint` 的 `completed` 与 `test_evidence`）；
   - **零外联票据沙盒 `iframe` 按需挂载、隐藏休眠与节流自适应高度**：
     - 新增可选 props：`visible?: boolean`（默认 `true`）与 `inTimeline?: boolean`（默认 `false`）；
     - 当 `card.has_widget || Boolean(card.widget_html)` 时渲染 `data-testid="decision-widget-box"`（带 `sandbox: null-origin · connect-src 'none'` 徽标与展开/收起按钮 `data-testid="btn-toggle-widget-preview"`）；
     - 默认展开态：`card.status === 'PENDING'` 时初始为 `true`，历史 `ANSWERED` / `INVALIDATED` 卡初始为 `false`（休眠零内存）；
     - 仅当 `shouldMountIframe`（展开且 `props.visible !== false`）为真时按需申请短效票据并挂载 `<iframe sandbox="allow-scripts" referrerpolicy="no-referrer" :src="widgetSrc">`（**严禁添加 `allow-same-origin`、`allow-popups` 或 `allow-top-navigation`**；收起、隐藏或变为 `ANSWERED` 时立即 `v-if` 卸载 `iframe` 并移除 `window` `message` 监听）；
     - `postMessage` 守卫：严格核对 `event.source === widgetFrameRef.value?.contentWindow && event.origin === 'null'`，**仅**接受 `{ type: 'sofa-widget-resize', height: number }`，钳制在 `140px`～`560px`，且实施 **`>= 4px` 高度变化阈值 + `150ms` 时间节流**，丢弃一切其他消息；
   - **多选/多题表单、`option_hints`、快车道与 `060e` 100% 兼容**：
     - 当 `card.questions?.length > 0` 时渲染多题分组（`multi_select` 复选框 / 单选框 + `recommended` 徽标 + `option_hints` 副标题 + 每题可选备注 `DecisionAnswer.text`）；
     - 传统单题非 `trap` 卡片完整保留 `060e` 的 `Other (Custom answer)` 单选项（`CUSTOM_OPTION_ID = '__sofa_custom__'`），并在含 `card.recommended` 时提供次级快捷按钮 `data-testid="quick-adopt-recommended-${card.card_id}"`（「一键采纳推荐值」）；
     - `trap_human` / `trap_pr_closed` **严禁**渲染 `Other (Custom answer)` 或快车道按钮，确保确定性路由不变；
     - `ANSWERED` 只读区同步支持结构化 `card.answers` 多题结论回显。

**前置依赖**：`060e`, `080b`。

---

## 2. 涉及包与文件清单（严格限定 4 个前端文件）

- `web/src/api/types.ts`
- `web/src/api/client.ts`
- `web/src/components/DecisionCardItem.vue`
- `web/src/components/DecisionCardItem.spec.ts`

> **严禁越界修改**：本分片不修改 `router.ts` 或 `DecisionsView.vue`（留归 `081b` 专注完成）。

---

## 3. 保姆级实现细则与防坑约束

1. **票据获取与竞态取消防漏**：
   - 当 `shouldMountIframe` 变为 `true` 时：设置递增 `ticketReqSeq` 发起 `mintDecisionWidgetTicket(card.run_id, card.card_id, card.node_addr)`（开发态无 Token 时若接口返回空票据亦可用 `buildDecisionWidgetUrl(runId, cardId)` 直接加载，因服务端 `/widget` 在无 Token `DevMode` 下直接放行且同样返回 `ArtifactPreviewCSP` 头！）；若请求返回前用户已切卡或收起预览（`seq !== ticketReqSeq`），直接丢弃过期结果；
   - 票据默认 `5m` 有效，组件记录 `expires_at` 并在到期前 `30s`（仅当 `shouldMountIframe` 仍为真时）静默续签或提供刷新按钮，避免长时间盯盘后重展白屏。
2. **向后兼容 `060e` 既有测试选择器**：
   - 保持 `060e` 中已约定的全部 `data-testid`（如 `decision-option-custom-${card.card_id}`、`custom-answer-required-${card.card_id}`、`decision-answered-summary-${card.card_id}`、`submit-decision-${card.card_id}`、`feedback-${card.card_id}`）原名不变，确保 `060e` 所有既有单测断言 100% 绿灯。
3. **草稿双向同步与移动端触控体验**：
   - 支持可选 `initialDraft` / `@update:draft` 事件（或按 `card.card_id` 稳定保持内部状态），方便 `081b` 分诊台在左右切卡与后台 WebSocket 刷新时完整保留用户未提交的勾选和草稿文本；
   - **触屏与窄屏适配（`< 768px`）**：单选/复选选项 `<label>` 保证最小可点触高度 `min-height: 44px`；内嵌概念图沙盒 `iframe` 宽度 `100%` 自适应且窄屏最大高度钳制为 `min(420px, 55dvh)`（保证用户在手机上总有外层页面留白可顺畅上下滑动，不被长 `iframe` 吞没手势）；底部提交动作栏预留 `padding-bottom: env(safe-area-inset-bottom, 0px)` 安全区。

---

## 4. 必测 TDD Red → Green 用例清单（`web/src/components/DecisionCardItem.spec.ts`）

1. **自包含现场简报渲染**：
   - 传入含 `context`、`recommended_reason`、`blocking_count: 4`、`blocking_nodes` 与 `snapshot`（`work_branch`、`commit_sha`、`completed`、`test_evidence`）的卡片，断言简报区完整展示触发事实、推荐理由、阻塞链与最新 Checkpoint 证据。
2. **票据沙盒按需挂载、历史/隐藏态休眠、节流与防越权拦截**：
   - `PENDING` 且 `has_widget: true` 的卡片挂载后自动请求 `mintDecisionWidgetTicket` 并渲染 `data-testid="decision-widget-iframe"`，断言 `sandbox === "allow-scripts"`（不含 `allow-same-origin`）、`referrerpolicy === "no-referrer"` 且 `src` 指向 `/api/v1/runs/.../decisions/.../widget?ticket=...`；当 `:visible="false"` 时断言 `iframe` 立即从 DOM 卸载；
   - `ANSWERED` 且 `has_widget: true` 的卡片初始不请求票据也不渲染 `iframe`，点击 `btn-toggle-widget-preview` 后才按需加载；
   - 伪造来自 `iframe` 的 `{ type: 'respond', selected_option: 'approve' }` 或非 `'null'` origin 的消息，断言**绝不触发** `respond` 事件；连续高频发送 `< 4px` 差值或 `< 150ms` 间隔的 `sofa-widget-resize` 消息被正确节流钳制在 `[140, 560]`。
3. **多选复选框 + 多题备注提交 + `ANSWERED` 回显**：
   - 2 道题（Q1 `multi_select: true` 带 `option_hints`，Q2 `multi_select: false`），勾选 Q1 两项并填单题备注、选 Q2 一项后提交，断言 `respond` 载荷精确包含 `answers` 结构；切换为 `ANSWERED` 态后只读区准确回显多题答案。
4. **`060e` `Other` 自定义回答与「一键采纳推荐值」兼容**：
   - 保持 `060e` 全部用例通过，并验证单题非 `trap` 卡片点击 `quick-adopt-recommended-<id>` 直接以 `selected_option: card.recommended` 触发 `respond`，而 `trap_human` 不展示 `Other` 与快车道按钮。
5. 运行 `npm --prefix web run typecheck`、`npm --prefix web test -- --run` 及 `go run ./scripts/build-webui.go` 全部通过。
