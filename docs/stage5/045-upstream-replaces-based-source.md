# 分片 045：统一 `UpstreamRef` 契约并在 `worker` 与 `merge` 中用 `upstream` 彻底替代 `based_source`

## 1. 目标与边界

1. 在 `internal/spec` 中定义统一的 `UpstreamRef` 解析与校验模型，支持直接传入代码产出块对象（`source`、`worker`、`dynamic_worker` 实例、`merge`，以及透传上述结构的 `module` 输出）和显式兜底对象 `{ source = source.<name>, ref = "<branch_or_tag>" }`。
2. 为 `worker`（含 `dynamic_worker` 实例项）与 `merge` 的公开 `Value()` / `applyeval` 运行时对象补齐确定性的 `"url"` 属性（`cty.String`），使所有代码产出块具备统一的 `{ kind, url, branch/work_branch, commit_sha }` 读取契约。
3. 在 `internal/worker/spec` 与 `internal/merge/spec` 中将必填属性 `based_source` **彻底替换为 `upstream`**（移除 `based_source` 白名单，声明 `based_source` 时报未知参数错误，绝不保留兼容别名）。
4. 更新 `.sofaplan` 导出/展示（`internal/planner/export.go`、`internal/plan/display.go`）、Apply 期求值（`internal/applyeval`）、`RunActor` 起点 SHA 解析（`internal/actor/run`）与凭据扫描（`internal/actor/config/plan_refs.go`），并同步更新全仓现有测试、`docs/hcl-contract.md`、`README.md` 与 `examples/` 中的 `based_source` 用法。

**前置依赖**：Stage 5（`044`，已完成）。

---

## 2. 涉及包与文件清单

- `internal/spec/{upstream_ref.go,upstream_ref_test.go}`（新增）
- `internal/worker/spec/{schema.go,deferred.go,dynamic.go,worker_test.go,dynamic_test.go}`
- `internal/merge/spec/{schema.go,schema_test.go}`
- `internal/planner/{config.go,export.go,export_test.go,worker_test.go,dynamic_worker_merge_test.go}`
- `internal/plan/{display.go,plan_test.go}`
- `internal/applyeval/{context.go,eval.go,eval_test.go}`
- `internal/actor/config/{plan_refs.go,config_test.go}`
- `internal/actor/run/{run_actor.go,run_actor_test.go,run_test.go,run_integration_test.go}`
- `docs/hcl-contract.md`、`README.md`、`readme-en.md`、`examples/copilot-agy-self-host/main.sofa.hcl`

---

## 3. 实现细则与防坑约束

1. **`UpstreamRef` 双形态解码规则（`internal/spec/upstream_ref.go`）**：
   - 定义 `ResolvedUpstream{ URL string, Ref string, CommitSHA string, SourceAddr string }` 与 `UpstreamSpec{ Value cty.Value, Expression string, URL string }`。
   - Plan 期与 Apply 期共用同一校验函数 `ParseUpstreamValue(val cty.Value, scope string)`：
     - 拒绝 `null`、原始 `string`（如旧写法 `source.repo.branch` 必须明确报错提示直接传块 `upstream = source.repo`）、数字、布尔与列表；
     - **形态 A（代码产出块对象）**：对象含已知字符串 `kind` 且属于 `"source" | "worker" | "merge"`（后续 Stage 9 扩 `"serialized_worker"`），或为 `dynamic_worker` 的单个 worker 元素对象（含 `work_branch` 与 `commit_sha`）：
       - `kind == "source"`：读取已知 `url` 与 `branch`，`commit_sha` 为 Apply 期解析的 `cty.String`；
       - `kind == "worker" | "merge"`（及 `dynamic_worker` 实例）：读取 `url`、`work_branch` 与 `commit_sha`；若某历史/模块透传对象不含已知 `url`，回退至 AST 遍历或单 Root `source` 推导；
     - **形态 B（显式分支/Tag 兜底对象）**：严格仅含 `source` 与 `ref` 两个键（多键或少键立即报错）：
       - `source` 必须是通过 `ValidateBlockReference(..., "source", ...)` 校验的 `source` 块对象，从中提取 `URL` 与 `Address`；
       - `ref` 必须是非空字符串（已知时通过 `ValidateBranchName(ref)` 校验，允许指向远端分支或 Tag 名）。
     - **形态 C（Apply 期才已知的动态值，`cty.DynamicPseudoType`）**：仅当表达式来自 `module.<name>.<output>`、延迟 `local` 或受控函数调用（如三元表达式）且 `!val.IsKnown()` 时在 Plan 期放行，Apply 期求值后再次走形态 A/B 强校验。
2. **统一暴露 `"url"` 属性**：
   - `WorkerBlock.Values()`、`DynamicWorkerBlock` 的 `workerItemType`、`MergeBlock.ExecuteDuringPlan()` 以及 `applyeval` 的 `buildWorkerValue` / `buildMergeValue` 均新增 `"url": cty.StringVal(sourceURL)`（未知时为 `cty.UnknownVal(cty.String)`），使下游 `worker` 串联 `worker` / `merge` 时无需再靠 AST 猜仓库地址。
3. **`RunActor` 起点解析直接消费 `CommitSHA`（`internal/actor/run/run_actor.go`）**：
   - 当 Apply 期求值出的 `ResolvedUpstream.CommitSHA` 非空时（例如上游 `worker`、`merge` 或已ピン定的 `source`），`prepareWorkerDispatchLocked` 与 `reconcileMergeNodeLocked` **直接使用该精确 `CommitSHA`** 作为 `BaseSHA`（无需再按分支名反查节点表）；
   - 当形态 B `{ source = source.repo, ref = "v1.2.0" }` 的 `CommitSHA` 为空时，携带 `source.repo` 对应的认证凭据调用 `GitAdapter.ResolveBranchSHA(ctx, url, ref, auth)` 解析并固定 `BaseSHA`（底层 `git ls-remote <url> <ref>` 原生支持分支与 Tag；若为轻量/附注 Tag 需确保解析到目标 commit SHA `^{}`）。
   - 保持内部 Actor/Daemon RPC 载荷中的底层字段（`RepoURL`、`BasedSource` 存 `Ref` 名供分支溯源日志使用、`BaseSHA`）语义稳定，缩小无关执行器改动面。

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/spec/upstream_ref_test.go`**：
  - 接受 `source`、`worker`、`dynamic_worker.x.workers["k"]`、`merge` 对象及 `{ source = source.repo, ref = "release/1.0" }`；
  - 拒绝裸字符串（如 `"main"` 或 `source.repo.branch`）、`null`、传入 `sandbox`/`harness` 等非代码产出块、兜底对象缺字段/多未知字段或非法 `ref` 名称（含 `..`、空白、`-` 开头等）。
- **`internal/worker/spec/worker_test.go` & `internal/merge/spec/schema_test.go`**：
  - 声明旧属性 `based_source` 立即报 `unsupported argument "based_source"`；缺 `upstream` 报必填错误；
  - 多 `source` 仓库配置下，跨仓库引用与同仓串联均通过 `.url` 精确推导 `SourceURL`。
- **`internal/applyeval/eval_test.go` & `internal/actor/run/run_actor_test.go`**：
  - `source.repo → worker.plan → worker.impl → merge.integrate` 全链路通过 `upstream` 精确传递 `CommitSHA`；
  - `{ source = source.repo, ref = "v1.0.0" }` 兜底写法正确通过 `GitAdapter.ResolveBranchSHA` 解析远端引用并携带对应 `source` 凭据。
