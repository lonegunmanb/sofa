# 分片 078b：`RunDetailView.vue` 全屏工作台、`NodeInlinePanel` 接入与活跃信标深链联动

## 1. 目标与边界

1. 升级 `web/src/App.vue`：当 `currentRoute.name === 'run-detail'` 时，为 `<main>` 挂载 `.content-fullbleed`（取消 `max-width: 1280px` 与内边距限制，占满剩余视口高度）。
2. 重构 `web/src/views/RunDetailView.vue` 接入 `DagCanvas.vue`（`077`）与 `NodeInlinePanel.vue`（`078a`）：
   - **方案 A 工作台顶栏**：左侧放 `← All Runs`、`runId`、状态徽标与紧凑运行控制（`Pause (Planned)`、`Pause (Immediate)`、`Resume`、`Delete`）；中部放 `/runs/{run_id}?node=` 深链输入框与「复制深链」；右侧放节点搜索框与「收起卡片」；
   - **副栏活跃信标与图控**：固定展示所有 `RUNNING` / `WAITING_HUMAN` / `FAILED` 活跃节点胶囊（点击即居中聚焦并展开），附「轮巡运行中」、「摊开全部分支」与「因果追光」开关；
   - **多卡片并发原地展开**：用 `expandedNodeAddrs: Set<string>` 驱动 `DagCanvas` 的 `#expanded="{ node }"` 插槽渲染 `<NodeInlinePanel :key="node.canonical_address" ... />`；
   - **URL `?node=` 双向深链聚焦**：监听 `currentRoute.value.nodeAddr` 与节点列表就绪状态，自动调用 `dagCanvasRef.value?.focusNode(nodeAddr, true)`；点击节点 `#URL` 或活跃信标时调用 `replaceRunNodeQuery` 同步地址栏。

**前置依赖**：`077`, `078a`。

---

## 2. 涉及包与文件清单（严格限定 3 个文件）

- `web/src/App.vue`
- `web/src/views/RunDetailView.vue`
- `web/src/__tests__/run-dag-ws.spec.ts`

*(注：本分片在 `RunDetailView.vue` 右侧先保留极简可收起的 `Run Outputs` 侧栏，下一分片 `079` 立即将其升级为完整的 `Input Variables | Run Outputs` 双标签抽屉 `RunSideDrawer.vue`。)*

---

## 3. 保姆级实现细则与防坑约束

1. **WebSocket 增量状态与日志分发**：
   - 保持 `connectWS(props.runId, ...)` 协议与 `sofa.run.events` / `sofa-events` 解析逻辑不变；
   - `liveLogsByNode` 按 `nodeAddr` 累积，分别作为 `:live-logs="liveLogsByNode[node.canonical_address] ?? []"` 精准传入对应已展开的 `<NodeInlinePanel>`。
2. **既有测试零退化要点**：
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
