# Stage 17 总体设计：`nib` 通用长任务调度平台、宿主托管沙箱与多负载统一控制台

> **文档角色**：Stage 17（`279a`–`298b`，4 个 Track 共 49 个微切片）的架构、协议与边界唯一真源。
> **适用范围**：`nib/` 全栈（`model`、`actor/{task,registry,gen}`、`contracts/`、`server`、`client`、`blob`、`checkpoint`、`spec`、`specgen`、`sandbox`、`session`、`worker`、`proto/nib/executor/v1`、`pkg/nibexecutor/v1`、`web/`、`webui/`）、`contracts/actors/` 形式化规约，以及 `sofa` 适配侧（`internal/session`、`internal/checkpoint`、`internal/spec`、`internal/worker/runner`、`cmd/sofa-executor`、`internal/server`）。
> **核心目标**：彻底剥离 `nib/` 中残余的 `sofa` 领域知识（`work`/`qc`/`arbitrator`/`gatekeeper`/`merge`/`trap`），将 `nib` 演进为可独立拆仓（`github.com/lonegunmanb/nib`）的**通用有状态长任务调度平台**，以零领域硬编码承载 `sofa`、`r42`、`nerv` 以及类 Kubernetes `Job` / `Deployment` 工作负载，并提供插件 Schema 驱动的统一 Web GUI。

---

## 1. 平台定位、四类真实负载矩阵与宪法级边界

### 1.1 平台定位（宪法原则）

`nib` 是面向有状态长任务（兼容 AI Agent、人机协同、常驻采集器与传统容器负载）的**通用分布式调度与运行内核**，职责类比 Kubernetes 的 `apiserver + scheduler + kubelet + CRI`：

1. **`nib` 只负责**：集群节点（Worker 虚拟机、CPU/内存/GPU/架构/Label/Taint）管理、Task 调度与租约围栏 `(Generation, Attempt, LeaseID, CheckpointSeq)`、纯状态依赖门控（`DependsOn`）、Namespace 级多租户与零明文 `SecretRef` 托管、命名空间隔离 Blob 与跨 Namespace 只读 Grant、可靠游标事件日志、宿主托管通用 Sandbox 原语，以及基于插件声明 Schema 的统一观测 GUI。
2. **`nib` 绝对不负责**：
   - 不包含任何上层产品业务语义（`work`、`qc`、`duo_review`/`arbitrator`、`negotiation`、`gatekeeper`、`merge`、`trap`、`research`、`collection`、`nerv` 半格规则等）；
   - 不解析任务 `Payload` 内部业务字段、不做 HCL/变量表达式求值、不做动态 DAG 展开、不做上游 `ArtifactRef` 自动注入（由各上层控制器负责，如 `sofa`/`r42` 的 `import_artifact`）；
   - 不提供服务网格、反向代理或入站负载均衡（常驻服务只做单向出站 + `Ready`/元数据上报）；
   - 严守 `[NIB001]`–`[NIB003]`（`nib/...` 含测试严禁导入 `sofa/{internal,cmd,tools,pkg}`）与 `hookspurity`（`HP001`–`HP005`）。
3. **外部控制器与执行器插件双端解耦**：
   - **上层控制面**：`sofa`、`r42`、`nerv`、`JobController`、`DeploymentController` 均为**完全独立的外部进程**，通过 Namespace 作用域 API 凭证与可靠游标事件日志驱动 `nib`。
   - **下层数据面**：具体工作负载的生命周期解释（容器数量、内部阶段、是否使用 Harness/Git、是否支持 Checkpoint/Pause/Interact）由对应外部执行器插件（`sofa.worker.v1`、`r42.research.v1`）或官方内置通用容器执行器（`sandbox.container`）负责。

### 1.2 四类真实负载需求矩阵

| 负载系统 | 典型任务形态 | 容器拓扑复杂度 | Worker 失联恢复语义 | 对 `nib` 的核心能力需求 |
| :--- | :--- | :--- | :--- | :--- |
| **`sofa`** | 有穷重型长任务（编码 → 门禁 → QC → 仲裁） | **高**：`.git` 隔离挂载、4 角色双安全域目录、无特权 DinD sidecar、Harness | 默认自动换机续跑（带 Checkpoint，插件按 `(TaskID, Attempt)` 幂等） | 宿主托管通用容器原语 + `scratch_dir` + 宿主策略受控 `docker_nesting`、`LLMProxy`、Checkpoint、Pause、Decision、通用 `Interact` 旁路提问 |
| **`r42`** | 有穷多阶段研究（Collection → Research → Final QC） | **中**：普通隔离容器 + Harness + 联网/检索 | 默认自动换机续跑（带 Checkpoint） | 通用容器、Harness/Session 纯 SDK 库、`LLMProxy`、Blob 产物、人机 `Decision`、DAG 拓扑展示与 Schema 阶段渲染 |
| **`nerv`** | **常驻采集器** + **≤120s 只读短任务** + **原子动作 / `nib_run_task`** | **低**：单容器/自定义镜像 + 独立出站（直投 `nerv` Ingress） | **混合**：采集器与幂等动作默认自动续跑；**不可重放动作严禁自动重放**（`RequeueOnWorkerLoss=false`） | `sandbox.container` 内置执行器、`dedicated:nerv` 污点防饥饿、`Ready` 上报与优雅排空、可靠游标 `WatchEvents`、跨 Namespace 只读 Blob 授权 |
| **类 K8s `Job` / `Deployment`** | 批处理流水线 / 无状态常驻副本 | **低**：标准单/多容器 | `Job` 默认换机或限时失败；`Deployment` 可选 `RequeueOnWorkerLoss=false` 由外部控制器拉新副本 | `sandbox.container`、批量提交 + 纯状态 `DependsOn`（含 `on_ready`）、`Ready`/注解上报、可选无 Checkpoint 运行 |

### 1.3 三层独立仓库蓝图（面向 `github.com/lonegunmanb/nib`）

```text
┌──────────────────────────────────────────────────────────────────────────────┐
│                 独立外部控制器进程（完全位于 nib 仓库之外）                     │
│  sofa 控制器(DAG) │ r42 控制器(DAG) │ nerv 控制面 │ Job/Deployment 控制器    │
└──────────────┬───────────────┬──────────────┬─────────────────┬──────────────┘
               │ Namespace 作用域 REST / SSE / 可靠游标 WatchEvents │
┌──────────────▼────────────────────────────────────────────────▼──────────────┐
│                     nib 独立仓库 (github.com/lonegunmanb/nib)                 │
│                                                                              │
│  [L1 控制面内核]                                                              │
│   - model: TaskSpec(RequeueOnWorkerLoss/DependsOn/RunRef/TaskKind) + SecretRef│
│   - actor/task & actor/gen/task: 单任务状态机(Ready/WORKER_LOST/WAITING_DEPS) │
│   - actor/registry & actor/gen/registry: Worker 虚拟机池/GPU/污点/驱逐         │
│   - contracts/{turngate,workerstate,depgate,task,registry}: TLA+ 规约真源     │
│   - server: Namespace 鉴权、SubmitTasks 批量提交、Run 分组、Schema 注册表、    │
│             可靠游标 EventJournal、跨 NS Blob Grant、通用 Interact 路由、WSHub │
│   - web / webui: 领域无关 Vue 3 统一控制台（Runs/DAG/Inspector/Catalog/Workers）│
│                                                                              │
│  [L2 Worker 节点与宿主托管能力]                                                │
│   - worker: TaskWorker、租约围栏、NamespacePolicy Secret 解析、LLMProxy、      │
│             HostHelper、Interact 路由与流式脱敏                               │
│   - sandbox: 宿主托管通用容器原语(scratch_dir 牢笼/MountGroup/端口穿透/        │
│              ExecStream/策略受控 docker_nesting/多运行时清理兜底)              │
│   - worker/executor/container: 官方内置 `sandbox.container` 执行器            │
│   - proto/nib/executor/v1 & pkg/nibexecutor/v1: 唯一规范插件 gRPC 契约         │
│                                                                              │
│  [L3 无状态可复用 SDK 与形式化工具链（供外部控制器/插件按需 import）]           │
│   - harness/v2 proto + sdk/{go,python,typescript} + harness/verify           │
│   - session: 纯通用机制（TurnGate / RunGenericPhase / ContextGovernor /       │
│              Watchdog / Recovery，零 work/qc/arbitrator/sofa_*）              │
│   - actorspec / actorrt / turnrt / specgen / tlcrunner（零 MergeActor 硬编码） │
└──────────────────────────────────────────────────────────────────────────────┘
```

---

## 2. Track A：存量 `sofa` 领域残留清零清单（`279a`–`285e`）

经对仓库逐文件源码核验与真实非测试行数（LOC）测量，当前 `nib/` 生产代码中仍残留以下 `sofa` 领域耦合，在 Track A 分 16 个独立微切片（`279a`–`285e`）彻底清零并保持 `sofa` 端到端零回归：

