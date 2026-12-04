# 分片 075b：节点基线防 GC 锚点分支（`sofa/base`）与 `RunActor` 自包含上游种子克隆

## 1. 目标与边界

1. **封堵外部 `source` 分支 Rebase/GC 导致的基线丢失隐患**：
   - 在 `internal/git` 新增受管分支类型 `KindBaseBranch = "base_branch"` 与确定性命名函数 `BaseBranchName(runID, canonicalNodeAddr)`（格式：`sofa/base/<run_id>/<node_key>`）；
   - 当节点在 `RunActor` 首次锁定 `(BasedSource, BaseSHA)` 时，在 `git.Ledger` 中登记 `KindBaseBranch` 并将 `BaseSHA` 推送至远端 `sofa/base/<run_id>/<node_key>` 分支；`DeleteRun` 执行 `ledger.PlanCleanup` 时自动将该锚点分支随 `work_branch` / `ckpt_branch` 一并清理。
2. **扩展 `GitAdapter` 支持单分支与同仓多分支单次连接批量锚定**：
   - 新增 `AnchorBranchAtCommit(ctx, repoURL, commitSHA, targetBranch, auth)` 以及批量接口 `AnchorBranchesAtCommits(ctx, repoURL, specs []BranchAnchorSpec, auth)`（单次 `git fetch` + 单次多 refspec `git push` 一次性在远端创建数十个 `sofa/base/<new_run>/...` 与 `sofa/work/<new_run>/...` 分支指针，彻底消除 `diverge` 克隆多节点时的数十次串行 Git 握手卡顿）。
3. **支持 `RunActor.StartRun` 与 `NodeActor` 注入自包含复用节点种子（`SeededNodes`）及分叉血缘（`DivergeLineage`）**：
   - 新 Run 启动时可将非重跑子图中已 `SUCCEEDED` 的节点（含普通 `worker`、已展开的 `dynamic_worker` 父节点与已完成子实例、已收敛 `merge` 及已求值 `module`）直接种子化为 `SUCCEEDED`，携带完整 `CommitSHA`、`BaseSHA`、`Result`、克隆至新 Run 前缀下的 `PublishedArtifacts` 以及 `ReusedFrom` 溯源元数据；
   - `NodeActor` 新增幂等 `SeedReusedNode` RPC，使新 Run 内点开被复用节点同样具备完整的 `Epoch = 1` 终态快照，且后续若在新 Run 内对该被复用节点执行 `rerun`，可无缝递增至 `Epoch = 2` 从其 `BaseSHA` 重新执行！

**前置依赖**：`056b`, `075`。

---

## 2. 涉及包与文件清单（严格限定 5 个核心位置）

- `internal/git/{ledger.go,cli.go,ledger_test.go,cli_integration_test.go}`
- `internal/actor/node/{types.go,actor.go,node_test.go}`
- `internal/actor/run/{types.go,run_actor.go,run_test.go}`

---

## 3. 保姆级实现细则与防坑约束

### 3.1 `KindBaseBranch` 与远端分支指针锚定（`internal/git`）

1. **`ledger.go`**：
   - 新增常量 `KindBaseBranch BranchKind = "base_branch"`，加入 `isValidBranchKind`（与 `KindWorkBranch`、`KindCheckpointBranch`、`KindMergeBranch` 同级受管）；
   - 新增 `BaseBranchName(runID, canonicalNodeAddr string) string`：返回 `"sofa/base/" + sanitizeRefSegment(runID) + "/" + sanitizeNodeKey(canonicalNodeAddr)`；
   - `Ledger.Register` 对 `KindBaseBranch` 实施不可变基线守卫：同一 `(repoURL, branch)` 重复注册相同 `baseSHA` 幂等成功；仅当节点下游发生 `merge` 冲突返工/回退显式推进 `epoch > existing.Epoch` 更新基线时允许前推。
2. **`AnchorBranchAtCommit` 与批量 `AnchorBranchesAtCommits`（`cli.go`）**：
   - 定义 `type BranchAnchorSpec struct { CommitSHA string; TargetBranch string }`；
   - 逐项校验 `IsValidCommitSHA(spec.CommitSHA)` 与受管分支前缀（`sofa/base/`、`sofa/work/` 等，严禁直接写受保护的 `source` 分支）；
   - **`AnchorBranchesAtCommits` 单连接批处理铁律**：对同一 `repoURL` 的一批 `specs`，在**同一个**最小临时裸仓库内去重收集全部 `uniqueSHAs`，仅执行 **1 次** `git fetch --depth=1 origin <uniqueSHAs...>`，随后仅执行 **1 次**多 refspec `git push origin <sha1>:refs/heads/<branch1> <sha2>:refs/heads/<branch2> ...`（`AnchorBranchAtCommit` 直接作为单元素委托调用它），把原本克隆 15 个节点所需的 30 次远端 Git TLS/SSH 握手压缩为 **1 次**！
   - `StartRun` 对 `SeededNodes` 中所有被复用的 `worker` 节点调用 `NodeController.SeedReusedNode` 时使用 `errgroup`（并发上限 `8`）并行写入，避免串行 Actor 等待。

