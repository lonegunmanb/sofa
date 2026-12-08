# 分片 129d：Track A 线上收敛（二）—— `ProcessRegistryActor` 合流至 `internal/actor/gen/registry`、清理 `internal/actor/process`、全仓集成硬接线与 CI 门禁对齐

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md)、[model-driven-actor-codegen-design.md](./model-driven-actor-codegen-design.md)、[128-process-registry-spec-and-migration.md](./128-process-registry-spec-and-migration.md) 与 [129b-specgen-effects-eval-set-peek-and-domain-resp.md](./129b-specgen-effects-eval-set-peek-and-domain-resp.md)。
> **前置依赖**：`129b`（写操作 `DomainResp`、`ActorIDFunc`、单调 Outbox 序号与 `gen/<name>` 包发现）、`129c`（`gen/merge` 硬接线上线）。
> **后续衔接**：本分片完成后，**Track E（分片 `143`–`151` Worker 污点与容忍度调度）的分片 `145` 直接在 `contracts/actors/registry_spec.go` + `internal/actor/gen/registry`（共享协议 DTO 位于 `internal/actor/registry/types.go`）上增量演进**，全仓所有跨包集成测试（`server`、`run`、`node`、`daemon`、`gen/merge`）天然命中新 `gen/registry`！

---

## 1. 渐进式双轨迁移原则与核心目标

分片 `128` 曾生成了一份简化签名（`ClaimSlotRequest` / `ClaimSlotAck`）的试验包 `internal/actor/process`，在全仓生产代码中 `0` 处被调用，而线上仍运行着 `internal/actor/registry` 的 1,359 行手写状态机。

借助分片 `129b` 打通的写操作富 DTO 返回能力（`actorspec.DomainResp`），本分片完成 `ProcessRegistryActor` 的模型驱动线上合流：

1. **老包 `internal/actor/registry` 原样保留不动（NON-NEGOTIABLE）**：
   - **严禁删除或破坏** `internal/actor/registry` 现有源码与老包自身单测！`internal/actor/registry/types.go` 中的全部导出常量、错误哨兵、`Client` 接口、`ClientStub` 与请求/响应结构体（`ActorType = "ProcessRegistryActor"`、`GlobalActorID = "global"`、`ProcessRecord`、`SlotLease`、`RegisterProcessReq`/`Resp`、`HeartbeatReq`/`Resp`、`ReportSuspectReq`/`Resp`、`ClaimSlotReq`/`Resp`、`ReleaseSlotReq`/`Resp`、`ListProcessesReq`/`Resp`、`ReportProbeResultsReq`/`Resp`、`PlacementRejections` 等）继续作为全仓共享的唯一协议类型源，外部消费方 **0 行协议类型 import 变更**。