| 残留模块 | 实测文件与精确非测试 LOC | 现有耦合点 | 目标去耦合形态与 `sofa` 迁移路径 | 切片 |
| :--- | :--- | :--- | :--- | :---: |
| **`nib/session`（Arbitrator 与参数化工具原语）** | `arbitration_opinion.go` (116), `protocol_tools.go` (870), `read_budget.go` (521) | `ArbitratorOpinion`、`ArbitratorProtocolTools`、`RunArbitratorPhase`、硬编码 `"gatekeeper/QC"` 描述与工具名 | `Arbitrator*` 整体迁回 `internal/session`（基于 `RunGenericPhase`）；`nib/session/protocol_tools.go` 提供参数化 `New*Tool` 构造原语 | `279a` |
| **`nib/session`（Work 阶段驱动与扩展接口）** | `protocol_tools.go` (870), `runner.go` (1975) | `WorkProtocolTools`、`WorkProtocolExtension`、`GitExecutableModeSetter`、`GitignoreHost`、`RunWorkPhase`、`mergePreTurnInterjections(..., qc bool)` | 补齐 `RunGenericPhase` 全量 Work 生命周期能力；将 `Work*` 与 Git 接口整体迁回 `internal/session` | `279b` |
| **`nib/session`（QC/Negotiation/Handoff 策略）** | `gates.go` (2570), `context_governor.go` (328), `runner.go` (`IsQC`/`qcTurnPrompt`) | `NegotiationToolLockDenialReason`、`negotiationHostToolAllowed`、`isReadOnlyQCSessionRole`、`isQCHandoffRole`、`SetQCListIssuesAvailable`、`QCHandoffPromptGuidance`、`qcHandoffDrainingAdvisory`、`IsQC`/`qcTurnPrompt` | 抽离为注入式 `GatePolicyConfig` / `HandoffPolicy` / `PreTurnPrompt` 回调接口；`sofa` 专用 QC/Negotiation 策略与提示词迁回 `internal/session` | `280a` |
| **`nib/session`（PathScope/PreviousEpoch/Interjection/ReadBudget）** | `path_scope.go` (383), `read_budget.go` (521), `gates_read_budget.go` (1009), `previous_epoch.go` (52), `diary.go` (823) | `ResolveQCPathScope`/`CanonicalQCPath`、`/.sofa/*`、`isExemptProtocolTool` 硬编码 `sofa_qc_*`、`isReadOnlyCheckpointRole`、`PreviousEpochReference`/`ToolSofaPrevious*`、9 个 `InterjectionTarget*` | 泛化为 `ResolvePathScope(roots)`、`ExemptProtocolTools`（绝不豁免 `HostToolReadOnly`）、`ReadOnlyBudgetExempt`、不透明 `InterjectionTarget`；`PreviousEpochReference` 与 9 个 `InterjectionTarget*` 迁回 `internal/session` | `280b` |
| **`nib/session`（`ProtocolToolNames`、`OutcomeQCCompleted` 与零命中清零）** | `protocol_tools.go` (870), `checkpoint_watchdog.go` (252), `remediation.go` (193), `pseudo_tool.go` (85), `gates.go` (2570), `runner.go` (1975), `recovery.go` (286) | 7 个 `ToolSofa*` 常量、`OutcomeQCCompleted`、`IgnoreRuleToolName="sofa_gitignore"`、`sofa_read_mcp_resource` 及全部 `sofa_*` 提示词/注释 | 新增 `ProtocolToolNames`/`DefaultProtocolToolNames()`，将 7 个 `ToolSofa*` 与 `OutcomeQCCompleted` 迁回 `internal/session`；全包 `nib/session/*.go`（非测试）完成 `0` 命中审计 | `280c` |
| **`nib/checkpoint`（Git 与 QC 字段剥离）** | `checkpoint/record.go` (149), `checkpoint/selection.go` (91), `checkpoint/gatekeeper.go` (60), `internal/checkpoint/model.go` (68) | Git/QC 字段（`Branch`/`*SHA`/`QCReprosSnapshot`/`ConsecutivePedanticRounds`/`QCCircuitBroken`/`QCLedgerSnapshot`、`ValidatePromotableRecord`、`IsValidCommitSHA`） | `nib/checkpoint` 保留通用 `CheckpointEnvelope`（含 `DomainMeta json.RawMessage` + `Clone()`）与 `OrderedCandidates`/`IsLifecycleMarker`；含 Git+QC 的 `CheckpointRecord` 与 `ValidatePromotableRecord` 迁回 `internal/checkpoint`（保持历史 Dapr JSON 兼容；`gatekeeper.go` 内联本地校验待 `285` 迁出） | `281a` |
| **`nib/actor/registry`、`nib/brand`、`nib/client`、`nib/server/blobs`** | `brand/config.go` (81), `registry/types.go` (882), `registry/domain/events.go` (126), `client/task_events.go` (59), `server/blobs.go` (398) | `TaskKind{Worker,Merge,Action,TrapPoll}`、`DefaultWorkerEventsTopic="sofa.worker.events"`、`RunID`/`NodeAddr`、`X-Sofa-Sha256` | `registry` 改为不透明 `TaskKind` + 既有 `NoQueue`、`brand.Config` 统一事件主题并消除外置/嵌入式脑裂、`GroupID`/`SlotLabel` 兼容投影；`blobs.go` 同时发 `X-Nib-Sha256` 与 `X-Sofa-Sha256`（`nib/spec/gatekeeper.go` 随 `284` 迁出） | `281b` |
| **`nib/specgen`** | `compose.go` (571), `gen_compose.go` (1108), `gen_compose_template.go` (1168) | 硬编码 `ComposePatternMergeRegistry = "merge_registry"` 与 `To: "MergeActor"` 路由映射 | 泛化为声明式 `ComposeRoleSpec`（`Participants` / `Routes`），为既有 `contracts/actors/merge_registry_compose.go` 保留声明式描述映射，使 `nerv`/`sofa`/`r42` 零改动复用双生成引擎 | `282` |
| **`nib/sandbox/runtime`（容器根、Sidecar TLS 与 LLMProxy 碰撞解耦）** | `spec.go` (1183), `sidecar_tls.go` (371), `sidecar.go` (712), `llm_proxy.go` (194), `node_container_mounts.go` (299) | `/.sofa/*`、`HOME=/tmp/sofa-home`、`sofa-etls-*`、TLS 证书 CN/Org `"sofa"`、`QCReprosDir` 字段、`llm_proxy.go` 整目录封锁 `/.nib/` | 引入可校验 `ContainerRoot`（默认 `/.nib`）与 `HomeDir`（默认 `/tmp/nib-home`）、收窄 `llm_proxy.go` 保留仅拦截 `/.nib` 与 `/.nib/llm-proxy.sock`、`ExtraMounts` 替代 `QCReprosDir`、中性化 `nib-etls-*` 与 TLS 证书并更新 `container_runner.go`/`tool/runtime/executor.go` | `283a` |
| **`nib/sandbox/runtime`（长驻容器去 4 角色硬编码）** | `spec.go` (`NodeContainerSpec`), `node_container_mounts.go`, `podman.go` (`L2105-2437`), `dispatch.go` (106), `host.go` (538) | `Node{Work,QC,Expert1,Expert2}Role`、`ContainerExpert{1,2}PluginPort`、`Node*ToolIPCDir`、`NodeContainerSpec` 4 角色字段、`BuildNodeContainerMounts` | 替换为全字段 `ManagedContainerSpec` / `ManagedContainerHandle` / `StartManagedContainer`；`sofa` 4 角色拼装与 `canConsolidateRoleGroup`（4096B 预算保护）整体迁回 `internal/worker/runner/node_container_spec.go` | `283b` |
| **`nib/sandbox/runtime`（命令执行与 Gatekeeper）** | `spec.go` (`Gatekeeper*`), `host.go` (538), `podman.go` (`L1540-1780`), `dispatch.go` (106), `utf8.go` (`L70-84`), `nib/spec/gatekeeper.go` (24) | `RunGatekeepers`、`Gatekeeper*`、`sofa-gk-`/`sofa-gk-snap-*`、`nib/spec/gatekeeper.go`、硬编码 `SOFA_API_TOKEN`/`SOFA_HARNESS_PLUGIN`/`SOFA_TOOL_*` 宿主环境变量擦除列表 | 泛化为行为等价的 `RunCommands(CommandBatchSpec)` + `HostEngineOptions.ExtraStripEnv*`/`SanitizeHostBaseEnvWithPolicy`；迁出 `nib/spec/gatekeeper.go` 至 `internal/spec/gatekeeper.go` 并在 `internal/worker/runner/gatekeeper_runner.go` 承接 `sofa` 门禁适配器 | `284` |
| **`nib/worker`（去 `SofaTaskAdapter` / `PutMarker` / `qc_verdict_summary` 与迁出 `nib/checkpoint/gatekeeper.go`）** | `worker/execute.go` (853), `worker/types.go` (341), `worker/events.go` (659), `worker/node_log_archive.go` (456), `worker/checkpoint_key.go` (80), `nib/checkpoint/gatekeeper.go` (60) | `SofaTaskAdapter`、`Options.TaskBlobStore`、`newNodeLogArchiveSink`、`checkpoint_key.go`、`taskCheckpointStore.PutMarker`（`"invalid gatekeeper marker"`）、`events.go` 内置 `qc_verdict_summary` 脱敏与 `"sofa.worker.outcome"`、`nib/checkpoint/gatekeeper.go` | 替换为通用 `TaskBlobStoreForTask`、`TaskEventArchiver`、`CheckpointKeyFunc`、`CheckpointMarkerValidator`、`EventPayloadScrubber` 与 `OutcomeEventType` 钩子；迁出 `nib/checkpoint/gatekeeper.go` 至 `internal/checkpoint/gatekeeper.go` 并把 `sofa` 归档/脱敏/门禁由上层注入 | `285a` |
| **`nib/worker` & `executor.proto`（增量 v2 `Interact` 协议与 Worker `/interact_task`）** | `proto/nib/executor/v1/executor.proto` (320), `pkg/nibexecutor/v1/aliases.go` (112), `worker/executor/{spi.go(199), grpccontrol/control.go(251), process/plugin.go(596)}`, `worker/{interact.go, handlers.go, execute.go, emergency_stop.go}` | 缺少通用流式旁路交互原语；`v2 -> v1` 握手兼容与 JSON 安全流式脱敏 | 增量新增 `ExecutorPlugin.Interact`（暂保留 `RegisterSession` 保障过渡期零破坏）、`InteractiveExecutor` SPI、`v2 -> v1` 握手降级、`activeTask` 绑定具体执行器与 `POST /interact_task`（NDJSON 流式、JSON 叶字段脱敏 + 尾部 flush、E-Stop/selfFence 取消） | `285b` |
| **`nib/server` & `nib/client`（流式 `POST /api/v1/tasks/{task_id}/interact`）** | `nib/server/{interact.go, server.go, interfaces.go, adapters.go}`, `nib/client/interact.go` | 控制面缺少流式任务旁路交互路由与客户端（Dapr 一元 gRPC 不可流式） | 通过 Dapr HTTP service invocation 流式转发 `/interact_task` NDJSON → SSE/JSON，提供 `404`/`409`/`422`/`504` 映射及 `nib/client` 同步与流式双方法 | `285c` |
| **`sofa` Sidecar 迁回 `internal/worker/runner` 与 `Interact` 桥接** | `internal/worker/runner/{sidecar_manager.go, session_registry.go, sofa_worker_executor.go}`, `internal/server/{sidecar_handlers.go, nib_proxy.go}`, `internal/cli/{worker_cmd.go, server_cmd.go}` | `sofa` 依赖 `nib/worker` 内置 `SidecarManager` 与 `/sidecar_*` 路由 | 将 `SidecarManager`/`SessionRegistry` 迁入 `internal/worker/runner` 实现 `Interact`（含 `embeddedTempRootExecutor` 透传与 E-Stop 清理），`internal/server` 经 `nib/client.InteractTask` 保持 Stage-11 `202 Accepted` / `"sofa.node.sidecar"` / 8 冻结错误码零回归 | `285d` |
| **`nib/worker` & `executor.proto` 清零 `RegisterSession` 与旧 `sidecar*.go`** | `nib/worker/{sidecar*.go(1694), executor/sessions.go(126), execute.go, emergency_stop.go, handlers.go, types.go, worker.go, adapters.go}`, `executor.proto`, `cmd/sofa-executor/main.go` | 过渡保留的 `RegisterSession`、`SessionRecord`、`sidecar*.go`、`sessions.go`、`"work"`/`"qc"` 白名单与 `"sofa.node.sidecar"` | 彻底删除上述文件与符号、重生成 pb、刷新 `nib_dependency_snapshot.json`，完成 Track A 全量零命中总审计 | `285e` |

