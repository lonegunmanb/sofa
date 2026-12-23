# sofa

> 中文版 | [English](./readme-en.md)

**SOftware FActory**是一个面向软件生产的系统：使用声明式 HCL 定义流程，以 Dapr Actor 维护一个分布式控制面，支持人工决策，并能从跨机器持久化的检查点恢复。它既可以独立接受人类任务，也可以作为 The Machine 制造软件工具的执行能力。

> **运行状态说明：** `sofa` 已在单机模式（`sofa server --dev`）下完成多轮真实自举开发与验证。**集群 / 分布式模式目前尚未经过测试，暂不建议用于生产环境。**

## 快速开始（单机版 / Release 离线可用）

从 [GitHub Releases](https://github.com/lonegunmanb/sofa/releases) 下载对应平台的压缩包即可在单机（包括离线 / 内网环境）直接运行，**无需单独安装 Dapr**。

### 1. 下载并解压主程序包

下载对应系统的 `sofa_<version>_<os>_<arch>.tar.gz`（Windows 为 `.zip`）并解压到任意目录。压缩包根目录已内置：

- `sofa`（或 `sofa.exe`，已内嵌 WebUI）
- `daprd`（或 `daprd.exe`）
- `scheduler`（或 `scheduler.exe`）

`sofa server --dev` 启动时会优先自动查找可执行文件同级目录下的 `daprd` 与 `scheduler`。可先验证版本：

```bash
./sofa version
```

### 2. 下载并放置 Harness 插件

按需从同一 Release 下载自包含插件包（`sofa-harness-copilot`、`sofa-harness-codex`、`sofa-harness-claude`），解压到插件目录 `~/.sofa/plugins/sofa-harness-<name>/<os>_<arch>/`（也可通过环境变量 `SOFA_PLUGIN_DIR` 指定自定义目录）：

```bash
# 示例：Linux/macOS（请按实际架构替换 linux_amd64 / linux_arm64 / darwin_arm64）
mkdir -p ~/.sofa/plugins/sofa-harness-codex/linux_amd64
unzip sofa-harness-codex_linux_amd64.zip -d ~/.sofa/plugins/sofa-harness-codex/linux_amd64
```

> **架构选择注意：**
> - 使用 **`sandbox.runtime = "host"`** 时，解压**宿主机架构**的插件包（如 Apple Silicon Mac 用 `darwin_arm64`，Windows 用 `windows_amd64`）。
> - 使用 **容器沙箱**（`podman` / `docker` / `nerdctl` / `katacontainer`）时，插件在 Linux 容器内部运行，需要解压**容器架构**的插件包（`linux_amd64` 或 `linux_arm64`）。

### 3. 启动单机控制面

```bash
# Linux / macOS
./sofa server --dev --max-concurrency 4

# Windows (PowerShell)
.\sofa.exe server --dev --max-concurrency 4 --disable-gpu
```

启动后在浏览器打开 `http://127.0.0.1:8080` 即可进入 WebUI 看板（查看 DAG、实时日志、人工决策中心和 Worker 状态）。

### 4. 提交一个工作流

在包含 `*.sofa.hcl` 的工作流目录中执行：

```bash
./sofa init .
./sofa plan --out run.sofaplan
./sofa apply --server http://127.0.0.1:8080 --detach run.sofaplan
```

> **离线 / 空气隔离环境提示：** 除上述 `sofa` 主包与对应架构插件包外，离网机器只需具备本机 `git`、所选容器运行时及离线基础镜像（仅使用 `runtime = "host"` 时不需要容器运行时），并在配置中将 `model_provider.endpoint` 指向内网模型网关、`source.url` 指向内网 Git 仓库即可工作；HCL 中 `harness "<name>" {}` 不配置 `source` 时不会访问 GitHub。

> **关于集群 / 分布式模式：** 本项目底层基于 Dapr Actor 设计了分布式拓扑，但**集群模式目前尚未经过实际测试**，文档中涉及跨机器部署的说明当前仅反映架构设计，生产使用请以单机 `--dev` 模式为准。

## 设计目标

- 以可审查的 DAG Plan 表达软件生产流程，支持人类审查后提交执行。
- 将流程、节点、Session、检查点和产物作为可追溯的持久状态管理，而不是依赖单次进程或消息。
- 让同一流程中的不同节点可以在不同机器上运行，并在故障后从最后一个完整检查点接管。
- 通过运行时、容器和挂载机制落实文件系统权限，不依赖提示词约束。
- 将质检、确定性门禁、人工决策和 Git 交付纳入执行流程。

## 声明式流程与 Plan

一个目录就是一个 workflow，目录中的 HCL 文件共享配置作用域，不需要用 `workflow` 块包裹全部内容。所有块名都使用小写蛇形命名（lower snake case）。流程用 `variable` 接收需求、仓库和模型等输入，用 `worker` 描述需求分析、架构设计、开发或测试等工序，用可嵌套的 `module` 封装可复用流程。

引用关系和显式依赖共同生成 DAG Plan。配置依赖必须无环；实际执行可通过显式声明的 fallback 携带失败报告和其他材料返回前序工序，形成受控返工循环。

顶层 `source` 块声明代码来源。可以另写零个或多个带标签的 `preserve` 块，指定清理时要保留的上游节点分支。例如，保留实现工序的工作分支：

```hcl
source "project" {
  url    = var.repository_url
  branch = var.source_branch
}

preserve "final_branch" {
  upstream = worker.implement
}
```

每个 `worker` 都必须用 `upstream` 指定上游引用，可以引用 `source.project`、前序工序 `worker.<name>`，或 `merge.<name>`；需要固定分支/标签时写 `upstream = { source = source.project, ref = "release/1.0" }`。运行时将起始版本固定为提交 SHA，为每个实例分配独有的 `work_branch`，而不是在起始分支上直接修改。静态和动态生成的 `worker` 都遵循同一顺序：先在全局登记该 Run 所属的工作分支，登记成功后才从固定提交创建分支。Session 产生候选变更，可信运行时校验并推送。

Run 结束时（无论成功或出错）或任务被删除时，运行时根据登记记录清理本次 Run 创建的中间分支。`source` 分支及匹配任一 `preserve` 的分支不清理；未登记为本次 Run 资源的其他分支不在清理范围内。

## 控制面架构与分布式设计

控制面以 Dapr Actor 为基础（单机 `--dev` 模式通过内置 `daprd` + `scheduler` 运行同一套 Actor 拓扑；**跨机器集群模式目前尚未经过测试**）：

| 组件 | 职责 |
| --- | --- |
| OperatorActor | 管理全局 Run 注册表、全局暂停/恢复与急停（E-Stop）入口（与 `RunActor` 组成 `OperatorRunGlobal` TLA+ 模型） |
| RunActor | 推进单个 Run 的 DAG 调度、依赖门禁、`after` 链、人工干预与异步 Git 提升（`RunInterventionGit` TLA+ 模型）及状态核对 |
| TaskActor / NodeActor | 基于 `nib` 模型驱动实现，管理单个工序节点、Work／QC Session、检查点、日记对话与人工决策（`Task` / `TaskWorkerCluster` / `TaskRegistryCluster` TLA+ 模型） |
| MergeActor | 基于模型驱动代码生成与 TLA+ 验证（`Merge` / `MergeRegistryCluster`），对目标分支串行集成、处理冲突并重新测试 |
| PublicationActor | 基于模型驱动代码生成与 TLA+ 验证（`Publication`），管理任意单调 epoch 的工作分支发布确认与下游／合并交接 |
| ProcessRegistryActor | 基于模型驱动代码生成与 TLA+ 验证（`ProcessRegistry` / `DispatcherRegistry`），登记 Worker 进程、资源容量、Taints 与存活状态 |
| WorkerDaemon | 在宿主机调度沙箱容器、运行 `nib.harness.v2` 无状态 Agent Harness 插件（经 TLA+ 验证的 `TurnGate`）并回报执行状态与脱敏日志流 |

### 模块化核心（`nib/`）与模型驱动形式化验证

- **`nib/` 独立核心层**：将无业务逻辑耦合的底层能力抽离为独立子包（`nib/actor`、`nib/actorrt`、`nib/actorspec`、`nib/daprhost`、`nib/sched`、`nib/session`、`nib/specgen`、`nib/tlcrunner`、`nib/turnrt`、`nib/worker`、`nib/harness` 等），并通过零拷贝只读 Turn 快速路径与 O(1) COW 状态变更降低控制面开销。
- **15 个 TLA+ 形式化模型与锁门禁**：核心单 Actor 与跨 Actor 集群协议（含 `OperatorRunGlobal`、`RunInterventionGit`、`TaskWorkerCluster` 取消/中止/急停交错、`TaskRegistryCluster`、`DispatcherRegistry`、`MergeRegistryCluster`、`Publication`、`TurnGate` 等）均从 Go 规范双向生成生产代码（含 `CheckInvariants` 与 `VerifyDomainParity`）与 TLA+ 模块，并通过 `hookspurity` 纯度检查与 `verification/tla/generated/proofs.lock.json` 指纹锁 + 差量 TLC 验证（支持容器与本机 Java 回退）与反例控制测试持续守护。

节点完成后会通知 Operator，由 Operator 找出下一批可执行节点。通知不能是唯一的推进依据：Actor 持久状态与 reminder 需要支持恢复和状态核对。Operator 的调度操作应保持短调用，不能被长时间运行的 Agent 工作阻塞。

每个工作进程启动时生成新的 `process_id`，建立可寻址的 Dapr 服务入口后再注册，并持续报告存活状态。一次通信失败只表示进程可疑，不能直接断定宿主机死亡。Operator 记录节点所属进程和执行轮次；故障接管会创建新轮次，旧执行随即失去更新权威检查点和发布结果的资格。重复派发和重复完成通知应幂等处理。

不强制要求 Kubernetes，也支持手动启动 Dapr sidecar。

## 工序、Session 与隔离

一个 `worker` 可以描述小任务，也可以承载一个 spec 的完整开发过程。其配置参考 [r42](https://github.com/lonegunmanb/r42#example)：可正交组合 `sandbox`、`harness`、`model_provider` 与 `model`，设置重试策略（`retry`）、思考强度（`reasoning_effort`）、可写路径（`writable_paths`）、自定义工具（`go_tool` / `external_tool`）、MCP Server（`mcp_server`）以及 `tolerations` 调度容忍度。

支持的 Agent Harness 插件（均通过 `hashicorp/go-plugin` gRPC 边界与引擎隔离）：`copilot`、`codex`、`claude`、`agy`。

同一 `worker` 可配置 Work Session、独立只读 QC Session，以及可选的 `arbitrator "duo_review"` 双专家仲裁协议（在多轮 QC 僵持时并发引入两名独立只读专家裁决或升级人工决策）。同一 epoch 内的 Work 与 QC 共享沙箱容器（通过 `exec` 与只读工作区边界隔离），QC 审查期间冻结待审候选，避免审查过程中代码继续变化。

节点只有通过配置的质检与确定性门禁（`gatekeeper`）才能发布成功结果。报告中写“通过”不能替代真实命令退出码、测试记录和代码版本校验。

通过 `sandbox` 配置镜像、运行时、网络、资源限额（`resources`）和挂载（`mount`）；当前支持的运行时包括：

- `podman`（默认容器运行时）
- `docker`
- `nerdctl`
- `katacontainer`（独立 MicroVM 内核隔离，支持 `driver = "nerdctl"` 或 `driver = "docker"`）
- `host`（宿主机直接执行，需开启 `--allow-host-sandbox`，`--dev` 模式默认开启）

Agent Harness 插件以只读方式挂入容器；项目工作区按 Session 配置 `writable_paths` 限制，内置文件工具与受控宿主工具遵循相同边界。

除明确共享的项目卷和只读运行时材料外，其他文件系统相互隔离。不同节点使用独立的项目工作副本，通过 Git 和 Artifacts 交接。

此外，运行中的节点支持通过 `sofa runs ask`（或 REST/MCP `sidecar-ask`）基于原生 Session Fork 进行**只读旁路提问**，在不打断主任务的前提下查询 Agent 的当前上下文与思路。

## 检查点与恢复

每个 Work／QC Session 都有独立日记。一次模型响应发起的整批工具调用完成后，计为一轮。每满 N 轮、进入人工等待或正常结束工序时，运行时都要求保存完整检查点；保存成功后才能继续。

日记是 Session 主动编写的中期记忆，记录自上一篇以来的完成事项、发现与验证过的假设、决策依据、测试证据、未解决问题和下一步计划。它不同于完整的消息流，并属于稳定的逻辑 Session，而不是临时容器。

人类可以随时在日记中向当前 `worker` 插话。Session 在**每次工具调用前**检查日记，将属于该 `worker` 的新插话作为 `user message` 加入上下文。系统向 Session 发送 `user message` 前也要检查：有新插话时，先投递人工插话，再处理原定消息。

提问时，人类可以勾选“回答后等待确认”。收到带此标记的提问后，Agent 必须先回答，再调用指定的暂停工具，使 Session 进入人工等待。原定消息不能触发继续执行；只有人类给出下一步指示后，Session 才能继续。普通插话既不要求暂停，也不等于批准。

检查点由运行时维护，流程作者无需在 HCL 中声明。

保存检查点时，先写日记，记录当前 Git 提交的 SHA；再提交变更并将检查点分支推送到远端。若提交产生了新 SHA，须在日记中追加该条目对应的最终 SHA，不能把提交前的 SHA 当作已推送的版本。确认远端分支与日记记录一致、日记和恢复元数据已写入共享持久存储、所需非 Git 文件也已上传后，才能将检查点标记为完整。

恢复时，先核对最新日记记录的 SHA 与远端检查点分支的最新 SHA。若二者不符，舍弃不匹配的恢复候选，沿检查点序列向前查找，直到找到日记与远端分支历史中的提交对齐的最近完整检查点。找不到就不能据此恢复；仅保存在本机或尚未完整的检查点也不能使用。

新机器从选定的检查点取得代码、输入材料和日记流，以日记作为历史记忆继续执行。原始消息流作为按需查询的证据保留，无须全量重放。未保存的进度可能需要重做，因此外部操作还需具备幂等性，或在恢复时进行核对。

## 合并与 Artifacts

显式 `merge` 工序负责汇集并行开发结果。合并请求通过持久队列接收，不能依赖长时间等待的 HTTP 请求排队；已接收的请求不得因 Actor 正忙而静默丢弃。合并 Actor 针对目标分支串行执行 rebase、冲突处理和重新测试。

尚未成功合入共享集成分支时，可以附带证据退回开发；合入成功后采用向前修复。推送自己的检查点分支不等于已合入共享分支。

`worker` 可以用 HCL Object 直接输出结构化数据。输出一个路径并不会传输文件：要让下游读取设计文档等中间产物，要么把文件提交到 Git 仓库的约定路径，让下游按提交 SHA 和仓库相对路径读取；要么在 `artifact` 块中声明文件或目录，让下游通过 `import_artifact` 导入后按本地路径读取。

全局 Artifact 注册表按 Run 管理文件和目录。上传后取得 Artifact ID；`artifact` 声明产物，`import_artifact` 声明导入材料及依赖。提示词通过插值明确告知 Agent 应读取的 Artifact 及内容。跨机器传递 Artifact ID，不依赖生产者的本地路径；已发布的产物版本不可变，消费者绑定确定版本。

流程完成或删除时清理临时 Artifacts。需长期保留的交付包、报告和决策依据必须保存到明确的永久位置。

## 人工决策

任何 Work／QC Session 都可以请求人工介入，HCL 也可以声明必须经过的人类决策点。决策形式包括选项选择、自定义答案、自由问答、追问和要求补充探索。Agent 应先提交上下文、方案、证据及推荐理由，再由人类明确决定后继续。

等待人工是正常执行状态。问题和材料绑定具体版本及检查点，等待期间可以释放容器。普通讨论不构成批准；材料发生变化后，不能沿用旧版本的批准。

## API、看板与任务生命周期

单机与分布式模式提供一致的管理接口，看板、CLI、MCP Server（`/mcp` 与 SEP-3415 事件流，支持 `sofa runs wait` / `sofa events watch`）及外部系统共用同一套控制面 API。HTML 看板用于查看流程列表与无限画布 DAG 状态、节点详情、实时日志、输入变量与输出、检查点、节点分叉（`diverge`）和重跑操作，并集中展示人工决策中心（包含上下文、隔离沙箱材料预览、讨论记录和最终决定）。

人类可以在决策卡片中要求补充实验；Agent 完成后更新材料并再次等待。回答先可靠保存，再由 Operator 推进。Run 被手动暂停时，提交回答不会自动解除暂停。Agent 生成的 HTML 原型和其他材料必须隔离展示，不能获得看板身份或代替人类提交决定。

`apply` 始终表示提交任务；提交后通过 CLI、API 或看板管理：

- **单机模式（已实测）：** 通过 `sofa server --dev` 启动内置 `daprd` + `scheduler` + 本地 WorkerDaemon，状态保存在本地状态目录，提供完整的流程与恢复语义。
- **分布式 / 集群模式（尚未经过测试）：** 基于 Dapr Actor、共享状态存储与消息总线，当前尚未完成多机实测验证。
- **暂停：** 不启动新的 DAG 节点。运行中的 Session 被要求交卷（保存检查点）并释放执行槽位；可给出 `grace_seconds` 期限，超时后强制终止未交卷的 Session。支持全局暂停/恢复与 Harness 优先急停（E-Stop）。
- **立即暂停：** 不等 Session 交卷，立即强制终止正在执行的工作（自上一个检查点以来的进度会被舍弃）。
- **失败恢复（`resume` / `force-succeed`）：** 对 `FAILED` Worker 节点可从最新完整检查点**续跑**（自动重置 QC 轮次预算），或经人工确认后**强制接受（`force-succeed`）**该检查点并交接下游；远端 Git 推送/拉取等瞬时故障内置指数退避与随机抖动重试。
- **手动重跑：** 可针对运行中或报错节点；必须隔离旧执行，并处理受影响的下游结果。
- **删除任务：** 停止并隔离残留执行，清理任务所属资源（含批量清理远端中间分支与未登记的 `sofa/ckpt` / `sofa/candidate` 分支并自动清理过期 PENDING 决策卡），保留 `source` 分支和 `preserve` 指定的分支。

## 示例：从规格到代码

下面把 Anil Bapat 的[规格驱动开发工作流](https://www.linkedin.com/pulse/spec-driven-development-smarter-way-build-ai-anil-bapat-ern7c/)映射为四个 `worker`。以“用户可以关闭邮件通知”为例，先确认用户可观察的行为，再决定如何实现。

下面是简化的概念示例（完整可运行配置请见下节 `examples/copilot-agy-self-host`）。规格和任务清单随 Git 提交交接；设计文档不进仓库，作为 Artifact 交接。前三道工序各自等待人类审查当前文档，下游只读取获批版本。`upstream` 指向代码生产块（`source` / `worker` / `merge`）或显式的 `{ source = source.<name>, ref = "<分支或标签>" }`，它决定新工作分支的基线；`import_artifact` 则按上游产物版本导入文件；示例中的 `import_artifact.design.path` 是文件在**消费方**的路径。

```hcl
worker "specify" {
  upstream     = source.project
  prompt       = "根据需求 ${var.requirement}，说明谁可以关闭通知、关闭后哪些邮件不再发送。将规格保存到仓库的 docs/spec.md。"
  output       = { spec_path = "docs/spec.md" }
}

worker "plan" {
  upstream     = worker.specify
  prompt       = "读取仓库中的 ${worker.specify.output.spec_path}，设计偏好存储、发送前的检查及测试方案，将设计保存到 ${artifact("design").path}。"

  artifact "design" {
    type = "file"
    path = "plan.md"
  }
}

worker "tasks" {
  upstream     = worker.specify
  import_artifact "design" {
    sources = [worker.plan.artifact.design]
  }
  prompt = "读取导入的设计文档 ${import_artifact.design.path}，按依赖拆成小任务，为每项列出验收条件，将清单保存到仓库的 docs/tasks.md。"
  output = { tasks_path = "docs/tasks.md" }
}

worker "implement" {
  upstream     = worker.tasks
  prompt       = "读取仓库中的 ${worker.tasks.output.tasks_path}，按依赖顺序逐项实现。每项交给 QC 验证，测试通过且人类批准该提交后才开始下一项。"
}
```

例如，“保存通知偏好”和“发送前检查偏好”可以分开审查。后一项不仅要证明关闭后不发送，还要验证开启时仍会发送。QC 失败就带着测试记录返工；通过后，人类审查该候选的小范围变更，再以获批提交为下一项的基线。

### 按上游结果生成工序

如果验收项的数量只有在上游完成后才知道，可以声明 `dynamic_worker`。例如，上游 `worker.discover` 检查代码，将受影响的邮件类型及其验收条件作为映射 `output.checks` 发布。下面的 `workers = [for ... : { ... }]` 遍历该映射：每个条目在列表中生成一个独立的 `worker`（`name` 即实例键），派发顺序即列表索引顺序，空列表则不生成任何节点或分支。

```hcl
dynamic_worker "verify_notifications" {
  workers = [
    for check_key, check_value in worker.discover.output.checks : {
      name     = check_key
      upstream = worker.discover
      prompt   = "验证 ${check_key} 类型的邮件是否满足以下条件：${check_value}。运行对应测试并记录结果。"
    }
  ]
}
```

## 完整的 Copilot + Antigravity 自举示例

仓库在 [`examples/copilot-agy-self-host`](./examples/copilot-agy-self-host) 提供了一套可编译的完整自举流程，把「规划 → 分片实现 → 质检 → 交付」串成一条真实流水线：

1. `worker "plan_slices"` 读取 `var.slice_prompt`，把任务拆成**有序**切片，通过自定义终止工具 `go_tool "submit_slice_plan"` 提交 `{"slices": [{"name": "...", "prompt": "..."}]}`（至少一片，名字非空且唯一）；
2. `serialized_worker "implement_slices"` 用 `jsondecodewithtype(worker.plan_slices.result, ...)` 把计划展开成切片列表，严格按声明顺序一片接一片执行：后一片直接以**前一片发布的提交**为基线，不重新解析分支；
3. 每片都走 Copilot 实现 + 确定性 gatekeeper + 独立只读 Antigravity QC；
4. 交付方式由四个布尔开关决定（默认全部 `false`：本地串联、不做 PR 交付）。

### 可配置的 `after` 链

`local.slice_after_steps` 按固定顺序拼装每个切片的 `after` 链，四个开关分别控制各步是否挂载。注意每个元素用 `[for step in [ref] : step if <开关>]` 而不是 `<开关> ? [ref] : []`：后者会把 `[]` 与块引用统一为 `list(map(string))`，丢掉块引用身份，而 `for` 表达式产出元组、保留每个元素自身的对象类型，`concat` 的拼接顺序即执行顺序。

| 规划审批 | `review_before_pr` | `enable_pr_delivery` | `review_pr` | `worker.plan_slices.after` | 每个切片的 `after` |
|---|---|---|---|---|---|
| false | false | false | false | `[]` | `[]` |
| false | true | false | false | `[]` | `[trap.human.review_code]` |
| true | false | false | false | `[trap.human.approve_plan]` | `[]` |
| true | true | false | false | `[trap.human.approve_plan]` | `[trap.human.review_code]` |
| false | true | true | false | `[]` | `[trap.human.review_code, action.github_pr.upsert_pr, trap.github_pr.wait_merged]` |
| false | true | true | true | `[]` | `[trap.human.review_code, action.github_pr.upsert_pr, trap.human.review_pr, trap.github_pr.wait_merged]` |
| true | true | true | true | `[trap.human.approve_plan]` | `[trap.human.review_code, action.github_pr.upsert_pr, trap.human.review_pr, trap.github_pr.wait_merged]` |

### `main.sofa.hcl`（节选）

```hcl
source "repo" {
  url       = var.repo_url
  branch    = var.base_branch
  token_ref = var.git_token_ref
}

sandbox "go_dev" {
  runtime = "host"
}

harness "copilot" {}
harness "agy" {}

model_provider "work" {
  type        = var.work_provider_type
  endpoint    = var.work_api_url
  wire_api    = var.work_wire_api
  api_key     = var.work_api_key
  api_key_ref = var.work_api_key_ref
}

go_tool "submit_slice_plan" {
  description = "Submit the ordered list of scoped implementation slices for downstream serialized_worker execution."
  source      = <<-GO
    type SlicePlan struct {
      Name   string `json:"name"`
      Prompt string `json:"prompt"`
    }

    type Input struct {
      Slices []SlicePlan `json:"slices"`
    }

    type Output struct {
      Slices []SlicePlan `json:"slices"`
    }

    func Invoke(_ context.Context, in Input) (ToolResponse[Output], error) {
      // 至少一片；name / prompt 非空且 name 唯一，否则返回 Accepted = false + Issue。
      return ToolResponse[Output]{Accepted: true, Output: &Output{Slices: cleaned}}, nil
    }
  GO
}

trap "human" "review_code" {
  prompt  = "Review the slice implementation before opening or updating its pull request."
  pass_on = ["approve"]

  option "approve" { label = "Approve" }

  option "reject" {
    label            = "Reject"
    require_feedback = true
  }
}

action "github_pr" "upsert_pr" {
  config {
    from = {
      commit_sha  = caller.commit_sha
      work_branch = caller.work_branch
    }
    into = {
      url    = source.repo.url
      branch = var.base_branch
    }
    title = "sofa slice ${caller.name}"
    body  = "Automated slice delivery for ${caller.name}."
  }
}

trap "github_pr" "wait_merged" {
  source    = source.repo
  pr_number = action.github_pr.upsert_pr.pr_number
  pass_on   = ["merged"]
}

locals {
  slice_after_steps = concat(
    [for step in [trap.human.review_code] : step if var.review_before_pr],
    [for step in [action.github_pr.upsert_pr] : step if var.enable_pr_delivery],
    [for step in [trap.human.review_pr] : step if var.enable_pr_delivery && var.review_pr],
    [for step in [trap.github_pr.wait_merged] : step if var.enable_pr_delivery],
  )
}

worker "plan_slices" {
  upstream          = source.repo
  sandbox           = sandbox.go_dev
  harness           = harness.copilot
  model_provider    = model_provider.work
  model             = var.work_model
  writable_paths    = []
  terminate_tool_id = go_tool.submit_slice_plan.id
  # 规划审批开关打开时改为 [trap.human.approve_plan]；下面按默认（关闭）取值。
  after             = []

  system_prompt = <<-EOT
    Decompose the requirement into minimal, single-purpose, independently verifiable slices.
    Emit the slices as an ORDERED list: later slices build directly on the previous slice's committed work.
    Do NOT edit any workspace files; call `submit_slice_plan` with {"slices": [{"name": "<short slice key>", "prompt": "<detailed slice prompt>"}]} when ready.
  EOT

  prompt = var.slice_prompt
}

serialized_worker "implement_slices" {
  upstream = worker.plan_slices

  workers = [
    for slice in jsondecodewithtype(
      worker.plan_slices.result,
      object({ slices = list(object({ name = string, prompt = string })) })
    ).slices : {
      name           = slice.name
      sandbox        = sandbox.go_dev
      harness        = harness.copilot
      model_provider = model_provider.work
      model          = var.work_model
      writable_paths = var.writable_paths
      after          = local.slice_after_steps

      system_prompt = "Follow AGENTS.md and .specify/memory/constitution.md strictly, and write a concise change summary to ${artifact(\"summary\").path}."

      prompt = <<-EOT
        Slice Key: ${slice.name}

        ${slice.prompt}
      EOT

      artifacts = {
        summary = {
          type        = "file"
          path        = "summary.md"
          description = "Implementation summary, modified files, and verification results."
          required    = true
          non_empty   = true
        }
      }

      qc = {
        harness          = harness.agy
        model_provider   = null
        model            = var.qc_model
        max_qc_rounds    = 3

        gatekeepers = [{
          name                   = "go_quality"
          command                = ["go", "run", "./scripts/check-go-quality.go"]
          working_dir            = "."
          timeout                = "10m"
          expect_exit_code       = 0
          require_clean_worktree = true
        }]

        criteria = {
          spec_and_contracts = "Verify production code satisfies AGENTS.md, the active feature spec, and frozen contracts; only real engineering defects are blockers."
          tdd_and_tests      = "Verify tests cover every required behavior and failure path without skipped assertions or mocked-away invariants."
          code_quality_scope = "Verify clean, minimal, idiomatic code with no out-of-scope edits and a factually accurate summary artifact."
        }
      }
    }
  ]
}

preserve "integration_branch" {
  upstream = serialized_worker.implement_slices
}
```

### `variables.sofa.hcl`（交付开关）

四个开关全部为 `bool`、默认 `false`；规划审批开关用于在「规划 → 实现」之间挂载 `trap.human.approve_plan`（其完整声明见该文件，此处不重复拼写变量名）。

```hcl
variable "review_before_pr" {
  type        = bool
  description = "Mount `trap.human.review_code` after each slice's QC pass so a human reviews the code before its pull request is opened or updated."
  default     = false
}

variable "enable_pr_delivery" {
  type        = bool
  description = "Deliver each slice through `action.github_pr.upsert_pr` + `trap.github_pr.wait_merged` instead of chaining locally. When false, slices chain locally and `preserve.integration_branch` keeps the final branch."
  default     = false
}

variable "review_pr" {
  type        = bool
  description = "Mount `trap.human.review_pr` after the pull request is opened or updated and before waiting for merge. Only meaningful when `enable_pr_delivery = true`."
  default     = false
}
```

### `outputs.sofa.hcl`

```hcl
output "final_commit_sha" {
  description = "Final Git commit SHA produced by the last implemented slice."
  value       = serialized_worker.implement_slices.commit_sha
}

output "final_branch" {
  description = "Managed Git branch containing the final implemented slice."
  value       = serialized_worker.implement_slices.work_branch
}
```

安装与运行命令请参阅 [`examples/copilot-agy-self-host/README.md`](./examples/copilot-agy-self-host/README.md)。更多官方示例与模式见 [`examples/README.md`](./examples/README.md)。

## 生产级工作流最佳实践

在多轮真实自举实践中，以下编排模式显著提升了交付质量、收敛速度与成本效率（完整可运行示例见 [`examples/two-worker-test-first`](./examples/two-worker-test-first) 与 [`examples/README.md`](./examples/README.md)）：

- **双 Worker 测试先行（Two-Worker Test-First：`*_tests` → `*_impl`）**：将复杂切片或缺陷修复拆为两个串行 Worker。前置 `*_tests` 使用更强推理能力的 QC 模型，按边界值、等价类、数据流、探索性四法把需求或复现条件写成具体测试，并以 `t.Skip("pending implementation in next worker")` 标记待实现用例；后置 `*_impl` 使用快速工作模型移除 `t.Skip` 并完成实现，同时由 QC 禁止删减或弱化前置断言。
- **两阶段质检、回归测试提示与 `revise_triage`**：QC 首轮进行一次性全面审查，对每个阻塞项要求给出可执行的 `repro_snippet`、`repair_hint` 与具体回归测试用例；第二轮起仅聚焦修复项与新引入回归，并结合无状态 `revise_triage` 过滤吹毛求疵的返工死循环。
- **契约先行（Contract-First）**：针对跨层或存在串行依赖的任务，先用薄切片冻结公共接口、共享 DTO 与错误码，并跑通基于 Mock 的跨层调用链冒烟测试，再扇出并行实现 Worker。
- **增量门禁（Incremental Gatekeepers）**：不触及 `contracts/actors/**` 与 `verification/tla/**` 的切片在门禁中跳过重复 TLC 校验，并将 `go test` / lint 收缩至变更包及其反向依赖闭包，仅在形式化或最终验收切片运行完整门禁。

## 可观测与追溯

数据按 Run、节点、Session 和执行轮次组织，并按日志级别记录输入、模型响应、工具调用、命令执行、测试输出和状态变化。日记、人工决策和发布记录也是正式数据。

最终应能追溯每份软件基于什么需求、由哪些节点完成、经过哪些验证、人类作出了哪些决定，以及执行从哪个检查点恢复。
