# 阶段十三（Stage 13）开发总纲：`NodeActor` 模型驱动双生成与形式化验证闭环

> **面向下游开发与 QC Agent 的强制阅读说明（NON-NEGOTIABLE）**：
> - 阶段十三沿用 Stage 9 Track A（`122`–`129d`）在 `MergeActor` 与 `ProcessRegistryActor` 上验证成熟的**“单一 Go 规范同时生成 Go 生产状态机 + TLA+ 形式化模型”**双生成范式，将 `NodeActor` 的核心生命周期、槽位租约、协作暂停、容错重派与 Outbox 投递协议纳入 TLC 穷举验证保护范围，并建立 `NodeActor` × `ProcessRegistryActor` 跨 Actor 集群组合证明（`NodeRegistryCluster`）。
> - **与 Stage 12（`nib/` 基座抽离）的路径关系说明**：
>   - 本批次所有文件路径以当前 `main` 分支（`cc8a2b8`）的 `internal/actor/node`、`internal/actor/gen/node`、`internal/specgen`、`internal/actorrt` 布局为准；
>   - 若执行本批次时 Stage 12（`175`–`192`）已经先期合入，只需将 `internal/actor/node` → `nib/actor/node`、`internal/actor/gen/node` → `nib/actor/gen/node`、`internal/specgen` → `nib/specgen`、`internal/actorrt` → `nib/actorrt` 做机械路径映射，**所有状态机契约、不变量、切片边界与验收命令 100% 不变**。
> - **工程纪律红线（违反任意一条立即阻断提交）**：
>   1. **老包零破坏原则**：`internal/actor/node` 源码、公开常量与 DTO（`NodeStatus`、`DispatchSpec`、`StartOrResumeReq`/`Resp`、`PauseNodeReq`/`Resp`、`DecisionCard`、`NodeEventNotification` 等）及老包单测**原封不动保留**作为全仓共享协议锚点；新生成生产包一律落在 `internal/actor/gen/node`（`package node`）。
>   2. **`hookspurity` 绝对纯净红线（`HP001`–`HP005`）**：`internal/actor/gen/node/domain` 严禁导入 `sync`/`net`/`os`/`time`（或任何非纯包），领域结构体严禁持有 `map`/指针/函数可变接收者字段；每个切片提交前必须通过 `go run ./cmd/hookspurity ./internal/actor/...`（0 告警）。
>   3. **顶层单切点铁律（`[SPEC001]`–`[SPEC007]`）**：每个含 `actorspec.Eval[T](eff.M(...))` 切点的 `SingleFlight` 动作，只允许存在**唯一顶层切点**；`s.Require(...)` 必须写在所有 `if` 之前且禁止在 `s.Require` 中引用 `//tla:bound`；严禁把参数校验错误塞进 `s.Require`（会掩盖具体 error 文案）。
>   4. **严禁手改 `*.gen.go` 与 `verification/tla/generated/*`**：所有生成文件必须由 `go run ./cmd/sofa-spec-gen` 生成，且必须同步刷新并校验 `verification/tla/generated/proofs.lock.json`。
>   5. **彻底根治 9 处 `ReleaseSlot` 吞错漏洞**：任何在 `ClaimSlot` 之后触发的取消、暂停、Epoch 过期、保存失败、派发失败或结果上报路径，**严禁**再写 `_, _ = slotMgr.ReleaseSlot(...)`；必须统一写入 `ctrl.PendingReleases` 并唤醒 `SweepReleases` + 挂 `"node-claim-release-retry"` 持久化 Reminder。
>   6. **禁止修改无关模块**：全程严禁修改 `RunActor`、`OperatorActor`、`ConfigActor`、`MCPEventJournalActor`、`MergeActor`（生产行为）、`ProcessRegistryActor`（生产行为）、`wontonsched` 与 `web/**`。
>   7. 在为任一切片编写任何代码之前，必须逐字通读本总纲、设计真源 [node-actor-formal-verification-design.md](./node-actor-formal-verification-design.md) 以及对应编号的保姆级分片蓝图（`193`–`199`）。
> - **单切片严格按序交付**：按拓扑依赖逐片实现，每完成一片立即运行对应切片的验收命令与 `go run scripts/check-go-quality.go` 并独立 `git commit`。

