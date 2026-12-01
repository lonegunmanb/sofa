# 分片 056：移除 `qc.sandbox` 属性并统一继承所属 `worker` 的 `sandbox`

## 1. 目标与边界

1. 从 `internal/worker/spec/qc.go` 与 `object_decode.go`（`dynamic_worker` / `serialized_worker` 的 `qc` 对象）中**彻底移除 `sandbox` 属性**（出现即按未知属性在 Plan 期报错，不保留兼容字段）。
2. 清理 `.sofaplan` 导出（`internal/planner/export.go`）、Apply 期求值（`internal/applyeval`）、凭据/宿主沙盒扫描（`internal/actor/config/plan_refs.go`、`internal/server/handlers.go`）及 `WorkerRunner` 中对 `QC.Sandbox` 的读取，使 `Gatekeeper` 与 `QC` 始终固定绑定所属 `worker.sandbox`（容器长驻共享机制由下一分片 `057` 独立实现，本分片仅收口 Schema 与绑定关系，严格控制改动面）。
3. 同步更新 `docs/hcl-contract.md`、`examples/copilot-agy-self-host/main.sofa.hcl`（移除多余的 `sandbox "qc_audit"` 声明或 `qc.sandbox` 引用）及受影响单测。

**前置依赖**：Stage 5（`055`）。

---

## 2. 涉及包与文件清单

- `internal/worker/spec/{qc.go,object_decode.go,deferred.go,json_codec.go,worker_test.go}`
- `internal/planner/{export.go,export_test.go,worker_test.go}`
- `internal/applyeval/{eval.go,eval_test.go}`
- `internal/worker/runner/{worker_runner.go,qc_settings_parity_test.go}`
- `docs/hcl-contract.md`、`examples/copilot-agy-self-host/{main.sofa.hcl,variables.sofa.hcl,README.md}`

---

## 3. 实现细则与防坑约束

1. **Schema 彻底剔除 `qc.sandbox`**：
   - 从 `qcAllowedAttrs`（`internal/worker/spec/qc.go`）与 `DecodeWorkerObject` 的 `qc` 允许键集合中删除 `"sandbox"`，并从 `QCConfig` 结构体中删除 `Sandbox cty.Value` 字段；
   - 在 `worker { qc { sandbox = ... } }` 或列表元素的 `qc = { sandbox = ... }` 中出现 `sandbox` 时，统一返回 `unsupported argument "sandbox" in qc block`；
   - `qc` 的其余可覆盖维度（`harness`、`model_provider`、`model`、`profile`、`reasoning_effort`、`permission`、`max_qc_rounds`、`max_gatekeeper_reworks`、`gatekeeper`、`criteria`、`skills`、`retry` 等）保持 100% 不变。
2. **`WorkerRunner` 与会话摘要收口**：
   - 在 `internal/worker/runner/worker_runner.go` 中移除 `resolveQCSandbox` 分支，`qcSandbox` 直接等于 `workSandbox`（`qcIsHost` 直接等于 `workIsHost`，不再存在“容器 Work + 宿主 QC”或“宿主 Work + 容器 QC”的跨沙盒混合分支，顺带消除了混合路径复杂度）；
   - `NodeActor` / `NodeSessionSummary` 中 `QCSession.Sandbox` 自动记录所属 `worker` 的 `sandbox` 名称，保持看板会话详情卡片展示不断裂。

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/worker/spec/worker_test.go`**：
  - `worker` 的 `qc {}` 块及 `dynamic_worker` / `serialized_worker` 元素内的 `qc = { ... }` 声明 `sandbox` 时在 Plan 期立即报错；
  - 省略 `sandbox`、仅覆盖 `qc.harness` / `qc.model_provider` / `qc.model` 时正常通过 Plan。
- **`internal/planner/export_test.go` & `internal/applyeval/eval_test.go`**：
  - `.sofaplan` 导出的 `qc` JSON/cty 结构不再含 `sandbox` 键，Apply 期求值无回归。
- **`internal/worker/runner/qc_settings_parity_test.go`**：
  - 验证 `QC` 与 `Gatekeeper` 100% 继承 `worker.sandbox` 配置，且 `examples/copilot-agy-self-host` 通过 `sofa plan` 校验。
