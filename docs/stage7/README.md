# 阶段七（Stage 7）开发总纲：Terraform 风格可扩展 `action` 块与 `after = [...]` 生命周期动作链

> **面向开发与 QC Agent 的强制阅读说明**：
> 阶段七包含 **3 个按序递进的单职责微切片（`048`–`050`）**，所有设计分支已通过 `/grill-me` 冻结。在为任一切片执行 `/speckit-specify`、`/speckit-plan`、`/speckit-tasks` 或编写代码之前，**必须完整阅读本总纲及对应编号的分片蓝图**，严格按文档给定的包路径、接口签名、安全不变量与 Red → Green TDD 用例落地，**严禁自行发明替代架构或合并多个分片**。

---

## 1. `/grill-me` 冻结的 6 条核心设计契约

1. **借鉴 Terraform 1.14 的双标签纯声明式 `action "<type>" "<name>"`**：
   - 顶层 `action` 块直接复用 `golden` 原生双标签注册机制（`BlockType() == "action"`、`Type() == "<type>"`、`AddressLength() == 3`，规范地址为 `action.<type>.<name>`）；
   - **纯声明、按需挂载触发**：顶层声明 `action` 不会在 Run 中作为独立节点自行执行，**仅在被 `worker`（含单 `worker`、`dynamic_worker` 元素及后续 `serialized_worker` 元素）或 `merge` 的 `after = [...]` 列表引用时，在该实例主流程完成后按数组顺序依次触发执行**；不设冗余 `enabled = bool` 字段，条件启停直接由 HCL 列表表达式（如 `var.push_pr ? [action.github_pr.open] : []`）控制。
2. **`config {}` 参数隔离与可扩展注册表**：
   - 外层仅放系统级元属性：`timeout`（可选时长）、`retry {}`（可选重试策略）、`env_refs`（可选宿主机密钥映射），以及 `action "tool"` 专属的 `tool` 与 `sandbox`；
   - 具体动作的业务参数统一置于必填（或无参时可空）嵌套块 **`config { ... }`** 中，彻底杜绝自定义工具字段与系统元字段重名冲突；
   - 通过统一的 `ActionTypeDescriptor` 注册表管理动作类型，新增内置类型无需改动 `planner` 或 `RunActor` 骨架。
3. **`caller` 上下文符号与同链返回值传递**：
   - 在 `action`（及后续 Stage 8 `trap`）的表达式作用域内，注入只读符号 **`caller`** 代表触发本次执行的宿主节点实例（暴露 `caller.name`、`caller.kind`、`caller.url`、`caller.work_branch`、`caller.commit_sha`、`caller.result`、`caller.artifact.<name>`，以及 `caller` 自身作为合法 `UpstreamRef`）；
   - 在同一个 `after = [step_0, step_1, ...]` 列表中，靠后的步骤可直接引用排在它前面的 `action.<type>.<name>.<output_field>`（自动解析为本次 `caller` 执行链中刚产出的强类型实例值；若引用未出现在当前 `after` 前序位置的 `action` 输出则在 Plan 期报错）。
4. **自定义工具动作 `action "tool"` 的 `sandbox` 安全边界**：
   - `action "tool" "<name>"` 绑定 `tool = go_tool.<x>.id` 或 `external_tool.<x>.id`，在 Plan 期静态继承工具的输入类型校验 `config {}` 并将工具输出类型暴露为 `action.tool.<name>.result.<field>`；
   - **严格遵循 `0 / 1 / >=2` `sandbox` 规则**：模块仅声明 `1` 个 `sandbox` 时可省略自动绑定，`0` 个报错，`>=2` 个强制显式写 `sandbox = sandbox.<name>`；`--dev` 下 `runtime == "host"` 由宿主引擎直跑，分布式容器 `runtime` 下在一次性隔离容器中执行（零 LLM 会话，仅注入显式声明的 `env_refs`），彻底封堵分布式节点宿主机裸跑任意脚本的越权风险。
5. **首批内置宿主动作 `git_push` 与 `github_pr`**：
   - 内置动作作为可信编译期 Go 实现，由 `sofa-worker` 进程直接执行（安全消费 `ConfigActor` 解析的 `source.token_ref` / `ssh_key_ref` 或 `env_refs`，无需启动容器）；
   - `action "github_pr"` 支持 `from = caller`、`into = source.repo` 块直传：默认使用 `caller.work_branch` 提 PR，也支持可选 `head_branch = "feat/${caller.name}"` 推送干净分支名；返工重跑同一分支时**幂等更新已存在的 OPEN 态 PR**（绝不重复建新 PR），并自动保护打开态 PR 分支不被 Run 结束清理误删；对外暴露 `.pr_number`、`.pr_url`、`.head_branch`、`.base_branch`、`.head_sha`。
6. **`after` 产出新提交时自动更新节点最终 `upstream`**：
   - 若 `after = [...]` 中的步骤产出了更新后的 `Upstream` 快照，所属 `worker` / `merge` 最终对外发布的 `(WorkBranch, CommitSHA)` 自动以最后一个产出代码快照的步骤为准（无代码变更动作时保持原节点产出不变），为下游节点与 Stage 9 `serialized_worker` 提供零配置无缝交接。

---

## 2. 阶段七微切片索引（`048`–`050`）

| 编号 | 设计文档 | 核心交付物 | 前置依赖 |
| :--- | :--- | :--- | :--- |
| **048** | [048-two-label-addressing-and-action-schema.md](./048-two-label-addressing-and-action-schema.md) | 全链路三段式地址（`<kind>.<type>.<name>`）打通、`action` 注册表与 `config {}` / `caller` Plan 校验、`worker` 与 `merge` 的 `after = [...]` 语法校验 | Stage 6（`045`–`047`） |
| **049** | [049-action-runtime-tool-and-git-github-builtins.md](./049-action-runtime-tool-and-git-github-builtins.md) | `sofa-worker` 侧 `ActionExecutor`、`action "tool"` 一次性沙箱/宿主执行器、内置 `git_push` 与幂等 `github_pr` 实现 | `048` |
| **050** | [050-after-action-chain-in-worker-and-merge.md](./050-after-action-chain-in-worker-and-merge.md) | `RunActor` / `NodeActor` / `WorkerDaemon` 执行 `worker` 与 `merge` 的 `after = [...]` 顺序动作链、同链输出注入、Epoch 隔离与状态可观测 | `048`, `049` |
