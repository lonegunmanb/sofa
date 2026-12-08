# 分片 142：Web UI `WorkersView` 支持运行时能力列表与嵌套虚拟化徽标/筛选（Vue 3 + Vitest）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [multi-runtime-sandbox-and-nested-virt-scheduling-design.md](./multi-runtime-sandbox-and-nested-virt-scheduling-design.md) §1、§3、§5。
> **前置依赖**：`141`（`GET /api/v1/workers` 返回 `supported_runtimes`、`nested_virt` 与 `attributes["cpu.nested_virt"]`）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：**仅在 `web/` 前端目录内修改 3 个文件**，让用户在 Web 控制台 `Workers` 页面能够直观看到并筛选每台 Worker 支持的沙箱 `runtime`（含 `podman`、`docker`、`nerdctl`、`katacontainer`、`gvisor`、`host-sandbox`）与嵌套虚拟化支持状态（`Nested Virt: On` / `Nested Virt: Off`）：
  1. 在 `web/src/api/types.ts` 的 `WorkerView` 接口补充 `supported_runtimes?: string[]` 与 `nested_virt?: boolean`；
  2. 在 `web/src/views/WorkersView.vue`：
     - 优先消费后端结构化 `worker.supported_runtimes`（只要 `Array.isArray(worker.supported_runtimes)` 为 `true` 即直接信任该数组——包括明确返回空数组 `[]` 的场景绝不误回退到旧 `worker.attributes.runtime`！仅在 `supported_runtimes` 未定义时平滑回退 `worker.attributes.runtime`，并保持与 `allow_host_sandbox` → `'host-sandbox'` 胶囊的去重兼容，**绝对不破坏**既有 `.runtime-pill` 测试契约！）；
     - 在每张 Worker 卡片的能力区渲染独立的嵌套虚拟化状态胶囊 `data-testid="nested-virt-badge"`（`Nested Virt: On` / `Nested Virt: Off`）；
     - 在顶部筛选栏新增 `Nested Virt Only` 开关（`data-testid="nested-virt-filter"`），并支持通过搜索框检索 `katacontainer`、`gvisor`、`nested-virt` 等关键字；
  3. 在 `web/src/views/WorkersView.spec.ts` 按 TDD 先红后绿补齐完整组件单测。
- **严禁触碰的禁区**：
  - **严禁**在本分片修改任何 `.go` 后端文件！
  - **严禁**给嵌套虚拟化徽标加上 `.runtime-pill` CSS 类名（因为既有单测 `WorkersView.spec.ts:305` 通过 `findAll('.runtime-pill')` 精确断言运行时胶囊列表为 `['docker', 'podman', 'host-sandbox']`；嵌套虚拟化徽标必须使用独立的 `.virt-pill` 类名！）。

---

## 2. 精确修改文件清单（共 3 个前端文件）

| 操作 | 相对路径 | 修改要点 |
| :---: | :--- | :--- |
| Modify | `web/src/api/types.ts` | `WorkerView` 新增 `supported_runtimes?: string[]` 与 `nested_virt?: boolean` |
| Modify | `web/src/views/WorkersView.vue` | `runtimeTokens` 兼容 `supported_runtimes`、`supportsNestedVirt`、`nestedVirtOnly` 筛选器、`data-testid="nested-virt-badge"` 徽标与亮暗主题 CSS |
| Modify | `web/src/views/WorkersView.spec.ts` | 新增 `supported_runtimes`（含 `katacontainer`/`gvisor`）、`nested-virt-badge` 渲染、`nested-virt-filter` 过滤与关键字检索测试 |

---

## 3. 手把手保姆级执行步骤（严格按 Step 1 → Step 5 顺序执行）

### Step 1（Red）：先在 `web/src/views/WorkersView.spec.ts` 编写失败的 Vitest 单测

打开 `web/src/views/WorkersView.spec.ts`，新增以下 `it(...)` 测试块：
1. `it('renders supported_runtimes (including katacontainer & gvisor) and nested virtualization badge', ...)`：
   - 令返回夹具中包含两台 Worker：
     - `kata-1`：`allow_host_sandbox: false`，`supported_runtimes: ['gvisor', 'katacontainer', 'nerdctl']`，`nested_virt: true`；
     - `cpu-1`：`allow_host_sandbox: true`，`supported_runtimes: ['docker', 'host', 'podman']`，`nested_virt: false`；
   - 断言 `card(wrapper, 'kata-1').get('[data-testid="runtime-pills"]').findAll('.runtime-pill').map(p => p.text())` 精确等于 `['gvisor', 'katacontainer', 'nerdctl']`；
   - 断言 `card(wrapper, 'cpu-1').get('[data-testid="runtime-pills"]').findAll('.runtime-pill').map(p => p.text())` 精确等于 `['docker', 'podman', 'host-sandbox']`（注意：`'host'` 被归一化为末尾的 `'host-sandbox'`，绝不重复出现 `'host'` 和 `'host-sandbox'`！）；
   - 断言 `card(wrapper, 'kata-1').get('[data-testid="nested-virt-badge"]').text()` 为 `'Nested Virt: On'` 且包含 class `'is-enabled'`；
   - 断言 `card(wrapper, 'cpu-1').get('[data-testid="nested-virt-badge"]').text()` 为 `'Nested Virt: Off'` 且包含 class `'is-disabled'`；
   - 补充空数组保真断言：当某台 Worker 返回 `supported_runtimes: []`、`allow_host_sandbox: false`（即使旧 `attributes: { runtime: 'podman' }` 残留）时，`.runtime-pill` 数量必须为 `0`（绝不误回退解析旧 `attributes.runtime`）。
