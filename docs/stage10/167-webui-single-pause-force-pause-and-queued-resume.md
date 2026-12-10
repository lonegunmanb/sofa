# 分片 167：Web UI `Pause` 与 `Pause Immediate` 按钮及排队恢复提示

> **上位规范**：必须完整通读 [README.md](./README.md) Track B 章节与 [cooperative-pause-design.md](./cooperative-pause-design.md)（D1、D12、§7 遗留决策）。
> **前置依赖**：`166`（REST 已删除 `mode`、支持 `grace_seconds` 与 `immediate`，`resume` 响应带 `queued`）。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. `web/src/api/client.ts`：`pauseRun(runId, options?)`（`options = { graceSeconds?: number; immediate?: boolean }`）与 `resumeRun(runId)` 返回 `{ queued: boolean }`；
  2. `RunsView.vue`、`RunDetailView.vue`：删除 `Pause (Planned)` / `Pause (Immediate)` / `Immediate` 旧按钮，改为两个按钮：**`Pause`**（调用 `pauseRun(runId)`）与 **`Pause Immediate`**（调用 `pauseRun(runId, { immediate: true })`）；run 处于 `PAUSING` 时隐藏 `Pause`，但保留 `Pause Immediate`，用于把进行中的协作式暂停升级为强制；
  3. `PAUSING` 期间点击 `Resume` 时，若响应 `queued == true`，在界面上给出提示 `Resume queued: the run will resume automatically once it is paused`；
  4. 同步嵌入的 `internal/webui/dist`。
- **严禁触碰的禁区**：
  - 严禁修改后端 Go 生产代码；
  - 严禁引入新的 npm 依赖；
  - 严禁手改 `internal/webui/dist/**`（只能由构建产出）；
  - 严禁改 `DagCanvas.vue` 的节点状态样式（节点级 `PAUSED` 样式已存在）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `web/src/api/client.ts` | `pauseRun`（约 L130–135）、`resumeRun`（约 L137） |
| Modify | `web/src/views/RunsView.vue` | import（约 L7）；`quickAction`（约 L78–93）；行内按钮（约 L171–177）；溢出菜单（约 L199–205） |
| Modify | `web/src/views/RunDetailView.vue` | import（约 L16）；`handlePause`（约 L695–703）；两处按钮组（约 L797–800、L830–833）；resume 处理函数 |
| Modify | `web/src/views/RunDetailView.spec.ts`、`web/src/__tests__/node-inspector-artifacts.spec.ts` | `pauseRun: vi.fn()` 等 mock 保持有效，必要时补 `resumeRun` mock |
| Create | `web/src/views/RunsView.spec.ts` | 新增（该文件当前不存在，先 `Get-ChildItem web/src/views -Filter *.spec.ts` 确认；若已存在则追加） |
| Modify | `internal/webui/dist/**` | 仅通过构建产出（§3.5） |

---

## 3. 核心契约与保姆级步骤

### 3.1 `client.ts`（逐字）

```ts
export async function pauseRun(runId: string, options?: { graceSeconds?: number; immediate?: boolean }): Promise<void> {
  const body: Record<string, number | boolean> = {}
  if (options?.graceSeconds !== undefined) {
    body.grace_seconds = options.graceSeconds
  }
  if (options?.immediate !== undefined) {
    body.immediate = options.immediate
  }
  // 沿用现有 apiJSON 的错误处理与 headers（不要自己写 fetch）；URL 编码方式以现有代码为准。
  await apiJSON(`/api/v1/runs/${encodeURIComponent(runId)}/pause`, { method: 'POST', body: JSON.stringify(body) })
}

export async function resumeRun(runId: string): Promise<{ queued: boolean }> {
  const resp = await apiJSON<{ queued?: boolean }>(`/api/v1/runs/${encodeURIComponent(runId)}/resume`, { method: 'POST' })
  return { queued: resp?.queued === true }
}
```

> 注意：`client.ts` 里**没有** `postJSON`，现有请求函数是 `async function apiJSON<T>(path: string, init: RequestInit = {}): Promise<T>`（约 L104）。上面的 `postJSON` 只是示意，实现必须改用 `apiJSON`，写法照抄现有 `pauseRun`/`resumeRun`：`await apiJSON(path, { method: 'POST', body: JSON.stringify(body) })`；`resumeRun` 改为 `return apiJSON<ResumeRunResp>(path, { method: 'POST' })` 并把响应映射成 `{ queued }`。保持原有 URL 拼接方式（原代码是 `${id}`，若原本已 `encodeURIComponent` 则沿用，不要重复编码）。`pauseRun` 不再发送任何 `mode`，也不再有 query string。

### 3.2 `RunsView.vue`

