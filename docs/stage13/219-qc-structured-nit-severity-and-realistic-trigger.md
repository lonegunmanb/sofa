# 分片 219：QC 结构化 `nit` 严重度与 `blocker` 必填 `realistic_trigger` 契约

> **关联 Issue**：[#125](https://github.com/lonegunmanb/sofa/issues/125)
> **所属阶段**：Stage 13 阶段 I（QC 可靠性与可观测性增强，编号避开 Stage 14 `232`–`252`）
> **前置依赖**：无（与分片 `220` 文件完全隔离，可 100% 并行执行；零 Actor / 零 TLA+ / 零 `wontonsched` 变更）
> **工作量预算**：`C=2, B=2, L=2, S=1, G=1 => SWU=8`（上限 `<=12`）

---

## 1. 背景与唯一目标

当前 `sofa_qc_open_issues` 虽然已有 `severity`（`"blocker"` / `"suggestion"`），但存在两处治理缺口：
1. QC 可以把任何**违背真实调用契约硬造出来的极端 mock 反例**（例如人工永久阻塞 gRPC `Send` 再并发排队关闭）或**次要非阻塞瑕疵**（例如临时容器 `/tmp` 残留 PID 文件、不挂死的数秒退出延迟）直接标为 `"blocker"` 并判 `revise`，迫使 worker 无意义返工多轮甚至耗尽仲裁预算；
2. 模型习惯使用业界术语 `"nit"` 表达“记下但不阻塞放行的小瑕疵”，但目前工具 schema 未提供 `"nit"` 选项，也未强制 `blocker` 必须证明真实触发路径。

**唯一目标**：
1. 在 `nib/session` 与 `internal/session` 的 QC 账本及工具协议中引入一等非阻塞严重度 `QCSeverityNit = "nit"`（与既有 `QCSeveritySuggestion = "suggestion"` 并列为非阻塞级别，完全向后兼容）；
2. 为 `QCIssueInput` / `QCIssue` 新增 `RealisticTrigger string`（JSON 字段 `realistic_trigger`），在 `QCLedger.OpenIssues` 中对所有 `severity == "blocker"`（含缺省默认）**硬性要求 `realistic_trigger` 非空**；
3. 在 `sofa_qc_open_issues` schema、`sofa_qc_list_issues` 返回结构、`QCLedger.FormatHistoryForPrompt` 与 `FormatArbitratorExpertPrompt` 中完整暴露 `nit` 与 `realistic_trigger`，并在 QC 提示词中明确引导使用 `nit` 而非滥用 `blocker`。

**严禁触碰的禁区**：
- 严禁修改任何 `internal/actor/*`、`nib/actor/*`、`internal/server/*`、`internal/mcpserver/*`、`web/*` 或 `wontonsched` 代码；
- 严禁破坏旧版 `QCLedger.Snapshot`（缺少 `realistic_trigger` 字段或仅有 `"suggestion"`）的反序列化兼容性；
- 严禁删除或破坏既有 `"suggestion"` 常量及已有测试语义。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 精确修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/session/qc_ledger_types.go` | 新增常量 `QCSeverityNit = "nit"`；为 `QCIssueInput` 与 `QCIssue` 增加 `RealisticTrigger string` (`json:"realistic_trigger,omitempty"`) |
| Modify | `internal/session/qc_ledger.go` | 导出 `QCSeverityNit = nibsession.QCSeverityNit`；`normalizeQCSeverity` 接收 `""`（默认 `"blocker"`）、`"blocker"`、`"nit"`、`"suggestion"`；`OpenIssues` 原子校验：`severity == "blocker"` 时强制 `strings.TrimSpace(in.RealisticTrigger) != ""`，否则返回明确报错引导填写 `realistic_trigger` 或改用 `"nit"`/`"suggestion"`；落盘 `RealisticTrigger` 并在 `FormatHistoryForPrompt` 中渲染；确保 `openBlockerIDsLocked` / `SubmitVerdict` 将 `"nit"` 与 `"suggestion"` 均视为非阻塞 |
| Modify | `nib/session/protocol_tools.go` | 更新 `sofa_qc_open_issues` JSON schema：`severity.enum` 更新为 `["blocker", "nit", "suggestion"]` 并写明使用标准；新增 `realistic_trigger` 字段说明（`blocker` 必填，必须描述真实生产调用链如何触发，禁止以违背上游契约的人工永久阻塞 mock 充当触发条件）；在 `sofa_qc_list_issues` 输出项中透出 `realistic_trigger` (`omitempty`) |
| Modify | `internal/session/arbitration_prompts.go` | 在 `FormatArbitratorExpertPrompt` 渲染每个 QC issue 时，若 `issue.RealisticTrigger != ""`，输出 `- Realistic trigger: <value>`，并确保内置 `## Pragmatic Overrule Standard` 明确要求仲裁专家检验 QC 构造的反例是否合理（违背真实调用契约的极端/人为反例应直接 `overrule_qc` 放行） |
| Modify | `nib/session/runner.go` | 在内置 QC 启动/续行提示词中明确要求：**QC 构造的任何反例与测试都必须基于合理、真实的调用/协议契约**，严禁靠违背上游保证的人工极端 mock 或不合理输入来判 `revise`；非阻塞小瑕疵（如次要退出延迟、临时文件、代码风格）应记为 `severity="nit"` 并正常 `pass`，仅真实生产缺陷标为 `blocker` |
| Add/Modify | `internal/session/qc_ledger_nit_trigger_test.go`、`nib/session/qc_list_issues_test.go`、`internal/session/arbitration_test.go` | 覆盖 `nit` 放行/阻止 `revise`、`blocker` 缺 `realistic_trigger` 原子拒绝、旧快照兼容恢复、`sofa_qc_list_issues` 与 `FormatArbitratorExpertPrompt` 透出 |

---

## 3. 核心契约与验收标准

1. **严重度语义契约**：
   - `QCSeverityBlocker = "blocker"`：阻塞 `pass`，可支撑 `revise`，**必须提供非空 `realistic_trigger`**；
   - `QCSeverityNit = "nit"` 与 `QCSeveritySuggestion = "suggestion"`：非阻塞级别，`realistic_trigger` 可选；存在未解决的 `nit` / `suggestion` 时允许提交 `decision = "pass"`，且仅有 `nit` / `suggestion`（0 个 open `blocker`）时提交 `decision = "revise"` 必须被拒绝。
2. **原子性契约**：
   - 当一次 `sofa_qc_open_issues` 批量提交多条 issue，其中任意一条 `blocker` 缺少 `realistic_trigger` 时，整批调用必须**原子失败**，不递增 `nextSeq`，不写入任何 issue。
   - 错误信息必须包含字段名 `realistic_trigger` 并明确提示可改用 `"nit"` / `"suggestion"`。
3. **向后兼容契约**：
   - `QCLedger.Restore` 恢复早于本分片的 JSON 快照（`realistic_trigger` 为空且 `severity` 为 `"blocker"` 或 `""` 或 `"suggestion"`）时必须成功且不报错，已存在的 open blocker 仍保持阻塞语义。
4. **仲裁透传契约**：
   - `FormatArbitratorExpertPrompt` 对带 `RealisticTrigger` 的 issue 必须渲染 `- Realistic trigger: ...`；对无 `RealisticTrigger` 的旧 issue 不得渲染空行。
5. **质量门禁**：
   - `go test -race -count=1 ./nib/session/... ./internal/session/...`、`go run ./cmd/nibboundary ./nib/...`、`golangci-lint run ./nib/session/... ./internal/session/...` 及 `go run ./scripts/check-go-quality.go` 全绿。
