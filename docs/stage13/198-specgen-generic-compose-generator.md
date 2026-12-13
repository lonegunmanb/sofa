# 分片 198：升级 `nib/specgen` 组合模型生成器（解耦 `MergeActor` 硬编码）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 B（纯类型提取与形式化工具链 `specgen` 改造）
> **前置依赖**：`197`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 改造 `nib/specgen/gen_compose.go` 与 `nib/specgen/gen_compose_template.go`，解除对 `MergeActor` 与 `ProcessRegistryActor` 专属变量名及交互骨架的硬编码；
  2. 使组合模型生成器能够以数据驱动方式支持以下三类组合规范（保持既有 `MergeRegistryCluster` 生成结果**零字节漂移**，同时精准支持阶段 D 所需的两类新组合模型）：
     - 既有：`MergeRegistryCluster`（`MergeActor` × `ProcessRegistryActor`）；
     - 新增类型 1：`TaskRegistryCluster`（`TaskActor` × `ProcessRegistryActor`，无时钟确定性 `ClosedClaims` 四性质验证）；
     - 新增类型 2：`ControllerTask`（上层 Controller × `TaskActor`，带离散逻辑时间推进与 16 类提交/完成/丢通知/确认/回收动作）；
  3. 补充 `nib/specgen` 单元测试，涵盖模板渲染、IR 校验、以及既有 `MergeRegistryCluster` 黄金输出零漂移比对。
- **严禁触碰的禁区**：
  - 严禁改变既有 `MergeRegistryCluster` 生成的 TLA+ 规范语义或引入无意义的字节漂移；
  - 严禁在本片提前编写阶段 D 的 `TaskActor` 业务代码；
  - 新增/重构函数严格满足 `.golangci.yml`（`funlen <= 80`、`gocognit <= 30`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/specgen/gen_compose.go` | 抽离通用组合拓扑 IR（参与方 Actor、消息通道、可选逻辑时钟、自定义不变量） |
| Modify | `nib/specgen/gen_compose_template.go` | 解除 `MergeActor` 硬编码，支持渲染 `MergeRegistryCluster`、`TaskRegistryCluster` 与 `ControllerTask` 组合 TLA+ 模型 |
| Create/Modify | `nib/specgen/gen_compose_test.go` | 覆盖 `MergeRegistryCluster` 零字节漂移测试与两类新组合模型骨架渲染单测 |

---

## 3. 核心契约与验收标准

1. 运行 `sofa-spec-gen` 对既有 `MergeRegistryCluster` 重新生成，输出与改造前零字节漂移，`scripts/verify-tla.sh` 全绿。
2. `nib/specgen` 单测验证能够正确解析并生成通用双 Actor 组合模型及带逻辑时钟的上下层组合模型。
3. 门禁验收：`go test ./nib/specgen/...` 与 `go run scripts/check-go-quality.go` 全绿。
