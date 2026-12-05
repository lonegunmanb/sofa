# Issue #17b 保姆级修复规格书：图内 `640×460` 紧凑双层终端、2000 帧假死修复与盯流/全屏自动贴底

## 1. 背景与根因诊断

Issue #17 合入后，在真实自举工作流页面中点击展开节点卡片仍然存在 6 项严重交互与实现缺陷：

1. **`:deep(.log-table) { display: flex }` 破坏原生表格网格**：`NodeInlinePanel.vue` 第 `1055`–`1060` 行强行将 `<table class="log-table">` 设为 `display: flex; flex-direction: column;`，导致 `<colgroup>` 列宽控制与拖拽手柄失效、`<thead>` 与首行重叠裁切，且带 `white-space: nowrap` 的前两列撑满整行，将第 3 列 `Message` 挤压在最右侧仅剩几像素逐词换行。
2. **展开卡片尺寸过窄且塞入桌面三列宽表**：原 `456 × 336 px` 卡片内嵌默认 `220px + 110px` 前两列的宽表，正文毫无呼吸空间；需按定稿方案 B 升级为 **`640 × 460 px`** 宽敞图内小终端，并在卡片内启用**上下双层紧凑块排版**（上层弱化小字 `[e1 · event]` + `tool` 徽标，下层 `100%` 满宽等宽正文；点击 `Fullscreen` 弹窗仍保持三列可拖拽宽表）。
3. **冗余 `.logs-toolbar` 与未缩放全局大按钮吞噬纵向高度**：`.logs-toolbar` 重复打印完整长 `nodeAddr`（折成两行）并将继承全局大按钮样式的 `Fullscreen` 挤到单独一行，白白吃掉 `~95px` 高度。
4. **卡片头部徽标错乱重复**：`dagLayout.ts` 的 `prefixOf(id)` 直接按最后一个 `.` 切分，将非子模块顶层节点（如 `dynamic_worker.implement_slices[...]`、`worker.foo`）误判出伪 `modulePrefix`（渲染重复的 `dynamic_worker` / `worker` 徽标），且当动态键名含 `.`（如 `["cmd/main.go"]`）时会截断节点标签。
5. **流式日志满 `2,000` 帧后永久假死 + `DagCanvas` `v-memo` 拦截展开面板修订号**：
   - `RunDetailView.vue` 将单节点实时桶上限钳制为 `LIVE_LOG_LIMIT = 2000`（超限执行 `bucket.splice(0, ...)` 保持长度恒为 `2000`），而 `NodeInlinePanel.vue` 用下标游标 `liveCursor = items.length` 切片——第 `2,001` 帧起 `items.length < liveCursor` 恒为 `false`、`items.slice(2000)` 恒为空数组 `[]`，导致运行约 1 分钟后前端实时输出彻底冻结！
   - `DagCanvas.vue` 节点卡片上的 `v-memo` 未包含已展开节点的实时修订号，阻塞了 `<slot name="expanded">` 内 `:live-logs-revision` 与 `:refresh-seq` 属性透传。
6. **图内盯流与全屏模态框自动贴底失灵**：
   - `NodeInlinePanel.vue` 第 `916` 行给全屏模态框 `<LogTable>` 错误硬编码了 `:active="false"`，导致全屏终端既不初始贴底也不自动跟随最新输出；
   - `LogTable.vue` 缺少挂载即贴底逻辑、`watch(tailSignature)` 未采用 `flush: 'post'`（DOM 折行高度更新前过早调度），且当突发多行内容撑大 `scrollHeight` 先触发被动 `scroll` 事件时会误判用户上滚而关掉 `follow` 开关。

---

## 2. 涉及修改文件清单与严禁越界红线

### 2.1 允许修改的文件清单（纯前端切片，零后端文件冲突）

