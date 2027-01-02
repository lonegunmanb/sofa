# sofa 分布式架构、运行契约与统一 API 规范（Frozen Draft）

本文档固化经 `/grill-me` 逐分支确认的系统骨架契约，涵盖 **Dapr Actor 拓扑、单机/分布式同构、`golden` 协同、容器与会话工具门禁、跨机检查点防脑裂、串行合并责任边界与 HTTP/WebSocket API 契约**。

---

## 1. 单机与分布式统一底座（100% 绑定 `dapr/go-sdk/actor`）

- **不做自定义本地 Actor 宿主抽象层**：所有编排与状态代码直接基于 `dapr/go-sdk/actor` 编写。
- **单机模式**：自动生成指向用户指定状态文件夹的本地 Dapr 组件配置（如本地文件 / SQLite State Store + 本地 PubSub），拉起/连接本地 `daprd`（slim / standalone 模式）。
- **分布式模式**：多机连接共享 Dapr State Store、PubSub 与 Placement 服务（不强制要求 Kubernetes）。
- **外部 Dapr + PostgreSQL 模式**：外部 `daprd` 以 `state.postgresql` v2 作为 Actor 状态存储，`nib`/`sofa` 的全部辅助持久化面同样落库 PostgreSQL；本地/托管模式继续默认使用嵌入式 `daprhost` + SQLite + 本地文件，零破坏、零强制外部数据库依赖。

---

## 2. Dapr Actor 拓扑与身份寻址

```mermaid
flowchart TB
    API["API Server (REST + WebSocket)"] -->|"提交 .sofaplan / 查询列表"| GLOBAL_OP["OperatorActor('global')"]
    API -->|"暂停 / resume / rerun / fork / diverge / 删除 / 插话 / 决策"| RUN_ACT["RunActor(run_id)"]
    GLOBAL_OP -->|"登记与恢复活跃 Run"| RUN_ACT
    RUN_ACT -->|"派发静态或动态展开的子任务"| NODE_ACT["NodeActor(run_id/node_addr)"]
    RUN_ACT -->|"流式持久入队"| MERGE_ACT["MergeActor(hash(repo_url, target_branch))"]
    NODE_ACT -->|"按存活状态分配宿主机进程"| PROC_REG["ProcessRegistryActor('global')"]
    NODE_ACT <-->|"Dapr Service Invocation (epoch 校验)"| WORKER_SVC["宿主机工作进程 sofa-worker-<process_id>"]
    MERGE_ACT <-->|"Dapr Service Invocation"| WORKER_SVC
```

| Actor 类型 | Actor ID 规则 | 核心持久状态与职责 |
| :--- | :--- | :--- |
| **`OperatorActor`** | 固定 `"global"` | 维护全量 `run_id` 索引摘要与冷启动恢复入口，不承担单 Run 的高频拓扑锁。 |
| **`RunActor`** | `<run_id>` | 持有不可变 `.sofaplan` 引用、节点状态表、Run 级受管 Git 分支账本与临时 Artifact 账本；通过事件驱动毫秒级短调用与 Reminder 对账推进 DAG；负责 `dynamic_worker` 展开键列表的首次持久化固化。 |
| **`NodeActor`** | `<run_id>/<canonical_node_addr>` | 静态 `worker` 及 `dynamic_worker` 动态展开出的**每一个子任务**各自对应一个独立 `NodeActor`；管理单调递增的 `epoch`、所属 `process_id`、结构化日记流、人工插话队列、检查点序列，以及绑定当前最终 `(commit_sha, artifact_ids)` 的 trap 人工决策卡（`trap_human` / `trap_pr_closed`）。 |
| **`MergeActor`** | `<sha256(repo_url + target_branch)>` | 维护持久化合并请求队列（绝不因正忙而阻塞调用方或丢弃请求）；按目标分支全局串行执行候选树 `rebase` + `gatekeeper` 重测。 |
| **`ProcessRegistryActor`** | 固定 `"global"` | 登记工作进程每次启动生成的 `process_id`、Dapr App ID（`sofa-worker-<process_id>`）与三态健康状态（`HEALTHY` → `SUSPECT` → `DEAD`）。 |

---

## 3. `golden` 在离线 Plan 与分布式 Apply 中的分工

1. **Plan 期（仅在 CLI 本地离线执行）**：
   - `sofa plan` 在本机直接调用 `golden`（`AsHclBlocks` → `InitConfig` → `RunPlan`）完成类型检查、Root 单例推导与无环校验。
   - 输出自包含的 **`.sofaplan` 归档包**（内含 `manifest.json`、冻结的不可变 `plan.json`、可选 `plugins.lock.json` 以及 `bundle/` 静态资源目录，布局为 `bundle/config/`、`bundle/modules/` 与客户端外部技能快照 `bundle/external_skills/<hash>/`）。打包与解包阶段确定性保留文件权限（目录与宿主机 `+x` 或 `#!` Shebang 开头的文件记为 `0755`，其余常规文件记为 `0644`，`plugins.lock.json` 为 `0644`），并将规范化权限纳入 `bundle_sha256` 校验。**服务端不提供远程建 Plan 接口**。
2. **Apply 期（`RunActor` 非阻塞短调用驱动）**：
   - 服务端接收 `.sofaplan` 存入 `BlobStore` 并创建 `run_id`。
   - `RunActor` **不运行阻塞式的 `golden.RunApply`**；每次在收到节点完成事件或 Reminder 对账时，在毫秒级短调用内：
     1. 按持久状态表找出所有前序依赖已 `SUCCEEDED` 的就绪节点；
     2. 将已完成上游的公开值注入 `hcl.EvalContext`（复用 `golden` 函数表），单步求值延迟表达式（或固化 `dynamic_worker` 的 `for_each` 并派生子 `NodeActor`）；
     3. 异步通知目标 `NodeActor` / `MergeActor` 启动，立即返回释放 Actor 锁。

