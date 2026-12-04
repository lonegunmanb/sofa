# 分片 076：前端 URL `?node=` 深链路由升级与 `dagLayout.ts` 防重叠分层布局引擎

## 1. 目标与边界

1. **升级 `web/src/router.ts` 支持 `?node=` 查询参数深链**：
   - `ParsedRoute` 新增可选字段 `nodeAddr?: string`（仅在 `name === 'run-detail'` 且 URL 带有非空 `?node=...` 时填充解码后的节点地址）；
   - 同时监听 `window.location.pathname` 与 `window.location.search`（含初始加载与 `popstate` 事件）；
   - 新增辅助函数 `replaceRunNodeQuery(runId: string, nodeAddr?: string): void`，通过 `window.history.replaceState` 无栈同步地址栏 `/runs/{run_id}?node={encodeURIComponent(nodeAddr)}`（当 `nodeAddr` 为空时清除 `?node=`），以及 `buildRunNodeShareUrl(runId: string, nodeAddr?: string): string` 生成完整可复制 URL。
2. **新建零 DOM 依赖的纯计算模块 `web/src/lib/dagLayout.ts`**：
   - 输入 `NodeRunSummary[]`、已展开卡片集合 `expandedAddrs: ReadonlySet<string>` 与布尔开关 `unfoldSucceededGroups: boolean`；
   - 输出确定性的节点坐标盒 `boxes`、三次贝塞尔有向边列表 `edges`、分层列参考框 `rankGuides`、画布世界宽高 `{ worldWidth, worldHeight }`、拓扑结构签名辅助函数 `buildDagGeometryKey`（供画布在纯状态/轮次刷新时复用几何坐标免重排）以及因果追光连通集合计算器 `computeCausalSubgraph`。

**前置依赖**：`076a`（由 `076a` 保证后端 `GET /api/v1/runs/{run_id}` 在 `NodeRunSummary` 中真实返回 `depends_on` 与 `parent_dynamic_addr`；若 `067` 已在 `router.ts` 新增 `'workers'` 路由，必须在 `RouteName` 与 `parsePath` 中原样保留 `'workers'` 分支，严禁误删！）。

---

## 2. 涉及包与文件清单（严格限定 4 个纯 TypeScript 文件）

- `web/src/router.ts`
- `web/src/router.spec.ts`（新增或扩展）
- `web/src/lib/dagLayout.ts`（新增）
- `web/src/lib/dagLayout.spec.ts`（新增）

> **严禁越界修改**：本分片 100% 为纯 TypeScript 逻辑与单测，不修改任何 `.vue` 组件文件。

---

## 3. 保姆级实现细则与防坑约束

### 3.1 `web/src/router.ts` 精确签名与实现约束

```ts
export interface ParsedRoute {
  name: RouteName
  runId?: string
  nodeAddr?: string
}

export function parsePath(pathname: string, search = ''): ParsedRoute
export function navigateTo(pathWithOptionalQuery: string): void
export function replaceRunNodeQuery(runId: string, nodeAddr?: string): void
export function buildRunNodeShareUrl(runId: string, nodeAddr?: string): string
```

- **向后兼容铁律**：`parsePath('/runs/run-1')` 第二个参数 `search` 默认值为 `''`，确保所有只传 1 个参数的旧调用方 100% 编译通过且行为不变！
- 当 `clean.startsWith('/runs/')` 解析出 `runId` 后，用 `new URLSearchParams(search)` 读取 `params.get('node')?.trim()`；非空时设置 `nodeAddr`（`URLSearchParams.get` 已自动完成百分号解码，**切勿二次调用 `decodeURIComponent` 导致含 `%` 字符抛异常！**）。
- 内部响应式状态改为存储完整相对地址 `currentHref = ref(window.location.pathname + window.location.search)`：
  - `navigateTo('/runs/run-1?node=worker.a')`：拆分 `pathname` 与 `search`，若与当前 `window.location.pathname + window.location.search` 不同则 `window.history.pushState({}, '', target)` 并更新 `currentHref.value`；
  - `replaceRunNodeQuery(runId, nodeAddr)`：构造目标 `/runs/${encodeURIComponent(runId)}`（若 `nodeAddr?.trim()` 非空则追加 `?node=${encodeURIComponent(nodeAddr.trim())}`），调用 `window.history.replaceState({}, '', target)` 并同步更新 `currentHref.value`；
  - `popstate` 监听器更新 `currentHref.value = window.location.pathname + window.location.search`。