---

## 3. Track B：宿主托管通用 Sandbox 原语与内置 `sandbox.container` 执行器（`286a`–`288c`）

### 3.1 为什么 Sandbox 必须由 `nib worker` 宿主托管（而非插件直连容器引擎）

Worker 节点是 `nib` 管理的共享虚拟机池（混部 `sofa`、`r42`、`nerv`、`Job`/`Deployment`）。若外部插件直接操作宿主机容器引擎：
1. 插件获得宿主机近似 root 权限，直接击穿 Namespace 隔离；
2. 插件 OOM 或被 `SIGKILL` 后，宿主无法可靠回收其拉起的孤儿容器、私有网络与 DinD sidecar；
3. 强制锁定 Go 语言且每次运行时升级都要求重编全部外部插件。

因此 Stage 17 采用 **宿主托管 CRI 风格原语（Host-Mediated Sandbox Capability）**：
- `nib worker` 宿主统一掌握 `podman` / `docker` / `nerdctl` / `katacontainer` / `gvisor` 生命周期；
- 所有容器、网络、端口转发与 sidecar 在宿主内存账本中强绑定至 `(TaskID, Generation, Attempt, LeaseID)`；任务结束、取消、租约丢失、`selfFence` 或 E-Stop 时，宿主 **100% 强制清理**；
- `Harness`（`nib.harness.v2`）与通用 `Session` 引擎（`TurnGate`、`RunGenericPhase`、`ContextGovernor`）保持为纯无状态 SDK 库，由 `sofa-executor` / `r42-executor` 自行 import 驱动；`nib worker` 内核**完全不感知 LLM、Prompt 或 Agent**，只提供 `LLMProxy` 与端口/UDS 穿透两个基础设施能力。

### 3.2 Task 专属 `scratch_dir` 路径牢笼、TOCTOU 边界与策略授权

1. **目录分配与威胁模型**：
   - `nib worker` 为每次 `(TaskID, Generation, Attempt)` 创建独立目录 `<worker_data_dir>/scratch/<namespace>/<task_id>/g<gen>-a<attempt>/`（权限 `0700`），通过 `DescribeRuntimeResponse.capabilities.sandboxes.scratch_dir` 告知插件。
   - **威胁模型边界**：本地 `ExecutorPlugin` 为运维部署的受信任宿主子进程（与 `nib worker` 同机）；宿主侧路径牢笼防御插件配置错误、LLM/用户载荷驱动的路径穿越与符号链接逃逸，同时结合容器隔离防止容器内进程穿透宿主机。
2. **严格路径牢笼与防 TOCTOU 措施**：
   - 插件请求的 `MountSpec.host_subpath` **必须是相对路径**（拒绝绝对路径、盘符前缀、`..`、NUL 字节）；
   - 宿主通过 `os.OpenRoot(scratchDir)` 逐级以 `O_NOFOLLOW` 检查路径链，**显式拒绝路径中任何符号链接组件**，并在构造挂载源时将解析后的受限目录设为只读挂载（若挂载类型为 `:ro`）或按 `CreateContainer` 原子快照校验；
   - **容器 root 文件清理兜底**：销毁 Sandbox 清理 `scratch_dir` 时，若宿主机普通用户 `os.RemoveAll` 遇到容器进程留下的 root 属主文件（`EACCES`/`EPERM`），宿主自动回退调用 `podman unshare rm -rf`（Rootless Podman）或极简一次性清理容器（挂载该目录执行清理）完成 100% 回收，严禁遗留孤儿目录打满磁盘。
3. **宿主侧策略强制授权（严禁信任插件自声明）**：
   - `docker_nesting` 与只读 `NamedHostMount`（如宿主机已安装的 Harness 二进制目录或 `go/pkg/mod` 缓存）**绝对不允许由插件在请求中自声明授权**；
   - 必须在 `nib worker` 静态配置 `WorkerPolicy.Namespaces[ns]`（与控制面核验的 `TaskSpec.Owner.Namespace` 绑定）中白名单配置 `AllowDockerNesting bool` 与 `AllowedNamedHostMounts []string`；未命中白名单时 `CreateSandbox` 直接返回 `codes.PermissionDenied`；
   - 允许 `docker_nesting` 时，宿主复用既有的 **RSA-4096 mTLS Sidecar**（`nib/sandbox/runtime/sidecar_tls.go`）创建受控 `docker:27-dind` sidecar 与隔离网络，严禁对主容器授予 `--privileged` 或 `--cap-add all`。

### 3.3 `nib/proto/nib/executor/v1/executor.proto` v2 契约与包路径收口

1. **规范包路径与协议版本协商**：
   - 唯一规范 Go 生成包为 **`github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1`**（`cmd/sofa-executor/main.go:37` 现有的重复导入 `.../pkg/nibexecutor/v1` 在 Slice `288a` 一并切齐并删除冗余包装）；
   - `protocol_version` 升级至 **`2`**（`nib/worker/executor/process` 握手优先尝试 `v2`，在 Slice `285b`–`288a` 过渡期内兼容 `v1` 握手但拒绝 `Interact`/`Sandbox` RPC，Slice `288a` 切流完成后 `sofa-executor` 全面升至 `v2`）。
