# Plan: 214a — `internal/server` `nib/client` 代理与状态聚合

## 1. 架构决策

- **单一协议栈（铁律 10）**：`internal/server` 不再直接访问 `ProcessRegistryActor` / Registry 客户端 stub；
  所有 Workers、Decisions、Task 状态操作都收敛到 `internal/server/nib_proxy.go` 中的 `nibProxy`。
- **依赖注入**：`server.Config` 新增 `NibClient` 依赖（可用接口或 `*nibclient.Client`），
  `Server` 持有该依赖；在 214b 中内嵌模式与外置模式都传入指向 `nib/server` 的标准 `nib/client.Client`。
- **向后兼容的读模型**：
  - Workers REST 响应继续保持现有 `WorkersResponse` / `WorkerView` / `PendingClaimView` / `ActiveDrainView` JSON 字段与语义；
    配置 `NibClient` 时完全从 `nib/client.ListWorkers` 映射核心字段、租约、队列与 Drain 字段，不保留本地 Registry 回退。
    为保持该合同，经 QC-009 人工授权最小扩展 `nib/client` 与 `nib/server` 的只读 Workers wire projection。
  - Decisions REST 响应继续保持 `{"decisions": []}` 与 `decisionCardView` 形状，通过 `nib/client.ListDecisions` 读取，
    限定 `OwnerNamespace=sofa` / `OwnerKind=sofa.node`，再按现有运行态拓扑做 blast-radius、优先级与仅展示元数据富化。
  - Task 状态由 `nib/client.GetTask` 查询并聚合，缓存走 `TaskStateCache` 的 generation-fenced singleflight 路径。

## 2. 变更清单

| 文件 | 变更 |
| :--- | :--- |
| `internal/server/nib_proxy.go` (new) | 定义 `nibProxy` / `NibProxy` 接口与实现：Workers 列表、Taints 更新、Decisions 列表/回答、Task 状态读取、错误映射 |
| `internal/server/server.go` | `Config` 增加 `NibClient` 注入；`Server` 保存代理并供 handlers 使用 |
| `internal/server/state_cache.go` | 统一状态缓存读取路径，支持通过 `nib/client` 的 Task 状态刷新/失效 |
| `internal/server/workers_handlers.go` | `GET /workers`、`PUT/PATCH /workers/{id}/taints` 切至 `nib_proxy.go` |
| `internal/server/handlers.go` | Decisions 列表/回答端点切至 `nib_proxy.go`，保持响应契约 |
| `internal/server/nib_proxy_test.go` (new) | `httptest` 假 `nib/server`：断言全部经 `nib/client` HTTP 转发、字段映射、错误映射与无本地 Actor 依赖 |
| `nib/client/types.go` | 经授权增加只读 Workers wire projection 字段与 DTO（leases、pending claims、active/reserved drain、used 资源） |
| `nib/server/handlers.go` | 将 `Registry.ListProcesses` 的租约、队列与 Drain 快照投影到 `client.WorkersResponse` |
| `nib/server/workers_decisions_test.go` | 验证 Workers wire projection 的排序、资源汇总、Drain 目标归属与队列字段 |

## 3. 测试策略 (TDD)

1. 先写 `nib_proxy_test.go`：用 `httptest.Server` 模拟 `nib/server` 的 `/api/v1/workers`、`/api/v1/workers/{id}/taints`、
   `/api/v1/decisions`、`/api/v1/decisions/{id}/answer`、`/api/v1/tasks/{id}`，并断言请求路径/方法/请求体/鉴权头。
2. 验证 REST 端点（`GET /api/v1/workers`、`PUT/PATCH /api/v1/workers/{id}/taints`、`GET /api/v1/decisions`、
   `POST /api/v1/decisions/{id}/respond`、Task 状态读取）在未配置本地 `ProcessRegistryActor` 的情况下也能工作。
3. 使用真实 `nib/server.PublicHandler` 覆盖 Decision 归属/作用域/校验/响应合同/节点投影/非活跃 Run 过滤，以及 Workers 租约/队列/Drain 投影。
   同时覆盖 freshness 指令失效 TaskStateCache、taskless human trap 元数据经 scoped RunActor `ListDecisions` 富化、
   trap/arbitration 选项与 feedback 约束、arbitration expert opinion 与 `approve_e2` 指纹校验、写入路径元数据
   读取失败 fail-closed、`trap_answer`/`run_status` 响应字段、scoped 节点/缺失 run 404（含 task-linked）、非
   `PENDING` 重复回答 409、省略 `run_id` 的节点别名解析，以及 `DELETING`/`DELETED` run trap 回答冲突且卡片
   保持 `PENDING`。
4. 验证 `nib/client.APIError`（404/409/503/500）映射到既有 REST 状态码与错误体。
5. 运行 `go test ./internal/server/...`、`go run ./cmd/nibboundary ./nib/...` 与 `go run ./scripts/check-go-quality.go`。

## 4. 复杂度与质量门禁

- 所有函数保持 `funlen <= 80`、`gocognit <= 30`；必要时拆分为小型 helper（映射器、错误映射器、请求构造器）。
- 禁止 `//nolint` 绕过复杂度；仅在确有外部工具误报且带具体说明时使用。
