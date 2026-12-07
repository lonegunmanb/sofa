# 分片 129：里程碑 M2b —— `--compose` 跨组件联合分簇编译（`MergeActor` ⨯ `ProcessRegistryActor`）与按需 CI 门禁

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [model-driven-actor-codegen-design.md](./model-driven-actor-codegen-design.md) §2、§5。
> **前置依赖**：`127`（`MergeActor` 规格与替换完成）、`128`（`ProcessRegistryActor` 规格与替换完成）。

---

## 1. 目标与严格边界

在分片 `127` 与 `128` 各自独立跑通单组件验证时，`MergeActor` 把外部 `ClaimSlot` / `ReleaseSlot` 当作随机返回成功/失败的黑盒环境，而 `ProcessRegistryActor` 把外部借还机器请求当作随机环境注入。

本收官分片实现 **`cmd/sofa-spec-gen --compose`** 跨组件联合编译器，把 `contracts/actors/merge_spec.go` 与 `contracts/actors/registry_spec.go` **闭合拼接为一张联合状态图 `MergeRegistryCluster.tla`**，并配齐按需触发的 CI / 本地验证脚本，数学级端到端证明：
- 当 `MergeActor` 在锁外 `ClaimSlot` 途中遭遇 `CancelByRun`、或者 `LaunchWorker` 拒收触发回滚释放、或者 `ProcessRegistryActor` 机器突然 `DEAD` 发出 `OnWorkerDead` 异步通知时，**两边的租约账本最终必然严格对齐，绝不出现“调度中心以为租约还在占用、合并队列以为早就还了”的永久坑位泄漏，也绝不出现两个任务共用同一租约的脑裂**！

---

## 2. 精确文件清单

| 操作 | 相对路径 | 包名 | 职责说明 |
| :---: | :--- | :--- | :--- |
| Create | `internal/actorspec/compose.go` | `actorspec` | 仅供联合规格文件使用的编译期绑定标记（`BindRPC`、`BindOutbox`、`ClusterImplies`） |
| Create | `contracts/actors/merge_registry_compose.go` | `actors` | 声明 `MergeActor` 与 `ProcessRegistryActor` 的联合常量池、RPC/Outbox 连线关系与跨组件全局不变量/活性断言 |
| Create | `internal/specgen/gen_compose.go` | `specgen` | 多 `ActorSpecIR` 联合 TLA+ 编译器：命名空间隔离状态变量、融合同步 `Effects` RPC 调用与共享异步 `network` Outbox 投递 |
| Create | `internal/specgen/gen_compose_test.go` | `specgen_test` | Tier 1 纯 Go 单测（校验生成的联合 `.tla`/`.cfg` 结构） |
| Create | `internal/specgen/formal_compose_test.go` | `specgen_test` | `//go:build formal`：运行容器化 TLC 穷举验证 `MergeRegistryCluster.tla` + 跨组件漏释放租约的负向对照测试 |
| Modify | `cmd/sofa-spec-gen/main.go` | `main` | 接入 `--compose <compose_spec.go> --tla-out <prefix>` |
| Generate | `verification/tla/generated/MergeRegistryCluster.tla`、`.cfg` | TLA+ | 生成的跨组件双人联调模型与配置 |
| Modify | `scripts/verify-tla.ps1`、`scripts/verify-tla.sh` | 脚本 | 汇总一键重生成漂移检查 + `hookspurity` + 三个 TLA+ 模型（`Merge`、`ProcessRegistry`、`MergeRegistryCluster`）全量容器化检验 |
| Create | `.github/workflows/formal-actor-specs.yml` | YAML | GitHub Actions 按路径变更（`contracts/actors/**`、`internal/actorspec/**`、`internal/specgen/**`、`verification/tla/**`）按需挂载 Temurin JRE 21 运行 TLC 门禁 |

---

## 3. 保姆级实现细则

### 3.1 联合规格声明（`contracts/actors/merge_registry_compose.go`）

通过标准 Go 代码将两个组件的模型集合对齐并声明连接边，无需发明新配置文件格式：

```go
//sofa:compose name=MergeRegistryCluster specs=merge_spec.go,registry_spec.go
package actors

import "github.com/lonegunmanb/sofa/internal/actorspec"

func ComposeMergeAndRegistry(c *actorspec.ClusterCtx) {
    // 1) 将 MergeEffects 的外部慢调用闭合绑定到 ProcessRegistryActor 的对应动作（不再由环境盲猜随机结果，而是真实扣减/归还调度中心账本！）
    c.BindRPC("MergeActor", "MergeEffects.ClaimSlot", "ProcessRegistryActor", "OnClaimSlot")
    c.BindRPC("MergeActor", "MergeEffects.ReleaseClaim", "ProcessRegistryActor", "OnReleaseSlot")
    c.BindRPC("MergeActor", "MergeEffects.ReleaseAndSuspect", "ProcessRegistryActor", "OnReleaseAndSuspect")

    // 2) 将 ProcessRegistryActor 发出的 REGISTRY_TO_OWNER Outbox 消息闭合路由到 MergeActor.OnWorkerDead
    c.BindOutbox("ProcessRegistryActor", "REGISTRY_TO_OWNER", "MergeActor", "OnWorkerDead")
}

// 跨组件全局安全不变量：若 MergeActor 认为自己正持有租约 l 处于 InFlight，
// 则要么调度中心账本中 LeaseWorker[l] 非空，要么网络/Outbox 中正躺着发给该租约的 OnWorkerDead 通知！
func ClusterInv_InFlightLeaseBackedOrNotified(m MergeCtrl, r RegistryCtrl) bool {
    // 由 gen_compose 展开为跨 state_merge 与 state_registry + network + outbox_registry 的联合谓词
    ...
}

// 跨组件全局活性断言：若所有排队与在途任务均已结束或取消，调度中心中不能残留任何无人认领的孤儿租约！
func ClusterLive_NoLeakedLeaseWhenIdle(m MergeCtrl, r RegistryCtrl) bool {
    ...
}
```

