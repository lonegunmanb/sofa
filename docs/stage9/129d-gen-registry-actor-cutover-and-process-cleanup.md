# 分片 129d：Track A 线上收敛（二）—— `ProcessRegistryActor` 合流至 `internal/actor/gen/registry`、清理 `internal/actor/process` 并硬接线接管生产

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md)、[model-driven-actor-codegen-design.md](./model-driven-actor-codegen-design.md)、[128-process-registry-spec-and-migration.md](./128-process-registry-spec-and-migration.md) 与 [129b-specgen-effects-eval-set-peek-and-domain-resp.md](./129b-specgen-effects-eval-set-peek-and-domain-resp.md)。
> **前置依赖**：`129b`（写操作 `DomainResp` 富 DTO 透传与 `gen/<name>` 包发现）、`129c`（`gen/merge` 硬接线上线）。
> **后续衔接**：本分片完成后，**Track E（分片 `143`–`151` Worker 污点与容忍度调度）的分片 `145` 直接在 `contracts/actors/registry_spec.go` + `internal/actor/gen/registry`（共享 DTO 位于 `internal/actor/registry/types.go`）上增量演进**，无需维护双份状态机！

---

## 1. 渐进式双轨迁移原则与核心目标

分片 `128` 曾生成了一份简化签名（如 `ClaimSlotRequest` / `ClaimSlotAck`）的试验包 `internal/actor/process`，在全仓生产代码中 `0` 处被调用，而线上仍运行着 `internal/actor/registry` 的 1,359 行手写状态机。

借助分片 `129b` 打通的写操作富 DTO 返回能力（`actorspec.DomainResp`），本分片采用与 `129c` 完全一致的**“老包保留不动提供共享协议 DTO + 新生成包 `internal/actor/gen/registry` 承载生产状态机 + `server_cmd.go` 一行硬接线切换 + 清理废弃影子包 `internal/actor/process`”**策略完成合流：

1. **老包 `internal/actor/registry` 原样保留不动（NON-NEGOTIABLE）**：
   - **严禁删除或破坏** `internal/actor/registry` 现有源码！`internal/actor/registry/types.go` 中的全部导出常量、错误哨兵、`Client` 接口、`ClientStub` 与请求/响应结构体（`ActorType = "ProcessRegistryActor"`、`GlobalActorID = "global"`、`ProcessRecord`、`SlotLease`、`RegisterProcessReq`/`Resp`、`HeartbeatReq`/`Resp`、`ReportSuspectReq`/`Resp`、`ClaimSlotReq`/`Resp`、`ReleaseSlotReq`/`Resp`、`ListProcessesReq`/`Resp`、`ReportProbeResultsReq`/`Resp`、`PlacementRejections` 等）继续作为全仓 `cli`、`worker`、`server`、`mcpserver`、`node`、`gen/merge`、`run` 共享的唯一协议类型源，全仓消费方 **0 行 import 变更**。
2. **在 `internal/actor/gen/registry`（`package registry`）落地全功能生成版 `ProcessRegistryActor` 并删除孤立影子包 `internal/actor/process`**：
   - 升级 `contracts/actors/registry_spec.go`（`package=registry`），使所有 `//sofa:rpc` 绑定直接对齐线上真实指针签名（`RegisterProcess`、`Heartbeat`、`ReportSuspect`、`ClaimSlot`、`ReleaseSlot`、`ReportProbeResults`、`ListProcesses`），并通过 `actorspec.DomainResp[*regtypes.ClaimSlotResp]()` 等原语无损返回包含 `LeaseID`、`AppID`、`DeviceIDs`、`PlacementRejections`、`ProcessRecord` 列表在内的全部生产富 DTO；
   - 将完整 `wontonsched` 多维打分、GPU/MIG 设备账本、亲和性约束（`constraint`）、`PendingQueue` 与防饿死 `ActiveDrain` 排空预留封装进纯领域包 `internal/actor/gen/registry/domain`（`0` 告警通过 `cmd/hookspurity`，**`internal/third_party/wontonsched` 源码一行不改**）；
   - 完整保留 `24h` `DeadRecordRetention` 内 **`DEAD` 进程禁原地重注册复活**、**`ProbeNonce` 世代探测防护**、**旧同步 `Prober` 锁外 Ping 后同步回调 `ReportProbeResults` 兼容**、以及 **`"process-liveness-probe"` 周期 Reminder 顺带 `FlushHeadOutbox` 重投 `REGISTRY_TO_OWNER`（`OnWorkerDead`）通知**（天然同时唤醒新 `gen/merge` 与未迁移的老 `NodeActor`！）；
   - **彻底删除**未接线的过渡影子目录 `internal/actor/process/`，消除仓库内两套模型生成注册表并存的混乱。
