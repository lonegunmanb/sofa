# 分片 054：`serialized_worker` HCL 契约、逐项递进基线调度与一等 `UpstreamRef` 支持

## 1. 目标与边界

1. 在 `internal/worker/spec` 中新增 `SerializedWorkerBlock`（块类型 `"serialized_worker"`、`AddressLength() == 2`），接受必填 `upstream` 与必填 `workers`（`list(object)` / `tuple`），复用 `047` `DecodeWorkerObject` 校验每个元素并严格拒绝元素级 `upstream` 与顶层 `parallelism`。
2. 在 `internal/spec/upstream_ref.go`、`internal/merge/spec` 与 `internal/source`（`preserve`）中纳入 `"serialized_worker"` 作为合法代码产出块类型。
3. 在 `internal/applyeval` 与 `internal/actor/run` 中实现 `serialized_worker` 的严格串行递进基线调度：前一片（含其 `after` 链）`SUCCEEDED` 后，自动将其最终 `(RepoURL, WorkBranch, CommitSHA)` 作为下一片的 `BaseSHA` 派发；空列表 `workers = []` 原样透传初始 `upstream`。

**前置依赖**：Stage 6–8（`045`–`053`）。

---

## 2. 涉及包与文件清单

- `internal/worker/spec/{serialized.go,object_decode.go,serialized_test.go}`（新增 `serialized.go`）
- `internal/spec/{upstream_ref.go,upstream_ref_test.go}`
- `internal/merge/spec/{schema.go,schema_test.go}`
- `internal/source/{schema.go,preserve_test.go}`
- `internal/plan/{model.go,skills.go,display.go}`（`validNodeKinds` 新增 `"serialized_worker"`）
- `internal/planner/{config.go,defaults.go,worker_fallback.go,export.go,serialized_worker_test.go}`
- `internal/applyeval/{context.go,eval.go,eval_test.go}`
- `internal/actor/config/{plan_refs.go,config_test.go}`
- `internal/actor/run/{types.go,run_actor.go,run_actor_test.go,run_integration_test.go}`
- `docs/hcl-contract.md`

---

## 3. 实现细则与防坑约束

1. **`serialized_worker` 语法与校验约束（`internal/worker/spec/serialized.go`）**：
   - 允许属性仅限 `upstream`、`workers` 及 `golden.MetaAttributeNames`（`for_each`、`depends_on`）；嵌套块仅允许 `precondition`（声明 `parallelism`、`serial` 或在 `workers` 元素内声明 `upstream` 均在校验期立即报错：`serialized_worker %q workers[%d] must not set upstream; slices automatically chain from the preceding slice`）；
   - `applyModuleDefaults` 与 `skills.go`、`plan_refs.go` 对 `serialized_worker` 实施与 `dynamic_worker` 完全一致的模块单例依赖注入、技能路径重写与宿主机环境变量扫描；
   - 公开 `Value()`：`{ address, kind = "serialized_worker", name, url, work_branch, commit_sha, workers = map(worker_value), work_branches = list(string) }`。
2. **`RunActor` 串行递进状态机（`internal/actor/run/run_actor.go`）**：
   - 首次就绪时求值初始 `upstream`（固定 `InitialRepoURL`、`InitialRef`、`InitialBaseSHA`）与有序列表 `workers`（固化 `DynamicKeys = [item_0.Name, ..., item_{N-1}.Name]`）：
     - **当 `len(DynamicKeys) == 0`**：直接写入 `rec.RepoURL = InitialRepoURL, rec.WorkBranch = InitialRef, rec.CommitSHA = InitialBaseSHA` 并标记 `SUCCEEDED`；
     - **当 `len(DynamicKeys) > 0`**：按顺序检查下标 `idx = 0 .. N-1`：
       - 若 `inst[idx]` 尚未进入 `SUCCEEDED`（包括 `PENDING`、`QUEUED_SLOT`、`RUNNING`、`WAITING_HUMAN` 或正在执行 `after = [...]`）：
         - 若 `inst[idx].Status == StatusPending`，计算其起点：`idx == 0` 取 `(InitialRepoURL, InitialRef, InitialBaseSHA)`；`idx > 0` 取 `inst[idx-1]` 已发布的最终 `(RepoURL, WorkBranch, CommitSHA)`（若 `inst[idx-1].after` 经过了 `trap "github_pr"` 合并，此处拿到的天然就是合并进主干后的 `(base_branch, merge_commit_sha)`！），派发 `inst[idx]`；
         - **立即 `break` 循环**，严禁提前求值或派发 `idx+1` 及后续实例！
       - 当 `inst[N-1]`（含其 `after` 链）进入 `SUCCEEDED` 时，将 `inst[N-1]` 的最终 `(RepoURL, WorkBranch, CommitSHA)` 赋给父 `serialized_worker` 记录并标记父节点 `SUCCEEDED`。
3. **重跑（`RerunNode`）与返工级联规则**：
   - 若针对 `serialized_worker` 内第 `k` 片 `inst[k]` 发起 `RerunNode`（或 `inst[k]` 在 `after` 中 `rework` 回 `caller`）：
     - `inst[0 .. k-1]` 保持已完成状态不受影响（注意：若 `inst[k .. N-1]` 中有任何后续片已合入跨 Run 共享分支或已合并外部 PR，按既定不可逆保护返回冲突）；
     - `inst[k]` 仍以 `inst[k-1]` 的最终产出（`k == 0` 取初始 `upstream`）为基线重跑；`inst[k+1 .. N-1]` 自动级联重置回 `PENDING`（清空 `BaseSHA` 与 `AfterSteps`），待 `inst[k]` 新一轮完成后基于新基线依次重跑。

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/worker/spec/serialized_test.go` & `internal/planner/serialized_worker_test.go`**：
  - 正常解码 `serialized_worker` 并支持下游 `worker` / `merge` / `preserve` 直接写 `upstream = serialized_worker.impl`；
  - 缺 `upstream`、声明 `parallelism`、元素内写 `upstream`、重名 `name` 均精确报错。
- **`internal/actor/run/run_actor_test.go` & `run_integration_test.go`**：
  - **纯本地递进真 Git 集成测试**：第 0 片新建 `pkg/foo/foo.go`，第 1 片读取并修改 `pkg/foo/foo.go`（证明第 1 片真实拿到了第 0 片提交的文件！），最终 `serialized_worker.impl.commit_sha` 同时包含两片改动；
  - **含 `after` PR 合并递进测试**：第 0 片 `after` 的 `trap "github_pr"` 返回 `merge_commit_sha = "sha-pr1-merged"`，验证第 1 片启动时的 `BaseSHA` 精确等于 `"sha-pr1-merged"`，且在第 0 片的 `trap` 挂起期间第 1 片始终保持 `PENDING`；
  - **空列表与局部 `RerunNode` 测试**：`workers = []` 原样透传初始 `upstream`；重跑第 1 片保留第 0 片成果并级联重置第 2 片。
