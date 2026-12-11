# 分片 189：`RunActor` 前置解耦（抽离 `MergeActor` / `publication` / `diverge` / Git 钩子）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-substrate-extraction-design.md](./nib-substrate-extraction-design.md)（尤其 §4.4 `RunHooks`）。
> **前置依赖**：`188`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 在 `internal/actor/run` 内完成**纯解耦重构**（本片暂不搬文件）：
     - 引入 `RunHooks` 接口（`DispatchDomainNode`、`CleanupRunResources`、`BuildNodeOutputValue`、`EvalDynamicExpansion`、`EvalAfterConfig`、`HandleDomainCallback`）；
     - 将 `MergeActor` 入队/回调、`actor/gen/publication`、`diverge` 分叉克隆、`PendingGitOp` / `TaskDispatcher`、`applyeval` 表达式求值与 Git 分支清理全部抽离至 `SofaRunHooks` 适配器；
     - 彻底移除 `internal/actor/run` 通用编排代码对 `internal/actor/merge`、`internal/actor/gen/publication`、`internal/diverge`、`internal/git`、`internal/applyeval`、`internal/worker/runner`、`internal/worker/spec` 的直接 import；
     - 保持 `RunActor` 持久状态、REST 投影 `NodeRunSummary` JSON 字段与 `<10ms` 纯 reducer 回调语义 100% 向后兼容。
- **严禁触碰的禁区**：
  - 本片**不**将 `internal/actor/run` 迁入 `nib/`（留给 `190`）；
  - 严禁修改 `MergeActor`、`diverge`、协作暂停排队恢复、`after` 链串行或 `DeleteRun` 异步 reminder 行为。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/actor/run/*.go` | 引入 `RunHooks` 接口，将 `merge`/`publication`/`diverge`/`git`/`applyeval` 调用统一收口到钩子 |
| Create | `internal/actor/run/sofa_hooks.go`（或 `internal/sofaorchestrator/`） | 实现 `SofaRunHooks` 并在 `server_cmd.go` / 测试装配处注入 |

---

## 3. 核心契约与验收标准

1. `internal/actor/run` 核心调度文件不再直接依赖 `internal/actor/merge`、`internal/actor/gen/publication`、`internal/diverge`、`internal/git`、`internal/worker/runner`。
2. `internal/actor/run` 与 `internal/server` 全量单测/集成测试（含 `Merge`、`SerializedWorker`、`DynamicWorker`、`Diverge`、`Pause/Resume`、`After` 链、`DeleteRun`）100% 通过。
3. 门禁验收：`go run scripts/check-go-quality.go` 全绿，且 `nibboundary ./nib/...` 零告警。
