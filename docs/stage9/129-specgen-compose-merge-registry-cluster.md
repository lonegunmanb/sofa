# 分片 129：里程碑 M2b —— `--compose` 跨组件在途通道分簇编译（`MergeActor` ⨯ `ProcessRegistryActor`）与全路径 CI 门禁

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [model-driven-actor-codegen-design.md](./model-driven-actor-codegen-design.md) §2、§5。
> **前置依赖**：`127`（`MergeActor` 规格与替换完成）、`128`（`ProcessRegistryActor` 规格与替换完成）。

---

## 1. 目标与严格边界

本收官分片实现 **`cmd/sofa-spec-gen --compose`** 跨组件联合编译器，把 `contracts/actors/merge_spec.go` 与 `contracts/actors/registry_spec.go` **闭合拼接为联合状态图 `MergeRegistryCluster.tla`**，并配齐无盲区的 CI / 本地验证门禁。

> **[!IMPORTANT] 跨组件形式化建模真实性红线**：
> **严禁把跨组件 `Effects` RPC 坍缩成单步原子合取（`/\`）！**
> 在真实分布式系统中，当 `ProcessRegistryActor.OnClaimSlot` 刚刚批出 `c1`、响应包还在网络飞回 `MergeActor` 的途中，该机器可能瞬间转 `DEAD` 并发完 `OnWorkerDead(c1)`（此时 `MergeActor.InFlight` 仍为 `"none"` 会忽略该通知，紧接着收到迟到的 `ClaimGranted(c1)` 短暂进入 `WAIT_LAUNCH`，直到 `LaunchWorker` 对死机返回 `LaunchRejected` 回滚才最终收敛）；同时锁外 `ReleaseClaim` 也可能遭遇瞬时网络错误而落入 `PendingReleases` 重试链路。
> 因此 `gen_compose.go` 必须使用**双步在途请求/响应通道（`rpc_req` / `rpc_resp`）+ 队首有序消费型 `network` Outbox** 建模，100% 保留全部真实在途竞态窗口！

---

## 2. 精确文件清单

| 操作 | 相对路径 | 包名 | 职责说明 |
| :---: | :--- | :--- | :--- |
| Create | `internal/actorspec/compose.go` | `actorspec` | 联合规格编译期类型安全连线 API（`WireRPC`、`WireOutbox`、`InFlightRPC`、`UnconsumedOutbox`） |
| Create | `contracts/actors/merge_registry_compose.go` | `actors` | 声明共享模型集（`Claims = {c1, c2}`、`Workers = {w1}`）、类型化三路 RPC 映射、Outbox 路由与跨组件不变量/活性断言 |
| Create | `internal/specgen/gen_compose.go` | `specgen` | 联合 TLA+ 编译器：角色前缀状态隔离、双步在途 `rpc_chan`（含瞬时传输失败分支）与消费型 `network` 路由 |
| Create | `internal/specgen/gen_compose_test.go` | `specgen_test` | Tier 1 纯 Go 单测（校验生成的 `MergeRegistryCluster.tla`/`.cfg` 结构） |
| Create | `internal/specgen/formal_compose_test.go` | `specgen_test` | `//go:build formal`：运行容器化 TLC 验证 `MergeRegistryCluster.tla` + 故意漏调 `ReleaseClaim` 的跨组件租约泄漏负向对照测试 |
| Modify | `cmd/sofa-spec-gen/main.go`、`internal/tlcrunner/smart.go` | `main` / `tlcrunner` | 接入 `--compose` 并将 `//sofa:compose` 声明的参与 Actor 边注入 `SelectAffectedModels` 交互依赖图 |
| Generate | `verification/tla/generated/MergeRegistryCluster.tla`、`.cfg`、`proofs.lock.json` | TLA+ / JSON | 生成的跨组件联调模型与包含全部三模型（`Merge`、`ProcessRegistry`、`MergeRegistryCluster`）入库指纹的 `proofs.lock.json` |
| Modify | `scripts/verify-tla.ps1`、`scripts/verify-tla.sh` | 脚本 | 默认运行智能增量 `go run ./cmd/sofa-spec-gen --verify --update-lock`（仅重跑变更 Actor 及关联交互协议），支持 `--ci --base-ref <ref>` 与 `--force` |
| Create | `.github/workflows/formal-actor-specs.yml` | YAML | 全路径覆盖 + `fetch-depth: 0` + `--check-lock --base-ref` 差量重验的 GitHub Actions 智能门禁工作流 |

---

## 3. 保姆级实现细则

### 3.1 类型化联合连线规格（`contracts/actors/merge_registry_compose.go`）

