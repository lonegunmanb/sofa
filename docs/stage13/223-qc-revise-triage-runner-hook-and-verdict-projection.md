# 分片 223：`QCLedger.DowngradeIssueToNit`、`WorkerRunner` Triage 钩子、`OpenBlockerIssuesSnapshot` 隔离与观测投影

> **关联 Issue**：[#127](https://github.com/lonegunmanb/sofa/issues/127)（基于 Critic 终审通过的 Design Revision v2）
> **所属阶段**：Stage 13 阶段 I（QC 可靠性与可观测性增强，编号避开 Stage 14 `232`–`252`）
> **前置依赖**：`221`、`222`
> **工作量预算**：`C=3, B=2, L=2, S=2, G=1 => SWU=10`（上限 `<=12`）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  将 `221`（配置）与 `222`（客户端/提示词）完整接入 `WorkerRunner` QC 闭环，并补齐账本降级、下游 blocker 过滤、`sofa.qc.verdict` 与 WebUI 观测投影及 7 轴对抗测试：
  1. **账本降级原语（`internal/session/qc_ledger.go`）**：
     - 新增 `QCLedger.DowngradeIssueToNit(id, actor, rationale string) error`（保留既有 `DowngradeIssue` 给 QC 协商使用，零破坏兼容性）：原子校验 issue 存在且未 resolved 且为 `blocker`，将其 `Severity` 改为 `QCSeverityNit`（保持 `Resolved == false`），并在 `NegotiationHistory` 追加一条 `Actor = actor`（如 `"revise_triage"`）、`Action = "downgrade_to_nit"`、`Rationale = rationale` 的审计记录。
  2. **`WorkerRunner` 钩子接入（`internal/worker/runner/run_phases.go`）**：
     - 精确挂在 `runQCRoundPhase` 中 `persistQCLedger` 之后、`qcRes.Verdict.Decision == "revise"` 时、且**在 `st.emitQCVerdictSummary(...)` 和 `r.handleQCRevise(...)` 之前**（确保每个 `(epoch, round)` 只发射一条权威 `qc_verdict_summary` / `evt_qcverdict_<run>_<node>_e<epoch>_r<round>` 事件）；
     - 使用 `triageCtx, cancel := context.WithTimeout(ctx, timeout)` 执行单轮纯文本 triage：
       - **父上下文取消优先**：若出错且 `ctx.Err() != nil`（`Pause Immediate` 或节点中止），必须立刻返回 `ctx.Err()`，严禁落入 `handleQCRevise`；
       - **故障安全（Fail-Open to `keep_blocker`）**：若 `ctx.Err() == nil`（子 timeout、HTTP/网络报错、畸形 JSON），发出 `EventSessionWarning` 并保留全部 `blocker`，照常进入 `handleQCRevise`，绝不炸节点、绝不静默丢真 bug；
       - **全降级转 `pass`**：对每条 `downgrade_to_nit` 判定调用 `DowngradeIssueToNit` 并持久化更新后的 `QCLedger`；若剩余 `len(st.qcLedger.OpenBlockerIssuesSnapshot()) == 0`，则将本轮 `qcRes.Verdict.Decision` 改判为 `"pass"`（记录 `original_decision = "revise"`、`triaged_downgrades`、`triage_downgraded_ids`），发射最终 `qc_verdict_summary` 后直接返回 `loopNext`（跳过 worker 返工与 `duo_review` 容器）；
       - **部分降级**：若仍剩 `>= 1` 个 open `blocker`，保持 `revise`，发射更新后的 `qc_verdict_summary` 后照常进入 `handleQCRevise`。
  3. **消除已降级 `nit` 泄漏到下游（Critic Blocker #1 修复）**：
     - `internal/worker/runner/arbitration.go:283`（`runDuoReviewExperts`）：由 `p.Ledger.OpenIssuesSnapshot()` 切换为 `p.Ledger.OpenBlockerIssuesSnapshot()`；
     - `internal/worker/runner/worker_runner.go:1508`（`formatRecoveredQCPrompt`）：由 `ledger.OpenIssuesSnapshot()` 切换为 `ledger.OpenBlockerIssuesSnapshot()`（0 blocker 时返回 `""`）；
     - `internal/worker/runner/worker_runner.go:1537`（`buildQCPrompt`）：将 open issues 分区展示——必须关闭的 `blocker` 单独列出，非阻塞 `[nit]`/`[suggestion]` 另列 `"Previously recorded non-blocking nits/suggestions (informational only; do not block pass):"`。
  4. **观测与前端向后兼容扩展**：
     - `internal/worker/runner/qc_verdict_summary.go`：`QCRoundVerdictSummary` 新增可选字段 `OriginalDecision string` (`json:"original_decision,omitempty"`)、`TriagedDowngrades int` (`json:"triaged_downgrades,omitempty"`)、`TriageDowngradedIDs []string` (`json:"triage_downgraded_ids,omitempty"`)；
     - `internal/server/ws_hub.go` 与 `internal/mcpserver/event_ingestor.go`：透传上述 3 个可选字段至 `sofa.qc.verdict` 与 `sofa.control.event`；
     - `web/src/api/types.ts` 与 `web/src/components/NodeInspectorDrawer.vue`：当 `triaged_downgrades > 0` 时在 QC Verdicts 摘要条展示紧凑徽章（如 `triaged -N` / `revise→pass`），为空时零视觉变化。
- **严禁触碰的禁区**：
  - 严禁修改任何 `internal/actor/*`、`nib/actor/*` 或 TLA+ 规格/证明文件；
  - 严禁破坏旧版 `qc_verdict_summary` 日志或 `QCLedger.Snapshot` 的反序列化兼容。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 精确修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/session/qc_ledger.go` | 新增 `DowngradeIssueToNit(id, actor, rationale string) error` |
| Modify | `internal/worker/runner/run_phases.go` | 在 `runQCRoundPhase` 接入 `runReviseTriageGate`（含 `ctx.Err()` 优先、fail-open 告警、全降级 `revise -> pass`、部分降级更新持久化 ledger） |
| Modify | `internal/worker/runner/arbitration.go`、`internal/worker/runner/worker_runner.go` | `arbitration.go:283` 与 `worker_runner.go:1508` 改用 `OpenBlockerIssuesSnapshot()`；`worker_runner.go:1537` 分区展示 blocker vs informational-only nit |
| Modify | `internal/worker/runner/qc_verdict_summary.go` | `QCRoundVerdictSummary` 增加 `original_decision`、`triaged_downgrades`、`triage_downgraded_ids`（`omitempty`） |
| Modify | `internal/server/ws_hub.go`、`internal/mcpserver/event_ingestor.go` | 透传 3 个可选 triage 字段至 `sofa.qc.verdict` 事件 |
| Modify | `web/src/api/types.ts`、`web/src/components/NodeInspectorDrawer.vue` | 前端类型补齐与 `triaged_downgrades` / `revise→pass` 紧凑徽章展示 |
| Add/Modify | `internal/session/qc_ledger_nit_trigger_test.go`、`internal/worker/runner/revise_triage_phase_test.go`、`internal/mcpserver/qc_verdict_event_test.go`、`web/src/components/__tests__/node-inspector-qc-verdicts.spec.ts` | 完整 7 轴对抗测试矩阵（全降级 `revise->pass`、部分降级不泄漏至 `duo_review`/续轮 QC、LLM 超时/500 fail-open、父 `ctx` 取消立即中止、畸形 JSON/未知 ID 拒绝、prompt injection 转义、重启后持久化投影与前端徽章渲染） |

---

## 3. 核心契约与验收标准

1. **全降级 `revise -> pass`**：QC 报 2 条 blocker、triage 全部降级为 `nit` → 节点不进 rework、不起 `duo_review`、直接 `pass`，`sofa.qc.verdict` 仅发射 1 条事件且含 `decision="pass"`, `original_decision="revise"`, `triaged_downgrades=2`, `nit_count=2`, `blocker_count=0`。
2. **部分降级零泄漏**：QC 报 2 条 blocker、triage 降级 1 条 → `handleQCRevise`、`duo_review` (`arbitration.go:283`) 与崩溃恢复提示词 (`worker_runner.go:1508`) 仅收到剩余 1 条 blocker，已降级 nit 不阻塞后续 `pass`。
3. **父取消 vs 子超时严格分离**：父 `ctx` 取消时不调用 `handleQCRevise` 立即返回 `ctx.Err()`；仅子 `timeout` 或 HTTP 500 时 fail-open 保留 blocker 并打 `EventSessionWarning`。
4. `cd web && npm run build` + `npx vitest run` 与 `go run ./scripts/check-go-quality.go`（含 `-race`、`golangci-lint`、`CGO_ENABLED=0 go build ./...`、`nibboundary`、`deadcode`）全绿。
