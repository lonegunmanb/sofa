# 分片 067：算力节点可观测性（`GET /api/v1/workers`、`sofa workers list` 与 Vue 3 看板资源视图）

## 1. 目标与边界

1. 在 `internal/server` 新增只读管理接口 `GET /api/v1/workers`，调用 `ProcessRegistryActor.ListProcesses` 返回所有在线/可疑/离线算力机的实时多维账本快照（节点属性/标签、总物理量、系统预留量、可分配量、当前已占用 CPU/内存、每张物理/MIG GPU 的型号/显存/健康度/占用租约，以及当前活跃的 `ActiveDrain` 排空预留信息）。
2. 在 `internal/cli` 新增 `sofa workers list`（支持 `--json` 与可读表格输出），方便运维人员在终端一眼查看各台机器余量与显卡状态。
3. 在 Vue 3 看板（`web/`）顶部导航栏新增 `Workers`（算力节点）页面，直观展示每台算力机的健康状态徽标、CPU/内存进度条、每张 GPU 卡状态（空闲 / 占用节点 / `Unhealthy` 故障摘牌）及排空预留提示，并重新构建 `internal/webui/dist/`。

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
   - 返回稳定按 `process_id` 排序的 JSON 结构：
     - `workers[]`：含 `process_id`、`app_id`、`status`（`HEALTHY | SUSPECT | DEAD`）、`allow_host_sandbox`、`attributes`（含 `os`、`arch`、`hostname`、`runtime`、`meta.*`）、`resources`（`total_milli_cpu`、`allocatable_milli_cpu`、`used_milli_cpu`、`total_memory_bytes`、`allocatable_memory_bytes`、`used_memory_bytes`、`active_slots`、`max_concurrency`）、`devices[]`（展开每张卡的 `vendor`、`type`、`model`、`id`、`memory_bytes`、`is_mig`、`healthy`、`health_desc`、`leased_by_key`）及 `draining_for_lease_key`；
     - `pending_queue_depth` 与 `active_drain` 摘要。
2. **CLI 与 Vue 3 看板展示规范**：
   - `sofa workers list`：默认以对齐表格打印 `PROCESS_ID`、`HOST/OS`、`STATUS`、`CPU (USED/ALLOC)`（换算为核数如 `4.5 / 16.0`）、`MEMORY (USED/ALLOC)`（换算为 `GiB`）、`GPUS (USED/HEALTHY/TOTAL)` 及 `NOTES`（如 `draining` / `host-enabled`）；`--json` 原样输出 API 响应；
   - `WorkersView.vue`：展示集群汇总卡片与单机详情卡片，不健康 GPU 卡以红色告警徽标展示 `health_desc`，正在执行排空预留的机器显示 `Draining for <lease_key>` 标识。

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/server/workers_test.go` & `internal/cli/workers_cmd_test.go`**：
  - 覆盖多机（纯 CPU 机 + 含健康卡与 1 张坏卡的 GPU 机 + 活跃排空预留）在 `GET /api/v1/workers`、`sofa workers list` 表格模式与 `--json` 模式下的精确输出与未授权 `401` 拦截。
- **前端 Vitest 测试与静态资源构建**：
  - `npm --prefix web run typecheck` 与 `npm --prefix web test -- --run` 覆盖 `WorkersView.vue` 的 CPU/内存进度条、GPU 卡占用/故障徽标与 `Draining` 标签渲染；
  - 运行 `go run ./scripts/build-webui.go` 确保 `internal/webui/dist/` 干净对齐。
