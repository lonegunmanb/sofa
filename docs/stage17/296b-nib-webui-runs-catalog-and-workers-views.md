# 分片 296b：`nib` WebUI 全局多服务视图（`RunsView` / `CatalogView` / `WorkersView`）

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§5.1–§5.3、§7）与前置分片 [281b-purge-sofa-from-registry-brand-client-and-blobs.md](./281b-purge-sofa-from-registry-brand-client-and-blobs.md)、[291b-workers-ws-and-task-events-isolation.md](./291b-workers-ws-and-task-events-isolation.md)、[294b-runs-api-hybrid-topology-and-client.md](./294b-runs-api-hybrid-topology-and-client.md)、[295a-schema-dtos-and-schema-store.md](./295a-schema-dtos-and-schema-store.md)、[295b-schema-catalog-rest-client-and-cli.md](./295b-schema-catalog-rest-client-and-cli.md)、[296a-nib-webui-embed-mount-and-spa-scaffold.md](./296a-nib-webui-embed-mount-and-spa-scaffold.md)。
> **所属阶段**：Stage 17 Track D（统一 `nib` WebUI 第 2 片：基于 `296a` 骨架实现全平台多服务 `RunsView`、插件契约目录 `CatalogView` + 可复用 `JsonSchemaViewer`、以及跨 Namespace 共享节点池 `WorkersView`）
> **前置依赖**：`281b`、`291b`、`294b`、`295a`、`295b`、`296a`。
> **工作量预算**：`C=4 (RunsView 多服务筛选与实时刷新 / 可复用 JsonSchemaViewer / CatalogView 契约目录与路由双向同步 / WorkersView 共享池脱敏视图、行内污点编辑器与 App.vue 接线), B=1 (纯前端 nib/web/src 消费 296a 冻结 REST/WS SDK，零 Go 代码变动), L=0 (仅修改 296a 新建的 App.vue 与 App.spec.ts < 500 LOC), S=3 (零 v-html XSS 与颜色白名单、Go nil 切片与零容量防 NaN、403 清空陈旧列表防跨租户视觉残留、污点模式精确载荷与 authVersion/disposed 生命周期守卫), G=0 => SWU=8`（上限 `<=12`；单文件行子能力 `<=2`；禁止通配符）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **实现全局多服务 `RunsView`（新建 `nib/web/src/views/RunsView.vue` + `RunsView.spec.ts`）**：
     - 消费 `296a` 的 `listRuns({ namespace, service, run_kind, status, limit })` 与 `getCatalog()`（`getCatalog` 失败时非致命降级，仅用于补充已知 `service` 下拉建议与展示名称）；
     - 顶部多维筛选栏：`Namespace` 文本过滤、`Service` 选择/输入过滤、`RunKind` 文本过滤、`Status` 下拉（支持空与 `294b` 冻结的 7 个派生状态：`PLANNED`、`RUNNING`、`WAITING_HUMAN`、`PAUSED`、`SUCCEEDED`、`FAILED`、`CANCELED`）与手动刷新按钮；
     - **并发与跨租户陈旧视觉防护（`fetchSeq` + `disposed`）**：每次拉取递增单调 `fetchSeq`，异步返回时若 `disposed || seq !== fetchSeq` 立即丢弃；发生 **`403 FORBIDDEN_NAMESPACE`** 或任意请求失败时**立即清空 `runs = []`** 并展示明确错误与“Reset Filters / Retry”按钮，杜绝切换至越权 Namespace 时界面残留上一命名空间的旧行；
     - 渲染 `RunSummary` 列表：展示 `display_name || run_id`、`service` 徽章、`run_kind` 标签、`namespace` 胶囊、派生 `status` 徽章（`WAITING_HUMAN` 高亮警示）、`task_counts` 分类计数摘要、`updated_at` 时间戳，以及“空列表 / 加载中 / 错误”三态；点击整行或链接调用 `navigate({ name: 'run-detail', runId: item.run_id })`；
     - 实时更新与 `authVersion` 生命周期：通过 `connectEventStream({ topics: ['nib.task.events'] })` 订阅任务事件，经 `300ms` 防抖静默刷新列表；当 `props.authVersion` 变化时递增 `fetchSeq`、清除未决防抖定时器、关闭并重建 WS 连接，并同时重拉 `listRuns` 与 `getCatalog`；在 `onUnmounted` 置 `disposed = true`、清除定时器并关闭 WS。
  2. **实现插件 Schema 目录 `CatalogView` 与可复用 `JsonSchemaViewer`（新建 `nib/web/src/components/JsonSchemaViewer.vue`、`JsonSchemaViewer.spec.ts`、`nib/web/src/views/CatalogView.vue`、`CatalogView.spec.ts`）**：
     - **`JsonSchemaViewer.vue`**（纯领域无关组件，供本片 `CatalogView` 与紧邻分片 `297` `TaskInspectorDrawer` 直接复用）：
       - 接收 `schema: unknown`、`title?: string` 与 `maxDepth?: number`（运行时夹紧至 `1..16`，默认 `8`）；
       - 安全兼容 Draft 2020-12 常见边界：`schema == null` 或非对象（如布尔 Schema `true`/`false`）安全展示兜底徽章；支持数组形式 `type`（如 `["string", "null"]`）、布尔 `items`（如 `false`）、`required` 必填标记、`properties` 递归树（名称、类型、`description`、`enum`、`default`）、组合键 `oneOf`/`anyOf`/`allOf` 与 `$defs` 摘要，超深度展示截断提示；
       - 提供 `Tree / Raw JSON` 切换按钮，Raw 视图以 `<pre><code>` 纯文本插值展示 `JSON.stringify(schema, null, 2)`，**严禁使用 `v-html`**；
     - **`CatalogView.vue`**：
       - 消费 `getCatalog({ service, executor })`，并在初始化与浏览器前进/后退时与 `currentRoute.value`（`/catalog?service=&executor=`）双向同步：**仅当规范化后的筛选值与当前路由查询参数实际不一致时才调用 `replaceQuery({ service, executor })`**，彻底杜绝 watcher 递归死循环；另提供本地关键字过滤（匹配 `executor`、`display_name`、`task_kinds[].kind`/`display_name`/`description`）；
       - 采用与 `RunsView` 一致的 `fetchSeq` + `disposed` 守卫：遇到 `403 FORBIDDEN_NAMESPACE` 或其他错误时**立即清空 `schemas = []`** 并展示带 Reset/Retry 的错误提示；`props.authVersion` 变化时递增 `fetchSeq` 并重新拉取；
       - 渲染 `ExecutorSchema` 卡片：`display_name || executor`、`service` 徽章（`service === 'nib'` 额外标注 `Built-in`）、`executor` 等宽标识、`version`、`updated_at`；
       - 展开每个 `TaskKindSchema`：以转义文本渲染 `icon`（严禁 `v-html`）、`display_name || kind`、`kind`、`description`、有序阶段徽章 `stages[]`（`StageDefinition`：`label` + **严格经 `/^#([0-9a-fA-F]{3}|[0-9a-fA-F]{6})$/` 校验的颜色圆点**，非法值回落默认中性色）、能力胶囊 `capabilities`（`checkpoint`、`pause`、`decision`、`live_query`、`readiness`）与折叠式 `<JsonSchemaViewer :schema="kind.payload_schema" />`。
  3. **实现跨 Namespace 共享节点池 `WorkersView` 与 `App.vue` 集成接线（新建 `nib/web/src/views/WorkersView.vue`、`WorkersView.spec.ts` + 更新 `nib/web/src/App.vue`、`App.spec.ts`）**：
     - **`WorkersView.vue`**：
       - 消费 `listWorkers({ include_dead })`（1:1 对齐 `nib/client/types.go`、`nib/sched/devices.go`、`nib/sysinfo/probe.go`、`nib/model/taints.go` 与 `291b`）；
       - **Go `nil` 切片与零容量防御**：对 `workers`、`supported_executors`、`taints`、`devices`、`device.instances`、`active_leases`、`pending_claims` 统一用 `Array.isArray(x) ? x : []` 规范化（`nib/server/handlers.go:818-819` 空 `SupportedExecutors`/`Taints` 会序列化为 JSON `null`）；CPU/内存进度条在 `allocatable <= 0` 时安全夹紧为 `0%`（绝不产出 `NaN%`/`Infinity%`）；
       - 顶部集群汇总条：在线/异常/离线节点数、总/已用 CPU（milliCPU → 核数）与内存（MiB/GiB）、`pending_queue_depth`（**当 `pending_queue_depth > pending_claims.length` 时显式提示剩余排队项属于其他受权限脱敏的 Namespace**）与 `active_drain` 横幅（展示 `target_process_id`、`lease_key` 与可见 `owner_namespace`）；
       - 筛选栏：`Include Dead` 复选框、`Executor` 下拉（`supported_executors`）、`Taint` 过滤与关键词搜索（匹配 `process_id`/`app_id`/`arch`/`attributes`）；
       - 单节点卡片：状态徽章、`process_id`/`app_id`/`arch`、CPU/内存用量条、硬件加速设备 `devices[]`（严格按 `NodeDeviceGroup` 真实字段渲染 `vendor`、`type`、`model`、总实例数 `instances.length` 与健康数 `instances.filter((i) => i.healthy).length` 及可选健康说明）、`allow_host_sandbox` 徽章、`supported_executors` 胶囊、节点属性 `attributes`（**按 `nib/sysinfo/probe.go` 真实键解析**：将 `attributes['runtime']` 按逗号拆分去空白去重渲染为运行时胶囊；以大小写不敏感 `attributes['cpu.nested_virt']?.trim().toLowerCase() === 'true'` 高亮 `Nested Virt` 徽章；其余属性按键字典序展示）、污点 `taints[]` 胶囊、`reserved_for_drain` 提示，以及 `active_leases[]` 列表（每条标明 **`owner_namespace` 胶囊**、`lease_key`、`milli_cpu`/`memory_bytes`/`device_ids`；**当 `active_slots > active_leases.length` 时显式提示剩余槽位属于其他不可见 Namespace**）；
       - **行内污点编辑器（严格对齐 `nib/client/types.go`、`nib/actor/registry/types.go` 与 `nib/model/taints.go`）**：
         - `worker.status === 'DEAD'` 时禁用/隐藏编辑入口（避免无谓触发 `409 WORKER_DEAD`）；按 `process_id` 维护在途锁防止重复提交；
         - 精确载荷映射：
           - `Add`：`updateWorkerTaints(id, { mode: 'add', add: tokens }, 'PATCH')`（要求 `tokens.length > 0`）；
           - `Remove`：`updateWorkerTaints(id, { mode: 'remove', remove: tokens }, 'PATCH')`（要求 `tokens.length > 0`）；
           - `Replace / Clear`：`updateWorkerTaints(id, { mode: 'set', taints: tokens }, 'PUT')`（**允许 `tokens = []` 用于清空全部污点**）；
         - 本地去重并按 `nib/model/taints.go` 冻结文法 `/^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$/` 与上限 `<= 64` 校验；
         - 精确映射并展示服务端错误：`403 FORBIDDEN_ROLE`（仅集群管理员可修改污点）、`400 INVALID_TAINT`、`409 WORKER_DEAD`、`404 WORKER_NOT_FOUND`；
         - 提交成功后先递增 `fetchSeq`、立即将权威 `WorkerTaintsResponse.taints` 回写至本地节点状态，再触发一次后台静默刷新，防止早先在途 `listWorkers` 响应回滚最新污点；
       - 实时刷新与 `authVersion` 生命周期：**严格仅订阅 `connectEventStream({ topics: ['nib.worker.events'] })`（零 `sofa` 字符串）**，经 `300ms` 防抖静默刷新；`props.authVersion` 变化时递增 `fetchSeq`、清定时器、重建 WS 并重拉；`onUnmounted` 置 `disposed = true` 并释放定时器与 WS；
     - **`App.vue` 集成与认证刷新信号**：
       - 将 `runs`、`catalog`、`workers` 三个占位区块替换为 `<RunsView :auth-version="authVersion" />`、`<CatalogView :auth-version="authVersion" />` 与 `<WorkersView :auth-version="authVersion" />`（仅保留 `run-detail` 占位供紧邻分片 `297` 替换）；
       - 当用户在顶栏认证条保存或清除 Bearer Token 时递增 `authVersion`；同步更新 `App.spec.ts` 覆盖真实视图切换与 `authVersion` 传播刷新。
