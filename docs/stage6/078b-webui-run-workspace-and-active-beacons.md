# 分片 078b：`RunDetailView.vue` 全屏工作台、`NodeInlinePanel` 接入与活跃信标深链联动

## 1. 目标与边界

1. 升级 `web/src/api/client.ts`、`web/src/App.vue`、`web/src/views/RunsView.vue` 与 `web/src/views/DecisionsView.vue`（彻底根除全站各路由页面的无过滤 WebSocket 流式洪泛、大载荷角标轮询与无防抖重扫）：
   - `connectWS(runId, onEvent, opts?: { topics?: string[]; autoReconnect?: boolean })` 支持附加 `?topics=...` 查询参数（当 `runId` 非空且未传 `topics` 时保持纯 `/api/v1/ws?run_id=...` 原 URL 格式以 100% 兼容既有单测），并在非主动 `close()` 断开时提供指数退避自动重连（`500ms -> 1s -> 2s -> 5s` 上限）；
   - `client.ts` 新增 `getPendingDecisionCount()`（调用 `076b` 的 `GET /api/v1/decisions?status=PENDING&count_only=true`，兼容回退 `exclude_widgets=true`）：`App.vue` 顶栏角标改调此轻量接口，**彻底杜绝为读一个数字而传输解析数 MB 的 `widget_html`**；
   - `App.vue`、`RunsView.vue` 与 `DecisionsView.vue` 的全局 WebSocket 全部统一改为传 `{ topics: ['sofa.run.events'] }`（彻底拒收全服高频 `sofa-events` LLM token delta），并将各自的刷新函数（`loadPendingDecisionCount`、`loadRuns`、`loadDecisions`）统一包装为 **`300ms` 防抖合并调用**（组件卸载时清理定时器）；
   - `App.vue` 中所有顶层路由视图（`RunsView`、`RunDetailView`、`DecisionsView`、`SettingsView` 及 `WorkersView` 等）改用 `defineAsyncComponent` 按路由异步分包懒加载，减小首屏 JS 解析体积；
   - **移动端外壳底座与 `RunsView.vue` 响应式表格转卡片规范**：
     - `web/index.html` 补齐 `viewport-fit=cover`，`web/src/style.css` 引入 `100dvh` 动态视口高度、`env(safe-area-inset-bottom)` 底部安全区变量，并在 `@media (max-width: 767px) and (hover: none)` 下强制 `input, select, textarea { font-size: 16px; }`（彻底杜绝 iOS Safari / 飞书 / 企微内置 WebView 点击输入框时自动强制放大页面）；
     - `App.vue` 顶栏在 `< 768px` 下改为紧凑不折行布局：主导航 `nav` 支持单行横向滑动（`overflow-x: auto; flex-wrap: nowrap; scrollbar-width: none`），右侧冗长的 `Bearer Token (sessionStorage)` 徽标收拢为状态圆点 + 短 `Auth` 按钮，`.content` 内边距收紧至 `0.75rem`；
     - `RunsView.vue` 修复 5 列裸 `<table>` 在手机上横向撑爆 `850px+` 的缺陷：桌面端（`>= 768px`）外包 `.table-scroll-wrap { overflow-x: auto }` 保持完整 5 列表格；手机端（`< 768px`）通过纯 CSS 媒体查询将 `tr` 转为独立圆角卡片堆叠（`thead` 隐藏，首行展示可点击截断 `Run ID` + `Status` 徽标，次行展示 `Namespace` + 紧凑时间，底部操作栏突出主按钮 `Inspect` 并将 `Pause / Immediate / Resume / Delete` 做触控防误触排布或收纳进 `更多 ▾`）；
   - 当 `currentRoute.name === 'run-detail'` 时，为 `<main>` 挂载 `.content-fullbleed`（取消 `max-width: 1280px` 与内边距限制，占满剩余视口高度）。