| 层级 | 文件路径 | 操作类型 | 核心职责 |
| :--- | :--- | :--- | :--- |
| 前端布局 | `web/src/lib/dagLayout.ts` | 修改 | 升级 `CARD_EXPANDED_W = 640`、`CARD_EXPANDED_H = 460`；修复括号安全的 `labelOf` 与仅识别 `module.<name>` 的 `modulePrefixOf` |
| 前端布局单测 | `web/src/lib/dagLayout.spec.ts` | 修改 | 同步 `640 × 460` 常量断言，新增 `modulePrefix` 与含点号动态键名用例 |
| 前端组件 | `web/src/components/LogTable.vue` | 修改 | 新增 `compact` 双层紧凑块模式；修复挂载贴底、`flush: 'post'` 与防突发增长误断连的自动滚动状态机 |
| 前端单测 | `web/src/components/LogTable.spec.ts` | 修改 | 新增 `compact` 双层块模式、初次挂载贴底、突发多行不断连及拉回底部恢复跟随单测 |
| 前端组件 | `web/src/components/NodeInlinePanel.vue` | 修改 | 移除 `:deep(.log-table) { display: flex }` 与冗余 `.logs-toolbar`；工具按钮并入紧凑 Tab 栏；修复 `2,000` 帧游标假死与全屏 `:active="fullscreen"` |
| 前端单测 | `web/src/components/NodeInlinePanel.spec.ts` | 修改 | 新增 `> 2,000` 帧环形裁剪持续消费、图内 `compact=true` 与全屏 `active=true, compact=false` 回归单测 |
| 前端组件 | `web/src/components/DagCanvas.vue` | 修改 | 新增可选 `expandedRevisions` 属性并接入展开态卡片 `v-memo`（零相机重排回归） |
| 前端单测 | `web/src/components/DagCanvas.spec.ts` | 修改 | 新增顶层节点不渲染伪 `.mod-badge`、`module.*` 正确渲染徽标及 `expandedRevisions` 穿透测试 |
| 前端视图 | `web/src/views/RunDetailView.vue` | 修改 | 计算已展开节点修订映射传给 `DagCanvas` 的 `:expanded-revisions` |
| 内嵌静态产物 | `internal/webui/dist/*` | 脚本生成 | 执行 `go run ./scripts/build-webui.go` 自动同步 |

### 2.2 必须死守的防翻车红线

1. **严禁触碰任何后端 Go 业务包（`internal/actor/`、`internal/worker/`、`internal/server/`）以及 `DecisionsView.vue` / `router.ts`**：保持与其它并行切片 100% 物理隔离。
2. **仅更新 `CARD_EXPANDED_W = 640` 与 `CARD_EXPANDED_H = 460` 两个展开常量**：其余 8 个布局常量（`CARD_COLLAPSED_W = 258`、`CARD_COLLAPSED_H = 88`、`PORT_OFFSET_Y = 44`、`RANK_GAP_X = 96`、`NODE_GAP_Y = 22`、`PADDING_LEFT = 80`、`PADDING_TOP = 76`、`COMPOUND_THRESHOLD = 6`）严禁改动。
3. **保留全部既有 `data-testid` 与 DOM 结构契约**：
   - `LogTable.vue` 在 `compact = true` 时**必须继续渲染 `table.log-table`、`tbody`、`tr.log-row`、`td.log-prefix[data-testid="log-prefix"]`、`td.log-tool[data-testid="log-tool"]`、`td.log-message[data-testid="log-message"]`**（仅通过 `.log-viewer.is-compact` CSS 切换为双层 Flex 块布局），确保所有查询这些选择器的既有单测零破坏；
   - `NodeInlinePanel.vue` 把 `data-testid="log-load-all"` 与 `data-testid="log-fullscreen"` 合入 `.inline-tabs` 右侧时，`log-fullscreen` 外层必须使用 `v-show="activeTab === 'logs'"`（**严禁使用 `v-if` 卸载按钮**），3 个 `<section>` 也必须继续使用 `v-show`。
