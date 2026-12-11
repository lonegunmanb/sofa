# 分片 185：抽出 `nib/worker/executor` SPI，解耦 `worker/daemon`

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-substrate-extraction-design.md](./nib-substrate-extraction-design.md)。
> **前置依赖**：`181`、`182`、`184`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 新建 `nib/worker/executor`，冻结 Worker 守护进程与领域执行器之间的消费侧接口：
     - `NodeExecutor`（执行单个节点任务）
     - `ActionExecutor`（执行后置 `action`）
     - `TrapPoller`（执行轮询类 `trap`）
     - `MergeExecutor`（可选领域扩展接口，仅 `sofa` 注册；`r42` 可不注册）
     - `SidecarHook` / `LiveSessionRegistry`（旁路只读提问的活跃会话登记与执行接口）
     - `ExecutionEnv`（向执行器注入已装配好的 `Sandbox`、`Harness`、`BlobStore`、`Redactor`、日记/检查点/决策/暂停回调）
  2. 重构 `internal/worker/daemon`，使其**不再直接 import** `internal/worker/runner`、`internal/action/runtime`、`internal/trap/runtime`、`internal/git`、`internal/worker/spec`，全部改为调用 `nib/worker/executor` 接口；
  3. 在 `sofa` 侧（`internal/worker/runner` 与 `internal/cli` 装配入口）提供 `SofaNodeExecutor` 等适配器并注入 `daemon`。
- **严禁触碰的禁区**：
  - 本片**不**将 `internal/worker/daemon` 迁入 `nib/`（留给 `186`），专注纯解耦以控制单切片风险；
  - 严禁改变任何 Dapr RPC 方法名、请求/响应 JSON 字段、槽位租约或 `selfFenceAndRotate` 逻辑。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/worker/executor/*.go` | 定义 `NodeExecutor`/`ActionExecutor`/`TrapPoller`/`MergeExecutor`/`ExecutionEnv` 与请求/响应 DTO 及单测 |
| Modify | `internal/worker/daemon/*.go` | 改用 `nib/worker/executor` 接口，彻底移除对 `worker/runner`、`action/runtime`、`trap/runtime`、`git` 的直接导入 |
| Modify | `internal/worker/runner/*.go`、`internal/cli/worker_cmd.go`、`internal/cli/server_cmd.go` | 实现并注入 `sofa` 执行器适配器 |

---

## 3. 核心契约与验收标准

1. `go list -f '{{.Imports}}' ./internal/worker/daemon` 中不再出现 `internal/worker/runner`、`internal/action/runtime`、`internal/trap/runtime`、`internal/git`、`internal/worker/spec`。
2. `internal/worker/daemon` 与 `internal/worker/runner` 全部单测与 Sidecar Ask 集成测试 100% 通过。
3. 门禁验收：`go run scripts/check-go-quality.go` 全绿，且 `nibboundary ./nib/...` 零告警。
