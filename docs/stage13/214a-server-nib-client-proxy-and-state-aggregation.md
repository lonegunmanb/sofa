# 分片 214a：`internal/server` 控制面 API 适配 `nib/client` 代理与状态聚合

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 G（`sofa` 双模式全面接入：内嵌 `--dev` 与外置 `--nib-endpoint`）
> **前置依赖**：`213d`。
> **工作量预算**：`C=2, B=2, L=3 (≈2.5k LOC), S=1, G=0 => SWU=8`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  解耦 `internal/server` HTTP/WS 控制面与本地 `ProcessRegistryActor` / 旧 `NodeActor` 的直连依赖，使其统一通过 `nib/client` 代理/聚合工作面信息，为 `214b` 双模式装配做好准备：
  1. 新建 `internal/server/nib_proxy.go`，封装通过 `nib/client` 查询/操作 Workers（列表、Taints、Drain）、Decisions（列表、提交回答）与 Task 运行状态的统一后端适配层；
  2. 在 `internal/server/server.go`、`internal/server/workers_handlers.go`、`internal/server/handlers.go` 与 `internal/server/state_cache.go` 中接入该代理层，确保内嵌模式与外置 `--nib-endpoint` 模式共用完全一致的 `nib/client` 路径（铁律 10）。
- **严禁触碰的禁区**：
  - 严禁为内嵌模式编写绕过 `nib/client` 的本地内存直调分支（铁律 10）；
  - 严禁在本片修改 `internal/cli/server_cmd.go` 启动入口（留待 `214b`）；
  - 严禁在本片顺手删除 `internal/legacy/...`（留待 `215c`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `internal/server/nib_proxy.go` | 基于 `nib/client` 实现 Workers、Decisions 与 Task 状态代理查询与写操作转发 |
| Modify | `internal/server/server.go`、`internal/server/state_cache.go` | 注入 `nib/client` 依赖并统一状态缓存读取路径 |
| Modify | `internal/server/workers_handlers.go`、`internal/server/handlers.go` | 将 Workers 与 Decisions REST 端点切至 `nib_proxy.go` |
| Create | `internal/server/nib_proxy_test.go` | 验证 Workers/Decisions/Task 状态 100% 经 `nib/client` 转发与错误处理 |

---

## 3. 核心契约与验收标准

1. `internal/server` 对 Workers、Decisions 与 Task 状态的 REST 查询/更新 100% 通过 `nib/client` 完成，不依赖进程内是否存在本地 `TaskActor`/`ProcessRegistryActor`。
2. 既有 REST API 契约（含状态码、JSON 字段与 WebSocket 事件投影）保持向后兼容。
3. 门禁验收：`go test ./internal/server/...` 与 `go run scripts/check-go-quality.go` 全绿。
