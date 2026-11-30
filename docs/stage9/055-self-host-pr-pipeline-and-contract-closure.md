# 分片 055：升级 `examples/copilot-agy-self-host` 为逐片 PR 自动交付流与全局契约收口

## 1. 目标与边界

1. 升级仓库自举工作流 `examples/copilot-agy-self-host/`：
   - 将 `go_tool "submit_slice_plan"` 的输入/输出结构由无序 `map[string]string` 升级为保序切片数组 `Slices []SlicePlan`（`{ name, prompt }`），校验非空与 `name` 唯一性，彻底告别手凑字典序前缀；
   - 将核心编排切换为 `worker "plan_slices"`（可选挂载 `trap.human.approve_plan`）→ `serialized_worker "implement_slices"`，并在 `after` 链中完整编排 **`trap.human.review_code` → `action.github_pr.upsert_pr` → `trap.human.review_pr` → `trap.github_pr.wait_merged`**（支持通过布尔变量 `enable_pr_delivery`、`review_before_pr`、`review_pr`、`plan_human_approval` 按需组合本地串行模式或全自动 GitHub PR 逐片合并模式）。
2. 新增端到端自举流水线编排测试，验证「规划 2 片 → 第 1 片编码 → 人工审代码 → 创建 PR #1 → 等 PR #1 CI 失败自动打回修好并更新同一 PR #1 → PR #1 合并 → 第 2 片自动基于 PR #1 的 `merge_commit_sha` 开发并合并 PR #2 → 输出最终 `commit_sha`」全闭环。
3. 全面校对并收口 `docs/hcl-contract.md`、`docs/architecture-contract.md`、`README.md` 与 `readme-en.md`，确保全仓不存在任何残留的 `based_source`、`dynamic "worker"`、`serial = bool` 或 `human_approval` 文档示例。

**前置依赖**：`054`。

---

## 2. 涉及包与文件清单

- `examples/copilot-agy-self-host/{main.sofa.hcl,variables.sofa.hcl,outputs.sofa.hcl,README.md}`
- `internal/planner/self_host_example_test.go`（校验自举目录在默认开关与全开 PR 门禁开关下均通过 `sofa plan` 打包）
- `internal/actor/run/self_host_pipeline_test.go`（端到端双切片 PR 递进与打回返工演练）
- `docs/hcl-contract.md`、`docs/architecture-contract.md`、`README.md`、`readme-en.md`

---

## 3. 实现细则与防坑约束

1. **`examples/copilot-agy-self-host` 变量与模式设计**：
   - 在 `variables.sofa.hcl` 中定义清晰的布尔控制开关（全部带安全默认值，保证离线本地仓库无需 GitHub Token 也能开箱跑通纯本地串行交付）：
     - `plan_human_approval`（`bool`，默认 `false`）：规划完成后是否挂载 `trap.human.approve_plan`；
     - `review_before_pr`（`bool`，默认 `false`）：每片过完 QC 后是否先挂载 `trap.human.review_code`；
     - `enable_pr_delivery`（`bool`，默认 `false`）：是否启用 `action.github_pr.upsert_pr` + `trap.github_pr.wait_merged` 逐片 PR 合并流（为 `true` 时无须下游 `merge` 块，每片直接合入目标分支并将 `merge_commit_sha` 传给下一片；为 `false` 时每片直接基于上一片分支递进开发，最终由 `preserve` 保留成品分支）；
     - `review_pr`（`bool`，默认 `false`）：建好 PR 后进入等待合并前是否挂载 `trap.human.review_pr`。
   - 用 HCL 原生 `concat(...)` 组装 `local.slice_after_steps`，零冗余字段：
     ```hcl
     locals {
       slice_after_steps = concat(
         var.review_before_pr ? [trap.human.review_code] : [],
         var.enable_pr_delivery ? [action.github_pr.upsert_pr] : [],
         var.enable_pr_delivery && var.review_pr ? [trap.human.review_pr] : [],
         var.enable_pr_delivery ? [trap.github_pr.wait_merged] : [],
       )
     }
     ```
2. **输出与文档一致性门禁**：
   - 新增或更新 `outputs.sofa.hcl`，暴露 `final_commit_sha = serialized_worker.implement_slices.commit_sha` 与 `final_branch = serialized_worker.implement_slices.work_branch`；
   - 全仓文档扫描确认 `based_source`、`human_approval`、`dynamic "worker"` 在 `docs/hcl-contract.md` 与 `README.md` / `readme-en.md` 中清零（历史 `docs/stage1`～`docs/stage5` 与 `specs/001`～`044` 归档记录保持原样不篡改）。

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/planner/self_host_example_test.go`**：
  - 对真实 `examples/copilot-agy-self-host` 目录分别在 `enable_pr_delivery = false` 与 `enable_pr_delivery = true, plan_human_approval = true, review_before_pr = true, review_pr = true` 两组变量下执行完整 `sofa plan` 归档构建，断言零错误且生成的 `NodeSpec` 集合准确包含全部顶层 `trap`、`action`、`worker` 与 `serialized_worker`。
- **`internal/actor/run/self_host_pipeline_test.go`**：
  - 使用模拟 `WorkerDispatcher` + 内存 `httptest.Server` GitHub API + 本地裸 Git 仓跑通 2 个切片的完整 PR 递进闭环（含第 1 片 CI 挂掉触发 `rework` → 原分支重跑 → `PATCH` 更新同一 PR → 合并后第 2 片精确从 PR #1 的 `merge_commit_sha` 启动 → 全流程 `RunStatusSucceeded`）。
