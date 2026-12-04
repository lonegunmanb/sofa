# 分片 067：算力节点可观测性（`GET /api/v1/workers`、`sofa workers list` 与 Vue 3 看板资源视图）

## 1. 目标与边界

1. 在 `internal/server` 新增只读管理接口 `GET /api/v1/workers`，调用 `ProcessRegistryActor.ListProcesses` 返回算力机实时多维账本快照（节点属性/运行时能力、总物理量、系统预留量、可分配量、单机活跃租约份额 `active_leases[]`、每张物理/MIG GPU 的型号/显存/健康度/归属租约，以及等待队列 `pending_claims[]` 6 维淘汰漏斗诊断与 `active_drain` 队首预留水位信息）。
2. 在 `internal/cli` 新增 `sofa workers list`（支持 `--all`、`--json` 与可读表格输出），方便运维人员在终端一眼查看各台机器余量、显卡状态与排队阻塞原因。
3. 在 Vue 3 看板（`web/`）顶部导航栏新增 `Workers`（算力节点）页面，吸收 Nomad 资源拓扑与淘汰漏斗设计精髓：实现**按租约比例切分的 CPU/内存彩色分段条 + 琥珀色斜纹预留水位线**（悬停同 `run_id` 跨机联动高亮、点击深链直跳 `/runs/{run_id}?node={node_addr}`）、**顶部排队阻塞漏斗诊断条**、**卡片头部运行时能力筛选胶囊**及**一级平铺物理/MIG GPU 状态砖块**，并重新构建 `internal/webui/dist/`。

**前置依赖**：`066`。

---

## 2. 涉及包与文件清单

- `internal/server/{server.go,handlers.go,workers_test.go}`
- `internal/cli/{root.go,workers_cmd.go,workers_cmd_test.go}`（新增 `workers_cmd.go`）
- `web/src/{api/types.ts,api/client.ts,router.ts,App.vue,views/WorkersView.vue}` 及对应 `*.spec.ts`
- `internal/webui/dist/`（通过 `go run ./scripts/build-webui.go` 重新生成）
- `docs/architecture-contract.md`

---

## 3. 实现细则与防坑约束

1. **REST 接口契约（`GET /api/v1/workers`）**：
   - 遵循与 `GET /api/v1/runs` 完全一致的 Bearer Token 鉴权中间件；
   - **默认过滤历史死节点减负**：支持可选查询参数 `?include_dead=true`；**默认（不传或为 `false`）仅返回 `HEALTHY` 与 `SUSPECT` 算力机**，避免每次轮询传输大量已下线历史进程的标签与多显卡明细；传 `?include_dead=true` 时一并返回 `ProcessRegistryActor` 最近有界保留的 `DEAD` 记录；
   - 返回稳定按 `process_id` 排序的 JSON 结构：
     - `workers[]`：含 `process_id`、`app_id`、`status`（`HEALTHY | SUSPECT | DEAD`）、`allow_host_sandbox`、`attributes`（含 `os`、`arch`、`hostname`、`runtime`、`meta.*`）、`resources`（`total_milli_cpu`、`allocatable_milli_cpu`、`used_milli_cpu`、`total_memory_bytes`、`allocatable_memory_bytes`、`used_memory_bytes`、`active_slots`、`max_concurrency`）、`active_leases[]`（按获取时间排序，每项含 `lease_key`、显式 `run_id`、`node_addr`、`milli_cpu`、`memory_bytes`、`device_ids`）、`devices[]`（展开每张卡的 `vendor`、`type`、`model`、`id`、`memory_bytes`、`is_mig`、`healthy`、`health_desc`、`leased_by_key`、`run_id`、`node_addr`）及 `reserved_for_drain`（若本机为 `ActiveDrain.TargetProcessID`，附带被预留任务的 `lease_key`、`run_id`、`node_addr`、`milli_cpu`、`memory_bytes` 与所需 GPU 数量 `requested_gpu_count`）；
     - `pending_queue_depth`、`pending_claims[]`（按 FIFO 排序，含 `lease_key`、`run_id`、`node_addr`、请求规格及 `last_rejections` 6 维淘汰漏斗计数）与 `active_drain` 摘要。
