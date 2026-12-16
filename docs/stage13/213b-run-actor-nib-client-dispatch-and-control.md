# 分片 213b：`RunActor` 任务提交与控制面切换至 `nib/client`（移除 `OnWorkerDead` 自发重派）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 G（`sofa` 双模式全面接入：内嵌 `--dev` 与外置 `--nib-endpoint`）
> **前置依赖**：`207`、`212`。
> **工作量预算**：`C=3, B=2, L=3 (≈2.5k LOC), S=2, G=0 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在 `internal/actor/run` 中建立纯 `nib/client` 任务派发与控制桥接，让 `RunActor` 的节点派发与生命周期控制全面通过 `nib/client` 驱动，并移除错误的 Worker 失联自发重派耦合：
  1. 新建 `internal/actor/run/nib_task_bridge.go`，负责为工作节点与独立 QC 构造纯 Go `model.TaskSpec`（确定性 `TaskID`、`Executor: "sofa.worker.v1"`、`SecretRefs`、`Resources`、`Payload`），经 `nib/client` 执行 `SubmitTask`、`PauseTask`、`ResumeTask`（携带 `(ControlVersion, DecisionID)` 双键栅栏，铁律 8）与 `CancelTask`（铁律 10）；
  2. 在 `internal/actor/run/run_actor.go` 与 `internal/actor/run/types.go` 中接入该桥接，移除 `OnWorkerDead` 自发重派路径（Worker 失联换机完全由 `nib.TaskActor` 通过 `Attempt++` 自治接管，上层仅关注 `Generation` 级状态）。
- **严禁触碰的禁区**：
  - 严禁在 `RunActor` 中保留绕过 `nib/client` 直连 `TaskActor` 或 `ProcessRegistryActor` 的内存捷径（铁律 10）；
  - 严禁在本片修改 `MergeActor`（属 `213a`）、`AckTaskTerminal` 7 天超期裁决与 `Diverge`（属 `213c`）或 `after_chain` 占槽 Trap（属 `213d`）；
  - 新增函数严格满足 `.golangci.yml`（`funlen <= 80`、`gocognit <= 30`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `internal/actor/run/nib_task_bridge.go` | 封装 `model.TaskSpec` 构造与 `nib/client` 的 `SubmitTask`/`PauseTask`/`ResumeTask`/`CancelTask` 调用 |
| Modify | `internal/actor/run/run_actor.go` | 将节点派发、暂停/双键恢复、取消入口切至 `nib_task_bridge.go`，移除 `OnWorkerDead` 自发重派 |
| Modify | `internal/actor/run/types.go` | 增加 `Generation` / `ControlVersion` / `TaskID` 追踪字段 |
| Create | `internal/actor/run/nib_task_bridge_test.go` | 覆盖 `TaskSpec` 确定性生成、双键 `ResumeTask` 校验与 `OnWorkerDead` 不触发上层重派断言 |

---

## 3. 核心契约与验收标准

1. `RunActor` 所有节点提交、暂停、双键恢复与取消 100% 经 `nib/client` 发出，`TaskSpec` 不含明文密钥。
2. `RunActor` 不再监听或执行 `OnWorkerDead` 自发重派逻辑。
3. 门禁验收：`go test ./internal/actor/run/... -run 'TestNibTaskBridge|TestPause|TestRun'` 与 `go run scripts/check-go-quality.go` 全绿。
