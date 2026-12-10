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
  // 以该文件现有 POST 辅助函数的写法为准（沿用它的错误处理与 headers），不要自己写 fetch。
  await postJSON(`/api/v1/runs/${encodeURIComponent(runId)}/pause`, body)
}

export async function resumeRun(runId: string): Promise<{ queued: boolean }> {
  const resp = await postJSON<{ queued?: boolean }>(`/api/v1/runs/${encodeURIComponent(runId)}/resume`)
  return { queued: resp?.queued === true }
}
```

> `postJSON` 仅为示意：必须使用 `client.ts` 里现有 `pauseRun`/`resumeRun` 当前使用的请求函数及其泛型写法，保持原有 URL 编码方式（原代码是 `${id}`；若原代码已做编码则沿用原做法，**不要**引入重复编码）。`pauseRun` 不再发送任何 `mode`，也不再有 query string。

### 3.2 `RunsView.vue`

1. `quickAction(runId, action)` 的 `action` 类型由 `'planned'|'immediate'|'resume'|'delete'` 改为 `'pause'|'pause-immediate'|'resume'|'delete'`；分支：
   - `'pause'` → `await pauseRun(runId)`；
   - `'pause-immediate'` → `await pauseRun(runId, { immediate: true })`；
   - `'resume'` → `const { queued } = await resumeRun(runId)`，若 `queued` 为真，用该文件现有的提示机制（错误/信息条或 toast，**沿用现有的**，不要新建组件）显示 `Resume queued: the run will resume automatically once it is paused`；
   - `'delete'` 保持不变。
2. 行内按钮：删除 `Immediate`（danger）按钮，保留 `Pause`（class `warn`）；`Pause` 在 run 状态为 `RUNNING`（以及原有显示条件）时显示，**`PAUSING` / `PAUSED` 时不显示**（沿用该处现有条件的写法，在其基础上排除 `PAUSING`）。
3. 新增 `Pause Immediate`（class `danger`）：显示条件为原 `Pause` 按钮的显示条件**或**状态为 `PAUSING`；点击调用 `quickAction(run.run_id, 'pause-immediate')`。
4. 溢出菜单：删除 `Pause (Planned)` 与 `Pause (Immediate)` 两项，改为单项 `Pause`（`'pause'`）；再加一项 `Pause Immediate`（`'pause-immediate'`），显示条件同上。
5. 状态筛选下拉里的 `PAUSING` / `PAUSED` 选项保持不变。

### 3.3 `RunDetailView.vue`

1. `handlePause(mode)` → `handlePause()` 与 `handlePauseImmediate()`：前者 `await pauseRun(props.runId)`，后者 `await pauseRun(props.runId, { immediate: true })`；错误兜底文案沿用 `'Pause failed'`（两者同一文案）。
2. 两处按钮组（约 L797–800 与 L830–833）：把 `Pause (Planned)` / `Pause (Immediate)` 换成单一 `Pause`；并新增 `Pause Immediate`。显示条件沿用原按钮的 `v-if`：`Pause` 在其上排除 `PAUSING`；`Pause Immediate` 在原条件之外再允许 `PAUSING`。
3. 现有 resume 处理函数：读取 `resumeRun` 的返回值，`queued` 为真时显示 §3.2 同一条提示文案（沿用本组件现有的提示/错误状态变量）。

### 3.4 前端 TDD 测试清单（Vitest）

先写测试、`npx vitest run <文件>` 确认失败，再改实现。

**`web/src/views/RunsView.spec.ts`**（风格对齐同目录 `RunDetailView.spec.ts`：`vi.mock('../api/client', ...)`、`mount`）：

| 测试名 | 断言 |
| :--- | :--- |
| `renders Pause and Pause Immediate for a RUNNING run` | 文本包含 `Pause` 与 `Pause Immediate`，**不含** `Planned`、`Pause (Immediate)` |
| `hides Pause but keeps Pause Immediate for a PAUSING run` | 无独立的 `Pause` 按钮，有 `Pause Immediate` |
| `Pause click calls pauseRun without grace` | `pauseRun` 被调用，参数为 `(runId)`（`mock.calls[0]` 长度 1） |
| `Pause Immediate click calls pauseRun with immediate` | `pauseRun` 被调用，参数 `(runId, { immediate: true })` |
| `Resume shows queued notice` | `resumeRun` mock 返回 `{ queued: true }` → 页面出现 `Resume queued: the run will resume automatically once it is paused` |

**`web/src/views/RunDetailView.spec.ts`**（追加用例）：同样三类断言：`RUNNING` 出现 `Pause` 与 `Pause Immediate`、`PAUSING` 只剩 `Pause Immediate`、`handlePauseImmediate` 调用 `pauseRun(runId, { immediate: true })`；并保证既有用例全部通过（`pauseRun: vi.fn()` 的 mock 不变）。

**`web/src/api/client.spec.ts`**（若不存在则新建，使用 `vi.stubGlobal('fetch', ...)`）：

| 测试名 | 断言 |
| :--- | :--- |
| `pauseRun without grace sends an empty body and no query` | 请求 URL 以 `/pause` 结尾、无 `?`，`body === '{}'` |
| `pauseRun with grace sends grace_seconds` | `pauseRun(id, { graceSeconds: 30 })` → `body === '{"grace_seconds":30}'` |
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
Select-String -Path web\src -Recurse -Pattern "Pause \(Planned\)|Pause \(Immediate\)|'planned'|'immediate'" -Include *.vue,*.ts
git diff --name-only HEAD | Select-String -Pattern 'contracts/actors|internal/actor/gen/(merge|registry)|verification/tla|wontonsched'
```

倒数第二条（残留检查）必须无输出；最后一条默认预期无输出；若有输出，按 [设计文档 §6.1](./cooperative-pause-design.md) 评估处理（允许修改，但须重跑 TLC 并单独成片）。全绿后原子 `git commit` & `git push`（包含 `internal/webui/dist/**`），`git status` 必须干净。至此 Track B 全部完成，请在 PR/提交说明里附上端到端手工验收（可选）：启动 `sofa server --dev`，用 `examples/` 中一个多节点示例启动 run，点击 `Pause`，确认 run 经 `PAUSING` 进入 `PAUSED`，再点 `Resume` 继续。