**严格绑定分片 `127` 与 `128` 真实存在的动作与共享 `Claims` 域（绝不引用任何虚构合并方法！）**：

```go
//sofa:compose name=MergeRegistryCluster specs=merge_spec.go,registry_spec.go
//tla:model_set Workers = {w1}
//tla:model_set Tickets = {t1, t2}
//tla:model_set Claims  = {c1, c2}
package actors

import "github.com/lonegunmanb/sofa/internal/actorspec"

func ComposeMergeAndRegistry(
    c *actorspec.ClusterCtx,
    mExt MergeEffects,
    reg *RegistryActorBindings,
) {
    // 1) 显式类型化映射三条真实 RPC：参数 claimKey 共享 Claims = {c1, c2} 域！
    actorspec.WireRPC(c,
        mExt.ClaimSlot,       // MergeActor 发起：(ticketID, claimKey) -> ClaimOutcome
        reg.OnClaimSlot,      // ProcessRegistryActor 执行：SpecClaimSlotReq{ClaimKey: claimKey} -> (ClaimGranted->Granted, 其余->Saturated)
        actorspec.AllowTransientError(false),
    )
    actorspec.WireRPC(c,
        mExt.ReleaseClaim,    // MergeActor 发起：claimKey -> ReleaseOutcome
        reg.OnReleaseSlot,    // ProcessRegistryActor 执行：SpecReleaseSlotReq{ClaimKey: claimKey}
        actorspec.AllowTransientError(true), // 允许模拟网络瞬断返回 ReleaseFailed，强制激活 PendingReleases 补偿重试链路！
    )
    actorspec.WireRPC(c,
        mExt.ReportSuspect,   // MergeActor 发起：claimKey/workerID -> unit
        reg.OnReportSuspect,  // ProcessRegistryActor 执行：SpecReportSuspectReq
        actorspec.AllowTransientError(true),
    )

    // 2) 绑定消费型异步 Outbox：ProcessRegistryActor 发出的 REGISTRY_TO_OWNER 消息送达 MergeActor.OnWorkerDead 后从 network 移除并结算队首 AckOutbox
    actorspec.WireOutbox(c, "ProcessRegistryActor", "REGISTRY_TO_OWNER", "MergeActor", "OnWorkerDead")
}
```

### 3.2 `gen_compose.go` 双步在途通道与消费型网络合成规则

1. **角色前缀隔离与共享信道**：
   - 生成 `state_merge`, `outbox_merge`, `reminders_merge`, `sf_try_dispatch_pc`, `sf_try_dispatch_wake`, `sf_try_dispatch_claim` 与 `state_registry`, `outbox_registry`, `reminders_registry`, `probes_registry`，外加跨组件在途 RPC 缓冲 `rpc_inflight` 与消费型异步网络 `network`。
2. **双步在途 `WireRPC`（精准复刻在途死机竞态！）**：
   - **Step A（Caller 发出请求挂起）**：`MergeActor` 进入 `WAIT_CLAIM`，向 `rpc_inflight` 放入 `[op |-> "ClaimSlot", claim |-> c]`；
   - **Step B（Callee 独立回合原子处理）**：`ProcessRegistryActor` 消费请求，根据当前 `state_registry` 扣减槽位（或排队预留），将响应 `[op |-> "ClaimSlot", claim |-> c, res |-> "Granted" / "Saturated"]` 写回 `rpc_inflight`——**注意此时 `MergeActor` 尚未读取响应，在此空档期 `ProcessRegistryActor` 完全可以先发生 `DEAD` 驱逐并发出 `OnWorkerDead(c)`！**
   - **Step C（Caller 收到响应恢复阶段）**：`MergeActor` 消费响应推进下一阶段（对开启 `AllowTransientError(true)` 的 `ReleaseClaim`，额外生成一条不触达 `Registry` 直接返回 `ReleaseFailed` 的网络闪断分支，迫使 TLC 验证 `PendingReleases` + `"merge-claim-release-retry"` 补偿闭环！）。
   - **死机 Worker 派发约束**：当 `MergeActor` 在 `WAIT_LAUNCH` 调 `LaunchWorker(t, c)` 时，若此时 `state_registry` 中对应机器已处于 `"DEAD"`（或租约已被驱逐），环境约束 `LaunchWorker` 只能返回 `LaunchRejected`（死掉的 Worker 不可能返回 `LaunchAccepted`！）。
