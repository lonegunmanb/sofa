# 分片 078a：`LogTable.vue` 可调列宽日志表与 `NodeInlinePanel.vue` 图内三栏终端

## 1. 目标与边界

1. **新建纯展示日志表组件 `web/src/components/LogTable.vue`**（吸收原 `071` 过时分片的全部表格能力）：
   - 将流式日志渲染为语义化固定布局表格 `<table class="log-table">`（`table-layout: fixed; width: 100%; border-collapse: collapse;`）与吸顶表头 `<thead>`；
   - 每条日志事件对应一行 `<tr>`，清晰拆分为 3 列：**`Source / Event`**（`line.prefix`，单行省略绝不折行）、**`Tool`**（`line.toolName`，`white-space: nowrap; overflow: hidden; text-overflow: ellipsis;` 绝不把 `sofa_checkpoint` / `bash` 拆成单字换行）与 **`Message`**（`line.text`，`white-space: pre-wrap; word-break: break-word;`）；
   - 为 `Source / Event` 与 `Tool` 表头右侧边缘提供指针拖拽调列宽手柄 `.col-resizer`（`data-testid="log-col-resizer-prefix"` / `data-testid="log-col-resizer-tool"`），`pointerdown` + `window` 级 `pointermove` / `pointerup` 实时调宽（最小下限 `80px`，`onUnmounted` 清理监听），外层保留 `data-testid="node-log-viewer"` 与 `.custom-scroll`。
2. **新建图内节点三栏终端组件 `web/src/components/NodeInlinePanel.vue`**：
   - 作为挂载在 `DagCanvas.vue` 已展开节点卡片内部的独立面板（父级绑定 `:key="node.canonical_address"`，天然隔离多节点并发查看）；
   - 使用 **`v-show`** 切换 3 个标签页（`inline-tab-logs`、`inline-tab-diary`、`inline-tab-actions`），保证切 Tab 不丢滚动位置与草稿，且 `form.interject-form` 等表单在测试中立即可见：
     - **实时输出**：调用 `getNodeLogs`（已由 `060d` 支持跨 Epoch 无缝拼接）合并 `props.liveLogs`，内嵌 `<LogTable />`，右上角提供「全屏终端」按钮通过 `<Teleport to="body">` 弹出大尺寸模态框复用 `<LogTable />`；
     - **日记与产物**：展示 Epoch 检查点、工作日记、`work_branch` 一键复制及 `ArtifactSandboxPreview` / `ArtifactTextPreview` / `ArtifactLinkActions`（弹窗预览同样建议用 `<Teleport to="body">` 逃出画布缩放层）；
     - **看板对话与决策（对齐 `060d`）**：直接复用 `060d` 落地的 `detail.conversation` 统一节点看板对话流（按 `timeline_seq` 连贯展示 `[Human]` 留言气泡、`[Agent]` 回帖气泡、内联已答复/待答复 `DecisionCardItem.vue`、`rerun_divider` 及 `archived` 历史轮次折叠）、底部 `form.interject-form` 聊天发送框（调用 `postNodeMessage` / 兼容 `postDiaryMessage`，含 `waitForConfirmation` 开关）以及 `rerunNode`（含 `clearConversation` 可选复选框）。

**前置依赖**：`060d`, `077`（`071` 已过时跳过）。

---

## 2. 涉及包与文件清单（严格限定 6 个前端文件）

- `web/src/lib/logStream.ts`（保留纯函数 `buildLogLines` 向后兼容，新增基于 `string[]` 分片缓冲的 `O(1)` 增量流式聚合器 `createLogStreamAccumulator`）
- `web/src/components/ArtifactTextPreview.vue`（修复大文本/大 JSON 制品先全量加载 `JSON.parse` 再截断的主线程假死缺陷，改为流式读满 `200 KB` 立即截断）
- `web/src/components/LogTable.vue`（新增：含超长日志自动尾部窗口 / 视口虚拟切片渲染）
- `web/src/components/LogTable.spec.ts`（新增）
- `web/src/components/NodeInlinePanel.vue`（新增）
- `web/src/components/NodeInlinePanel.spec.ts`（新增）

