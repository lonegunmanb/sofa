# 分片 079b：Web UI 节点 `Diverge` HCL 代码编辑器模态框、CSS 变量双主题层与血缘溯源徽标

## 1. 目标与边界

1. 在 `web/src/api/types.ts` 与 `web/src/api/client.ts` 补齐 `getNodeHCL` 与 `divergeNode` 客户端 SDK，扩展 `RunDetail` / `NodeSummary` 承载分叉血缘（`lineage`）、复用溯源（`reused_from`）与覆盖标记（`overridden`）。
2. 引入按需异步懒加载的 **CodeMirror 6 + `codemirror-lang-hcl`** 代码编辑器组件 `web/src/components/HclCodeEditor.vue` 与**面向 `dark / light` 多主题扩展的样式隔离层 `web/src/lib/hclEditorTheme.ts`**：
   - 支持完整 `.sofa.hcl` 语法高亮（块头、`<<-EOT` 多行文本、`${...}` 字符串插值、`#` 注释）、行号、括号匹配与代码折叠；
   - 基于 CSS 自定义属性（`--cm-*`）与 CodeMirror `Compartment` 动态主题重配机制构建，预置 `dark` 与 `light` 两套语义色板（监听根节点 `data-theme` 或 `theme` prop 变化，调用 `themeCompartment.reconfigure(...)` 零状态丢失即时换肤）；
   - 基于 `@codemirror/autocomplete` 将服务端返回的当前模块可用符号（`sandbox.*`、`harness.*`、`model_provider.*`、`go_tool.*`、`mcp.*`、`self.*`）注册为上下文自动补全源；
   - 基于 `@codemirror/lint` 将后端 `422` 返回的 `diagnostics[{ line, column, summary, detail }]` 精确渲染为对应行列的波浪线与悬浮提示。
3. 新建 `<Teleport to="body">` 全屏级模态框 `web/src/components/NodeDivergeModal.vue` 并接入 `NodeInlinePanel.vue`（「干预 / 决策」标签页新增 `Diverge from Node` 按钮）：
   - 打开时拉取 `GET /api/v1/runs/{run_id}/nodes/{node_id}/hcl` 预填完整可编辑 HCL 块；
   - 提供基线起点切换（`初始基线快照 (BaseSHA)` vs `继承节点最新提交 (--from-head)`，当 `!has_work_head` 时置灰说明）、右侧可用符号速查胶囊（点击可在光标处插入）与「恢复原块」按钮；
   - 以 `override_mode: "replace"` 提交 `POST /api/v1/runs/{run_id}/nodes/{node_id}/diverge`，成功后自动调用 `navigateTo('/runs/' + resp.run_id + '?node=' + encodeURIComponent(nodeAddr))` 跳转至新 Run 并自动居中展开该分叉节点！
4. 在 `RunDetailView.vue` 顶栏展示父 Run 血缘胶囊（点击可跳回 `parent_run_id`），在 `DagCanvas.vue` 节点卡片及 `NodeInlinePanel.vue` 展示 `Reused`（可跳回源 Run 对应节点）与 `Overridden` 徽标。

**前置依赖**：`075d`, `078a`, `078b`, `079`。

---

## 2. 涉及包与文件清单（严格限定 6 个核心前端位置 + 构建产物）

- `web/package.json`（新增 `codemirror`、`@codemirror/{state,view,language,autocomplete,lint}`、`@lezer/highlight`、`codemirror-lang-hcl`）
- `web/src/api/{types.ts,client.ts}`
- `web/src/lib/hclEditorTheme.ts`（新增：CSS 变量语义色板、`Compartment` 动态 `dark/light` 主题工厂与补全/诊断转换纯函数）
- `web/src/components/HclCodeEditor.vue`（新增：CodeMirror 6 封装，通过 `defineAsyncComponent` 懒加载独立 chunk）
- `web/src/components/NodeDivergeModal.vue` & `web/src/components/NodeDivergeModal.spec.ts`（新增）
- `web/src/components/NodeInlinePanel.vue`、`web/src/components/DagCanvas.vue`、`web/src/views/RunDetailView.vue`（挂载入口与血缘徽标）
- `internal/webui/dist/`（通过 `go run ./scripts/build-webui.go` 自动生成）

---

## 3. 保姆级实现细则与防坑约束

### 3.1 `dark / light` 双主题预留架构（`web/src/lib/hclEditorTheme.ts`）

1. **禁止在编辑器扩展中硬编码写死深色 Hex 值**：
   - 在全局样式表中定义两套语义令牌：`:root, [data-theme="dark"] { --cm-bg: ...; --cm-fg: ...; --cm-gutter-bg: ...; --cm-syn-keyword: ...; --cm-syn-string: ...; --cm-syn-comment: ...; --cm-syn-variable: ...; }` 与 `[data-theme="light"] { ... }`；
   - `buildHclThemeExtension(mode: 'dark' | 'light'): Extension` 同时组合 `EditorView.theme({ '&': { backgroundColor: 'var(--cm-bg)', color: 'var(--cm-fg)' }, ... }, { dark: mode === 'dark' })` 与使用 CSS 变量的 `syntaxHighlighting(HighlightStyle.define([...]))`；
   - `HclCodeEditor.vue` 接收可选 `theme?: 'dark' | 'light'`（未传时自动读取 `document.documentElement.dataset.theme === 'light' ? 'light' : 'dark'` 并通过 `MutationObserver` 监听 `data-theme` 属性变化），变化时执行 `view.dispatch({ effects: themeCompartment.reconfigure(buildHclThemeExtension(nextMode)) })`，确保编辑历史与光标位置零丢失。
