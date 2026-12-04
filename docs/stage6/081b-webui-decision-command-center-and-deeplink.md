# 分片 081b：前端作战中心分诊台（`DecisionsView.vue` v2）与单条决策深链闭环

> **上位规范**：执行本分片前必须先通读 [decision-command-center-design.md](./decision-command-center-design.md) §2.5 与 §5.2，并严格对照交互原型 [decision-command-center-prototype.html](./prototypes/decision-command-center-prototype.html)。

## 1. 目标与边界

1. **升级 `web/src/router.ts` 支持单条决策独立深链 `/decisions/{card_id}?run={run_id}&node={node_addr}`**：
   - `ParsedRoute` 新增可选字段 `decisionId?: string`；
   - `parsePath(pathname, search = '')` 在匹配 `/decisions/{card_id}` 时解码 `decisionId`，并同时提取可选 `runId`（支持 `?run=` 或 `?run_id=`）与 `nodeAddr`（支持 `?node=` 或 `?node_addr=`），100% 保持既有 `/runs`、`/runs/:id?node=`、`/decisions`、`/workers`、`/settings` 路由兼容；
   - 新增辅助函数：
     - `replaceDecisionUrl(cardId?: string, runId?: string, nodeAddr?: string): void`（使用 `window.history.replaceState` 无栈同步地址栏）；
     - `buildDecisionShareUrl(cardId: string, runId: string, nodeAddr?: string): string`（生成完整可复制分享链接 `${window.location.origin}/decisions/${encodeURIComponent(cardId)}?run=${encodeURIComponent(runId)}&node=${encodeURIComponent(nodeAddr)}`）。
2. **重构 `web/src/views/DecisionsView.vue` 为「左队列 + 右单舱」作战中心分诊台**：
   - **顶部态势感知漏斗栏**：
     - 项目（`Namespace`）切换胶囊条：汇总待办涉及的全部 `namespace`（含待办计数与存在 `P0` 时的红色脉冲圆点）；
     - 爆炸半径级别胶囊（`ALL`、`P0 全局阻塞`、`P1 关键分支`、`P2 局部微调`）与状态选择器（`PENDING` / `ANSWERED` / `INVALIDATED` / `ALL`）；
     - 6 个受控领域标签过滤条（`#release-gate`、`#security`、`#architecture`、`#schema-api`、`#env-compat`、`#product-ux`）与实时搜索框（匹配问题、节点地址、`run_id`、二级 `#tags`、分支名）；
   - **左栏（5/12 宽）高密度分诊队列 + 防打断状态机**：
     - 使用 `shallowRef<DecisionCard[]>([])` 承载列表，仅渲染紧凑摘要行（`P0/P1/P2 · 阻塞 N 节点` 左色条、`namespace / node_addr`、等待时长、两行问题标题、`#category`/`#tags` 可点击过滤芯片、`含概念图` 标记、`★ 荐` 预览），彻底消灭平铺表单墙；
     - **WebSocket 防抢焦点铁律**：延续 `078b` 的 `{ topics: ['sofa.run.events'] }` + `300ms` 防抖重拉（带 `excludeWidgets: true`），当新 `P0` 卡片涌入排至队首时，只要用户当前 `selectedCardId` 仍在队列中或 `draftsByCard[selectedCardId]` 有未提交修改，**严禁重置 `selectedCardId` 或清空草稿**（仅弹出非阻塞新事件入列提示）；
   - **右栏（7/12 宽）单焦点自包含拍板舱 + 连续清队列动线**：
     - 全页面同一时刻仅渲染当前聚焦的 **1 张** `<DecisionCardItem>`（天然保证全页最多只挂载 **1 个** 概念图沙盒 `iframe`）；
     - 舱顶常驻双按钮：**「复制决策链接」**（复制 `buildDecisionShareUrl`）与 **「跳转至 DAG 节点 ↗」**（调用 `navigateTo('/runs/' + card.run_id + '?node=' + encodeURIComponent(card.node_addr))` 直达 `078b` DAG 工作台定位节点）；
     - 支持键盘 `J` / `K`（当焦点不在 `input`/`textarea`/`select` 内时）上下切卡并调用 `replaceDecisionUrl` 同步地址栏；
     - **`Submit & Next` 体验**：拍板提交成功后自动将焦点平滑切入当前筛选队列中的下一张最高优 `PENDING` 卡片；
   - **外部分享深链点入“已抢答 / 已重跑失效”兜底（`pinnedCard`）**：
     - 当进入 `/decisions/{card_id}?run={run_id}&node={node_addr}` 且目标卡不在默认 `PENDING` 筛选队列中时，自动调用 `getDecision(decisionId, { runId, nodeAddr })` 存入 `pinnedCard`：左侧待办分诊队列保持原样不乱，右侧拍板舱顶部展示深链状态说明横幅（附「返回左侧队列首项」按钮）并完整只读回显归档结论。

**前置依赖**：`076`, `078b`, `081a`。

---

## 2. 涉及包与文件清单（严格限定 4 个前端文件）

- `web/src/router.ts`
- `web/src/router.spec.ts`
- `web/src/views/DecisionsView.vue`
- `web/src/views/DecisionsView.spec.ts`（新增或扩展）

> **严禁越界修改**：`DecisionsView.vue` 直接导入 `router.ts` 的 `currentRoute` 读取 `decisionId`/`runId`/`nodeAddr`，无需改动 `App.vue` 或后端 Go 文件。

