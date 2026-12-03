# 分片 056b：移除 `merge.target_branch` 属性并统一产出本 Run 独占托管分支

## 1. 目标与边界

1. 从 `internal/merge/spec/schema.go` 中**彻底移除 `target_branch` 属性**（出现即按未知属性返回 `unsupported argument "target_branch" in merge block`，不保留兼容字段），使所有 `merge` 节点 100% 固定产出当前 Run 独占的受管集成分支 `git.WorkBranchName(runID, mergeNodeCanonicalAddr)`（向共享主干合入统一通过 `after = [action.github_pr...]` 或 `preserve` + 外部流程完成）。
2. 清理 `.sofaplan` 导出（`internal/planner/export.go`）、Apply 期求值（`internal/applyeval/eval.go`）及 `MergeActor` / `WorkerDaemon` 中与显式共享 `target_branch` 相关的分支推导分支（移除 `SharedTargetBranch`、`MergedIntoSharedBranch`）。
3. 从 `RunActor`（`RerunNode`、回退返工级联）与 HTTP 错误映射中**彻底移除 `anyMergedIntoSharedBranch`、`ErrAlreadyMergedSharedBranch` 与 `ALREADY_MERGED_SHARED_BRANCH`（HTTP `409 Conflict`）限制**：由于 `merge` 产出的永远是本 Run 独占托管分支，Run 内任意节点的 `rerun` 与 `fallback`/`rework` 均可安全推进 `MergeEpoch++` 重建集成分支，不再存在污染跨 Run 共享分支的死锁场景。
4. `preserve` 块的既有契约（支持 `upstream = worker.<x> | merge.<y>` 或 `branch = "..."` 保护指定分支免于 `DeleteRun` 清理）保持不变，仅移除 `merge.spec` 中针对 `merge.target_branch` 强制配套 `preserve` 的旧校验及对应旧测试。

**前置依赖**：`056`（或 Stage 5 `055`，与 `056` 正交紧邻）。

---

## 2. 涉及包与文件清单（严格限定 5 个核心位置）

- `internal/merge/spec/{schema.go,schema_test.go}`
- `internal/planner/{export.go,dynamic_worker_merge_test.go,module_test.go,preserve_test.go,action_test.go}`
- `internal/applyeval/{eval.go,eval_test.go}`
- `internal/actor/merge/{types.go,actor.go,merge_test.go,merge_integration_test.go}`（及 `internal/worker/daemon/daemon.go` 请求字段清理）
- `internal/actor/run/{types.go,run_actor.go,run_test.go}`（及 `internal/server/handlers.go` 错误映射清理）

---

## 3. 保姆级实现细则与防坑约束

1. **HCL Schema 与 Plan 期校验收口（`internal/merge/spec/schema.go`）**：
   - 从 `mergeAttributes` 集合中删除 `"target_branch"`，从 `merge.Config` 结构体中删除 `TargetBranch *string`；
   - 删除 `ExecuteDuringPlan` 中检查 `m.planned.TargetBranch` 命中受保护 `source` 分支时要求声明 `preserve` 的分支逻辑；
   - 更新原本在 `action_test.go` 中用 `target_branch = action.github_pr.open.pr_url` 测试规则二的用例，改为在合法存在的属性（如 `human_approval` 或 `worker.prompt`）上断言“禁止在 `after` 外读取 `action` 输出”。
2. **`MergeActor` 单一独占目标分支模型（`internal/actor/merge`）**：
   - 将 `EffectiveTargetBranch(runID, mergeNodeCanonicalAddr string)` 收敛为直接校验非空后返回 `git.WorkBranchName(runID, mergeNodeCanonicalAddr)`；
   - `MergeActor` 在派发合并前**始终**向 Run 的 `git.Ledger` 注册 `git.KindMergeBranch` 所有权（不再有 `if !ticket.SharedTargetBranch` 的跳过分支）；
   - 从 `EnqueueCandidateReq`、`MergeTicket`、`MergeEventNotification` 与 `ExecuteMergeRequest` 中移除 `SharedTargetBranch` 与 `MergedIntoSharedBranch` 布尔字段。
3. **`RunActor.RerunNode` 与级联重置简化（`internal/actor/run`）**：
   - 从 `nodeStateRecord`、`NodeSummary`、`RerunNodeResp` 中移除 `SharedTargetBranch`、`MergedIntoSharedBranch`、`AlreadyMergedSharedBranch`；
   - 删除 `anyMergedIntoSharedBranch`、`ErrAlreadyMergedSharedBranch` 与 `ErrCodeAlreadyMergedSharedBranch`；
   - `RerunNode` 与 `fallback`/`trap` 返工级联对下游 `merge` 节点统一执行 `CancelByRun` + `resetMergeRecordForCascade`（`MergeEpoch++`），确保重跑同一上游在相同 `SourceEpoch` 或新 `Epoch` 下重新入队时绝不被旧票据幂等去重吞掉。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`internal/merge/spec/schema_test.go`**：
   - 断言在 `merge "integrate" { ... }` 中书写 `target_branch = "main"` 或 `target_branch = null` 时，Plan 期立即失败并包含 `unsupported argument "target_branch"`。
2. **`internal/actor/merge/merge_test.go`**：
   - 断言 `EffectiveTargetBranch("run-1", "merge.integrate")` 恒返回托管分支 `sofa/work/run-1/merge_integrate_<hash>` 且必定登记 `git.KindMergeBranch`；
   - 断言 `MergeEpoch` 递增重跑后再次入队同一上游分支不会被误判为幂等重复。
3. **`internal/actor/run/run_test.go`**：
   - 断言当 `worker.w1` 已被下游 `merge.integrate` 成功合入托管集成分支后，调用 `RerunNode("worker.w1")` 返回 `Accepted: true`：取消/重置 `merge.integrate`（`MergeEpoch++`），递增 `worker.w1` Epoch 并重新收敛产出全新集成分支提交。
4. **全仓回归门禁**：
   - `gofmt -l .` 无输出、`go vet ./...` 与 `go test ./... -count=1` 100% 全绿。