2. **在 `internal/actor/gen/registry`（`package registry`）落地全功能生成版 `ProcessRegistryActor` 并删除孤立影子包 `internal/actor/process`**：
   - 升级 `contracts/actors/registry_spec.go`（`package=registry constructor=manual`），使所有 `//sofa:rpc` 绑定直接对齐线上真实指针签名（`RegisterProcess`、`Heartbeat`、`ReportSuspect`、`ClaimSlot`、`ReleaseSlot`、`ReportProbeResults`、`ListProcesses`），通过 `actorspec.DomainResp[*regtypes.ClaimSlotResp]()` 等无损返回全部生产富 DTO；
   - **同步对齐同包 `contracts/actors/merge_registry_compose.go`**：因 `contracts/actors/` 下三个文件同属 `package actors`，在 `registry_spec.go` 切换为 `*regtypes.ClaimSlotReq` / `*regtypes.ClaimSlotResp` 等生产指针类型（或保留类型别名桥接）时，必须同步更新 `merge_registry_compose.go` 中 `RegistryActorBindings.{OnClaimSlot,OnReleaseSlot,OnReportSuspect}` 的签名（保持 `ClaimSlot`、`ReleaseSlot`、`ReportSuspect` 三个算子名不变以通过 `internal/specgen/compose.go` 静态接线校验！）；
   - **输入校验与精确错误哨兵走 `DomainLogic`（严禁塞入 `s.Require`）**：所有参数判空、`DEAD` 进程 24h 内禁止重注册报错（`"is DEAD and cannot be re-registered; rotate process_id"`）及后续 `145` 的 `ErrWorkerNotFound` / `ErrWorkerDead` 一律在 `DomainLogic` 中返回具体 `error`（由生成代码原样透传且零落盘），`s.Require` / `s.BranchRequire` 仅用于控制态不变量校验；支持 `ListProcesses(ctx, nil)` 空指针合法调用；
   - 将完整 `wontonsched` 多维打分、GPU/MIG 设备账本、亲和性约束、`PendingQueue` 与防饿死 `ActiveDrain` 排空预留封装进 100% 纯函数包 `internal/actor/gen/registry/domain`（`0` 告警通过 `cmd/hookspurity`，**`internal/third_party/wontonsched` 一行不改**）；
   - 外层 `internal/actor/gen/registry/actor.go` 显式实现：
     - `SetStateManager(sm actor.StateManagerContext)`（当 `ClientProvider != nil` 时绑定 `daprhost.NewActorStateManager(a.Type(), a.ID(), c)`）；
     - `ReminderCall(reminderName string, raw []byte, _, _ string)`（调用 `a.DispatchReminder` 执行存活清扫与过期 `ActiveDrain` 清理，并顺带调用 `a.flushOutbox(ctx, a.GetStateManager())` 重投未确认的 `REGISTRY_TO_OWNER` `OnWorkerDead` 通知；配置 `TransformOutgoing` 按 `CorrelationID` 填入完整 `WorkerDeadNotification` JSON 载荷；且当 `opts.RelayPublisher == nil` 时，将基于 `DeadNotifier` 或 `ClientProvider` Dapr Actor 直调 `OnWorkerDead` 的投递函数注入 `actorrt.Config.Fallback.DeliverOutbox`，确保无 `RelayBus` 的 `run`/`node`/`daemon` 跨包集成测试与内存单测均能实时投递并清空死亡通知，同时兼容唤醒新 `gen/merge` 与未迁移的老 `NodeActor`！）；
     - 旧同步 `Prober` 兼容：当 `Options.ProbeDispatcher == nil && Options.Prober != nil` 时，`effects.go` 在释放 `a.turnMu` 后同步执行 `Prober.Ping` 并立即携 `ProbeNonce` 回调 `a.ReportProbeResults(ctx, ...)`；
   - **彻底删除**未接线的过渡影子目录 `internal/actor/process/`。
3. **控制面、全仓 5 处跨包集成测试与 GitHub Actions CI 工作流全量对齐（零死角）**：
   - 将以下 **全部 6 处跨包宿主** 中的 `ProcessRegistryActor` 工厂统一硬接线切换至 `genregistry.NewProcessRegistryActor(genregistry.Options{...})`：
     1. `internal/cli/server_cmd.go`（第 `923` 行）；
     2. `internal/server/server_integration_test.go`（第 `341`、`1140` 行）；
     3. **`internal/actor/run/run_integration_test.go`（第 `397`、`996` 行）**；
     4. **`internal/actor/node/node_integration_test.go`（第 `293` 行）**；
     5. **`internal/worker/daemon/daemon_integration_test.go`（第 `97` 行）**；
     6. **`internal/actor/gen/merge/merge_integration_test.go`**（分片 `129c` 新建的 `gen/merge` 集成测试）；
     （注：老包自身的 `internal/actor/registry/*_test.go` 与 `internal/actor/merge/merge_integration_test.go` 保持不变。）
   - **同步更新 `.github/workflows/formal-actor-specs.yml`**：将 `push.paths` 与 `pull_request.paths` 中的 `'internal/actor/process/**'` 替换为 `'internal/actor/gen/**'`，确保任何对 `internal/actor/gen/{merge,registry}/**`（含 `*.gen.go` 与 `domain/`）的修改均强制触发 CI `hookspurity` 与差量 TLC 形式化门禁！

---

