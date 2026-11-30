# 分片 047：`dynamic_worker` 切换为 `workers = list(object)` 并移除 `dynamic "worker"` 与 `serial`

## 1. 目标与边界

1. 重构 `internal/worker/spec/dynamic.go`：保留单数块名 `dynamic_worker "<name>"`，**彻底删除嵌套 `dynamic "worker" {}` 块语法与 `serial = bool` 属性**，仅接受可选 `parallelism`（正整数）与必填 `workers`（`list(object)` / `tuple` 表达式，天然支持 HCL 原生 `[for s in ... : { ... }]`）。
2. 在 `internal/worker/spec` 中抽取出纯函数 `DecodeWorkerObject(val cty.Value, defaults InheritedWorkerDefaults, scope string) (NamedWorkerItem, error)`，支持对象化表达完整单 `worker` 配置（含可选/可空 `sandbox`、`harness`、`model_provider` 单例自动继承，以及对象化的 `artifacts`、`imports`、`qc`、`fallbacks`、`retry`、`tool_uses`），供本切片 `dynamic_worker` 与后续 Stage 9 `serialized_worker` 1:1 共用。
3. 升级 `.sofaplan` 技能目录扫描（`internal/plan/skills.go`）、计划导出（`internal/planner/export.go`）、Apply 期有序展开求值（`internal/applyeval`）与 `RunActor` 派发逻辑（`internal/actor/run`），按 `workers` 列表下标顺序固化实例键 `name`。
4. 移除 `AGENTS.md` 第 5 节中关于 `006` `dynamic "worker"` 的唯一特例说明，同步更新 `docs/hcl-contract.md` 与 `examples/copilot-agy-self-host/main.sofa.hcl`。

**前置依赖**：`045`, `046`。

---

## 2. 涉及包与文件清单

- `internal/worker/spec/{dynamic.go,object_decode.go,dynamic_test.go}`
- `internal/plan/{skills.go,plan_test.go}`
- `internal/planner/{config.go,defaults.go,worker_fallback.go,export.go,dynamic_worker_merge_test.go}`
- `internal/applyeval/{context.go,eval.go,eval_test.go}`
- `internal/actor/config/{plan_refs.go,config_test.go}`
- `internal/actor/run/{run_actor.go,dynamic_parallelism_internal_test.go,run_actor_test.go}`
- `AGENTS.md`、`docs/hcl-contract.md`、`examples/copilot-agy-self-host/main.sofa.hcl`

---

## 3. 实现细则与防坑约束

1. **`dynamic_worker` 顶层 Schema 与 Plan 期双态校验（`internal/worker/spec/dynamic.go`）**：
   - 允许属性仅限 `parallelism`、`workers` 及 `golden.MetaAttributeNames`（`for_each`、`depends_on`）；嵌套块仅允许 `golden.MetaNestedBlockNames` 中的 `precondition`（声明 `dynamic "worker"` 或 `serial` 立即报错）。
   - `workers` 求值规则：
     - 拒绝 `null`、原始类型、`map` / `set`（报错提示使用列表 `[...]` 或 `[for ... : { ... }]`）；
     - **当 `workers` 为已知列表/元组（或部分属性未知的静态元组）时**：在 Plan 期立即逐项调用 `DecodeWorkerObject` 校验字段合法性、`name` 非空且块内不重名、工具/MCP ID 存在性、`fallback` 祖先合法性及 `skill_directories` 归档重写；
     - **当 `workers` 因遍历上游未知输出而求值为 `cty.DynamicVal`（`!val.IsKnown()`）时**：保留原始 `WorkersExpr` 字符串存入计划配置，同时在 `Init` / `Plan` 期对 `workers` 表达式 AST 中静态可见的引用（如 `sandbox.go_dev`、`harness.copilot`、`go_tool.*.id`、`worker.tasks` fallback 目标及字面量 `skill_directories`）完成依赖边构建与预校验；若当前模块存在唯一默认 `sandbox` / `harness` / `model_provider`，在 `applyModuleDefaults` 中自动为 `dynamic_worker` 注入隐式依赖边，确保 Apply 期单例对象一定就绪。
