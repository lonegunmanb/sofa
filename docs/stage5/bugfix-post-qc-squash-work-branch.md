# Stage 5 P0 改进：QC 通过后发布 `work_branch` 前将私有分支多笔 Checkpoint 提交 Squash 为单一提交

> **优先级**：**P0（紧随 `bugfix-merge-conflict-retry-ref-alignment` 与 `bugfix-harness-observability-and-hang-prevention`，大幅降低 `merge.integrate` rebase 冲突率并消除 `sofa(ckpt):` 历史噪音）**
> **编号**：`bugfix-post-qc-squash-work-branch`
> **适用前置**：`044`–`048a`（已合入 `main`）
> **面向开发与 QC Agent 的强制约束**：
> - 严禁改写或破坏 `sofa/ckpt/<run>/<node>/e<epoch>` 检查点分支的历史（检查点分支是崩溃恢复与审计证据，必须保持原样不可变）。
> - 严禁使用会篡改工作树或索引的 `git reset --soft` / 交互式 `git rebase -i`；必须使用纯 Git plumbing 命令 `git commit-tree` 生成单一提交，保证树对象与 QC 刚放行的最终检查点**逐字节完全一致**。
> - 严禁跳过 Red → Green TDD，且必须包含 Tier 1 单测与 Tier 2 真本地 bare Git 仓集成测试（`//go:build integration`）。

---

## 1. 现状问题与痛点

