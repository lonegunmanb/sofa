# 阶段九（Stage 9）开发总纲：模型驱动 Actor 双端代码生成（Track A）、`codex` / `claude` 外部 Harness 插件扩展（Track B）、自定义工具带外控制信道及日志流分离（Track C）、多容器沙箱扩展及嵌套虚拟化调度（Track D）与 Worker 污点容忍调度及全生命周期事件（Track E）

> **面向下游开发与 QC Agent 的强制阅读说明（NON-NEGOTIABLE）**：
> - 阶段九由五条完全正交、互不阻塞的交付轨道组成：
>   - **Track A（`122`–`129d`，共 11 个切片：基础 `122`–`129` + 线上双端生成收敛 `129b`–`129d`，优先于 Track E 执行）**：为 `sofa` 控制面 Dapr Actor 引入 **基于受限原生 Go 语法的双端同构编译体系（Model-Driven Dual Codegen）**、**领域逻辑静态纯度检查器（`hookspurity`）** 与 **容器化官方 TLC 形式化穷举验证门禁**，并通过 **`129b`–`129d` 渐进式双轨硬接线收敛**消除 `//sofa:compose_only` 与影子包技术债——老包 `internal/actor/{merge,registry}` 保留不动继续提供全仓共享协议 DTO，新生成版状态机统一落入 **`internal/actor/gen/{merge,registry}`** 并在 `server_cmd.go` 硬接线接管生产（根治线上手写 `MergeActor` 6 处回滚吞错漏释放槽位泄漏，清理废弃影子包 `internal/actor/process`，与未迁移的其余 6 个老 Actor 跨代无缝协作）；
>   - **Track B（`130`–`132`，共 3 个切片，零 `122`–`129` 依赖）**：在零修改 `harness.proto` 与主仓 `internal/` 控制面代码的前提下，同仓隔离孵化 **`sofa-harness-codex`**（Go + `codex app-server`）与 **`sofa-harness-claude`**（Python + `claude-agent-sdk`）两款外部 AgentHarness 插件，完整支持正交 `model_provider`（API Key / Bearer Token + 自定义 Endpoint / Headers）以及**严格仅限 `sandbox.runtime = "host"` 的本机已登录凭据复用**；
>   - **Track C（`133`–`134`，共 2 个切片，零 `122`–`132` 依赖、零 `internal/actor/*` 控制面改动）**：借鉴 Dagster Pipes 架构，将自定义工具（`go_tool` / `external_tool`）的**结构化控制返回值（`/.sofa/tool-ipc` + `SOFA_TOOL_RESULT_PATH`）与标准流终端日志（`stdout`/`stderr` → 防切碎滑窗脱敏 → `EventToolShellOutput` → `nodeLogPipeline` & `StallWatchdog`）彻底物理分离**，并围绕跨信任域文件读取落实 `os.OpenRoot` 内核囚禁、`O_NOFOLLOW | O_NONBLOCK` 防符号链接/FIFO 挂死、`work`/`qc` 角色物理分卷、`128-bit` 随机单次子目录、`4 MiB` 双端 OOM 硬上限、`(?i)^SOFA_TOOL_` 保留环境变量锁死等八重纵深安全防线；
>   - **Track D（`135`–`142`，共 8 个保姆级单领域微切片，零 `122`–`134` 依赖、零 `internal/actor/*` 与零 `wontonsched` 改动）**：完整支持 **`docker`**、**`nerdctl`** 以及统一以 **`nerdctl` 作为控制面驱动的 `katacontainer`（`--runtime io.containerd.kata.v2`）与 `gvisor`（`--log-driver=none --runtime io.containerd.runsc.v1`）** 沙箱运行时；将 **`katacontainer`（双平级 L1 MicroVM：非特权主 MicroVM + 独立 Docker Sidecar MicroVM）与 `gvisor`（非特权主 Sentry + 独立 DinG Sidecar Sentry）的 `container_nesting` 100% 统一收敛至「主沙箱零特权 + 专属 `sofa-net-<hash>` 网桥 + 两阶段零竞态预生成 `RSA-4096` mTLS 独立 Sidecar（`docker:27-dind`、`:2376`、`--cap-add all`）」**，同时**全仓清零 `ECDSA P-256` / `SECP256R1`**（涵盖 `pkg/harnessplugin` 容器 TCP `:19500`、Python `handshake.py` 与 `SidecarTLSBundle`）；`sofa worker` 启动期自动探测宿主机/容器 VM 嵌套虚拟化能力并打上 **`cpu.nested_virt = "true"|"false"`** 真实硬件标签（配 `--nested-virt` 覆盖，不强绑 `katacontainer` 默认调度，供显式 `constraint` 调度 L2 KVM 任务），并在 `GET /api/v1/workers`、`sofa workers list` 与 Vue 3 `WorkersView` Web UI 中完整展示和筛选每台 Worker 支持的运行时与嵌套虚拟化状态；
>   - **Track E（`143`–`151`，共 9 个保姆级单领域微切片，零 `135`–`142` 强阻塞依赖、零 `wontonsched` 与零 `MCPEventJournalActor` 改动）**：交付 **Worker 污点集合（`taints: set(string)`）与任务级动态容忍度（`tolerations: set(string)`，$W \subseteq T$ 子集准入）调度体系**——仅在任务层（`worker`、`dynamic_worker`/`serialized_worker` 单元素对象、`merge`、`action`、轮询 `trap "probe"`/`"github_pr"`）声明 `tolerations` 并全块支持引用上游节点及 `caller` 运行期动态输出（`applyeval` 动态求值），将 `after` 链 `action`（`QUEUED_SLOT` 排队重试）与 `poll_trap`（`NoQueue: true` 即用即放）统一纳入 `ProcessRegistryActor` 槽位租约生命周期；支持 `sofa worker --taint` 启动初始污点（真进程重启按 `--taint` 清零/初始化，未退出进程的 `selfFenceAndRotate` 经心跳回传无损继承动态污点），通过 REST `PUT/PATCH /api/v1/workers/{id}/taints`、MCP `sofa_update_worker_taints`、CLI `sofa workers taint/untaint/wait-idle`（Subscribe-Before-Snapshot 零竞态协议与 `0`/`1`/`2`/`3`/`124` 退出码）及 Vue 3 `WorkersView` 内联管理污点，并在 Dapr PubSub `sofa.worker.events`、WebSocket `/api/v1/ws` 与 SEP-3415 事件目录同步发布 `sofa.worker.{task_started,drained,taints_cleared,liveness_changed}` 四大一等生命周期事件。
> - 在为任一切片执行 `/speckit-specify`、`/speckit-plan`、`/speckit-tasks` 或编写任何生产/测试代码之前，下游 Agent **必须逐字通读**本总纲、对应轨道总设计文档（Track A：[model-driven-actor-codegen-design.md](./model-driven-actor-codegen-design.md)；Track B：[codex-and-claude-harness-plugins-design.md](./codex-and-claude-harness-plugins-design.md)；Track C：[tool-out-of-band-ipc-and-stream-separation-design.md](./tool-out-of-band-ipc-and-stream-separation-design.md)；Track D：[multi-runtime-sandbox-and-nested-virt-scheduling-design.md](./multi-runtime-sandbox-and-nested-virt-scheduling-design.md)；Track E：[worker-taints-tolerations-and-lifecycle-events-design.md](./worker-taints-tolerations-and-lifecycle-events-design.md)）以及对应编号的分片蓝图，**严禁自由发挥、跳步合并切片或自创目录/接口签名**。
> - **跨模块隔离与存量保护红线（违反任意一条立即阻断提交）**：
>   1. **按轨道严格收口控制面 Actor 边界**：Track A–D 严禁触碰 `RunActor`、`OperatorActor`（`internal/actor/run`）、`NodeActor`（`internal/actor/node`）、`ConfigActor` / `VarsActor`（`internal/actor/config`）与 `MCPEventJournalActor`（`internal/actor/mcpjournal`）；Track A 收敛分片 `129c`/`129d` 采用**渐进式双轨硬接线**——老包 `internal/actor/{merge,registry}` 原样保留不动（提供共享 DTO）、新生成代码落入 `internal/actor/gen/{merge,registry}` 并在 `server_cmd.go` 硬接线替换工厂（不设运行时动态路由开关）；Track E 在 `129b`–`129d` 完成后执行，分片 `145` 直接在 `contracts/actors/registry_spec.go` + `internal/actor/gen/registry`（共享 DTO 在 `internal/actor/registry/types.go`）上实现污点能力，分片 `146` 做 `NodeActor`/`gen/merge`/`RunActor` 调度占槽与 `Tolerations` 透传接线（**全阶段一律严禁修改 `ConfigActor`、`MCPEventJournalActor` 与 `internal/third_party/wontonsched`**）；Stage 7 Track A（`082`–`093` IM 网关）仍处于 `SUSPENDED` 挂起状态，**严禁新建或引用任何 IM 类型**。
>   2. **包路径遵循仓库单数惯例与 `gen/<name>` 渐进双轨规范**：存量手写 Actor 位于 `internal/actor/<name>/`，新迁移的模型驱动生成版 Actor 统一位于 `internal/actor/gen/<name>/`（单数 `actor`，**严禁**创建复数 `internal/actors/` 目录；所有未迁移完毕前严禁删除老包源码，待全量 Actor 迁移完成后再统一清理老包）；剥离 Dapr 后的纯领域实现置于 `internal/actor/gen/<name>/domain/`。
>   3. **生成产物严禁手改**：所有 `*.gen.go`、`*.tla` 与 `*.cfg` 顶部必须携带标准生成头（Go 为 `// Code generated by sofa-spec-gen. DO NOT EDIT.`），任何逻辑调整必须修改 `contracts/actors/*_spec.go` 或 `domain/` 后重新运行生成器。
>   4. **规格包严格编译隔离**：`contracts/actors/` 与 `internal/actorspec` 仅作为 `cmd/sofa-spec-gen` 的静态编译期输入源，线上 `cmd/sofa`、`internal/server` 及 `internal/actor/*` 生产代码 **严禁 `import`** `contracts/actors` 或 `internal/actorspec`。
>   5. **日常 `go test ./...` 零外部依赖**：调用容器化 TLC 检验器的测试一律置于 `//go:build formal` 构建标签与独立验证脚本下，严禁拖慢或阻塞未安装容器/Java 环境的常规 Tier 1 单元测试。

