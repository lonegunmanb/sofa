# 分片 153：`qc.arbitrator` 绑定、Plan 期三方异构/禁协商校验、`applyeval` 与 `diverge` 支持

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [qc-duo-review-arbitration-design.md](./qc-duo-review-arbitration-design.md) §3.2。
> **前置依赖**：分片 `152`（`internal/arbitrator/spec` 已合并）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：
  1. 在 `worker { qc { ... } }` 以及 `dynamic_worker` / `serialized_worker` 单元素对象式 `qc = { ... }` 中新增可选属性 **`arbitrator`**（默认值 `null`）；
  2. 当 `qc.arbitrator != null` 时，在 Plan 期与 Apply 期（含延迟展开的 `dynamic_worker` / `serialized_worker`）强制执行 5 项硬校验：
     - 引用目标必须是 `arbitrator` 块；
     - 强制禁用 Worker ↔ QC 商议：省略 `max_qc_negotiation_rounds` 自动归 `0`；显式写 `0` 允许；显式写 `> 0` 直接报错；
     - `qc.criteria` 必须非空；
     - `qc.max_qc_rounds >= arbitrator.trigger_after_round + 1`；
     - 有效解析后的 `(harness_name, model)` 在 `qc`、`expert1`、`expert2` 三者间**两两互不相同**；
  3. `.sofaplan` 导出 `qc.arbitrator` 与内联快照 `qc.arbitrator_config`，并在 `internal/plan/skills.go` 同步重写内联 `qc.arbitrator_config.{expert1,expert2}.skill_directories`，确保分布式远程 Worker 正常加载专家技能目录；
  4. `internal/actor/config/plan_refs.go` 零信任引用收集补齐：`referencedBlockAddress` 支持三段式 `"arbitrator"`，`collectWorkerRefs` 递归提取 `qc.arbitrator` / `qc.arbitrator_config.{expert1,expert2}` 的 `harness`、`model_provider`、`tool_ids`，确保异构专家拿到 API Key / 环境变量且日志脱敏不漏检；
  5. `internal/worker/spec/deferred.go`（`writeDeferredQC` 增 `max_qc_negotiation_rounds_set` 标记且存在 `arbitrator` 时严禁注入默认 `10`）、`internal/applyeval`（含 `context.go` 变量表注册）与 `internal/diverge`（含 `types.go` 符号表与 `merge_eval.go` 在 `BasicConfig` 解码后显式执行 `ValidateQCArbitrator` 防绕过）完整支持 `qc.arbitrator`。
- **严禁触碰的禁区**：
  - **严禁**改变 `qc.arbitrator == null`（或省略）时的任何默认行为（`max_qc_negotiation_rounds` 仍默认为 `10`）；
  - **严禁**修改 `internal/session/*`、`internal/sandbox/*`、`internal/worker/runner/*`、`NodeActor`/`RunActor`/`MergeActor`/`ProcessRegistryActor`、`web/*`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/worker/spec/qc.go` | `qcAllowedAttrs` 加入 `"arbitrator"`；`QCConfig` 新增 `Arbitrator cty.Value \`json:"-"\``（或由 `json_codec.go` 用 `*wireCtyValue` 遮蔽）、`ArbitratorAddr string`、`ArbitratorConfig *arbitratorspec.ArbitratorConfig`、`MaxQCNegotiationRoundsSet bool`；`decodeQC` **按求值后的 `cty.Value` 对象**（校验 `kind == "arbitrator"` 并提取 `address`，**严禁**检查 AST `Expr.Variables()` 根名，以免 `dynamic_worker`/`serialized_worker` 合成变量 `__sofa_leaf_N` 误报）解码 `arbitrator`，并实现 `max_qc_negotiation_rounds` 省略→`0` / 显式 `>0` 报错逻辑 |