---

## 4. 宿主机工作进程、容器沙箱、`go-plugin` Harness 接入与工具门禁协议

### 4.1 物理与凭据隔离边界
- **宿主机工作进程（`sofa-worker`）**：可信运行时，持有 Git 远端推送凭据、Artifact `BlobStore` 凭据与 Dapr 通信入口；负责从 `BlobStore` 拉取 `.sofaplan` 资源只读挂载为容器的 `${path.module}`，按锁定哈希准备并只读挂载 `/.sofa/harness/` 插件目录，管理项目代码卷以及启动/销毁 Work、Gatekeeper、QC 容器（`sandbox.network` 默认 `"bridge"`，可按需配置 `"bridge"` | `"none"` | `"host"`）。
- **宿主 phase 的分发与隔离**：`sandbox.runtime = "host"` 的 phase 由 `DispatchEngine` 按 phase 的 `sandbox.runtime` 分发（`Exec`/`gatekeeper` → 宿主引擎，其余 → 容器引擎），`SessionLauncher` 同样按 phase 分发（`HostSessionLauncher` 以 `NewHostSubprocessOpener` 直接起宿主插件子进程，`ContainerSessionLauncher` 不变），并按 phase 计算目标平台（宿主 phase 用宿主 `GOOS`/`GOARCH`，容器 phase 沿用容器平台）；宿主 phase 的 QC 只在 `qc-workspace-r<n>` 的 `--depth=1 --no-local` 克隆内运行，主工作区与 `.sofa/**` 从不进入 QC 或 `sofa/ckpt/*`、`sofa/work/*`。
- **分布式 `runtime = "host"` 的双侧安全闸门**：宿主直跑等于把 agent 进程放在持有 Git 推送凭据的 worker 机器上，因此分布式部署下必须**控制面与执行机器各自显式授权**，任何一侧未授权都不得执行。
  - **控制面（`sofa server`）**：`--dev` 恒为允许（`--dev` 最后生效，覆盖 flag 与环境变量，单节点部署 100% 向后兼容）；分布式服务端必须 `--allow-host-sandbox` 或 `SOFA_ALLOW_HOST_SANDBOX=true`，取值优先级 `--dev` > `--allow-host-sandbox` > `SOFA_ALLOW_HOST_SANDBOX` > `false`（fail closed，非法环境变量值在启动前直接报错并指明变量名）。未授权时 `POST /api/v1/runs` 与 `fork` 派生运行在建 run 之前返回 `422 sandbox runtime "host" requires "sofa server --dev" or "--allow-host-sandbox"`，两条入口共用同一个判定函数与同一条冻结文案。
  - **执行侧（`sofa worker`）**：只有 `--allow-host-sandbox`（或 `sofa server --dev` 的内置 worker）才执行宿主 sandbox，否则 `start_node`、`run_merge_candidate`、`execute_action` 的工具 sandbox、`poll_trap` 的探测 sandbox 一律拒绝；`sofa worker` **不读取** `SOFA_ALLOW_HOST_SANDBOX`，每台机器的授权必须由该机器操作者显式给出。
  - **能力广播与调度**：worker 仅在获授权时把 `host` 加入注册的 `runtime` 属性集合（如 `docker,host,podman`），registry 持久化该 `allow_host_sandbox` 能力；`NodeActor` / `MergeActor` 在选中的 sandbox 为宿主 runtime 时以 `RequireHostSandbox=true` 申领槽位，只匹配具备该能力的 worker，池内无此类 worker 时返回 `Granted:false` + `no healthy worker allows host sandbox execution (requires --allow-host-sandbox)` 并保持 `QUEUED_SLOT` 重试，**绝不回退到仅容器 worker**（否则等于静默降级）。
  - **异构集群分发**：宿主 sandbox 的申领会清空容器 `RequiredArch`，因为任务直接跑在 worker 机器上，起决定作用的是该 worker 自身的 `GOOS/GOARCH`（`darwin/arm64`、`windows/amd64` 等原生 worker 均可服务），而不是容器平台；非宿主申领的 `RequiredArch` 语义完全不变。异构集群因此可以按 `host` 能力与 `os`/`arch` 属性把宿主任务精确路由到匹配的原生机器。
- **容器内部**：不可信沙箱边界，按 `writable_paths` 限制项目卷读写范围，其他目录（`/tmp`、`$HOME` 等）容器私有隔离；**绝不持有 Git 推送密钥或 Dapr 访问权，绝不允许调用任何宿主机命令**。

### 4.2 基于 `hashicorp/go-plugin`（gRPC）的多语言 Agent Harness 架构与 `tflint` 风格安装

