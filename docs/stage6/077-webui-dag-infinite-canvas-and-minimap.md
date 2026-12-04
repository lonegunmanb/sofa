# 分片 077：`DagCanvas.vue` 无极缩放平移画布、SVG 贝塞尔有向边、LOD 与鹰眼小地图

## 1. 目标与边界

1. 新建 `web/src/components/DagCanvas.vue`，基于分片 `076` 的 `computeDagLayout` 与 `computeCausalSubgraph` 实现高性能**混合变换层（SVG 三次贝塞尔有向边 + HTML 节点卡片）无极缩放平移画布**。
2. 完整实现画布级视觉与交互规则：
   - 光标中心滚轮无极缩放（`18%`–`185%`；在 `.custom-scroll` 内部容器滚动时不抢滚轮，按住 `Ctrl`/`Meta` 强制缩放画布）与左键拖拽平移；
   - `zoom < 0.46` 时自动挂载 `.lod-far` 语义裁剪类；
   - `RUNNING` 节点青色呼吸光环 + 流入有向边动态虚线流动；
   - 因果追光高亮上下游金色路径，同时**强制所有 `RUNNING`、`WAITING_HUMAN`、`FAILED` 节点保持 `100%` 不透明度永不暗淡**；
   - 左下角缩放控制条（`-`、百分比、`+`、`全图鸟瞰`、`1:1`）与右下角 `228 × 116 px` 可点击/拖拽瞬移鹰眼小地图；
   - 暴露 `focusNode(nodeAddr: string, animate?: boolean)` 与 `fitGraph(animate?: boolean)` 方法供父视图在 URL 深链定位与「轮巡运行中」时调用。
3. **单组件职责隔离**：`DagCanvas.vue` 通过具名作用域插槽 `<slot name="expanded" :node="item.node" />` 承载卡片展开后的内部终端面板（具体三栏终端组件在下一分片 `078` 独立实现，保持本分片纯粹聚焦画布渲染与几何交互）。

**前置依赖**：`076`。

---

## 2. 涉及包与文件清单（严格限定 2 个新文件）

- `web/src/components/DagCanvas.vue`（新增，使用纯 Vue 3 `<script setup lang="ts">` + Scoped CSS，不引入外部 UI 库）
- `web/src/components/DagCanvas.spec.ts`（新增）

> **严禁越界修改**：本分片暂不删除 `DagGraph.vue`、暂不改动 `RunDetailView.vue`（统一在 `078` 切换接入，确保本分片提交时全仓编译与单测独立全绿）。

---

## 3. 保姆级实现细则与防坑约束

### 3.1 Props、Emits 与 Expose 精确契约

```ts
const props = withDefaults(defineProps<{
  nodes: NodeRunSummary[]
  focusedNodeAddr?: string
  expandedNodeAddrs?: ReadonlySet<string>
  unfoldSucceededGroups?: boolean
  pathSpotlight?: boolean
  searchQuery?: string
}>(), {
  focusedNodeAddr: '',
  unfoldSucceededGroups: false,
  pathSpotlight: true,
  searchQuery: ''
})

const emit = defineEmits<{
  (e: 'focus-node', nodeAddr: string): void
  (e: 'toggle-expand', nodeAddr: string): void
  (e: 'share-node-url', nodeAddr: string): void
  (e: 'toggle-unfold-groups'): void
}>()

defineExpose({
  focusNode,
  fitGraph
})
```

### 3.2 必须遵守的 DOM 属性与防回归细节

1. **兼容既有集成单测的选择器与文案**：
   - 每张真实节点卡片根元素**必须**绑定 `:data-node-addr="item.id"` 与 `data-testid="dag-node-card"`；
   - 卡片折叠态头部与副标题必须包含 `item.kind`、`item.status`（如 `RUNNING` / `SUCCEEDED`）以及 `e{{ item.epoch }}`（即使 `epoch === 0` 也渲染 `e0` 或与原卡片一致渲染 `e{{ item.epoch }}`，确保 `run-dag-ws.spec.ts` 断言 `nodeCard.text()` 包含 `SUCCEEDED` 和 `e2` 100% 通过！）；
   - **单击卡片行为**：当用户未发生拖拽平移（指针位移 `< 4px`）单击某张真实节点卡片主体时，触发 `emit('focus-node', item.id)`；若该卡片当前尚未在 `expandedNodeAddrs` 中，**首次单击同时触发 `emit('toggle-expand', item.id)`**（点击右上角「收起 ▲ / 展开输出 ▼」按钮则显式切换展开/收起；点击复合节点的「展开 N 节点」按钮触发 `emit('toggle-unfold-groups')`）。
2. **展开插槽与防拖拽误触**：
   - 当 `!item.isCompoundGroup && item.node && props.expandedNodeAddrs?.has(item.id)` 为真时，在卡片下半部渲染 `<div class="dag-card-expanded-body" data-stop-pan="1" @click.stop><slot name="expanded" :node="item.node" /></div>`；
   - 画布 `pointerdown` / `mousedown` 启动平移时，若 `event.target` 命中 `[data-stop-pan]`、`button`、`input`、`textarea`、`select`、`a` 或 `#minimapSvg`（`data-testid="dag-minimap"`），立即 `return` 不启动画布拖拽。
