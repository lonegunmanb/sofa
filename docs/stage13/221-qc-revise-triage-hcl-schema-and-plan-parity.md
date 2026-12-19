# 分片 221：`qc.revise_triage` HCL Schema、Plan/ApplyEval/Diverge 全链路与 `nib` 凭据采集

> **关联 Issue**：[#127](https://github.com/lonegunmanb/sofa/issues/127)（基于 Critic 终审通过的 Design Revision v2）
> **所属阶段**：Stage 13 阶段 I（QC 可靠性与可观测性增强，编号避开 Stage 14 `232`–`252`）
> **前置依赖**：`219`、`220`（已在 `main` 合入）
> **工作量预算**：`C=3, B=2, L=2, S=2, G=1 => SWU=10`（上限 `<=12`）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  完成 `qc { revise_triage { ... } }` 可选配置块的 HCL 解码、继承与校验、`plan`/`applyeval`/`diverge` 序列化与求值全链路、以及 `nib` 分布式执行场景下的凭据与 provider 地址采集（**本片不含 LLM HTTP 客户端与 `WorkerRunner` 执行钩子**，分别由 `222` 和 `223` 完成）：
  1. 在 `internal/worker/spec/` 新增 `QCReviseTriageSpec` 结构体与 `qc { revise_triage { ... } }` 嵌套块解码（**块存在即启用、省略即禁用，不再提供 `enabled` 属性**；支持 `model_provider`、`model`、`reasoning_effort`、`timeout` 默认 `"60s"` 限 `[5s, 5m]`、`max_output_tokens` 默认 `2048` 限 `[256, 16384]`；支持 `dynamic "revise_triage"` 条件开关，0 元素禁用、1 元素启用、超过 1 个块报错 `qc supports at most one revise_triage block`）；
  2. 新增 `EffectiveReviseTriageSettings(worker Config)`：严格按 `revise_triage -> qc -> worker` 继承（绝不继承 `arbitrator`），尊重 `qc.ModelProviderSet`——当 `qc { model_provider = null }` 显式清空且 `revise_triage` 启用但未自带 `model_provider` 时，必须在 Plan/Apply 阶段直接报错；对未知 deferred `revise_triage.model_provider`，须参照 `decodeQCArbitrator` (`qc.go:404`) 置 `*deferred = true` 延迟到 `applyeval` 校验；
  3. 完整打通 `deferred.go`、`object_source.go`（**同时覆盖 `writeQCBlock` 与 `writeAnonymousNestedBlocks` 两处**，确保 `dynamic_worker`/`serialized_worker` 不静默丢块）、`json_codec.go`、`internal/planner/export.go`、`internal/applyeval/eval.go`、`internal/diverge/export_hcl.go`、`internal/diverge/merge_eval.go`（`qcSelfValue` 暴露 `self.qc.revise_triage`）及 `internal/worker/runner/plan_provider_rehydrate.go`（`collectActiveProviderSecretRefs`）；
  4. 必选接线：`internal/actor/run/nib_task_bridge.go` 的 `effectiveNibProviderAddresses` 在 `worker.QC.ReviseTriage != nil && ModelProviderSet` 时采集其 `ModelProvider` 地址，确保独立 `nib` worker 自动获得 `SecretScopeLLMProxy` 凭据与上游白名单。
- **严禁触碰的禁区**：
  - 严禁修改任何 `nib/actor/*`、`internal/actor/gen/*` 或 TLA+ 规格/证明文件；
  - 严禁触碰 `internal/actor/run/` 除 `nib_task_bridge.go` `effectiveNibProviderAddresses`（及对应单测）之外的状态机逻辑；
  - 严禁在本片实现 `internal/llmclient` 或 `WorkerRunner` 运行期调用（留给 `222`/`223`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 精确修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/worker/spec/qc.go` | 定义 `QCReviseTriageSpec` 及常量（`DefaultReviseTriageTimeout = 60s`、`Min = 5s`、`Max = 5m`、`DefaultMaxOutputTokens = 2048`、`Min = 256`、`Max = 16384`）；解码 `revise_triage {}` 并处理 deferred `model_provider` (`*deferred = true`) |
| Modify | `internal/worker/spec/session_settings.go` | 新增 `EffectiveReviseTriageSettings`（严格尊重 `qc.ModelProviderSet`，当 `qc { model_provider = null }` 且 `revise_triage` 无自有 `model_provider` 时返回空并触发校验失败） |
| Modify | `internal/worker/spec/deferred.go`、`internal/worker/spec/object_source.go`、`internal/worker/spec/json_codec.go` | 补齐 `revise_triage` 在延迟模板、`writeQCBlock` + `writeAnonymousNestedBlocks`（`object_source.go:167` 与 `:248`）及 JSON 编解码中的对称支持 |
| Modify | `internal/planner/export.go`、`internal/applyeval/eval.go` | Plan 快照导出与 Apply 期动态求值校验（含 `dynamic_worker`/`serialized_worker`） |
| Modify | `internal/diverge/export_hcl.go`、`internal/diverge/merge_eval.go` | `diverge` HCL 导出与 `qcSelfValue` 暴露 `self.qc.revise_triage` |
| Modify | `internal/worker/runner/plan_provider_rehydrate.go` | 将 `revise_triage` 有效 `model_provider` 纳入 `collectActiveProviderSecretRefs` 与 provider rehydration |
| Modify | `internal/actor/run/nib_task_bridge.go` | `effectiveNibProviderAddresses` 纳入启用的 `worker.QC.ReviseTriage.ModelProvider` |
| Add/Modify | `internal/worker/spec/qc_revise_triage_test.go`、`internal/diverge/`、`internal/actor/run/` 对应单测 | 覆盖块存在性语义、`enabled` 未知属性拒绝、`dynamic "revise_triage"` 0/1/>1 展开、默认值、边界值拒绝、`qc { model_provider = null }` 报错、deferred 延迟求值、`dynamic_worker`/`diverge` 往返及 `effectiveNibProviderAddresses` 采集 |

---

## 3. 核心契约与验收标准

1. 未配置 `revise_triage {}` 时，Plan/JSON/Diverge 输出与现状完全字节/语义兼容（零破坏）。
2. `timeout` 超出 `[5s, 5m]` 或 `max_output_tokens` 超出 `[256, 16384]` 在 Plan/Apply 期直接报错拒绝；未知属性 `enabled` 在 Plan/Apply 解码期报错 `unsupported argument "enabled"`；`revise_triage` 块缺失（包括 `dynamic "revise_triage"` 0 元素展开）时禁用并跳过 `model_provider` 必填检查。
3. `qc { model_provider = null; revise_triage {} }`（未自带 `model_provider`）必在 Plan/Apply 期报错；`revise_triage { model_provider = model_provider.fast; model = "..." }` 在 `dynamic_worker`、`diverge`、`plan_provider_rehydrate` 与 `nib_task_bridge.go` 全链路无遗漏。
4. `CGO_ENABLED=0 go test -count=1 ./internal/worker/spec/... ./internal/planner/... ./internal/applyeval/... ./internal/diverge/... ./internal/worker/runner/... ./internal/actor/run/...`、`golangci-lint` 及 `go run ./scripts/check-go-quality.go` 全绿。