4. **严禁在 `DagCanvas.vue` `<template>` 中读取任何相机响应式变量**（`panX`、`panY`、`zoom`、`lodFar`、`isInteracting`、`animatingCamera`），确保 `QC-006`（`assertSameTree`）100% 通过。

---

## 3. 分步保姆级修改指南

### Step 1：升级 `web/src/lib/dagLayout.ts` 展开尺寸与地址解析

1. **更新展开态卡片尺寸常量（第 `5`–`6` 行）**：
   ```ts
   export const CARD_EXPANDED_W = 640
   export const CARD_EXPANDED_H = 460
   ```

2. **替换第 `90`–`98` 行的 `labelOf` 与 `prefixOf` 为括号安全的地址分段解析器**：
   - 仅在方括号 `[...]` 与双引号 `"..."` 深度为 `0` 时按 `.` 切分地址段（防止 `dynamic_worker.files["cmd/main.go"]` 被 `.go` 里的点号截断）；
   - `modulePrefix` **仅提取前导连续的 `module.<name>` 段**（例如 `module.webui.worker.dag_canvas_view` 提取为 `"module.webui"`，`module.a["x.y"].module.b.worker.c` 提取为 `'module.a["x.y"].module.b'`）；对于非子模块的顶层节点（`worker.*`、`dynamic_worker.*`、`serialized_worker.*`、`trap.human.*`、`action.github_pr.*`、`merge.*`、`source.*`），一律返回空字符串 `""`！

   ```ts
   function splitAddressSegments(id: string): string[] {
     const parts: string[] = []
     let start = 0
     let bracketDepth = 0
     let inQuotes = false
     let escaped = false
     for (let i = 0; i < id.length; i++) {
       const ch = id[i]
       if (escaped) {
         escaped = false
         continue
       }
       if (ch === '\\' && inQuotes) {
         escaped = true
         continue
       }
       if (ch === '"') {
         inQuotes = !inQuotes
         continue
       }
       if (!inQuotes) {
         if (ch === '[') bracketDepth += 1
         else if (ch === ']' && bracketDepth > 0) bracketDepth -= 1
         else if (ch === '.' && bracketDepth === 0) {
           parts.push(id.slice(start, i))
           start = i + 1
         }
       }
     }
     parts.push(id.slice(start))
     return parts
   }

   function labelOf(id: string): string {
     const segs = splitAddressSegments(id)
     return segs[segs.length - 1] || id
   }

   function prefixOf(id: string): string {
     const segs = splitAddressSegments(id)
     const modSegs: string[] = []
     let i = 0
     while (i + 1 < segs.length && segs[i] === 'module') {
       modSegs.push(segs[i], segs[i + 1])
       i += 2
     }
     return modSegs.join('.')
   }
   ```

3. **更新 `web/src/lib/dagLayout.spec.ts`**：
   - 将第 `115`–`116` 行断言更新为 `expect(CARD_EXPANDED_W).toBe(640)` 与 `expect(CARD_EXPANDED_H).toBe(460)`；
   - 新增单测验证：
     - 顶层节点 `worker.a`、`dynamic_worker.implement_slices[108-node-actor]`、`trap.human.gate` 的 `modulePrefix` 均为 `""`；
     - 子模块节点 `module.webui.worker.dag_canvas_view` 的 `modulePrefix === "module.webui"` 且 `label === "dag_canvas_view"`；
     - 含点号动态键名 `dynamic_worker.files["cmd/sofa/main.go"]` 的 `label === 'files["cmd/sofa/main.go"]'` 且 `modulePrefix === ""`。

---

### Step 2：升级 `web/src/components/LogTable.vue` 双层紧凑块模式与自动贴底引擎