> 完整的 Protobuf 服务定义（`proto/sofa/harness/v1/harness.proto`）、双向流帧结构、宿主/插件职责切分及与 `r42`（`copilot-sdk/go`）和 `google-antigravity` 的逐字段映射，详见 [harness-plugin-contract.md](./harness-plugin-contract.md)。
- **插件通信与密码学防越权（`go-plugin` + `AutoMTLS` + `RunnerFunc`）**：
  - `sofa` 不绑定单一语言 Agent SDK，而是基于 `github.com/hashicorp/go-plugin`（`ProtocolGRPC`）接入任意语言的 `AgentHarness` 插件：通过自定义 `ClientConfig.RunnerFunc` 在目标 `sandbox` 容器内启动插件进程（插件作为 gRPC Server，宿主机 `sofa-worker` 作为 gRPC Client），走宿主机与容器共享私有目录的 **Unix Domain Socket**（`/.sofa/plugin/harness.sock`）。
  - 强制开启 **`AutoMTLS: true`**：客户端私钥仅驻留于宿主机 `sofa-worker` 内存，容器内插件启动完成握手后立即清理 `PLUGIN_*` 环境变量；宿主机无任何暴露给容器的监听端口，容器内 `bash` 派生的任何恶意子进程无宿主机客户端私钥，从 TLS 层彻底阻断伪造调用。
- **极简原生 gRPC 双向流契约（免除 Python/非 Go 插件的 `GRPCBroker` 负担）**：
  - `AgentHarness` 服务仅定义 `OpenSession`、`RunTurn(stream HostTurnFrame) returns (stream PluginTurnFrame)`、`CloseSession` 三个方法（配合 `go-plugin` 标准 `Health` / `GRPCController` / `GRPCStdio`）：
  - 单轮对话复用同一条原生双向流推送 `ThoughtDelta`/`TextDelta`，并在内置工具执行前向宿主机发起 `PreToolUseCheck` 询问，在模型调用 `sofa_*` 协议工具或 `go_tool` 时向宿主机发起 `InvokeHostTool` 请求。
- **对齐 `tflint` 的纯粹外部插件来源、同仓隔离孵化与跨平台锁定机制（零内置特例）**：
  - `sofa` 核心引擎不内置任何特定厂商的 Agent SDK（`sofa-harness-copilot`、`sofa-harness-agy` 等在运行期全部作为标准外部插件一视同仁加载；在 `harness.proto` 演进稳定期，两者置于本仓 `plugins/sofa-harness-<name>/` 独立子模块/子工程中同仓孵化以便单提交联调，待全业务跑通稳定后再拆分为独立 GitHub 仓库），支持以下两种统一加载来源：
  1. **GitHub Releases 自动下载验签（声明 `source` + `version`）**：独立插件仓库发布包遵循 `v{version}` Tag 与 `sofa-harness-{name}_{os}_{arch}.zip` + `checksums.txt` 规范，支持 `signature = "auto" | "attestation" | "pgp" | "none"`（优先验 GitHub OIDC Artifact Attestations，回退 PGP `signing_key`）及 `GITHUB_TOKEN` / `GITHUB_TOKEN_<normalized_host>`。`sofa init` 验签后将全平台 SHA-256 锁定写入 `.sofa/plugins.lock.json` 随 `.sofaplan` 分发；无论宿主机是 Windows、macOS 还是 Linux，`sofa-worker` 均按目标容器 `linux/<arch>` 缓存并核对锁定哈希后将整个插件目录（含入口 `sofa-harness-{name}` 及自包含运行时）只读挂载至容器 `/.sofa/harness/`。
  2. **本地插件目录发现（同时省略 `source` 与 `version`，用于开发调试或离线环境）**：按 `--plugin-dir` > `SOFA_PLUGIN_DIR` > `./.sofa/plugins` > `~/.sofa/plugins` 查找面向目标容器架构的本地插件 `sofa-harness-{name}`。

### 4.3 Session 级强类型工具与宿主机四道门禁（100% 收敛在 Go `sofa-worker`）
- `sofa` 提供的会话协议工具（`sofa_checkpoint`、`sofa_request_decision`、`sofa_pause_for_human`、Artifact 读取工具、QC 问题账本与裁决工具，以及仅在 Windows 宿主机 Work Session 挂载、用于在不暴露 `.git` 的前提下录制 Git 可执行位 `100755`/`100644` 的 `sofa_git_chmod`）以及 `go_tool` 的真实 Handler **全部运行在宿主机 `sofa-worker` 进程内**，仅向容器内 `AgentHarness` 下发工具名与 JSON Schema，**仅能由 LLM 对话轮次在激活的 `RunTurn` 流上发起调用，容器内任何子进程或 `bash` 脚本均无入口调用**。
- 宿主机 `sofa-worker` 在处理 `PreToolUseCheck`（拦截内置/MCP 工具）与 `InvokeHostTool`（拦截协议/自定义工具）时统一实施四条硬约束：
  1. **每次工具调用前查插话**：每次工具执行前及发送新消息前核对 `NodeActor` 是否有新人工日记插话，有则优先注入上下文；若带“回答后等待确认”标记，锁定业务修改工具，要求 Agent 回答后调用 `sofa_pause_for_human` 进入 `WAITING_HUMAN`。
  2. **每满 N 轮强制检查点（`checkpointPending`）**：连续完成 `checkpoint_every_rounds` 轮工具调用后锁死其他工具，拒绝一切非检查点调用直至 `sofa_checkpoint` 提交结构化日记并完成远端检查点落盘。
  3. **交接锁死当前回复（`roundComplete` 边界）**：一旦提交审查、`sofa_request_decision` 或暂停工具被 `Accepted`，立即拒绝本轮回复中的所有后续工具调用（并用 `activeToolCalls` 引用计数确保无并发在途工具），强制模型结束当前回复；若模型未按协议调工具就擅自结束回复，外层 `Runner` 自动发协议修复提示重试（上限 `max_protocol_attempts`）。
  4. **容器内 `gatekeeper` + 冻结式独立 `QC` 容器**：Work 回复干净结束后，工作区冻结；先在容器内执行 `gatekeeper` 命令验真实退出码与干净工作树，通过后再挂载同一只读冻结代码卷启动独立 `QC` 容器（可复用或覆盖 `harness` 实现异构模型互审）；任一未通过均带结构化问题打回 Work Session（超出轮数上限则按显式 `fallback` 退回前序节点或报错）。