## 2. 精确文件清单

| 操作 | 相对路径 | 职责说明 |
| :---: | :--- | :--- |
| Modify | `contracts/actors/registry_spec.go`、`merge_registry_compose.go` | 对齐 `package=registry` 与生产指针 RPC 签名，同步更新同包 `RegistryActorBindings` 签名，保持 `ProcessRegistry.tla` 与 `MergeRegistryCluster.tla` 全绿 |
| Delete | `internal/actor/process/`（全目录） | 移除分片 `128` 遗留的未接线影子包 |
| Create | `internal/actor/gen/registry/domain/state.go`、`scheduler.go` | 纯领域状态（含深拷贝 `Clone()`）与零改动封装 `wontonsched` 的放置/排空/心跳/探测纯计算（`0` 告警通过 `cmd/hookspurity`） |
| Generate | `internal/actor/gen/registry/domain_iface.gen.go`、`process_registry_actor.gen.go` | `sofa-spec-gen` 生成的领域/副作用接口、`ProcessRegistryActor` 状态机、`AckOutbox` 与 `DispatchReminder` |
| Create | `internal/actor/gen/registry/effects.go`、`actor.go` | 外层瞬态探测交接、`SetStateManager`、`ReminderCall`（`DispatchReminder` + `FlushHeadOutbox`）、`TransformOutgoing`、`Prober`/`ProbeDispatcher`/`DeadNotifier` 适配与 `NewProcessRegistryActor(Options)` |
| Create | `internal/actor/gen/registry/registry_test.go`、`scheduler_test.go`、`formal_tlc_test.go` | 完整覆盖存量 `registry_test.go` / `scheduler_test.go` 全部回归用例、多实例/无参工厂延迟 `SetID` 测试、`BranchRequire` 超卖防火墙测试、`MemHarness` 测试与 `formal` TLC 测试 |
| Modify | `internal/cli/server_cmd.go`<br/>`internal/server/server_integration_test.go`<br/>`internal/actor/run/run_integration_test.go`<br/>`internal/actor/node/node_integration_test.go`<br/>`internal/worker/daemon/daemon_integration_test.go`<br/>`internal/actor/gen/merge/merge_integration_test.go` | 全仓控制面与全部跨包 Dapr 集成测试将 `ProcessRegistryActor` 工厂硬接线切至 `internal/actor/gen/registry` |
| Modify | `.github/workflows/formal-actor-specs.yml` | 将路径监控列表中的 `'internal/actor/process/**'` 更新为 `'internal/actor/gen/**'` |
| Generate | `verification/tla/generated/ProcessRegistry.{tla,cfg}`、`MergeRegistryCluster.{tla,cfg}`、`proofs.lock.json` | 重新生成形式化模型并通过 TLC 更新入库证明指纹账本 |

---

## 3. 强制验收门禁命令

```powershell
# 1. 生成 Go + 单体/联合 TLA+ 并校验零手改漂移（同时确认 internal/actor/process 已清零）
if (Test-Path internal/actor/process) { throw "internal/actor/process must be deleted" }
go run ./cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --go-out internal/actor/gen/registry
./scripts/verify-tla.ps1 -UpdateLock
gofmt -w ./contracts/actors ./internal/actor/gen ./internal/cli ./internal/server ./internal/actor/run ./internal/actor/node ./internal/worker/daemon
./scripts/verify-tla.ps1

# 2. 领域纯度静态门禁（覆盖全仓 internal/actor/... 含 gen/merge 与 gen/registry，0 告警）
go run ./cmd/hookspurity ./internal/actor/...

# 3. 新老包全量单测 + 全仓跨包集成测试（Tier 1 + Tier 2 integration）
go vet ./...
go test -v -race ./internal/actor/gen/registry/... ./internal/actor/registry/... -count=1
go test -v -tags with_tla ./internal/actor/gen/registry/... -count=1
go test -v ./internal/server/... ./internal/mcpserver/... ./internal/actor/run/... ./internal/actor/node/... ./internal/worker/daemon/... -count=1
go test ./... -count=1
```