---

## 1. 冻结的核心架构契约（10 条）

1. **单一受限 Go 事实源（`contracts/actors/*_spec.go`）**：
   - 规格文件是合法、可通过 `go build` 与 `gopls` 类型检查的标准 Go 源码，通过 `internal/actorspec` 标记接口/函数与结构体 `tla:"..."` Tag 表达状态域、前置守卫、有限分支、容器操作、不变量（`Inv_*`）与活性断言（`Live_*`）。
   - **生产代码无界单调 vs TLA+ 环境静默归约隔离**：模型规模上界（`//tla:bound`）仅供 TLA+ 生成器使用，**严禁写进 `s.Require` / `s.BranchRequire`**；生产 Go 代码中 `uint64` 世代计数单调递增永不归零、永不检查模型小常数上限；TLA+ 侧仅当关联环境集合（如 `probes`、`reminders`）中无任何该主体的在途报文时自动归约回 `0`，从数学上同时杜绝线上阈值熔断、伪 ABA 碰撞与活性边界停滞。
2. **双内嵌标记接口（`actorspec.Domain` vs `actorspec.Effects`）与零包装原生调用语法**：
   - 锁内同步纯计算接口内嵌 `actorspec.Domain`（实现包受 `hookspurity` 强制扫描）；
   - 锁外慢速外部网络/I/O 接口内嵌 `actorspec.Effects`（规格内直接写普通 Go 方法调用，不套泛型 `Future/.Await()` 包装）；
   - 编译器 `sofa-spec-gen` 通过 `go/types` 的 `types.Implements` 静态识别每一处 `Effects` 调用并将其作为**进程内状态锁切点（Cut-Point）**：切点前若状态已脏则自动生成 `SaveAtomic` → **释放进程内 `a.turnMu` 状态锁**并在当前调用栈帧内执行外部适配器（保证明文凭据如 `resolvedEnv` 仅驻留局部变量栈帧、绝不落盘或跨回合滞留，且 `InMemoryBus.WaitIdle()` 自然覆盖全程）→ 重新获取 `a.turnMu` 并 `LoadEnvelope` 刷新最新状态。
3. **`s.SingleFlight()` 单栈帧协程、防自死锁门禁与安全性超集（Sound Over-Approximation）保证**：
   - 仅声明了 `s.SingleFlight()` 的后台编排动作（如 `MergeActor.TryDispatch`）允许包含多阶段状态修改与 `Effects` 切点（重入时置 `sfWake = true` 并返回规格声明的合并响应如 `&TryDispatchResp{Dispatched: true}, nil`；`PC` 仅驻留调用栈帧，进程崩溃重启天然从 `"IDLE"` 经持久化 Reminder 恢复，永不卡死状态）；
   - 编译器强制执行 **`[SPEC005]`**（禁止切点后读取切点前缓存的 `ctrl` 字段快照，不变业务主键须经 `actorspec.PinID` 显式钉住）与 **`[SPEC006]`**（严禁 `SingleFlight` 内的 `Effects` 同步回调本 Actor 自身，防止非重入 `daprd` 边车回合锁自死锁）；
   - TLA+ 在 `WAIT_*` 切点允许外部动作交错的状态轨迹集（配显式 `sf_<act>_wake` 唤醒位建模），既是进程内直调并发测试的**精确同构模型**，又是线上非重入 `daprd` 串行化回合轨迹集的**严格安全性超集（Sound Over-Approximation）**。