---

## 5. 跨机器存储、Epoch 检查点防脑裂与进程存活三态

### 5.1 存储分层
- **Dapr Actor State**：存储所有 Actor 状态机、分支登记账本、检查点元数据、**结构化日记条目**、人工插话与人工决策记录。
- **`BlobStore` 接口**：存储 `.sofaplan` 归档包、非 Git `artifact` 文件/目录归档包以及按需查阅的原始消息流 JSONL（单机默认落盘到状态目录 `blobs/`；分布式支持 S3 兼容对象存储如 MinIO/S3/OSS 或共享目录）。

### 5.1.1 零凭据计算平面（Zero-Credential Compute Plane）
- **无全局对象存储凭据**：`sofa worker` 与 Gatekeeper/QC 所在的计算平面**不持有任何 S3 凭据**（不读取 `AWS_*` 环境变量、不读取 `~/.aws`、不使用进程级全局 `BlobStore`）。计算平面只在两种情况下拥有全局存储：操作者显式传入 `--blob-dir` 或 `--s3-bucket`；`sofa server --dev` 进程内嵌的本地执行路径（单机默认仍落盘到 `state/blobs/`）。
- **按任务构造 `PresignedHTTPBlobStore`**：每个 node / merge / action 任务的请求各自携带 `presigned_get_urls`（键 → 只读 URL）与已铸造的 PUT 能力；`WorkerDaemon` 以这些 URL 为种子，为该任务单独构造一个基于**纯 HTTP** 的 `blob.Store`，任务结束即弃用，不跨任务复用。
- **请求携带的 URL 即读取授权边界（fail-closed）**：请求中的 `presigned_get_urls` **键集合**是该任务唯一的读授权清单；未出现在清单中的 key 一律在铸造/发起网络请求**之前**返回 `blob.ErrPresignerUnavailable`（错误信息含 `zero-credential mode requires presigned_get_urls`），即使 Worker 已注入按节点签发的铸造器也不得为未授权 key 铸造 URL——铸造器只能刷新**已授权** key 的过期 URL，永远不能扩大授权范围。
- **GET 只读、PUT 需铸造**：GET/HEAD 直接使用请求携带的 presigned URL（过期或被对象存储拒绝 401/403 时仅重铸一次）；PUT 必须通过 `NodeActor.MintScopedBlobURL` 铸造（受 `epoch` 栅栏与 key 白名单约束）。任何缺失铸造能力的写入**快速失败**并暴露可观测错误，绝不回退到全局凭据或静默丢弃。
- **读取强制摘要校验**：每次 GET 都端到端校验 SHA-256（对象存储元数据头 `x-amz-meta-sofa-sha256` 与流式计算的摘要），不一致返回 `blob.ErrDigestMismatch`；写入前先在本地（`0600` 临时文件）算好摘要与长度，摘要不符时**不发起任何网络请求**。
- **计算平面不可删除**：`PresignedHTTPBlobStore.Delete` / `DeletePrefix` 一律返回 `blob.ErrUnsupportedOperation`，工作进程永远无法删除工作区对象。
- **`--state-dir` 不再隐含 `blobs/`**：`sofa worker --state-dir X` 只创建 `X/tool-cache` 与 `X/worker-tmp`，不再创建 `X/blobs`；仅当显式给出 `--blob-dir` / `--s3-bucket` 时才构建进程级全局存储。
- **URL 即能力令牌**：presigned URL 会被打码后才会进入日志/错误信息，且永远不会被持久化到 Actor 状态或检查点文件。

### 5.2 按 Epoch 隔离的检查点分支与恢复协议
- **防僵尸覆盖（Epoch-Scoped Checkpoint Branch）**：每个执行轮次使用带轮次后缀的独立远端分支（如 `sofa/ckpt/<run_id>/<node_key>/e<epoch>`），且必须**先在 `RunActor` 账本登记成功后再创建推送**（Run 结束或删除时连同所有历史轮次中间分支统一清理，仅保留 `source` 与匹配 `preserve` 的分支）。
- **二阶段保存**：写日记记录当前 SHA → 若有未提交变更则提交并推送到当前 `e<epoch>` 分支 → 若产生了新 SHA 则在日记追加最终 SHA → 确认远端 `e<epoch>` 分支提交、Dapr 持久日记与 `BlobStore` 中非 Git 文件全部一致后，由 `NodeActor`（校验 `epoch` 未过期）标记该检查点完整。
- **恢复对齐**：新轮次 `e<epoch+1>` 在新机器恢复时，沿检查点序列从新到旧核对日记记录的最终 SHA 与远端历史轮次分支提交，找到最近一个完全对齐的完整检查点，以其 SHA 为起点切出 `e<epoch+1>` 分支并加载日记流作为历史记忆继续执行。
- **正式 `work_branch` 发布**：仅当 `gatekeeper` 与 `qc` 全部通过，且经 `NodeActor` 核对当前 `epoch` 有效后，才创建/更新正式受管 `work_branch`。人工评审不再参与发布门禁，而是作为节点成功之后 `after = [trap.human.<name>]` 的 trap 链路运行：决策卡精确绑定当轮的 `commit_sha` 与 `artifact_ids`，一旦节点产出变化，旧卡自动失效。