1. **新增 `compact?: boolean` 属性（默认 `false`）**：
   ```ts
   import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
   import type { FormattedLogLine } from '../lib/logStream'

   const props = withDefaults(
     defineProps<{
       lines: FormattedLogLine[]
       active?: boolean
       windowSize?: number
       compact?: boolean
     }>(),
     { active: true, windowSize: 300, compact: false }
   )
   ```
   并在根 `<div ref="viewerEl" class="log-viewer custom-scroll" :class="{ 'is-compact': compact }" ...>` 上绑定 `.is-compact`。

2. **升级自动贴底状态机（默认拉到最底 + 手动上滚立即停住 + 拉回最底或点 `↓ Latest` 持续跟随）**：
   - 维护 `let lastScrollTop = 0` 与 `let lastScrollHeight = 0`：
   ```ts
   let lastScrollTop = 0
   let lastScrollHeight = 0

   function scrollToBottom() {
     const el = viewerEl.value
     if (!el) return
     el.scrollTop = el.scrollHeight
     lastScrollTop = el.scrollTop
     lastScrollHeight = el.scrollHeight
   }
   ```
   - 重写 `onScroll()`，彻底消除“多行日志瞬间撑大 `scrollHeight` 先于 `rAF` 触发 `scroll` 事件误关 `follow`”的竞态，同时保证任何手动上滚立刻暂停且取消在途跟随帧、拉回底部 `32px` 内立刻恢复持续跟随：
   ```ts
   function onScroll() {
     if (!props.active) return
     const el = viewerEl.value
     if (!el) return
     const distance = el.scrollHeight - el.scrollTop - el.clientHeight
     if (distance <= FOLLOW_THRESHOLD) {
       follow.value = true
     } else if (
       follow.value &&
       lastScrollHeight > 0 &&
       el.scrollHeight > lastScrollHeight &&
       el.scrollTop >= lastScrollTop
     ) {
       // Bottom content grew before the scheduled rAF ran; keep following and ensure a frame runs.
       scheduleScroll()
     } else {
       follow.value = false
       cancelScheduledScroll()
     }
     lastScrollTop = el.scrollTop
     lastScrollHeight = el.scrollHeight
   }

   function jumpToLatest() {
     follow.value = true
     scrollToBottom()
     scheduleScroll()
   }
   ```
   - 将 `watch(tailSignature, scheduleScroll, { flush: 'post' })` 与 `watch(() => props.active, ..., { flush: 'post' })` 均加上 `{ flush: 'post' }`（确保 Vue 完成最新行与折行高度的 DOM 渲染后再调度滚到底部，同时保持异步 `rAF` 帧语义不破坏既有单测），并在 `onMounted` 时若 `props.active && follow.value` 立即执行一次 `scrollToBottom()` + `scheduleScroll()`（保证打开卡片或打开 `Fullscreen` 全屏弹窗的第一帧就默认停在最底部）：
   ```ts
   watch(tailSignature, scheduleScroll, { flush: 'post' })
   watch(
     () => props.active,
     (active) => {
       if (active) {
         scheduleScroll()
         return
       }
       cancelScheduledScroll()
     },
     { flush: 'post' }
   )

   onMounted(() => {
     if (props.active && follow.value) {
       scrollToBottom()
       scheduleScroll()
     }
   })
   ```
   - 在 `</table>` 下方（仍在 `.log-viewer` 内）提供一个仅在 `!follow && displayLines.length > 0` 时浮现的轻量吸底恢复胶囊按钮（既提示当前处于暂停浏览历史状态，也支持一键回到底部恢复实时滚动）：
   ```html
   <button
     v-if="!follow && displayLines.length > 0"
     type="button"
     class="log-jump-latest"
     data-testid="log-jump-latest"
     @click.stop="jumpToLatest"
   >
     ↓ Latest
   </button>
   ```

