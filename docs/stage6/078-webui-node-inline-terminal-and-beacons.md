# 分片 078：`NodeInlinePanel.vue` 图内多卡片原地展开三栏终端与全屏运行工作台接入

## 1. 目标与边界

1. 新建 `web/src/components/NodeInlinePanel.vue`：作为挂载在 `DagCanvas.vue` 已展开节点卡片内部的独立三栏终端组件（通过 `:key="node.canonical_address"` 每卡独立实例化，天然消除多节点并发查看时的响应串台）：
   - **Tab 1「实时输出（Live Logs）」**：拉取 `getNodeLogs` 并合并父级传入的该节点 WebSocket `liveLogs`，直接复用分片 `071` 的可拖拽列宽日志表格（保留 `data-testid="node-log-viewer"` 与 `.custom-scroll`），右上角提供「全屏终端」按钮弹出大尺寸模态框；
   - **Tab 2「日记与产物（Diary & Artifacts）」**：展示 Epoch 检查点、结构化工作日记、`work_branch` 受管分支名与一键复制按钮，并完整复用 `ArtifactSandboxPreview.vue`、`ArtifactTextPreview.vue`、`ArtifactLinkActions.vue`；
   - **Tab 3「干预 / 决策（Actions）」**：内嵌 `DecisionCardItem.vue` 审批、`rerunNode` 递增 Epoch 重跑表单与 `form.interject-form` 实时日记插话表单（**注意：使用 `v-show` 切换三个 Tab 内容区，使 DOM 内表单与日志对自动化测试立即可见且切换 Tab 时保留滚动条位置与未发出的插话草稿！**）。
2. 升级 `web/src/App.vue` 与 `web/src/views/RunDetailView.vue`：
   - 在 `App.vue` 中当 `currentRoute.name === 'run-detail'` 时，为 `<main>` 切换 `.content-fullbleed`（无 `max-width: 1280px` 限制、占满剩余视口高度）；
   - 重构 `RunDetailView.vue` 为方案 A 工作台顶栏（左侧 `← All Runs`、`runId`、`Pause (Planned)`、`Pause (Immediate)`、`Resume`、`Delete`；中部 `/runs/{run_id}?node=` 深链输入定位框与「复制深链」；右侧节点搜索框、「收起卡片」）、副栏（活跃信标胶条 +「轮巡运行中」+「摊开全部分支」+「因果追光」开关）与 `DagCanvas` 主画布，并监听 `currentRoute.value.nodeAddr` 实现初始 URL 深链与浏览器前进/后退自动平滑聚焦！

**前置依赖**：`071`, `077`。

---

## 2. 涉及包与文件清单（严格限定 4 个核心文件 + 单测）

- `web/src/components/LogTable.vue`（可选抽取：将 `071` 在 `NodeInspectorDrawer.vue` 中实现的可拖拽列宽 `<table class="log-table">` 提炼为纯展示子组件，供 `NodeInlinePanel.vue` 内嵌框与全屏终端模态框共同复用）
- `web/src/components/NodeInlinePanel.vue`（新增）
- `web/src/App.vue`
- `web/src/views/RunDetailView.vue`
- `web/src/__tests__/run-dag-ws.spec.ts`（补充深链聚焦、多卡片同时展开、活跃信标轮巡用例，并确保原有全部断言 100% 通过）

*(注：本分片在 `RunDetailView.vue` 右侧先保留极简可收起的 `Run Outputs` 侧栏占位，下一分片 `079` 立即将其升级为完整的 `Input Variables | Run Outputs` 双标签抽屉 `RunSideDrawer.vue`。)*

---

## 3. 保姆级实现细则与防坑约束

### 3.1 `NodeInlinePanel.vue` 防串台与零退化清单

1. **Props 与 Emits**：
   ```ts
   const props = defineProps<{
     runId: string
     nodeAddr: string
     liveLogs: LogEvent[]
   }>()

   const emit = defineEmits<{
     (e: 'close'): void
     (e: 'mutated'): void
   }>()
   ```