4. **完备的受限容器原语与有界确定性遍历（`Set` + `Seq` + `Map` + 有界 `range`）**：
   - 提供有序比较去重集合 `SetHas`/`SetAdd`/`SetDel`/`SetLen`（`cmp.Ordered`，映射 TLA+ `SUBSET`）、有序 FIFO 序列 `SeqLen`/`SeqHead`/`SeqTail`/`SeqAppend`/`SeqPrepend`/`SeqRemove`/`SeqHas`（映射 TLA+ 有界 `Seq`）与有限域映射 `MapGet`/`MapSet`（映射 TLA+ 函数 `[K -> V]`）；
   - 允许对 `*Ctrl` 容器字段执行**无嵌套有界 `for ... range` 遍历**（Go 端对 Map 强制经 `actorrt.SortedKeys` 确定性遍历，TLA+ 端编译为函数推导与确定性序列折叠，严禁生成恒假合取 `EXCEPT`）。
5. **一刀切统一 `PersistedEnvelope` 单键原子落盘与 `Flush` 防脏缓存铁律**：
   - 每个迁移后的 Actor 在 Dapr `StateManager` 中固定使用唯一状态键 `"sofa:actor:envelope"`，保存 `actorrt.PersistedEnvelope[TCtrl, TDom]{Control, Domain, Outbox}`，在单次 `sm.Set` + 单次 `sm.Save` 中完成原子提交；
   - **`SaveAtomic` 失败强制冲洗缓存**：一旦 `sm.Set` 或 `sm.Save` 返回错误，必须立即调用 `sm.Flush(ctx)`（并同步修复 `daprhost.cachedStateManager.Flush` 冷键 `opAdd` 清理），杜绝脏缓存跨回合泄漏；
   - 调 `Domain` 方法前强制对 `Domain` 执行深拷贝（优先调用 `Clone() TDom`，否则 JSON 深拷贝），违反 `s.BranchRequire` 返回 `actorrt.ErrBranchContractViolation` 且内存/磁盘零污染；一刀切不写旧状态键兼容翻译代码。
6. **无损对接既有 `protocol.OutboxEnvelope`、`relay.Publisher` 与存量回归细节**：
   - `PersistedEnvelope.Outbox` 直接存储 `[]protocol.OutboxEnvelope`，支持按 Actor 配置 `AckReminderName`（如 `"merge-ack-retry"`，或随业务周期 Reminder 顺带 `FlushHeadOutbox`）、`AckRetryableError` 自动重挂重试定时器、以及 `TransformOutgoing` 发送前动态载荷刷新钩子（满足同世代 `LatestTargetSHA` 动态刷新）；
   - 对未注入 `RelayPublisher` 且无 `ClientProvider` 的存量内存单测，`actorrt` 提供内置同步回环适配钩子。
7. **`hookspurity` 五条铁律（`HP001`–`HP005`）锁死 `domain/` 纯度边界**：
   - 扫描 `internal/actor/*/domain` 包，拦截并发原语/锁（`HP001`）、外部 I/O 与 Dapr/`context`/`os`/`net`/`log`/`hash/maphash`/`runtime`/`plugin` 导入（`HP002`，放行 `wontonsched` 与 `log/slog`）、包级可变变量（`HP003`）、物理时钟与随机数（`HP004`）、以及实现了 `Domain` 业务方法的服务接收者结构体上的可变字段（`map`/`chan`/`slice`/函数/非 `*slog.Logger` 指针）与方法内接收者字段修改（`HP005`，豁免纯数据值状态结构体的 `Clone()` 方法）。
8. **容器化官方 TLC 检验器 + 入库指纹账本（`proofs.lock.json`）智能增量验证 + 负向对照硬门禁**：
   - `internal/tlcrunner`（`//go:build formal`）通过向上定位 `go.mod` 解析仓库根绝对路径（兼容任意子包 `go test` 工作目录），挂载 `<repoRoot>/tools/tla/tla2tools.jar` 至无头容器 `eclipse-temurin:21-jre-alpine` `/opt/tla/tla2tools.jar:ro` 执行官方 `tlc2.TLC`；
   - **入库证明指纹账本与关联协议自动勾选**：版本库持久化提交 `verification/tla/generated/proofs.lock.json`（记录每个单兵模型及 `--compose` 联合模型经 `\r\n -> \n` 归一化后的 `.tla + .cfg` SHA-256 指纹、`tla2tools_sha256`、参与 Actor 列表及 `distinct_states`，不含易变时间戳）；执行验证时一律先重跑 `sofa-spec-gen` 阻断手改 `.gen.go` 漂移，再结合指纹比对与 Actor 交互依赖图自动算出受影响子集——**仅当某 Actor 状态机行为变化时，精准触发“该 Actor 单兵模型 + 所有包含该 Actor 的 `--compose` 交互协议模型”重跑 TLC 并更新入库指纹**，未受影响的模型与纯 `domain/` 内部算法改动 `0s` 缓存秒过（CI 额外对比 `--base-ref` 差量重验本次 PR 指纹变更的模型以防手工伪造印章）；
   - 必须包含**负向对照用例**：故意移除世代守卫或 `WakeSelf` 生成坏 `.tla` 模型，断言 TLC 必定返回非零退出码并输出反例轨迹。
