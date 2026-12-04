# 分片 078a：`LogTable.vue` 可调列宽日志表与 `NodeInlinePanel.vue` 图内三栏终端

## 1. 目标与边界

1. **新建纯展示日志表组件 `web/src/components/LogTable.vue`**（吸收原 `071` 过时分片的全部表格能力）：
   - 将流式日志渲染为语义化固定布局表格 `<table class="log-table">`（`table-layout: fixed; width: 100%; border-collapse: collapse;`）与吸顶表头 `<thead>`；
   - 每条日志事件对应一行 `<tr>`，清晰拆分为 3 列：**`Source / Event`**（`line.prefix`，单行省略绝不折行）、**`Tool`**（`line.toolName`，`white-space: nowrap; overflow: hidden; text-overflow: ellipsis;` 绝不把 `sofa_checkpoint` / `bash` 拆成单字换行）与 **`Message`**（`line.text`，`white-space: pre-wrap; word-break: break-word;`）；
   - 为 `Source / Event` 与 `Tool` 表头右侧边缘提供指针拖拽调列宽手柄 `.col-resizer`（`data-testid="log-col-resizer-prefix"` / `data-testid="log-col-resizer-tool"`），`pointerdown` + `window` 级 `pointermove` / `pointerup` 实时调宽（最小下限 `80px`，`onUnmounted` 清理监听），外层保留 `data-testid="node-log-viewer"` 与 `.custom-scroll`。
2. **新建图内节点三栏终端组件 `web/src/components/NodeInlinePanel.vue`**：
   - 作为挂载在 `DagCanvas.vue` 已展开节点卡片内部的独立面板（父级绑定 `:key="node.canonical_address"`，天然隔离多节点并发查看）；
   - 使用 **`v-show`** 切换 3 个标签页（`inline-tab-logs`、`inline-tab-diary`、`inline-tab-actions`），保证切 Tab 不丢滚动位置与草稿，且 `form.interject-form` 等表单在测试中立即可见：
     - **实时输出**：调用 `getNodeLogs` 合并 `props.liveLogs`，内嵌 `<LogTable />`，右上角提供「全屏终端」按钮通过 `<Teleport to="body">` 弹出大尺寸模态框复用 `<LogTable />`；
     - **日记与产物**：展示 Epoch 检查点、工作日记、`work_branch` 一键复制及 `ArtifactSandboxPreview` / `ArtifactTextPreview` / `ArtifactLinkActions`（弹窗预览同样建议用 `<Teleport to="body">` 逃出画布缩放层）；
     - **干预 / 决策**：内嵌 `DecisionCardItem.vue`、`rerunNode` 递增 Epoch 重跑与 `form.interject-form` 日记插话。

**前置依赖**：`077`（`071` 已过时跳过）。

---

## 2. 涉及包与文件清单（严格限定 4 个文件）

- `web/src/components/LogTable.vue`（新增）
- `web/src/components/LogTable.spec.ts`（新增）
- `web/src/components/NodeInlinePanel.vue`（新增）
- `web/src/components/NodeInlinePanel.spec.ts`（新增）

> **严禁越界修改**：本分片不修改 `App.vue`、`RunDetailView.vue` 或 `router.ts`（留待 `078b` 接入）。

---

## 3. 保姆级实现细则与防坑约束

1. **`LogTable.vue` Props 与列宽状态**：
   ```ts
   defineProps<{
     lines: FormattedLogLine[] // 复用 web/src/lib/logStream.ts 的 buildLogLines 输出类型
   }>()
   ```
   - 初始列宽：`prefixWidth = ref(220)`、`toolWidth = ref(110)`；空状态渲染 `No log events yet.`；
   - 拖拽时阻止事件冒泡，避免误触外层画布平移；`onUnmounted` 移除 `window` 上的 `pointermove` / `pointerup` 监听。
2. **`NodeInlinePanel.vue` 请求代次围栏与 `<Teleport to="body">`**：
   - 维护 `let loadGen = 0`，每次加载 `getNode` / `getNodeLogs` / `listDecisions` 前递增，返回时校验 `gen === loadGen`，`onUnmounted` 递增使在途请求失效；
   - **重要防坑**：因为外层 `DagCanvas.vue` 世界容器带有 `transform: translate(...) scale(...)`，任何 `position: fixed` 的全屏终端模态框**必须包裹在 `<Teleport to="body">` 内**，否则会错误地被限制在 `456 × 336` 卡片内部。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`web/src/components/LogTable.spec.ts`**：
   - 传入含 `prefix`、`toolName`（如 `bash`、`sofa_checkpoint`）与长 JSON `text` 的日志，断言渲染为 `table.log-table` 且每条日志对应一个 `tbody tr`，`toolName` 完整落在 `Tool` 单元格内；
   - 模拟 `data-testid="log-col-resizer-tool"` 的 `pointerdown` -> `pointermove(+60px)` -> `pointerup`，断言对应 `<col>` 宽度增大且受 `>= 80px` 最小列宽保护。
2. **`web/src/components/NodeInlinePanel.spec.ts`**：
   - 挂载面板后验证拉取 `getNode`、`getNodeLogs`、`listDecisions`，并发切换/卸载时丢弃过期响应；
   - 验证 `form.interject-form` 提交调用 `postDiaryMessage`、点击「全屏终端」将模态框渲染至 `document.body`。

---

## 5. 已知缺陷修复要求（务必随本切片一并排查修复）

- **界面回复决策后 `Interjection Timeline` 显示 `DRAINED` 但回复未实际插回 Session**：
  - 现象：在旧 UI 上对 `request_decision` 卡片提交回复后，`Interjection Timeline` 显示 `DRAINED`（如 `Human decision (...): selected option "..."`），但后端恢复执行的 Session 内似乎未收到该回复或未按预期继续。
  - 要求：在实现 `NodeInlinePanel.vue` 的 `Interjection Timeline` / `DecisionCard` 交互闭环时，必须端到端排查前后端（`respond` -> `diary` 注入 -> 恢复 Session 的 `Epoch` 传递与事件流展示），确保用户回复 100% 可靠插回目标 Session 并正确展示。