2. **`DecodeWorkerObject` 对象字段映射规范（`internal/worker/spec/object_decode.go`）**：
   - 必填字段：`name`（通过 `validateSafeLabel` 校验的非空安全键，同块内重复立即报错）、`upstream`（走 `045` `ParseUpstreamValue`；注：Stage 9 `serialized_worker` 调用时置 `AllowOmitUpstream = true` 并禁止元素自设 `upstream`）；
   - 可选环境字段（省略或显式传 `null`）：
     - `sandbox`：省略/`null` 时取模块唯一默认 `sandbox`（`0` 个或 `>=2` 个时立即报错）；
     - `harness`：省略/`null` 时取模块唯一默认 `harness`（`0` 个或 `>=2` 个时立即报错）；
     - `model_provider`：省略时取模块唯一默认 `model_provider`（`>=2` 个报错，`0` 个留空）；**显式写 `model_provider = null` 豁免继承**（与顶层 `worker` 行为完全一致）；
   - 其余可选字段与顶层 `worker` 1:1 对齐：`model`、`profile`、`reasoning_effort`、`system_prompt`、`prompt`、`writable_paths`、`human_approval`（暂保留至 Stage 8 `053` 统一移除）、`checkpoint_every_rounds`、`permission`、`max_protocol_attempts`、`timeout`、`tool_ids`、`mcp_tool_ids`、`mcp_resource_ids`、`terminate_tool_id`、`tool_call_quota`、`allowed_tools`、`disallowed_tools`、`skill_directories`、`skills`、`disabled_skills`；
   - 结构化子对象字段（拒绝未知键）：
     - `artifacts = map(object({ type, path, description?, required?, non_empty? }))`；
     - `imports = map(object({ sources, desc?, path? }))`；
     - `qc = object({ sandbox?, harness?, model_provider?, model?, profile?, reasoning_effort?, max_qc_rounds?, max_gatekeeper_reworks?, gatekeepers = optional(list(object({ name, command, working_dir?, timeout?, expect_exit_code?, require_clean_worktree? }))), criteria = optional(map(string)) })`（至少含 1 个 `gatekeepers` 或非空 `criteria`）；
     - `fallbacks = list(object({ name, on, target, max_reworks?, artifacts? }))`；
     - `retry = object({ lifecycle_retries?, model_call_retries?, interval_seconds?, max_interval_seconds?, error_message_regex? })`；
     - `tool_uses = list(object({ name, tool_id, terminate?, input? }))`。
3. **Apply 期精确保序展开（`internal/applyeval` & `internal/actor/run`）**：
   - `EvalDynamicWorkerList(evalCtx, node, inheritedDefaults)` 求值 `workers_expr` 得到有序切片 `[]NamedWorkerItem`：空列表 `[]` 返回 `0` 项并立即标记 `SUCCEEDED`；非空列表**严格按数组下标 `0..N-1` 顺序**提取 `DynamicKeys = [item0.Name, item1.Name, ...]`，派发队列按该精确列表顺序（而非字母序！）依次补位执行。
   - `dynamic_worker.<name>.Value()` 暴露 `{ address, kind = "dynamic_worker", name, workers = map(worker_value), work_branches = list(string) }`（供自身被下游 `merge` 直接消费）。

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/worker/spec/dynamic_test.go`**：
  - 静态列表 `workers = [{ name = "slice-2", ... }, { name = "slice-10", ... }]` 与含未知输入的 `[for s in local.slices : { ... }]` 均通过 Plan；
  - 单 `sandbox`/`harness`/`model_provider` 模块中省略这三个字段自动继承，双 `sandbox` 模块中省略 `sandbox` 报错，显式 `model_provider = null` 豁免继承；
  - 声明旧语法 `dynamic "worker" {}`、`serial = true`、未知对象属性、空 `name`、重名 `name`、非法 `qc` 均精确报错。
- **`internal/applyeval/eval_test.go` & `internal/actor/run/run_actor_test.go`**：
  - 验证 `["2-second", "10-tenth"]` 在 `parallelism = 1` 下严格先派发 `"2-second"` 再派发 `"10-tenth"`（不再按字典序先跑 `"10-tenth"`）；空列表 `[]` 零实例直接 `SUCCEEDED`。
- **自举示例验证**：`examples/copilot-agy-self-host` 在 `sofa plan` 下零错误通过。
