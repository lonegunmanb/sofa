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
  3. `.sofaplan` 导出 `qc.arbitrator`（含解析后的完整 `ArbitratorConfig` 快照或地址引用，保证 `WorkerRunner` 离线可读）；
  4. `internal/applyeval` 与 `internal/diverge` 完整透传与反向导出 `qc.arbitrator`（含 `self.qc` 支持）。
- **严禁触碰的禁区**：
  - **严禁**改变 `qc.arbitrator == null`（或省略）时的任何默认行为（`max_qc_negotiation_rounds` 仍默认为 `10`）；
  - **严禁**修改 `internal/session/*`、`internal/sandbox/*`、`internal/worker/runner/*`、`internal/actor/*`、`web/*`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/worker/spec/qc.go` | `qcAllowedAttrs` 加入 `"arbitrator"`；`QCConfig` 新增 `Arbitrator cty.Value`、`ArbitratorAddr string`、`ArbitratorConfig *arbitratorspec.ArbitratorConfig`、`MaxQCNegotiationRoundsSet bool`；实现 `decodeQC` 中的 `arbitrator` 解码与 `max_qc_negotiation_rounds` 省略→`0` / 显式 `>0` 报错逻辑 |
| Modify | `internal/worker/spec/object_decode.go`、`json_codec.go` | 对象式 `qc = { ... }`（供 `dynamic_worker` / `serialized_worker`）同步支持 `arbitrator` 键及 `MaxQCNegotiationRoundsSet` 标记；JSON 编解码无损往返 |
| Modify | `internal/worker/spec/schema.go` | 在 `WorkerBlock.ExecuteDuringPlan`（以及 `dynamic.go` / `serialized.go` 静态元素校验）中调用统一的跨块校验函数 `ValidateQCArbitrator(scope, workerCfg, qcCfg, arbitratorCfg)` |
| Modify | `internal/planner/export.go` | `encodeWorkerConfig` 导出 `qc.arbitrator`（地址字符串）与 `qc.arbitrator_config`（内联快照，供 `WorkerRunner` 无需再查 DAG） |
| Modify | `internal/applyeval/eval.go` | `EvalReadyWorker` / `EvalDynamicWorkerList` / `EvalSerializedWorkerList` 延迟展开时同样解析并执行 `ValidateQCArbitrator` |
| Modify | `internal/diverge/merge_eval.go`、`export_hcl.go` | `fillWorkerSelf` 与 HCL 反向导出支持 `qc.arbitrator` |
| Modify | `internal/worker/spec/worker_test.go`、`dynamic_test.go`、`serialized_test.go` | 覆盖全部 5 项 Plan 期正反例 |
| Modify | `internal/planner/arbitrator_test.go`、`internal/applyeval/eval_test.go`、`internal/diverge/export_hcl_test.go` | `.sofaplan` 往返、延迟展开校验与 `diverge` 导出测试 |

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
10. `dynamic_worker` / `serialized_worker` 静态元素与延迟 `applyeval` 元素均执行相同校验；
11. `diverge` 导出带 `qc.arbitrator` 的节点能够无损还原 HCL 引用。

运行红灯验证：
```powershell
go test ./internal/worker/spec/... ./internal/planner/... ./internal/applyeval/... ./internal/diverge/... -count=1
```

### 3.3 Step 2（Green）& Step 3（Verify & Commit）

实现上述修改后执行：
```powershell
gofmt -w internal/worker/spec internal/planner internal/applyeval internal/diverge
go vet ./...
go test ./... -count=1
```
全绿后原子 `git commit` & `git push`。