3. **补充 `.log-viewer.is-compact` 双层紧凑块样式与 `.log-jump-latest` 样式**：
   - 当 `compact === true` 时：隐藏 `thead` 与 `.col-resizer`，每条 `.log-row` 使用 `display: flex; flex-wrap: wrap;` 形成**上下双层紧凑块**：
     - 上层：弱化灰蓝色小字 `.log-prefix`（`0.68rem`）+ 青色胶囊 `.log-tool`（`0.66rem`，为空时 `:empty { display: none }` 自动隐藏）；
     - 下层：`.log-message` 独占 `flex: 0 0 100%; width: 100%;` 满宽等宽字体（`0.76rem`，`640px` 卡片内单行可清晰显示 `80+` 个字符，彻底告别窄列竖排！为空时 `:empty { display: none }` 不占空白行）。
   - 当 `compact === false`（默认，用于 `Fullscreen` 全屏弹窗）：完整保留 `table-layout: fixed`、`<colgroup>`、吸顶 `<thead>` 与可拖拽列宽 `.col-resizer`，并给 `.log-message` 显式加上等宽字体栈。

   ```css
   .log-viewer {
     position: relative;
     width: 100%;
     flex: 1 1 auto;
     min-height: 0;
     max-height: var(--log-viewer-max-height, 420px);
     overflow-y: auto;
     overflow-x: auto;
     font-size: 0.78rem;
     line-height: 1.45;
   }

   .log-message {
     font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
     white-space: pre-wrap;
     word-break: break-word;
   }

   .log-jump-latest {
     position: sticky;
     bottom: 0.4rem;
     left: 50%;
     transform: translateX(-50%);
     display: block;
     margin: 0.25rem auto;
     padding: 0.16rem 0.6rem;
     font-size: 0.7rem;
     border-radius: 999px;
     background: rgba(14, 116, 144, 0.92);
     border: 1px solid #38bdf8;
     color: #f8fafc;
     box-shadow: 0 4px 12px rgba(2, 6, 23, 0.5);
     z-index: 2;
   }

   .log-viewer.is-compact {
     overflow-x: hidden;
   }

   .log-viewer.is-compact .col-resizer,
   .log-viewer.is-compact .log-table thead {
     display: none;
   }

   .log-viewer.is-compact .log-table,
   .log-viewer.is-compact .log-table colgroup,
   .log-viewer.is-compact .log-table col,
   .log-viewer.is-compact .log-table tbody {
     display: block;
     width: 100% !important;
   }

   .log-viewer.is-compact .log-banner-row,
   .log-viewer.is-compact .log-banner-row td {
     display: block;
     width: 100%;
     text-align: center;
   }

   .log-viewer.is-compact .log-row {
     display: flex;
     flex-wrap: wrap;
     align-items: center;
     column-gap: 0.4rem;
     row-gap: 0.14rem;
     padding: 0.3rem 0.45rem;
     border-bottom: 1px solid rgba(148, 163, 184, 0.1);
   }

   .log-viewer.is-compact .log-table tbody td {
     border: 0;
     padding: 0;
   }

   .log-viewer.is-compact .log-prefix {
     font-size: 0.68rem;
     line-height: 1.25;
     color: #64748b;
     max-width: 72%;
   }

   .log-viewer.is-compact .log-tool {
     font-size: 0.66rem;
     line-height: 1.25;
     padding: 0.04rem 0.35rem;
     border-radius: 4px;
     background: rgba(56, 189, 248, 0.14);
     border: 1px solid rgba(56, 189, 248, 0.28);
     color: #7dd3fc;
     max-width: 26%;
   }

   .log-viewer.is-compact .log-tool:empty,
   .log-viewer.is-compact .log-message:empty {
     display: none;
   }

   .log-viewer.is-compact .log-message {
     flex: 0 0 100%;
     width: 100%;
     min-width: 0;
     font-size: 0.76rem;
     line-height: 1.45;
     color: #e2e8f0;
   }
   ```

---

### Step 3：修复 `NodeInlinePanel.vue` 假死游标、冗余工具栏、表格样式冲突与全屏激活态

打开 `web/src/components/NodeInlinePanel.vue`，完成以下 5 处精确修改：

