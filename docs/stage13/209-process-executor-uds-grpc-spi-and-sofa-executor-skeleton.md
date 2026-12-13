# 分片 209：本机 UDS + gRPC 执行器插件协议（`ProcessExecutor`）与 `cmd/sofa-executor` 骨架

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 F（异构插件 `ProcessExecutor`、Outbox/决策、纯资源调度与 UDS 网关）
> **前置依赖**：`207`、`208`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  落实设计文档 3.2 节最小可用版 `ProcessExecutor` 与 `cmd/sofa-executor` 装配路径，彻底打通独立 `nib worker`（零 `sofa/internal` 依赖）调度执行外部异构插件的闭环：
  1. **定义本机 UDS + gRPC 执行器插件协议（`pkg/nibexecutor/v1`）**：
     - 定义 `ExecutorPlugin` 服务：`Handshake`（返回该插件真实支持的执行器标识列表，如 `["sofa.worker.v1", "sofa.merge.v1"]`）、`Execute`（传入 `AssignedTask` 与反向 Runtime 回调 UDS 地址，流式返回心跳/进度或最终 `Outcome`）、`Cancel` / `Pause`；
     - 定义反向 `RuntimeService`（由 `nib worker` 宿主在本机 UDS 上向子进程暴露 `Sandboxes`/`LLMProxy`/`Sessions`/`Artifacts`/`Checkpoints`/`Events`/`Decisions` 能力，子进程不直接持有宿主密钥明文）；
  2. **实现最小可用 `ProcessExecutor`（位于 `nib/worker/executor/process`）**：
     - 由 `nib worker` 配置启动本地插件二进制，经本机 UDS（或 Windows 兼容命名管道/本地回环适配层）建立 gRPC 连接并执行 `Handshake()`；
     - **真实握手生成 `SupportedExecutors`（铁律 9）**：仅将 `Handshake()` 实际成功的执行器写入 Worker 上报的 `SupportedExecutors`；握手失败、超时或子进程崩溃退出的插件必须自动从可用执行器集合剔除并回收子进程，严禁静态宣称未就绪插件；
  3. **构建 `sofa` 仓独立薄插件二进制骨架 `cmd/sofa-executor`**：
     - 实现 `pkg/nibexecutor/v1` 服务端握手与执行分发骨架，声明支持 `sofa.worker.v1` 与 `sofa.merge.v1`（具体业务逻辑由阶段 G `212` 接入 `sofa/internal/worker/runner`）；
  4. 编写 `ProcessExecutor` 握手失败剔除、子进程崩溃回收、以及两台异构 `nib worker` 按 `SupportedExecutors` 精准分流调度的集成测试。
- **严禁触碰的禁区**：
  - 独立 `nib worker`（`cmd/nib` 与 `nib/...`）**严禁**导入 `sofa/internal/...`；
  - 本阶段不实现跨语言容器级 `OCIExecutor`（1.2 节 Out-of-Scope）；
  - 严禁通过 gRPC 向插件子进程传递未脱敏的原始 `SecretRefs` 明文（宿主侧按需代理消费）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `proto/nib/executor/v1/executor.proto`、`pkg/nibexecutor/v1/*.pb.go` | 定义并生成本机 UDS + gRPC 执行器与反向 Runtime 协议 |
| Create | `nib/worker/executor/process/*.go` | `ProcessExecutor` 实现（子进程拉起、UDS 传输、`Handshake()`、健康监控、崩溃回收与反向 `RuntimeService`） |
| Modify | `nib/worker/*.go`、`cmd/nib/worker_cmd.go` | 接入 `ProcessExecutor` 配置加载，聚合真实握手成功的 `SupportedExecutors` 上报 Registry |
| Create | `cmd/sofa-executor/main.go` | `sofa` 独立薄执行器插件二进制骨架（握手声明 `sofa.worker.v1` / `sofa.merge.v1`） |
| Create | `nib/worker/executor/process/*_test.go` | 握手失败剔除、子进程崩溃回收与异构 `SupportedExecutors` 筛选调度测试 |

---

## 3. 核心契约与验收标准

1. `go build ./cmd/sofa-executor` 与 `go build ./cmd/nib` 均编译成功；`go list -deps ./cmd/nib` 零 `sofa/internal/...`。
2. 插件二进制启动失败或 `Handshake()` 失败时，`nib worker` 不会将其列入 `SupportedExecutors`，且无僵尸子进程残留。
3. 异构集群测试中，仅注册 `r42.demo.v1` 的 Worker 不会收到 `sofa.worker.v1` 任务（`PlacementRejections.UnsupportedExecutor` 递增），任务精准落到握手成功的 Worker。
4. 门禁验收：`go run ./cmd/nibboundary ./nib/...` 与 `go run scripts/check-go-quality.go` 全绿。