2. `it('filters workers by Nested Virt Only toggle and runtime dropdown for katacontainer', ...)`：
   - 勾选 `[data-testid="nested-virt-filter"]`：断言仅 `kata-1` 可见，`cpu-1` 隐藏；
   - 取消勾选后，在 `[data-testid="runtime-filter"]` 选择 `'katacontainer'`：断言仅 `kata-1` 可见；
   - 清空下拉框，在 `[data-testid="keyword-filter"]` 输入 `'nested-virt'`：断言仅 `nested_virt: true` 的 `kata-1` 可见！

运行红灯验证命令：
```powershell
npm --prefix web test -- --run src/views/WorkersView.spec.ts
```
确认新增测试因找不到 `[data-testid="nested-virt-badge"]` 与 `[data-testid="nested-virt-filter"]` 而失败（Red 达成）。

---

### Step 2（Green）：修改 `web/src/api/types.ts`

打开 `web/src/api/types.ts` 第 `785-795` 行，更新 `WorkerView`（保持可选 `?` 以兼容所有未填新字段的旧测试夹具）：

```ts
export interface WorkerView {
  process_id: string
  app_id?: string
  status: WorkerStatus
  allow_host_sandbox: boolean
  supported_runtimes?: string[]
  nested_virt?: boolean
  attributes?: Record<string, string>
  resources: ResourceView
  active_leases: LeaseView[]
  devices: DeviceView[]
  reserved_for_drain?: ReservedForDrainView
}
```

---

### Step 3（Green）：修改 `web/src/views/WorkersView.vue`

1. **响应式状态**（第 `19` 行 `const runtimeFilter = ref('')` 下方）：
   ```ts
   const nestedVirtOnly = ref(false)
   ```
2. **更新 `runtimeTokens`、`runtimePills` 与新增 `supportsNestedVirt`**（替换原第 `158-173` 行）：
   ```ts
   function runtimeTokens(worker: WorkerView): string[] {
     const source = Array.isArray(worker.supported_runtimes)
       ? worker.supported_runtimes
       : stringAttr(worker, 'runtime').split(/[,;]/)
     const tokens = source
       .map((token) => token.trim())
       .filter((token) => Boolean(token) && !(worker.allow_host_sandbox && token === 'host'))
     return Array.from(new Set(tokens)).sort()
   }

   function runtimePills(worker: WorkerView): string[] {
     const pills = runtimeTokens(worker)
     if (worker.allow_host_sandbox && !pills.includes('host-sandbox')) {
       pills.push('host-sandbox')
     }
     return pills
   }

   function supportsNestedVirt(worker: WorkerView): boolean {
     if (typeof worker.nested_virt === 'boolean') {
       return worker.nested_virt
     }
     return stringAttr(worker, 'cpu.nested_virt').trim().toLowerCase() === 'true'
   }
   ```
3. **更新 `visibleWorkers` 过滤与关键字匹配**（原第 `196-221` 行）：
   - 在 `if (runtime && !runtimePills(worker).includes(runtime))` 紧后方增加：
     ```ts
     if (nestedVirtOnly.value && !supportsNestedVirt(worker)) {
       return false
     }
     ```
   - 在 `haystack` 数组中补充：
     ```ts
     ...runtimePills(worker),
     supportsNestedVirt(worker) ? 'nested-virt nested_virt cpu.nested_virt' : '',
     ```
4. **模板更新 1 — 顶部 `.workers-controls`**（原第 `445` 行 `Include Dead` 旁新增）：
   ```html
   <label class="control toggle">
     <input v-model="nestedVirtOnly" type="checkbox" data-testid="nested-virt-filter" />
     <span>Nested Virt Only</span>
   </label>
   ```
5. **模板更新 2 — 卡片 `.capabilities`**（原第 `542-553` 行）：
   ```html
   <div class="capabilities">
     <div class="pill-row" data-testid="runtime-pills">
       <span v-for="pill in runtimePills(worker)" :key="pill" class="pill runtime-pill">{{
         pill
       }}</span>
       <span
         data-testid="nested-virt-badge"
         class="pill virt-pill"
         :class="supportsNestedVirt(worker) ? 'is-enabled' : 'is-disabled'"
       >
         {{ supportsNestedVirt(worker) ? 'Nested Virt: On' : 'Nested Virt: Off' }}
       </span>
     </div>
     <div v-if="metaPills(worker).length" class="pill-row" data-testid="meta-pills">
       <span v-for="pill in metaPills(worker)" :key="pill.key" class="pill meta-pill"
         >{{ pill.key }}: {{ pill.value }}</span
       >
     </div>
   </div>
   ```
6. **样式更新（`<style scoped>` 末尾追加，使用现有 CSS 变量兼容 Dark/Light 主题）**：
   ```css
   .virt-pill.is-enabled {
     border-color: var(--ok, #2ea043);
     color: var(--ok, #2ea043);
     font-weight: 600;
   }

   .virt-pill.is-disabled {
     opacity: 0.72;
   }
   ```

---

### Step 4（Verify & Commit Gate）：前端单测、类型构建与全仓检查

```powershell
npm --prefix web test -- --run src/views/WorkersView.spec.ts
npm --prefix web test -- --run
npm --prefix web run build
git diff --exit-code internal/
go test ./internal/webui/... -count=1
```