> **严禁越界修改**：本分片不修改 `App.vue`、`RunDetailView.vue` 或 `router.ts`（留待 `078b` 接入）。

---

## 3. 保姆级实现细则与防坑约束

1. **`LogTable.vue` Props、列宽状态与有界 DOM 窗口化红线（严禁挂载数万个 `<tr>`）**：
   ```ts
   withDefaults(defineProps<{
     lines: FormattedLogLine[] // 复用 web/src/lib/logStream.ts 输出类型
     active?: boolean          // 所属 Tab 可见性；隐藏时暂停滚动测量
     windowSize?: number       // 默认尾部窗口行数（默认 300）
   }>(), {
     active: true,
     windowSize: 300
   })
   ```
   - 初始列宽：`prefixWidth = ref(220)`、`toolWidth = ref(110)`；空状态渲染 `No log events yet.`；
   - **有界 DOM 行数保护（防多轮 48 MB 日志与多卡并发 `v-show` 卡死浏览器）**：
     - 当 `lines.length <= windowSize`（默认 `300`）时，直接渲染全部 `<tr>`（零额外包裹，100% 兼容既有中小规模测试断言）；
     - 当 `lines.length > windowSize` 时，默认仅挂载最新尾部 `visibleCount`（初始 `windowSize = 300`）行 `<tr>`，并在 `<tbody>` 顶部渲染 1 行轻量控制横幅 `<tr><td colspan="3"><button data-testid="log-load-older">显示更早日志（已隐藏前 N 行）</button></td></tr>`（每次点击向前扩容 `500` 行或结合固定行高上下占位 `<tr class="virtual-spacer">` 仅挂载视口附近行），确保即使画布上同时展开 5 张并行卡片且切到其他 `v-show` 标签页，每张卡片常驻 DOM 节点数始终严格有界！
     - 当打开「全屏终端」模态框时，卡片内底层 `<LogTable :active="false" />` 暂停自动滚动测量，避免同一节点双份表格同步重排；
     - 拖拽列宽时阻止事件冒泡避免误触画布平移；`onUnmounted` 移除 `window` 上的 `pointermove` / `pointerup` 监听；
     - **手机窄屏单列紧凑堆叠（`< 640px` 免横向拉表）**：在 `@media (max-width: 639px)` 下隐藏 `.col-resizer` 列宽拖拽手柄与固定列宽限制，将每行 `<tr>` 呈现为紧凑上下双层块（上层单行展示淡色 `Source` + 高亮 `Tool` 徽标，下层 `100%` 满宽自动折行展示 `Message`），彻底消除手机端看日志来回横向拖表格的痛点。
