# Stage 5 特性：QC 意见分级（`blocker` / `suggestion`）、持久化评审历史与 `max_qc_negotiation_rounds` Schema

> **优先级**：**P0（紧接 `bugfix-checkpoint-threshold-50-calls-or-20m`，为 `feature-qc-negotiation-phase-and-gates` 奠定账本与 Schema 基础）**
> **编号**：`feature-qc-severity-and-review-ledger`
> **适用前置**：`047`（已合入 `main`）
> **面向开发与 QC Agent 的强制约束**：
> - 严禁在本切片中混入商议阶段（Negotiation Phase）状态机或工具锁逻辑（属于下一微切片 `feature-qc-negotiation-phase-and-gates`）；本切片严格聚焦 **QCLedger 分级 + 持久化评审历史 + `max_qc_negotiation_rounds` HCL/Plan Schema**。
> - 严禁跳过 Red → Green TDD；对既有未携带 `severity` 的旧快照反序列化必须保持向后兼容（自动视为 `"blocker"`）。

---

## 1. 背景与目标

当前 `QCLedger`（[internal/session/qc_ledger.go](../../internal/session/qc_ledger.go#L12-L45)）把所有 QC issue 视作同等阻塞项：
- 只要存在任意 1 条 open issue，无论是一行文档措辞建议还是严重生产 bug，都会阻止 `sofa_qc_submit_verdict("pass")` 并触发整轮返工；
- 跨轮次、跨 epoch 缺乏结构化的“历次评审意见历史”格式化注入，导致 Worker 难以横向比对历轮 QC 意见是否前后矛盾；
- `qc {}` 块尚未提供 `max_qc_negotiation_rounds` 配置项。

本切片交付三项清晰能力：
1. **`severity: "blocker" | "suggestion"` 分级**：仅未关闭的 `blocker` 阻止 `pass`，`suggestion` 为非阻塞建议。
2. **持久化评审历史（QC Review Ledger）**：在 `QCIssue` 上记录轮次、级别、状态与协商轨迹字段，通过 `QCLedger.Snapshot()` / `Restore()` 跨轮次、跨 epoch 持久保留，并提供 `FormatHistoryForPrompt()` 供 Work / QC 提示词注入。
3. **`max_qc_negotiation_rounds` HCL & `.sofaplan` Schema**：在 `qc {}` 块与 `dynamic_worker` 对象式 `qc = { ... }` 中新增可选正整数 `max_qc_negotiation_rounds`（默认 **`10`**）。

---

## 2. 冻结设计契约

### 2.1 `internal/session/qc_ledger.go` — 分级与评审历史模型
1. **常量与类型**：
   ```go
   const (
       QCSeverityBlocker    = "blocker"
       QCSeveritySuggestion = "suggestion"
   )

   // QCNegotiationEntry records one Worker/QC exchange on a specific issue.
   type QCNegotiationEntry struct {
       Round     int    `json:"round"`
       Actor     string `json:"actor"`  // "worker" | "qc"
       Action    string `json:"action"` // "accept" | "dispute" | "uphold" | "withdraw" | "downgrade"
       Rationale string `json:"rationale"`
   }
   ```
2. **扩展 `QCIssueInput` 与 `QCIssue`**：
   - `QCIssueInput` 新增 `Severity string`（json `"severity,omitempty"`）：
     - 合法值：`""`（默认视为 `"blocker"`，兼容旧测试与省略调用）、`"blocker"`、`"suggestion"`；其他值原子拒绝报错！
   - `QCIssue` 新增：
     ```go
     Severity           string               `json:"severity"` // "blocker" | "suggestion"
     OpenedRound        int                  `json:"opened_round,omitempty"`
     NegotiationHistory []QCNegotiationEntry `json:"negotiation_history,omitempty"`
     ```
   - `QCLedger` 新增 `SetCurrentRound(round int)`（记录新开 issue 所属的 QC 轮次 `OpenedRound`）。
3. **阻塞判定与方法**：
   - `OpenBlockerIssuesSnapshot() []QCIssue`：仅返回 `!Resolved && Severity == QCSeverityBlocker` 的 issue 列表；
   - `OpenIssuesSnapshot() []QCIssue`：仍返回所有 `!Resolved` 的 issue（含 `blocker` 与 `suggestion`，保持既有监控/展示语义）；
   - **`SubmitVerdict` 校验变更**：
     - 当 `decision == "pass"`：仅检查 `len(OpenBlockerIssuesSnapshot()) == 0`！若仅剩未关闭的 `suggestion` 而无未关闭的 `blocker`，**允许 `pass`**！
     - 当 `decision == "revise"`：要求 `len(OpenBlockerIssuesSnapshot()) >= 1`（不能只靠 `suggestion` 打回返工！）。
   - **降级/撤回辅助方法**（为下一切片协商阶段预留，本切片先完成纯账本逻辑与单测）：
     - `DowngradeIssue(id, rationale string) (QCIssue, error)`：将未关闭的 `blocker` 降级为 `suggestion`（同时追加 `QCNegotiationEntry{Actor: "qc", Action: "downgrade", Rationale: rationale}`）；
     - `AppendNegotiation(id string, entry QCNegotiationEntry) error`：为指定 issue 原子追加一条协商记录；
   - **向后兼容 `Restore(raw []byte)`**：反序列化旧快照时，若 `issue.Severity == ""` 自动归一化为 `"blocker"`。
   - **格式化注入 `FormatHistoryForPrompt() string`**：按 `QC-001..N` 顺序输出稳定、易读的 Markdown 评审历史（含 ID、轮次、`[BLOCKER]`/`[SUGGESTION]`、状态 `OPEN`/`RESOLVED`、摘要、路径、证据、以及历次协商记录），供下一切片注入给 Worker 和 QC。

### 2.2 `internal/session/protocol_tools.go` — `sofa_qc_open_issues` Schema 更新
- 在 `qcOpenIssuesSchemaJSON()` 中为 `issues[*]` 新增 `severity` 字段：
  - `type: "string"`, `enum: ["blocker", "suggestion"]`
  - description 明确说明：`blocker` 仅用于真实工程缺陷（逻辑/契约 bug、安全/隔离不变量违背、缺失测试、门禁失败、越界修改）；风格建议、文档行文细节请标为 `suggestion`（不会阻塞 `pass`）。
- 更新 `ToolSofaQCSubmitVerdict` 的工具描述：`'pass' when 0 open blocker issues remain (open suggestions do not block pass), or 'revise' when >=1 open blocker issues exist`。

### 2.3 `internal/worker/runner/worker_runner.go` — 恢复 Epoch 自动注入未关闭 QC Issues（关闭 GitHub Issue #5）
- 在 `WorkerRunner.Run`（[worker_runner.go](../../internal/worker/runner/worker_runner.go#L309-L319)）调用 `qcLedger.Restore(snapBytes)` 成功后：
  - 检查 `openBlockers := qcLedger.OpenBlockerIssuesSnapshot()`（以及 `openAll := qcLedger.OpenIssuesSnapshot()`）：
    - 当存在 `>= 1` 条未关闭的 `blocker` 时，自动将格式化后的未关闭 QC 意见与评审历史（`qcLedger.FormatHistoryForPrompt()` / `formatQCRevisePrompt`）追加注入到恢复后首轮 Work 的初始 `turnPrompt` 中，使 Worker 在 `sofa resume` 后的 Attempt 1 立即可见全部未关闭 `blocker`（含 `id`、`severity`、`criterion`、`code`、`path`、`message`、`evidence`、`repair_hint`），无需人工 `sofa interject` 或白白多烧一轮 QC；
    - 当无未关闭 `blocker`（空账本、已全部 resolved、或仅剩非阻塞 `suggestion`）时，**不注入**多余的 QC 返工提示，保持原始 `initialPrompt` 不变。

### 2.4 `internal/worker/spec/qc.go` & `object_decode.go` & `deferred.go` & `internal/planner/export.go`
- 新增常量：`DefaultMaxQCNegotiationRounds = 10`；
- `QCConfig` 新增字段：`MaxQCNegotiationRounds int`；
- `qc {}` 块允许属性表与 `dynamic_worker` 对象式 `qc = { ... }` 解码中新增 `max_qc_negotiation_rounds`（可选整数，省略/`null` 默认 `10`；允许 `0` 表示禁用协商直通旧返工流，负数或非整数/未知值在 Plan 期报错！）；
- `deferred.go` 与 `planner/export.go` 同步保留与导出 `max_qc_negotiation_rounds`；
- 同步更新 `docs/hcl-contract.md` 的 `qc {}` 契约表。

---

## 3. 精确文件改动范围

| 文件 | 变更说明 |
| :--- | :--- |
| `internal/session/qc_ledger.go` | `Severity`、`OpenedRound`、`NegotiationHistory`、`OpenBlockerIssuesSnapshot`、`DowngradeIssue`、`AppendNegotiation`、`FormatHistoryForPrompt`、新 `SubmitVerdict` 规则与旧快照兼容 |
| `internal/session/protocol_tools.go` | `sofa_qc_open_issues` 增加 `severity` 参数；`sofa_qc_submit_verdict` 描述与校验对接 `blocker` |
| `internal/session/qc_ledger_severity_test.go`（新建） | 完整 Red → Green 账本与协议工具单元测试 |
| `internal/worker/spec/qc.go` | `DefaultMaxQCNegotiationRounds = 10`、`QCConfig.MaxQCNegotiationRounds` 解码与校验 |
| `internal/worker/spec/object_decode.go` / `object_source.go` / `deferred.go` | 对象式 `qc` 与延迟渲染支持 `max_qc_negotiation_rounds` |
| `internal/planner/export.go` | `.sofaplan` 导出 `max_qc_negotiation_rounds` |
| `internal/worker/spec/worker_test.go` & `dynamic_test.go` | `max_qc_negotiation_rounds` 默认值、合法值、`0` 禁用与非法值拦截测试 |
| `internal/worker/runner/worker_runner.go` | `qcLedger.Restore` 后若存在未关闭 `blocker`，自动注入恢复后的首轮 Work 提示词（关闭 Issue #5）；无未关闭 `blocker` 时不注入 |
| `internal/worker/runner/runner_test.go` | 新增回归单测：验证带未关闭 `blocker` 快照恢复时首轮 Work 提示词包含该 issue，空/已关闭/仅 `suggestion` 快照不注入返工提示 |
| `docs/hcl-contract.md` | 文档化 `qc.max_qc_negotiation_rounds`（默认 `10`）与 `blocker`/`suggestion` 分级语义 |

---

## 4. 强制 Red → Green TDD 测试清单

1. **分级与放行规则**：
   - 打开 1 条 `suggestion`（0 条 `blocker`）→ `SubmitVerdict("pass", ...)` **成功**，`SubmitVerdict("revise", ...)` **被拒绝**；
   - 打开 1 条 `blocker` + 1 条 `suggestion` → `SubmitVerdict("pass", ...)` **被拒绝**，`SubmitVerdict("revise", ...)` **成功**；
   - 将该 `blocker` 调用 `DowngradeIssue` 降为 `suggestion` 后 → `SubmitVerdict("pass", ...)` **成功**。
2. **非法 `severity` 原子拒绝**：传入 `severity: "warning"` 时整批 `OpenIssues` 失败且 `nextSeq` 不递增。
3. **快照往返与旧快照兼容**：
   - 含 `Severity`、`OpenedRound`、`NegotiationHistory` 的快照 `Snapshot()` → `Restore()` 无损还原；
   - 反序列化不含 `severity` 字段的旧 JSON 快照，自动补全 `Severity == "blocker"`；
   - `FormatHistoryForPrompt()` 稳定输出全部历轮记录与协商轨迹。
4. **HCL Schema**：`max_qc_negotiation_rounds` 省略时默认 `10`、`= 0` 合法、`= -1` / `"ten"` / `1.5` 报错；`dynamic_worker` 对象式 `qc` 往返 `.sofaplan` 保持一致。
5. **恢复注入回归测试（GitHub Issue #5，`internal/worker/runner/runner_test.go`）**：
   - 预置持久化 `QCLedgerSnapshot` 含 1 条未关闭 `blocker`（`QC-001`）→ `WorkerRunner.Run` 在恢复 epoch 的 Attempt 1 收到的首轮 `Prompt` 自动包含 `QC-001` 详情与历史评审记录；
   - 预置空快照、全部已 `Resolved` 快照、或仅含 `suggestion` 的快照 → 首轮 `Prompt` 与原始 `initialPrompt` 一致，不注入多余 QC 返工文案。

---

## 5. 验收门禁

- `gofmt -l .` 输出为空
- `go vet ./...` 零告警
- `go test ./... -count=1` 全部通过