2. 重构 `web/src/views/RunDetailView.vue` 接入 `DagCanvas.vue`（`077`）、`NodeInlinePanel.vue`（`078a`）与手机窄屏节点底部抽屉：
   - **方案 A 工作台顶栏（含窄屏折叠）**：桌面端左侧放 `← All Runs`、`runId`、状态徽标与紧凑运行控制（`Pause (Planned)`、`Pause (Immediate)`、`Resume`、`Delete`），中部放 `/runs/{run_id}?node=` 深链输入框与「复制深链」，右侧放节点搜索框与「收起卡片」；**手机端（`< 768px`）** 将低频运行控制收纳进 `操作 ▾` 下拉菜单，长深链输入框简化为单颗 `🔗` 复制深链按钮，避免顶栏吞噬画布高度；
   - **副栏活跃信标与图控**：固定展示所有 `RUNNING` / `WAITING_HUMAN` / `FAILED` 活跃节点胶囊（点击即居中聚焦并展开；`< 768px` 下改为单行横向可滑胶囊条 `overflow-x: auto; flex-wrap: nowrap`），附「轮巡运行中」、「摊开全部分支」与「因果追光」开关；
   - **桌面原地多卡展开 vs 手机底部全宽抽屉（Mobile Bottom Sheet）双模自适应**：
     - 桌面/平板横屏（`>= 768px`）：用 `expandedNodeAddrs: Set<string>` 驱动 `DagCanvas` 的 `#expanded="{ node }"` 插槽在节点卡片内原地展开多个 `<NodeInlinePanel :key="node.canonical_address" ... />`；
     - **手机窄屏（`< 768px`，监听 `window.matchMedia('(max-width: 767px)')`）**：点击节点或活跃信标时，画布聚焦高亮该节点但**不在缩放坐标系内部撑大卡片**，而是通过 `<Teleport to="body">` 在视口底部弹出高 `78dvh`（支持切换 `94dvh` 全高、带顶部拖拽把手、`✕` 关闭按钮与底部 `env(safe-area-inset-bottom)` 安全区内边距）的**全宽底部抽屉**挂载当前聚焦节点的 `<NodeInlinePanel>`，彻底解决手机缩放画布内看日志字太小、弹软键盘顶飞画布的顽疾！
   - **URL `?node=` 双向深链聚焦**：监听 `currentRoute.value.nodeAddr` 与节点列表就绪状态，自动调用 `dagCanvasRef.value?.focusNode(nodeAddr, true)`；点击节点 `#URL` 或活跃信标时调用 `replaceRunNodeQuery` 同步地址栏。

**前置依赖**：`076b`, `077`, `078a`。

---

## 2. 涉及包与文件清单（严格限定 6 个文件）

- `web/index.html` & `web/src/style.css`（移动端 `viewport-fit=cover`、`100dvh` 安全区与 `16px` 防自动缩放底座）
- `web/src/api/client.ts`
- `web/src/App.vue`
- `web/src/views/RunsView.vue`
- `web/src/views/DecisionsView.vue`
- `web/src/views/RunDetailView.vue`
- `web/src/__tests__/run-dag-ws.spec.ts`

*(注：本分片在 `RunDetailView.vue` 右侧先保留极简可收起的 `Run Outputs` 侧栏，下一分片 `079` 立即将其升级为完整的 `Input Variables | Run Outputs` 双标签抽屉 `RunSideDrawer.vue`。)*

---

## 3. 保姆级实现细则与防坑约束