9. **双试点渐进式双轨生产替换（M1 `MergeActor` + M2a `ProcessRegistryActor`，经 `129b`–`129d` 闭环上线）**：
   - **编译器与受控运行时完备性（`129b`）**：支持 `ActorIDFunc` 多实例延迟 `SetID` 动态无锁绑定、标准导出 `AckOutbox`、`PersistedEnvelope.NextOutboxSeq` + `CorrelationID` 防 `MessageID` 回卷碰撞、`actorspec.DomainResp[TResp]()` 写操作富业务 DTO 透传与指针 `req == nil` 防护、`actorspec.Eval[TOut](eff.M(...))` 锁外切点穷举分支、无序集合 `tla:"kind=Set"` + `actorspec.SetPeek` + 多 `PinID`、跨方法 `WakeSelf` 无总线同步回环、`Live_<Action>Progress` 精准自身前件、`DispatchReminder` 生成与 `internal/actor/gen/<name>` 自动发现；
   - **M1（`MergeActor` → `internal/actor/gen/merge`，`127` + `129c`）**：彻底移除 `//sofa:compose_only`，采用 `OnTryDispatch` + `OnLaunchClaimed` + `OnSweepReleases` 三个顶层单切点 `SingleFlight` 动作（配 `TicketClaims` 映射与外层 `hookspurity`-safe 瞬态交接表），根治老手写代码 6 处回滚吞错漏释放 Bug；老包 `internal/actor/merge` 保留提供共享 DTO，`server_cmd.go` 与全仓跨包集成测试（`server`、`run`）硬接线切至 `gen/merge`；
   - **M2a（`ProcessRegistryActor` → `internal/actor/gen/registry`，`128` + `129d`）**：零改动封装 `wontonsched`，`RegistryCtrl` 显式维护每机动态上限 `WorkerMaxSlots`，严格拒绝未过保留期的 `DEAD` 进程重注册复活，兼容旧同步 `Prober` 锁外 Ping 回调；删除孤立影子包 `internal/actor/process`，同步更新 `merge_registry_compose.go` 与 `.github/workflows/formal-actor-specs.yml`（监控 `internal/actor/gen/**`），`server_cmd.go` 与全仓全部跨包集成测试（`server`、`run`、`node`、`daemon`、`gen/merge`）硬接线切至 `gen/registry`。
10. **`--compose` 跨组件双回合 RPC / 消费型 Outbox 联合验证（`MergeActor` ⨯ `ProcessRegistryActor`）**：
    - `cmd/sofa-spec-gen --compose` 通过类型化请求/响应通道闭合连接 `MergeEffects.{ClaimSlot,ReleaseClaim,ReportSuspect}` 与 `ProcessRegistryActor.{OnClaimSlot,OnReleaseSlot,OnReportSuspect}` 及消费型 `OnWorkerDead` Outbox（真实保留 RPC 在途期间机器突发 `DEAD` 与释放失败重试窗口），并配置覆盖业务与规格全路径的 GitHub Actions 门禁。

---

## 2. Track A 微切片开发顺序与索引（`122`–`129d`，共 11 个保姆级切片）

> **执行铁律**：下游 Agent 必须严格按下表拓扑顺序**逐个切片独立开发、独立通过验收命令、独立提交并推送 Git**（见 `AGENTS.md` §3 Per-Slice Commit & Push Gate），严禁把多个切片混在一次提交里开发！**`129b` → `129c` → `129d` 必须在启动 Track E（`143`–`151`）之前全部落地完成！**

| 切片编号 | 蓝图文档 | 核心交付范围（严格限制单切片文件数与认知负荷） | 前置依赖 |
| :--- | :--- | :--- | :---: |
| **`122`** | [122-hookspurity-domain-static-linter.md](./122-hookspurity-domain-static-linter.md) | `tools/linters/hookspurity` + `cmd/hookspurity`：实现 `HP001`–`HP005` 静态纯度分析器、`analysistest` 全正反例夹具与独立 CLI | 无 |
| **`123`** | [123-actorspec-markers-and-actorrt-envelope.md](./123-actorspec-markers-and-actorrt-envelope.md) | `internal/actorspec` + `internal/actorrt` + `daprhost` 冷键 `Flush` 修复：规格标记/原语、`PersistedEnvelope` 单次 `SaveAtomic`（失败强制 `Flush`）、可配 `AckOutbox`/`TransformOutgoing`、`MemHarness` 与 `with_tla` 轨迹器 | 无 |
| **`124`** | [124-specgen-ast-parser-and-validator.md](./124-specgen-ast-parser-and-validator.md) | `internal/specgen`（前端）+ `cmd/sofa-spec-gen --check`：解析 `tla` Tag/`//tla:bound`、`//sofa:rpc`、有界 `range`、`switch` 穷尽性与 `[SPEC001]`–`[SPEC007]` 校验 | `123` |
| **`125`** | [125-specgen-idiomatic-go-codegen.md](./125-specgen-idiomatic-go-codegen.md) | `internal/specgen`（Go 后端）：生成指针签名 `*_actor.gen.go`（含 `nextCtrl` 容器链式累积、`SortedKeys` 遍历、`BranchRequire` 防火墙与单栈帧 `SingleFlight` 切点） | `124` |
| **`126`** | [126-specgen-tla-codegen-and-tlc-runner.md](./126-specgen-tla-codegen-and-tlc-runner.md) | `internal/specgen`（TLA+ 单模型后端）+ `internal/tlcrunner`（含 `proofs.lock.json` 指纹增量引擎）+ `scripts/verify-tla.*`：显式 `sf_wake`、消费型队首 Outbox、零 ABA 归约、容器化智能增量 TLC 与负向对照门禁 | `124` |
| **`127`** | [127-merge-actor-spec-and-migration.md](./127-merge-actor-spec-and-migration.md) | **M1 初始建模**：`contracts/actors/merge_spec.go`（`ClaimKey` 追踪）与 `MergeActor` 领域模型孵化（注：线上真·双端生成接管在 `129c` 收口） | `122`, `125`, `126` |
| **`128`** | [128-process-registry-spec-and-migration.md](./128-process-registry-spec-and-migration.md) | **M2a 初始建模**：`contracts/actors/registry_spec.go`（动态 `WorkerMaxSlots` + `DEAD` 禁重注册 + `OnReportSuspect`）+ `ProcessRegistry.tla` 验证（注：生产合流接管在 `129d` 收口） | `122`, `125`, `126` |
| **`129`** | [129-specgen-compose-merge-registry-cluster.md](./129-specgen-compose-merge-registry-cluster.md) | **M2b 跨组件联调**：`internal/specgen/gen_compose.go`（双步在途 RPC 通道 + 消费型 Outbox）+ `MergeRegistryCluster.tla` 联合验证、Actor 交互图自动增量触发与 `--base-ref` CI 差量门禁 | `127`, `128` |
| **`129b`** | [129b-specgen-effects-eval-set-peek-and-domain-resp.md](./129b-specgen-effects-eval-set-peek-and-domain-resp.md) | **编译器与 `actorrt` 完备性收口（零业务 Actor 改动）**：多实例 `ActorIDFunc` + `AckOutbox`、`NextOutboxSeq` 防 ID 碰撞、`DomainResp[TResp]()`、`Eval(eff)`、`kind=Set` + `SetPeek` + 多 `PinID`、跨方法 `WakeSelf` 回环、`Live_*Progress` 前件修复、`DispatchReminder` 与 `gen/<name>` 发现 | `129` |
| **`129c`** | [129c-gen-merge-actor-cutover-and-lease-leak-fix.md](./129c-gen-merge-actor-cutover-and-lease-leak-fix.md) | **`MergeActor` 真·生成版接管线上**：移除 `//sofa:compose_only`，`OnTryDispatch`/`OnLaunchClaimed`/`OnSweepReleases` 顶层单切点生成至 `internal/actor/gen/merge`，`server_cmd.go` + `server`/`run` 集成测试硬接线切换并修复 6 处租约泄漏 | `129b` |
| **`129d`** | [129d-gen-registry-actor-cutover-and-process-cleanup.md](./129d-gen-registry-actor-cutover-and-process-cleanup.md) | **`ProcessRegistryActor` 真·生成版合流上线**：全富 DTO 签名生成至 `internal/actor/gen/registry`（同步 `merge_registry_compose.go` 与 CI `formal-actor-specs.yml`），删 `internal/actor/process`，`server_cmd.go` + `server`/`run`/`node`/`daemon`/`gen/merge` 全量硬接线切换 | `129b`, `129c` |

