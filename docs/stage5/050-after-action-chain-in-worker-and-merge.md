# 分片 050：`worker` 与 `merge` 的 `after = [...]` 顺序动作链编排、同链传值与状态可观测

## 1. 目标与边界

1. 在 `RunActor` 与 `applyeval` 中实现通用后置步骤链（`AfterChain`）状态机：当 `worker`（含顶层 `worker` 与 `dynamic_worker` 实例）或 `merge` 完成自身主任务、且在向后游正式发布 `SUCCEEDED` 之前，按 `after = [step_0, step_1, ...]` 数组下标严格串行执行每一步（本分片先接入 `action`，同时预留好下一步游标结构供 Stage 8 `trap` 直接挂载）。
2. 实现运行期动态 `caller` 与同链前序输出注入：求值 `after[i]` 时自动构造真实 `caller` 对象，并将同一实例 `after[0..i-1]` 已完成的 `action.<type>.<name>` 输出值覆盖注入局部 `hcl.EvalContext`。
3. 保证分布式幂等、Epoch 防脑裂、手动暂停（`PauseRun`）协同及节点详情 API（`GET /api/v1/runs/{run_id}/nodes/{node_id}`）的后置步骤轨迹展示。

**前置依赖**：`048`, `049`。

---

## 2. 涉及包与文件清单

- `internal/applyeval/{after.go,after_test.go}`（新增：求值 `after` 列表与单步 `action` 配置）
- `internal/actor/run/{types.go,run_actor.go,after_chain.go,run_actor_test.go,run_integration_test.go}`
- `internal/actor/node/{types.go,actor.go}`
- `internal/server/{handlers.go,server_test.go}`（节点详情响应暴露 `after_steps` 摘要）

---

## 3. 实现细则与防坑约束

1. **顶层 `action` 节点的纯声明语义（`internal/actor/run/run_actor.go`）**：
   - 在 `seedPlanNodesRecursive` 与 `allDAGNodesSucceeded` 中，像 `sandbox` / `go_tool` 一样将 `Kind == "action"` 视为纯声明资源节点（不创建独立 `NodeActor`，不在 DAG 顶层单独派发执行，不影响 `RunStatusSucceeded` 判定）。
2. **每实例持久化的 `AfterChainState` 游标状态机**：
   - 在 `nodeStateRecord` 中新增持久化结构：
     ```go
     type AfterStepRecord struct {
         Index          int        `json:"index"`
         Address        string     `json:"address"` // 如 "action.github_pr.upsert_pr"
         Kind           string     `json:"kind"`    // "action" | (Stage 8 "trap")
         Status         string     `json:"status"`  // "PENDING" | "RUNNING" | "SUCCEEDED" | "FAILED"
         Output         *WireValue `json:"output,omitempty"`
         UpdatedURL     string     `json:"updated_url,omitempty"`
         UpdatedBranch  string     `json:"updated_branch,omitempty"`
         UpdatedSHA     string     `json:"updated_sha,omitempty"`
         ErrorMessage   string     `json:"error_message,omitempty"`
     }
     ```
   - 当宿主节点（`worker` 或 `merge`）主执行产物就绪后：
     1. 用最新 `EvalContext` 求值该节点的 `after` 表达式得到 `[]AfterStepSpec`；若为空列表，直接标记节点 `SUCCEEDED`；
     2. 若非空，宿主节点保持 `RUNNING`（下游依赖节点与流式 `merge` 在 `AfterChain` 全部 `SUCCEEDED` 前**不得**提前读取该节点！），推进游标找到首个 `PENDING` 步骤 `after[i]`；
     3. 构造局部 `EvalContext`：注入 `caller`（含宿主实例的 `name`、`url`、`work_branch`、`commit_sha`、`result`、`artifact`）以及 `after[0..i-1]` 中所有已完成步骤的 `Output`（挂载在 `vars["action"][<type>][<name>]`）；
     4. 通过 `ProcessRegistryActor` 选择健康 `sofa-worker` 异步调用 `WorkerDaemon.ExecuteAction`（附带 `(RunID, HostNodeAddr, Epoch, StepIndex)` 幂等防脑裂令牌）；若当前宿主节点因 `RerunNode`、`PauseRun(immediate)` 或上游返工递增了 `Epoch`，旧 Epoch 的 `ExecuteAction` 回调一律静默丢弃；
     5. 所有 `after` 步骤全部 `SUCCEEDED` 后：若链中存在非空 `(UpdatedBranch, UpdatedSHA)`，按最后一步更新宿主节点的最终 `(WorkBranch, CommitSHA)`，最后将宿主节点置为 `SUCCEEDED` 并触发下一轮 `Reconcile`。
3. **暂停、恢复与重跑一致性**：
   - `PauseRun(planned)`：当前在途 `after[i]` 执行完毕后停在下一步 `PENDING`，不继续派发 `after[i+1]`；`ResumeRun` 后从首个未完成步骤接着跑（无需重跑已成功的 `worker` 或前序 `action`！）；
   - `RerunNode` 或返工递增宿主节点 `Epoch` 时，清空旧轮次的 `AfterSteps` 游标，使新一轮完整重走 `after` 链（配合 `049` `github_pr` 幂等更新同一 PR）。

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/applyeval/after_test.go`**：
  - 条件列表 `after = var.push ? [action.github_pr.open, action.tool.notify] : []` 在开关为 `true` / `false` 下准确展开；`action.tool.notify` 的 `config` 准确读到前一步 `action.github_pr.open.pr_url` 与 `caller.name`。
- **`internal/actor/run/run_actor_test.go` & `run_integration_test.go`**：
  - `worker` 与 `dynamic_worker` 多实例并发挂载同一顶层 `action.github_pr.open` 时，各实例的 `caller.name` 与 `Output` 互不串扰；
  - 在 `after` 执行完之前，下游 `worker` 保持 `PENDING` 不提前启动；
  - `PauseRun(planned)` -> `ResumeRun` 从未完成的 `after` 步骤断点续跑；过期 `Epoch` 的延迟 `ActionResult` 被准确拦截丢弃。