2. **`ExecutorPlugin` 服务契约（新增 `Interact`、`HandshakeResponse.schemas`、`StatusReport`；移除 `RegisterSession`）**：
   ```protobuf
   service ExecutorPlugin {
     rpc Handshake(HandshakeRequest) returns (HandshakeResponse);
     rpc Execute(ExecuteRequest) returns (stream ExecuteEvent);
     rpc Cancel(CancelRequest) returns (CancelResponse);
     rpc Pause(PauseRequest) returns (PauseResponse);
     // 泛化实时旁路交互通道（替代 Work/QC 硬编码 Sidecar）。
     // 不支持交互的插件返回 codes.Unimplemented。
     rpc Interact(InteractRequest) returns (stream InteractEvent);
   }

   message AssignedTask {
     // ... 保留字段 1..12 ...
     string last_attempt_reason = 13; // 如 "WORKER_LOST" | "EVACUATED" | ""
   }

   message HandshakeResponse {
     string plugin_name = 1;
     string plugin_version = 2;
     uint32 protocol_version = 3;
     repeated string supported_executors = 4;
     repeated ExecutorSchema schemas = 5; // Stage 17 插件 Schema 自声明
   }

   message ExecuteEvent {
     oneof kind {
       Heartbeat heartbeat = 1;
       Progress progress = 2;
       Outcome outcome = 3;
       StatusReport status_report = 4;
     }
   }

   message StatusReport {
     string task_id = 1;
     uint64 generation = 2;
     uint64 attempt = 3;
     bool ready = 4;
     string message = 5;
     map<string, string> annotations = 6; // 全量替换语义；<=32 keys, 总字节 <=8KiB, 有效 UTF-8
   }

   message InteractRequest {
     string task_id = 1;
     string lease_id = 2;
     string interaction_id = 3;
     string channel = 4; // 不透明通道名（如 sofa 的 "work"/"qc"，r42 的 "researcher"）
     string method = 5;  // "ask" | "get" | "reset" 或插件自定义方法
     bytes payload_json = 6;
   }

   message InteractEvent {
     string interaction_id = 1;
     string event_type = 2; // "delta" | "reasoning_delta" | "tool_event" | "completed" | "failed"
     bytes payload_json = 3;
     bool terminal = 4;
     string error_code = 5;
     string error_message = 6;
   }
   ```
3. **`RuntimeService` 宿主托管 Sandbox 原语（移除 `RegisterSession`）**：
   ```protobuf
   service RuntimeService {
     // 保留 Describe, SaveCheckpoint, EmitEvent, PutArtifact, GetArtifact,
     //     AnswerDecision, DrainDecisions, PrepareHostHelper, WatchPause
     rpc CreateSandbox(CreateSandboxRequest) returns (CreateSandboxResponse);
     rpc CreateContainer(CreateContainerRequest) returns (CreateContainerResponse);
     rpc StartContainer(StartContainerRequest) returns (StartContainerResponse);
     rpc ExecStream(ExecStreamRequest) returns (stream ExecStreamChunk);
     rpc ForwardEndpoint(ForwardEndpointRequest) returns (ForwardEndpointResponse);
     rpc RemoveContainer(RemoveContainerRequest) returns (RemoveContainerResponse);
     rpc DestroySandbox(DestroySandboxRequest) returns (DestroySandboxResponse);
   }
   ```
   - `SandboxCapability` 扩展：`string scratch_dir = 3;`、`repeated string supported_runtimes = 4;`、`bool docker_nesting_allowed = 5;`、`repeated string named_host_mounts = 6;`。
   - Go SPI：`nib/worker/executor/spi.go` 实体化 `SandboxManager` 为与上述 7 RPC 1:1 对应的 Go 接口，删除 `SessionManager` 占位接口。
4. **`Interact` 公共 HTTP/SSE 路由、Worker 控制端点与 `sofa` Stage-11 兼容桥接**：
   - **控制面公开 API**：`POST /api/v1/tasks/{task_id}/interact`
     - 鉴权：强制验证 `task.Spec.Owner.Namespace ∈ principal.Namespaces`（越权 `403 FORBIDDEN_NAMESPACE`）；
     - 请求体：`{ "channel": "...", "method": "ask|get|reset", "payload": {...} }`；
     - 响应协商：`Accept: text/event-stream` 时以 SSE 流式推送 `InteractEvent`（`event: interact\ndata: {...}\n\n`），否则对同步方法（`get`/`reset`）直接返回聚合 JSON；
     - 错误码映射：`404 NOT_FOUND`（未知 Task）、`409 TASK_NOT_RUNNING`（非 `RUNNING` 或无活跃租约）、`409 INTERACT_BUSY`（同通道并发忙锁）、`422 UNSUPPORTED_CAPABILITY`（插件返回 `codes.Unimplemented`）、`504 INTERACT_TIMEOUT`（超过 `DefaultInteractTurnTimeout = 10m`）。
   - **Worker Dapr 控制端点**：`POST /interact_task`（替代旧 `sidecar_{ask,get,reset}`），按 `(TaskID, Generation, Attempt, LeaseID)` 围栏校验活跃执行，转发至 `ExecutorPlugin.Interact`，并对每个 `InteractEvent` 文本字段流经 `SecretAccess.ScrubStreamChunk`；**在发出 `terminal: true` 帧之前必须先强制 flush 脱敏器尾部 holdback 缓冲，严禁丢失或泄漏末尾字符**。
   - **`sofa` Stage-11 无回归桥接**：`internal/server` 既有的 `POST/GET/DELETE /api/v1/runs/{run_id}/nodes/{node_id}/sidecar-ask` 保持外部 HTTP/CLI/MCP 契约不变，内部通过 `nib/client.InteractTask` 桥接至 `POST /api/v1/tasks/{task_id}/interact`（`channel = session_role`、`method = "ask"|"get"|"reset"`）。

### 3.4 官方内置 `sandbox.container` 执行器（`nib/worker/executor/container`）

`nib worker` 默认内置注册 `executor = "sandbox.container"`，直接调用 `SandboxManager` SPI：

```go
type ContainerTaskPayload struct {
    Runtime        string            `json:"runtime,omitempty"` // podman|docker|nerdctl|katacontainer|gvisor
    Image          string            `json:"image"`
    Command        []string          `json:"command,omitempty"`
    Args           []string          `json:"args,omitempty"`
    WorkingDir     string            `json:"working_dir,omitempty"`
    Env            map[string]string `json:"env,omitempty"`
    Network        string            `json:"network,omitempty"` // "none"（默认）| "bridge"
    Mode           string            `json:"mode,omitempty"`    // "oneshot"（默认）| "service"
    ReadinessProbe *ReadinessProbe   `json:"readiness_probe,omitempty"`
    OutputPaths    []OutputArtifact  `json:"output_paths,omitempty"`
    GraceSeconds   int               `json:"grace_seconds,omitempty"` // 默认 15，上限 300
}

type ReadinessProbe struct {
    Command          []string `json:"command"`                     // 非空，容器内 exec 探针
    IntervalSeconds  int      `json:"interval_seconds,omitempty"`  // 默认 5，范围 [1, 300]
    TimeoutSeconds   int      `json:"timeout_seconds,omitempty"`   // 默认 3，范围 [1, 60]
    SuccessThreshold int      `json:"success_threshold,omitempty"` // 默认 1，范围 [1, 10]
    FailureThreshold int      `json:"failure_threshold,omitempty"` // 默认 3，范围 [1, 10]
}
```

- **安全与资源硬边界**：
  - `ReadinessProbe` 单次输出捕获上限 `4 KiB`（防探针刷屏 OOM）；
  - `OutputPaths` 限制在容器输出子目录（`scratch_dir/outputs/`）内，单文件上限 `128 MiB`、总计 `<= 512 MiB`、最多 `64` 个产物且拒绝符号链接（`O_NOFOLLOW`）防目录穿越与磁盘/内存 DoS；
  - `Mode == "oneshot"` 时退出码 `0 -> SUCCEEDED`、非 `0 -> FAILED`；`Mode == "service"` 时任意非取消退出（含 exit 0）均结算为 `FAILED`（通知外部 `DeploymentController` 或 `nerv` 调度重建）；
  - 自动发射标准阶段事件 `nib.task.stage`（`pull` → `run` → `collect_outputs`），所有 stdout/stderr 经 `SecretAccess.ScrubStreamChunk` 脱敏后发往 `nib.task.log`。

---

## 4. Track C：通用长任务控制面原语与形式化边界（`289a`–`293c`）

### 4.1 `TaskSpec` 与 `TaskActor` 扩展（`RequeueOnWorkerLoss` + `Ready`）