---

## 3. Track B 冻结架构契约与微切片索引（`130`–`132`，外部 Harness 插件 `codex` & `claude`）

详见上位架构真源 [codex-and-claude-harness-plugins-design.md](./codex-and-claude-harness-plugins-design.md)，核心冻结约束如下：

1. **本机免配凭据严格仅限 `sandbox.runtime = "host"`（且严禁暴露 `options` 测试后门）**：
   - 容器态判定严禁读取用户可控的 `harness.options` JSON（单测仅走代码构造器注入）；顶层最先校验 `options.auth_mode = "host"` 与容器/P1/P2 显式密钥冲突（分别立返 `401`/`400`）。
   - 容器沙箱（`podman`/`docker`/`nerdctl`/`kirk`）永不挂载宿主机 `~/.codex` 或 `~/.claude`，强制使用 `session_store_directory` 下的隔离目录；无 `model_provider` 且无显式密钥时立即返回 `401 AUTHENTICATION`。
   - 仅当 `sandbox.runtime = "host"` 且未配外部密钥时复用宿主机登录态：**Codex 保持原 `CODEX_HOME`**（保障基于 `CODEX_HOME` 路径哈希的系统 Keyring 键与 `auth.json` 正常解析），启动前只读扫描 `config.toml` 生成 `-c mcp_servers.<existing>.enabled=false` 及 `model_provider="openai"` / `features.hooks=false` / `projects."<cwd>".trust_level="untrusted"` 阻断野生污染；**Claude** 强制开启 `strict_mcp_config=True`、`CLAUDE_CODE_DISABLE_AUTO_MEMORY="1"` 与 `ENABLE_CLAUDEAI_MCP_SERVERS="false"`。
2. **正交 `model_provider`、自包含打包与零泄密硬隔离**：
   - 两款插件在容器与 `-host` 下均 **100% 自包含底层 CLI 二进制**（`codex` 内置锁定版本与 SHA-256 的官方静态 `bin/codex[.exe]`；`claude` 内置独立 CPython 3.12 与 `claude-agent-sdk` Wheel 中的 `_bundled/claude[.exe]`），用户无需预先安装 `codex` 或 `claude` Code；
   - `sofa-harness-codex` 仅支持 `wire_api = "responses"`（`"completions"` 立返 `400`），按独立 `--server <name>` 桥接 `sofa` 与外部 `mcp_servers`（`-c` 命令行零敏感值），Host Work 默认启用带缓存 `writable_roots` 的 `workspace-write` 沙箱；
   - `sofa-harness-claude` 在 P1/P2 下通过插件内 **`127.0.0.1:0` 内存反向代理**（`follow_redirects=False`、零缓冲流式 SSE）注入鉴权头，使 `claude` CLI 与 `Bash` 子进程零真实密钥驻留；主仓 `internal/session/gates.go` `isReadOnlyBuiltInTool` 大小写不敏感兼容 `"Read"`/`"Grep"` 等只读工具。

| 切片编号 | 蓝图文档 | 核心交付范围（严格限制单切片文件数与认知负荷） | 前置依赖 |
| :--- | :--- | :--- | :---: |
| **`130`** | [130-plugin-codex-harness.md](./130-plugin-codex-harness.md) | `plugins/sofa-harness-codex`（独立 Go 模块）：`codex app-server` 全兜底客户端、多命名空间 `--mcp-stdio-bridge`、P3 `config.toml` 只读反污染、Host `workspace-write`、锁定 SHA-256 打包器与离线单测 | 无 |
| **`131`** | [131-plugin-claude-harness.md](./131-plugin-claude-harness.md) | `plugins/sofa-harness-claude`（独立 Python `uv` 工程）：`AutoMTLS` 握手、`127.0.0.1:0` 零缓冲内存反向代理、真实 `ClaudeAgentOptions` 适配、`_bundled/claude` 跨平台自包含打包器与离线 `pytest` | 无 |
| **`132`** | [132-plugin-installer-and-harness-e2e.md](./132-plugin-installer-and-harness-e2e.md) | `gates.go` 3 行大小写兼容 + `install-local-plugins.go` 四插件自包含安装（保留 `-skip-agy-sdk`）+ 容器（`golang:1.27` glibc）/Host 双模 Tier 2 联调与契约文档更新 | `130`, `131` |

---

## 4. Track C 冻结架构契约与微切片索引（`133`–`134`，自定义工具带外控制信道与标准流实时日志分离）

详见上位架构与安全真源 [tool-out-of-band-ipc-and-stream-separation-design.md](./tool-out-of-band-ipc-and-stream-separation-design.md)，核心冻结安全与兼容契约如下：

1. **工作区外独立挂载 + 非 root / Rootless Podman 分层权限 + `128-bit` 单次随机目录**：
   - 宿主机多租户隔离由未挂载的外层 `0700` 父目录（以及**仅限 `HostMode` 的** Windows 当前用户 `PROTECTED_DACL`，严禁对容器挂载目录施加）承担；容器挂载根（`/.sofa/tool-ipc`、`/.sofa/tool-ipc/{work,qc}`）显式 `Chmod(0o711)`（防枚举且允许非 root 穿越），`call-<32-hex>` 在容器模式下 `Mkdir` 后显式 `Chmod(0o777)` 抵消 `umask 0022`（`HostMode` 保持 `0700`）；`GenerateGoToolWrapper` 写盘显式 `Chmod(0o644)` 兼容 Linux Rootless Podman subuid 读取；
   - 每次调用生成 `128-bit` `crypto/rand` 子目录 `call-<32-hex>` 并注入 `SOFA_TOOL_RESULT_PATH`，返回前无条件 `defer` 抹除；每轮 Work/QC 前执行 `ScrubToolIPCDir`（对非符号链接子目录递归 `Chmod(0o700)` 后清扫并 Fail-Closed 校验返回错误）。
