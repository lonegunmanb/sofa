# 分片 215b：外围控制面与辅助包解耦 `internal/legacy` 类型引用

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 H（删除旧实现、全套混沌转绿与跨仓接入总验收）
> **前置依赖**：`215a`。
> **工作量预算**：`C=2, B=3, L=3 (纯结构迁移与 import 解耦), S=1, G=0 => SWU=9`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  严格遵守铁律 2（纯结构搬迁与改行为物理分离），在删除 `internal/legacy/{node,worker}` 之前，先把仓库内所有非 `legacy` 包对 `internal/legacy/...` 的类型与过渡别名引用清零：
  1. 将仍被外围包复用的纯 DTO / 结构体定义从 `internal/legacy/node/types.go` 或 `internal/legacy/worker/...` 迁至对应的正式归属包（`internal/actor/run`、`internal/server`、`internal/worker/runner` 或 `nib/model`）；
  2. 机械切换 `internal/server`、`internal/mcpserver`、`internal/cli`、`internal/uidemo`、`internal/examples/minimal_domain`、`internal/worker/runner`、`internal/action/runtime`、`internal/git`、`internal/trap/spec` 与 `internal/actor/{run,merge,mergeapi}` 的 `import`，移除不再需要的过渡 `alias_nib.go` 引用，使 `internal/legacy/` 目录之外的所有包对 `internal/legacy/` 的引用数降为 `0`。
- **严禁触碰的禁区**：
  - 严禁在本片修改业务逻辑或状态机行为（铁律 2）；
  - 严禁在本片提前删除 `internal/legacy/node` 与 `internal/legacy/worker` 目录本体（留待 `215c` 干净删除）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/server/handlers.go`、`internal/server/diverge_handlers.go`、`internal/server/node_config.go`、`internal/server/server.go`、`internal/server/session_runtime.go`、`internal/server/sidecar_handlers.go`、`internal/server/state_cache.go`、`internal/server/ws_hub.go`、`internal/server/mcp_port.go`、`internal/server/mcp_write_port.go` | 将 `internal/legacy/...` DTO 引用切换至正式归属包 |
| Modify | `internal/mcpserver/tools_read.go`、`internal/mcpserver/tools_write.go`、`internal/mcpserver/types.go` | 消除 `internal/legacy/...` 导入 |
| Modify | `internal/cli/apply_cmd.go`、`internal/cli/ops_cmd.go`、`internal/cli/server_cmd.go`、`internal/cli/worker_cmd.go` | 消除 `internal/legacy/...` 导入 |
| Modify | `internal/uidemo/backend.go`、`internal/uidemo/fixtures.go`、`internal/uidemo/fixture_stage12.go`、`internal/uidemo/server.go`、`internal/examples/minimal_domain/backend.go`、`internal/examples/minimal_domain/executor.go`、`internal/examples/minimal_domain/gitadapter.go`、`internal/examples/minimal_domain/runtime.go` | 消除 `internal/legacy/...` 导入 |
| Modify | `internal/worker/runner/action_glue.go`、`internal/worker/runner/sofa_action_executor.go`、`internal/worker/runner/sofa_merge_executor.go`、`internal/worker/runner/sofa_node_executor.go`、`internal/worker/runner/sofa_sidecar_opener.go`、`internal/worker/runner/sofa_trap_poller.go`、`internal/worker/runner/worker_runner.go`、`internal/trap/spec/schema.go` | 消除 `internal/legacy/...` 导入 |
| Modify | `internal/actor/run/types.go`、`internal/actor/run/hooks.go`、`internal/actor/run/eval_hooks.go`、`internal/actor/run/node_ref_bridge.go`、`internal/actor/run/publication.go`、`internal/actor/run/task_dispatcher.go`、`internal/actor/run/sofahooks/hooks.go`、`internal/actor/mergeapi/types.go` | 承接必需 DTO 并消除 `internal/legacy/...` 导入 |

---

## 3. 核心契约与验收标准

1. 全仓除 `internal/legacy/**` 目录自身与 `*/alias_nib.go` 之外，检索 `internal/legacy/` 引用数为 `0`。
2. 门禁验收：`go build ./...`、`go test ./internal/server/... ./internal/mcpserver/... ./internal/cli/... ./internal/uidemo/... ./internal/worker/runner/...` 与 `go run scripts/check-go-quality.go` 全绿。