1. `quickAction(runId, action)`（约 L79–94）的 `action` 类型由 `'planned'|'immediate'|'resume'|'delete'` 改为 `'pause'|'pause-immediate'|'resume'|'delete'`；分支：
   - `'pause'` → `await pauseRun(runId)`；
   - `'pause-immediate'` → `await pauseRun(runId, { immediate: true })`；
   - `'resume'` → `const res = await resumeRun(runId)`（**不要解构**，原因同 §3.3），随后 `await loadRuns()`，**最后**再 `if (res?.queued) { noticeMessage.value = 'Resume queued: the run will resume automatically once it is paused' }`；
   - `'delete'` 保持不变。
2. 新增独立的 `noticeMessage` ref 与 `<p v-if="noticeMessage" class="notice-banner">`，理由与样式要求同 §3.3 第 4 点（`loadRuns()` 约 L38 会清 `errorMessage`，WebSocket 刷新 `scheduleLoadRuns` 也会触发）。`quickAction` 开头把 `noticeMessage` 清空。
3. 行内按钮（行循环变量是 `r`，约 L172–178）：**现有按钮没有 `v-if`**。删除 `Immediate`（danger）按钮；`Pause`（class `warn`）加 `v-if="['PENDING', 'RUNNING', 'WAITING_HUMAN'].includes(r.status)"`；新增 `Pause Immediate`（class `danger`，点击 `quickAction(r.run_id, 'pause-immediate')`）加 `v-if="['PENDING', 'RUNNING', 'WAITING_HUMAN', 'PAUSING'].includes(r.status)"`。`Resume`、`Delete` 不加条件、保持不变。
4. 溢出菜单（约 L199–205，容器已有 `v-if="openActionMenu === r.run_id"`，菜单项自身无条件）：删除 `Pause (Planned)` 与 `Pause (Immediate)` 两项，改为 `Pause`（`'pause'`）与 `Pause Immediate`（`'pause-immediate'`），两者的 `v-if` 谓词同上。
5. 状态筛选下拉里的 `PAUSING` / `PAUSED` 选项保持不变。

### 3.3 `RunDetailView.vue`

1. `handlePause(mode)` → `handlePause()` 与 `handlePauseImmediate()`：前者 `await pauseRun(props.runId)`，后者 `await pauseRun(props.runId, { immediate: true })`；错误兜底文案沿用 `'Pause failed'`（两者同一文案）。
2. 两处按钮组（约 L797–800 与 L830–833）：把 `Pause (Planned)` / `Pause (Immediate)` 换成 `Pause` 与 `Pause Immediate`。**现有按钮没有任何 `v-if`**，且外层 `<header class="workspace-bar">` **没有 `v-if="run"`**（`run` 初始为 `null`，所以 L757 写了 `<span v-if="run">`）。必须带 `run &&` 判空守卫，谓词逐字：
   - `Pause`：`v-if="run && ['PENDING', 'RUNNING', 'WAITING_HUMAN'].includes(run.status)"`（`run` 为该组件里持有当前 run 的响应式对象，变量名以代码为准）；
   - `Pause Immediate`：`v-if="run && ['PENDING', 'RUNNING', 'WAITING_HUMAN', 'PAUSING'].includes(run.status)"`。
3. 现有 `handleResume`（约 L706–714）：`const res = await resumeRun(props.runId)`，**必须写成** `if (res?.queued) { noticeMessage.value = 'Resume queued: the run will resume automatically once it is paused' }`（不要解构 `res`：既有 spec 里 `resumeRun: vi.fn()` 默认返回 `undefined`，解构会抛 `TypeError`）。该提示放在 `await loadRun()` **之后**赋值。
4. 新增独立的 `const noticeMessage = ref('')`（**不要**复用 `errorMessage`：`loadRun()` 开头会执行 `errorMessage.value = ''`（约 L265），且每次 WebSocket/路由刷新都会再次调用它，提示会瞬间被抹掉；同时 `errorMessage` 渲染在红色 `.error-banner` 里，不适合信息提示）。在 `errorMessage` 横幅（约 L841）旁新增 `<p v-if="noticeMessage" class="notice-banner">{{ noticeMessage }}</p>`，并给 `.notice-banner` 一个与 `.error-banner` 相近但非红色的样式（沿用同文件/`style.css` 里现有的 CSS 变量，不新增依赖）。`noticeMessage` 在用户下一次点击 `Pause` / `Pause Immediate` / `Resume` 时先清空。

### 3.4 前端 TDD 测试清单（Vitest）

先写测试、`npx vitest run <文件>` 确认失败，再改实现。

**`web/src/views/RunsView.spec.ts`**（风格对齐同目录 `RunDetailView.spec.ts`：`vi.mock('../api/client', ...)`、`mount`）：