在当前 `WorkerRunner`（[internal/worker/runner/worker_runner.go](../../internal/worker/runner/worker_runner.go#L932-L1058)）中：
1. 单个节点在 Work → Gatekeeper → QC 循环期间会产生 5–30 笔中间检查点提交（`sofa(ckpt): run=... node=... epoch=... seq=1..N`），全部落在 `workspaceDir` 与 `sofa/ckpt/<run>/<node>/e<epoch>` 上。
2. QC 通过后，Step 3 调用 `saveCheckpoint(ctx, finalDiary)` 得到 `finalCommitSHA := finalRec.FinalSHA`，随后 `handleApprovalAndPublish` 直接把未压缩的整条 `baseSHA..finalCommitSHA` 提交链推送到 `work_branch`（`sofa/work/<run>/<node>`）。
3. **后果**：
   - `merge.integrate`（`strategy = "rebase"`）被迫逐笔 replay 10–30 个中间 `sofa(ckpt)` 提交——哪怕中间某笔改坏的文件在后续 checkpoint 已修正，依然会在 rebase 时反复触发不必要的合并冲突；
   - 最终交付给下游 `merge` / `preserve` / `github_pr` 的提交历史充满无意义的 `sofa(ckpt): ...` 过程噪音，而非每个切片 1 个干净的原子提交。

---

## 2. 冻结设计方案（纯 Plumbing 确定性 Squash）

### 2.1 时机与不可变边界
- **执行时机**：在 QC 全部通过、`saveCheckpoint(ctx, finalDiary)` 落盘并推送最终 checkpoint、且 `human_approval`（若为 `"required"`）审批通过之后，**紧邻 `PushCommit` 推送 `work_branch` 之前**（[worker_runner.go](../../internal/worker/runner/worker_runner.go#L1033-L1057) `handleApprovalAndPublish` 内）。
- **为何放在 `human_approval` 之后、且保证确定性**：
  - 审批阶段（`PendingPublication`）锚定的是已推送到远端 `sofa/ckpt/.../e<epoch>` 的 `finalCommitSHA`，即使等待人工审批期间进程重启、临时 `execRoot` 被清空，恢复时也能从远端 checkpoint 分支完整拉回；
  - 审批放行后执行 `SquashCommitsSinceBase` 生成 `publishSHA`，再将 `publishSHA` 推送到 `work_branch` 并作为 `NodeOutcome.CommitSHA` 返回给 `NodeActor` / `RunActor` / `merge.integrate` / `after` 动作链；
  - `sofa/ckpt/<run>/<node>/e<epoch>` **永不改写**，完整保留所有中间检查点供事后审计。

### 2.2 `internal/git/cli.go` — `SquashCommitsSinceBase` 契约
在 `CLIAdapter` 上新增方法（同步加入 `internal/worker/runner/types.go` 的 `GitAdapter` 接口）：

```go
// SquashCommitsSinceBase creates a single deterministic commit on top of baseSHA whose tree is
// byte-for-byte identical to headSHA's tree, without mutating workspaceDir's working tree, index,
// or checked-out HEAD.
//
// Behavior:
//   - Validates baseSHA and headSHA via IsValidCommitSHA; fails closed on invalid SHAs.
//   - Verifies baseSHA is an ancestor of headSHA (`git merge-base --is-ancestor baseSHA headSHA`).
//   - If headSHA == baseSHA OR headSHA^{tree} == baseSHA^{tree} (net-zero diff, e.g. read-only
//     planner worker or reverted edits): returns (baseSHA, false, nil) without creating an empty commit.
//   - Otherwise extracts deterministic author/committer timestamps from headSHA (`git show -s --format=%at` / `%ct`),
//     resolves headSHA^{tree} (`git rev-parse <headSHA>^{tree}`), and runs:
//       git commit-tree <treeSHA> -p <baseSHA> -m <message>
//     with fixed sofa author/committer identity + pinned GIT_AUTHOR_DATE / GIT_COMMITTER_DATE.
//   - Returns (squashedSHA, true, nil).
func (a *CLIAdapter) SquashCommitsSinceBase(
    ctx context.Context,
    workspaceDir, baseSHA, headSHA, message string,
) (squashedSHA string, squashed bool, err error)
```

**确定性（幂等重放）保证**：
- 由于 `treeSHA`、父提交 `baseSHA`、提交信息 `message`、作者/提交者姓名邮箱（沿用 `CLIAdapter` 既有 `sofa` 身份）以及 `GIT_AUTHOR_DATE` / `GIT_COMMITTER_DATE`（取自 `headSHA` 的 `%at` / `%ct`）全部固定，对同一对 `(baseSHA, finalCommitSHA, message)` 重复调用 `SquashCommitsSinceBase` 必定产出**完全相同的 40 位 `publishSHA`**！
- 因此即使 `PushCommit` 成功瞬间进程崩溃并在恢复后重入 `handleApprovalAndPublish`，`existingTip == publishSHA` 的幂等检查依然 100% 命中，不会重复强推或覆盖分支。

### 2.3 确定性 Squash 提交信息格式
在 `internal/worker/runner/worker_runner.go` 新增辅助函数 `formatSquashCommitMessage(runID, nodeAddr string, epoch uint64, baseSHA, sourceHeadSHA string) string`：

```text
sofa: <nodeAddr>

Run-ID: <runID>
Node: <nodeAddr>
Epoch: <epoch>
Base-SHA: <baseSHA>
Source-Head-SHA: <sourceHeadSHA>
```

- 不依赖当前墙钟时间或非确定性字段，确保跨崩溃恢复重算出的提交信息与 SHA 完全一致；
- 不含 `sofa(ckpt):` 前缀，下游 `git log` / PR 历史清爽可读，同时保留 `Source-Head-SHA` 便于反查原始 checkpoint 链路。

### 2.4 `handleApprovalAndPublish` 推送流程改造
在 [internal/worker/runner/worker_runner.go](../../internal/worker/runner/worker_runner.go#L1033-L1058) 中：
1. 在 `RegisterWorkBranch` 之前（或之后、紧邻 `BranchContainsSHA` 与 `PushCommit` 之前）：
   ```go
   squashMsg := formatSquashCommitMessage(req.RunID, req.NodeAddr, req.Epoch, baseSHA, finalCommitSHA)
   publishSHA, _, err := r.deps.GitAdapter.SquashCommitsSinceBase(ctx, workspaceDir, baseSHA, finalCommitSHA, squashMsg)
   if err != nil {
       return NodeOutcome{Status: StatusFailed, FailureReason: err.Error()}, err
   }
   ```
2. 后续 `BranchContainsSHA`、`PushCommit` 与返回结果中的 `CommitSHA` 全部使用 `publishSHA`：
   - 当节点有实质改动（如 `implement_slices`）：`workBranch` 上恰好只有 `baseSHA` 之上的 **1 个单一提交**（`git rev-list --count baseSHA..publishSHA == 1`），且其 tree 与 `finalCommitSHA` 完全一致；
   - 当节点零改动（如只读 `worker.plan_slices`）：`publishSHA == baseSHA`（`squashed == false`），不产生空提交，与既有只读 worker 行为完全兼容！
3. `workspaceDir`（无论普通目录还是 `container_nesting` 的 `trusted-repo`）的工作树和 `HEAD` 不受 `commit-tree` 影响，因此无需额外 reset 或 sync。

---

## 3. 精确文件改动范围

| 文件 | 变更说明 |
| :--- | :--- |
| `internal/git/cli.go` | 新增 `CLIAdapter.SquashCommitsSinceBase(ctx, workspaceDir, baseSHA, headSHA, message)` |
| `internal/git/cli_integration_test.go` | 新增 Tier 2 真本地 bare Git 仓集成测试（多提交压缩为 1 笔、树完全一致、零改动返回 `baseSHA`、非祖先 fail-closed、重复调用产生完全一致的确定性 SHA、不修改工作树与 `HEAD`） |
| `internal/worker/runner/types.go` | 在 `GitAdapter` 接口新增 `SquashCommitsSinceBase` 方法 |
| `internal/worker/runner/worker_runner.go` | 新增 `formatSquashCommitMessage`，并在 `handleApprovalAndPublish` 推送 `work_branch` 前调用 `SquashCommitsSinceBase` 生成 `publishSHA` |
| `internal/worker/runner/runner_test.go` | 更新 `fakeGitAdapter` 实现 `SquashCommitsSinceBase`；新增单测验证 `handleApprovalAndPublish` 推送的是 `publishSHA`、零改动透传 `baseSHA`、`SquashCommitsSinceBase` 失败时 fail-closed 不推分支 |
| `internal/worker/runner/runner_integration_test.go` / `nesting_workspace_integration_test.go` | 核对并更新既有集成测试断言：验证 `work_branch` 上 `git rev-list --count baseSHA..outcome.CommitSHA == 1`、内容与最终 checkpoint 一致，且 `sofa/ckpt/.../e<epoch>` 原始多笔提交完整保留 |

---

## 4. 强制 Red → Green TDD 测试清单

1. **Tier 1 单测（`internal/worker/runner/runner_test.go`）**：
   - `TestWorkerRunner_PublishSquashesCheckpointsBeforePush`：模拟产生 3 笔 checkpoint 提交，QC 通过后断言 `GitAdapter.SquashCommitsSinceBase` 被调用一次（参数为 `baseSHA`、`finalCommitSHA`、确定性 message），`PushCommit` 推送的是返回的 `squashedSHA` 而非 `finalCommitSHA`，且 `NodeOutcome.CommitSHA == squashedSHA`。
   - `TestWorkerRunner_PublishZeroChangeWorkerReturnsBaseSHA`：只读 worker（`finalCommitSHA == baseSHA`）返回 `baseSHA` 且不报错。
   - `TestWorkerRunner_PublishFailsClosedWhenSquashErrors`：`SquashCommitsSinceBase` 返回错误时，绝不调用 `PushCommit`，节点返回 `StatusFailed`。
2. **Tier 2 真 Git 集成测试（`//go:build integration`，`internal/git/cli_integration_test.go`）**：
   - `TestCLIAdapter_SquashCommitsSinceBaseIntegration`：
     - 在真 bare 仓上基于 `baseSHA` 连续创建 3 笔提交（含新增、修改、删除文件），调用 `SquashCommitsSinceBase`；
     - 断言 `git rev-list --count baseSHA..squashedSHA == 1`；
     - 断言 `git rev-parse squashedSHA^{tree} == git rev-parse headSHA^{tree}`；
     - 断言 `git status --porcelain` 与调用前 `HEAD` 均未被改动；
     - 再次调用 `SquashCommitsSinceBase`，断言返回**完全相同的 `squashedSHA`**（确定性幂等）；
     - 推送 `squashedSHA` 到 `workBranch` 成功；
     - 构造净改动为零（先加文件再删回原状）的提交链，断言返回 `(baseSHA, false, nil)`；
     - 传入非祖先 `baseSHA`，断言返回错误。

---

## 5. 验收门禁

- `gofmt -l .` 输出为空
- `go vet ./...` 零告警
- `go test ./... -count=1` 全部通过
- Tier 2 真 Git 集成测试：`go test -tags=integration -v ./internal/git -run TestCLIAdapter_SquashCommitsSinceBaseIntegration` 通过