#### 1. `nib/model/task.go` 增量契约（严格对齐既有冻结枚举 `CANCELED` 与 `LAUNCHING`）
- 冻结状态集新增 1 个前置门控态：`TaskStatusWaitingDeps TaskStatus = "WAITING_DEPS"`（零租约），其余保持冻结拼写不变（`QUEUED`、`CLAIMING`、`LAUNCHING`、`RUNNING`、`WAITING_HUMAN`、`DECISION_ANSWERED`、`PAUSING`、`PAUSED`、`SUCCEEDED`、`FAILED`、`CANCELED`）。
- `model.ArtifactRef` 新增 `GrantToken string`（`json:"grant_token,omitempty"`，用于跨 Namespace 只读拉取授权）。
- `SecretScope` 新增中性别名 `SecretScopeHostHelper = "host_helper"`，与既有 `SecretScopeGitCredHelper = "git_cred_helper"` 同时被 `IsKnownScope` 接受（向后兼容）。
- `TaskSpec` 新增可选字段（全部 `omitempty`，零破坏既有调用方）：
  ```go
  type TaskDependencyCondition string

  const (
      DepOnSucceeded TaskDependencyCondition = "on_succeeded"
      DepOnReady     TaskDependencyCondition = "on_ready"
      DepOnCompleted TaskDependencyCondition = "on_completed" // SUCCEEDED | FAILED | CANCELED
  )

  type UpstreamFailurePolicy string

  const (
      UpstreamFailCancel UpstreamFailurePolicy = "cancel" // 默认：下游转 CANCELED
      UpstreamFailFail   UpstreamFailurePolicy = "fail"   // 下游转 FAILED
  )

  type TaskDependency struct {
      TaskID         string                  `json:"task_id"`
      Condition      TaskDependencyCondition `json:"condition"`
      OnUpstreamFail UpstreamFailurePolicy   `json:"on_upstream_fail,omitempty"`
  }

  type RunRef struct {
      RunID       string `json:"run_id"`
      Service     string `json:"service,omitempty"`
      RunKind     string `json:"run_kind,omitempty"`
      DisplayName string `json:"display_name,omitempty"`
  }

  // TaskSpec 增量字段：
  RequeueOnWorkerLoss *bool            `json:"requeue_on_worker_loss,omitempty"` // nil/true=默认自动换机；false=RUNNING 后失联直落 FAILED(WORKER_LOST)
  DependsOn           []TaskDependency `json:"depends_on,omitempty"`
  Run                 *RunRef          `json:"run,omitempty"`
  TaskKind            string           `json:"task_kind,omitempty"`
  DisplayName         string           `json:"display_name,omitempty"`
  ParentTaskIDs       []string         `json:"parent_task_ids,omitempty"` // 动态 DAG 纯展示逻辑血缘边
  ```

#### 2. `RequeueOnWorkerLoss` 与 `WorkerDeadFailed` 精确状态机契约
- `CLAIMING`（无绑定租约）或 **`LAUNCHING`（已绑租约，但尚未收到 `StartExecution`）** 时遇匹配租约的 `WorkerDead`：执行器业务代码尚未启动，**无论 `RequeueOnWorkerLoss` 为何值，一律释放租约并 `Requeue`（`WorkerDeadRequeued`）**；
- **`RUNNING`（`StartExecution` 已提交）** 且 `RequeueOnWorkerLoss == false` 时遇匹配租约的 `WorkerDead`：
  1. `WorkerDeadVerdict` 新增 `WorkerDeadFailed`；`domain.WorkerDead` 签名扩展为 `(WorkerDeadVerdict, *WorkerDeadResp, error)`（以便 `finalizeTerminal` 在 Outbox 满时返回 `ErrOutboxBackpressure` 回滚事务）；
  2. 原子入队 `PendingRelease` 释放租约；
  3. 设置 `Status = FAILED`、`TerminalStatus = FAILED`、`TerminationReason = "WORKER_LOST"`、`ArtifactPinned = true`（严格维持 `Inv_PinnedUntilAck` 不变量）、写入 `TerminalReceipt{Status: FAILED, TerminationReason: "WORKER_LOST"}` 并入队持久化 `TerminalEvent` Outbox；
- 正常 `Requeue` 时，在 `TaskRecord` 写入 `LastAttemptReason`（`"WORKER_LOST"` / `"EVACUATED"`）并随 `AssignedTask.LastAttemptReason` 传给插件，供幂等插件在 `Attempt > 1` 时精准去重/对账。
- `TerminalReceipt`（`nib/actor/task/types.go`）、`TaskRecord` 与 `GetTaskResp` 同步新增 `TerminationReason string`、`LastAttemptReason string`、`Ready bool`、`ReadinessMessage string`、`StatusAnnotations map[string]string`。

#### 3. Readiness 投影与 `StatusAnnotations` 校验规则
- 仅当 `(Generation, Attempt, LeaseID)` 匹配且 `Status == RUNNING` 时接受 `ReportReadiness`；任何租约释放、`PAUSED` / `WAITING_HUMAN` / `PAUSING` / 终态或 `Requeue` 立即将 `Ready` 清零为 `false`。
- `StatusAnnotations` 采用**全量替换语义**（每次 `StatusReport` 覆盖上一次 map，清空可传空 map），校验硬约束：`<= 32` 个 key、单个 key 匹配 `^[A-Za-z0-9][A-Za-z0-9._:/-]{0,63}$`、所有 key/value 为合法 UTF-8 且总序列化字节 `<= 8 KiB`。
- 当 `Ready` 发生翻转（`false <-> true`）时，原子追加持久化 `task.readiness_changed` 事件至 `PendingEvents` Outbox。

#### 4. TLA+ 形式化模型与真实状态空间预算（校准自 `proofs.lock.json`）
- **最小控制投影**：`TaskCtrl` 仅新增 `RequeueOnWorkerLoss` 配置参数、`AttemptStarted` 见证位（支撑单态安全不变量 `Inv_NonReplayableNeverRequeuesAfterStart` 与负控可检）与 `Ready` 状态位（`StatusAnnotations`/`ReadinessMessage` 属富字段不进 `TaskCtrl`）；
- **必验新增不变量**：
  - `Inv_NonReplayableNeverRequeuesAfterStart`：若 `~RequeueOnWorkerLoss` 且 `RUNNING` 时遇 `WorkerDead`，绝不回到 `QUEUED` 且必置 `FAILED` 并保留 `ArtifactPinned`；
  - `Inv_ReadyOnlyWhileRunning`：`Ready => Status == "RUNNING" && LeaseHeld && TerminalStatus == "none"`；
- **基于真实基线的状态空间预算**（受影响的全部集群模型均由 `scripts/verify-tla.sh` 自动复验并刷新 `proofs.lock.json`）：
  - `Task`：现网 `1,174` → 预算 `<= 50k`；
  - `ControllerTask`：现网 `13,970` → 预算 `<= 50k`；
  - `TaskWorkerCluster`：现网 `352,149` → 预算 `<= 500k`；
  - `TaskRegistryCluster`：现网 `637,150` → 预算 `<= 750k`。

### 4.2 批量提交 `SubmitTasks`、并发防环与 `WAITING_DEPS` 状态机

1. **按 Namespace 串行化的批量提交与环检测（`POST /api/v1/tasks:batch`）**：
   - 请求体：`{ "tasks": [TaskSpec...], "run": optional RunRecord }`，单批上限 `256` 任务；
   - **防跨批并发成环**：每个 Namespace 由单一串行化协调体 `DependencyGateActor(namespace)`（Dapr 单线程 Turn 串行）执行“环检测 + 反向依赖边登记”，彻底杜绝并发两批 `Batch 1: B->A` 与 `Batch 2: A->B` 交叉成环；
   - **前置校验**（全部通过才落地）：所有 Task 属于同一合法 Namespace、无重复 `TaskID`、所有 `depends_on[].task_id` 存在于本批或同 Namespace 存量图中、Kahn 拓扑排序无环（成环返回 `400 DEPENDENCY_CYCLE` 并附环路径；缺依赖返回 `400 UNKNOWN_DEPENDENCY`）；
   - **无分布式 ACID 下的安全提交顺序**：先在 `DependencyGateActor` 登记反向边并提交下游 `WAITING_DEPS` 任务，再提交根 `QUEUED` 任务（全部使用确定性 `TaskID` 幂等提交；若中途失败返回 `503` 且客户端可安全重放）。
2. **`WAITING_DEPS` 完整状态迁移表**：
   - 提交含未满足 `DependsOn` 的任务 → 落入 `WAITING_DEPS`（**明确跳过 `Dispatcher.EnsureQueuedDurable` / `TrackTask`**，不占调度队列）；
   - `DependenciesSatisfied(Generation)`（全量上游满足）→ `WAITING_DEPS -> QUEUED`，由控制面调用 `Dispatcher.EnsureQueuedDurable` + `TrackTask` + `Wake()`；
   - `DependencyFailed(Generation, Policy)`（任一上游触发不可满足终态）→ `WAITING_DEPS -> CANCELED`（`Policy == cancel`）或 `FAILED`（`Policy == fail`，`TerminationReason = "DEPENDENCY_FAILED"`），并向更下游级联传播；
   - `CancelTask` → `WAITING_DEPS -> CANCELED`（零租约释放）并向更下游级联传播；
   - `PauseTask` / `ResumeTask` / `WaitHuman` / `BindLease` / `StartExecution` / `Checkpoint` / `CompleteTask` → 一律拒绝（`409 INVALID_STATE`）；
   - **`DepOnReady` 一次性锁存（One-Shot Latch）**：一旦下游因上游达到 `Ready == true` 离开 `WAITING_DEPS` 进入 `QUEUED`，上游后续变回 `NotReady` 或重启**绝不回退或取消**已放行的下游任务。