### 5.3 `ProcessRegistryActor` 进程存活三态
- **`HEALTHY`**：定期收到工作进程心跳。
- **`SUSPECT`（可疑）**：单次通信失败或首次心跳超时 → 暂停向该进程派发新任务，**不立即判定死亡**，由 Reminder 连续主动探测该工作进程的 Dapr 入口。
- **`DEAD`（确认失联）**：连续主动探测跨越宽限期仍失败 → 标记 `DEAD`，通知相关 `NodeActor` 递增 `epoch` 换机从最近完整检查点接管；若旧工作进程稍后恢复通信，发现自身 `process_id` 已失效，立即销毁本地残留旧容器并以新 `process_id` 重新注册。

---

## 6. `MergeActor` 流式合并与“严格源头负责”契约

1. **合入前验证失败（严格源头负责）**：
   - `MergeActor` 从持久队列取出候选分支 `W_i`，基于当前目标分支最新提交 `M_k` 在临时候选树上执行 `git rebase` 并在容器内运行 `merge` 配置的 `gatekeeper` 命令。
   - `MergeActor` **不运行修改代码的 Agent Session**：只要存在 rebase 冲突或 `gatekeeper` 退出码非 0，立即丢弃临时候选树，**将源头 `W_i` 下一轮 `epoch` 的基线升级为当前集成分支最新提交 `M_k`**，附带冲突详情或测试失败日志精准退回给 `W_i` 修复重跑；其他已合入分支保留不动，队列后续分支继续处理。
2. **合入成功后下游失败（向前修复）**：
   - 一旦候选通过验证并推进了目标集成分支指针，严禁回滚集成分支历史；更下游工序发现的问题统一基于最新集成分支创建新提交向前修复。

---

## 7. 统一管理 API（REST JSON + WebSocket）与看板安全契约

CLI、Vue 3 看板与外部系统（如 `The Machine`）共用同一套 API：

### 7.1 核心 REST 端点概要
- **任务生命周期**：
  - `POST /api/v1/runs`：上传自包含 `.sofaplan` 包提交执行（`apply`），返回 `run_id`（无服务端远程建 Plan 接口）。
  - `GET /api/v1/runs` / `GET /api/v1/runs/{run_id}`：查询任务列表、DAG 拓扑状态、分支与输出。
  - `POST /api/v1/runs/{run_id}/pause`：协作式暂停（**Pause**）。run 进入 `PAUSING` 且不再派发新节点；运行中的 session 被要求调用 `sofa_pause` 交卷，交卷后节点进入 `PAUSED` 并释放槽位租约；全部静止后 run 进入 `PAUSED`。可选 `grace_seconds`（正整数）：省略表示不强制终止，给出则超时后强制终止并回退到上一个检查点。`immediate: true`（**Pause Immediate**）：不等交卷，立即强制终止，与 `grace_seconds` 互斥。`PAUSING` 期间的 `POST …/resume` 会排队，并在 run 进入 `PAUSED` 后自动执行。
  - `POST /api/v1/runs/{run_id}/resume`：解除手动暂停，或让报错/中断节点从最近完整检查点继续。
  - `POST /api/v1/runs/{run_id}/fork`：基于原 `.sofaplan` 源码包与合并后的三级 `Input Variables` 离线重编译生成新 `.sofaplan` 并从头拉起全新 `run_id`。
  - `DELETE /api/v1/runs/{run_id}`：停止并隔离残留执行，按登记账本清理本 Run 创建的中间 Git 分支（`sofa/base/*`、`sofa/work/*`、`sofa/ckpt/*`）与临时 Artifacts（保留 `source` 与 `preserve` 匹配分支）。默认异步非阻塞：Run 持久化为 `DELETING`，在脱离请求上下文的限时上下文（`context.WithoutCancel` + 5s 步超时）上注册确定性 Dapr delete reminder 后立即返回，清理在脱离请求上下文的后台继续；显式 `?no_wait=false` 保留同步兼容路径，注册失败不会中断清理，而是以非致命的 `warning` 字段回传（CLI 打印到 stderr）；无论同步还是异步，删除成功都会注销 delete/reconcile reminder 并发布 `DELETED` 状态事件（`sofa events watch` 可见）。`sofa delete` 始终请求 `no_wait=true`，未传 `--no-wait` 时轮询至 `DELETED`；`sofa delete --timeout <duration>` 可覆盖默认 30s 的 HTTP 客户端超时。远端分支清理按仓库分组，经单次 `git ls-remote --heads` 预过滤后以每批最多 50 个 refspec 批量推送删除，每批受超时约束，并在部分失败返回前增量裁剪已删除分支的 ledger 记录。
