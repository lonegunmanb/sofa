# 分片 151：Vue 3 Web UI `WorkersView` 污点徽标展示、筛选与内联增删管理面板

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [worker-taints-tolerations-and-lifecycle-events-design.md](./worker-taints-tolerations-and-lifecycle-events-design.md) §2.6。
> **前置依赖**：`148`（`GET /api/v1/workers` 返回 `taints` & `last_rejections.tainted`，以及 `PUT` / `PATCH /api/v1/workers/{process_id}/taints` 写接口）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：**仅在 `web/` 前端目录内修改 4 个文件**，在 `Workers` 控制台视图交付直观、防误触的 Worker 污点观测、筛选与内联增删能力：
  1. **TypeScript API 契约与客户端方法（`web/src/api/{types,client}.ts`）**：
     - `WorkerView` 新增 `taints?: string[]`；`PlacementRejectionsView` 新增 `tainted?: number`；
     - 新增 `WorkerTaintsResponse`、`patchWorkerTaints(processId, { add?, remove? })` 与 `putWorkerTaints(processId, taints)`；
  2. **Worker 卡片污点胶囊与内联编辑器（`web/src/views/WorkersView.vue`）**：
     - 使用独立的 `.taint-pill` CSS 类名（**严禁**复用 `.runtime-pill`，以免污染既有运行时胶囊测试选择器！）在每张 Worker 卡片渲染 `data-testid="worker-taints"` 区域：
       - 无污点时显示柔和态 `Untainted` 提示及 `+ Taint` 按钮（`data-testid="open-add-taint"`）；
       - 有污点时渲染琥珀色警示胶囊（如 `upgrading`），且当 `worker.resources.active_slots === 0 && worker.status !== 'DEAD'` 时额外展示绿色/青色就绪徽标 `Drained`（`data-testid="worker-drained-badge"`），当 `active_slots > 0` 时展示 `Draining (N active)`，让运维一眼看清哪台被封锁机器已安全排干可下线！
     - **内联增删交互（仅对 `worker.status !== 'DEAD'` 启用；`DEAD` 机器仅只读展示历史污点，不渲染增删按钮）**：
       - 点击单个污点胶囊上的 `×`（`data-testid="remove-taint-<token>"`）调用 `patchWorkerTaints(id, { remove: [token] })` 并立即刷新列表；
       - 点击 `+ Taint` 展开轻量内联输入框（`data-testid="add-taint-input"`，支持逗号一次输入多个污点、`Enter` 提交、`Escape` 取消），前端按 `^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$` 做即时校验，提交调用 `patchWorkerTaints(id, { add: tokens })` 并立即刷新；
       - 当污点数 `>= 2`（或 `>= 1`）时提供 `Clear Taints`（`data-testid="clear-worker-taints"`）按钮调用 `putWorkerTaints(id, [])` 一键清空；
       - 操作期间禁用当前卡片污点按钮防连击，失败时在卡片局部或顶部横幅展示可读错误信息；
  3. **顶部污点筛选与阻塞漏斗联动（`web/src/views/WorkersView.vue`）**：
     - 顶部工具栏新增污点状态下拉/切换筛选器 `data-testid="taint-filter"`（选项：`''` 全部、`'tainted'` 仅含污点、`'untainted'` 仅无污点、`'drained'` 已打污点且 0 任务排空），且顶部关键字搜索框支持按任意污点名检索；
     - 顶部 `Pending Queue` 拒绝漏斗汇总与单条排队项详情同步展示 `Tainted` 阻塞计数。
- **严禁触碰的禁区**：
  - **严禁**在本分片修改任何 `.go` 后端文件（严格遵守单切片不混改 Go 与 Vue 铁律）！
  - **严禁**给污点或排干徽标使用 `.runtime-pill` 类名（保护 `WorkersView.spec.ts` 既有断言；若与分片 `142` 的 `.virt-pill` 共存，二者各自使用独立 `data-testid` 与类名，零冲突）。

---

## 2. 精确修改文件清单（共 4 个前端文件）

| 操作 | 相对路径 | 修改要点 |
| :---: | :--- | :--- |
| Modify | `web/src/api/types.ts` | `WorkerView.taints?: string[]`、`PlacementRejectionsView.tainted?: number`、`WorkerTaintsResponse` |
| Modify | `web/src/api/client.ts` | 新增 `patchWorkerTaints` 与 `putWorkerTaints` |
| Modify | `web/src/views/WorkersView.vue` | 污点胶囊渲染、`Drained` / `Draining` 状态提示、内联 `+ Taint` / `×` / `Clear Taints` 交互、`taint-filter` 筛选、关键字匹配与 `Pending Queue` `Tainted` 漏斗展示（兼容亮/暗双主题 CSS 变量） |
| Modify | `web/src/views/WorkersView.spec.ts` | 新增污点渲染、排干徽标、内联增删/清空 API 调用、非法污点名拦截、`DEAD` 节点只读禁用及 `taint-filter` 过滤 Vitest 单测 |

---

## 3. 保姆级 TDD 执行步骤

### Step 1（Red）：先在 `web/src/views/WorkersView.spec.ts` 编写失败 Vitest 单测

新增以下测试套件：
1. `renders worker taints, Draining vs Drained badge, and read-only DEAD taints`：
   - `w-draining`（`status: 'HEALTHY'`, `taints: ['upgrading']`, `active_slots: 2`）→ 渲染 `upgrading` 胶囊且显示 `Draining`；
   - `w-drained`（`status: 'HEALTHY'`, `taints: ['upgrading']`, `active_slots: 0`）→ 渲染 `upgrading` 胶囊且 `[data-testid="worker-drained-badge"]` 文本为 `'Drained'`；
   - `w-dead`（`status: 'DEAD'`, `taints: ['upgrading']`）→ 渲染只读污点胶囊，不存在 `[data-testid="open-add-taint"]` 或移除按钮。
2. `adds, removes, validates, and clears taints via REST client`：
   - 点击 `open-add-taint` 输入 `'bad taint!'` 提交 → 不发网络请求并展示格式校验错误；
   - 输入 `'upgrading, canary'` 提交 → 断言 `patchWorkerTaints` 被以 `('gpu-1', { add: ['canary', 'upgrading'] })` 调用并触发 `listWorkers` 刷新；
   - 点击 `[data-testid="remove-taint-canary"]` → 断言 `patchWorkerTaints('gpu-1', { remove: ['canary'] })`；
   - 点击 `[data-testid="clear-worker-taints"]` → 断言 `putWorkerTaints('gpu-1', [])`。
3. `filters fleet by taint status (tainted / untainted / drained) and displays tainted rejection funnel`：
   - 切换 `[data-testid="taint-filter"]` 至 `'tainted'`、`'untainted'`、`'drained'` 依次验证可见卡片集合；
   - 验证 `PendingClaims` 漏斗准确渲染 `tainted` 拒绝数。

运行红灯验证：
```powershell
npm --prefix web test -- --run src/views/WorkersView.spec.ts
```

---

### Step 2（Green）& Step 3（Verify）：实现前端类型、API 与组件并运行全量前端门禁

```powershell
npm --prefix web test -- --run
npm --prefix web run build
```
