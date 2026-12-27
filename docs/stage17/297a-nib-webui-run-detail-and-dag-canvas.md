# 分片 297a：`nib` WebUI `RunDetailView` 通用混合 DAG 画布与 `?task=` 深度链接

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§5.1–§5.3、§7）与前置分片 [294a-task-run-ref-and-run-store.md](./294a-task-run-ref-and-run-store.md)、[294b-runs-api-hybrid-topology-and-client.md](./294b-runs-api-hybrid-topology-and-client.md)、[295a-schema-dtos-and-schema-store.md](./295a-schema-dtos-and-schema-store.md)、[295b-schema-catalog-rest-client-and-cli.md](./295b-schema-catalog-rest-client-and-cli.md)、[295c-task-stage-read-aggregator.md](./295c-task-stage-read-aggregator.md)、[296a-nib-webui-embed-mount-and-spa-scaffold.md](./296a-nib-webui-embed-mount-and-spa-scaffold.md)、[296b-nib-webui-runs-catalog-and-workers-views.md](./296b-nib-webui-runs-catalog-and-workers-views.md)。
> **所属阶段**：Stage 17 Track D（统一 `nib` WebUI 第 3 片：确定性防环混合 DAG 布局算法、通用 Schema/Stage 解析助手、无限平移/缩放 `RunDagCanvas` 画布与 `RunDetailView` 页面及 `?task=` 双向深度链接）
> **前置依赖**：`294a`、`294b`、`295a`、`295b`、`295c`、`296a`、`296b`。
> **工作量预算**：`C=3 (确定性防环 dagLayout 布局与 schemaLookup 助手 / RunDagCanvas 无限平移缩放混合边与 Schema 驱动节点卡片 / RunDetailView 拓扑拉取、?task= 双向路由同步、双主题 WS 实时刷新与 App.vue 接线), B=1 (纯前端 nib/web/src 消费 296a 冻结 REST/WS SDK，零 Go 变动), L=0 (仅修改 296a/296b 的 App.vue 与 App.spec.ts < 500 LOC), S=3 (严格 (from,to) 边去重与破环分层/拱形回边几何、nib/* 内置 Schema 回退与多轮阶段去重、双主题 WS 精准过滤与 401/403/404 清空及 0x0 视口防 NaN), G=0 => SWU=7`（上限 `<=12`；单文件行子能力 `<=2`；禁止通配符）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **实现纯 TypeScript 确定性防环混合 DAG 布局引擎与 Schema/Stage 解析助手（新建 `nib/web/src/lib/dagLayout.ts`、`dagLayout.spec.ts`、`schemaLookup.ts`、`schemaLookup.spec.ts`）**：
     - **`dagLayout.ts` 冻结输入输出契约**：
       - 输入：`nodes: readonly TopologyNode[]`、`edges: readonly TopologyEdge[]` 与可选尺寸选项 `{ nodeWidth?: number; nodeHeight?: number; colGap?: number; rowGap?: number; padding?: number }`（默认 `240x112`、`84`、`28`、`40`）；
       - 冻结输出类型：
         ```ts
         export interface PositionedNode {
           node: TopologyNode
           x: number
           y: number
           width: number
           height: number
           layer: number
           row: number
         }

         export interface PositionedEdge {
           id: string
           from: string
           to: string
           edgeKind: 'scheduling' | 'logical'
           condition?: string
           path: string
           labelX: number
           labelY: number
           isBackEdge: boolean
         }

         export interface DagLayoutResult {
           nodes: PositionedNode[]
           edges: PositionedEdge[]
           width: number
           height: number
           hasCycle: boolean
         }
         ```
       - 空图确定性返回 `{ nodes: [], edges: [], width: 0, height: 0, hasCycle: false }`；
     - **严格 `(from, to)` 边去重、精确防环分层与拱形回边几何**：
       - 过滤指向不存在节点的悬空边与自环边（`from === to`）；**严格以 2 元组 `(from, to)` 为键去重（绝非 3 元组）**，`edge_kind === 'scheduling'` 严格覆写 `edge_kind === 'logical'`（并保留该 `scheduling` 边的 `condition`）；
       - **防环分层与多项式时间必然终止**：
         - 先用 Kahn 算法按 `task_id` 字典序确定性出队；正常节点分层满足 `layer[v] = max(layer[v], layer[u] + 1)`；
         - 若存在由异常/手动 `logical` 边导致的环路（仍有未放置节点），置 `hasCycle = true`：循环选取当前剩余入度最小（同分按 `task_id` 字典序最小）的未放置节点 `u`，按其**所有已放置前驱**赋予 `layer[u] = max(0, max_{p placed, p -> u}(layer[p] + 1))`（绝不硬赋 `0` 破坏正常前置入口边 `X -> u`）；弛豫出边 `u -> v` 时**严格跳过已放置节点 `v`**，防止破环节点被重复入队；全部节点放置完毕后统一按 `isBackEdge = layer[from] >= layer[to]` 确定性标记回边；
         - 层内按前驱平均行号做重心排序（barycenter ordering，同分按 `task_id` 字典序稳定破平）；最终节点按 `(layer, row, task_id)` 排序，边按 `(from, to)` 排序；
       - **前向边与回边路径及非负包围盒**：
         - 前向边（`!isBackEdge`）：使用水平平滑三次贝塞尔曲线连接 `from` 右中点与 `to` 左中点；
         - 回边（`isBackEdge`）：使用绕行节点组上方/下方的**拱形三次贝塞尔曲线**（避免直线倒穿中间节点与遮挡标签），并在计算整体画布坐标时将顶部弧高纳入偏移，确保所有节点、回边控制点与 `(labelX, labelY)` 坐标严格非负并完整落入 `(width, height)` 包围盒内；
     - **`schemaLookup.ts`（供 `RunDagCanvas` 与紧邻分片 `297b` `TaskInspectorDrawer` 复用）**：
       - `indexCatalog(schemas: readonly ExecutorSchema[]): Map<string, ExecutorSchema>`（以 `${service.trim()}/${executor.trim()}` 为键）；
       - **`resolveNodeSchema(node: TopologyNode, catalogIndex: ReadonlyMap<string, ExecutorSchema>, fallbackService?: string): { schema?: ExecutorSchema; taskKind?: TaskKindSchema }`** 采用确定性三级回退：
         1. 非空 `node.schema_ref` 查 `catalogIndex`；
         2. 若未命中且 `fallbackService` 与 `node.executor` 均非空，查 `${fallbackService.trim()}/${node.executor.trim()}`；
         3. 若仍未命中且 `node.executor` 非空，回退查内置服务 **`nib/${node.executor.trim()}`**（确保非 `nib` 服务如 `nerv`/`batch` 运行官方内置 `sandbox.container` 时仍能命中 `nib/sandbox.container` Schema 获得阶段标签、配色与能力声明）；
         - 命中 `schema` 后，在 `Array.isArray(schema.task_kinds)` 上优先精确匹配 `k.kind === node.task_kind`，当 `!node.task_kind && schema.task_kinds.length === 1` 时回退 `schema.task_kinds[0]`；
       - `safeHexColor(raw?: string): string | undefined`：先 `trim()` 再经 `/^#([0-9a-fA-F]{3}|[0-9a-fA-F]{6})$/` 校验；
       - `parseStageSnapshot(raw: unknown): TaskStageSnapshot | null`：兼容已解析对象或 JSON 字符串；严格校验非空纯对象、`Array.isArray(obj.stages)` 且过滤/保留含合法字符串 `stage_id` 与 `status` 的条目；若 `stages.length === 0 && !current_stage` 返回 `null`；
       - `collapseLatestStages(snapshot: TaskStageSnapshot): TaskStageEntry[]`：按 `stage_id` 聚合多轮 `iteration`（`295c` 同 `stage_id` 不同 `iteration` 各自成条），保留每个 `stage_id` 在 `snapshot.stages` 中最后出现的最新条目，避免节点进度条出现重复阶段圆点。
  2. **实现无限平移/缩放通用混合 DAG 画布 `RunDagCanvas`（新建 `nib/web/src/components/RunDagCanvas.vue` + `RunDagCanvas.spec.ts`）**：
     - **冻结组件接口**：
       - Props：`{ runId: string; nodes: readonly TopologyNode[]; edges: readonly TopologyEdge[]; runService?: string; catalogIndex?: ReadonlyMap<string, ExecutorSchema>; selectedTaskId?: string }`；
       - Emits：`{ 'select-task': [taskId: string] }`；
     - **画布交互、视口安全与 `runId` 切换重置**：
       - 空白画布区支持指针拖拽平移（**若 `pointerdown` 命中 `[data-node-card]` 节点卡片或其内部交互元素则忽略拖拽平移**，防止点击选中节点时误拖动画布；窗口 `pointermove`/`pointerup`/`pointercancel` 监听器在 `onUnmounted` 清理）；滚轮缩放调用 `event.preventDefault()` 并以光标为锚点将 `scale` 夹紧于 `[0.25, 2.5]`；工具栏提供 `Zoom In (+)`、`Zoom Out (-)`、`Fit to View`、`Reset (100%)` 与缩放百分比；
       - **`fitToView()` 零尺寸防御与单次自动适配**：当容器 `clientWidth <= 0 || clientHeight <= 0`（如 `jsdom` 或隐藏态）或图为空时，安全回落 `{ scale: 1, panX: 0, panY: 0 }`（绝不产生 `0`/`NaN`/`Infinity`）；维护 `hasAutoFitted` 标记，仅在当前 `runId` 首次拿到非空图时自动调用一次 `fitToView()`（同一 `runId` 的 WS 刷新保留用户视口位置；**当 `props.runId` 变化时重置 `hasAutoFitted = false`**）；
     - **混合边与混合节点视觉编码（纯领域无关、零 `v-html`）**：
       - 底层 SVG 渲染 `PositionedEdge`：**`scheduling` 边为实线**（实心箭头 + 可选条件标签 `on_ready`/`on_succeeded`/`on_completed`），**`logical` 边为虚线**（`stroke-dasharray="6 4"`），`isBackEdge` 以区分色/样式绘制；选中某节点时高亮其直接上游与下游边；
       - 节点卡片（标 `data-node-card`，支持点击与键盘 `Enter`/`Space` 触发 `select-task`）：
         - `node.planned === true`：虚线边框 + `PLANNED` 标识；`node.planned === false`：实线边框；`status === 'WAITING_HUMAN'` 启用高对比度 100% 亮度警示高亮环；
         - 展示服务徽章（取自 `props.runService` 或 `schema_ref` 前缀）、`TaskKind` 展示名（`taskKind?.display_name || node.task_kind || node.executor`）、标题（`node.display_name || node.task_id`）、状态徽章与 `Ready` 状态灯（`node.ready === true` 显 `Ready`；`taskKind?.capabilities?.readiness === true && !node.ready && !node.planned` 显 `Not Ready`）；
         - **动态阶段进度条**：调用 `parseStageSnapshot` + `collapseLatestStages`，按 `taskKind.stages` 顺序渲染阶段点（未开始阶段呈 pending 态，已到达阶段套用经 `safeHexColor` 校验的颜色与状态样式），Schema 未声明的动态阶段按出现顺序追加末尾。
  3. **实现 `RunDetailView` 页面并接入 `App.vue`（新建 `nib/web/src/views/RunDetailView.vue` + `RunDetailView.spec.ts` + 修改 `nib/web/src/App.vue`、`App.spec.ts`）**：
     - **`RunDetailView.vue`**：
       - Props：`{ runId: string; selectedTaskId?: string; authVersion: number }`；
       - 并发加载 `getRunTopology(runId)`（权威数据，防御性规范化 `Array.isArray(resp.nodes)`、`Array.isArray(resp.edges)` 与 `resp.run.task_counts ?? {}`）与 `getCatalog()`（非致命，失败时降级保留拓扑渲染），受 `fetchSeq` + `disposed` 双重守卫；
       - 顶部摘要栏：使用 SPA **`navigate({ name: 'runs' })`** 的 `Back to Runs` 按钮（绝不整页重载）、`run.display_name || run.run_id`、`run.service`、`run.run_kind`、`run.namespace`、派生聚合状态徽章、`task_counts` 汇总、混合边图例与手动刷新按钮；
       - **双向响应式 `?task=<task_id>` 深度链接与未知任务兜底**：
         - 响应 `props.selectedTaskId` 的全部后续变化（支持浏览器 Back/Forward 在 `/runs/r1?task=t1`、`/runs/r1?task=t2` 与 `/runs/r1` 之间切换，**且绝不反向重复调用 `replaceQuery`**）；
         - 点击画布节点或关闭抽屉时仅在目标 `taskId !== props.selectedTaskId` 时调用 `replaceQuery({ task: nextTaskId || undefined })`；
         - 抽屉占位槽 `data-testid="task-inspector-placeholder"`：当 `selectedTaskId` 命中拓扑节点时展示 `task_id`/`status`/`planned` 与关闭按钮；当 `?task=<unknown>` 不在 `topology.nodes` 中时安全兜底展示 `task_id`、`status: 'UNKNOWN'` 与可用的关闭按钮（绝不空指针崩溃），供紧邻分片 `297b` 无缝替换为 `<TaskInspectorDrawer>`；
       - **双主题 WS 实时增量刷新与分错误级别处理**：
         - 订阅 **`connectEventStream({ topics: ['nib.task.events', 'nib.task.logs'] })`**（因 `nib.task.stage` 与 `task_started` 经 `nib/server/task_events.go` 发布在 `nib.task.logs` 而非 `nib.task.events`）：
           - 对 `ev.topic === 'nib.task.logs'`：**仅当 `(ev.type === 'nib.task.stage' || ev.type === 'task_started')` 且 `(ev.run_id === props.runId || (payloadTaskId && currentTaskIds.has(payloadTaskId)))`** 时触发 `300ms` 防抖静默刷新（过滤高频日志行与外部 Run 阶段事件）；
           - 对 `ev.topic === 'nib.task.events'`：安全取 `const runNs = topology.value?.run.namespace` 与 `payloadTaskId`（绝不对空 `topology` 解引用），仅当 `ev.run_id === props.runId`、或 `(payloadTaskId && currentTaskIds.has(payloadTaskId))`、或 `(!ev.run_id && !!runNs && ev.namespace === runNs && (!payloadTaskId || ev.type === 'task_submitted'))` 时触发 `300ms` 防抖静默刷新；
         - **分错误级别处理**：首次加载出错或**后台静默刷新收到 `401`/`403`/`404`** 时，立即清空 `topology = null` 并展示带 `Back to Runs` 与 `Retry` 的错误面板（杜绝跨租户/已删除数据滞留）；后台静默刷新遇到瞬时 `5xx`/网络抖动时展示非破坏性刷新警告条并保留当前画布；
         - 监听 `props.runId` 与 `props.authVersion` 变更：递增 `fetchSeq`、清空旧拓扑、清防抖定时器、重建 WS 并重新拉取；`onUnmounted` 置 `disposed = true` 并释放定时器与 WS；
     - **`App.vue` 与 `App.spec.ts`**：将 `run-detail` 占位替换为 `<RunDetailView :run-id="currentRoute.runId!" :selected-task-id="currentRoute.taskId" :auth-version="authVersion" />`，并在 `App.spec.ts` 覆盖 `/runs/r1?task=t2` 参数传递与 `authVersion` 传播。