- **节点操作、分叉演进（`diverge`）、日记插话与人工决策**：
  - `GET /api/v1/runs/{run_id}/nodes/{node_id}`：获取节点轮次历史、检查点列表、结构化日记、分级日志与产物列表。
  - `POST /api/v1/runs/{run_id}/nodes/{node_id}/rerun`：不改动任何配置，推倒当前节点进度从其锁定的 `BaseSHA`（受 `sofa/base/<run>/<node>` 分支防 GC 保护）从头原地重试（递增自身及本 Run 内所有传递下游节点 `epoch` / `merge_epoch` 级联作废待重跑）。
  - `GET /api/v1/runs/{run_id}/nodes/{node_id}/hcl` / `POST /api/v1/runs/{run_id}/nodes/{node_id}/diverge`：导出节点可编辑 HCL 块（动态分片敏感字段以 `self.<attr>` 零明文占位），或从上游已就绪的指定节点派生全新自包含 `run_id`——自动克隆非重跑子图中已完成节点的制品、日志与新 Run 分支指针，支持可选 `--from-head` 继承该节点最新提交，并按 Terraform Override 规则（`merge` / `replace` 模式 + `self.*` 原属性引用）叠加节点级 HCL 覆盖。
  - `POST /api/v1/runs/{run_id}/nodes/{node_id}/diary-messages`：人类向当前工序日记写入插话（可选 `wait_for_confirmation = true`）。
  - `GET /api/v1/decisions` / `POST /api/v1/decisions/{decision_id}/respond`：查询待处理人工决策卡片并提交决定（选项、自定义答案、追问或要求补充探索；先持久化保存回答再通知 Actor 推进；若 Run 处于手动暂停态，提交回答不自动解除暂停）。
  - `GET /api/v1/runs/{run_id}/artifacts/{artifact_id}/content`：只读读取产物内容。
  - **控制操作乐观并发与重试幂等（Issue #212）**：`POST /api/v1/runs/{run_id}/resume`、`POST /api/v1/runs/{run_id}/nodes/{node_id}/resume` 与 `POST /api/v1/runs/{run_id}/nodes/{node_id}/diverge` 均接受可选 `expected_status`、`expected_generation`、`expected_control_version`、`expected_revision`（零值/空串视为未提供，保持 100% 向后兼容）。全部前置条件由权威 `RunActor` 在持有状态锁时校验并随状态迁移原子生效，HTTP 层不得基于 `GetRunState` 投影做 TOCTOU 判断。`diverge` 使用 `RunActor` 拥有的两阶段准入栅栏协议：`BeginDivergeAdmission` 在源 `RunActor` 锁内校验前置条件并持久化 `reserved` 预留（不推进 Run `Revision`，并拒绝 `DELETING`/`DELETED` 源）；子 Run 的 `StartRun` 先完成计划归档下载、源解析与子状态准备（不冻结源），再在最终持久化子 Run 准入决定之前调用 `CommitDivergeAdmission` 原子重校验源前置条件并转入 `committing` 阶段——若源 generation/status/revision/control version 已变化或源已进入删除态，则返回非重试的 `STALE_GENERATION`/`INVALID_STATE`、不创建子 Run 且删除预留。进入 `committing` 后，源侧所有状态写入被串行化/延迟：手动 pause/resume、节点 resume/rerun/force-succeed/wake、删除、可写路径授权、trap 决策、分支登记等控制操作返回可重试冲突，`OnNodeEvent`、merge/after/trap-poll/webhook 回调、publication 确认/释放、Git 任务结果、NIB 终态回执、`Reconcile` 与异步 `finishDelete` 均被栅栏拒绝或延迟；`saveStateLockedPtr` 作为最终写入守卫，在新激活实例尚未加载内存栅栏镜像（例如 Dapr placement 重新激活）时先读取持久化 `diverge_admissions_v1` 再决定是否 fail-closed，且已进入的 `Reconcile` 轮次在归档载入/规划后、dispatch、merge enqueue 与 after-chain 派发前都会重新检查栅栏，从而保证已校验的源前置条件在子 Run 持久化准入完成前不会失效。栅栏由子 Run 的 `StartRun` 拥有并结算：无论成功、确定性拒绝、提前错误还是发现既有子 Run，都在所有出口幂等调用 `ReleaseDivergeAdmission`；HTTP 调用方仅在可证明 `StartRun` 尚未提交栅栏或已被确定性拒绝时释放预留，对丢失回复/结果不明的 `StartRun` 保留 `committing` 栅栏（预留另带 TTL 兜底），使源 resume 在子 Run 仍可能准入期间无法推进状态，直到子 Run 完成准入并结算栅栏。确定性拒绝时服务端回收已暂存的子 Run blob/secret，结果不明时保留暂存对象。陈旧 generation/revision/control version 返回 `409 Conflict` + `code: STALE_GENERATION` 及 `expected_*`/`actual_*`/`retryable: false`；状态不匹配返回 `409 Conflict` + `code: INVALID_STATE` 及 `expected_status`/`actual_status`/`retryable: false`。节点恢复以 `guidance_id`（或同 `message` / 前序 `expected_generation`）作为操作身份：重复重试返回首次接受结果，不重复增加 QC 轮次预算、不重复注入 guidance 或重复派发任务。
  - **客户端操作身份与持久化 Diverge 幂等（Issue #211）**：`POST /api/v1/runs/{run_id}/nodes/{node_id}/diverge` 接受可选 `Idempotency-Key` 请求头和/或请求体 `idempotency_key`（二者同时提供且不一致时返回 `400` + `code: CONFIG_CONFLICT`、`retryable: false`），并接受可选确定性 `target_run_id`（未提供 `idempotency_key` 时可单独作为操作身份）。服务端对规范化请求（源 `run_id`、目标 `node_addr`、`base_mode`/`override_mode`、内联/覆盖 HCL、命名空间、`envs`/`secrets`、前置条件与请求目标 `run_id`）计算 SHA-256 请求指纹，并在 `OperatorActor("global")` 的持久化状态键 `diverge_operations_v1` 中原子预留/提交 `(operation_identity -> target_run_id, request_fingerprint, phase/result)`；同一操作身份 + 相同指纹始终返回首次创建的同一 Run（并发重复请求由租约与等待机制收敛到单一在途请求，最多创建一个 Run），相同身份 + 不同指纹返回 `409 Conflict` + `code: IDEMPOTENCY_CONFLICT`、`retryable: false`。子 Run 在 `StartRun` 时持久化 `diverge_operation` 归属标记（`operation_identity` + `request_fingerprint`），`RunActor` 与 HTTP 对账层在复用既有目标 Run 前必须校验该标记；若客户端指定的 `target_run_id` 已属于无关 Run（无匹配标记），操作以 `409 Conflict` + `code: CONFLICT`、`retryable: false` 拒绝且不会提交成功记录或修改既有 Run。操作记录在 `sofa server` 重启后仍可对账：目标 Run 已存在且归属标记匹配时补记提交并复用；辅助副作用（Git 分支锚点等）在重试/对账时幂等复用既有引用；省略身份字段的旧调用方保持随机 `run_id` 的 100% 向后兼容。