2. **`os.OpenRoot` 内核囚禁、`O_NOFOLLOW | O_NONBLOCK`、`uint64(Nlink) != 1` 与零签名破坏 `4 MiB + 1` 有界捕获**：
   - 宿主机读取全程走 Go 1.27 `os.OpenRoot` + `Lstat` 预检 + Unix `O_RDONLY | O_NOFOLLOW | O_NONBLOCK` + `f.Stat()` 常规文件与 `uint64(st.Nlink) != 1` 跨架构硬链接校验 + `Readdirnames` 严检（防 `chmod 0100` 绕过）+ `4 MiB` `io.LimitReader`；
   - `PodmanEngine`/`HostEngine`/`OneShotContainerRunner` 标准流统一改用 `4 MiB + 1` `cappedBuffer` + `WaitDelay = 2s`（零修改 `ContainerExecFunc` / `ToolExecFactory` 签名即可精准检测 `len(stdout) > 4 MiB` 截断）；同步更新 `trap "probe"` 的 `probeToolOutputViolationMarkers` 保持 `ErrProbeOutput` 分类。
3. **双层脱敏、`internal/redact` `ScrubStreamChunk`、`ctx` 流透传与 Work/QC 双阶段观测**：
   - 拦截用户 `Env`/`EnvRefs` 中一切 `(?i)^SOFA_TOOL_` 键（`action "tool"` 复用既有 `req.EnvVars` 的 `SOFA_*` 拦截且不碰 `req.EnvRefs`），`SanitizeHostBaseEnv` 剥离父进程 `(?i)^SOFA_TOOL_`；报错先 `redactSecrets`（保 `"[REDACTED]"` 兼容）再叠 `Redactor.Scrub`，全路径严禁泄露宿主机 `hostRootDir`；
   - 切片 `134` 在 `internal/redact.Redactor` 内聚 `ScrubStreamChunk`（`8 KiB` 滑窗、原始字节切分防负索引 Panic、UTF-8 最多 `3` 字节有界回退防 `0x80` 死循环、跨界慢路径沿 `patterns` 贪心步进），经 `ctx` 透传 `StreamingEngine.ExecStream`（零破坏 `withHostDeviceEnv` GPU 租约隔离），`redactingLineStreamer` 执行单次 `Write(p)` 批内多行合并 + `2 MiB`/`2048` 事件双熔断 + 完整行带尾 `\n`（对齐前端 `logStream.ts` `DELTA_KINDS`），并同步补齐 `RunQCPhase` 的 `OnEvent` 绑定使 Work 与 QC 双阶段对称流式直推 `nodeLogPipeline`。

| 切片编号 | 蓝图文档 | 核心交付范围（严格限制单切片文件数与认知负荷） | 前置依赖 |
| :--- | :--- | :--- | :---: |
| **`133`** | [133-tool-result-ipc-and-security-fencing.md](./133-tool-result-ipc-and-security-fencing.md) | `/.sofa/tool-ipc`（外层 `0700` + 挂载 `0711` + `call-<32-hex>` `0777` + `go_tool` `0644`，Host 专属 Windows `PROTECTED_DACL`）、`4 MiB + 1` `cappedBuffer`、`os.OpenRoot` + `O_NOFOLLOW\|O_NONBLOCK` + `uint64(Nlink) != 1` + `Readdirnames` 严检、`(?i)^SOFA_TOOL_` 锁死、双层脱敏、`trap "probe"` marker 与全拓扑打通 | 无 |
| **`134`** | [134-tool-stdio-live-log-streaming.md](./134-tool-stdio-live-log-streaming.md) | `redact.Redactor.{MaxPatternLen,Merge,ScrubStreamChunk}`（`8 KiB` 滑窗 + UTF-8 有界回退 + 贪心慢路径）、`ctx` 透传 `StreamingEngine.ExecStream`（零破坏 `withHostDeviceEnv`）、批内合并 + `2 MiB`/`2048` 事件双熔断 + 带尾 `\n` 对齐 `logStream.ts`、Work & QC 双阶段 `EmitToolOutput` 与 `LastActivity()` 验证 | `133` |

---

## 5. Track D 冻结架构契约与保姆级微切片索引（`135`–`142`，多容器运行时 `docker` / `nerdctl` / `katacontainer` / `gvisor`、嵌套虚拟化调度与 Web UI 可观测性）

详见上位架构与安全真源 [multi-runtime-sandbox-and-nested-virt-scheduling-design.md](./multi-runtime-sandbox-and-nested-virt-scheduling-design.md)，核心冻结契约如下：

1. **统一 `nerdctl` 控制面、gVisor 标准流保真与跨内核回环 TCP `RSA-4096` `AutoMTLS`**：
   - 清空 CLI `--runtime-bin` 的 Cobra 默认值 `"podman"`，使 `PodmanEngine` 支持单进程并发追踪、跨实例共享注册表防泄漏地驱动 `podman`、`docker`、`nerdctl`、`katacontainer`（`nerdctl --runtime io.containerd.kata.v2`）与 `gvisor`（`nerdctl --log-driver=none --runtime io.containerd.runsc.v1`），剔除 `docker`/`nerdctl` 不支持的 `rm -t 2` 参数；
   - 针对 `gvisor` 下 `--log-driver=none` 前台 `run --rm` 无标准流输出的物理特性，短生命周期执行（含带嵌套的独立 `runGatekeeper`、`action "tool"`、`trap "probe"` 与 `ContainerRunner`）统一采用 `run -d --log-driver=none` + `exec -i` + 同步 `rm -f -v`（`runGatekeeper` 在 `snap.reconcileAndRestore` 前同步删容器消除 TOCTOU）；
   - `katacontainer` 与 `gvisor` 在 Plan 期强制 `network = "bridge"`，在所有宿主 OS 上均启用 `-p 127.0.0.1::19500` + `pkg/harnessplugin` 原生 `0.0.0.0:19500`（`ExecContainerRunner.PluginToHost` 完整接纳 `"0.0.0.0"` 与 `"::1"`）**RSA-4096** `AutoMTLS` TCP 通道，只读 `stdout` 免疫 Windows `wsl.exe` `stderr` 代理告警。