- **严禁触碰的禁区**：
  - 严禁修改任何 Go 源码或后端 REST/WS 协议；
  - 严禁在 `dagLayout.ts`、`schemaLookup.ts`、`RunDagCanvas.vue` 或 `RunDetailView.vue` 中硬编码 `sofa`/`r42`/`nerv` 领域类型或引入第三方重型图库（如 D3/Cytoscape/DagRe）；
  - 严禁使用 `v-html` 或未白名单校验的内联颜色样式；
  - 严禁在本片实现 `TaskInspectorDrawer` 的 5 个详情/交互页签（由紧邻分片 `297b` 独立完成）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/web/src/lib/dagLayout.ts` | 纯 TypeScript 确定性防环混合 DAG 分层布局引擎（严格 `(from,to)` 去重、前驱最大层破环、重心排序、拱形回边与非负包围盒） |
| Create | `nib/web/src/lib/dagLayout.spec.ts` | 覆盖空图、悬空/自环过滤、`(from,to)` `scheduling` 覆写 `logical`、含入口边环路破环（`hasCycle`/`isBackEdge`/非负坐标）与确定性输出 |
| Create | `nib/web/src/lib/schemaLookup.ts` | 可复用 `indexCatalog`、`resolveNodeSchema`（含 `nib/*` 内置回退）、`safeHexColor`、`parseStageSnapshot` 与 `collapseLatestStages` |
| Create | `nib/web/src/lib/schemaLookup.spec.ts` | 覆盖三级 Schema 查找（含跨服务 `nib/sandbox.container` 回退）、单 `task_kind` 回退、颜色白名单、快照校验与多轮 `iteration` 去重 |
| Create | `nib/web/src/components/RunDagCanvas.vue` | 无限平移/缩放通用 DAG 画布（冻结 Props/Emits、0x0 防 `NaN`、卡片免误拖、`runId` 重置适配、混合边与阶段进度条） |
| Create | `nib/web/src/components/RunDagCanvas.spec.ts` | 覆盖平移/缩放夹紧/Fit/Reset、0x0 容器安全、`runId` 切换重置、混合边、规划/实态卡片、`WAITING_HUMAN` 高亮与键盘/点击选中 |
| Create | `nib/web/src/views/RunDetailView.vue` | Run 详情页（拓扑+Catalog 拉取、响应式 `?task=` 双向同步与未知任务兜底、双主题 WS 过滤防抖、`401`/`403`/`404` 清空与抽屉占位槽） |
| Create | `nib/web/src/views/RunDetailView.spec.ts` | 覆盖拓扑渲染、Catalog 降级、`?task=` Back/Forward 同步与未知任务、`nib.task.logs` 阶段事件与 `nib.task.events` 精准过滤、`403`/`404` 清空与卸载清理 |
| Modify | `nib/web/src/App.vue` | 将 `run-detail` 占位替换为 `<RunDetailView>` 并透传 `runId`/`selectedTaskId`/`authVersion` |
| Modify | `nib/web/src/App.spec.ts` | 补充 `/runs/:runId?task=` 路由挂载与 `authVersion` 传播集成测试 |

---

## 3. 实施要点与验收门禁

1. **零死循环、领域纯净与视口/并发安全铁律**：`dagLayout.ts` 必须严格以 `(from, to)` 去重并保证任意环图多项式时间终止且所有节点/回边坐标非负；`RunDagCanvas` 仅在每个 `runId` 首次拿到非空图时执行 `fitToView()`（且对 `0x0` 视口防 `NaN`），同 `runId` 刷新绝不重置用户视口；`RunDetailView` 必须同时订阅 `nib.task.events` 与 `nib.task.logs`（严格过滤 `nib.task.stage`/`task_started`），且在 `401`/`403`/`404`（含静默刷新）时立即清空旧拓扑；全组件零 `v-html`、零 `sofa` 字面量、全部监听/定时器/WS 在 `onUnmounted` 彻底释放。
2. **验收命令**：
   - `npm --prefix nib/web run typecheck`
   - `npm --prefix nib/web test`
   - `npm --prefix nib/web run build`
