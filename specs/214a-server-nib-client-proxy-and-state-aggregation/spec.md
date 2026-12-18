# Spec: 214a — `internal/server` 控制面 API 适配 `nib/client` 代理与状态聚合

## 1. 背景与目标

Stage 13 将 `nib` 收敛为零 HCL / 零 DAG / 零 Git 依赖的独立分布式工作面与 Worker 调度服务。
切片 214a 是阶段 G（`sofa` 双模式全面接入）的控制面 API 适配切片，前置依赖 213d。

唯一目标：解耦 `internal/server` HTTP/WS 控制面与本地 `ProcessRegistryActor` / 旧 `NodeActor` 的直连依赖，
使 Workers、Decisions 与 Task 运行状态的查询及写操作统一通过 `nib/client` 代理/聚合，为 214b 的双运行模式装配做好准备。

## 2. 范围

### In-Scope
1. 新建 `internal/server/nib_proxy.go`，基于 `nib/client.Client` 封装：
   - Workers：列表（含 `include_dead`）、Taints 更新（PUT 替换 / PATCH 增量）、Drain 相关投影；
   - Decisions：列表（含过滤）、创建/提交回答；
   - Task 运行状态：按 `task_id` / `generation` 查询并聚合到控制面运行状态读取路径。
2. 修改 `internal/server/server.go`、`internal/server/state_cache.go`：注入 `nib/client` 依赖并统一状态缓存读取路径。
3. 修改 `internal/server/workers_handlers.go`、`internal/server/handlers.go`：Workers 与 Decisions REST 端点切至 `nib_proxy.go`。
4. 新建 `internal/server/nib_proxy_test.go`：验证 Workers / Decisions / Task 状态 100% 经 `nib/client` 转发、错误映射与向后兼容。
5. 按 QC-009 人工授权，最小扩展 `nib/client` 与 `nib/server` 的只读 Workers wire projection
   （`active_leases`、`pending_claims`、`active_drain`、`reserved_for_drain`、`used_milli_cpu`、`used_memory_bytes`），
   使控制面 Workers REST 在不绕过 `nib/client` 的前提下保持完整兼容字段。

### Out-of-Scope / 禁区
- 不为内嵌 `--dev` 模式编写绕过 `nib/client` 的本地内存直调分支（铁律 10）。
- 不修改 `internal/cli/server_cmd.go` 启动入口（留待 214b）。
- 不删除 `internal/legacy/...`（留待 215c）。
- 除上述已授权的只读 Workers wire projection 及对应单测外，不修改 `nib/**` 的调度/Actor 行为；不修改 `contracts/actors/**` 或 TLA+ 模型。

## 3. 核心契约与验收标准

1. `internal/server` 对 Workers、Decisions 与 Task 状态的 REST 查询/更新 100% 通过 `nib/client` 完成，
   不依赖进程内是否存在本地 `TaskActor` / `ProcessRegistryActor`。
2. 既有 REST API 契约（状态码、JSON 字段、WebSocket 事件投影）保持向后兼容。
3. 错误处理：
   - `nib/client.APIError` 的 HTTP 状态码与错误消息映射回既有 REST 错误契约；
   - `404` 保持未找到语义，`409` 保持冲突语义，`503` 保持依赖不可用语义；
   - 非 `APIError` 传输错误返回 502/503 类依赖不可用错误，不得伪装成成功。
4. 门禁验收：
   - `go test ./internal/server/...` 全绿；
   - `go run ./scripts/check-go-quality.go` 全绿（含 `funlen <= 80`、`gocognit <= 30`、`nibboundary ./nib/...`、`go test`）。
5. 配置 `NibClient` 时，Workers REST 必须保留 `active_leases`、`pending_claims`、`active_drain`、`reserved_for_drain`
   与 `used_milli_cpu` / `used_memory_bytes` 的既有 JSON 语义，且不得回退直连 `ProcessRegistryActor`。
6. 运行/节点读取携带 `fresh=true` 或 `Cache-Control: no-cache` 时，必须在聚合前同时失效 Run 缓存与关联的
   `TaskStateCache` 条目，避免同 generation 的过期任务快照覆盖最新节点状态。
7. 配置 `NibClient` 时，Decision 列表/详情/回答必须保持既有 REST 校验与生命周期语义：按 `run_id`/`node_addr`
   校验归属与节点别名、缺失 run/node 返回 404、对 `DELETING`/`DELETED` run 的 run-owned trap 回答返回 409、
   在写入 nib 前执行顶层答案字节上限与 trap/arbitration 选项及 feedback 约束，且不回退旧 Decision 后端。
8. nib-enabled `RunActor` 创建的 taskless human trap 卡片，即使未出现在 `GetRunState.TrapDecisions` 或
   `GetNodeState.DecisionCards` 中，也必须从既有 scoped RunActor `ListDecisions` 元数据投影补全选项、feedback
   要求、commit 与 review 上下文；nib/client 始终是卡片存在性、状态与写入的唯一权威。成功回答 run-owned trap
   时响应保留 `trap_answer`、`run_status`、`accepted`、`card` 字段与两步恢复语义。
9. Decision 回答在写入 nib 前必须失败关闭并保持卡片 `PENDING`：arbitration 的 `adopt_expert1`/`adopt_expert2`
   要求对应 expert opinion 存在，`approve_e2` 通过既有 checkpoint/final SHA/artifacts 指纹校验；写入路径的
   scoped RunActor trap 元数据读取失败必须返回错误；`GetRunState` 明确返回 `ErrRunNotFound` 时 task-linked 与
   trap 决策均返回 404；非 `PENDING` 卡片的重复回答返回既有 409 conflict 且不再转发 nib；HTTP 省略 `run_id`
   但提供节点别名时，在 canonical 节点校验通过后允许回答，不匹配节点仍返回 404。

## 4. 关键约束

- 所有新增/修改生产函数满足 `.golangci.yml` 硬门禁：`funlen <= 80`、`gocognit <= 30`，
  禁止滥用 `//nolint` 绕过复杂度限制。
- 不使用测试后门（`FAKE_GPU` 等）。
- 若涉及 `node.DecisionCard` 与 `nib/client.Decision` 的聚合，必须保持 `decisionCardView` 的 JSON 形状不变。
