# `nib` 独立 Worker 调度器改造与解耦专项规划方案（Stage 13 v2.0 审查合议冻结版 · 基于 `main` `4737adb`）

## 1. 目标、最新 `main`（`4737adb`）基线与范围界定

### 1.1 改造目标与最新代码基线

当前 [sofa](https://github.com/lonegunmanb/sofa) 最新 `main` 分支（提交 `4737adb`）在 Stage 12（切片 `175`–`192`）首次抽离顶层 `nib/` 及 `c27b5fd` 清理旧版单维 Epoch 草稿的基础上，又向前推进了 30 个提交——核心工程变化是在 `cb78d99` 与 `78a1de8` 中全仓启用了 `.golangci.yml` 质量硬门禁（强制单函数 `funlen <= 80` 行、认知复杂度 `gocognit <= 30`，并开启 `errorlint`、`nilerr`、`noctx`、`bodyclose`、`durationcheck` 与 `nolintlint`），由 `scripts/check-go-quality.go` 自动串行执行（下一个切片编号从 `193` 起顺延）。

本方案完整吸收两轮架构审查合议结论，定义从 `4737adb` 出发的 **Stage 13（内部按 阶段 A → 阶段 H 八个里程碑递进）** 实施总纲：将 `nib` 重构收敛为**零 DAG、零 HCL、零 Git 依赖的独立分布式工作面与 Worker 调度服务（`nib server` + `nib worker` + `nib/client`）**。

- **仓库拓扑原则**：`nib/` 继续保留在 `sofa` 仓库内（`github.com/lonegunmanb/sofa/nib/...`），不做物理拆仓；[r42](https://github.com/lonegunmanb/r42) 直接通过 Go Module 引用 `github.com/lonegunmanb/sofa/nib/...` 共享同一套 `nib` Worker 集群，依靠 `[NIB001]` 与 `[NIB002]` 静态门禁维持 100% 逻辑隔离。
- **里程碑收敛原则**：优先将**“完全不启动 `sofa server` 的独立 `nib` 三进程 9 步检查点换机接管演示”**立为阶段 E 首个核心里程碑，将 256 槽位纯资源调度改革与 UDS 模型网关四插件适配移出前期关键路径；待独立工作面闭环验证通过后，再推进外置插件接入与 `sofa` 生产链路切换。

### 1.2 范围界定（In-Scope vs. Out-of-Scope）

- **本次改造范围内（In-Scope）**：
  1. **无编译死锁的反向剥离（阶段 A–C）**：基于 `go list` 真实依赖图，将 Stage 12 混入 `nib/` 的 HCL/DAG/Git/MCP 包**连同旧 `NodeActor`、旧 `WorkerDaemon`（3,400+ 行）与旧 `Executor` 一并暂时平移回 `sofa/internal/`**，消除 `[NIB001]` 反向依赖死锁，保持旧系统可运行，同时彻底净空 `nib/` 并启用 `[NIB002]` 门禁；允许先移除旧版占槽位的 `action`/`trap` 轮询路径，收敛为控制面 0 槽位门禁；
  2. **协议漏洞封堵与分层形式化验证（阶段 B、D）**：升级 `nib/specgen` 组合模型生成器，构建符合 `funlen <= 80` 的模型生成式 `nib.TaskActor`；落地四元组围栏、**三路径一致关闭的 `ClosedClaims` + `ClaimDeadline` 有界回收协议**、**`SubmitDeadline` + `AckTaskTerminal` 终态采纳确认协议**、**绑定 `(ControlVersion, DecisionID)` 的 `DECISION_ANSWERED` 两步握手**及**写前预挂持久 Reminder（统一覆盖 Outbox 与 `PendingReleases`）**；
  3. **独立 `nib` 服务与异构执行器插件体系（阶段 E–F）**：阶段 E 先用简单 `BuiltinExecutor` 跑通独立三进程 9 步故障接管里程碑；阶段 F 落地一等能力字段 `SupportedExecutors`、内存态 `SecretRefs` 脱敏、最小 `ProcessExecutor`（本机 UDS + gRPC）与 `cmd/sofa-executor` 包装二进制、纯资源驱动调度及宿主机 UDS 模型网关；
  4. **`sofa` 双模式接入与旧实现退场（阶段 G–H）**：`sofa server --dev`（内嵌共置）与 `--nib-endpoint`（外置集群）统一经 `nib/client` 接入 `nib`，逐项核对存量职责无遗漏后删除旧 `NodeActor` 栈，完成全套混沌测试转绿与外部模块接入验收。
- **明确不在本次范围内（Out-of-Scope）**：
  - 不包含第三套事件驱动 DSL（`relay`）及其外部平台适配器；
  - 不拆分物理 Git 仓库；
  - 第一阶段不实现跨语言容器级 `OCIExecutor`。

---

## 2. 最新 `main`（`4737adb`）真实依赖审计与无死锁剥离拓扑

### 2.1 保留在 `nib/` 的纯净底座资产

- **算力探测与多维调度**：`nib/sched`、`nib/sysinfo`、`nib/devicehealth`、`nib/actor/registry` 与 `nib/actor/gen/registry`（`AllocatedDevice` 切至 `nib/model`，新增 `SupportedExecutors` 与 `ClosedClaims` + `ClaimDeadline`，阶段 F 升级纯资源驱动调度）；
- **Actor 运行时与 TLA+ 工具链**：`nib/brand`、`nib/protocol`、`nib/daprhost`、`nib/actorrt`、`nib/actorspec`、`nib/specgen`、`nib/actor/relay`；
- **零信任存储、脱敏与会话原语**：`nib/blob`（`local`/`s3`/`presigned`）、`nib/redact`（8 KiB 跨分片滑动窗口脱敏）、`nib/checkpoint`、`nib/artifact`（纯 Go 部分 + `ArtifactPin`）、`nib/sandbox/runtime`、`nib/harness`（锁校验/安装器/进程桥接）、`nib/tool/runtime`（纯 JSON Schema 层）、`nib/session`（门禁、watchdog、quota、recovery、diary 与 Sidecar Ask 会话原语）。

### 2.2 必须迁回 `sofa/internal/` 的包清单（旧执行栈同步回迁解除 `[NIB001]` 死锁）

在 `4737adb` 上解析真实导入图证实：`nib/actor/node`、`nib/worker/daemon`、`nib/worker/executor` 与 `nib/server` 均强依赖 `nib/plan`、`nib/actor/config` 与 `nib/*/spec`。若保留旧 `NodeActor` 在 `nib/` 而先迁出 `nib/plan`，必然触发 `[NIB001]` 编译失败。因此阶段 C 将旧业务执行栈整体迁回 `sofa/internal/legacy/...`，在净空后的 `nib/` 内按 `.golangci.yml`（`funlen <= 80`）新建小型模块化 `nib.TaskActor` 与 `nib/worker`：

| 当前位于 `nib/` 的包 | 必须迁出 `nib/` 的真实依赖原因 | 阶段 C 目标归属位置 |
| :--- | :--- | :--- |
| `nib/actor/run` | 含 DAG 拓扑推进、`after_chain.go`、`work_promotion.go`、`publication.go` 与 cty 求值钩子 | 迁回 `sofa/internal/actor/run` |
| `nib/actor/config` 与 `nib/actor/mergeapi` | `ConfigActor` 解析 `.sofaplan` 引用树；`mergeapi` 属 `sofa` 代码合并专用契约 | 迁回 `sofa/internal/actor/{config,mergeapi}` |
| `nib/actor/node`（旧手写 6,100+ 行） | 直接依赖 `nib/plan`、`nib/actor/config`、`nib/harness/spec` 等，留在 `nib/` 会阻塞编译期包迁出 | 暂时整体迁回 `sofa/internal/legacy/node`（阶段 H 核对无遗漏后彻底删除） |
| `nib/worker/daemon` 与 `nib/worker/executor`（旧四动词栈） | 旧 daemon（3,400+ 行）与旧 executor 直接加载 `.sofaplan` 并绑定 `RepoURL`/`BaseSHA`/`QCPrompt` 等 `sofa` 专属结构 | 暂时整体迁回 `sofa/internal/legacy/worker/{daemon,executor}`；在净空后的 `nib/worker/` 新建轻量通用 `TaskWorker` 与 `TaskExecutor` |
| `nib/config`, `nib/module`, `nib/plan`, `nib/variableschema`, `nib/hcloverride` | 直接绑定 [golden](https://github.com/lonegunmanb/golden)、`hcl/v2` 与 `go-cty` 的编译期加载器与 `.sofaplan` 归档器 | 迁回 `sofa/internal/{config,module,plan,variableschema,hcloverride}` |
| `nib/{sandbox,harness,mcp,tool}/spec`, `nib/tool/gotool`, `nib/spec/{condition,cty,sandbox_runtime}.go` | 含 `golden` HCL Block Schema 与 cty 求值逻辑 | 纯 Go 运行时 DTO 抽入 `nib/model`；HCL Schema 与 cty 求值迁回 `sofa/internal/*/spec` |
| `nib/provider`（`schema.go`, `json_codec.go`, `config.go`） | 绑定 `golden` HCL Block Schema 与 `cty.Value` 编解码 | 纯 Go `RetryPolicy` / JSON 配置抽入 `nib/model`；HCL 部分迁回 `sofa/internal/provider` |
| `nib/gitx` 与 `nib/actor/mcpjournal`, `nib/mcpserver` | Git 分支账本与 MCP SEP-3415 账本属于上层软件工厂语义 | 迁回 `sofa/internal/{git,actor/mcpjournal,mcpserver}` |
| `nib/server`（混装路由）与 `nib/examples/minimal_domain` | `handlers.go` 混装 Run/Plan/Vars/MCP 路由；`minimal_domain` 直接引用 `golden` | 旧 `sofa` 路由与 `minimal_domain` 迁回 `sofa/internal/{server,examples/minimal_domain}`；`nib/server` 仅承载 Tasks/Workers/Decisions/Blobs/WS 接口 |

### 2.3 混合运行时包逐行拆分细则（校准至 `4737adb` 行号）与 `[NIB002]` 门禁

1. **`nib/artifact/types.go` & `json.go`**：纯 Go `ArtifactSpec` 与路径辅助函数留在 `nib/artifact`；`types.go:54` 含 `cty.Value` 的 `ImportSpec` 及依赖 `ctyjson` 的 `json.go` 迁回 `sofa/internal/artifact`。
2. **`nib/harness/lock.go`**：第 1–397 行 `plugins.lock.json` 与 OpenPGP 校验留在 `nib/harness/lock.go`；第 `399` 行 `parseStaticHarnessConfig(block *golden.HclBlock)` 拆至 `sofa/internal/harness/hcl_init.go`。
3. **`nib/harness/runtime/client.go`**：第 `839` 行 `MarshalHarnessOptions(options cty.Value)` 与 `stringMapFromCty` 迁至 `sofa/internal/harness/options_cty.go`；`nib/harness/runtime` 仅收 `[]byte` JSON 与 `map[string]string`。
4. **`nib/tool/runtime/executor.go`**：将第 `65` 行 `ToolBinding` 中的 `plan.ToolSpec`、`cty.Value` 字段及第 `190` 行 `ctyjson.UnmarshalType` 替换为纯 Go `ToolSpecDTO`（`json.RawMessage`）与可选校验钩子 `ValidatePayload func(raw json.RawMessage) ([]Issue, error)`，由 `sofa/internal/tool` 注入 `cty` 校验器。
5. **`nib/spec/taints.go`**：第 11–80 行纯 Go `MaxTaintsPerEntity`、`ValidateTaintToken`、`NormalizeTaints` 与 `Issue` 抽入 `nib/model`（原路径留 `type` 别名过渡）；第 `85` 行 `EvalTolerationsValue(val cty.Value, ...)` 迁回 `sofa/internal/spec`。
6. **`[NIB002]` 门禁（`tools/linters/nibboundary/analyzer.go`）**：在 `[NIB001]` 基础上拦截 `github.com/lonegunmanb/golden`、`github.com/hashicorp/hcl`、`github.com/zclconf/go-cty`；报错固定为：
   ```text
   [NIB002] nib package must remain HCL/DAG-agnostic and must not import %q | FIX: move HCL/cty schema or evaluation logic to sofa/internal/ and pass pure Go DTOs or json.RawMessage into nib/.
   ```

### 2.4 删除旧 `NodeActor` 前的存量职责迁移归属核对表

| 存量 `NodeActor` 行为特性 | 新架构精确归属层 | 具体承载模块与协作边界 |
| :--- | :--- | :--- |
| 二阶段持久化检查点与跨机恢复 | `nib` 工作面 | `nib.TaskActor`（单调递增 `CheckpointSeq`，`Attempt++` 自动换机）+ `nib/checkpoint` |
| 任务级暂停、取消、资源租约申请与补偿释放 | `nib` 工作面 | `nib.TaskActor` + `nib.ProcessRegistryActor`（`ClosedClaims` + 预挂 Reminder 的 `PendingReleases`） |
| 人工提问挂起（Checkpoint-and-Exit）与留言插话排空 | `nib` 工作面 + 执行器配合 | `nib` Decision Center + `TaskActor`（`DECISION_ANSWERED` 双键握手）+ `Runtime.Decisions()` 排空通道注入会话 |
| Sidecar Ask 原生会话 Fork 登记与配额看门狗 | `nib` 工作面 Runtime | `nib/session`（`SessionManager`、`StallWatchdog`、`Quota`）作为 `Runtime.Sessions()` 通用能力保留 |
| 执行器内部 Gatekeeper 自检修订循环（不换任务身份） | `sofa` 执行器内部 | `sofa/internal/worker/runner`（`sofa.worker.v1` 单次 Attempt 内部循环，不建新 Task） |
| 跨节点独立 QC 打回、仲裁（Arbitration）与 Merge 返工 | `sofa` 业务控制面 | `sofa.RunActor` / `Arbitrator`（业务重做时递增 `Generation + 1` 向 `nib` 提交新 Task） |
| Diverge 多候选分支并行探索与择优晋升 | `sofa` 业务控制面 | `sofa.RunActor` 并发提交多个独立 `TaskSpec`（各自拥有独立 `OwnerRef.SubID`）并汇总评选 |
| 后置门禁（原 `after_chain` / `TrapPoller` 占槽轮询） | `sofa` 业务控制面 | 移除旧占槽 `TrapPoller`，统一收敛为控制面 0 槽位 Webhook Trap 与无空 Task 的 Human Trap |

---

## 3. `nib` 独立工作面核心模型、执行器装配与双运行拓扑

### 3.1 零 HCL 依赖且零明文落盘的任务模型（`nib/model`）

```go
package model

type OwnerRef struct {
	Namespace     string `json:"namespace"`                // 如 "sofa", "r42"
	Kind          string `json:"kind"`                     // 如 "sofa.node", "sofa.merge", "r42.unit"
	ID            string `json:"id"`                       // 上层实例 ID（如 run_id）
	SubID         string `json:"sub_id,omitempty"`         // 实例内单元标识（如 node_addr）
	CorrelationID string `json:"correlation_id,omitempty"` // 端到端追踪标识
}

type SecretRef struct {
	Name   string `json:"name"`   // 逻辑引用名
	Source string `json:"source"` // 受信宿主密钥源键名，严禁存敏感明文
	Scope  string `json:"scope"`  // 授权用途范围（如 "llm_proxy", "git_cred_helper", "redact_only"）
}

type TaskSpec struct {
	TaskID     string          `json:"task_id"`               // 由 (OwnerRef, Generation) 确定性编码
	Owner      OwnerRef        `json:"owner"`                 // 网关独立校验调用方身份与配额
	Executor   string          `json:"executor"`              // 如 "nib.demo.v1", "sofa.worker.v1", "r42.research.v1"
	Generation uint64          `json:"generation"`            // 上层控制面维护的业务代次
	Priority   int32           `json:"priority"`              // 交互式任务优先于后台批量任务
	Resources  ResourceRequest `json:"resources"`             // CPU、内存、GPU、架构、Host 闸门、亲和性、Tolerations
	Payload    json.RawMessage `json:"payload"`               // nib 不解析的不透明业务载荷
	Inputs     []ArtifactRef   `json:"inputs,omitempty"`      // 授权只读挂载的输入制品 Blob 引用
	SecretRefs []SecretRef     `json:"secret_refs,omitempty"` // 仅存密钥引用，严禁存原始明文
}
```

**`SecretRefs` 六条安全原则**（直接复用现有宿主密钥设施，不引入新 KMS）：
1. `TaskSpec` 仅保存密钥引用；
2. 仅由 Worker 受信宿主组件按需在内存中解析；
3. 原始密钥不进入 Actor State、事件、日志及任何通用 API 响应；
4. Agent 沙箱不获得仓库写凭据或原始模型密钥；
5. 密钥解析权限受任务 `OwnerRef` 身份与授权 `Scope` 限制；
6. 解析结果注入 `nib/redact` 的 8 KiB 滑动窗口脱敏器，确保跨日志分片出现的敏感字符串被完整抹除。

### 3.2 统一执行器 SPI、`SupportedExecutors` 一等能力字段与外置装配路径

```go
package executor

type TaskExecutor interface {
	Execute(ctx context.Context, task AssignedTask, rt Runtime) (Outcome, error)
}

type Runtime interface {
	Sandboxes()      SandboxManager
	LLMProxy()       LLMProxyManager
	Sessions()       SessionManager
	Artifacts()      ArtifactStore
	Checkpoints()    CheckpointStore
	Events()         EventSink
	Decisions()      DecisionClient
	PauseRequested() <-chan struct{}
}
```

1. **`SupportedExecutors` 一等能力筛选**：在 `RegisterReq` 与 `ProcessRecord` 中新增与 `AllowHostSandbox` 同级的一等字段 `SupportedExecutors []string`，并在调度拒绝漏斗 `PlacementRejections` 中单列 `UnsupportedExecutor int`。**硬性约束**：`SupportedExecutors` 必须来自 Worker 进程内实际完成注册（`BuiltinExecutor`）或实际完成子进程启动握手（`ProcessExecutor.Handshake()`）的执行器，严禁仅凭配置文件静态宣称尚未成功启动的插件。
2. **双装配路径（补齐外置 `nib worker` 执行 `sofa` 任务的衔接缺口）**：
   - **`BuiltinExecutor`**：供阶段 E 首个独立 `nib` 三进程演示（无 Git/无 LLM 的纯计算检查点执行器）及 `sofa server --dev` 单进程内嵌共置使用。
   - **`ProcessExecutor` + `cmd/sofa-executor`（阶段 F 提前落地最小可用版）**：独立 `nib worker` 二进制零 `sofa/internal` 依赖；`sofa` 仓编译独立薄插件二进制 `cmd/sofa-executor`（封装 `sofa.worker.v1` 与 `sofa.merge.v1`）。外置部署时，`nib worker` 通过本机 UDS + gRPC 拉起 `sofa-executor` 与/或 `r42-executor` 完成握手并公布 `SupportedExecutors`，使异构集群（如部分机器仅装 `r42` + GPU、部分机器装 `sofa + r42` + GPU）能够按 `(Executor, GPU)` 精确筛选调度。

### 3.3 单机 `--dev` 内嵌共置与 `--nib-endpoint` 外置集群双模式规范

- **`sofa server --dev` 单进程零配置红线**：未传 `--nib-endpoint` 时，单进程同构挂载 `sofa` 控制面 Actor、内嵌 `nib` Actor（`TaskActor`、`ProcessRegistryActor`）与共置 `nib/worker`（`BuiltinExecutor`），共享嵌入式 `daprd` + `state.sqlite` + `pubsub.in-memory` + `LocalStore`；进程内 `RunActor` / `MergeActor` **依然必须通过标准 `nib/client` 调用 `TaskActor`**，严禁写绕过协议栈的内存捷径。
- **`--nib-endpoint` 外置模式**：指定 `--nib-endpoint` 时，`sofa server` 禁止启动本地 `TaskActor`、`ProcessRegistryActor` 与本地 Worker，仅作为纯控制面连接外置 `nib server`，由外置 `nib worker` 经 `ProcessExecutor` 调用 `sofa-executor` 执行。

---

## 4. 审查合议冻结的六大分布式协议规范

### 4.1 四元组版本围栏与旧 Attempt 预签名物理隔离

| 版本标识 | 权威所有者 | 递增触发条件 | 核心隔离职责 |
| :--- | :--- | :--- | :--- |
| `Generation` | 上层控制面（`sofa` / `r42`） | 跨节点业务返工（独立 QC / Merge 打回）或手动 Rerun | 绑定 `TaskID`；由上层核验该代次是否仍具业务采纳资格 |
| `Attempt` | `nib.TaskActor` | Worker 失联 `DEAD` 换机接管、`DecisionAnswered` 获授权恢复、`Paused` 恢复 | 上层严禁监听 `OnWorkerDead` 自发重派；检查点与结算强制核验 `(Generation, Attempt, LeaseID)` |
| `LeaseID` | `nib.ProcessRegistryActor` | 每次 `sched` 成功分配机器与 CPU/RAM/GPU 资源时 | 配合 `ClosedClaims` 与写前预挂 Reminder 的 `PendingReleases`，根治旧 `NodeActor`（`4737adb` 下 `L1645`, `L3628`）吞错漏槽隐患 |
| `CheckpointSeq` | `nib.TaskActor` | 每次二阶段完整确认持久化检查点时 | 同一 `Generation` 内跨 `Attempt` 单调递增，作为换机续跑唯一起点 |

**旧 Attempt 预签名 URL 防篡改证明**：对象存储已签发的预签名 PUT URL 在有效期内无法在存储侧即时吊销，因此所有 Blob 路径与 `sofa-executor` 远端检查点/候选分支强制隔离在双维物理前缀 `g{Generation}-a{Attempt}` 下，且任何成果必须经 `TaskActor` 核验当前活跃 `(Generation, Attempt, LeaseID)` 登记后方对业务生效。旧 Attempt 即使在断网恢复后继续向已签发 URL 写入，字节也只能落入废弃的旧前缀（由 GC 清扫），绝无可能覆盖新 Attempt 或改变已采纳成果。

### 4.2 `ClosedClaims` 确定性关闭协议与 `ClaimDeadline` 有界安全回收

针对“在途延迟 `Claim(K)` 晚于取消时的 `Release(K)` 到达分出孤儿 GPU 租约”及“正常释放后重复投递的旧 `Claim(K)` 重新获得租约”两类乱序漏洞（对照 `nib/actor/registry/domain/logic.go:514-554`），执行以下两层闭环协议：

1. **单调唯一申请键与不可顺延接纳期限**：每次申请携带唯一 `ClaimKey = (TaskID, Generation, Attempt, ClaimSeq)`，以及首次签发时固定的 `IssuedAt` 与 `ClaimDeadline`（默认 `MaxClaimLifetime = 2m`、`MaxClockSkew = 30s`、`ClosedClaimTTL = 10m`，满足 `ClosedClaimTTL > MaxClaimLifetime + 2*MaxClockSkew + SafetyMargin`）。任何 RPC 重试严禁顺延 `ClaimDeadline`。
2. **三路径一致关闭语义（严禁遗漏正常释放）**：无论是 **① 正常租约用毕释放（`ReleaseFreed`）**、**② 排队取消（`ReleaseReservation`）**，还是 **③ 租约与排队项均尚未出现时的提前关闭（`ReleaseClosed`）**，`ProcessRegistryActor` 一律写入 `st.ClosedClaims[ClaimKey] = now` 并返回确认；`TaskActor` 仅在收到该确认后才清除 `PendingRelease` 义务。任何抵达 `Registry` 的 `Claim(ClaimKey)` 只要命中 `st.ClosedClaims[ClaimKey]`，一律幂等拒绝（零资源分配）。
3. **严格隔离“RPC 在途有效期”与“排队等待时长”**：**`ClaimDeadline` 仅在 `Registry` 首次接纳一个此前未在册（既不在 `Leases` 也不在 `PendingQueue`）的陌生 `ClaimKey` 时校验！** 一旦请求在有效期内合法进入 `PendingQueue` 排队等 GPU，无论排队等待多久均不受 `2m` 过期限制，直到成功分配或被 `Release(ClaimKey)` 显式关闭，杜绝满载集群中误杀合法长排队任务。
4. **安全有界回收依据**：禁止在无时间/版本栅栏下仅凭固定 TTL 删除关闭记录。仅当关闭时长超过 `ClosedClaimTTL`（`10m`）后后台才清理 `ClosedClaims[ClaimKey]`——此时任何关闭前发出的迟到或重传 `Claim(ClaimKey)` 必已超过其 `2m` `ClaimDeadline`，会被接纳期限门禁无状态拒绝，保证有界回收后同一 `ClaimKey` 永远不可能再次获得租约。

### 4.3 `SubmitDeadline` 与 `AckTaskTerminal` 终态采纳确认协议

为根治“任务在 `nib` 已完成但通知丢失且上层崩溃，待 `SubmitDeadline` 到期清理记录后上层恢复执行 `ReauthorizeSubmit` 导致已完成任务二次执行”的漏洞，实施两段闭环：

1. **提交创建期（`SubmitDeadline` + `TombstoneTTL`）**：`IssuedAt` 与 `SubmitDeadline`（`MaxSubmitLifetime = 15m`、`MaxClockSkew = 30s`、`TombstoneTTL = 1h`）自首次持久化签发后严禁顺延；`Cancel` / `Pause` 先于 `Submit` 到达时写入预置拦截记录；超期未确认时上层先 `GetTask` 核实未创建且未取消/未暂停后显式执行 `ReauthorizeSubmit`。
2. **终态保留与 `AckTaskTerminal` 三项硬约束**：
   - **约束一（制品先受 GC 托管保护）**：`TaskActor` 进入终态（`SUCCEEDED` / `FAILED` / `CANCELED`）时，原子挂上系统托管锁 `ArtifactPin(Holder = "nib.terminal:" + TaskID)`，立即释放执行租约与沙箱资源，但持久保留百字节级 `TerminalReceipt`（`TaskID, Generation, Status, OutcomeDigest, ArtifactRefs, FinishedAt`），**严禁随 `SubmitDeadline` 到期删除未确认的 `TerminalReceipt`**。
   - **约束二（ACK 必须严格晚于上层自有 Pin 与终态持久化）**：上层控制面收到完成结果后，若下游仍需消费输出制品，**必须先建立上层自有 `ArtifactPin`，再将终态采纳结果持久化写入上层 State Store，最后才调用 `AckTaskTerminal(TaskID, Generation)`**。即使发送 ACK 后瞬间崩溃，恢复时上层已知自己采纳过该结果，绝不二次签发；`nib` 收到 ACK 后解锁 `nib.terminal` Pin 并将记录转入短时尾包去重回收。
   - **约束三（7 天超期后的 `RESULT_UNKNOWN` 可实现裁决）**：未获 ACK 的 `TerminalReceipt` 最长保留 `UnackedTerminalRetention = 7d`（7 天）。当上层在长故障恢复后调 `GetTask` 收到 `NOT_FOUND` 时，直接比对上层已持久化的原始签发时间 `now - cmd.IssuedAt` 与 `7d - 2*MaxClockSkew`：未超 7 天窗口必为“从未在 `nib` 创建”，可安全 `ReauthorizeSubmit`；已超 7 天窗口无需 `nib` 永久留痕即可确定性判定状态未知，转入 `RESULT_UNKNOWN` 拒绝自动重新执行。

### 4.4 暂停收敛与绑定 `(ControlVersion, DecisionID)` 的两步恢复协议

- **闭式状态枚举**：`TaskStatus` 严格限定为 `QUEUED`、`CLAIMING`、`LAUNCHING`、`RUNNING`、`WAITING_HUMAN`、`DECISION_ANSWERED`、`PAUSING`、`PAUSED`、`SUCCEEDED`、`FAILED`、`CANCELED`（等待态与暂停态严格 0 租约）。
- **双键恢复栅栏**：人类在无空 Task 的 Decision Center 提交回答后，Task 仅允许从 `WAITING_HUMAN` 转入静止态 `DECISION_ANSWERED`（绝不自行入队抢槽位）。上层下发 `ResumeTask` 时，**必须同时校验 `req.ControlVersion > state.AppliedControlVersion` 以及（从决策恢复时）`req.DecisionID == state.PendingDecisionID`**，校验通过后方可更新 `AppliedControlVersion`、递增 `Attempt++` 并转入 `QUEUED`。

### 4.5 写前预挂持久 Reminder（统一覆盖 Outbox 与 `PendingReleases`）

针对“首次 `SaveState` 后、`RegisterReminder` 前进程崩溃且后续无外部请求访问导致 `OnActivate` 永不触发”的恢复盲区，**`PendingEvents` Outbox 与 `PendingReleases` 租约释放统一采用写前预挂持久 Reminder 状态机**（不引入独立扫表服务）：

1. **先预挂持久 Reminder**：在写入新待发事件或新待释放租约前，于当前 Actor 单线程 Turn 互斥锁内先确保周期持久 Reminder 已成功注册；**若 `RegisterReminder` 失败，必须直接返回错误中止操作，严禁提交依赖此次唤醒保障的新状态**。
2. **持久化并尝试立即执行**：调用 `SaveState` 原子落盘业务状态与队列（Outbox 容量上限 `MaxPendingOutboxEvents = 1024`，超限返回 `ErrOutboxBackpressure`；独立业务 `EventID` 严禁合并，仅 `wake` 可合并），随后立即尝试投递/释放；失败由已落盘的 Dapr Scheduler Reminder 自动重新激活 Actor 重试。
3. **Turn 锁内串行注销**：**仅在同一个 Actor Turn 互斥锁内确认队列彻底排空（`len == 0`）的同一临界区内同步调用 `UnregisterReminder`**（严禁在锁外或后台异步 goroutine 中注销 Reminder，彻底消除旧注销动作删除新一轮唤醒保障的并发竞态）。

### 4.6 纯资源驱动调度策略（后置至阶段 F 独立实施）

阶段 A–E 保持现有槽位行为不变；阶段 E 独立工作面里程碑通过后，在阶段 F 独立切片中将 `--max-concurrency` 默认设为 `0`（由 CPU/内存/GPU 资源账本主导 + `nib/sched/units.go` 新增 `50m CPU / 64 MiB` 最小显式计费地板 + `DefaultSafetyMaxLeases = 256` 系统句柄护栏兼容既有 TLA+ `WorkerMaxSlots` + `nib/actor/registry/domain/scheduler.go:40` 引入 `DefaultFallbackCapacityUnits = 10` 解耦未上报硬件容量时的乘法兜底）。

---

## 5. 形式化验证工具链改造与分层验证矩阵

由于现有 `nib/specgen/gen_compose.go` 与 `gen_compose_template.go` 硬编码了 `MergeActor` 与 `ProcessRegistryActor` 之间的专属交互骨架，阶段 B 必须先单列独立工具链切片扩展组合模型生成器（第一版精准支持两类新组合模型即可），同时为 Go 调度器的多维扣账逻辑补充属性测试（Property-based Testing）：

| 验证模型或测试套件 | 规范与代码路径 | 核心验证范围与必验性质 |
| :--- | :--- | :--- |
| `ProcessRegistry` 与 Go 调度属性测试 | `contracts/actors/registry_spec.go` 与 `nib/actor/registry/domain/scheduler_prop_test.go` | 保持既有 85,140 状态心跳/污点证明全绿；新增 Go 属性测试穷举随机序列下的 `SupportedExecutors` 硬筛选、最小计费地板、256 护栏与资源扣账零漂移 |
| `TaskActor`（单 Actor 双生成） | `contracts/actors/task_spec.go` 生成 `nib/actor/gen/task` | 建模 `Attempt` 递增、写前预挂 `PendingReleases` / Outbox 约束、`DECISION_ANSWERED` + `(ControlVersion, DecisionID)` 两步握手与暂停收敛 |
| `TaskRegistryCluster`（分层一：无时钟关闭模型） | `contracts/actors/task_registry_compose.go` | 使用确定性 `ClosedClaims` 验证四条性质：① 同一 `ClaimKey` 最多产生一份有效租约；② 已关闭 `ClaimKey` 永不复得租约；③ 未达、排队、已分配三态关闭语义一致；④ 取消任务最终零租约 |
| `ClaimLifecycleGC`（分层二：有界回收安全验证） | `contracts/actors/claim_gc_spec.go` | 验证在 `ClosedClaimTTL > MaxClaimLifetime + 2*MaxClockSkew` 下，回收过期 `ClosedClaims` 不会使迟到 `Claim` 重新获得租约，且排队中在册请求不被误杀 |
| `ControllerTask`（上下层提交与终态确认组合） | `contracts/actors/controller_task_compose.go` | 在逻辑时间 12 动作基础上补齐 `CompleteTask`、`LoseCompletionNotice`、`AckTerminal`、`CollectAckedTerminal`（共 16 类动作），验证 `NoResurrectionAfterCancel` 与 `NoDuplicateExecutionOnReauthorization` |

---

## 6. 分阶段混沌故障注入规范（Dapr 跨子网物理隔离 + VersityGW + 无卡 GPU 桩）

### 6.1 分阶段验收原则（消除切片超前抢跑）

1. **阶段 A（搭建环境与现状行为记录）**：自动探测 `SOFA_CHAOS_COMPOSE`、`docker compose`、`podman compose` 或 `podman-compose`，建立多节点故障测试环境并运行全部混沌测试场景；**当前旧版已能通过的用例立即锁为硬性防回归门禁**，依赖后续新机制（双维围栏、写前预挂 Outbox、`ClosedClaims`、`AckTaskTerminal`）尚不能通过的用例显式登记为 `Pending` 待修复项，严禁要求阶段 A 抢跑后续阶段代码。
2. **逐阶段转绿与阶段 H 最终总验收**：每项新机制在阶段 D / F 落地时，对应混沌用例必须转绿；阶段 H 要求全套用例 100% 通过。预热后快速测试组以总耗时不超过 60 秒、约 2 秒失联接管（快钟环境变量 `NIB_REGISTRY_HEARTBEAT_INTERVAL=400ms`、`NIB_REGISTRY_SUSPECT_TIMEOUT=1200ms`、`NIB_REGISTRY_PROBE_INTERVAL=400ms`、`NIB_REGISTRY_DEAD_THRESHOLD=2`、`NIB_OUTBOX_RETRY_BASE=200ms`）作为性能目标，经实测标定后冻结阈值。

### 6.2 Dapr 真实跨节点寻址与多子网 Toxiproxy 物理隔离拓扑

针对 Dapr 普通服务调用（控制面调 Worker `InvokeMethod("ping")` 走 `nameResolution`）与 Actor 调用（Worker 调控制面 `InvokeActor` 走 Placement 表广播宿主地址）寻址机制不同、Dapr 官方不存在名为 `dns` 的标准名称解析组件（官方组件为 `mdns`、`consul`、`nameformat`、`sqlite`、`kubernetes`），以及 `nib/daprhost/manager.go` 的 `127.0.0.1` 仅服务于单机 `--dev` 模式这三项事实，跨容器混沌环境采用以下无旁路方案：

1. **多容器独立外部 `daprd` 启动配置**：各节点容器直接拉起外部 `daprd`（显式配置 `--dapr-internal-grpc-listen-address=0.0.0.0` 与独立 `--dapr-internal-grpc-port`，不复用单机 `--dev` 的 `127.0.0.1` 绑定；禁用 `network_mode: "service:..."` 保证 Podman 与 Docker 双兼容）。
2. **多独立 Bridge 子网物理隔断 + 官方服务发现与 Placement 代理别名**：将 `cp-node`、`worker-1`、`worker-2` 分别置于互不直通的独立 Compose 子网（`cp_net`、`w1_net`、`w2_net`），**仅 `toxiproxy` 容器同时接入各子网充当唯一网络桥接点**，从 Linux 网络层物理阻断直连旁路；服务调用使用 Dapr 官方 `consul`（预置 `DAPR_PORT` 元数据指向代理端口）或 `nameformat` 组件，Actor Placement 通过为宿主 `daprd` 设置 `DAPR_HOST_IP` 指向 `toxiproxy` 在对应子网上的代理别名，确保双向流量 100% 经过 `toxiproxy`。
3. **断网自检五项必跑行为断言**：向 `toxi_w1_dapr` 注入断网黑洞时，套件必须逐项验证通过：① Worker-1 主动上报的心跳确实停止更新；② 控制面发出的反向 `Ping` 确实失败；③ Worker-1 进程仍然存活并继续执行模拟计算；④ Registry 最终判定该 Worker 失联（`DEAD`）；⑤ 恢复网络后，旧 Worker-1 迟到的检查点与结算无法被采纳。

### 6.3 VersityGW 轻量 S3 网关与无物理 GPU 机器零后门测试配方

1. **VersityGW 代理与 POSIX 元数据双护栏**：采用纯 Go 轻量网关 [VersityGW](https://github.com/versity/versitygw)（`ghcr.io/versity/versitygw`，`VGW_BACKEND=posix`、`VGW_PORT=:7070`、`VGW_HEALTH=/healthz`）。① `cp-node` 的 `--s3-endpoint`（开启 `--s3-force-path-style`）必须指向 `http://toxiproxy:17070`（`toxi_vgw`），保证预签名 URL 的 SigV4 `Host` 签名与零凭据 Worker 实际访问地址完全一致；② 数据目录必须挂载支持 `xattr` 的原生命名卷（无 `xattr` 驱动下显式配 `--sidecar /data/sidecar`），严禁 `--nometa`（保障 `X-Amz-Meta-Sofa-Sha256`、`X-Amz-Meta-Sofa-Size` 与 Multipart ETag 校验）。
2. **无物理 GPU 本机零后门测试**：严禁在生产代码写 `FAKE_GPU` 测试分支。在未预装嵌套 `docker`/`podman` CLI（满足 `internal/cli/worker_cmd.go:711` 纯 `host` 节点跳过 CDI 校验）的 `worker-1/2` 容器内，以只读卷挂载 8 行 `/usr/local/bin/nvidia-smi` Shell 脚本输出虚拟卡 UUID（配合 `/tmp/gpu-fault` 测 `deviceHealthLoop` 掉卡降级，并由执行器回传 `CUDA_VISIBLE_DEVICES` 断言租约级卡号隔离）；涉及宿主机内核 `/dev/nvidia*` CDI 容器透传的独立硬件测试在无卡机上显式 `t.Skip`。

---

## 7. 首个核心里程碑（阶段 E：零 `sofa` 参与的独立 `nib` 三进程 9 步故障接管演示）

在触碰 `sofa` 生产链路切换或删除任何旧版 `NodeActor` 代码之前，Coding Agent 必须在**阶段 E**交付并跑通以下完全独立于 `sofa` 的端到端里程碑演示：

- **独立三进程拓扑（完全不启动 `sofa server`，无需 Git、无需 HCL、无需 LLM）**：
  - 进程 1：`nib server`（连接独立持久化 State Store、Pub/Sub 与本地或 VersityGW 对象存储）
  - 进程 2：`nib worker --id worker-1`（内置轻量纯计算 `BuiltinExecutor`，定期推进步数并提交二阶段检查点）
  - 进程 3：`nib worker --id worker-2`（同构注册在线待命）
- **九步硬性验收剧本（由独立 Go 示例客户端发起，一步不落全自动断言）**：
  1. 独立 Go 示例客户端通过 `nib/client` 提交一个持续计算并定期保存进度的普通任务，**提交成功后客户端进程立即退出**（证明任务生命周期完全托管在 `nib` 工作面，不依赖调用方在线保活）；
  2. `worker-1` 获得租约并开始执行任务（`Attempt = 1`）；
  3. `worker-1` 完成第 1 次二阶段持久化检查点（`CheckpointSeq = 1`）；
  4. 外部驱动器对 `worker-1` 执行强制终止（`SIGKILL`）；
  5. `nib` 自动检测 `worker-1` 失联并由 `worker-2` 自动接管同一个任务（`Attempt = 2`，分配新 `LeaseID`）；
  6. `worker-2` 精确从上次持久化的第 1 次检查点进度继续向后运行（零重复重头算）；
  7. 任务执行完成进入 `SUCCEEDED` 终态，全程只有唯一一份最终被采纳的结果（`TerminalReceipt`）；
  8. 校验集群注册表，所有租约、槽位与虚拟设备资源 100% 释放归零（`ClosedClaims` 生效，`PendingReleases` 为空）；
  9. **重启 `nib server` 进程**，再重新运行独立 Go 客户端查询该 `TaskID` 并发送 `AckTaskTerminal`，确认仍能精准读回完整终态结果与关联制品。

---

## 8. A 至 H 八阶段实施路线与保姆级微切片蓝图（Slices `193`–`218`）

### 8.1 A 至 H 八阶段总览表

| 阶段代号 | 核心任务 | 切片范围 | 阶段准出验收目标 |
| :---: | :--- | :---: | :--- |
| 阶段 A | 现有系统测试、依赖图盘点与混沌脚手架基线 | `193`–`195` | 输出 `go list` 真实包依赖图；跑通多子网 Dapr + Toxiproxy + VersityGW 环境，锁死旧版已通过基线并登记 `Pending` 待修复项 |
| 阶段 B | 纯类型提取与形式化工具链（`specgen`）改造 | `196`–`198` | `nib/model` 零依赖落地；`nib/specgen` 组合生成器支持两类新组合模型；旧系统全单测原样全绿 |
| 阶段 C | 业务与旧执行栈反向剥离，启用 `[NIB002]` | `199`–`201` | 旧 `NodeActor`/Daemon/Executor 与 HCL/DAG/Git/MCP 包整体退回 `sofa/internal`；`nib` 零 HCL、零 DAG、零 Git，`[NIB001]`+`[NIB002]` 全绿 |
| 阶段 D | `TaskActor` 与 `Registry` 协议加固及分层形式化验证 | `202`–`204` | `ClosedClaims` + `ClaimDeadline`、`AckTaskTerminal`、写前预挂 Reminder、双键恢复握手落地；全部新模型通过 TLC 校验并锁入 `proofs.lock.json` |
| 阶段 E | 独立 `nib` 最小工作面服务（首个核心里程碑） | `205`–`206` | 不启动 `sofa server`，独立 `nib server` + 2 台 `nib worker` + Go 示例客户端完整跑通第 7 章 9 步检查点换机接管与重启查询演示 |
| 阶段 F | 异构插件（`ProcessExecutor`）、Outbox/决策、纯资源调度与 UDS 网关 | `207`–`211` | `SupportedExecutors` 握手、`SecretRefs` 内存脱敏、`ProcessExecutor` + `cmd/sofa-executor`、256 纯资源调度 + Go 属性测试及宿主机 UDS 网关全部就绪 |
| 阶段 G | `sofa` 双模式全面接入（内嵌 `--dev` 与外置 `--nib-endpoint`） | `212`–`214` | `sofa.RunActor` 与 `MergeActor` 全面经 `nib/client` 驱动，移除旧占槽 `TrapPoller`；内嵌与外置模式均能跑通真实 `sofa` Run |
| 阶段 H | 删除旧实现、全套混沌转绿与跨仓接入总验收 | `215`–`218` | 按 2.4 节核对无遗漏后彻底删除 `sofa/internal/legacy` 旧栈；全套混沌用例（含 `Pending` 项）100% 转绿；独立外部模块接入共享集群验收通过 |

### 8.2 Coding Agent 十二条实施铁律（违反任意一条即拒绝合入）

1. **严格遵守 `.golangci.yml` 新门禁**：在净空后的 `nib/` 新建模块时，所有生产函数必须满足 `funlen <= 80`、`gocognit <= 30`，严禁滥用无充分理由的 `//nolint` 绕过门禁。
2. **一题一微切片，纯搬迁与改行为严格物理分离**：阶段 C 包回迁切片只允许移动目录、修正 `import` 与放置 `type` 别名，严禁在搬迁切片里顺手修改调度算法或状态机逻辑。
3. **禁止在阶段 A 抢跑未实现功能**：阶段 A 混沌套件对尚待阶段 D / F 实现的新协议用例必须显式标记为 `Pending`（独立子测试登记），严禁在阶段 A 提前硬塞阶段 D 代码。
4. **零生产代码测试后门**：严禁在 `nib/` 或 `internal/` 生产代码中添加 `FAKE_GPU` 等测试分支；无卡 GPU 测试一律通过容器只读挂载 `/usr/local/bin/nvidia-smi` 桩脚本驱动真实探测代码。
5. **死守 `ClosedClaims` 三路径一致关闭与 `ClaimDeadline` 仅校验首次接纳**：正常释放、排队取消、未达关闭必须统一写 `ClosedClaims`；`ClaimDeadline` 严禁误杀已在 `PendingQueue` 合法排队的请求。
6. **死守 `AckTaskTerminal` 先挂自有 Pin、先落盘终态、最后发 ACK 时序**：严禁随 `SubmitDeadline` 到期删除未确认的 `TerminalReceipt`；7 天超期未确认通过上层原始 `IssuedAt` 判定 `RESULT_UNKNOWN`，严禁自动重跑。
7. **死守写前预挂持久 Reminder 与 Turn 锁内串行注销**：`RegisterReminder` 失败严禁提交新状态；`UnregisterReminder` 必须且只能在确认队列为空的同一个 Actor Turn 锁临界区内同步执行，严禁后台异步 goroutine 注销。
8. **死守 `DECISION_ANSWERED` 双键恢复栅栏**：人类回答后严禁自动入队；`ResumeTask` 必须同时核验 `ControlVersion` 严格递增且 `DecisionID` 精确匹配。
9. **死守 `SupportedExecutors` 真实握手与 `SecretRefs` 零明文落盘**：执行器列表必须源自真实注册或子进程握手成功；`TaskSpec` 严禁存明文密钥。
10. **死守 `sofa server --dev` 单命令零配置且不绕过 `nib/client`**：内嵌模式与外置模式必须 100% 走同一套 `nib/client` 协议栈。
11. **纯函数门禁与形式化锁强同步**：领域状态转移纯函数必过 `go run ./cmd/hookspurity ./nib/...`；每次修改 `contracts/actors/*.go` 必跑 `sofa-spec-gen` 与 `scripts/verify-tla.sh`，严禁手改 `gen/` 目录。
12. **纯资源调度解耦容量乘法**：阶段 F 落地 `DefaultSafetyMaxLeases = 256` 时，必须同步落地 `DefaultFallbackCapacityUnits = 10` 与 `50m / 64 MiB` 最小计费地板，严禁将上限粗暴设为 `math.MaxInt32`。
