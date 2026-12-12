# 分片 198：跨 Actor 组合验证 `NodeRegistryCluster`（`NodeActor` × `ProcessRegistryActor`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [node-actor-formal-verification-design.md](./node-actor-formal-verification-design.md)。
> **参考样例**：直接对照 [contracts/actors/merge_registry_compose.go](file:///d:/project/sofa/contracts/actors/merge_registry_compose.go)、[internal/specgen/compose.go](file:///d:/project/sofa/internal/specgen/compose.go)、[internal/specgen/gen_compose.go](file:///d:/project/sofa/internal/specgen/gen_compose.go) 与 [internal/specgen/formal_compose_test.go](file:///d:/project/sofa/internal/specgen/formal_compose_test.go)。
> **前置依赖**：`193`（可与 `194`–`197` 并行，或在 `197` 之后按序执行）。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 审计并扩展 `internal/specgen/compose.go`、`internal/specgen/gen_compose.go` 与新增 `internal/specgen/gen_compose_node_template.go`，使 `sofa-spec-gen --compose` 支持按参与 Actor 组合（`MergeActor + ProcessRegistryActor` vs `NodeActor + ProcessRegistryActor`）分发对应冻结集群模板，**对现有 `MergeRegistryCluster.{tla,cfg}` 保持字节级零变动**；
  2. 新建 `contracts/actors/node_registry_compose.go`，以 Go 编译期类型锚定方式声明 `NodeActor` × `ProcessRegistryActor` 交互拓扑：
     - 3 条同步 RPC 边：`NodeEffects.ClaimSlot` → `Registry.OnClaimSlot`（`AllowTransientError(false)`）、`NodeEffects.ReleaseClaim` → `Registry.OnReleaseSlot`（`AllowTransientError(true)`）、`NodeEffects.ReportSuspect` → `Registry.OnReportSuspect`（`AllowTransientError(true)`）；
     - 1 条消费型 Outbox 边：`ProcessRegistryActor` `REGISTRY_TO_OWNER` → `NodeActor.OnWorkerDead`；
     - 重点建模 `NodeActor` 特有的 **协作暂停 `PausePending` × `WorkerDead` × `ClaimSlot` 竞态**；
  3. 生成 `verification/tla/generated/NodeRegistryCluster.{tla,cfg}` 并刷新 `verification/tla/generated/proofs.lock.json`；
  4. 在 `internal/specgen/formal_compose_test.go` 中新增 `NodeRegistryCluster` 正控测试与 1 个负控测试（故意在集群模板的 `PausePending` 抢槽取消分支漏掉入队 `PendingReleases`，断言 TLC 立即反驳 `ClusterLive_NoLeakedNodeClaimWhenIdle`）。
- **严禁触碰的禁区**：
  - **严禁修改** `verification/tla/generated/MergeRegistryCluster.{tla,cfg}` 的内容或其 `artifact_sha256`（必须 100% 字节级兼容）；
  - **严禁修改** `contracts/actors/merge_spec.go`、`contracts/actors/registry_spec.go` 与任何生产 Actor 代码。

---

## 2. 保姆级实现规格

### 2.1 `internal/specgen/compose.go` & `gen_compose.go` 最小化路由扩展

当前 `gen_compose.go` 将所有 `--compose` 固定渲染到 `composeModuleTemplate`（硬编码 `MergeRegistryCluster`）。只需做最小、最清晰的分支路由：
1. 在 `ComposeUnit` 上增加 `Kind string`（由参与的 `Specs` 列表自动识别，或在 `//sofa:compose` 头可选声明 `kind=merge_registry|node_registry`）：
   - 包含 `merge_spec.go` + `registry_spec.go` → `ComposeKindMergeRegistry`（走原有 `composeModuleTemplate` 与校验逻辑，100% 不动）；
   - 包含 `node_spec.go` + `registry_spec.go` → `ComposeKindNodeRegistry`（走新增 `nodeRegistryComposeTemplate` 与 `validateNodeRegistry()`）。
2. `validateNodeRegistry()` 必须强制校验：
   - `NodeEffects` 上存在 `ClaimSlot`、`ReleaseClaim`、`ReportSuspect`；
   - `WireRPC` 与 `WireOutbox("ProcessRegistryActor", "REGISTRY_TO_OWNER", "NodeActor", "OnWorkerDead")` 全部存在；
   - `//tla:model_set Workers`、`Claims` 及 `//tla:bound MaxOutbox`、`MaxFaults`、`MaxEpoch` 均已声明；
   - `//tla:wire_reply ClaimSlot`、`ReleaseSlot`、`ReportSuspect` 均已声明。

### 2.2 `contracts/actors/node_registry_compose.go` 头部与核心不变式

```go
package actors

import (
	"github.com/lonegunmanb/sofa/internal/actorspec"
)

//sofa:compose name=NodeRegistryCluster specs=node_spec.go,registry_spec.go
//tla:model_set Workers = {w1}
//tla:model_set Claims = {c1, c2}
//tla:bound MaxEpoch = 2
//tla:bound MaxOutbox = 2
//tla:bound MaxFaults = 1
//tla:wire_reply ClaimSlot = {Granted, Saturated}
//tla:wire_reply ReleaseSlot = {Freed, Failed}
//tla:wire_reply ReportSuspect = {Marked}
```

- 直接复用同包 `contracts/actors/merge_registry_compose.go` 中已定义的 `RegistryActorBindings` 与 `ClusterEnv`（**不要重复定义同名结构体导致编译报错**！）。
- 定义 `ComposeNodeAndRegistry(c *actorspec.ClusterCtx, node NodeEffects, reg RegistryActorBindings)`：
  - `actorspec.WireRPC(c, node.ClaimSlot, reg.OnClaimSlot, actorspec.AllowTransientError(false))`
  - `actorspec.WireRPC(c, node.ReleaseClaim, reg.OnReleaseSlot, actorspec.AllowTransientError(true))`
  - `actorspec.WireRPC(c, node.ReportSuspect, reg.OnReportSuspect, actorspec.AllowTransientError(true))`
  - `actorspec.WireOutbox(c, "ProcessRegistryActor", "REGISTRY_TO_OWNER", "NodeActor", "OnWorkerDead")`
- 声明 2 条集群性质：
  - `ClusterInv_NodeActiveClaimConsistent(node NodeCtrl, reg RegistryCtrl) bool`
  - `ClusterLive_NoLeakedNodeClaimWhenIdle(node NodeCtrl, reg RegistryCtrl, env ClusterEnv) bool`

### 2.3 `gen_compose_node_template.go` 必须覆盖的关键交错
1. `NodeActor` 发起 `ClaimSlot` 在途期间收到 `PauseNode(Force=false|true)` → 收到 `Granted` 响应后必须将 claim 放入 `pendingReleases` 而不是丢弃；
2. `NodeActor` 在 `RUNNING` + `PausePending=true` 时收到 `REGISTRY_TO_OWNER` 的 `WorkerDead` → 必须结算为 `PAUSED`（绝不重排 `QUEUED_SLOT`）且将 claim 放入 `pendingReleases`；
3. `ReleaseSlot` 遇到有界瞬态故障（`faults < MaxFaults`）→ 留在 `pendingReleases` 并由弱公平 `WF_vars(NodeSweepRelease)` 最终释放；
4. TLC 状态数控制在 `< 50,000`，确保 CI 执行耗时在数秒内。

---

## 3. 精确修改文件清单

| 操作 | 相对路径 | 职责说明 |
| :---: | :--- | :--- |
| Modify | `internal/specgen/compose.go`<br/>`internal/specgen/gen_compose.go` | 支持 `ComposeKindNodeRegistry` 识别、校验与模板分发（原 `MergeRegistryCluster` 零回归） |
| Create | `internal/specgen/gen_compose_node_template.go` | `NodeRegistryCluster` 冻结 TLA+ 集群模板 |
| Create | `contracts/actors/node_registry_compose.go` | `NodeActor` × `ProcessRegistryActor` 编译期类型锚定组合规范 |
| Generate | `verification/tla/generated/NodeRegistryCluster.tla`<br/>`verification/tla/generated/NodeRegistryCluster.cfg`<br/>`verification/tla/generated/proofs.lock.json` | 集群 TLA+ 模型与更新后的指纹账本 |
| Modify | `internal/specgen/gen_compose_test.go`<br/>`internal/specgen/formal_compose_test.go` | 补充 `NodeRegistryCluster` 生成单测、正控与负控 TLC 测试 |

---

## 4. 逐条验收命令（全部绿灯方可提交）

```powershell
# 1. 生成 NodeRegistryCluster 并刷新账本
go run ./cmd/sofa-spec-gen --spec contracts/actors/node_spec.go --spec contracts/actors/registry_spec.go --compose contracts/actors/node_registry_compose.go --tla-out verification/tla/generated --verify --update-lock

# 2. 确认 MergeRegistryCluster 零 diff 且全部 4 个模型账本一致
git diff --exit-code verification/tla/generated/MergeRegistryCluster.tla verification/tla/generated/MergeRegistryCluster.cfg
go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go --spec contracts/actors/registry_spec.go --spec contracts/actors/node_spec.go --compose contracts/actors/merge_registry_compose.go --compose contracts/actors/node_registry_compose.go --tla-out verification/tla/generated --check-lock

# 3. 运行 specgen 单测与 formal 组合正/负控测试
go test -race -count=1 ./internal/specgen/...
go test -tags formal -count=1 ./internal/specgen/... -run TestFormal -v

# 4. 全仓质量检查
go run scripts/check-go-quality.go
```
