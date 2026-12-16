# 分片 213a：`MergeActor` 切换至 `nib/client` 驱动 `sofa.merge.v1` 与 TLA+ 锁再生

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 G（`sofa` 双模式全面接入：内嵌 `--dev` 与外置 `--nib-endpoint`）
> **前置依赖**：`207`、`212`。
> **工作量预算**：`C=2, B=2, L=3 (≈2.6k LOC), S=2, G=2 => SWU=11`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  改造 `MergeActor` 及其形式化规范，彻底移除对 `ProcessRegistryActor` 的直接槽位申请调用，改为 100% 经 `nib/client` 提交与追踪 `Executor: "sofa.merge.v1"` 任务：
  1. 更新 `contracts/actors/merge_spec.go` 与 `internal/actor/merge/{actor,control,types}.go`，将原先直连 `ProcessRegistryActor` 申请/释放租约的动作替换为通过 `nib/client` 提交 `model.TaskSpec`（`Executor: "sofa.merge.v1"`）并落实三步 `AckTaskTerminal` 终态确认时序（铁律 6、铁律 10）；
  2. 运行 `sofa-spec-gen` 重新生成 `internal/actor/gen/merge/` 与 TLA+ 模型，执行 `scripts/verify-tla.sh` 并同步更新 `verification/tla/generated/proofs.lock.json`（铁律 11）。
- **严禁触碰的禁区**：
  - 严禁手改 `internal/actor/gen/merge/` 生成代码（铁律 11）；
  - 严禁在 `MergeActor` 中保留任何绕过 `nib/client` 直连 `TaskActor` 或 `ProcessRegistryActor` 的内存捷径（铁律 10）；
  - 严禁在本片顺手改造 `RunActor` 或 `after_chain`（留待 `213b`–`213d`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `contracts/actors/merge_spec.go` | 移除直连 `ProcessRegistryActor` 槽位动作，改用 `nib/client` 驱动 `sofa.merge.v1` 与 `AckTaskTerminal` 语义 |
| Modify | `internal/actor/merge/actor.go` | 适配 `nib/client` 提交 `sofa.merge.v1` 任务与终态确认回调 |
| Modify | `internal/actor/merge/control.go`、`internal/actor/merge/types.go` | 对齐新任务请求/终态 DTO 字段 |
| Regenerate | `internal/actor/gen/merge/actor.go`、`internal/actor/gen/merge/effects.go`、`internal/actor/gen/merge/logic.go` | 由 `sofa-spec-gen` 自动再生（严禁手改） |
| Regenerate | `verification/tla/generated/Merge.tla`、`verification/tla/generated/proofs.lock.json` | 同步 TLA+ 生成模型与校验锁 |
| Modify | `internal/actor/merge/merge_test.go`、`internal/actor/gen/merge/merge_test.go` | 覆盖 `nib/client` 提交、三步 `AckTaskTerminal` 与零 Registry 直连断言 |

---

## 3. 核心契约与验收标准

1. `MergeActor`（含生成代码与规范）不再直接向 `ProcessRegistryActor` 申请/释放租约，全程通过 `nib/client` 提交 `sofa.merge.v1` 任务并在状态落盘后发送 `AckTaskTerminal`。
2. `scripts/verify-tla.sh` 全模型通过且 `verification/tla/generated/proofs.lock.json` 零漂移。
3. 门禁验收：`go test ./internal/actor/merge/... ./internal/actor/gen/merge/...` 与 `go run scripts/check-go-quality.go` 全绿。