2. **CLI 与 Vue 3 看板交互、视觉语义及性能防坑规范**：
   - `sofa workers list`：默认以对齐表格打印活跃/可疑机器的 `PROCESS_ID`、`HOST/OS`、`STATUS`、`CPU (USED/ALLOC)`（如 `4.5 / 16.0`）、`MEMORY (USED/ALLOC)`（换算为 `GiB`）、`GPUS (USED/HEALTHY/TOTAL)` 及 `NOTES`（如 `reserved-queue-#1` / `host-enabled`）；若存在排队任务，在表尾打印 `Pending Queue` 与淘汰漏斗摘要；支持 `--all`（传 `include_dead=true`）与 `--json`；
   - **`App.vue` 异步拆包懒加载**：在 `App.vue` 注册 `WorkersView.vue` 时必须使用 `defineAsyncComponent(() => import('./views/WorkersView.vue'))`，保证访问 `/runs` 首屏零额外包体积开销；
   - **`WorkersView.vue` 四项高密度可观测交互规范（纯 HTML/CSS 实现，零第三方图表库）**：
     1. **比例切分彩色分段条 + 琥珀色斜纹预留水位线（Proportional Segments & Ghost Reservation）**：
        - 单机 CPU 与内存进度条不再画单一笼统色条，而是按 `active_leases[]` 各自占 `allocatable` 的精确百分比切分为独立色块；
        - 若该机器命中 `reserved_for_drain`，紧随已用实心色块之后渲染一段**琥珀色斜纹虚线预留块**（宽度取 `min(remaining_pct, reserved_pct)`），直观呈现剩余空白即为允许顺风车小任务上车的真实余量；
        - **跨机同 Run 联动高亮与一键深链跳转**：鼠标悬停任意租约分段或已租用 GPU 砖块时，展示 Tooltip（`run_id / node_addr · CPU · Memory`）并同步高亮全页面所有属于同一 `run_id` 的色块与显卡；点击色块或 GPU 砖块（当 `run_id && node_addr` 非空时）直接调用 `navigateTo('/runs/' + encodeURIComponent(run_id) + '?node=' + encodeURIComponent(node_addr))` 精准跳至目标节点；
     2. **顶部排队阻塞漏斗面板（Placement Failures Funnel）**：
        - 当 `pending_claims.length > 0` 时，在页面顶部展示醒目的等待队列面板，逐条列出排队节点（可点击跳回该 Run 节点）及其 6 维淘汰漏斗徽标（如 `2 节点约束不匹配 · 1 节点空闲显卡不足 · 1 节点因队首预留跳过`），一眼区分“约束写错”与“正常等卡”；
     3. **严格区分预留术语 + 诚实展示 GPU 顺风车余量（禁混用停机 `Draining` 与禁虚构绑定空闲卡 UUID）**：
        - UI 徽标统一命名为 **`Reserved for Queue #1`（队首攒卡预留中）**，严禁单独显示容易被运维误判为“机器即将下线停机维护”的裸 `Draining` 字样；
        - 保持一级卡片正面直接平铺每张物理/MIG GPU 状态砖块（空闲 / 已租用附任务名 / 红色 `Unhealthy` 附 `health_desc`）；当机器存在 `reserved_for_drain` 且 `requested_gpu_count > 0` 时，**不在某张具体空闲物理卡 UUID 上虚构画死锁定框**（因 `DeviceAccounter` 在资源凑齐前并不预绑特定实例），而是在 GPU 分组标题栏明确标注 **`已占 X / 健康 Y · 队首预留需 Z 卡（顺风车可借余量: max(0, Y - X - Z) 卡）`**；
     4. **独立运行时能力胶囊与点击过滤**：
        - 在卡片头部将 `attributes.runtime`（切分为 `podman` / `docker` 等容器引擎胶囊）与 `allow_host_sandbox`（`host-sandbox` 胶囊）同普通 `meta.*` 业务标签视觉分离（注：不设冗余伪状态 `cdi-ready`，因 `064` 已保证凡上报容器 NVIDIA GPU 的在线独立节点均已通过启动期 CDI 强自检），并在顶栏支持按运行时能力或关键字一键筛选算力机及切换「显示已离线节点（Include Dead）」；
   - **`WorkersView.vue` 温和后台休眠轮询（严禁开无过滤全局 WebSocket！）**：
     - 刷新策略采用 **`5000ms` 间隔温和轮询**（在请求未返回前不并发叠发下一次请求），监听 `document.addEventListener('visibilitychange', ...)`：**当 `document.hidden === true`（标签页切入后台）时自动暂停轮询，切回前台时立即刷新一次并恢复定时器**，`onUnmounted` 彻底清理定时器与事件监听；**严禁在 `WorkersView.vue` 中建立未过滤 `sofa-events` 流式 token 的全局 WebSocket 连接**！

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/server/workers_test.go` & `internal/cli/workers_cmd_test.go`**：
  - 覆盖多机（纯 CPU 机含 `MergeActor` 与 `NodeActor` 双活跃租约 + 含健康卡与 1 张坏卡的 GPU 机 + 活跃队首预留 + 含淘汰漏斗的排队项）在 `GET /api/v1/workers`（验证默认过滤 `DEAD` 与 `?include_dead=true`）、`sofa workers list` 表格模式与 `--json` 模式下的精确输出及未授权 `401` 拦截。
- **前端 Vitest 测试与静态资源构建**：
  - `npm --prefix web run typecheck` 与 `npm --prefix web test -- --run` 覆盖 `WorkersView.vue` 的按比例分段进度条、琥珀色斜纹预留段、`Reserved for Queue #1` 标签与顺风车 GPU 余量提示、同 `run_id` 联动高亮、点击租约深链跳转 `/runs/{run_id}?node={node_addr}`、排队淘汰漏斗渲染、能力胶囊过滤及 `document.hidden` 后台暂停轮询；
  - 运行 `go run ./scripts/build-webui.go` 确保 `internal/webui/dist/` 干净对齐。