2. **全仓清零 `ECDSA P-256`、`katacontainer` & `gvisor` 统一双沙箱 `RSA-4096` mTLS Sidecar、`cpu.nested_virt` 打标与 API/Web UI 透出**：
   - 全仓自签证书（`pkg/harnessplugin` 容器 TCP `:19500`、Python `handshake.py`、`SidecarTLSBundle`）**彻底清零 `ECDSA P-256` / `SECP256R1`**，统一强制 `RSA-4096`（注：非容器 `plugin.Serve` 保持上游原生 `AutoMTLS` 流程，不注入 `TLSProvider`）；
   - `sofa worker`（及 `sofa server --dev`）启动时探测 Linux 原生 `sysfs`/`/dev/kvm` 或 Rancher Desktop `rdctl` VM（含 Apple Silicon ARM64 `nv`/`nv2` 回退与 `/opt/kata/bin` 发现），打上 `cpu.nested_virt = "true"|"false"` 标签（配 `--nested-virt=auto|true|false` / `SOFA_WORKER_NESTED_VIRT`）并发现 `katacontainer` 与 `gvisor`；`SchedulerDemandFor` 仅自动注入 `runtime set_contains <rt>`（解绑 `cpu.nested_virt` 自动强加，保留供显式 `constraint` 使用）；
   - `katacontainer`（双平级 L1 MicroVM）与 `gvisor`（双 Sentry）开启 `container_nesting` 时，**主沙箱始终零特权**，统一在 Plan 期限定 `container_nesting.runtime = "docker"`（`"docker:27-dind"`），启动专属 `sofa-net-<hash>` 网桥 + 两阶段预生成（`server-key.pem` / `probe-key.pem` 强制 `0600`，`< 2ms` `ActivateServerCert`）**`RSA-4096` 双向 TLS Sidecar**（统一 `--cap-add all --security-opt seccomp=unconfined` 严禁 `--privileged`；`gvisor` 挂 `--tmpfs /var/lib/docker:exec`，`katacontainer` 挂稀疏 `ext4` loop 卷或 `tmpfs` 规避 `virtiofs` `overlay2` `EINVAL`）；
   - `GET /api/v1/workers`（含 MCP `sofa://workers/capacity`）、`sofa workers list` 与 Vue 3 `WorkersView.vue` 结构化返回并展示/筛选每台 Worker 的 `supported_runtimes` 与 `nested_virt` 状态。

| 切片编号 | 蓝图文档 | 核心交付范围（严格限制单切片文件数与认知负荷，零 Go/Vue 跨栈混改） | 前置依赖 |
| :--- | :--- | :--- | :---: |
| **`135`** | [135-sandbox-schema-and-nested-virt-demand.md](./135-sandbox-schema-and-nested-virt-demand.md) | 仅 `internal/sandbox/spec`（4 文件）：`katacontainer` & `gvisor` HCL Schema（Plan 期强制 `network="bridge"` 与 `container_nesting` `docker`/`docker:27-dind`、放行 CDI `resources.device`、`cpu.nested_virt` 白名单）+ `SchedulerDemandFor` 仅注入 `runtime` 隐式约束 | 无 |
| **`136`** | [136-worker-nested-virt-and-shim-probing.md](./136-worker-nested-virt-and-shim-probing.md) | 仅 `internal/sysinfo` + `internal/cli`：原生 Linux `sysfs`/`/dev/kvm` 与 Rancher Desktop `rdctl`（含 Apple Silicon ARM64 `nv`/`nv2` 与 `/opt/kata/bin`）`VirtReader` 探测、输出 `cpu.nested_virt`、发现 `katacontainer`/`gvisor`、暴露 `--nested-virt` | `135` |
| **`137`** | [137-sandbox-multi-runtime-engine-core.md](./137-sandbox-multi-runtime-engine-core.md) | 仅 `internal/sandbox/runtime`（5 文件）：`ResolveContainerBackend`、跨实例防泄漏多运行时容器账本、剔除 `docker`/`nerdctl` `rm -t 2`、隔离内核 `-p 127.0.0.1::19500`、`gvisor` `runGatekeeper` `reconcileAndRestore` 前同步删容器 | `135` |
| **`138`** | [138-harness-tcp-bridge-and-launcher-wiring.md](./138-harness-tcp-bridge-and-launcher-wiring.md) | `internal/harness/runtime` + `internal/worker/{runner,daemon}` + `internal/cli`：清空 `--runtime-bin` Cobra 默认值 `"podman"`、`PluginToHost` 接纳 `"0.0.0.0:19500"`、`.Output()` 防 `stderr` 污染、`OneShotContainerRunner` 透传 `ToolIPCDir` 与全 4 处启动器 `nerdctl` 路由 | `137` |
| **`139`** | [139-repo-p256-elimination-and-rsa4096-mtls-pki.md](./139-repo-p256-elimination-and-rsa4096-mtls-pki.md) | 全仓清零 `ECDSA P-256`（`pkg/harnessplugin` 容器 TCP `RSA-4096` + `TLS 1.3`、Python `handshake.py` `RSA-4096`、`bridge_test.go`）+ 两阶段预生成零竞态、`0600` 私钥分权的 `SidecarTLSBundle`（`PrepareSidecarTLSBundle` + `ActivateServerCert`） | `138` |
| **`140`** | [140-isolated-kernel-mtls-sidecar-prompt-and-tier2-e2e.md](./140-isolated-kernel-mtls-sidecar-prompt-and-tier2-e2e.md) | `katacontainer` 双 MicroVM 与 `gvisor` DinG 统一 `BuildIsolatedSidecarRunArgs`（`--cap-add all`、动态 `startup_timeout`、loop-ext4/`tmpfs` `/var/lib/docker`、五步逆序清理）、统一隔离内核 mTLS 提示词、含 `:19500` `GetCapabilities` 真机 Tier 2 E2E 与 `docs/hcl-contract.md` 同步 | `139` |
| **`141`** | [141-workers-api-and-cli-runtime-nested-virt.md](./141-workers-api-and-cli-runtime-nested-virt.md) | 纯 Go 后端（5 文件）：`GET /api/v1/workers`（及 MCP `sofa://workers/capacity`）返回 `supported_runtimes` 与 `nested_virt` 并白名单放行 `cpu.nested_virt`、`sofa workers list` 新增 `RUNTIMES`/`NESTED_VIRT` 列、`uidemo` 多运行时夹具 | `136` |
| **`142`** | [142-web-ui-workers-runtime-and-nested-virt.md](./142-web-ui-workers-runtime-and-nested-virt.md) | 纯前端 Vue 3（3 文件）：`WorkersView.vue` 精确消费 `Array.isArray(worker.supported_runtimes)`、新增 `Nested Virt: On/Off` 徽标与 `Nested Virt Only` 筛选开关及 Vitest 单测 | `141` |

---

## 6. Track E 冻结架构契约与保姆级微切片索引（`143`–`151`，Worker 污点与任务容忍度调度、四类生命周期事件与零竞态排干运维）

详见上位架构与安全真源 [worker-taints-tolerations-and-lifecycle-events-design.md](./worker-taints-tolerations-and-lifecycle-events-design.md)，核心冻结契约如下：