### 3.2 `gen_compose.go` 联合 TLA+ 合成规则（4 步法）

1. **状态变量加角色前缀防冲突**：
   - 将单组件顶层变量重命名为：`state_merge`, `outbox_merge`, `reminders_merge`, `sf_try_dispatch_pc`, ... 与 `state_registry`, `outbox_registry`, `reminders_registry`，共享同一个无序乱序网络集合 `network`！
2. **同步 `BindRPC` 合取融合**：
   - 在单组件 `Merge.tla` 中，`TryDispatch` 调 `ClaimSlot` 的返回是环境非确定性猜一个 `ClaimGranted \/ ClaimSaturated`；
   - 在联合 `MergeRegistryCluster.tla` 中，命中 `BindRPC` 的步骤直接与 `ProcessRegistryActor` 的 `OnClaimSlot(req)` 谓词做**逻辑合取（`/\`）**：只有当 `state_registry` 真的有 `HEALTHY` 空闲机器并同步执行 `state_registry' = [state_registry EXCEPT ...]` 扣掉坑位时，`MergeActor` 才能拿到 `ClaimGranted` 推进到下一阶段！同时 `state_merge` 保持当前阶段对应更新，其余未涉及的子系统变量自动归入 `UNCHANGED`。
3. **异步 `BindOutbox` 经共享 `network` 乱序路由**：
   - `FlushOutbox_Registry` 将 `outbox_registry` 队首放入共享 `network`；
   - `Deliver_OnWorkerDead` 从 `network` 非确定性取出消息喂给 `MergeActor.OnWorkerDead`（保留网络延迟、乱序与重投特性！）。
4. **控制联合模型规模（30 秒内跑完！）**：
   - 在 `MergeRegistryCluster.cfg` 中取最小完备对称集：`Workers = {w1}`（或 `{w1, w2}`，`MaxSlots = 1`）、`Tickets = {t1, t2}`、`Leases = {l1, l2}`、`MaxQueue = 2`、`MaxEpoch = 1`，确保联合状态空间控制在几十万状态以内，容器多核并行 30 秒内跑完！

### 3.3 按需触发的 GitHub Actions 工作流（`.github/workflows/formal-actor-specs.yml`）

- 触发条件 `on.push.paths` 与 `on.pull_request.paths` 严格限定为：
  - `contracts/actors/**`
  - `internal/actorspec/**`
  - `internal/specgen/**`
  - `tools/linters/hookspurity/**`
  - `verification/tla/**`
  - `.github/workflows/formal-actor-specs.yml`
- Job 步骤：Checkout → Setup Go → Setup Java（`actions/setup-java@v4`，`distribution: temurin`，`java-version: '21'`）→ 运行 `./scripts/fetch-tla2tools.sh` → 运行生成漂移门禁 `git diff --exit-code` → 运行 `go run ./cmd/hookspurity ./internal/actor/...` → 对 `Merge.tla`、`ProcessRegistry.tla`、`MergeRegistryCluster.tla` 依次执行 `tlc2.TLC -deadlock -workers auto`。

---

## 4. 最终全阶段收官验收门禁脚本（退出码必须全为 `0`）

完成本分片后，执行以下完整门禁清单，全部通过即宣告阶段九圆满收官：

```powershell
# 1. 重新执行全部双端生成与联合编译，断言工作区零手改漂移
go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go --go-out internal/actor/merge --tla-out verification/tla/generated/Merge
go run ./cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --go-out internal/actor/registry --tla-out verification/tla/generated/ProcessRegistry
go run ./cmd/sofa-spec-gen --compose contracts/actors/merge_registry_compose.go --tla-out verification/tla/generated/MergeRegistryCluster
git diff --exit-code internal/actor/ verification/tla/generated/

# 2. 存量红线保护核查（其余 6 个控制面 Actor 与 wontonsched 零修改）
git diff --exit-code internal/actor/run/ internal/actor/node/ internal/actor/config/ internal/actor/mcpjournal/ internal/third_party/wontonsched/

# 3. 领域包静态纯度检查（零告警）
go run ./cmd/hookspurity ./internal/actor/...

# 4. 全仓常规回归测试与 TLA 轨迹测试（零外部容器依赖）
go vet ./...
go test ./... -count=1
go test -tags with_tla ./internal/actor/merge/... ./internal/actor/registry/... -count=1

# 5. 容器化官方 TLC 三模型全量穷举验证（单组件 + 跨组件联调 + 负向对照全通过）
powershell -ExecutionPolicy Bypass -File ./scripts/verify-tla.ps1
go test -v -tags formal ./internal/specgen/... ./internal/actor/merge/... ./internal/actor/registry/... -count=1
```