| Modify | `internal/worker/spec/object_decode.go`、`object_source.go`、`json_codec.go` | 对象式 `qc = { ... }`（供 `dynamic_worker` / `serialized_worker`）同步支持 `arbitrator` 键及 `MaxQCNegotiationRoundsSet` 标记；`json_codec.go`（`QCConfig` 自定义 `MarshalJSON`/`UnmarshalJSON`）正确处理 `Arbitrator`（`json:"-"` 或 `*wireCtyValue` 遮蔽，保证 `json_codec_test.go` 往返无损） |
| Modify | `internal/worker/spec/deferred.go` | `writeDeferredQC` 参照 `max_gatekeeper_reworks_set` 模式写入 `max_qc_negotiation_rounds_set`，且当 `qc` 声明了 `arbitrator` 时**严禁**注入默认 `max_qc_negotiation_rounds = 10` |
| Modify | `internal/worker/spec/schema.go`、`dynamic.go`、`serialized.go` | 扩展 `ModuleRegistry` 接口增加 `LookupArbitrator(addr string) (*arbitratorspec.ArbitratorConfig, bool)`；在 `WorkerBlock.ExecuteDuringPlan` 及 `dynamic.go` / `serialized.go` 静态元素校验中调用 `ValidateQCArbitrator` |
| Modify | `internal/planner/config.go`、`export.go`、`internal/plan/skills.go` | `planner/config.go` 实现 `LookupArbitrator`；`encodeWorkerConfig` 导出 `qc.arbitrator`（地址）与 `qc.arbitrator_config`（内联快照）；`plan/skills.go` 同步重写内联 `qc.arbitrator_config.{expert1,expert2}.skill_directories` |
| Modify | `internal/actor/config/plan_refs.go` | `referencedBlockAddress` 加入 `"arbitrator"`；`collectWorkerRefs` 遍历 `qc.arbitrator` 与内联 `qc.arbitrator_config.{expert1,expert2}` 收集 `harness`、`model_provider`、`tool_ids` 凭据与脱敏键 |
| Modify | `internal/applyeval/context.go`、`eval.go` | `context.go`（`BuildEvalContext` / `parseNodeAddress`）注入 `arbitrator.<type>.<name>` 变量表；`eval.go` 在延迟展开时解析并执行 `ValidateQCArbitrator` |
| Modify | `internal/diverge/types.go`、`merge_eval.go`、`export_hcl.go` | `types.go`（`AvailableSymbols`/`SymbolsFromPlan`）纳入 `arbitrator`；`merge_eval.go` 的 `decodeNodeHCL` 在 `BasicConfig` 解码后显式解析并调用 `ValidateQCArbitrator`（防止 `diverge` 绕过异构/禁协商校验）；`fillWorkerSelf` 与 `export_hcl.go` 支持 `qc.arbitrator` |
| Modify | `internal/worker/spec/worker_test.go`、`dynamic_test.go`、`serialized_test.go` | 覆盖全部 5 项 Plan 期正反例及 `deferred.go` 延迟表达式不误注入 `10` 测试 |
| Modify | `internal/planner/arbitrator_test.go`、`internal/actor/config/plan_refs_test.go`、`internal/applyeval/eval_test.go`、`internal/diverge/export_hcl_test.go` | `.sofaplan` 往返、异构专家凭据最小权限提取、延迟展开校验与 `diverge` 覆写强校验测试 |

---

## 3. 核心契约与保姆级 TDD 执行步骤

### 3.1 统一校验函数契约（`internal/worker/spec/qc.go`）

```go
// ValidateQCArbitrator validates all cross-block invariants when qc.ArbitratorConfig != nil.
// effectiveQCHarness and effectiveQCModel are the resolved harness name and model of QC
// (inheriting from owning worker when omitted on qc).
func ValidateQCArbitrator(
    scope string,
    effectiveQCHarness string,
    effectiveQCModel string,
    qc *QCConfig,
) error
```

