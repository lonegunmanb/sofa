# 分片 079：右侧 `Input Variables | Run Outputs` 双标签抽屉、零线索遮盖与一键 `fork` 闭环

## 1. 目标与边界

1. 在 `web/src/api/types.ts` 与 `web/src/api/client.ts` 补齐输入变量与改参派生客户端 SDK（`getRunVars`、`listVars`、`upsertVars`、`deleteVar`、`forkRun`）。
2. 新建 `web/src/components/RunSideDrawer.vue` 并接入 `web/src/views/RunDetailView.vue`，实现方案 A 的**右侧可折叠双标签抽屉（`Input Variables | Run Outputs`）**：
   - **Tab 1「Input Variables」**：按 `GET /api/v1/runs/{run_id}/vars` 自动渲染 `string` / `number` / `bool` / `complex(JSON)` 类型化控件，支持作用域选择（`namespace` / `global` / `none`）、关键字过滤、「仅敏感」筛选、「+ 新增」自定义变量、「预览脱敏 JSON」（敏感项固定输出 `"<sensitive>"`）、「保存变量集」以及「保存并用此参数发起新 Run」（调用 `POST /api/v1/runs/{run_id}/fork` 成功后自动 `navigateTo('/runs/' + resp.run_id)`）；
   - **零线索敏感遮盖红线**：凡 `sensitive === true` 的变量，在非编辑锁定态统一渲染固定占位符 `••••••••••••` 与 `已设置 · 只写保护`（或 `未设置 · 只写保护`），绝不在 DOM 属性或状态中保留已保存密文；仅在用户点击「重新设置」输入未保存草稿期间提供 `password/text` 临时核对开关，一旦点击保存或发起新 Run 立即销毁草稿内存并切回锁定态；
   - **Tab 2「Run Outputs」**：通过 `v-show` 保活渲染流水线 `Outputs` 表格与 `Reveal Sensitive` / `Mask Sensitive` 切换按钮。
3. 同步在 `web/src/views/SettingsView.vue` 提供可选的 `Global / Namespace` 级已存 `Input Variables` 查看与删除管理卡片（或在抽屉内直接支持删除自定义项），并运行 `go run ./scripts/build-webui.go` 重新生成嵌入式前端静态产物 `internal/webui/dist/`。

**前置依赖**：`075`, `078b`。

---

## 2. 涉及包与文件清单（严格限定 4 个核心前端文件 + 构建产物）

- `web/src/api/types.ts`
- `web/src/api/client.ts`
- `web/src/components/RunSideDrawer.vue`（新增）
- `web/src/components/RunSideDrawer.spec.ts`（新增）
- `web/src/views/RunDetailView.vue`（挂载 `RunSideDrawer` 并移除不再使用的旧版 `DagGraph.vue` / `NodeInspectorDrawer.vue` 死引用）
- `internal/webui/dist/`（通过 `go run ./scripts/build-webui.go` 自动生成）

---

## 3. 保姆级实现细则与防坑约束

### 3.1 前端 API 类型与请求封装（`web/src/api/types.ts` & `client.ts`）

```ts
export type VariableUIKind = 'string' | 'number' | 'bool' | 'complex'
export type VarScope = 'global' | 'namespace' | 'run'
export type PersistScope = 'none' | 'namespace' | 'global'

export interface RunVariableItemView {
  name: string
  kind: VariableUIKind
  type_expr: string
  description?: string
  sensitive: boolean
  nullable: boolean
  has_default: boolean
  is_custom?: boolean
  is_set: boolean
  source_scope: string
  value?: unknown // NEVER present when sensitive === true
}

export interface RunVariablesResponse {
  run_id: string
  namespace: string
  vars: RunVariableItemView[]
}

export interface VarUpsertEntry {
  name: string
  value: unknown
  sensitive: boolean
}

export interface ForkRunPayload {
  namespace?: string
  persist_scope?: PersistScope
  vars?: Record<string, unknown>
  new_custom?: VarUpsertEntry[]
}

export interface ForkRunResponse {
  run_id: string
  namespace: string
  status: RunStatus
  plan_sha256: string
}
```

- `client.ts` 方法：
  - `getRunVars(runId: string): Promise<RunVariablesResponse>` -> `GET /api/v1/runs/${encodeURIComponent(runId)}/vars`
  - `upsertVars(scope: VarScope, entries: VarUpsertEntry[], opts?: { namespace?: string; runId?: string }): Promise<void>` -> `PUT /api/v1/vars`
  - `deleteVar(name: string, scope: VarScope, opts?: { namespace?: string; runId?: string }): Promise<void>` -> `DELETE /api/v1/vars/${encodeURIComponent(name)}?...`
  - `forkRun(runId: string, payload: ForkRunPayload): Promise<ForkRunResponse>` -> `POST /api/v1/runs/${encodeURIComponent(runId)}/fork`

### 3.2 `RunSideDrawer.vue` 交互、按需懒加载与防坑细则