3. **控制面工厂硬接线一键切换（不做运行时动态路由开关）**：
   - 在 `internal/cli/server_cmd.go` 的 `registerControlPlaneActors`（及 `internal/server/server_integration_test.go`）中，将 `ProcessRegistryActor` 的注册工厂**硬接线切换至 `genregistry.NewProcessRegistryActor(genregistry.Options{...})`**；
   - 至此，线上控制面达成 **`gen/merge`（新）+ `gen/registry`（新）+ `RunActor`/`OperatorActor`/`NodeActor`/`ConfigActor`/`MCPEventJournalActor`（老）** 的跨代无缝协作运行态，底层单键信封 `"sofa:actor:envelope"` 与老 Actor 状态键各自独立、互不干扰。

---

## 2. 精确文件清单

| 操作 | 相对路径 | 职责说明 |
| :---: | :--- | :--- |
| Modify | `contracts/actors/registry_spec.go`、`merge_registry_compose.go` | 对齐 `package=registry` 与生产指针 RPC 签名（`RegisterProcess`、`Heartbeat`、`ReportSuspect`、`ClaimSlot`、`ReleaseSlot`、`ReportProbeResults`、`ListProcesses`），保持 `ProcessRegistry.tla` 与 `MergeRegistryCluster.tla` 全绿 |
| Delete | `internal/actor/process/`（全目录） | 移除分片 `128` 遗留的未接线影子试验包，统一收敛至 `internal/actor/gen/registry` |
| Create | `internal/actor/gen/registry/domain/state.go`、`scheduler.go` | 纯领域状态（含深拷贝 `Clone()`）与零改动封装 `wontonsched` 的放置/排空/心跳/探测纯计算（`0` 告警通过 `cmd/hookspurity`） |
| Generate | `internal/actor/gen/registry/domain_iface.gen.go`、`process_registry_actor.gen.go` | `sofa-spec-gen` 生成的领域/副作用接口、`ProcessRegistryActor` 状态机与 `DispatchReminder` |
| Create | `internal/actor/gen/registry/effects.go`、`actor.go` | 薄 Effects 适配器（`ProbeDispatcher` 异步探测、`Prober` 同步探测回调、`DeadNotifier` 单元测试回环、`ReminderCall` -> `DispatchReminder` + `FlushHeadOutbox`）与 `NewProcessRegistryActor(Options)` |
| Create | `internal/actor/gen/registry/registry_test.go`、`scheduler_test.go`、`formal_tlc_test.go` | 完整覆盖存量 `registry_test.go` / `scheduler_test.go` 全量回归用例、`BranchRequire` 防超卖防火墙测试、`MemHarness` 测试与 `//go:build formal` TLC 测试 |
| Modify | `internal/cli/server_cmd.go`、`internal/server/server_integration_test.go` | 硬接线将 `ProcessRegistryActor` 工厂切至 `internal/actor/gen/registry`（老 `internal/actor/registry` 源码原样保留不动！） |
| Generate | `verification/tla/generated/ProcessRegistry.{tla,cfg}`、`MergeRegistryCluster.{tla,cfg}`、`proofs.lock.json` | 重新生成形式化模型并通过 TLC 更新入库证明指纹账本 |

---

## 3. 强制验收门禁命令

```powershell
# 1. 生成 Go + 单体/联合 TLA+ 并校验零手改漂移（确认 internal/actor/process 已清零）
go run ./cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --go-out internal/actor/gen/registry
./scripts/verify-tla.ps1 -UpdateLock
gofmt -w ./contracts/actors ./internal/actor/gen/registry ./internal/cli ./internal/server
./scripts/verify-tla.ps1

# 2. 领域纯度静态门禁（覆盖 gen/merge 与 gen/registry，0 告警）
go run ./cmd/hookspurity ./internal/actor/gen/...

# 3. 新老包全量单测 + 新 gen/registry + 新 gen/merge + 老 NodeActor/RunActor 跨代协同集成测试
go vet ./...
go test -v -race ./internal/actor/gen/registry/... ./internal/actor/registry/... -count=1
go test -v -tags with_tla ./internal/actor/gen/registry/... -count=1
go test -v ./internal/server/... ./internal/mcpserver/... -count=1
go test ./... -count=1
```