2. **异步分包与 Vitest `jsdom` 兼容防坑**：
   - 在 `NodeDivergeModal.vue` 中通过 `defineAsyncComponent(() => import('./HclCodeEditor.vue'))` 懒加载编辑器，并在 `vite.config.ts` 的 `manualChunks` 将 `codemirror` 相关包拆入独立 `hcl-editor` chunk，使首屏主包体积零膨胀；
   - 在测试辅助中若 `Range.prototype.getClientRects` 未定义（`jsdom` 环境），提供最小 polyfill 返回空 `DOMRectList`，确保真实挂载 `HclCodeEditor.vue` 在 Vitest 中零报错运行。

### 3.2 `<Teleport to="body">`、符号自动补全与行列号报错定位

1. **必须逃逸画布缩放层与移动端 `100dvh` 键盘适配**：
   - 与 `078a` 全屏终端一致，`NodeDivergeModal.vue` 最外层**必须包裹在 `<Teleport to="body">`** 内，且阻止按键与滚轮事件冒泡到 `DagCanvas.vue`，防止在编辑器内滚轮滚动代码时误缩放底层 DAG 画布！
   - **窄屏触控适配（`< 768px`）**：弹窗切换为 `width: 100vw; height: 100dvh; border-radius: 0` 全屏模态框（适应移动端软键盘弹出后的真实可视高度），并将桌面端右侧的「可用符号速查栏」自动折叠/重排为编辑器正上方的**单行横向可滑动符号胶囊条**（轻点胶囊即调用 CodeMirror `view.dispatch` 在当前光标处插入 `sandbox.*` / `self.*` 等长标识符，大幅降低手机敲 HCL 代码的输入负担）。
2. **上下文感知符号补全**：
   - 将 `available_symbols` 中的 `sandboxes`、`harnesses`、`model_providers`、`tools`、`mcp_tools`、`mcp_resources`、`self_attrs` 扁平化为 `Completion[]`（分别标注 `type: 'variable' | 'property' | 'function'` 与分类 `detail`），当用户输入字母或 `.`（如敲 `sandbox.`、`go_tool.`、`self.`）时即时弹出匹配候选项。
3. **`422` 结构化 `diagnostics` 行列转换**：
   - 当 `divergeNode` 捕获 `ApiError(422)` 且响应 JSON 含 `diagnostics` 数组时：按 `doc.line(clamp(d.line, 1, doc.lines))` 计算精确字符偏移 `{ from: line.from + Math.max(0, (d.column || 1) - 1), to: line.to, severity: 'error', message: d.detail ? d.summary + ': ' + d.detail : d.summary }`，调用 `@codemirror/lint` 的 `setDiagnostics(view.state, cmDiags)` 在代码行内直接标红，并在弹窗顶部横幅展示汇总错误，保留全部编辑内容供用户当场修正。

---

## 4. 必测 TDD Red → Green 用例清单（`web/src/components/NodeDivergeModal.spec.ts`）

1. **预填完整 HCL、`work_head` 开关状态与符号胶囊插入**：
   - 模拟 `getNodeHCL` 返回静态/动态节点的完整 HCL、`has_work_head: true` 与 `available_symbols`，断言编辑器初始文档与返回 HCL 完全一致，切换 `Continue from Node Head` 后提交请求体携带 `base_mode: 'work_head'` 与 `override_mode: 'replace'`；当 `has_work_head: false` 时断言该单选项处于 `disabled` 状态。
2. **`422` 行列号诊断标红与修正后跳转新 Run 聚焦**：
   - 首次点击「Diverge & Launch Run」模拟返回 `422` 附 `diagnostics: [{ line: 3, column: 3, summary: 'cannot modify terminate_tool_id' }]`，断言错误横幅可见、编辑器内存在对应诊断状态且草稿未丢失；
   - 修改编辑器文本后再次提交，模拟返回 `201 { run_id: 'run-div-9', diverged_from_node: 'worker.impl' }`，断言前端路由精确跳转至 `/runs/run-div-9?node=worker.impl`。
3. **`dark / light` 主题动态热切换与血缘/复用徽标渲染**：
   - 切换 `document.documentElement.dataset.theme = 'light'` 再切回 `'dark'`，断言编辑器实例未销毁重建（编辑草稿保留）且主题扩展同步更新；
   - 渲染携带 `lineage` 与 `reused_from` / `overridden` 节点的 `RunDetailView`，断言顶栏父 Run 跳转链接及节点卡片上的 `Reused` / `Overridden` 徽标正确显示。
4. **全仓前端与嵌入式产物校验**：
   - `npm --prefix web run typecheck`、`npm --prefix web test -- --run`、`go run ./scripts/build-webui.go`（确认 `hcl-editor` 独立懒加载 chunk 生成）及 `go test ./... -count=1` 100% 通过。
