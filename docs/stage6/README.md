# 阶段六（Stage 6）开发总纲：`upstream` 块直传模型与 `dynamic_worker` 列表化重构

> **面向开发与 QC Agent 的强制阅读说明**：
> 阶段六包含 **3 个按序递进的单职责微切片（`045`–`047`）**，所有设计分支已通过 `/grill-me` 冻结。在为任一切片执行 `/speckit-specify`、`/speckit-plan`、`/speckit-tasks` 或编写代码之前，**必须完整阅读本总纲及对应编号的分片蓝图**，严格按文档给定的包路径、接口签名、安全不变量与 Red → Green TDD 用例落地，**严禁自行发明替代架构、保留已废弃旧语法兼容层或合并多个分片**。

---

## 1. `/grill-me` 冻结的 5 条核心设计契约

1. **彻底移除 `based_source`，统一为 `upstream` 块直传（零历史包袱）**：
   - 从 `worker` 与 `merge` 中**彻底删除 `based_source` 字段**（出现即按未知属性在 Plan 期报错，不保留兼容别名）；全仓实现、测试、文档与 `examples/` 同步迁移。
   - 凡需要代码起点的块统一声明必填 `upstream`：
     - **常规块引用**：直接传入产出代码的块对象（`source.<name>`、`worker.<name>`、`worker.<name>[<key>]`、`dynamic_worker.<name>.workers[<key>]`、`merge.<name>`，或透传上述对象的 `module.<name>.<output>`）；所有产出代码的块在 `Value()` 中统一暴露 `url`、`branch`（或 `work_branch`）与 `commit_sha`。
     - **显式分支/Tag 兜底对象**：当需指向未单独声明 `source` 的远端分支或 Tag 时，支持传入 `{ source = source.<name>, ref = "<branch_or_tag>" }`（`source` 必须引用合法 `source` 块，`ref` 须通过 Git 引用名校验）。
2. **`merge.sources` 与 `preserve` 同步支持块直传**：
   - `merge.sources` 不再接受 `.work_branch` / `.work_branches` 裸字符串列表，统一改为直接传入候选块：支持块列表（如 `sources = [worker.a, worker.b]`，元素可混排 `worker`、`merge` 或 `dynamic_worker`）或直接传入单个 `dynamic_worker.<name>`。
   - `preserve` 保留 `url` + `branch = "<branch_name>"` 字符串写法（用于保护 `main` 等源分支以配合 `merge.target_branch`），同时新增互斥的 `upstream = <worker_or_merge_block>` 简写（自动提取仓库 `url` 与目标分支）。
3. **`dynamic_worker` 改为 `workers = list(object)`，彻底消除 `dynamic "worker"` 特例**：
   - 保留单数块名 `dynamic_worker "<name>"`，**彻底删除嵌套 `dynamic "worker" {}` 块与易混淆的 `serial = bool` 字段**，同步移除 `AGENTS.md` 第 5 节中唯一的自定义 `dynamic` 例外条款。
   - 新增必填属性 `workers`（类型为 `list(object)` / `tuple`，天然支持 HCL 原生 `[for s in ... : { ... }]` 推导式）：
     - Plan 期当上游集合含 `cty.UnknownVal` 时，`[for ...]` 求值为 `cty.DynamicVal` 合法通过；Plan 期静态已知时立即校验每个元素结构；
     - Apply 期严格按数组下标 `0, 1, 2...` 顺序固化实例键列表 `DynamicKeys`（取每个元素的必填唯一安全标识符 `name`），彻底杜绝 Map 字典序导致 `"10"` 排在 `"2"` 前面的乱序缺陷；`parallelism` 并发槽位门禁保持不变。
4. **Worker 对象元素结构与 Root 单例自动继承**：
   - `workers = [...]` 内每个对象元素表达完整单 `worker` 配置（该对象 Schema 将在 Stage 9 `serialized_worker` 中 1:1 复用）：
     - 必填：`name`（同块内唯一安全标识符）、`upstream`（同契约 1）；
     - 可选运行环境：`sandbox`、`harness`、`model_provider` 均可省略或设为 `null`，**严格遵循与顶层 `worker` 一致的 Root Module `0 / 1 / >=2` 单例自动推导规则**（例如 Root 有 2 个 `sandbox` 时元素内省略 `sandbox` 必须在校验期报错）；
     - 嵌套声明对象化：`artifacts = map(object)`、`imports = map(object)`、`qc = object`（含 `gatekeepers = list(object)` 与 `criteria = map(string)`）、`fallbacks = list(object)`、`retry = object`、`tool_uses = list(object)`。
5. **运行时提示词与产物路径无缝衔接**：
   - 由于元素内不再使用块级 `artifact("<name>").path` 函数，由 `041` 已落地的 `prompt_contract.go` 自动在 Work 与 QC 的 `SystemPrompt` 中注入所有已声明 `artifacts` 与 `imports` 的精确路径（容器模式 `/.sofa/{artifacts,imports}/...`，宿主模式 `.sofa/{artifacts,imports}/...`）。

---

## 2. 阶段六微切片索引（`045`–`047`）

| 编号 | 设计文档 | 核心交付物 | 前置依赖 |
| :--- | :--- | :--- | :--- |
| **045** | [045-upstream-replaces-based-source.md](./045-upstream-replaces-based-source.md) | 统一 `UpstreamRef` 解析、`worker` 与 `merge` 切换 `upstream` 并彻底删除 `based_source`、全仓测试与文档迁移 | Stage 5（`044`） |
| **046** | [046-merge-sources-and-preserve-block-refs.md](./046-merge-sources-and-preserve-block-refs.md) | `merge.sources` 改为直接接收 `worker` / `merge` / `dynamic_worker` 块引用、`preserve` 新增 `upstream` 块简写 | `045` |
| **047** | [047-dynamic-worker-list-schema-and-runtime.md](./047-dynamic-worker-list-schema-and-runtime.md) | `dynamic_worker` 切换为 `workers = list(object)`、移除 `dynamic "worker"` 与 `serial`、升级 `AGENTS.md` 与自举示例 | `045`, `046` |

---

## 3. 后续关联阶段路线图总览（Stage 7–9 预告）

本阶段完成后，后续三个阶段将在此地基上按序推进（各自在对应 `docs/stage<N>/` 目录逐篇细化）：

| 阶段 | 规划切片范围 | 核心能力边界 |
| :--- | :--- | :--- |
| **Stage 7** | `048`–`050` | 双标签三段式地址解析；Terraform 风格顶层声明式 `action "<type>" "<name>"`（`config {}` + `caller` 上下文）；`action "tool"`（遵循 `0/1/>=2` `sandbox` 绑定）与内置 `git_push` / `github_pr`；`worker` / `merge` 挂载 `after = [...]` 顺序执行链 |
| **Stage 8** | `051`–`053` | 顶层声明式 `trap "<type>" "<name>"`（平铺属性 + 零容器默认 `1m` 持久化轮询 + `rework` 打回链路）；内置 `human`、`timer`、`probe`、`github_pr`（默认等本轮全量 CI 结算、`checks_fail_fast` 开关、PR 未合并关闭弹人工干预卡片）；彻底删除 `human_approval` |
| **Stage 9** | `054`–`055` | 新增串行块 `serialized_worker "<name>"`（外层初始 `upstream` + `workers = list(object)` 逐项递进 + `after` 产出新提交自动推进下一片 `upstream`）；升级 `examples/copilot-agy-self-host/` 至逐片自动开 PR 等合并流水线 |