校验顺序（严格按此顺序执行，保证报错确定性）：
1. 若 `qc == nil || qc.ArbitratorConfig == nil` → 返回 `nil`；
2. 若 `qc.MaxQCNegotiationRoundsSet && qc.MaxQCNegotiationRounds > 0` → 返回 `fmt.Errorf("%s: qc max_qc_negotiation_rounds must be 0 or omitted when arbitrator is configured", scope)`；
3. 若 `!qc.MaxQCNegotiationRoundsSet` → 将 `qc.MaxQCNegotiationRounds = 0`（省略自动禁用协商）；
4. 若 `!hasNonEmptyQCCriteria(qc.Criteria)` → 返回 `fmt.Errorf("%s: qc arbitrator requires non-empty qc criteria", scope)`；
5. `duo := qc.ArbitratorConfig.DuoReview`：若 `qc.MaxQCRounds < duo.TriggerAfterRound + 1` → 返回 `fmt.Errorf("%s: qc max_qc_rounds (%d) must be at least trigger_after_round + 1 (%d) when arbitrator is configured", scope, qc.MaxQCRounds, duo.TriggerAfterRound+1)`；
6. 三方 `(harness, model)` 两两比对（`strings.TrimSpace` 归一化）：
   - `pair(qc) == pair(expert1)` → `fmt.Errorf("%s: qc arbitrator %q expert1 (%s, %s) must differ from qc (%s, %s)", ...)`；
   - `pair(qc) == pair(expert2)` → `fmt.Errorf("%s: qc arbitrator %q expert2 (%s, %s) must differ from qc (%s, %s)", ...)`；
   - `pair(expert1) == pair(expert2)` → `fmt.Errorf("%s: qc arbitrator %q expert1 and expert2 must not use identical (harness, model): (%s, %s)", ...)`。

### 3.2 Step 1（Red）：编写失败单测

1. `qc` 省略 `arbitrator` 或写 `arbitrator = null` → `MaxQCNegotiationRounds` 仍为默认 `10`，完全不触发仲裁校验；
2. `qc { arbitrator = arbitrator.duo_review.default }` 且省略 `max_qc_negotiation_rounds` → Plan 成功，且导出后 `max_qc_negotiation_rounds == 0`；
3. `qc { arbitrator = arbitrator.duo_review.default; max_qc_negotiation_rounds = 0 }` → Plan 成功；
4. `qc { arbitrator = arbitrator.duo_review.default; max_qc_negotiation_rounds = 2 }` → Plan 失败，命中 `max_qc_negotiation_rounds must be 0 or omitted`；
5. `qc { arbitrator = worker.other }` → Plan 失败，命中 `qc arbitrator must reference an arbitrator block`；
6. 仅声明 `gatekeeper` 而省略 `criteria` → Plan 失败，命中 `qc arbitrator requires non-empty qc criteria`；
7. `trigger_after_round = 2` 且 `max_qc_rounds = 2` → Plan 失败，命中 `must be at least trigger_after_round + 1 (3)`；
8. `expert1` 与 `qc` 的 `(harness, model)` 相同（含 `qc` 继承 `worker` 的情况）→ Plan 失败；
9. `expert1` 与 `expert2` 的 `(harness, model)` 相同 → Plan 失败；
10. `dynamic_worker` / `serialized_worker` 静态元素与含上游未知引用的延迟 `worker`（`writeDeferredQC` + `applyeval`）均通过测试，且不误注入 `max_qc_negotiation_rounds = 10`；
11. `ConfigActor` `plan_refs_test.go`：断言异构 `expert1`/`expert2` 的独立 `harness.env_refs` 与 `model_provider.api_key_ref` 均被纳入节点零信任授权与脱敏集合；
12. `diverge` 导出与覆写测试：合法 `qc.arbitrator` 无损导出，非法覆写（如 `diverge` 将 `qc.model` 改为与 `expert1.model` 相同或设 `max_qc_negotiation_rounds = 5`）被明确拒绝。

运行红灯验证：
```powershell
go test ./internal/worker/spec/... ./internal/plan/... ./internal/planner/... ./internal/actor/config/... ./internal/applyeval/... ./internal/diverge/... -count=1
```

### 3.3 Step 2（Green）& Step 3（Verify & Commit）

实现上述修改后执行：
```powershell
gofmt -w internal/worker/spec internal/plan internal/planner internal/actor/config internal/applyeval internal/diverge
go vet ./...
go test ./... -count=1
```
全绿后原子 `git commit` & `git push`。