1. **修复 `LIVE_LOG_LIMIT = 2000` 环形裁剪后实时流永久冻结的游标 Bug（第 `117`、`252`、`324`–`330`、`394` 行）**：
   - 删除基于数组长度的 `let liveCursor = 0`；
   - 改为记录上一次已消费的末尾对象引用 `let lastLiveItem: LogEvent | FormattedLogLine | null = null`（在 `loadLogs` 与 `watch([runId, nodeAddr])` 重置基线时置回 `lastLiveItem = null`）：
   ```ts
   let lastLiveItem: LogEvent | FormattedLogLine | null = null

   function ingestLive() {
     const items = props.liveLogs ?? []
     if (!items.length) {
       lastLiveItem = null
       return
     }
     let startIdx = 0
     if (lastLiveItem !== null) {
       let found = -1
       for (let i = items.length - 1; i >= 0; i--) {
         if (items[i] === lastLiveItem) {
           found = i
           break
         }
       }
       startIdx = found >= 0 ? found + 1 : 0
     }
     lastLiveItem = items[items.length - 1]
     if (startIdx >= items.length) return
     const fresh = items.slice(startIdx)
     if (!fresh.length) return
     // ... keep the rest of `ingestLive` unchanged ...
   }
   ```
   > **原理说明**：每次 WebSocket 到达时 `logEventFromWSEvent` 都会构造全新的 `LogEvent` 对象引用。即使外层 `bucket` 满 `2,000` 条执行了 `bucket.splice(0, 1)` 导致 `items.length` 恒为 `2000`，从尾部向前扫描只需 `1`～`k` 步（`O(新增帧数)`）即可精确定位 `lastLiveItem`，第 `2,001` 帧至第 `1,000,000` 帧永不漏帧、永不假死！

2. **删除冗余 `.logs-toolbar`，将紧凑日志按钮合入 `.inline-tabs` 右侧（第 `575`–`671` 行）**：
   - 在 `.inline-tabs` 右侧统一放置紧凑工具组（注意 `inline-tab-log-tools` 使用 `v-show="activeTab === 'logs'"`，确保 `data-testid="log-fullscreen"` 始终挂载在 DOM 中）：
   ```html
   <div class="inline-tabs" role="tablist">
     <button
       type="button"
       role="tab"
       data-testid="inline-tab-logs"
       :aria-selected="activeTab === 'logs'"
       :class="{ active: activeTab === 'logs' }"
       @click="activeTab = 'logs'"
     >
       Logs
     </button>
     <button
       type="button"
       role="tab"
       data-testid="inline-tab-diary"
       :aria-selected="activeTab === 'diary'"
       :class="{ active: activeTab === 'diary' }"
       @click="activeTab = 'diary'"
     >
       Diary &amp; Artifacts
     </button>
     <button
       type="button"
       role="tab"
       data-testid="inline-tab-actions"
       :aria-selected="activeTab === 'actions'"
       :class="{ active: activeTab === 'actions' }"
       @click="activeTab = 'actions'"
     >
       Actions
     </button>
     <div class="inline-tab-tools">
       <span v-show="activeTab === 'logs'" class="inline-tab-log-tools">
         <button
           v-if="logsTruncated"
           type="button"
           class="inline-tool-btn"
           data-testid="log-load-all"
           @click="loadLogs(false)"
         >
           Load full archive
         </button>
         <button
           type="button"
           class="inline-tool-btn"
           data-testid="log-fullscreen"
           @click="fullscreen = true"
         >
           Fullscreen
         </button>
       </span>
       <button
         type="button"
         class="inline-tool-btn inline-refresh"
         data-testid="inline-refresh"
         title="Refresh node detail"
         :disabled="loadingLogs || loadingDetail"
         @click="refreshNow"
       >
         Refresh
       </button>
     </div>
   </div>
   ```
   - 在 `<section v-show="activeTab === 'logs'" ...>` 内**彻底删除 `<div class="logs-toolbar">...</div>`**，并为图内 `<LogTable>` 开启 `:compact="true"`：
   ```html
   <section
     v-show="activeTab === 'logs'"
     class="inline-panel-body inline-panel-logs-body"
     data-testid="inline-panel-logs"
   >
     <p v-if="logError" class="error-text" data-testid="inline-log-error">{{ logError }}</p>
     <LogTable
       :lines="logs"
       :compact="true"
       :active="activeTab === 'logs' && active !== false && !fullscreen"
     />
   </section>
   ```