### 3.2 `web/src/lib/dagLayout.ts` 常量、类型与确定性算法

1. **固定几何常量（导出以便单测断言）**：
   ```ts
   export const CARD_COLLAPSED_W = 258
   export const CARD_COLLAPSED_H = 88
   export const CARD_EXPANDED_W = 456
   export const CARD_EXPANDED_H = 336
   export const PORT_OFFSET_Y = 44 // 固定在顶部标题带中心，展开卡片时上方连线绝不甩动
   export const RANK_GAP_X = 96
   export const NODE_GAP_Y = 22
   export const PADDING_LEFT = 80
   export const PADDING_TOP = 76
   export const COMPOUND_THRESHOLD = 6 // 同父 dynamic_worker 下已完成无异常切片 > 6 时默认收拢
   ```
2. **输出类型定义**：
   ```ts
   export interface DagLayoutNode {
     id: string                 // canonical_address（复合节点为 `${parentAddr}["+succeeded_group"]`）
     node?: NodeRunSummary      // 真实节点引用；复合节点时为 undefined
     label: string              // 去除冗余前缀后的短标题或 `+ N 个已完成并行切片`
     modulePrefix: string
     kind: string
     status: NodeStatus
     epoch: number
     deps: string[]             // 图内实际生效的上游节点 id 列表
     isCompoundGroup: boolean
     groupedNodes?: NodeRunSummary[]
     x: number
     y: number
     w: number
     h: number
     rank: number
   }

   export interface DagLayoutEdge {
     key: string                // `${sourceId}->${targetId}`
     sourceId: string
     targetId: string
     sourceStatus: NodeStatus
     targetStatus: NodeStatus
     path: string               // SVG cubic bezier `M sx sy C c1x sy, c2x ty, tx ty`
     sx: number
     sy: number
     tx: number
     ty: number
   }

   export interface DagRankGuide {
     rank: number
     x: number
     w: number
   }

   export interface DagLayoutResult {
     nodes: DagLayoutNode[]
     boxes: Map<string, DagLayoutNode>
     edges: DagLayoutEdge[]
     rankGuides: DagRankGuide[]
     worldWidth: number
     worldHeight: number
     collapsedGroupCount: number // 被收拢进复合节点的已完成子实例总数
   }
   ```
3. **`dynamic_worker` 有向边重写与复合收拢步骤**：
   - 识别动态子实例：`Boolean(n.parent_dynamic_addr)` 或（`addr.includes('[') && addr.endsWith(']') && byAddr.has(addr.slice(0, addr.indexOf('[')))`）；
   - 对每个父 `dynamic_worker` `P` 下的子实例列表 `children`：
     - 每个子实例 `C` 的有效上游依赖若未显式含 `P`，自动补入 `P`；
     - 若 `!unfoldSucceededGroups`，筛选出满足 `c.status === 'SUCCEEDED' && !expandedAddrs.has(cAddr)` 的无异常子实例列表 `foldable`：
       - 若 `foldable.length > COMPOUND_THRESHOLD`（即 `>= 7` 个）：将这批子实例替换为 1 个复合节点 `G`（`id = `${P}["+succeeded_group"]``, `kind = 'compound_group'`, `status = 'SUCCEEDED'`, `isCompoundGroup = true`, `label = `+ ${foldable.length} 个已完成并行切片``, `deps = [P]`），其余活跃/异常/已展开子实例原样保留；
       - 否则全部子实例独立保留；
     - **下游汇聚重写**：遍历其他非 `P` 子实例的节点 `M`（如 `merge`），若 `M.depends_on` 包含父节点 `P` 且 `P` 当前已有至少 1 个可见子实例（含复合节点 `G`），将 `M` 对 `P` 的边替换为对 `P` 所有当前可见子实例（含 `G`）的边，使并行扇出—汇聚沙漏拓扑完整闭合！