3. **独立 TLA+ 规约与手写运行时（对齐拆仓路径）**：
   - 新建 **`nib/contracts/depgate/dependency_gate_spec.go`**（直接位于 `nib/` 内、以 TLA-only 独立证明协议安全性，已被 `scripts/verify-tla.sh:109-125` 自动扫描，预算 `<= 150k` 状态），验证 `Subscribe-Before-Snapshot`（登记反向边后立即快照核验存量上游）下的 `NoPrematureDispatch`、`NoMissedWakeup` 与 `FailurePropagationSoundness`；配套手写 Dapr Actor 运行时落位 `nib/actor/depgate/runtime/actor.go` 驱动纯域图引擎。

### 4.3 Namespace 级多租户鉴权、全端点过滤与跨 Namespace Blob Grant

1. **多主体鉴权与全接口 Namespace 隔离（`nib/server/auth.go`）**：
   - 保留单 `APIToken`（视为 `role="admin"`, `namespaces=["*"]`）与回环 `--dev` 兼容；新增 `AuthPrincipals []AuthPrincipal{ID, Token, Role, Namespaces}`（常量时间比对，`role ∈ {"admin","controller","readonly"}`）。
   - **全端点强制边界（零旁路泄漏）**：
     - `Tasks`（`/tasks*`）、`Runs`（`/runs*`）、`Events`（`/events`）、`Interact`（`/tasks/{id}/interact`）、`Blobs`（`/blobs/*`）：校验目标 `Namespace ∈ principal.Namespaces`（越权 `403 FORBIDDEN_NAMESPACE`）；
     - **`WSHub`（`/api/v1/ws`）**：连接升级时绑定 `principal.Namespaces`，每条广播帧携带 `Namespace`，推送前强制按 `frame.Namespace ∈ client.AllowedNamespaces` 过滤，彻底阻断跨 Namespace 实时日志与事件泄漏；
     - **`Decisions`（`GET /decisions`、`POST /decisions/{id}/answer`）**：`GET` 自动过滤为 `OwnerRef.Namespace ∈ principal.Namespaces`，`POST answer` 越权返回 `403 FORBIDDEN_NAMESPACE`；
     - **`Workers`（`GET /workers`、`PUT/PATCH /workers/{id}/taints`）**：修改污点仅限 `admin`；`GET /workers` 对非 `admin` 主体仅返回集群节点聚合负载计数与所属 Namespace 的租约明细，**自动脱敏/隐藏其他 Namespace 的 `ActiveLeases` / `PendingClaims` / `ActiveDrain`（含 `LeaseKey` / `GroupID`）**。
   - **Secret 解析对齐既有 `nib/worker/secrets.NamespacePolicy`**：沿用 `nib/worker/secrets/resolver.go:130-199` 的 `<NAMESPACE>_*` 前缀与 `SharedSources` 白名单（保持 `validateSecretRefSource` 严格的 `[A-Z0-9_]` 字符集，不引入 `/` 冲突）。
2. **命名空间隔离 Blob 键与跨 Namespace 只读 Capability Grant**：
   - `nib/blob` 维持既有键值 `ObjectMeta{Key, SHA256, SizeBytes}`，但 `nib/server/blobs.go` 强制实施 **命名空间键前缀 `ns/<namespace>/<object_path>`**（过渡期对配置了兼容白名单的 `sofa` 历史键允许旧前缀读取），**彻底避免双 Namespace 上传相同字节时的 CAS 所有权冲突与存在性侧信道**；
   - `POST /api/v1/blobs/presign` 强校验：`PUT` 仅允许写入 `ns/<caller_ns>/...`；`GET`/`HEAD` 允许读取 `ns/<caller_ns>/...`，或在携带有效 `grant_token` 时放行跨 Namespace 只读访问；
   - 新增 `POST /api/v1/blobs/grant`（仅 `key` 所属 Namespace 或 `admin` 可调用）：签发 HMAC-SHA256 只读能力令牌 `grant_token`（载荷 `{key, sha256, owner_ns, target_ns, exp, mode:"ro"}`，TTL 上限 `7d`）；
   - **`nib worker` 拉取跨 Namespace 输入流**：当 `TaskSpec.Inputs[i].GrantToken != ""` 时，分布式 Worker 在调用 `POST /api/v1/blobs/presign`（`method="GET"`）时透传 `grant_token` 获取短时预签名 URL 并校验 `SHA-256`；嵌入式模式本地直调 `blobCapabilitySigner.verifyGrant` 核验 `target_ns == task.Owner.Namespace && mode == "ro"` 后直读 `BlobStore.Get`。目标 Namespace 永不可列出、覆写或扫描源 Namespace 的其他 Blob。

### 4.4 外部控制器可靠游标事件日志（`EventJournal`）与 `WSHub` 解耦

- **零 SQLite 外部依赖**：`go.mod` 不引入 CGo 或 SQLite；实现纯 Go `EventJournalStore` 接口，提供三套与既有 `DecisionStore` / `MCPEventJournalActor` 一致的后端：
  1. `MemoryEventJournalStore`（进程内单测与默认内存回落）：线程安全环形/有界内存实现；
  2. `FileEventJournalStore`（`--dev`/单机默认）：本地追加写 JSONL + 内存索引，支持进程重启完整恢复；
  3. `DaprEventJournalStore`（分布式模式）：基于 Dapr StateStore 乐观并发 ETag 持久化。
- **持久化事件来源与幂等去重**：
  - 在 `TaskDomain` 增设 `PendingJournalEvents` 持久化 Outbox（受 `MaxPendingOutboxEvents` 上限保护，零 `TaskCtrl`/TLA+ 改动）：将 `task.status_changed`、`task.readiness_changed`、`task.decision_requested` 与 `task.terminal` 随业务状态在 `SaveAtomic` 中原子持久化，并由 `afterCommit` + `RetryReminder` 锁外按序排空；`ProcessRegistryActor` 复用既有 `s.workerEventsTopic()`（`sofa.worker.events` / `nib.worker.events`）事件入库（`worker.task_started` 标记 `AdminOnly: true`）；高频日志流继续走 `WSHub` 不进 Journal；
  - `EventJournalStore.Append` 强制按 **`EventID` 幂等去重**，确保 Outbox 重试投递绝不会分配重复 `Cursor`。
- **有界保留与缺口信号**：支持 `MaxEvents`（默认 `50,000`）与 `MaxAge`（默认 `7d`）压缩淘汰，淘汰后单调推进 `earliest_cursor`；当调用方传入 `after_cursor > 0 && after_cursor < earliest_cursor - 1` 时，响应返回 `"gap": true`，通知外部控制器走全量快照对账。
- **查询与流式接口**：`GET /api/v1/events?after_cursor=<u64>&limit=<1..500>&namespace=<ns>&service=<svc>&owner_kind=<k>&owner_id=<id>&run_id=<r>&task_id=<t>&types=<csv>&follow=<bool>`（`follow=true` 为 SSE 并支持 `Last-Event-ID`），强制按 `principal.Namespaces` 过滤。
- **WebSocket 协议头演进**：`WSHub` 同时接受标准 `nib.v1` / `nib.bearer.` 与向后兼容别名 `sofa.v1` / `sofa.bearer.`。

---

## 5. Track D：统一 `nib` GUI —— `Run` 分组、插件 Schema 注册表与通用前端（`294a`–`298b`）

### 5.1 轻量 `Run` 分组与混合拓扑 API

- **`RunRecord`**（持久化于 `RunStore`：文件 / Dapr StateStore，纯聚合无业务状态机）：
  - 字段：`run_id`、`namespace`、`service`、`run_kind`、`display_name`、`labels`、`planned_nodes[]`、`created_at`、`updated_at`；
  - 支持显式 `POST /api/v1/runs`（创建/幂等更新含 `planned_nodes`）以及提交 `TaskSpec.Run != nil` 时隐式建组；
- **`GET /api/v1/runs/{run_id}/topology`**：
  - 节点 = `RunRecord.PlannedNodes` ∪ 真实 `TaskRecord`（同 `task_id` 以真实任务为准）；
  - 边 = `Spec.DependsOn`（`edge_kind: "scheduling"`，实线）∪ `Spec.ParentTaskIDs` / `PlannedNodes[].DependsOn`（`edge_kind: "logical"`，虚线），按 `(from, to)` 去重；
  - 返回每个节点的实时状态、`Ready`、当前阶段快照（`TaskStageSnapshot`）及 `ExecutorSchema` 引用。

### 5.2 插件 `TaskTypeSchema` 注册表与 `nib.task.stage` 协议

- **双通道注册**：(1) Worker `HandshakeResponse.schemas` 自动同步至控制面 Schema Registry；(2) 外部控制器 `PUT /api/v1/schemas/{service}/{executor}` 显式注册/更新（无在线 Worker 时历史 Run 与 Catalog 仍完整可读）；查询端点 `GET /api/v1/catalog`。
- **`ExecutorSchema` 结构**：包含 `service`、`executor`、`display_name`、`version` 与 `task_kinds[]`（每项含 `kind`、`display_name`、`description`、`icon`、Draft 2020-12 `payload_schema`、`stages[]{id, label, color}` 与 `capabilities{checkpoint, pause, decision, live_query, readiness}`）。
- **标准阶段事件（`nib.task.stage`）**：执行器通过 `EmitEvent` 上报 `{stage_id, iteration, status, summary, started_at, finished_at, metrics}`；控制面在只读路径聚合为 `TaskStageSnapshot`，**零 `TaskActor` 状态与 TLA+ 负担**。

