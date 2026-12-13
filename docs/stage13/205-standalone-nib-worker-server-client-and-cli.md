# 分片 205：独立 `nib` 工作面最小栈（`nib/worker` + `nib/server` + `nib/client` + `cmd/nib`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 E（独立 `nib` 最小工作面服务 — 首个核心里程碑）
> **前置依赖**：`204`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在彻底净空且受 `[NIB001]` + `[NIB002]` 保护的 `nib/` 中，按 `.golangci.yml`（`funlen <= 80`、`gocognit <= 30`）新建零 HCL、零 DAG、零 Git 依赖的独立最小工作面服务闭环：
  1. **`nib/worker/executor`**：定义 3.2 节冻结的统一执行器 SPI：
     - `TaskExecutor`（`Execute(ctx context.Context, task AssignedTask, rt Runtime) (Outcome, error)`）
     - `Runtime`（`Sandboxes()`, `LLMProxy()`, `Sessions()`, `Artifacts()`, `Checkpoints()`, `Events()`, `Decisions()`, `PauseRequested()`）
     - `BuiltinExecutor` 注册与分发封装（供阶段 E 里程碑与后续 `--dev` 内嵌共置使用）；
  2. **`nib/worker/`（轻量通用 `TaskWorker`）**：
     - 向 `ProcessRegistryActor` 注册真实已完成的 `SupportedExecutors`（仅上报实际完成注册的执行器，铁律 9）、定期心跳、响应控制面 `Ping`、接收任务派发、驱动 `TaskExecutor` 执行、提交二阶段检查点（携带 `(Generation, Attempt, LeaseID, CheckpointSeq)`）与终态结果，以及 `selfFence` 隔离；
  3. **`nib/server/`（纯工作面 HTTP/WS 服务）**：
     - 仅承载 `nib` 通用工作面路由：`Tasks`（提交/查询/暂停/恢复/取消/`AckTaskTerminal`）、`Workers`（查询/污点）、`Decisions`（查询/回答）、`Blobs`（预签名读写）、`WS` 事件流；
     - 挂载 `nib/actor/gen/task` 与 `nib/actor/gen/registry`；
  4. **`nib/client/`（标准 Go SDK）**：
     - 提供 `SubmitTask`、`GetTask`、`PauseTask`、`ResumeTask`、`CancelTask`、`AckTaskTerminal`、`ListWorkers`、`WatchEvents` 等强类型客户端方法（后续 `sofa` 内嵌 `--dev` 与外置 `--nib-endpoint` 均统一走此客户端）；
  5. **`cmd/nib`（独立二进制入口）**：
     - 提供 `nib server` 与 `nib worker` 子命令，支持独立配置持久化 State Store（如 SQLite/Redis）、Pub/Sub 与对象存储（LocalStore / VersityGW S3），完全不导入 `sofa/internal/...`。
- **严禁触碰的禁区**：
  - `cmd/nib` 与 `nib/...` **严禁**导入任何 `sofa/internal/...`、`golden`、`hcl/v2`、`go-cty` 或 Git 包；
  - 严禁在本片顺手实现 `ProcessExecutor`（`209`）、256 纯资源调度（`210`）或 UDS 模型网关（`211`）；
  - 所有生产函数严格遵守 `funlen <= 80`、`gocognit <= 30`（铁律 1）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/worker/executor/*.go` | `TaskExecutor`、`Runtime`、`AssignedTask`、`Outcome` SPI 与 `BuiltinExecutor` 注册表 |
| Create | `nib/worker/*.go` | 轻量模块化 `TaskWorker`（注册、心跳、Ping、任务执行循环、二阶段检查点上报与结算） |
| Create/Modify | `nib/server/*.go` | 纯工作面 HTTP/WS 路由（Tasks/Workers/Decisions/Blobs/WS）与 Actor 宿主装配 |
| Create | `nib/client/*.go` | 标准 `nib/client` Go SDK |
| Create | `cmd/nib/main.go`、`cmd/nib/{server,worker}_cmd.go` | 独立 `nib server` 与 `nib worker` CLI 入口 |
| Create | `nib/worker/*_test.go`、`nib/server/*_test.go`、`nib/client/*_test.go` | 单元与内存联调测试 |

---

## 3. 核心契约与验收标准

1. `go build ./cmd/nib` 成功生成独立二进制，且 `go list -deps ./cmd/nib` 零 `sofa/internal/...`、零 `golden`、零 `hcl/v2`、零 `go-cty`。
2. `nib worker` 上报的 `SupportedExecutors` 严格来自进程内已完成注册的 `BuiltinExecutor` 实例列表。
3. 门禁验收：`go test ./nib/worker/... ./nib/server/... ./nib/client/...`、`go run ./cmd/nibboundary ./nib/...`（`[NIB001]` + `[NIB002]`）与 `go run scripts/check-go-quality.go` 全绿。