2. **请求代次围栏（Request Generation Fence）**：
   - 虽然外层绑定了 `:key="nodeAddr"`，当 `props.runId` 变化或点击手动刷新时仍维护递增计数器 `let loadGen = 0`，任何过期的 `getNode` / `getNodeLogs` / `listDecisions` 异步返回若 `gen !== loadGen` 立即丢弃；组件 `onUnmounted` 时执行 `loadGen++` 失效在途请求。
3. **三栏 `v-show` 保活与关键选择器兼容**：
   - 三个 Tab 按钮：`data-testid="inline-tab-logs"`、`data-testid="inline-tab-diary"`、`data-testid="inline-tab-actions"`，默认激活 `'logs'`（若加载完成后发现 `pendingDecisions.length > 0` 即处于 `WAITING_HUMAN`，可高亮提示徽标）；
   - 三个面板容器统一使用 **`v-show`**（而非 `v-if`）：
     - 这样切换 Tab 不会销毁内部日志滚动位置、不会清空正在输入的插话文本，且既有测试 `run-dag-ws.spec.ts` 在点击节点卡片展开后可直接通过 `wrapper.find('form.interject-form')`、`textarea`、`input[type="checkbox"]` 测试发送插话，**无需修改既有测试步骤**！
   - 全屏终端模态框：使用 `<Teleport to="body">` 渲染在画布 `transform: scale(...)` 容器之外（**关键防坑：CSS `transform` 父元素会让内部的 `position: fixed` 降级为相对于卡片定位！全屏模态框与产物预览弹窗必须用 `<Teleport to="body">` 逃出缩放变换层！**），按 `Escape` 键或点遮罩关闭。

### 3.2 `RunDetailView.vue` 深链同步与活跃信标联动

1. **多节点并发原地展开状态**：
   - 使用 `const expandedNodeAddrs = ref<Set<string>>(new Set())`（更新时赋新 `new Set(...)` 触发 Vue 响应式）与 `const focusedNodeAddr = ref('')`；
   - 点击「收起卡片」按钮清空 `expandedNodeAddrs.value = new Set()`。
2. **URL `?node=` 双向同步**：
   - 监听 `() => [currentRoute.value.nodeAddr, (run.value?.nodes ?? []).length]`：当 URL 带有 `nodeAddr` 且 `run.value?.nodes` 已加载包含该节点时，设置 `focusedNodeAddr.value = nodeAddr`，将其加入 `expandedNodeAddrs`，并在 `nextTick` 调用 `dagCanvasRef.value?.focusNode(nodeAddr, true)`；
   - 当用户在顶栏深链输入框提交、点击卡片 `#URL` 按钮或点击活跃信标时，调用 `replaceRunNodeQuery(props.runId, targetAddr)` 同步地址栏并聚焦节点；点击「复制深链」调用 `navigator.clipboard?.writeText(buildRunNodeShareUrl(props.runId, focusedNodeAddr.value))`。
3. **活跃信标与轮巡**：
   - `activeBeaconNodes` 计算属性筛选 `status === 'RUNNING' || status === 'WAITING_HUMAN' || status === 'FAILED'` 的节点；
   - `cycleRunningNode()` 在 `status === 'RUNNING'` 的节点列表中按索引循环取下一个节点，调用 `focusAndExpand(next.canonical_address)`。

---

## 4. 必测 TDD Red → Green 用例清单（`web/src/__tests__/run-dag-ws.spec.ts`）

1. **既有 WebSocket 增量日志、插话与 `Reveal Sensitive` 全绿**：原有用例零报错通过。
2. **多节点同时原地展开并排看流**：
   - 同时点击展开 `worker.a` 与 `worker.b` 两张并行卡片，通过 WebSocket 分别推送两条不同节点的 `sofa-events` 日志帧，断言两张卡片内同时各自显示所属节点的实时日志且互不串台。
3. **初始 `?node=` 深链自动聚焦与活跃信标轮巡**：
   - 先调用 `navigateTo('/runs/run-42?node=merge.main')` 再挂载 `RunDetailView`，断言 `merge.main` 自动处于聚焦与展开态；
   - 点击副栏「轮巡运行中」按钮，断言焦点依次在多个 `RUNNING` 节点间切换且地址栏 `?node=` 实时同步。