2. **`NodeInlinePanel.vue` 零冗余扫描、增量日志合并与 `<Teleport to="body">`**：
   - **严禁调用全 Run 扫描的 `listDecisions`（防 `K × N` Actor 风暴）**：依托 `076b` 自包含的 `GET /api/v1/runs/{run_id}/nodes/{node_id}`（`detail.decision_cards` 已完整包含 `worker` 与 `merge` 宿主决策卡，`detail.conversation` 已包含完整看板对话），挂载时**仅并发请求 `getNode` 与 `getNodeLogs(runId, nodeAddr, { tailLines: 500 })`**（若服务端返回 `truncated === true`，在日志顶部提供「加载全量归档日志」按钮按需拉取无截断流），**彻底移除 `listDecisions` 调用**！
   - **增量流式行聚合（禁止逐 Token 从第 0 行全量重算或原地突变响应式字符串）**：使用 `logStream.ts` 的 `createLogStreamAccumulator()` 维护历史基线与已消费的 `props.liveLogs` 游标——未闭合行内部使用普通 `string[]` 数组累积增量文本分片（避免单条长回复数千个 chunk 反复拼接或触发 Vue 响应式 setter 抖动），每次刷出时仅对变动的最后 1 条未闭合行生成新浅拷贝对象（均摊 `O(1)`）；自动贴底滚动通过 `requestAnimationFrame` 合并为每帧最多 1 次（且用户手动上滚脱离底部 `> 32px` 时自动暂停抢滚动条）；
   - **`ArtifactTextPreview.vue` 流式 `200 KB` 先截断后格式化保护**：当 `resp.body?.getReader` 可用时，按 chunk 流式读取累计超过 `MAX_PREVIEW_BYTES`（`200 KiB`）立即调用 `reader.cancel()` 中断后续数十 MB 下载，按 UTF-8 字符边界安全解码，且**仅当 `!truncated`（完整小文件）且为 `.json` 时才执行 `JSON.parse` + `JSON.stringify(..., null, 2)`**（已被截断的残缺大 JSON 直接按纯文本展示，绝不在主线程对几十 MB 原始串跑 `JSON.parse`！）；
   - 维护 `let loadGen = 0`，每次加载前递增，返回时校验 `gen === loadGen`，`onUnmounted` 递增使在途请求失效；
   - 当新增 `kind === 'board_message' || kind === 'human_interjection'` 事件时，以 `150ms` 防抖轻量重拉单节点 `getNode`（**不调 `listDecisions`**）以实时刷出看板新消息；
   - **重要防坑与手机底部抽屉复用**：因为外层 `DagCanvas.vue` 世界容器带有 `transform: translate(...) scale(...)`，任何 `position: fixed` 的全屏终端模态框**必须包裹在 `<Teleport to="body">` 内**，否则会错误地被限制在 `456 × 336` 卡片内部；同时 `NodeInlinePanel.vue` 根容器宽度使用 `width: 100%` 自适应父容器（无硬编码死像素宽度），使其既可嵌入桌面端 `DagCanvas` 节点卡片内部，也可在 `< 768px` 手机端由 `078b` `RunDetailView.vue` 直接挂载进全宽底部抽屉（顶部 3 个标签按钮支持横向紧凑排布，底部聊天发送栏适配虚拟键盘弹出）。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`web/src/components/LogTable.spec.ts`**：
   - 传入含 `prefix`、`toolName`（如 `bash`、`sofa_checkpoint`）与长 JSON `text` 的日志，断言渲染为 `table.log-table` 且每条日志对应一个 `tbody tr`，`toolName` 完整落在 `Tool` 单元格内；
   - **超长日志 DOM 有界性测试**：传入 `2,000` 行 `FormattedLogLine[]`，断言初始渲染的 `tbody tr` 总数 `<= 301`（默认尾部 `300` 行 + 1 行 `log-load-older` 横幅），点击 `data-testid="log-load-older"` 后可按需展开更早行；
   - 模拟 `data-testid="log-col-resizer-tool"` 的 `pointerdown` -> `pointermove(+60px)` -> `pointerup`，断言对应 `<col>` 宽度增大且受 `>= 80px` 最小列宽保护。
2. **`web/src/components/NodeInlinePanel.spec.ts`**：
   - 挂载面板后验证**仅请求 `getNode` 与 `getNodeLogs`（断言未发起 `/api/v1/decisions` 请求！）**，直接基于 `detail.conversation` 与 `detail.decision_cards` 按 `timeline_seq` 渲染看板对话流（`human_message`、`agent_reply`、内联 `DecisionCardItem`），并发切换/卸载时丢弃过期响应；
   - 验证连续喂入 100 条流式 `assistant_message_delta` 时增量聚合器不重复解析历史基线日志，且 `form.interject-form` 提交看板消息、`rerunNode` 携带 `clearConversation` 选项、点击「全屏终端」将模态框渲染至 `document.body`。