3. **修复全屏模态框 `<LogTable>` 的 `:active` 绑定（第 `916` 行）**：
   - 将第 `916` 行的 `<LogTable :lines="logs" :active="false" />` 修正为：
   ```html
   <LogTable :lines="logs" :active="fullscreen" />
   ```
   - 这样打开全屏终端时：使用默认 `:compact="false"` 渲染三列可调宽大表，且 `:active="true"` 使其挂载即自动拉到最底并持续实时跟随最新输出（手动上滚暂停、拉回底部恢复）；关闭全屏后底层图内紧凑表恢复 `:active="true"` 自动接力贴底！

4. **彻底删除破坏 `<table>` 的 `:deep(.log-table)` 样式，并收紧面板内按钮尺寸（第 `958`–`1255` 行）**：
   - **必须删除**第 `1055`–`1060` 行的 `.inline-panel-logs-body :deep(.log-table) { display: flex; ... }`！
   - 将第 `1250`–`1254` 行全屏模态框样式精简为只作用于滚动外壳 `.log-viewer`（绝不篡改 `.log-table` 的 `display`）：
   ```css
   .inline-terminal-modal :deep(.log-viewer) {
     max-height: none;
     flex: 1 1 auto;
     min-height: 0;
   }
   ```
   - 收紧 `.node-inline-panel` 间距与工具按钮尺寸（消除继承自 `style.css` 的巨型按钮），使 `640 × 460 px` 卡片内日志可视区净高达 **`~330px`**：
   ```css
   .node-inline-panel {
     width: 100%;
     height: 100%;
     flex: 1 1 auto;
     display: flex;
     flex-direction: column;
     gap: 0.35rem;
     min-width: 0;
     min-height: 0;
     overflow: hidden;
     --log-viewer-max-height: none;
   }

   .node-inline-panel button {
     font-size: 0.74rem;
     padding: 0.2rem 0.5rem;
   }

   .inline-tabs button[role='tab'] {
     background: transparent;
     border: 0;
     border-bottom: 2px solid transparent;
     border-radius: 0;
     color: inherit;
     opacity: 0.72;
     cursor: pointer;
     padding: 0.26rem 0.55rem;
     font-size: 0.76rem;
   }

   .inline-tabs button[role='tab'].active {
     opacity: 1;
     border-bottom-color: #38bdf8;
   }

   .inline-tab-tools {
     margin-left: auto;
     display: inline-flex;
     align-items: center;
     gap: 0.3rem;
     padding-bottom: 0.18rem;
   }

   .inline-tab-log-tools {
     display: inline-flex;
     align-items: center;
     gap: 0.3rem;
   }

   .inline-tabs .inline-tool-btn {
     font-size: 0.68rem;
     padding: 0.12rem 0.42rem;
     border-radius: 5px;
     background: #16233a;
     border: 1px solid #263449;
     color: #cbd5f5;
     opacity: 0.92;
     white-space: nowrap;
   }

   .inline-tabs .inline-tool-btn:hover:not(:disabled) {
     border-color: #38bdf8;
     opacity: 1;
   }
   ```

---

### Step 4：打通 `DagCanvas.vue` 与 `RunDetailView.vue` 的展开卡片 `v-memo` 修订穿透