1. **`shallowRef` 与零 `O(E^2)` 拷贝的微任务合并日志分桶（核心性能红线！）**：
   - `run` 状态必须使用 **`shallowRef<RunDetailResponse | null>(null)`**，禁止用深层 `ref()` 对整棵节点/制品/步骤大对象递归创建 Vue `Proxy`；
   - **严禁在 `handleWSEvent` 中执行 `[...existing, logEv]` 数组展开拷贝**！改为维护非响应式分桶 `const rawLogsByNode = new Map<string, LogEvent[]>()` + 浅层版本号映射 `liveLogSeqByNode = shallowRef<Record<string, number>>({})`：
     - 每收到一条 `sofa-events` 时，原地 `bucket.push(logEv)`（对**当前未在 `expandedNodeAddrs` 中展开**的后台节点，当 `bucket.length > 2000` 时裁剪保留最新 `2000` 条防长跑内存泄漏；展开时由 `NodeInlinePanel` 与服务端日志自动去重合并）；
     - 通过 **`queueMicrotask`** 合并同一事件循环批次内的多条消息（**注意：使用 `queueMicrotask` 而非 `requestAnimationFrame`，既能合并同一 tick 突发帧并消除 `O(E^2)` 复制，又能保证 Vitest `await flushPromises()` 无需假定时器即可同步断言通过！**），且仅当变更节点处于 `expandedNodeAddrs` 中时才递增其版本号触发对应 `<NodeInlinePanel>` 增量读取！
2. **既有测试零退化要点**：
   - `RunDetailView.vue` 调用 `connectWS(props.runId, handleWSEvent)` 时不传 `topics`，保持请求 URL 精确为 `/api/v1/ws?run_id=<id>`，确保 `run-dag-ws.spec.ts` 原有断言 100% 通过；
   - 点击 `[data-node-addr="worker.plan"]` 卡片触发 `focus-node` 并首次将其加入 `expandedNodeAddrs`，立即展开 `<NodeInlinePanel>`；
   - 保留 `Run Outputs` 区域及 `Reveal Sensitive` / `Mask Sensitive` 按钮，确保 `run-dag-ws.spec.ts` 原有断言 100% 通过。
3. **深链聚焦时机**：
   - 监听 `() => [currentRoute.value.nodeAddr, (run.value?.nodes ?? []).length]`：当 `nodeAddr` 存在且 `run.value?.nodes` 包含该地址时，设 `focusedNodeAddr = nodeAddr`、加入 `expandedNodeAddrs`，在 `await nextTick()` 后调用 `dagCanvasRef.value?.focusNode(nodeAddr, true)`。

---

## 4. 必测 TDD Red → Green 用例清单（`web/src/__tests__/run-dag-ws.spec.ts`）

1. **既有 WebSocket 增量日志、插话与 `Reveal Sensitive` 全绿**：原有用例零报错通过。
2. **多节点同时原地展开并排看流**：
   - 同时点击展开 `worker.a` 与 `worker.b` 两张并行卡片，通过 WebSocket 分别推送两条不同节点的 `sofa-events` 日志帧，断言两张卡片内同时各自显示所属节点的实时日志且互不串台。
3. **初始 `?node=` 深链自动聚焦与活跃信标轮巡**：
   - 先调用 `navigateTo('/runs/run-42?node=merge.main')` 再挂载 `RunDetailView`，断言 `merge.main` 自动处于聚焦与展开态；
   - 点击副栏「轮巡运行中」按钮，断言焦点依次在多个 `RUNNING` 节点间切换且地址栏 `?node=` 实时同步。
4. **顶栏全局 WebSocket `?topics=sofa.run.events` 过滤、防抖重扫、断线重连与手机底部抽屉模式**：
   - 挂载 `App.vue` 断言其 WebSocket URL 携带 `topics=sofa.run.events`，连续推送 10 条 `sofa.run.events` 在 `300ms` 窗口内仅触发 1 次合并后的 `/api/v1/decisions?status=PENDING` 查询；模拟非主动 `onclose` 验证指数退避自动重连；
   - 模拟窄屏 `matchMedia('(max-width: 767px)') === true` 挂载 `RunDetailView` 并点击节点，断言 `<NodeInlinePanel>` 通过底部全宽抽屉挂载至 `document.body`（`data-testid="mobile-node-sheet"`）而非挤压在缩放画布卡片内部。