4. **分层 `rank`、重心 `track` 与无重叠坐标计算**：
   - **拓扑 `rank`（带环保护）**：用 `visiting` 集合防异常环；无依赖节点 `rank = 0`，否则 `rank = max(dep.rank + 1)`；
   - **同列纵向排序**：`Rank 0` 按 `id` 字典序排列；从 `Rank 1` 到 `maxRank`，每个节点的重心值取其所有上游父节点在上一列中的归一化序号均值（无上游则取 `Infinity`），按 `(barycenter ASC, id ASC)` 稳定排序；
   - **列宽与横坐标**：对每列 `r`，若列内任意节点在 `expandedAddrs` 中且 `!isCompoundGroup`，该列宽 `rankW = CARD_EXPANDED_W (456)`，否则 `CARD_COLLAPSED_W (258)`；`rankX[0] = PADDING_LEFT`，`rankX[r] = rankX[r-1] + rankW[r-1] + RANK_GAP_X`；
   - **纵坐标居中与下推**：计算每列总高度 `colH = sum(cardH) + max(0, len - 1) * NODE_GAP_Y`，取 `maxColH = max(600, ...colHeights)`，`spineY = PADDING_TOP + maxColH / 2`，每列从 `y = spineY - colH / 2` 向下累加 `h + NODE_GAP_Y`，**保证同列与跨列任意两张卡片矩形框绝对零重叠**；
   - **三次贝塞尔边路径**：`sx = src.x + src.w`, `sy = src.y + PORT_OFFSET_Y`, `tx = dst.x`, `ty = dst.y + PORT_OFFSET_Y`, `dx = Math.max(48, (tx - sx) * 0.5)`，`path = \`M ${sx} ${sy} C ${sx + dx} ${sy}, ${tx - dx} ${ty}, ${tx} ${ty}\``。
5. **几何结构签名与因果追光连通子图纯函数**：
   ```ts
   export function buildDagGeometryKey(
     nodes: NodeRunSummary[],
     expandedAddrs: ReadonlySet<string>,
     unfoldSucceededGroups: boolean
   ): string

   export function computeCausalSubgraph(
     nodes: DagLayoutNode[],
     focusId?: string
   ): { connectedNodeIds: Set<string>; connectedEdgeKeys: Set<string> }
   ```
   - `buildDagGeometryKey` 仅提取决定节点几何坐标与复合折叠分组的结构特征（各节点的 `canonical_address`、`kind`、`parent_dynamic_addr`、排序后的 `depends_on`、是否在 `expandedAddrs` 中、以及动态子切片是否满足 `status === 'SUCCEEDED'` 折叠条件，外加 `unfoldSucceededGroups`），**忽略纯视觉字段（如 `current_epoch`、`work_branch`、`commit_sha`、`error_message` 或非折叠子切片在 `QUEUED_SLOT -> RUNNING -> WAITING_HUMAN -> FAILED` 间的状态切换）**，供 `077` `DagCanvas.vue` 在高频状态流中跳过 `O(V + E)` 坐标重排；
   - `computeCausalSubgraph`：若 `!focusId` 或未命中节点，返回两个空 `Set`；**必须先用单趟遍历构建正向与反向邻接表 `dependentsById: Map<string, string[]>`**，再向上递归全部祖先、向下递归全部后代，保证时间复杂度严格为线性 **`O(V + E)`**（严禁在 `walkDown` 每步递归中全表扫描 `nodes` 调 `deps.includes` 退化为 `O(V × E)`）。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`web/src/router.spec.ts`**：
   - 验证 `/runs/run-99?node=module.webui.worker.dag_canvas_view` 与含引号编码 `/runs/run-99?node=dynamic_worker.s%5B%2201%22%5D` 精确解析出 `runId` 与 `nodeAddr`；
   - 验证 `replaceRunNodeQuery` 更新 `window.location.search` 与 `currentRoute.value.nodeAddr` 且不增加 `history.length`；触发 `popstate` 时响应式路由同步更新。
2. **`web/src/lib/dagLayout.spec.ts`**：
   - **并发扇出折叠与展开**：构造 1 个 `dynamic_worker` + 11 个 `SUCCEEDED` 子切片 + 1 个 `RUNNING` + 1 个 `FAILED` + 下游 `merge`；默认生成 1 个 `+ 11 个已完成并行切片` 复合节点 + 2 个独立异常/活跃节点，且三者均有边连向 `merge`；当 `unfoldSucceededGroups = true` 时全部 13 个子切片独立展示；
   - **多卡片同时展开零重叠**：同时将同列 2 个节点与左侧列 1 个节点加入 `expandedAddrs`，遍历所有输出 `boxes` 两两断言矩形不相交，右侧列 `x` 自动右移 `198px`（`456 - 258`），且展开前后已连接边的起点/终点纵坐标相对于卡片顶部的偏移恒为 `44px`；
   - **因果追光连通集**：断言选中中间节点时准确包含所有传递上游与传递下游，不包含旁路并行兄弟分支。