1. **在 `web/src/components/DagCanvas.vue` 中**：
   - 在 `defineProps`（第 `70`–`85` 行附近）新增可选属性 `expandedRevisions?: Record<string, number>`（默认 `{}`）；
   - 新增辅助函数：
     ```ts
     function expandedRevisionOf(id: string): number {
       if (!isExpanded(id)) return 0
       return props.expandedRevisions?.[id] ?? 0
     }
     ```
   - 在第 `1128`–`1141` 行节点卡片的 `v-memo` 数组末尾追加 `expandedRevisionOf(item.id)`：
     - 对所有未展开节点，该项恒为 `0`，**零重渲染开销**；
     - 在相机平移/缩放期间（`QC-006`），`expandedRevisions` 不变，**零虚拟树重算**；
     - 当已展开节点收到新的实时日志微任务批次或看板 `refreshSeq` 递增时，`v-memo` 精准放行该张卡片的 `<slot name="expanded">` 更新。

2. **在 `web/src/views/RunDetailView.vue` 中**：
   - 新增计算属性（仅遍历当前已展开的少量节点 ID，复杂度 `O(|expanded|)`）：
     ```ts
     const expandedRevisions = computed<Record<string, number>>(() => {
       const out: Record<string, number> = {}
       for (const addr of expandedNodeAddrs.value) {
         out[addr] = (liveLogSeqByNode.value[addr] ?? 0) + (nodeRefreshSeqByAddr.value[addr] ?? 0)
       }
       return out
     })
     ```
   - 在 `<DagCanvas>` 标签（第 `859` 行）绑定 `:expanded-revisions="expandedRevisions"`。

---

## 4. 必测 TDD Red → Green 用例与全绿验收门禁

1. **遵循严格 TDD（先写失败单测，再改实现使之变绿）**：
   - `dagLayout.spec.ts`：断言 `CARD_EXPANDED_W === 640`、`CARD_EXPANDED_H === 460`；验证顶层块 `dynamic_worker.implement_slices[108-...]` 的 `modulePrefix === ""`、子模块 `module.webui.worker.dag` 的 `modulePrefix === "module.webui"`、带点号键 `dynamic_worker.files["a/b.go"]` 的 `label === 'files["a/b.go"]'`。
   - `LogTable.spec.ts`：
     - 验证 `compact=true` 时挂载 `.is-compact` 且保留 `data-testid="log-prefix" | "log-tool" | "log-message"`，SFC 样式中不包含对 `.log-table` 的非法无条件 `display: flex`；
     - 验证初次挂载（`active=true` 且已有历史行）自动滚到底部；
     - 验证新内容撑大 `scrollHeight`（`scrollTop` 未上移）时 `follow` 不会误断开，用户主动上滚（`scrollTop` 减小且距底 `> 32px`）时暂停跟随并展示 `data-testid="log-jump-latest"`，将滚动条拉回底部 `<= 32px` 或点击 `log-jump-latest` 后恢复持续自动贴底。
   - `NodeInlinePanel.spec.ts`：
     - 构造连续推入 `2,100` 条流式事件并模拟外层 `LIVE_LOG_LIMIT = 2000` 环形 `splice(0, 1)`，断言第 `2,001`～`2,100` 条增量文本 100% 实时进入 `logs` 绝不卡死；
     - 断言面板内不再重复渲染 `.logs-toolbar`，图内 `<LogTable>` 的 `compact` 为 `true`，点击 `data-testid="log-fullscreen"` 后弹窗内 `<LogTable>` 的 `active === true` 且 `compact === false`。
   - `DagCanvas.spec.ts`：断言顶层 `dynamic_worker` / `worker` 卡片不渲染 `.mod-badge`，`module.sub.worker.x` 渲染 `.mod-badge`，且 `expandedRevisions` 递增时已展开卡片插槽收到最新 Prop，同时 `QC-006` 相机平移缩放零重排测试保持通过。

2. **执行前端构建与全套验收命令**：
   ```bash
   cd web && npm test -- --run && npm run typecheck && cd ..
   go run ./scripts/build-webui.go
   go test ./internal/webui/... ./internal/server/... -count=1
   ```