3. **跨组件安全不变量与无泄漏活性断言（具备 100% 证伪力！）**：
   - **`ClusterInv_InFlightClaimConsistent`（Safety）**：
     若 `state_merge.in_flight # "none"`（持有 `c == state_merge.in_flight_claim`），则以下三者必居其一：
     1. 调度中心账本正持有该租约：`state_registry.claim_worker[c] # "none"`；
     2. 针对 `c` 的 `OnWorkerDead` 通知正躺在 `outbox_registry` 或尚未被消费的 `network` 集合中（因 `network` 在送达后立即移除报文，绝不会像只增集合那样退化为恒真！）；
     3. `MergeActor` 正处于刚收到迟到 `ClaimGranted(c)` 但尚未完成 Worker 握手的瞬态窗口 `sf_try_dispatch_pc = "WAIT_LAUNCH"`（下一步 `LaunchWorker` 必因机器已死返回 `LaunchRejected` 并退回队首清空 `in_flight`！）。
   - **`ClusterLive_NoLeakedClaimWhenIdle`（Liveness，配 `WF_vars`）**：
     一旦不再有新任务注入且在途任务结束或取消，最终必然达到 `state_merge.in_flight = "none" /\ state_merge.pending_releases = {} /\ (\A c \in Claims : state_registry.claim_worker[c] = "none") /\ state_registry.drain_phase = "IDLE"`（证明在任意抢槽取消、派发回滚、网络闪断与机器死机风暴交错下，绝无一丁点槽位或排空锁永久泄漏！）。

### 3.3 无盲区智能差量 GitHub Actions 工作流（`.github/workflows/formal-actor-specs.yml`）

1. **`on.push.paths` 与 `on.pull_request.paths` 全覆盖**（堵死手改 `.gen.go`、篡改 `proofs.lock.json` 或往 `domain/` 塞脏代码却不触发 CI 的盲区）：
```yaml
paths:
  - 'contracts/actors/**'
  - 'internal/actorspec/**'
  - 'internal/actorrt/**'
  - 'internal/specgen/**'
  - 'internal/tlcrunner/**'
  - 'cmd/sofa-spec-gen/**'
  - 'tools/linters/hookspurity/**'
  - 'cmd/hookspurity/**'
  - 'internal/actor/merge/**'
  - 'internal/actor/registry/**'
  - 'verification/tla/**'
  - 'scripts/fetch-tla2tools.*'
  - 'scripts/verify-tla.*'
  - '.github/workflows/formal-actor-specs.yml'
```
2. **智能差量复核流水线（防踩坑：`actions/checkout@v4` 必须配置 `fetch-depth: 0`！）**：
   - **重要防坑提示**：GitHub Actions 默认 `fetch-depth: 1` 浅克隆找不到基线分支引用，因此 Checkout 步骤**必须写 `fetch-depth: 0`**！
   - 步骤顺序：
     1. `go run ./cmd/hookspurity ./internal/actor/...`（毫秒级领域纯度检查）；
     2. `./scripts/fetch-tla2tools.sh`；
     3. `go run ./cmd/sofa-spec-gen --verify --check-lock --base-ref origin/${{ github.base_ref || 'main' }}`：
        - 第一阶段（0.5s）：内存重跑全部代码与 `.tla` 生成，校验 `.gen.go` 无手改漂移且当前 `.tla`/`.cfg` 的 LF 归一化 SHA-256 与提交入库的 `verification/tla/generated/proofs.lock.json` 100% 一致（若开发者改了 Actor 规格却未更新提交 `proofs.lock.json`，0.5 秒直接报错拦截）；
        - 第二阶段（智能差量 TLC）：对比基线分支 `proofs.lock.json` 与 `git diff` 涉及的 Actor，沿 `//sofa:compose` 交互依赖图展开——若 PR 仅改了 `domain/` 内部纯逻辑则 **0 秒跳过 TLC**；若改了 `MergeActor` 状态机，则 **仅对 `Merge` 与 `MergeRegistryCluster` 运行 TLC 复核**，自动跳过未受波及的 `ProcessRegistry` 单兵模型！

---

## 4. 最终全阶段收官验收门禁脚本（退出码必须全为 `0`）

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

# 5. 容器化官方 TLC 智能增量验证与全量校验（确保 proofs.lock.json 三模型指纹完整入库且二次运行 0s 全部命中缓存！）
powershell -ExecutionPolicy Bypass -File ./scripts/verify-tla.ps1
go run ./cmd/sofa-spec-gen --verify --check-lock
git diff --exit-code verification/tla/generated/proofs.lock.json
go test -v -tags formal ./internal/specgen/... ./internal/actor/merge/... ./internal/actor/registry/... -count=1
```