---

## 保姆级微切片开发顺序与索引（`193`–`199`，共 7 个独立闭环切片）

```mermaid
flowchart LR
  S193["193: node_spec.go & 单体 TLC"] --> S194["194: gen/node/domain 纯函数核心"]
  S193 --> S195["195: Go 代码生成 & effects 桥接"]
  S194 --> S195
  S195 --> S196["196: 核心协议 RPC 外观 & 9 处泄漏回归"]
  S196 --> S197["197: 非协议辅助 RPC & 全量等价测试"]
  S193 --> S198["198: NodeRegistryCluster 组合验证"]
  S197 --> S199["199: 生产硬接线切换 & CI 门禁"]
  S198 --> S199
```

| 切片编号 | 蓝图文档 | 核心交付范围（严格单领域闭环） | 前置依赖 |
| :---: | :--- | :--- | :---: |
| **`193`** | [193-node-spec-and-single-actor-tlc.md](./193-node-spec-and-single-actor-tlc.md) | 编写 `contracts/actors/node_spec.go`（`NodeCtrl` + 3 个顶层单切点 `SingleFlight` 动作 + 核心零切点状态机 + 6 条 Safety 不变式 + 2 条 Liveness 属性），生成 `Node.{tla,cfg}` 并通过单体 TLC 正/负控验证（零生产代码改动） | 无 |
| **`194`** | [194-gen-node-pure-domain-core.md](./194-gen-node-pure-domain-core.md) | 创建 `internal/actor/gen/node/domain` 纯函数领域核心（`NodeDomain` + `Clone()` + 全部纯状态转移函数与单测），`cmd/hookspurity` 零告警通过 | `193` |
| **`195`** | [195-gen-node-codegen-and-effects-bridge.md](./195-gen-node-codegen-and-effects-bridge.md) | 生成 `internal/actor/gen/node/{domain_iface.gen.go,node_actor.gen.go}`，实现外层并发瞬态交接表 `effects.go`、`logic.go`、`TransformOutgoing` 与 `Fallback.DeliverOutbox` 同步回退 | `193`, `194` |
| **`196`** | [196-gen-node-core-protocol-facades.md](./196-gen-node-core-protocol-facades.md) | 实现 `internal/actor/gen/node/actor.go`（`Options`、`NewNodeActor`、`SetStateManager`、`ReminderCall` 与 14 个核心协议 Dapr RPC 外观），专项回归测试覆盖 **9 处历史 `ReleaseSlot` 吞错漏洞**与协作暂停竞态 | `195` |
| **`197`** | [197-gen-node-aux-rpcs-and-parity-tests.md](./197-gen-node-aux-rpcs-and-parity-tests.md) | 实现 `internal/actor/gen/node/aux_rpc.go`（17 个非协议辅助 RPC 透传：Checkpoint、Conversation、MigrationStart、QCLedger、BranchReg、BlobURL），移植全量老包行为等价测试与 `formal_tlc_test.go` | `196` |
| **`198`** | [198-specgen-compose-node-registry-cluster.md](./198-specgen-compose-node-registry-cluster.md) | 扩展 `internal/specgen/compose.go` + `gen_compose.go` 支持多集群模板路由（保持 `MergeRegistryCluster` 零回归），新增 `contracts/actors/node_registry_compose.go` 并通过 `NodeRegistryCluster` 正/负控 TLC 验证 | `193` |
| **`199`** | [199-gen-node-production-cutover-and-ci.md](./199-gen-node-production-cutover-and-ci.md) | 将全仓 4 处跨包宿主硬接线切至 `gennode.NewNodeActor`，更新 `.github/workflows/formal-actor-specs.yml` 纳入 `Node` 与 `NodeRegistryCluster` 差量门禁，全仓 `-race` 与质量门禁验证 | `197`, `198` |