| 测试名 | 断言 |
| :--- | :--- |
| `renders Pause and Pause Immediate for a RUNNING run` | 文本包含 `Pause` 与 `Pause Immediate`，**不含** `Planned`、`Pause (Immediate)` |
| `hides Pause but keeps Pause Immediate for a PAUSING run` | 无独立的 `Pause` 按钮，有 `Pause Immediate` |
| `Pause click calls pauseRun without grace` | `pauseRun` 被调用，参数为 `(runId)`（`mock.calls[0]` 长度 1） |
| `Pause Immediate click calls pauseRun with immediate` | `pauseRun` 被调用，参数 `(runId, { immediate: true })` |
| `Resume shows queued notice that survives a reload` | `resumeRun` mock 返回 `{ queued: true }`，`getRuns` 之类列表 API 再被调用一次（模拟 WebSocket 刷新）→ 页面仍显示 `Resume queued: the run will resume automatically once it is paused`，且它**不在** `.error-banner` 里 |
| `Resume with undefined response does not throw` | `resumeRun` 默认 `vi.fn()` 返回 `undefined` → 不出现错误横幅 |
| `Pause buttons are gated by status` | `PAUSED` 与 `SUCCEEDED` 行：没有 `Pause`、没有 `Pause Immediate`；`PENDING`/`WAITING_HUMAN` 行有 `Pause` 与 `Pause Immediate` |

**`web/src/views/RunDetailView.spec.ts`**（追加用例）：`RUNNING` 出现 `Pause` 与 `Pause Immediate`；`PAUSING` 只剩 `Pause Immediate`；`PAUSED`/`SUCCEEDED` 两个按钮都不出现；`handlePauseImmediate` 调用 `pauseRun(runId, { immediate: true })`；`resumeRun` 返回 `{ queued: true }` 时出现提示且**在随后的 `loadRun()` 重新执行后提示仍在**。既有用例全部要通过：既有 spec 里 `resumeRun: vi.fn()` 返回 `undefined`，实现用 `res?.queued` 不会抛错，所以这两个 spec 里的 mock 不需要改（需要断言提示的新用例自己 `mockResolvedValue({ queued: true })`）。

**`web/src/api/client.spec.ts`**（若不存在则新建，使用 `vi.stubGlobal('fetch', ...)`）：

| 测试名 | 断言 |
| :--- | :--- |
| `pauseRun without grace sends an empty body and no query` | 请求 URL 以 `/pause` 结尾、无 `?`，`body === '{}'` |
| `pauseRun with grace sends grace_seconds` | `pauseRun(id, { graceSeconds: 30 })` → `body === '{"grace_seconds":30}'` |
| `pauseRun immediate sends immediate` | `pauseRun(id, { immediate: true })` → `body === '{"immediate":true}'`（漏掉 `immediate` 字段会让 `Pause Immediate` 按钮退化成普通 Pause） |
| `resumeRun maps queued` | 响应 `{"queued":true}` → 返回 `{queued:true}`；缺省 → `{queued:false}` |

### 3.5 构建与嵌入产物同步

1. `cd web; npm run lint`（若 `package.json` 没有 `lint` 脚本则跳过）；`npx vitest run`（全量）。
2. 先执行 `Select-String -Path web/vite.config.ts -Pattern 'outDir'` 确认构建输出目录是 `../internal/webui/dist`；然后 `npm run build`。
3. 参考提交 `df5c5c6`（`chore(webui,planner): sync embedded dist ...`）：构建会替换 `internal/webui/dist/assets/*` 与 `index.html`，旧的带哈希文件被删除、新的被添加，**把这些变更一起提交**。
4. 在仓库根目录运行 `go test ./internal/webui/... -count=1`（若该包有测试）确认嵌入有效。

### 3.6 验证与提交

```powershell
cd web; npx vitest run; npm run build; cd ..
gofmt -l internal
go vet ./...
go test ./... -count=1
Select-String -Path web\src -Recurse -Pattern "Pause \(Planned\)|Pause \(Immediate\)|'planned'|\?mode=" -Include *.vue,*.ts
git diff --name-only HEAD | Select-String -Pattern 'contracts/actors|internal/actor/gen/(merge|registry)|verification/tla|wontonsched'
```

倒数第二条（残留检查）必须无输出；最后一条默认预期无输出；若有输出，按 [设计文档 §6.1](./cooperative-pause-design.md) 评估处理（允许修改，但须重跑 TLC 并单独成片）。全绿后原子 `git commit` & `git push`（包含 `internal/webui/dist/**`），`git status` 必须干净。至此 Track B 全部完成，请在 PR/提交说明里附上端到端手工验收（可选）：启动 `sofa server --dev`，用 `examples/` 中一个多节点示例启动 run，点击 `Pause`，确认 run 经 `PAUSING` 进入 `PAUSED`，再点 `Resume` 继续。
