# 分片 196：提取零依赖纯 Go 核心任务模型 `nib/model`

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 B（纯类型提取与形式化工具链 `specgen` 改造）
> **前置依赖**：`193`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 新建零外部依赖（仅依赖 Go 标准库）的 `nib/model` 包，集中定义 `nib` 独立工作面的纯 Go 领域 DTO 与校验原语：
     - 3.1 节任务与身份模型：`OwnerRef`、`SecretRef`、`TaskSpec`、`ResourceRequest`、`ArtifactRef`、`TaskStatus`（11 态闭式枚举：`QUEUED`/`CLAIMING`/`LAUNCHING`/`RUNNING`/`WAITING_HUMAN`/`DECISION_ANSWERED`/`PAUSING`/`PAUSED`/`SUCCEEDED`/`FAILED`/`CANCELED`）；
     - 跨包共享纯 Go 结构体：`AllocatedDevice`、纯 Go `RetryPolicy` 与 JSON 配置结构；
     - 从 `nib/spec/taints.go:11-80` 抽离的纯 Go 污点校验原语：`MaxTaintsPerEntity`、`ValidateTaintToken`、`NormalizeTaints` 与 `Issue`；
  2. 在原路径（如 `nib/spec/taints.go`、`nib/provider` 等）保留真实类型别名（`type X = model.X`）与转发函数，确保现有调用方 100% 无缝编译与行为等价。
- **严禁触碰的禁区**：
  - `nib/model` **严禁**引入任何第三方包（`go list -deps ./nib/model` 必须仅含标准库），尤其严禁引用 `golden`、`hcl/v2`、`go-cty`、`sofa/internal/...`；
  - `TaskSpec` 与 `SecretRef` 严禁包含任何原始密钥明文字段；
  - 本片为纯类型提取，严禁顺手修改任何调度算法或 Actor 状态机逻辑。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/model/task.go` | 定义 `OwnerRef`、`SecretRef`、`TaskSpec`、`ResourceRequest`、`ArtifactRef`、`TaskStatus` 闭式枚举与确定性 `TaskID` 辅助函数 |
| Create | `nib/model/device.go`、`nib/model/retry.go`、`nib/model/taints.go` | 提取 `AllocatedDevice`、纯 Go `RetryPolicy`、以及 `MaxTaintsPerEntity`/`ValidateTaintToken`/`NormalizeTaints`/`Issue` |
| Create | `nib/model/*_test.go` | 覆盖 `TaskSpec` JSON 编解码、污点校验与 `nib/model` 零第三方依赖断言的单元测试 |
| Modify | `nib/spec/taints.go`、`nib/provider/*.go`（及原定义处） | 保留 `type` 别名与函数转发，保持旧系统完全兼容 |

---

## 3. 核心契约与验收标准

1. `go list -f '{{.Imports}}' ./nib/model` 与 `go list -deps ./nib/model` 仅包含 Go 标准库包。
2. `nib/model` 的全部导出类型与 3.1 节冻结定义字段名、JSON tag 100% 一致。
3. 现有 `sofa` 与 `nib` 全量单元测试 100% 原样通过。
4. 门禁验收：`go run scripts/check-go-quality.go`（含 `funlen <= 80`、`gocognit <= 30`、`nibboundary`）全绿。