### 7.2 实时流（WebSocket）
- `GET /api/v1/ws`（支持按 `run_id` / 全局订阅过滤）：后端订阅 Dapr PubSub 事件流，向看板与 `sofa apply` 客户端实时推送 Run/Node 状态迁移、分级执行日志、日记更新及新增人工决策卡片通知；所有状态变更控制命令仍统一走上述幂等 REST 接口。

### 7.3 Agent 生成 HTML 原型的强安全隔离
- 看板渲染 Agent 生成的 HTML 材料时，预览端点必须下发严格 `Content-Security-Policy` 响应头，且前端必须置于**不带 `allow-same-origin`** 的 `<iframe sandbox="allow-scripts">` 中（强制浏览器赋予不透明 `null` 源），从浏览器同源策略层彻底阻断其读取看板凭据、访问父窗口 DOM 或代替人类调用决策 API。

### 7.4 工作进程（Workers）只读观测
- `GET /api/v1/workers`（需 `Authorization: Bearer <SOFA_API_TOKEN>`；默认隐藏 `DEAD`，`?include_dead=true` 才返回三态全集）：只读投影 `ProcessRegistryActor.ListProcesses`，供看板 `Workers` 页与终端排障共用。响应含 `workers[]`（`process_id` / `app_id` / `status` / `allow_host_sandbox` / `attributes` / `resources` / `active_leases[]` / `devices[]` / `reserved_for_drain`）、`pending_queue_depth`、`pending_claims[]`（每条含六维 `last_rejections` 漏斗计数）与 `active_drain`。
- 不变量：`workers[]` 按 `process_id` 稳定升序；`active_leases[]` 按 `acquired_at` 升序；`devices[]` 由 `wontonsched.NodeDeviceGroup.Instances` 展开，`memory_bytes` / `is_mig` 取自设备组属性；`reserved_for_drain` 仅出现在 `process_id == active_drain.target_process_id` 的进程上，且界面文案恒为 `Reserved for Queue #1`，不使用裸 `Draining`。
- 安全边界：`attributes` 仅透传 `os` / `arch` / `hostname` / `runtime` 与 `meta.*`，`env.*`、凭据与任意其他键一律丢弃；处理器在注册表依赖缺失时返回 `503`，未授权返回 `401`，注册表报错返回 `500`。
- CLI `sofa workers list [--all] [--json]` 复用同一端点（`--all` 即 `include_dead=true`），表格列固定为 `PROCESS_ID / HOST/OS / STATUS / CPU (USED/ALLOC) / MEMORY (USED/ALLOC) / GPUS (USED/HEALTHY/TOTAL) / NOTES`；待处理队列非空时追加 `Pending Queue` 段与六维漏斗摘要。
- 看板 `Workers` 视图按 5000ms 轮询并在 `document.hidden` 时暂停、恢复可见即刷新一次，**不**订阅全局 `sofa-events` WebSocket，避免无过滤的全局流进入纯只读页面。

---

## 8. 外部 Dapr + PostgreSQL 持久化、版本化迁移与权限契约

### 8.1 外部 Dapr 持久化矩阵

外部 Dapr 模式下禁止静默回退到任何本地 `.db` / `.json` / `.jsonl` 状态文件；所有持久化面均为一等 PostgreSQL 支持（纯 Go `github.com/jackc/pgx/v5`，零 CGO）：

| 持久化面 | 本地/托管模式现状 | 外部 Dapr + PostgreSQL 模式 | 归属模块 |
| :--- | :--- | :--- | :--- |
| Dapr Actor State (`sofa-statestore`) | `state.sqlite` (`actor-state.db`) | 外部 `daprd` 挂载 `state.postgresql` v2，`tablePrefix: "dapr_actor_"`（`dapr_actor_state`）与 `metadataTableName: "dapr_actor_metadata"`（支持可选 `<schema>.` 前缀） | 外部 `daprd` / `nib/daprhost` 渲染与校验 |
| Dapr Name Resolution | `nameresolution.sqlite` (`nameresolution.db`) | 外部 Dapr 原生服务发现（Kubernetes DNS / Consul / mDNS）；绝不生成 `dapr-config.yaml` 或 `nameresolution.db` | 外部 Dapr 控制面 |
| `DecisionStore` | `file` (`nib-decisions.json`) / `memory` | `PostgresDecisionStore`（`nib_decisions`） | `nib/server` |
| Artifact `PinStore` | `file` (`artifact-pins.json`) / `memory` | `PostgresPinStore`（`nib_artifact_pins` + `nib_artifact_pin_keys`） | `nib/artifact` |
| `RunStore` | `file` (`nib-runs.json`) / `dapr` | `PostgresRunStore`（`nib_runs`） | `nib/server` |
| `SchemaStore` | `file` (`nib-schemas.json`) / `dapr` | `PostgresSchemaStore`（`nib_executor_schemas`） | `nib/server` |
| `EventJournalStore` | `file` (`nib-events.jsonl`) / `dapr` | `PostgresEventJournalStore`（`nib_event_journal` + `nib_event_journal_meta`） | `nib/server` |
| `sofa` 分布式控制面 PinStore | `file` / `memory` | `--store-backend=postgres` 接入 `PostgresPinStore`（分布式 `sofa server` 不实例化 `nibserver.Server`；其余工作面 Store 由 `nib server` 独立管理） | `internal/cli` |