1. **任务层专属动态 `tolerations`、子集准入（`proc.Taints ⊆ req.Tolerations`）与 `after` 链统一占槽**：
   - `tolerations = [...]`（`set(string)`，标识符正则 `^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`，上限 `64`）仅允许声明在任务块（`worker`、`dynamic_worker`/`serialized_worker` 的 `workers` 单元素对象、`merge`、`action`、以及落 Worker 执行的 `trap "probe"` / `trap "github_pr"`；禁止写在 `sandbox`、`dynamic_worker`/`serialized_worker` 外层块或纯控制面 `trap "human"` / `trap "timer"` 上），且全块支持引用上游节点及 `caller` 运行期动态输出（`applyeval` 动态求值）；
   - `ProcessRegistryActor` 新增第 7 拒绝漏斗维度 `PlacementRejections.Tainted`（`tainted=%d`）并在 `UpdateTaints` 时自动复核清理失效的 `ActiveDrain`；`RunActor` 将 `after` 链 `action`（无机器时转 `QUEUED_SLOT` 重试而非报错）与 `poll_trap`（`NoQueue: true` 单 Tick 占槽即放）全面纳入 `ClaimSlot` / `ReleaseSlot`。
2. **重启清零 vs `selfFenceAndRotate` 污点保持、REST/MCP/CLI/Web UI 同构管控与四大生命周期事件**：
   - `sofa worker --taint` / `SOFA_WORKER_TAINTS` 在进程真正重启时按启动参数初始化（未传即无污点 `[]`），而在未退出进程的 `selfFenceAndRotate` 中通过 `HeartbeatResp.{Taints,TaintsKnown}` 无损继承动态污点；
   - `ProcessRegistryActor` 锁外异步向 `sofa.worker.events` 发布并接入 WebSocket `/api/v1/ws` 与 SEP-3415（`poll`/`stream`/`webhook` + `sofa.control.event`）：`sofa.worker.task_started`、`sofa.worker.drained`（仅在任务数 `>0 -> 0` 自然归零或对 `0` 任务存活机器引入新污点时触发；幂等重打、`untaint` 与 `DEAD` 崩溃绝不误发）、`sofa.worker.taints_cleared` 与 `sofa.worker.liveness_changed`；
   - 提供 `PUT`/`PATCH /api/v1/workers/{id}/taints`、默认开放的 MCP 写工具 `sofa_update_worker_taints`、CLI `sofa workers taint [--replace] [--wait]` / `untaint [--all]` / `wait-idle [--allow-untainted]`（Subscribe-Before-Snapshot 零竞态协议，退出码 `0`=排空、`1`=不存在或 `DEAD`、`2`=用法错误、`3`=污点被清空/未封锁中止、`124`=超时）及 Vue 3 `WorkersView` 污点内联管理面板。

| 切片编号 | 蓝图文档 | 核心交付范围（严格限制单切片文件数与认知负荷，零 Go/Vue 跨栈混改） | 前置依赖 |
| :--- | :--- | :--- | :---: |
| **`143`** | [143-worker-and-merge-tolerations-schema-and-applyeval.md](./143-worker-and-merge-tolerations-schema-and-applyeval.md) | `internal/spec/taints.go` 原语 + `worker` / `dynamic_worker` & `serialized_worker` 单元素 / `merge` 的 `tolerations` HCL Schema、Plan 导出、`applyeval` 动态求值与 `diverge` 支持 | 无 |
| **`144`** | [144-action-and-trap-tolerations-schema-and-applyeval.md](./144-action-and-trap-tolerations-schema-and-applyeval.md) | `action` 与 `trap`（`probe`/`github_pr`，拦截 `human`/`timer`）的 `tolerations` HCL Schema、`applyeval` 含 `caller`/前序输出的动态求值与 `docs/hcl-contract.md` 同步 | `143` |
| **`145`** | [145-registry-worker-taints-placement-funnel-and-events.md](./145-registry-worker-taints-placement-funnel-and-events.md) | 仅共享协议 `internal/actor/registry/types.go`（+`ClientStub`）与线上生成版 `contracts/actors/registry_spec.go` + `internal/actor/gen/registry`：`ProcessRecord.Taints`、`UpdateTaints`（联动 `ActiveDrain`）、`PlacementRejections.Tainted`、`NoQueue`、`HeartbeatResp` 回传污点与锁外发布 4 类生命周期事件 | `129d`, `143` |
| **`146`** | [146-actor-dispatch-tolerations-and-after-slot-leases.md](./146-actor-dispatch-tolerations-and-after-slot-leases.md) | `NodeActor` / `MergeActor`（共享 DTO `merge/types.go` + 线上 `gen/merge`）`Tolerations` 透传 + `RunActor` `after` 链 `action`（`QUEUED_SLOT` 重试）与 `poll_trap`（`NoQueue: true`）全面纳入 `ClaimSlot`/`ReleaseSlot` | `129c`, `144`, `145` |
| **`147`** | [147-worker-startup-taints-and-self-fence-preservation.md](./147-worker-startup-taints-and-self-fence-preservation.md) | `sofa worker --taint` / `SOFA_WORKER_TAINTS`（含 `server --dev`）启动初始化与 `WorkerDaemon` 未退出进程 `selfFenceAndRotate` 动态污点无损保持 | `145` |
| **`148`** | [148-workers-taints-rest-api-and-mcp-tool.md](./148-workers-taints-rest-api-and-mcp-tool.md) | `GET /api/v1/workers`（含 `sofa://workers/capacity`）透出 `taints` & `tainted`、`PUT`/`PATCH /api/v1/workers/{id}/taints`、MCP `sofa_update_worker_taints` 与 `uidemo` 支持 | `145` |
| **`149`** | [149-sep3415-and-ws-worker-lifecycle-events.md](./149-sep3415-and-ws-worker-lifecycle-events.md) | `Server` 订阅 `sofa.worker.events` 扇出 WebSocket 与 `EventIngestor.ObserveWorkerEvent`，SEP-3415 扩展 `sofa.worker.{task_started,drained,taints_cleared,liveness_changed}` | `145` |
| **`150`** | [150-cli-workers-taint-untaint-wait-idle-and-events-watch.md](./150-cli-workers-taint-untaint-wait-idle-and-events-watch.md) | 仅 `internal/cli`：`workers list` `TAINTS` 列、`workers taint [--replace] [--wait]` / `untaint [--all]` / `wait-idle`（退出码 `3` 污点清空保护）与 `events watch --worker` | `148`, `149` |
| **`151`** | [151-web-ui-workers-taints-display-filter-and-editor.md](./151-web-ui-workers-taints-display-filter-and-editor.md) | 纯前端 Vue 3（4 文件）：`WorkersView.vue` 污点胶囊、`Drained` 徽标、内联增删/清空交互（`DEAD` 只读）、`taint-filter` 筛选、`Tainted` 漏斗展示与 Vitest 单测 | `148` |