### 3.2 分叉血缘与节点种子契约（`internal/actor/node` & `internal/actor/run`）

```go
// ReusedNodeOrigin records provenance when a SUCCEEDED node was cloned into a diverged Run.
type ReusedNodeOrigin struct {
    SourceRunID string `json:"source_run_id"`
    SourceEpoch uint64 `json:"source_epoch"`
}

// DivergeLineage records parent Run lineage on persistedRunState and RunDetailResponse.
type DivergeLineage struct {
    ParentRunID      string `json:"parent_run_id"`
    DivergedFromNode string `json:"diverged_from_node"`
    BaseMode         string `json:"base_mode"` // "base" | "work_head"
}
```

1. **`NodeActor.SeedReusedNode`**：
   - 请求体 `SeedReusedNodeReq`：`{ RunID, NodeAddr, BaseSHA, BasedSource, CommitSHA, Result, Artifacts, ReusedFrom }`；
   - 若 `state.CurrentEpoch == 0`，初始化 `CurrentEpoch = 1`、`Status = StatusSucceeded`、`Outcome = &NodeOutcome{...}`、`ReusedFrom = req.ReusedFrom` 并持久化；重复调用保持幂等；
   - 后续若对该节点调用 `ResetForRerun`，`CurrentEpoch` 正常变为 `2`，`ReusedFrom` 清空，按常规节点重新派发。
2. **`StartRunReq` 扩展（`internal/actor/run/types.go`）**：
   - 新增可选字段：
     - `Lineage *DivergeLineage`
     - `SeededNodes map[string]SeededNodeSpec`（承载复用节点的 `Status: SUCCEEDED`、`BasedSource`、`BaseSHA`、`WorkBranch`、`CommitSHA`、`Result`、`Artifacts`、`DynamicExpanded`、`DynamicKeys`、`DynamicElements`、`ModuleOutputs`、`ReusedFrom`）
     - `SeededArtifacts map[string]artifact.PublishedArtifact`（已拷贝至 `runs/<new_run_id>/artifacts/...` 的制品表）
     - `SeededLedgerEntries []git.BranchEntry`（已预先在远端锚定好的 `sofa/base/<new_run>/...` 与 `sofa/work/<new_run>/...` 账本项）
     - `PinnedNodeBases map[string]PinnedBaseSpec`（供分叉起点预锁定 `(BasedSource, BaseSHA)`，无论是原 `BaseSHA` 还是 `--from-head` 选定的 `work_head` SHA）。
   - `StartRun` 在 `seedPlanNodesRecursive` 之后叠加 `SeededNodes` 与 `PinnedNodeBases`，恢复 `SeededLedgerEntries`，对每个被复用的 `worker` 节点同步调用 `NodeController.SeedReusedNode`，最后触发首轮 `Reconcile`——此时所有复用上游已处于 `SUCCEEDED`，分叉起点将在首轮 `Reconcile` 立即进入派发！

---

## 4. 必测 TDD Red → Green 用例清单

1. **`internal/git/ledger_test.go` & `cli_integration_test.go`**：
   - 验证 `BaseBranchName` 格式、`KindBaseBranch` 注册不变量，以及 `Ledger.PlanCleanup` 在未命中 `preserve` 时将 `sofa/base/...` 列入待删列表；
   - 集成测试：在本地裸仓库创建提交 `C1` 后将 `main` 强推改写到不相关的 `C2`，验证因 `sofa/base/run-1/worker_a` 锚定了 `C1`，重跑与 `AnchorBranchAtCommit` 仍能无损拉取 `C1` 并派生 `sofa/work/run-2/worker_a`。
2. **`internal/actor/node/node_test.go`**：
   - 测试 `SeedReusedNode` 写入 `Epoch=1, Status=SUCCEEDED` 与 `ReusedFrom`，以及随后调用 `ResetForRerun` 正常推进至 `Epoch=2, Status=PENDING` 并清除 `ReusedFrom`。
3. **`internal/actor/run/run_test.go`**：
   - 构造 `worker.plan -> worker.impl -> merge.integrate` 三级流水线，通过 `StartRunReq.SeededNodes` 将 `worker.plan` 注入为 `SUCCEEDED`（含 `Result` 与克隆制品）并锁定 `worker.impl` 的 `PinnedNodeBases`；
   - 断言 `StartRun` 首轮 `Reconcile` 完全跳过 `worker.plan`，直接以锁定的 `BaseSHA` 派发 `worker.impl`，且当原 `run-1` 执行 `DeleteRun` 清理 `runs/run-1/` 与 `sofa/*/run-1/*` 分支后，`run-2` 的 `worker.impl` 与 `merge.integrate` 依然 100% 独立跑通至 `SUCCEEDED`。
