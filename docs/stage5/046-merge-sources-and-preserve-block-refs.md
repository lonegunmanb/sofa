# 分片 046：`merge.sources` 与 `preserve` 支持代码产出块直传

## 1. 目标与边界

1. 升级 `internal/merge/spec` 中的 `sources` 字段契约：彻底废除传入 `.work_branch` / `.work_branches` 裸字符串列表的旧写法，统一改为**直接传入候选代码产出块**——既支持直接写 `sources = dynamic_worker.<name>`，也支持写列表/元组 `sources = [worker.a, worker.b, merge.sub, dynamic_worker.extra]`（或 `worker.<name>` 的 `for_each` 映射 `values(worker.matrix)`）。
2. 升级 `internal/source` 中的 `preserve` 块契约：在保留现有 `url` + `branch = "<branch_name>"` 字符串写法（用于显式保护 `source` 主干分支）的基础上，新增可选 `upstream` 属性（与 `branch` 互斥），支持 `preserve "keep" { upstream = worker.implement }` 自动提取仓库 `url` 与受管分支名。
3. 同步更新 `internal/planner/defaults.go`、`internal/planner/export.go`、`internal/applyeval` 与 `internal/actor/run` 中的流式候选分支提取及 `preserve` 求值逻辑，并更新 `docs/hcl-contract.md` 与 `examples/copilot-agy-self-host/main.sofa.hcl`。

**前置依赖**：`045`（`UpstreamRef` 与块级 `"url"` 属性已就位）。

---

## 2. 涉及包与文件清单

- `internal/merge/spec/{schema.go,schema_test.go}`
- `internal/source/{schema.go,preserve_test.go}`
- `internal/planner/{defaults.go,defaults_test.go,export.go,export_test.go,dynamic_worker_merge_test.go,preserve_test.go}`
- `internal/applyeval/{eval.go,eval_test.go}`
- `internal/actor/run/{run_actor.go,run_actor_test.go,run_test.go}`
- `docs/hcl-contract.md`、`examples/copilot-agy-self-host/main.sofa.hcl`

---

## 3. 实现细则与防坑约束

1. **`merge.sources` 块直传校验规则（`internal/merge/spec/schema.go`）**：
   - 拒绝 `null`、空静态列表 `[]`、裸字符串及字符串列表（例如旧写法 `[worker.a.work_branch]` 或 `dynamic_worker.x.work_branches` 必须在 Plan 期明确报错：`merge %q sources must reference worker, dynamic_worker, or merge blocks directly, not branch strings`）；
   - 允许的静态/半未知类型：
     - 单个 `dynamic_worker` 块对象（`kind == "dynamic_worker"`，含空展开场景——运行期 `0` 个实例时 `merge` 按既定规则以 `BaseSHA` 立即成功收敛）；
     - 非空 `list` / `tuple`：每个元素必须是 `worker` 块对象、`merge` 块对象、`dynamic_worker` 块对象、`dynamic_worker` 单实例对象，或 Apply 期未知的 `cty.DynamicPseudoType`（如 `values(worker.matrix)` / `concat(...)` / `module` 输出）；
   - 仓库一致性校验：若 `merge.upstream` 与 `merge.sources` 中已知元素的 `.url` 指向不同 Git 仓库，立即在 Plan 期报错 `merge %q references multiple distinct source repositories`。
2. **`RunActor` 流式合并对块直传的兼容（`internal/actor/run/run_actor.go`）**：
   - `areMergeBaseDepsSucceeded` 与 `collectMergeCandidateSources` 保持流式入队特性不变：通过 `sources_expr` 提取被引用的 `worker` / `dynamic_worker` 节点地址后，`merge` 在 `upstream` 就绪后立即初始化目标分支，任一候选 `worker`（或 `dynamic_worker` 子实例）进入 `SUCCEEDED` 即刻流式入队 `MergeActor`，无需等全部并行兄弟跑完；
   - `EvalMergeBase`（`internal/applyeval/eval.go`）在所有 `sources` 元素已完成时，按声明顺序展开出扁平化的有序候选分支列表 `ExpectedSources`（遇到 `dynamic_worker` 对象时按其固化的 `Keys` 顺序展开对应实例的 `work_branch`）。
3. **`preserve` 块的 `upstream` 简写规则（`internal/source/schema.go` & `internal/planner/defaults.go`）**：
   - `preserve` 必须且只能声明 `branch` 或 `upstream` **二者之一**（同时声明报 `preserve %q cannot set both branch and upstream`，均未声明报必填错误）；
   - 当声明 `upstream = <expr>` 时：
     - 允许传入 `worker` 或 `merge`（及后续 Stage 9 `serialized_worker`）块对象，拒绝 `source` 块（源分支本身已受保护，无需通过 `upstream` 重复声明）与 `{ source, ref }` 兜底字面量；
     - 若未显式写 `url`，`applyModuleDefaults` 不强行注入 Root 单例 `source.url`，而是优先从 `upstream` 对象的 `.url` 提取（多 `source` 模块下写 `preserve "out" { upstream = worker.api }` 无需重复写 `url`！若显式写了 `url` 则校验与 `upstream.url` 一致）。

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/merge/spec/schema_test.go`**：
  - `sources = dynamic_worker.impl`、`sources = [worker.a, worker.b]`、`sources = [worker.a, dynamic_worker.impl, merge.pre]` 全部通过 Plan 校验；
  - 旧写法 `sources = dynamic_worker.impl.work_branches` 与 `sources = [worker.a.work_branch]`、空列表 `sources = []`、跨仓库混排均精确报错。
- **`internal/source/preserve_test.go` & `internal/planner/preserve_test.go`**：
  - `preserve "keep" { upstream = worker.impl }` 在单 `source` 与多 `source` 配置下均自动提取正确的 `(url, work_branch)`；
  - `preserve "main" { branch = "main" }` 继续正常工作并满足 `merge.target_branch = "main"` 的保护校验；同时写 `branch` 与 `upstream` 报错。
- **`internal/actor/run/run_actor_test.go`**：
  - `sources = dynamic_worker.impl` 在第 1 个子实例完成、第 2 个仍在运行时即触发流式 `EnqueueCandidate`，并在空 `dynamic_worker` 时零候选成功结束。