### 5.3 领域无关 `nib` WebUI（`nib/web/` + `nib/webui`）

采用独立 Vue 3 + TypeScript + Vite + Vitest 工程（完全位于 `nib/web/`，产物嵌入 `nib/webui`，不依赖根仓库 `web/`）：
- **`RunsView`**：全局多服务 Run 列表（按 `Namespace`/`Service`/`Status` 筛选）；
- **`RunDetailView`**：通用无限平移/缩放 DAG 画布（实线调度边 + 虚线逻辑边），节点卡片渲染服务徽章、`TaskKind` 名称、`Ready` 指示灯与动态阶段进度条；
- **`TaskInspectorDrawer`**：阶段时间线 + `StatusAnnotations`/`TerminationReason`、通用 JSON Schema & Payload 结构化检视器、按 `stage_id` 过滤的实时脱敏日志与 Checkpoint 历史，以及按 `capabilities` 动态显隐的 Pause/Resume、通用 Decision 表单和 `Interact` 流式提问区；
- **`CatalogView` & `WorkersView`**：已注册服务/插件/JSON Schema 目录与跨 Namespace 共享 Worker 虚拟机池（CPU/Mem/GPU/运行时/污点/按 Namespace 标注的租约）。

---

## 6. Stage 17 全量切片路线图与 SWU 量化预算总表（`279a`–`298b`，共 49 片）

严格遵循 `.agents/skills/slice-sizing/SKILL.md`（`L ∈ {0, 1, 3, 6}` 离散档位，每片 `SWU <= 12`，单文件行子能力 `<= 2`，禁止 `*.go` 通配，TLA+ 模型切片与 HTTP/UI 切片彻底解耦；Track A–D 全部 **49 片**均已获独立审查 `VERDICT: APPROVED`）：

| 切片 | Track | 唯一目标摘要 | C | B | L | S | G | SWU | 前置依赖 |
| :---: | :---: | :--- | :-: | :-: | :-: | :-: | :-: | :-: | :---: |
| **`279a`** | A | `nib/session` 剥离 `Arbitrator` 至 `internal/session` 并参数化 `New*Tool` 原语 | 2 | 2 | 3 | 2 | 0 | **9** | 无 |
| **`279b`** | A | 补齐 `RunGenericPhase` 生命周期对等并剥离 `Work` 阶段驱动与 Git 工具接口 | 3 | 2 | 3 | 2 | 0 | **10** | `279a` |
| **`280a`** | A | `nib/session` 剥离 `QC`/`Negotiation`/`Handoff` 角色与提示词策略为注入接口 | 3 | 2 | 3 | 2 | 0 | **10** | `279b` |
| **`280b`** | A | `nib/session` 剥离 `PathScope`/`PreviousEpoch`/`InterjectionTarget` 与 `ReadBudget` 豁免策略 | 3 | 2 | 3 | 2 | 0 | **10** | `280a` |
| **`280c`** | A | `nib/session` 引入 `ProtocolToolNames`、迁出 `ToolSofa*`/`OutcomeQCCompleted` 并完成零命中审计 | 2 | 2 | 3 | 2 | 0 | **9** | `280b` |
| **`281a`** | A | `nib/checkpoint` 剥离 Git 与 QC 领域字段（保留 `CheckpointEnvelope` + `DomainMeta`） | 2 | 2 | 1 | 1 | 0 | **6** | 无 |
| **`281b`** | A | `nib/{actor/registry,brand,client,server/blobs}` 去 `sofa` 残留与事件主题防脑裂对齐 | 3 | 2 | 3 | 2 | 0 | **10** | 无 |
| **`282`** | A | `nib/specgen` 组合模板去 `MergeActor` 硬编码泛化（含 TLA+ 回归） | 3 | 1 | 3 | 2 | 2 | **11** | 无 |
| **`283a`** | A | `nib/sandbox/runtime` 中性化 `ContainerRoot`/`HomeDir`/`sidecar_tls` 并解耦 `llm_proxy` 碰撞 | 3 | 2 | 3 | 2 | 0 | **10** | 无 |
| **`283b`** | A | `nib/sandbox/runtime` 长驻容器去 4 角色硬编码（`ManagedContainerSpec` 与 `canConsolidateRoleGroup` 迁回） | 2 | 2 | 3 | 2 | 0 | **9** | `283a` |
| **`284`** | A | `nib/sandbox/runtime` 执行器去 `Gatekeeper` 硬编码（`RunCommands` + 宿主擦除策略）并迁出 `nib/spec/gatekeeper.go` | 3 | 3 | 3 | 2 | 0 | **11** | `283b` |
| **`285a`** | A | `nib/worker` 去 `SofaTaskAdapter`/`PutMarker`/`qc_verdict_summary` 并迁出 `nib/checkpoint/gatekeeper.go` | 3 | 2 | 3 | 2 | 0 | **10** | `281a`, `281b` |
| **`285b`** | A | 增量新增 `ExecutorPlugin.Interact` v2 协议、`v2->v1` 降级与 `nib/worker` `/interact_task` | 3 | 2 | 1 | 2 | 2 | **10** | `285a` |
| **`285c`** | A | `nib/server` 与 `nib/client` 流式 `POST /api/v1/tasks/{task_id}/interact`（Dapr HTTP 流） | 3 | 2 | 1 | 2 | 0 | **8** | `285b` |
| **`285d`** | A | `sofa` Sidecar 迁回 `internal/worker/runner`、`embeddedTempRootExecutor` 透传与 Stage-11 `Interact` 桥接 | 3 | 2 | 3 | 3 | 0 | **11** | `285c` |
| **`285e`** | A | 彻底删除 `RegisterSession`、`nib/worker/sidecar*.go`、`sessions.go` 并完成 Track A 零命中验收 | 2 | 3 | 3 | 1 | 2 | **11** | `285d` |
| **`286a`** | B | 宿主托管 Sandbox SPI 契约与 `RuntimeService` 7-RPC 原语（Proto + Go SDK + UDS 桥接） | 2 | 2 | 1 | 2 | 2 | **9** | `285e` |
| **`286b`** | B | `nib/sandbox/runtime` 通用托管容器与受控 DinD Sidecar 能力扩展 | 3 | 1 | 3 | 2 | 0 | **9** | `283a`, `283b`, `286a` |
| **`286c`** | B | Worker `SandboxPolicy`、`scratch_dir` 牢笼与跨平台路径安全校验 | 3 | 1 | 1 | 2 | 0 | **7** | `286a`, `286b` |
| **`286d`** | B | `TaskSandboxManager` 实现、E-Stop 清理绑定与 `nib/worker` 双模式接线 | 3 | 2 | 3 | 3 | 0 | **11** | `286a`, `286b`, `286c` |
| **`287`** | B | 官方内置 `sandbox.container` 执行器（`oneshot`/`service`、Readiness 探针与产物安全边界） | 3 | 2 | 1 | 3 | 0 | **9** | `286a`, `286c`, `286d` |
| **`288a`** | B | `cmd/sofa-executor` 切流至 `nib/pkg/nibexecutor/v1` 权威 Proto 与 `Interact` 旁路协议 | 3 | 2 | 1 | 2 | 2 | **10** | `285e`, `286a` |
| **`288b`** | B | `sofa` `WorkerRunner` 切流至宿主托管 `SandboxManager` 原语 | 4 | 2 | 3 | 3 | 0 | **12** | `283b`, `284`, `286d`, `288a` |
| **`288c`** | B | `sofa` `SessionLauncher` 与进程执行路径切流至宿主托管 Sandbox 并清除遗留直调路径 | 3 | 2 | 3 | 3 | 0 | **11** | `285d`, `286d`, `288a`, `288b` |
| **`289a`** | C | `TaskSpec`/`TaskActor` `RequeueOnWorkerLoss`、`ReportReadiness` 与 TLA+ 形式化证明 | 3 | 2 | 3 | 2 | 2 | **12** | `285e` |
| **`289b`** | C | `ExecuteEvent.status_report (StatusReport)`、`AssignedTask.LastAttemptReason` 与 Worker/Container 执行器打通 | 2 | 2 | 3 | 2 | 2 | **11** | `287`, `288a`, `289a` |
| **`290a`** | C | `TaskSpec.DependsOn`、`TaskActor` `WAITING_DEPS` 状态机与 TLA+ 形式化证明 | 2 | 2 | 3 | 2 | 2 | **11** | `289a` |
| **`290b`** | C | `DependencyGate` 纯状态图引擎、`nib/contracts/depgate` TLA+ 与手写 Dapr Actor 运行时 | 3 | 1 | 1 | 3 | 2 | **10** | `290a` |
| **`290c`** | C | `POST /api/v1/tasks:batch` 批量提交、Subscribe-Before-Snapshot 接线与 `nib/client.SubmitTasks` | 3 | 2 | 3 | 2 | 0 | **10** | `290a`, `290b` |
| **`291a`** | C | Namespace 级多主体鉴权与 Task/Interact/Batch/Decision 端点及 WS 握手隔离 | 3 | 2 | 3 | 2 | 0 | **10** | `281b`, `285c`, `290c` |
| **`291b`** | C | 跨 Namespace 读视图与实时流隔离（`Workers` 脱敏、`WSHub` 三态过滤与 `TaskEvents` 归属核验） | 3 | 2 | 3 | 2 | 0 | **10** | `290c`, `291a` |
| **`291c`** | C | Worker 通用 `SecretScopeHostHelper` 与 `NamespacePolicy` CLI 配置对齐 | 2 | 2 | 3 | 1 | 0 | **8** | `281b` |
| **`292a`** | C | 命名空间隔离 Blob 键前缀、HMAC-SHA256 只读 Grant 签发与 `POST /api/v1/blobs/grant` | 3 | 2 | 3 | 2 | 0 | **10** | `291a` |
| **`292b`** | C | Worker 跨 Namespace 只读 Artifact 拉取（分布式预签名透传 + 嵌入式本地验签） | 2 | 2 | 3 | 2 | 0 | **9** | `292a` |
| **`293a`** | C | 纯 Go 零 SQLite `EventJournalStore` 存储引擎（`Memory` / `File` JSONL / `Dapr` ETag） | 3 | 1 | 0 | 3 | 0 | **7** | `291a`, `291b` |
| **`293b`** | C | `GET /api/v1/events`（JSON/SSE/Origin 防护）、双 WS 协议头、`nib/client` 事件 SDK 与服务端 CLI 接线 | 3 | 2 | 3 | 2 | 0 | **10** | `285c`, `291a`, `291b`, `293a` |
| **`293c`** | C | `TaskActor` 防崩溃持久化日志 Outbox 与 `ProcessRegistry` 生命周期事件入库 | 2 | 2 | 3 | 2 | 0 | **9** | `281b`, `289a`, `290c`, `291b`, `293a`, `293b` |
| **`294a`** | D | `TaskSpec.Run`/`TaskKind`/`DisplayName`/`ParentTaskIDs` 与零 SQLite `RunStore` 三后端 | 3 | 1 | 1 | 2 | 0 | **7** | `290a`, `293a` |
| **`294b`** | D | `POST/GET /api/v1/runs`、混合拓扑 `/topology`、隐式建组与 `nib/client` SDK | 3 | 2 | 3 | 2 | 0 | **10** | `290c`, `291a`, `293b`, `294a` |
| **`295a`** | D | `ExecutorSchema` DTO、Draft 2020-12 校验与三后端 `SchemaStore` | 3 | 1 | 0 | 2 | 0 | **6** | `293a`, `294a` |
| **`295b`** | D | `PUT /api/v1/schemas/{service}/{executor}`、`GET /api/v1/catalog`、`nib/client` 与 CLI 接线 | 3 | 2 | 1 | 2 | 0 | **8** | `291a`, `291b`, `294b`, `295a` |
| **`295c`** | D | `nib.task.stage` 防幽灵只读阶段聚合器（`TaskStageAggregator`）与 `/topology` 快照接线 | 2 | 1 | 1 | 2 | 0 | **6** | `294b`, `295a` |
| **`295d`** | D | `HandshakeResponse.schemas` 自动发现、`sandbox.container` 内置 Schema 与 Worker 同步 | 3 | 2 | 3 | 1 | 2 | **11** | `287`, `289b`, `292b`, `295b` |
| **`296a`** | D | `nib/webui` 嵌入式 SPA 安全挂载、独立构建脚本与 `nib/web` 骨架及认证 REST/SSE/WS SDK | 4 | 2 | 1 | 3 | 0 | **10** | `285c`, `289a`, `290a`, `291a`, `291b`, `293b`, `294b`, `295b`, `295c` |
| **`296b`** | D | `nib` WebUI 全局多服务视图（`RunsView` / `CatalogView` + `JsonSchemaViewer` / `WorkersView`） | 4 | 1 | 0 | 3 | 0 | **8** | `281b`, `291b`, `294b`, `295a`, `295b`, `296a` |
| **`297a`** | D | `nib` WebUI `RunDetailView` 确定性防环混合 DAG 画布与 `?task=` 双向深度链接 | 3 | 1 | 0 | 3 | 0 | **7** | `294a`, `294b`, `295a`, `295b`, `295c`, `296a`, `296b` |
| **`297b`** | D | `nib` WebUI `TaskInspectorDrawer`（阶段时间线、Schema/Payload、分阶段日志、决策表单与 `Interact`） | 5 | 1 | 0 | 3 | 0 | **9** | `285c`, `289a`, `291b`, `294b`, `295a`, `295c`, `296a`, `296b`, `297a` |
| **`298a`** | D | `nib` 所属 7 组形式化规约迁入 `nib/contracts/*`、`.golangci.yml` 对齐与 TLA+ 证明锁刷新 | 2 | 1 | 3 | 1 | 2 | **9** | `282`, `289a`, `290a`, `290b` |
| **`298b`** | D | Stage 17 四类负载全栈 E2E、AST 领域残留零命中门禁与独立 `github.com/lonegunmanb/nib` 拆仓烟测 | 3 | 2 | 0 | 3 | 2 | **10** | `280c`, `287`, `288c`, `290c`, `291b`, `291c`, `292b`, `293c`, `294b`, `295d`, `296a`, `296b`, `297a`, `297b`, `298a` |