- **严禁触碰的禁区**：
  - 严禁修改任何 Go 源码、REST/WS 后端接口或提交生成的 `nib/webui/dist/` 产物；
  - 严禁在任何 Vue 模板中使用 `v-html` 或未校验动态样式；
  - 严禁在 `nib/web/` 源码、测试或常量中出现任何 `sofa`/`r42`/`nerv` 领域硬编码字面量（包括 `'sofa.worker.events'`）；
  - 严禁在本片实现 `RunDetailView` DAG 画布或 `TaskInspectorDrawer`（由紧邻分片 `297` 完成）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/web/src/components/JsonSchemaViewer.vue` | 可复用深度夹紧（`1..16` 默认 `8`）Draft 2020-12 JSON Schema 树形/Raw 检视组件（零 `v-html`，支持数组 `type`/布尔 Schema 与 `items`） |
| Create | `nib/web/src/components/JsonSchemaViewer.spec.ts` | 覆盖递归属性、数组 `type`、布尔 `items`/Schema、超深度截断、Raw 切换与 XSS 转义 |
| Create | `nib/web/src/views/RunsView.vue` | 全局多服务 Run 列表（Namespace/Service/RunKind/Status 筛选、`fetchSeq`/`disposed`、`403` 清旧行、`nib.task.events` 防抖刷新与 `authVersion` 响应） |
| Create | `nib/web/src/views/RunsView.spec.ts` | 覆盖筛选查询参数、7 态徽章、`task_counts`、陈旧响应丢弃、`403` 清空列表、行跳转、WS 防抖刷新、`authVersion` 重连与卸载清理 |
| Create | `nib/web/src/views/CatalogView.vue` | 注册插件/Schema 目录（`currentRoute` 防循环双向同步、`403` 清旧列表、`Built-in` 徽章、安全阶段色校验与 `JsonSchemaViewer`） |
| Create | `nib/web/src/views/CatalogView.spec.ts` | 覆盖服务/执行器筛选与路由往返同步、`403` 清空列表、`nib` 内置徽章、非法阶段色过滤与能力展示 |
| Create | `nib/web/src/views/WorkersView.vue` | 跨 Namespace 共享节点池（`nil` 切片/零容量防御、`NodeDeviceGroup.instances`、`attributes['runtime']`/`cpu.nested_virt`、脱敏提示、精确载荷污点编辑与 `nib.worker.events` 刷新） |
| Create | `nib/web/src/views/WorkersView.spec.ts` | 覆盖 `null` 切片/零容量防 `NaN`、GPU 实例健康统计、`runtime` 胶囊、脱敏差额提示、污点 `add`/`remove`/`set`（含空数组清空）/`DEAD`/防回滚与 `403`/`400`/`409`/`404` 及卸载清理 |
| Modify | `nib/web/src/App.vue` | 挂载 `RunsView`/`CatalogView`/`WorkersView` 并通过 `authVersion` 传播 Token 变更刷新 |
| Modify | `nib/web/src/App.spec.ts` | 补充 3 个视图路由切换与 Token 变更触发重拉的集成断言 |

---

## 3. 实施要点与验收门禁

1. **领域纯净、XSS 防护与并发安全铁律**：全部视图严禁 `v-html` 与任何 `sofa` 字面量；`StageDefinition.color` 必须经 `/^#([0-9a-fA-F]{3}|[0-9a-fA-F]{6})$/` 校验；`WorkersView` 必须严格消费 `NodeDeviceGroup.instances` 与 `attributes['runtime']`、对 Go `nil` 切片做 `Array.isArray` 兜底并对 `allocatable <= 0` 夹紧 `0%`；所有异步拉取必须带 `fetchSeq` + `disposed` 守卫并在 `403`/失败时清空陈旧数据；全部定时器与 WS 连接必须在 `onUnmounted` 与 `authVersion` 切换时彻底清理。
2. **验收命令**：
   - `npm --prefix nib/web run typecheck`
   - `npm --prefix nib/web test`
   - `npm --prefix nib/web run build`（注：仅生成至已忽略的 `nib/web/dist/`，不改动 `nib/webui/dist/` 工作树）