3. **JSDOM 单元测试视口兜底（极重要防坑！）**：
   - 在 Vitest + JSDOM 环境下，`viewportRef.value.clientWidth` / `clientHeight` 默认为 `0`！若直接除以 `0` 或用 `0` 计算 `panX` 会产生 `NaN`！
   - 编写辅助函数获取视口尺寸：
     ```ts
     function getViewportSize(): { width: number; height: number } {
       const el = viewportRef.value
       const w = el && el.clientWidth > 0 ? el.clientWidth : 960
       const h = el && el.clientHeight > 0 ? el.clientHeight : 600
       return { width: w, height: h }
     }
     ```
   - `focusNode(nodeAddr, animate = true)`：查找 `layout.value.boxes.get(nodeAddr)`；计算 `targetZoom = Math.max(zoom.value, 0.78)`，`targetPanX = width / 2 - (box.x + box.w / 2) * targetZoom`，`targetPanY = height / 2 - (box.y + box.h / 2) * targetZoom`；当 `!animate` 或 `typeof window.requestAnimationFrame !== 'function'` 时直接赋值 `panX`、`panY`、`zoom`，否则以 `380ms` 三次缓动插值更新（组件 `onUnmounted` 时务必 `cancelAnimationFrame` 清理）。
4. **因果追光不暗淡铁律**：
   - 计算节点透明度样式类：
     - 若 `searchQuery` 非空且不匹配节点的 `id` / `label` / `kind` / `modulePrefix`，赋予 `.is-dimmed-search`（`opacity: 0.2`）；
     - 否则若 `pathSpotlight && focusedNodeAddr` 开启且该节点不在 `connectedNodeIds` 中：**当且仅当 `status !== 'RUNNING' && status !== 'WAITING_HUMAN' && status !== 'FAILED'` 时赋予 `.is-dimmed-spotlight`（`opacity: 0.35`）**；上述三种活跃/阻塞/失败状态节点永远保持 `opacity: 1`（挂载 `.is-hot-live`）。
5. **高频状态流几何缓存解耦与合成器层动画红线（防卡顿必守！）**：
   - **拓扑几何与实时状态分离**：严禁在每次 `props.nodes` 引用变化（例如 WebSocket 仅更新了某节点的 `current_epoch`、`work_branch`、`error_message` 或非折叠子切片在 `QUEUED_SLOT -> RUNNING -> FAILED` 间流转）时无条件重跑 `computeDagLayout`！必须先计算 `geometryKey = computed(() => buildDagGeometryKey(props.nodes, props.expandedNodeAddrs ?? emptySet, props.unfoldSucceededGroups))`，仅当 `geometryKey.value` 真正改变时才重新计算几何坐标盒 `boxes` 与贝塞尔 `path`；纯状态/轮次变化仅通过 `Map<string, NodeRunSummary>` 做 `O(N)` 视图状态投影；`computeCausalSubgraph` 同样仅依赖 `(baseGeometry, focusedNodeAddr, pathSpotlight)`；
   - **禁止 `box-shadow` 模糊半径动画触发 60fps 全画布重绘**：`RUNNING` 节点的呼吸光环 `.node-running-glow` **严禁**在 `@keyframes` 中直接修改 `box-shadow` 半径（在 `scale()` 变换层内十余个并行运行节点会导致每帧大面积光栅化重绘）；必须改为在卡片伪元素 `.node-running-glow::after` 上设置固定静态 `box-shadow` 并**仅对 `opacity` 执行循环动画**（`will-change: opacity`，100% 走 GPU 合成器层，零主线程 Paint）。

---

## 4. 必测 TDD Red → Green 用例清单（`web/src/components/DagCanvas.spec.ts`）

1. **有向边、卡片属性与复合折叠渲染**：
   - 挂载含 `source -> dynamic_worker -> 8 个 SUCCEEDED + 1 个 RUNNING + 1 个 FAILED -> merge` 的节点数组；
   - 断言 SVG `<path>` 有向边存在，`RUNNING` 目标边含 `.edge-running-flow` 类，复合节点显示 `+ 8 个已完成并行切片`，点击复合节点按钮触发 `toggle-unfold-groups`。
2. **滚轮缩放防抢夺与 LOD 切换**：
   - 在画布空白处派发 `wheel(deltaY: 120)` 多次至缩放 `< 46%`，断言世界容器 `style.transform` 更新且自动挂载 `.lod-far` 类；
   - 在带 `.custom-scroll` 的展开插槽内部派发不带 `ctrlKey` 的 `wheel` 事件，断言 `zoom` **保持不变**；派发 `ctrlKey: true` 的 `wheel` 事件，断言 `zoom` 正常缩放。
3. **因果追光下活跃节点永不暗淡**：
   - 聚焦 `source` 或某单路分支，断言无关的 `SUCCEEDED` / `PENDING` 卡片挂载 `.is-dimmed-spotlight`，但旁路的 `RUNNING`、`WAITING_HUMAN`、`FAILED` 卡片**不包含** `.is-dimmed-spotlight`。
4. **`focusNode` 居中与鹰眼小地图拖拽瞬移**：
   - 调用 `wrapper.vm.focusNode('merge.main', false)`，断言 `panX`、`panY` 将该节点中心对齐到默认视口中心 `(480, 300)` 且 `zoom >= 0.78`；点击 `data-testid="dag-minimap"` 断言主画布 `panX`/`panY` 同步更新。
5. **纯状态/轮次跳变跳过几何重排测试**：
   - `vi.spyOn(dagLayout, 'computeDagLayout')`，挂载后更新某非折叠节点的 `status`（`QUEUED_SLOT -> RUNNING`）与 `current_epoch`（`1 -> 2`），断言卡片展示最新状态与 `e2`，且 `computeDagLayout` **未被重复调用**。