---

## 7. 独立仓库拆库检查表（`github.com/lonegunmanb/nib` 就绪门禁）

Slice `298a` 与 `298b` 必须自动化验证以下全部条件，确保后续拆仓为**零代码修改的纯目录迁出**：
1. **`nibboundary` 零违规**：`go run ./cmd/nibboundary ./nib/...` 全绿（零 `sofa/{internal,cmd,tools,pkg}` 与 HCL/DAG 导入）；
2. **形式化规约内聚**：将 `nib` 自身拥有的全部 7 组形式化规约（`task_spec.go`、`registry_spec.go`、`claim_gc_spec.go`、`dispatcher_registry_spec.go`、`task_registry_compose.go`、`task_worker_compose.go`、`controller_task_compose.go` + `controller_participant.go`）迁入 `nib/contracts/*` 与 `nib/contracts/{turngate,workerstate,depgate}` 并列，由 `scripts/verify-tla.sh` / `verify-tla.ps1` 统一扫描（`sofa` 专属 `merge_spec.go`、`merge_registry_compose.go`、`merge_claim_timing_spec.go`、`operator_run_global_spec.go`、`publication_spec.go`、`run_intervention_git_spec.go` 保留在 `contracts/actors/`）；
3. **AST 级领域残留零命中与冻结兼容白名单门禁**：`tests/arch/stage17_nib_purity_test.go` 基于 `go/parser` + `go/ast` 扫描 `nib/` 非测试生产 Go 代码标识符与字符串字面量，禁止出现词/驼峰边界 `qc`（含 `qc_*`/`QCLedger`/`QCRepros`/`IsQC`/`QCHandoff`/`qc_verdict`）、`arbitrator`、`duo_review`、`gatekeeper`、`merge_actor`、`trap_poll`、`SofaTaskAdapter`，并将既有过渡 `sofa` 兼容项严格锁死在 `298b` 冻结白名单内（`nib/brand`、`SecretScopeGitCredHelper`、`X-Sofa-Sha256`、`sofa.v1`/`sofa.bearer.`、`sofa.worker.events`/`sofa.actor.*`、`/pubsub/sofa-*`、`nib/daprhost/components.go`、`nib/tlcrunner/runner.go`、`nib/harness/{lock,installer}`、`nib/specgen`/`nib/contracts`/`*.gen.go` 指令、`github.com/lonegunmanb/sofa/nib` 及 `// compat:` 行）；**`nib/web/src/` 实行零白名单，严禁出现任何 `sofa` 字面量**；
4. **纯度与质量门禁**：`go run ./cmd/hookspurity ./internal/... ./nib/...` 与 `go run ./scripts/check-go-quality.go` 全绿；
5. **独立模块离线拆仓与测试烟测**：运行 `go run ./scripts/verify-nib-standalone.go`，在临时目录生成独立 `module github.com/lonegunmanb/nib`（`GOPROXY=off`、`replace ./sdk/go` 并剔除全部 HCL/Git/sofa 依赖），验证 `go list -deps` 零违规、主模块与 `sdk/go` 全包 `go test -race ./...`、`npm --prefix web run typecheck && test` 及独立 `go run ./scripts/build-webui.go` 全绿；
6. **全量 TLA+ 锁刷新**：`bash scripts/verify-tla.sh --ci`（Windows 等价 `./scripts/verify-tla.ps1`）全绿且 `verification/tla/generated/proofs.lock.json` 处于最新一致状态。