1. **双标签 `v-show` 保活与首屏零额外请求铁律（防首屏抢占后端 I/O）**：
   - 顶部标签切换按钮：`data-testid="drawer-tab-outputs"` 与 `data-testid="drawer-tab-vars"`；
   - **首屏性能红线**：在 `RunDetailView.vue` 中挂载 `RunSideDrawer.vue` 时，默认收起抽屉（或默认激活无需额外网络请求的 **`Run Outputs`** 标签页），**严禁在进入 `/runs/:runId` 首屏 `onMounted` 时无条件立即请求 `GET /api/v1/runs/{run_id}/vars`**！仅当抽屉处于展开态且用户激活了 `Input Variables` 标签页（或在单独挂载 `RunSideDrawer` 组件测试且 `initialTab === 'vars'` 时）才首次调用 `getRunVars(runId)`，并在同一 `runId` 下缓存已加载列表直至用户点击还原/保存，确保打开 `/runs/:runId` 首屏仅发 **1 次** `GET /api/v1/runs/{run_id}`！
   - 两个面板及抽屉主体使用 `v-show` 控制显隐，使 `Run Outputs` 内的 `Reveal Sensitive` / `Mask Sensitive` 按钮始终存在于 DOM 中，确保 `run-dag-ws.spec.ts` 原有测试无感全绿；
   - **窄屏全屏覆盖模式（`< 768px` 防挤压画布）**：桌面端抽屉展开时停靠在工作台右侧（宽 `380px`～`420px`）；在 `@media (max-width: 767px)` 下，展开态切换为 `position: fixed; inset: 0; width: 100vw; height: 100dvh; z-index: 45` 全屏覆盖层（顶部带显眼的 `← 返回画布` 关闭按钮，底部操作栏预留 `padding-bottom: calc(0.75rem + env(safe-area-inset-bottom, 0px))`），绝不将手机竖屏画布挤成一条窄缝。
2. **四类类型化控件与本地校验**：
   - `kind === 'bool'`：拨动开关按钮（`true` / `false`）；
   - `kind === 'number'`：`<input type="number" step="any" />`，提交前用 `Number(raw)` 校验 `Number.isFinite`，非法数值在抽屉顶部横幅提示而不发脏请求；
   - `kind === 'string'`：`<input type="text" />`；
   - `kind === 'complex'`：多行 `<textarea class="mono" rows="3">` 编辑格式化 JSON，提交前执行 `JSON.parse` 语法预检并给出精确行内报错提示。
3. **`sensitive === true` 零线索状态机（重中之重）**：
   - 每个敏感变量维护独立本地草稿状态 `{ editing: boolean; draft: string; revealDraft: boolean }`，初始 `{ editing: !item.is_set, draft: '', revealDraft: false }`；
   - 当 `!editing && item.is_set` 时：渲染锁图标 + `<span data-testid="masked-secret-placeholder">••••••••••••</span>` + `已设置 · 只写保护` + 「重新设置」按钮（`data-testid="btn-edit-secret-<name>"`）；**此时 DOM 中没有任何 `<input>` 持有密文**；
   - 点击「重新设置」进入 `editing = true`：渲染 `<input :type="revealDraft ? 'text' : 'password'" autocomplete="off" />` + 临时眼睛切换按钮 + 「取消」按钮（点取消立即清空 `draft = ''`、`revealDraft = false`、`editing = false`）；
   - **未改动的已存敏感变量不重复提交空串**：若某个已设置敏感变量处于 `!editing`（用户未点重新设置）或 `draft === ''`，在调用 `upsertVars` 或 `forkRun` 时**不要**将其放入覆盖字典 `vars` 中，交由服务端自动沿用 `ConfigActor` / 原 Run 已存密文！
   - **保存即焚**：一旦 `upsertVars` 或 `forkRun` 请求成功返回，立即在前端遍历所有敏感项执行 `draft = ''`、`revealDraft = false`、`editing = false`，确保输入框明文从内存与 DOM 中彻底清除；
   - **HTTP `422` 友好回显**：若 `forkRun` 因 `golden` `validation` 断言不通过返回 `ApiError(422, msg)`，在抽屉错误横幅（`data-testid="vars-error-banner"`）原样高亮展示 `msg`，且保留用户当前表单输入以便修正重试。

---

## 4. 必测 TDD Red → Green 用例清单（`web/src/components/RunSideDrawer.spec.ts`）

1. **类型化控件自动推导、首屏按需懒加载与双标签切换**：
   - 挂载 `RunDetailView` 首屏默认展示 `Run Outputs`（或收起抽屉），断言初始 `onMounted` **未发起 `GET /api/v1/runs/{id}/vars` 请求**；点击切换至 `Input Variables` 标签后才首次请求并缓存结果；
   - 喂入含 `string`、`number`、`bool`、`complex` 与 `sensitive` 变量的 `RunVariablesResponse` 以及 `Run Outputs`，断言四类控件正确渲染，切换回 `Run Outputs` 标签可正常触发 `toggle-sensitive`。
2. **敏感变量零线索遮盖与保存即焚红线验证**：
   - 断言初始 `is_set: true, sensitive: true` 的 `work_api_key` 仅渲染固定 `••••••••••••`，不含任何明文；
   - 点击 `data-testid="btn-edit-secret-work_api_key"` 输入 `"sk-new-secret-999"`，点临时眼睛验证可切换 `text`/`password`，再点击「保存变量集」；
   - 断言 `PUT /api/v1/vars` 收到 `"sk-new-secret-999"`，且保存完成后组件整个 `wrapper.html()` 中**不再出现 `"sk-new-secret-999"`**，重新回到只写锁定占位态。
3. **脱敏 JSON 预览与一键 `fork` 跳转 / `422` 校验拦截**：
   - 点击「预览脱敏 JSON」，断言模态框内 `work_api_key` 的值精确为 `"<sensitive>"`；
   - 模拟 `POST /api/v1/runs/run-1/fork` 先返回 `422`（`parallelism must be >= 1`），断言错误横幅展示该消息；修正为 `parallelism = 8` 再次点击「保存并用此参数发起新 Run」，模拟返回 `201 { run_id: "run-forked-2" }`，断言未改动的敏感变量未被空串覆盖，且路由自动跳转至 `/runs/run-forked-2`。
4. **全仓构建与收口验证**：
   - `npm --prefix web run typecheck`、`npm --prefix web test -- --run`、`go run ./scripts/build-webui.go` 与 `go test ./... -count=1` 全部通过。