---

## 3. 保姆级实现细则与防坑约束

1. **窄屏「队列列表 ⇄ 全屏拍板舱」二级切换（Master-Detail Stack，彻底消灭手机上下长滚！）**：
   - 桌面端（`>= 1024px`）采用 `12` 列双栏网格（左 5 列粘性滚动队列 + 右 7 列 `sticky` 拍板舱同屏并列）；
   - **手机与平板竖屏（`< 1024px`，监听 `window.matchMedia('(max-width: 1023px)')`）** 启用轻量二级视图状态 `mobilePane: 'list' | 'detail'`（绝不把 10 行队列和整张表单上下硬拼在同一屏）：
     - **从导航栏进入裸 `/decisions`（无 `decisionId`）**：初始处于 `'list'` 态，全屏清爽渲染顶部紧凑横向滑动筛选条（`Namespace`、`P0-P2`、`#category` 胶囊均支持 `overflow-x: auto; flex-wrap: nowrap`，隐藏仅桌面端使用的 `J/K` 快捷键提示与长 URL 输入框）+ 高密度待办队列；轻点任意队列行立即切换 `mobilePane = 'detail'` 并滚回顶部；
     - **从飞书/企微/Slack/Telegram 手机端直接点开分享深链 `/decisions/{card_id}?run=...&node=...`**：**初始直接进入 `mobilePane = 'detail'` 态**！打开链接第一屏 100% 聚焦目标拍板舱（零队列遮挡）；
     - **`'detail'` 态吸顶移动导航条（`data-testid="mobile-decision-nav"`）**：渲染 `← 返回队列 (N 待办)` 按钮以及 `◀ 上一条` / `下一条 ▶` 快捷翻卡按钮；点击 `Submit & Next` 提交成功后，若仍有下一条待办则原地保持 `'detail'` 态丝滑切入下一张卡连续批阅，若队列清空则自动切回 `'list'` 空状态页！
2. **路由 `popstate` 与组件卸载清理**：
   - 监听 `currentRoute` 变化：当浏览器前进/后退改变 `decisionId` 时同步切换聚焦卡片或拉取 `pinnedCard`；
   - `onUnmounted` 中务必同时移除键盘 `keydown`（`J`/`K`）监听器、清理 `300ms` WebSocket 防抖定时器并关闭 WebSocket 连接。
3. **草稿按 `card_id` 持久化**：
   - 在 `DecisionsView.vue` 维护 `draftsByCard: Record<string, DecisionDraft>`，用户在卡 A 输入一半切去卡 B 查看再切回卡 A 时，此前勾选和输入的草稿无损保留；卡片提交成功后清理对应草稿。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`web/src/router.spec.ts`**：
   - 验证 `parsePath('/decisions/dec-1', '?run=run-9&node=worker.s3_presigner')` 精确解析出 `{ name: 'decisions', decisionId: 'dec-1', runId: 'run-9', nodeAddr: 'worker.s3_presigner' }`，同时保持 `/decisions`、`/runs/run-9?node=worker.a`、`/workers`、`/settings` 100% 兼容；
   - 验证 `replaceDecisionUrl` 与 `buildDecisionShareUrl` 对含特殊字符的 `dynamic_worker.slice["a/b"]` 正确 URL 编码与往返解码。
2. **`web/src/views/DecisionsView.spec.ts`**：
   - **单焦点与单 `iframe` 封顶**：传入 5 张均含 `has_widget: true` 的 `PENDING` 卡片，断言左侧渲染 5 行紧凑分诊行，而右侧拍板舱仅渲染当前聚焦的 **1 张** `DecisionCardItem`（DOM 中最多只有 **1 个** `decision-widget-iframe`）；
   - **多维漏斗筛选与 `J`/`K` 切卡**：切换 `Namespace` 胶囊、`P0` 胶囊与 `#security` 标签准确过滤队列；触发 `keydown('j')` / `keydown('k')` 切卡并同步地址栏 URL（在 `<textarea>` 聚焦时按 `j` 不误触切卡）；
   - **WebSocket 新 `P0` 涌入不抢焦点不丢草稿**：用户在第 2 张卡输入草稿期间模拟收到 `sofa.run.events` 刷入一张新的置顶 `P0` 卡片，推进 `300ms` 防抖后断言新卡出现在左栏第 1 行，但右侧焦点仍停留在原卡且草稿文本完好无损；
   - **`Submit & Next` 与「跳转至 DAG 节点」**：提交当前第 1 张 `PENDING` 卡后断言自动选中下一张最高优待办；点击「跳转至 DAG 节点」断言导航至 `/runs/{run_id}?node={encodeURIComponent(node_addr)}`；
   - **已抢答分享深链 `pinnedCard` 只读兜底与移动端二级切换**：初始导航至 `/decisions/dec-answered?run=run-9&node=worker.a`（默认 `PENDING` 列表不含该卡），断言组件单点调用 `getDecision('dec-answered', { runId: 'run-9', nodeAddr: 'worker.a' })` 并在右舱展示深链归档横幅与已答复结论；模拟窄屏 `< 1024px` 下进入裸 `/decisions` 默认展示队列列表，点选行或通过 `/decisions/{id}` 深链进入时直接全屏展示拍板舱并可通过 `mobile-decision-nav` 返回队列。
3. 运行 `npm --prefix web run typecheck`、`npm --prefix web test -- --run` 及 `go run ./scripts/build-webui.go` 全部通过。