所有 `nib_*` 业务表与 `dapr_actor_*` 表使用互不重叠的前缀；目标 PostgreSQL Schema 通过 `--postgres-schema` / `NIB_POSTGRES_SCHEMA` / `SOFA_POSTGRES_SCHEMA` 指定（默认 `public`，白名单 `^[a-z_][a-z0-9_]{0,62}$`）。`nib/pgstore.OpenPool` 通过 `search_path` 锁定目标 Schema，严禁追加 `, public` 回退；SQL 标识符一律经 `pgstore.QualifyTable` 安全限定。DSN 凭据（URL userinfo、`?password=`、KV `password='...'` 与畸形串）在所有日志、报错、CLI 输出及默认 YAML 中均由 `pgstore.RedactDSN` 脱敏。

### 8.2 版本化迁移与启动只读门禁契约

- **专用一次性迁移任务**：`nib db migrate` / `sofa db migrate` 通过单条独占连接上的 PostgreSQL Advisory Lock（基于 Schema 的确定性 64 位 FNV-1a 键）串行化并发迁移，在单事务内执行 `SET LOCAL search_path TO <schema>` 与版本化 DDL，并把 `version` / `name` / `checksum_sha256` 记入 `nib_schema_migrations`。
- **状态语义**：空库视为未初始化，`db migrate` 初始化至当前内置版本；已初始化且同版本经 checksum 校验后幂等返回 `up_to_date`；旧版本按序增量升级；`dry_run` 严禁执行任何 DDL；`db status` 只读输出当前状态与待升级版本；历史断号或 checksum 篡改返回 `ErrSchemaCorrupted` / `ErrChecksumMismatch`；数据库版本高于当前二进制返回 `ErrSchemaTooNew`（绝不降级或放行）。
- **运行时禁止 DDL**：`nib server` 与分布式 `sofa server` 启动时仅执行只读 `VerifySchema`（位于绑定公开监听端口之前）。未初始化（`ErrSchemaNotInitialized`）、过旧（`ErrSchemaOutdated`）、过新（`ErrSchemaTooNew`）、篡改/断号（`ErrChecksumMismatch` / `ErrSchemaCorrupted`）一律 Fail-Fast，并返回引导执行 `nib db migrate` / `sofa db migrate` 的脱敏错误。
- **配置入口**：`nib server --store-backend=postgres` 同时切换 5 个 Store 至 PostgreSQL（可用逐 Store 标志覆盖）；分布式 `sofa server --store-backend=postgres` 切换其 PinStore 并强制同一只读门禁；`--dev` 与 `--store-backend=postgres` 互斥（usage error，退出码 2）；`--dev` / `file` 模式完全忽略环境中的 PostgreSQL DSN。

### 8.3 生产三角色最小权限模型

外部 Dapr `state.postgresql` v2 在 `daprd` 启动时会自动执行 `CREATE TABLE IF NOT EXISTS`，因此生产部署必须将迁移、运行时与 Dapr 建表拆分为三个互不越权的 PostgreSQL 角色（完整 SQL、InitContainer/Kubernetes 示例与 DBA 预建表替代方案见 [`deploy/external-dapr-postgres/README.md`](../deploy/external-dapr-postgres/README.md)，组件模板见 [`deploy/external-dapr-postgres/statestore.yaml`](../deploy/external-dapr-postgres/statestore.yaml)）：

1. **`nib_migrator`**：仅用于一次性 InitContainer / pre-upgrade Job 运行 `nib db migrate` / `sofa db migrate`（含 `--create-schema`），对目标 `nib` Schema 拥有 DDL + DML 权限。
2. **`nib_runtime`**：仅用于 `nib server` / `sofa server` 运行时 Pod，**零 DDL 权限**，只拥有目标 Schema 的 `USAGE`、`nib_*` 表的 `SELECT, INSERT, UPDATE, DELETE` 及 `nib_schema_migrations` 的只读权限。
3. **`dapr_state`**：仅用于外部 `daprd` 的 `statestore.yaml` `secretKeyRef` 凭据，仅对独立 Dapr Schema（如 `dapr_state`）或 `dapr_actor_state` / `dapr_actor_metadata` 拥有受限 DDL + DML 权限，与 `nib_*` 业务表完全隔离。

`deploy/external-dapr-postgres/statestore.yaml` 标准模板使用 `spec.type: state.postgresql`、`spec.version: v2`、`actorStateStore: "true"`、`tablePrefix: "dapr_actor_"`、`metadataTableName: "dapr_actor_metadata"` 以及 `secretKeyRef` + `auth.secretStore: kubernetes`，绝不包含明文密码。

Kubernetes 部署示例使用 [`deploy/external-dapr-postgres/Dockerfile`](../deploy/external-dapr-postgres/Dockerfile) 构建的合并镜像，同时安装 `/usr/local/bin/sofa` 与 `/usr/local/bin/nib`：`sofa` 用于分布式控制面命令，`nib` 用于工作面命令，避免仅发布 `sofa` 二进制的镜像在迁移 Job 或 `nib server` Pod 启动时因缺少可执行文件而失败。
