# 分片 197：切换 `registry` 与 `sandbox/runtime` 改引 `nib/model.AllocatedDevice`

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 B（纯类型提取与形式化工具链 `specgen` 改造）
> **前置依赖**：`196`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 将 `nib/actor/registry`（含 `nib/actor/registry/domain`）、`contracts/actors/registry_spec.go` 与 `nib/sandbox/runtime` 中对旧路径 `AllocatedDevice`（如来自 `nib/sandbox/spec` 或 `nib/plan` 的定义）全部切换为引用 `nib/model.AllocatedDevice`；
  2. 运行 `sofa-spec-gen` 重新生成 `nib/actor/gen/registry`，并运行 `scripts/verify-tla.sh` 验证 `ProcessRegistryActor` 既有 85,140 状态证明与 `proofs.lock.json` 保持全绿；
  3. 消除 `nib/actor/registry` 与 `nib/sandbox/runtime` 对即将迁回 `sofa/internal/` 的 `nib/sandbox/spec` 等 HCL 包的类型依赖，为阶段 C 剥离扫清障碍。
- **严禁触碰的禁区**：
  - 严禁手改 `nib/actor/gen/registry` 生成代码（铁律 11）；
  - 严禁在本片修改 `ProcessRegistryActor` 任何状态机、调度或协议行为（`SupportedExecutors` 与 `ClosedClaims` 留待阶段 D `202` 实施）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/actor/registry/*.go`、`nib/actor/registry/domain/*.go` | 切换 `AllocatedDevice` 导入至 `nib/model` |
| Modify | `contracts/actors/registry_spec.go` | 更新 `AllocatedDevice` 导入路径至 `nib/model` |
| Modify | `nib/actor/gen/registry/*` | 通过 `sofa-spec-gen` 重新生成（零行为语义变更） |
| Modify | `nib/sandbox/runtime/*.go` | 切换 `AllocatedDevice` 引用至 `nib/model`，切断对 HCL `sandbox/spec` 的多余依赖 |
| Modify | `verification/tla/generated/proofs.lock.json`（若生成文件指纹变化） | 经 `scripts/verify-tla.sh` 校验同步 |

---

## 3. 核心契约与验收标准

1. `nib/actor/registry`、`nib/actor/gen/registry` 与 `nib/sandbox/runtime` 不再从 HCL spec 包导入 `AllocatedDevice`。
2. `go run ./cmd/hookspurity ./nib/...` 零告警。
3. `scripts/verify-tla.sh` 校验 `ProcessRegistry` 与 `MergeRegistryCluster` 全绿。
4. 门禁验收：`go run scripts/check-go-quality.go` 全绿，旧系统全单测无回归。
