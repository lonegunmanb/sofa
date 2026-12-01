# Stage 5 P0 Bugfix：增量合并冲突打回重跑（Merge-Conflict Retry）的 Ref / BaseSHA 原子对齐

> **优先级**：**P0（最高优先级，阻塞 Stage 5/6 多切片增量合并冲突自愈）**
> **编号**：`bugfix-merge-conflict-retry-ref-alignment`
> **适用前置**：`045`–`048a`（已合入 `main`）
> **面向开发与 QC Agent 的强制约束**：
> - 严禁跳过 Red → Green TDD；必须先编写复现真实线上报错（`pinned sha <merge_sha> is not a valid commit in fetched branch "<upstream_branch>"`）的失败单测，再落生产代码。
> - 严禁绕过 `git.PrepareWorkspace` 的 pinned SHA 安全校验（即绝不允许删掉或放宽 `internal/git/cli.go:395` 的祖先/分支校验）；修复必须在控制面状态与派发层保持 `(BasedSource, BaseSHA)` 严格原子一致。

---

## 1. 线上事故复现与精确根因定位

### 1.1 真实线上报错现场
在自举 `048`（`run-d23d3e46-e7b1-4900-8c91-887aec11bed4`）时：
1. `worker.plan_slices` 产出分支 `sofa/work/.../worker_plan_slices_b3749231`（提交 `c2cdd0ba`）。
2. `dynamic_worker.implement_slices` 展开为 `048b`–`048g`，每个实例的 `upstream` 均为 `worker.plan_slices`。
3. `048b` 与 `048c` 依次 `SUCCEEDED`，并被 `merge.integrate` 增量合并到 `sofa/work/.../merge_integrate_e2709402`，最新提交推进为 `ddc16d6a`。
4. `048d` 在 `epoch=1` 完成后尝试合并进 `merge.integrate` 时发生合并冲突，`MergeActor` 返回 `runner.MergeStatusReworkSource`。
5. `RunActor.OnMergeCandidateResult`（[internal/actor/run/run_actor.go](../../internal/actor/run/run_actor.go#L1956-L1979)）将 `048d` 置回 `PENDING`（`epoch=2`），并**正确写入**：
   - `srcRec.BasedSource = "sofa/work/.../merge_integrate_e2709402"`
   - `srcRec.BaseSHA = "ddc16d6a..."`
   - 同时调用 `NodeActor.AdvanceForRework` 传入了 `{BaseSHA: "ddc16d6a...", BasedSource: "sofa/work/.../merge_integrate_e2709402"}`。
6. **Bug 发生点**：随后 `RunActor.Reconcile` 调起 `prepareWorkerDispatchLocked`（[internal/actor/run/run_actor.go](../../internal/actor/run/run_actor.go#L1452-L1482)）：
   ```go
   // 当前有缺陷的代码：
   basedSource := strings.TrimSpace(mat.UpstreamRef) // <-- 无条件重置为 worker_plan_slices_b3749231！
   ...
   var baseSHA string
   if rec.BaseSHA != "" {
       baseSHA = rec.BaseSHA                         // <-- 却保留了 merge_integrate 的 ddc16d6a！
   } ...
   rec.BasedSource = basedSource                     // <-- 覆盖掉了 OnMergeCandidateResult 刚写入的 targetBranch！
   rec.BaseSHA = baseSHA
   ```
7. 结果 `StartOrResumeReq` 携带了**撕裂的二元组**：
   - `BasedSource = "sofa/work/.../worker_plan_slices_b3749231"`
   - `BaseSHA = "ddc16d6a..."`
   `NodeActor.mergeDispatchSpec`（[internal/actor/node/actor.go](../../internal/actor/node/actor.go#L1901-L1905)）用该请求覆盖了 `Dispatch.BasedSource`，最终 `WorkerRunner` -> `git.PrepareWorkspace`（[internal/git/cli.go](../../internal/git/cli.go#L395)）只 fetch 了 `worker_plan_slices_b3749231`，找不到 `ddc16d6a`，直接 `FAILED`：
   ```text
   pinned sha ddc16d6a3a44221c6774a4c67c469a171d967c75 is not a valid commit in fetched branch "sofa/work/run-d23d3e46-e7b1-4900-8c91-887aec11bed4/worker_plan_slices_b3749231"
   ```

### 1.2 连带隐患（清理不对称）
检查全仓所有清理 `BaseSHA` 的位置，发现以下 3 处同样只清空了 `BaseSHA` 而漏清 `BasedSource`：
1. `resetWorkerRecordForCascade`（[internal/actor/run/run_actor.go](../../internal/actor/run/run_actor.go#L3449-L3458)）：`if clearBase { rec.BaseSHA = "" }` 未清空 `rec.BasedSource`。
2. `resetMergeRecordForCascade`（[internal/actor/run/run_actor.go](../../internal/actor/run/run_actor.go#L3415-L3425)）：`rec.BaseSHA = ""` 未清空 `rec.BasedSource`。
3. `NodeActor.ResetForRerun`（[internal/actor/node/actor.go](../../internal/actor/node/actor.go#L662-L672)）：`if req.ClearBaseSHA { state.Dispatch.BaseSHA = "" }` 未清空 `state.Dispatch.BasedSource`。

如果不一并修复这 3 处，级联重跑（fallback / rerun）清除 `BaseSHA` 后，旧的 `BasedSource`（可能是上次 `merge_integrate` 分支）会残留到新一轮派发中。

---

## 2. 冻结修复设计（`(BasedSource, BaseSHA)` 原子二元组不变量）

核心不变量：**在任意时刻，节点记录 `nodeStateRecord` 与 `DispatchSpec` 中的 `(BasedSource, BaseSHA)` 必须作为原子对一起保留、一起更新、一起清空，绝不允许单独保留 `BaseSHA` 却覆写 `BasedSource`，或单独清空 `BaseSHA` 却残留 `BasedSource`。**

### 2.1 `internal/actor/run/run_actor.go` — `prepareWorkerDispatchLocked`
修改第 1452–1482 行逻辑：
1. 若 `strings.TrimSpace(rec.BaseSHA) != ""`（说明节点已锁定基线，例如来自 `OnMergeCandidateResult` 的 `MergeStatusReworkSource` 或同一 epoch 恢复）：
   - `baseSHA = strings.TrimSpace(rec.BaseSHA)`
   - **优先保留已锁定的 `rec.BasedSource`**：若 `strings.TrimSpace(rec.BasedSource) != ""`，则 `basedSource = strings.TrimSpace(rec.BasedSource)`；
   - 仅当 `strings.TrimSpace(rec.BasedSource) == ""`（兼容历史旧持久化状态）时，才回退到 `firstNonBlank(mat.UpstreamRef, mat.UpstreamSHA)`。
2. 若 `strings.TrimSpace(rec.BaseSHA) == ""`（首次派发或已被级联重置清空基线）：
   - 正常按 `mat.UpstreamRef` / `mat.UpstreamSHA` 推导 `basedSource`，再由 `mat.UpstreamSHA` 或 `a.resolveBranchBaseSHA(...)` 解析 `baseSHA`。
3. 若最终 `basedSource == ""`，仍返回既有错误 `fmt.Errorf("%s upstream must resolve to a branch/tag ref or commit SHA", rec.CanonicalAddress)`。

### 2.2 `internal/actor/run/run_actor.go` — `OnMergeCandidateResult` 防御性校验
在第 1948–1968 行 `case runner.MergeStatusReworkSource:` 中：
- 确认 `targetBranch` 取值顺序为 `firstNonBlank(mRec.TargetBranch, notice.TargetBranch)`；
- 当 `newBaseSHA != ""` 且 `targetBranch == ""` 时，绝不能写入半残状态（应按错误处理或从 `merge.EffectiveTargetBranch` 兜底，保证 `srcRec.BasedSource` 与 `srcRec.BaseSHA` 同步非空）。

### 2.3 原子清空（3 处）
1. `internal/actor/run/run_actor.go` `resetWorkerRecordForCascade`：
   ```go
   if clearBase {
       rec.BaseSHA = ""
       rec.BasedSource = ""
   }
   ```
2. `internal/actor/run/run_actor.go` `resetMergeRecordForCascade`：
   ```go
   rec.BaseSHA = ""
   rec.BasedSource = ""
   ```
3. `internal/actor/node/actor.go` `ResetForRerun`：
   ```go
   if req.ClearBaseSHA {
       state.Dispatch.BaseSHA = ""
       state.Dispatch.BasedSource = ""
   }
   ```

---

## 3. 精确文件改动范围

| 文件 | 变更说明 |
| :--- | :--- |
| `internal/actor/run/run_actor.go` | `prepareWorkerDispatchLocked` 原子保留 `(rec.BasedSource, rec.BaseSHA)`；`OnMergeCandidateResult` 确保 `targetBranch` 非空；`resetWorkerRecordForCascade` 与 `resetMergeRecordForCascade` 同步清空 `BasedSource` |
| `internal/actor/node/actor.go` | `ResetForRerun` 在 `req.ClearBaseSHA == true` 时同步清空 `state.Dispatch.BasedSource` |
| `internal/actor/run/run_test.go` | 新增 Red → Green 单元测试（见 §4） |
| `internal/actor/node/node_test.go` | 新增 `ResetForRerun(ClearBaseSHA: true)` 同步清空 `BasedSource` 的单元测试 |
| `internal/git/cli_integration_test.go` 或 `internal/actor/run/` 集成测试（`//go:build integration`） | 真本地 bare Git 仓端到端验证：增量合并产生的新提交仅存在于 `merge_integrate` 分支、不在 `worker_plan_slices` 分支上时，重跑 `PrepareWorkspace` 使用对齐后的 `(merge_integrate, mergeSHA)` 成功检出 |

---

## 4. 强制 Red → Green TDD 测试清单

1. **Red 复现用例 1（核心场景：`TestRunActor_MergeConflictReworkPreservesMergeTargetBranchAndBaseSHA`）**：
   - 构造 `worker.plan_slices` -> `dynamic_worker.implement_slices`（`048b`, `048d`，均 `upstream = worker.plan_slices`）-> `merge.integrate`（专属目标分支 `sofa/work/<run>/merge_integrate_...`）。
   - `048b` 合并成功推进 `merge.integrate` 到 `shaMerge`；`048d` 收到 `MergeStatusReworkSource`（`LatestTargetSHA = shaMerge`, `TargetBranch = mergeBranch`）。
   - 断言触发 `Reconcile` 后发给 `048d`（`epoch=2`）的 `StartOrResumeReq`：
     - `req.BaseSHA == shaMerge`
     - **`req.BasedSource == mergeBranch`**（修复前此处必为 `worker_plan_slices` 分支而 RED 失败！）
2. **用例 2（连续二次冲突重跑：`epoch=2` -> `epoch=3`）**：
   - `merge.integrate` 继续推进到 `shaMerge2`，`048d` 再次冲突打回 `epoch=3`，断言 `StartOrResumeReq` 携带 `(mergeBranch, shaMerge2)`。
3. **用例 3（级联重跑清空原子性：`TestRunActor_CascadeResetClearsBothBaseSHAAndBasedSource`）**：
   - 节点曾因合并冲突被改写为 `(mergeBranch, shaMerge)`，随后上游触发 fallback / `RerunNode` 级联重置（`clearBase=true`）。
   - 断言重置后新一轮派发重新回退解析 `mat.UpstreamRef` 与最新上游 SHA，不再残留旧的 `mergeBranch`。
4. **用例 4（`NodeActor.ResetForRerun` 原子清空：`TestNodeActor_ResetForRerunClearBaseSHAClearsBasedSource`）**：
   - `Dispatch` 原有 `(mergeBranch, shaMerge)`，调用 `ResetForRerun(&ResetForRerunReq{ClearBaseSHA: true})`，断言 `state.Dispatch.BaseSHA == ""` 且 `state.Dispatch.BasedSource == ""`。
5. **用例 5（旧持久化状态兼容）**：
   - 当 `rec.BaseSHA != ""` 但 `rec.BasedSource == ""` 时，`prepareWorkerDispatchLocked` 平滑回退到 `mat.UpstreamRef` 而不报错。

---

## 5. 验收门禁

- `gofmt -l .` 输出为空
- `go vet ./...` 零告警
- `go test ./... -count=1` 全部通过
- 定向验证：`go test -v ./internal/actor/run ./internal/actor/node -run "MergeConflictRework|CascadeReset|ResetForRerun"` 全绿
