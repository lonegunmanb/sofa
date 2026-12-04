# 分片 060f：`merge` 块 `strategy` 支持 `"rebase"` / `"merge"` / `"squash"` 三种合入策略

## 1. 目标与边界

1. 扩展 `merge` 块已有的 `strategy` 属性（`internal/merge/spec/schema.go`）：
   - 将允许值从仅限 `"rebase"` 扩展为 **`"rebase"`（默认）| `"merge"`（`git merge --no-ff`）| `"squash"`（`git merge --squash` + 单次提交）**；
   - 其它未知值仍在 Plan 期明确报错（如 `strategy must be one of "rebase", "merge", or "squash"`）。
2. 打通 `strategy` 全链路透传：`.sofaplan` 导出（`internal/planner/export.go`）、Apply 期求值（`internal/applyeval/eval.go`）、`MergeActor`（`internal/actor/merge`）、`WorkerDaemon`（`internal/worker/daemon`）直至 `ExecuteMergeCandidate`（`internal/worker/runner/merge_primitive.go`）；未显式填写或旧计划中为空时默认回退 `"rebase"` 保持 100% 向后兼容。
3. 在 `internal/git` 与 `internal/worker/runner/merge_primitive.go` 中实现三种策略的确定性合入与冲突处理，合入后统一执行既有 Gatekeeper 校验与 `--force-with-lease` / `PushCommit` 推进。
4. 同步更新 `docs/hcl-contract.md`。

**前置依赖**：`056b`（已完成）。

---

## 2. 涉及包与文件清单

- `internal/merge/spec/{schema.go,schema_test.go}`
- `internal/planner/export.go`、`internal/applyeval/eval.go`
- `internal/actor/merge/{types.go,actor.go,merge_test.go}`
- `internal/git/{adapter.go,cli.go,cli_integration_test.go}`
- `internal/worker/daemon/daemon.go`、`internal/worker/runner/{types.go,merge_primitive.go,runner_test.go}`
- `docs/hcl-contract.md`

---

## 3. 实现细则与防坑约束

1. **HCL Schema 与向后兼容**：
   - `internal/merge/spec/schema.go`：校验 `strategy` 属于 `{"rebase", "merge", "squash"}`，省略时默认 `"rebase"`；
   - `MergeCandidateRequest.Strategy` / `MergeTicket.Strategy` 为空字符串时在运行期归一化为 `"rebase"`。
2. **三种 Git 合入策略与冲突回滚（`internal/git/cli.go`）**：
   - **`"rebase"`**：复用现有 `RebaseCandidate` 行为（线性重放候选提交，冲突时收集 `ConflictFiles` 并 `git rebase --abort` 返回 `Conflicted: true`）；
   - **`"merge"`**：在检出目标分支后执行 `git merge --no-ff --no-edit <candidate_sha>`（产出带双父节点的真实 Merge Commit）；若发生冲突，收集未合并文件列表 `ConflictFiles`，执行 `git merge --abort` 清理工作区并返回 `Conflicted: true`（触发既有 `MergeStatusReworkSource` 返工链路）；
   - **`"squash"`**：在检出目标分支后执行 `git merge --squash <candidate_sha>`；若发生冲突，收集 `ConflictFiles`，执行 `git reset --merge` 清理工作区并返回 `Conflicted: true`；若无冲突且暂存区有变更，使用清晰提交信息（含候选分支/节点标识，使用仓库既有确定性 committer/author 配置）执行 `git commit` 产出单个 Squash Commit（若候选分支相对目标无新增 diff，直接返回当前 `TargetSHA` 不产生空提交报错）。
3. **Gatekeeper 与租约推分支不变**：
   - 无论采用哪种策略，合入后产出新 `HEAD` SHA 前后仍统一走 `ExecuteMergeCandidate` 的 Gatekeeper 校验与 `PushCommit(..., integratedSHA, targetSHA, auth)` 原子推进。

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/merge/spec/schema_test.go`**：
  - `strategy = "rebase"`、`"merge"`、`"squash"` 及省略（默认 `"rebase"`）均通过 Plan；非法值（如 `"fast-forward"`）在 Plan 期报错。
- **`internal/git/cli_integration_test.go`（Tier 2 真本地 Bare Git 仓）**：
  - `"rebase"`：线性提交历史（单父节点）；
  - `"merge"`：目标分支 `HEAD` 为双父节点 Merge Commit（`git rev-list --parents -n 1 HEAD` 含 2 个 parent），冲突时返回 `Conflicted: true` + `ConflictFiles` 且工作区干净；
  - `"squash"`：多条候选提交压成目标分支上的 1 条单父节点提交，文件内容完整，冲突时返回 `Conflicted: true` + `ConflictFiles` 且工作区干净。
- **`internal/actor/merge/merge_test.go` & `internal/worker/runner/runner_test.go`**：
  - 验证 `Strategy` 从 `MergeActor` → `WorkerDaemon` → `ExecuteMergeCandidate` 无损透传，且三种策略在冲突时均返回 `MergeStatusReworkSource`。
