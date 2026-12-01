# 分片 071：WebUI `Execution Logs (Live + JSONL)` 改为可拖拽调列宽的表格视图（已过时 / SUPERSEDED — 跳过）

> [!WARNING]
> **状态：已过时（SUPERSEDED，执行阶段跳过）**
> 本分片原计划修改的 `web/src/components/NodeInspectorDrawer.vue` 将在后续工作台重构中整体下线移除。其核心需求（固定表头防折行 `<table class="log-table">` 与指针拖拽调列宽）已吸收并拆入 **[078a-webui-log-table-and-node-inline-panel.md](./078a-webui-log-table-and-node-inline-panel.md)** 作为独立复用组件 `LogTable.vue` 实现。开发 Agent **不得实现本分片**。

## 1. 目标与边界

1. 重构 `web/src/components/NodeInspectorDrawer.vue` 中的 `Execution Logs (Live + JSONL)` 区域：将当前容易发生字符折行错位（如 `tool_name` 被拆成 `bas` + `h` 或逐字换行）的 `div.log-line` 行内流式布局，替换为标准语义化 `<table>`（固定表头 `<thead>` + `table-layout: fixed`）。
2. 每条日志事件对应表格中的**一行（`<tr>`）**，清晰拆分为独立列：**`Source / Event`**（原 `line.prefix`，含 `epoch`、`session_role#round`、`kind` 及角色高亮样式）、**`Tool`**（`line.toolName`，`white-space: nowrap; overflow: hidden; text-overflow: ellipsis;` 绝不拆字折行）与 **`Message`**（`line.text`，支持长 JSON/文本自然换行且不挤压前两列）。
3. 为表头各列右侧边缘提供**可鼠标/指针拖拽调整列宽**的交互手柄（支持 `pointerdown` / `pointermove` / `pointerup` 实时调整列宽并限制最小列宽，防止列被拖没），并重新构建 `internal/webui/dist/`。

**前置依赖**：Stage 5（`055`；可独立于 `056`–`070` 演进）。

---

## 2. 涉及包与文件清单

- `web/src/components/NodeInspectorDrawer.vue`
- `web/src/components/NodeInspectorDrawer.spec.ts`（新增或扩展 Vitest 用例）
- `internal/webui/dist/`（通过 `go run ./scripts/build-webui.go` 重新生成）

---

## 3. 实现细则与防坑约束

1. **表格结构与防折行布局（`NodeInspectorDrawer.vue`）**：
   - 保留外层 `ref="logViewer"` 与 `data-testid="node-log-viewer"`，确保既有滚动定位与自动吸底逻辑无缝复用；
   - 空状态时渲染单行提示（`No log events yet.`）；
   - 有日志时渲染 `<table class="log-table">`（`table-layout: fixed; width: 100%; border-collapse: collapse;`）：
     - `<colgroup>` 绑定响应式的各列宽度状态（如默认 `prefix: 260px`、`tool: 130px`，`message` 列自适应剩余宽度或显式像素宽度）；
     - `<thead>` 吸顶（`position: sticky; top: 0;`），表头单元格包含列标题与右侧 `.col-resizer` 拖拽手柄（`cursor: col-resize`，`data-testid="log-col-resizer-<col>"`）；
     - `Source / Event` 列与 `Tool` 列单元格设置 `white-space: nowrap; overflow: hidden; text-overflow: ellipsis;`（并保留 `title` 属性以便悬浮查看完整内容），彻底杜绝 `sofa_checkpoint` / `bash` 被强行拆成单字换行；
     - `Message` 列设置 `white-space: pre-wrap; word-break: break-word;`（或 `overflow-wrap: anywhere`），保证长 JSON 载荷与报错栈可读且不撑破横向布局。
2. **列宽手动拖拽调整逻辑**：
   - 监听手柄的 `pointerdown` 事件记录起始 `clientX` 与当前列宽，在 `window` 上注册 `pointermove` / `pointerup`（并在组件 `onUnmounted` 时清理监听防止泄漏）；
   - 按增量 `deltaX` 更新对应列宽并施加最小宽度下限（如 `80px`）；支持双击手柄恢复默认列宽（可选加分项）。

---

## 4. 必测 TDD Red → Green 用例清单

- **`web/src/components/NodeInspectorDrawer.spec.ts`**：
  - 渲染多条含 `prefix`、`toolName`（如 `bash`、`sofa_checkpoint`）与长 JSON `text` 的日志，断言渲染为 `table` 且每条日志对应一个 `tbody tr`，`toolName` 完整落在 `Tool` 单元格内；
  - 模拟表头 `data-testid="log-col-resizer-tool"` 的 `pointerdown` → `pointermove(+60px)` → `pointerup`，断言 `<col>` 宽度样式随拖拽实时增大且受最小列宽保护；
  - 运行 `npm --prefix web run typecheck`、`npm --prefix web test -- --run` 及 `go run ./scripts/build-webui.go` 全部通过。
