# 阶段九（Stage 9）开发总纲：`serialized_worker` 串行递进基线与逐片 PR 自举闭环

> **面向开发与 QC Agent 的强制阅读说明**：
> 阶段九包含 **2 个按序递进的单职责微切片（`054`–`055`）**，所有设计分支已通过 `/grill-me` 冻结。在为任一切片执行 `/speckit-specify`、`/speckit-plan`、`/speckit-tasks` 或编写代码之前，**必须完整阅读本总纲及对应编号的分片蓝图**，严格按文档给定的包路径、接口签名、安全不变量与 Red → Green TDD 用例落地，**严禁自行发明替代架构或合并多个分片**。

---

## 1. `/grill-me` 冻结的 4 条核心设计契约

1. **单数块名 `serialized_worker "<name>"` 与 `workers = list(object)` 统一**：
   - 与并行块 `dynamic_worker` 保持单数命名对称，顶层仅声明必填 `upstream`（第 0 片的初始代码起点）与必填 `workers`（`list(object)` / `tuple`，天然配合 HCL `[for s in ... : { ... }]` 按数组下标顺序展开）；
   - 元素对象 1:1 复用 `047` 的 `DecodeWorkerObject`（含 `sandbox`、`harness`、`model_provider` 的 `0 / 1 / >=2` 单例继承、`artifacts`、`imports`、`qc`、`fallbacks`、`after = [...]` 等），但**严禁在元素内单独声明 `upstream`**（因每一片的起点严格由串行递进链路决定，元素内出现 `upstream` 立即报错）。
2. **严格串行递进基线（Rolling Baseline）与 `after` 无缝交接**：
   - 展开出的切片按数组下标 `0, 1, ..., N-1` 严格单并发串行推进：只有当第 `i` 片的主会话、`qc` 以及其挂载的全部 `after = [...]` 步骤（如人工审查 `trap` → 建/更 PR `action` → 等 PR 合并 `trap`）均进入 `SUCCEEDED` 后，才求值并派发第 `i+1` 片；
   - 第 `0` 片以顶层 `serialized_worker.upstream` 为起点；第 `i+1` 片**自动以第 `i` 片最终发布的 `(RepoURL, WorkBranch, CommitSHA)` 为起点**：
     - 若第 `i` 片的 `after` 未改写提交（如无 `after` 或仅含人工审批/通知），第 `i+1` 片直接基于第 `i` 片产出的代码分支继续开发；
     - 若第 `i` 片的 `after` 包含 `trap "github_pr"` 等到 PR 合并进 `main`，因第 `i` 片最终 `(WorkBranch, CommitSHA)` 已自动更新为 `(base_branch, merge_commit_sha)`，第 `i+1` 片无需任何额外字段即自动从最新 `main` 合并提交切出！
3. **`serialized_worker` 自身即是一等公民 `UpstreamRef`**：
   - `serialized_worker.<name>.Value()` 同时暴露 `{ address, kind = "serialized_worker", name, url, work_branch, commit_sha, workers, work_branches }`：
     - 非空列表完成后，顶层 `(work_branch, commit_sha)` 取最后一片（`N-1`）的最终产出；
     - 空列表 `workers = []` 时，节点立即 `SUCCEEDED` 并原样透传初始 `upstream` 的 `(url, ref, commit_sha)`；
     - 因此下游 `worker`、`merge`、`preserve` 或 `output` 可直接写 `upstream = serialized_worker.<name>`。
4. **自举示例 `examples/copilot-agy-self-host` 全链路升级**：
   - 将 `submit_slice_plan` 输出升级为有序列表 `slices = list(object({ name = string, prompt = string }))`（彻底摆脱手凑字典序前缀），并将实现阶段切换至 `serialized_worker` + 可配置 `after` 链（兼顾本地纯分支串行演练与 GitHub 逐片自动提 PR 等合并生产模式）。

---

## 2. 阶段九微切片索引（`054`–`055`）

| 编号 | 设计文档 | 核心交付物 | 前置依赖 |
| :--- | :--- | :--- | :--- |
| **054** | [054-serialized-worker-schema-and-rolling-runtime.md](./054-serialized-worker-schema-and-rolling-runtime.md) | `serialized_worker` HCL 解码与 `.sofaplan` 导出、`RunActor` 逐项递进基线调度、空列表透传、跨节点返工级联与一等 `UpstreamRef` 支持 | Stage 6–8（`045`–`053`） |
| **055** | [055-self-host-pr-pipeline-and-contract-closure.md](./055-self-host-pr-pipeline-and-contract-closure.md) | 升级 `examples/copilot-agy-self-host` 为 `serialized_worker` + `action` + `trap` 逐片 PR 交付流，完成全套契约文档闭环校验 | `054` |
