# 分片 212：基于新 `TaskExecutor` SPI 的 `sofa.worker.v1` 与 `sofa.merge.v1` 实现

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 G（`sofa` 双模式全面接入：内嵌 `--dev` 与外置 `--nib-endpoint`）
> **前置依赖**：`209`、`211`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在 `sofa/internal/worker/runner` 中实现基于新 `nib/worker/executor.TaskExecutor` + `Runtime` SPI 的两大业务执行器，同时无缝对接 `cmd/sofa-executor`（外置 `ProcessExecutor` 模式）与 `BuiltinExecutor`（内嵌 `--dev` 模式）：
  1. **`sofa.worker.v1` 执行器**：
     - 解析 `TaskSpec.Payload` 中的 `sofa` 专属运行载荷（Git 仓库、`BaseSHA`、工作/QC 提示词、工具配置等，保持 `nib` 层对其完全不透明）；
     - **双维物理前缀隔离（4.1 节）**：所有远端检查点分支、候选分支与 Blob 路径严格隔离在 `g{Generation}-a{Attempt}` 前缀下，确保旧 Attempt 预签名 URL 迟到写入绝不覆盖新 Attempt 成果；
     - **存量职责精准承接（2.4 节）**：
       - 执行器内部 Gatekeeper 自检修订循环（单次 Attempt 内部闭环，不新建 `Task`）；
       - 人类提问挂起（Checkpoint-and-Exit）与 `Runtime.Decisions()` 留言插话排空注入会话；
       - 通过 `Runtime.Sessions()` 接入 Sidecar Ask 原生会话 Fork、配额与 `StallWatchdog`；
       - 通过 `Runtime.PauseRequested()` 响应协作暂停并保存二阶段检查点；
       - 通过 `Runtime.LLMProxy()` 与 `SecretRefs`（`git_cred_helper` / `llm_proxy`）实现容器零明文凭据执行；
  2. **`sofa.merge.v1` 执行器**：
     - 实现代码合并、冲突检查与合并产物发布，严格遵循 `(Generation, Attempt, LeaseID)` 围栏与双维分支隔离；
  3. 将 `sofa.worker.v1` 与 `sofa.merge.v1` 接入 `cmd/sofa-executor`（替换 `209` 骨架）以及供 `--dev` 使用的 `BuiltinExecutor` 注册工厂。
- **严禁触碰的禁区**：
  - 严禁在本片提前删除 `sofa/internal/legacy/{node,worker}`（留待阶段 H `215` 逐项核对无遗漏后删除）；
  - 严禁把任何 `sofa` Git/HCL 逻辑反向渗入 `nib/...`；
  - 新增函数严格满足 `.golangci.yml`（`funlen <= 80`、`gocognit <= 30`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create/Modify | `internal/worker/runner/sofa_worker_executor.go` | 实现 `sofa.worker.v1`（双维分支 `g{Gen}-a{Attempt}`、内部 Gatekeeper 循环、留言排空、Sidecar Ask、协作暂停） |
| Create/Modify | `internal/worker/runner/sofa_merge_executor.go` | 实现 `sofa.merge.v1` 执行器 |
| Modify | `cmd/sofa-executor/main.go` | 注册真实 `sofa.worker.v1` 与 `sofa.merge.v1` 实现 |
| Create | `internal/worker/runner/sofa_executors_test.go` | `sofa.worker.v1` 与 `sofa.merge.v1` 单元与集成测试（覆盖双维分支前缀、Gatekeeper 循环、留言排空、暂停检查点） |

---

## 3. 核心契约与验收标准

1. `sofa.worker.v1` 与 `sofa.merge.v1` 均完整实现 `nib/worker/executor.TaskExecutor`，并可通过 `BuiltinExecutor` 与 `cmd/sofa-executor` 两种方式运行。
2. 所有 Git 检查点分支与制品路径强制包含 `g{Generation}-a{Attempt}` 双维前缀，单测断言不同 Attempt 物理互不覆盖。
3. 门禁验收：`go test ./internal/worker/runner/...`、`go build ./cmd/sofa-executor` 与 `go run scripts/check-go-quality.go` 全绿。
