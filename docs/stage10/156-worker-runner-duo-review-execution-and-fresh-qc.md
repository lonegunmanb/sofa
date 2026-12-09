# 分片 156：`WorkerRunner` 双专家并发只读会诊、场景 1/2/3 分流与无记忆新 QC

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [qc-duo-review-arbitration-design.md](./qc-duo-review-arbitration-design.md) §2、§4、§5、§6。
> **前置依赖**：分片 `153`、`154`、`155`。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：
  1. 在 `WorkerRunner.Run`（`internal/worker/runner/worker_runner.go`）启动期：当 `req.Worker.QC != nil && req.Worker.QC.ArbitratorConfig != nil` 时，创建 `expert1` / `expert2` 隔离目录（`session-store`、`tools`、`skills`、`tool-ipc` 显式 `0711`）并传给 `startNodeContainerForEpoch`；
  2. **强制禁用 Worker ↔ QC 商议**：当 `qc.ArbitratorConfig != nil` 时，即使旧归档中 `MaxQCNegotiationRounds > 0`，运行期也**绝不进入** `runQCNegotiationLoop`；
  3. **触发 `duo_review` 并发会诊**：仅当 Gatekeeper 全部通过、当前 `qcRound == duo.TriggerAfterRound`、且本次执行尚未触发过仲裁（`!arbitrationExecuted`）时：
     - 并发拉起 `expert1` 与 `expert2` 两个只读会话（`errgroup`，任一失败先取消另一方并透出明确错误）；
     - **并发进程收割与篡改守卫屏障（防误杀与竞态）**：容器模式下，`captureContainerQCGuard` / `verify` 与 `reapNodeContainerProcesses` **必须包裹在双专家 `errgroup.Wait()` 外侧统一执行一次**（严禁先退出的专家调用 `reapNodeContainerProcesses` 把兄弟专家 `SIGKILL` 杀掉，严禁双协程并发操作 `.git/index`）；且专家态检测到任何工作区写入**必须直接返回 error**（不沿用普通 QC 的仅告警静默回滚）；
     - 宿主模式（`runtime = "host"`）将 `host_qc.go` 中的 `prepareHostQCWorkspace` 参数化为按角色命名，分别为 `expert1`、`expert2` 创建独立浅克隆 `<execRoot>/expert1-workspace-r<n>` 与 `<execRoot>/expert2-workspace-r<n>`（严禁共用 `qc-workspace-r%d`），并沿用双重基线篡改检测；
     - 两专家输入包含 Spec、最近一次通过态 Gatekeeper 真实输出摘要（来自 `155` 的 `[]GatekeeperRunResult`）与原 QC 拒稿账本；日志流均透传 `nodeLogPipeline` 并打上独立角色标签（`expert1` / `expert2`）；
  4. 调用 `session.EvaluateDuoReview` 按 3 条路径执行：
     - **场景 2（`pass_override`）**：直接 `break workQCLoop`，进入 Step 3 发布 `SUCCEEDED`；
     - **场景 2 高危确认（`confirm_override_human`）** 与 **场景 3（`escalate_split_human`）**：先写入 `e2` 暂停 checkpoint（持久化当前未提交工作树与 `QCLedger` 快照），并在 `ArbitrationDecisionPayload` 中持久化当前 `e2` 的 `ResultJSON`（防止 `approve_e2` 跨 Epoch 丢失终止工具输出），再返回 `NodeOutcome{Status: StatusWaitingHuman, ArbitrationDecision: ...}`；
     - **场景 1（`proceed_e3`）**：调用 `qcLedger.MarkArbitrationExecuted(duo.FreshQCAfterArbitration)` 并立即调用 `r.persistQCLedger` 持久化快照（保证 `e3` 途中若发生崩溃或普通人工暂停，新 Epoch 恢复时从 `QCLedger` 快照还原 `arbitrationExecuted` 与 `forceFreshNextQC`，绝不二次触发双专家）；调用 `session.FormatArbitrationReworkPrompt`（物理剥离原 QC `RepairHint`，保留未达标条款并并列注入双专家修复方案）作为 `reworkPrompt` 进入 `e3`，并标记 `forceFreshNextQC = duo.FreshQCAfterArbitration`；
  5. **无记忆新 QC（`forceFreshNextQC == true`）**：`e3` 完工且 Gatekeeper 通过后，先调用 **`qcLedger.SupersedeAllOpenIssues("superseded_by_arbitration", qcRound)` 并持久化快照**（解除旧 Blocker 对 `SubmitVerdict("pass")` 的死锁阻塞），随后运行 `runQCRound` 时强制传空 `SessionID`（新会话，不复用 `lastQCSessionID`）、喂入 Spec + 最新 Gatekeeper 输出摘要 + `BaseSHA..HEAD` 最终 Git Diff（硬上限 `64 KiB`，超限截断并附提示由工具查全量），达标即放行。
- **严禁触碰的禁区**：
  - **严禁**在本分片修改 `internal/actor/node/*` 或 `web/*`（`NodeActor` 卡片持久化与恢复指令在分片 `157` 完成，`WorkerRunner` 恢复直通发布在分片 `158` 完成）；
  - **严禁**破坏 `qc.ArbitratorConfig == nil` 时的任何存量测试与既有行为。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/worker/runner/types.go` | 在 `NodeOutcome` 新增 `ArbitrationDecision *ArbitrationDecisionPayload` 字段（纯 DTO：`TriggerRound`、`RouteReason`、`SplitReason`、`IsOverrideConfirm`、`FailedCriteria`、`QCSummary`、`Expert1`、`Expert2`、`ResultJSON`） |
| Modify | `internal/worker/runner/host_qc.go` | 将 `prepareHostQCWorkspace` 参数化以支持按角色目录名（`expert1-workspace-r%d` / `expert2-workspace-r%d`）独立浅克隆；为容器态只读守卫新增 `verifyStrict()`（专家态检测到任何写入直接返回 error 而非仅打印 Warning） |
| Create | `internal/worker/runner/arbitration.go` | `runDuoReviewArbitration(...)`（并发屏障外侧统一守卫与统一 `reapNodeContainerProcesses`、并发拉起 `expert1` & `expert2` 只读会话、构建 `ArbitrationDecisionPayload` 含 `ResultJSON`、`64 KiB` 截断 `BaseSHA..HEAD` Diff 采集、日志角色打标） |
| Modify | `internal/worker/runner/worker_runner.go` | 初始化 `expert1`/`expert2` 目录并传入 `startNodeContainerForEpoch`；在 QC 主循环接入禁协商、保存最近一次 Gatekeeper 通过态摘要、单次触发 `runDuoReviewArbitration`、场景 1/2/3 分流与 `forceFreshNextQC`（先 `SupersedeAllOpenIssues` + 持久化再启动无记忆新 QC） |
| Create | `internal/worker/runner/arbitration_test.go` | 覆盖全部核心路径的 Tier 1 单测（含双专家并发不互相 `SIGKILL`、`SupersedeAllOpenIssues` 后新 QC `pass` 不被旧 Blocker 拒绝、容器/宿主严格篡改报错、`64 KiB` Diff 截断） |

---

## 3. 核心契约与保姆级 TDD 执行步骤

### 3.1 `WorkerRunner` QC 循环接线伪代码（防写歪指南）

```go
if qcRes.Verdict.Decision == "revise" {
    if req.Worker.QC.ArbitratorConfig != nil && req.Worker.QC.ArbitratorConfig.DuoReview != nil {
        duo := req.Worker.QC.ArbitratorConfig.DuoReview
        // 1. 仅在 qcRound == TriggerAfterRound 且未触发过仲裁时介入（绝不进入协商循环）
        // 注：启动期从 qcLedger.ArbitrationExecuted() 初始化 arbitrationExecuted，并从 qcLedger.PendingFreshQC() 初始化 forceFreshNextQC
        if qcRound == duo.TriggerAfterRound && !arbitrationExecuted {
            arbitrationExecuted = true
            arbRes, arbErr := r.runDuoReviewArbitration(ctx, ...)
            if arbErr != nil {
                return NodeOutcome{Status: StatusFailed, FailureReason: arbErr.Error()}, arbErr
            }
            switch arbRes.Outcome.Action {
            case session.ArbitrationActionPassOverride:
                break workQCLoop // 直接进 Step 3 发布
            case session.ArbitrationActionConfirmOverrideHuman, session.ArbitrationActionEscalateSplitHuman:
                // 写入暂停 checkpoint（含当前工作树快照），返回 StatusWaitingHuman
                if ckptErr := r.writeArbitrationPauseCheckpoint(ctx, ...); ckptErr != nil {
                    return NodeOutcome{Status: StatusFailed, FailureReason: ckptErr.Error()}, ckptErr
                }
                return NodeOutcome{
                    Status:              StatusWaitingHuman,
                    PauseReason:         arbRes.Outcome.Reason,
                    ArbitrationDecision: arbRes.Payload,
                }, nil
            case session.ArbitrationActionProceedE3:
                reworkPrompt = session.FormatArbitrationReworkPrompt(...)
                if duo.FreshQCAfterArbitration {
                    forceFreshNextQC = true
                    lastQCSessionID = ""
                }
                continue
            }
        }
        // 非触发轮（如 e1）且未耗尽 max_qc_rounds：直接常规返工（绝不跑 negotiation）
        if qcRound < req.Worker.QC.MaxQCRounds {
            reworkPrompt = formatQCRevisePrompt(qcRes.Verdict, qcRes.OpenIssues)
            continue
        }
        // 耗尽 max_qc_rounds：走既有 qc_exhausted fallback 或 FAILED
    } else {
        // 原有逻辑 100% 保持不动
    }
}
```

### 3.2 Step 1（Red）：编写失败单测（`internal/worker/runner/arbitration_test.go`）

1. **硬门禁否决权**：`e2` 的 Gatekeeper 失败 → 断言 `expert1`/`expert2` 均**未被调用**；
2. **强制禁协商**：配置 `arbitrator` 后，`e1` 被 QC 打回 → 断言 `runQCNegotiationLoop` 未执行，直接进入 `e2`；
3. **场景 2 直接放行**：`e1`/`e2` 均被 QC 打回 → 并发调用 `expert1` & `expert2`（用 barrier/channel 断言真并发）→ 双 `overrule_qc` 且 `require_human_confirm_on_override = false` → 跳过 `e3`，直接发布并 `StatusSucceeded`；
4. **场景 2 高危确认**：双 `overrule_qc` 且 `require_human_confirm_on_override = true` → 写暂停 checkpoint 并返回 `StatusWaitingHuman`（`ArbitrationDecision.IsOverrideConfirm == true`）；
5. **场景 1 自动进 `e3` + 无记忆新 QC**：双 `uphold_qc` 且 `failed_criteria` 一致 → 断言 `e3` Work prompt **不含**原 QC `RepairHint` 且包含双专家方案；断言 `e3` QC 使用全新空 `SessionID` 且不含 `e1`/`e2` 历史记忆；`e3` QC `pass` 后收敛 `StatusSucceeded`；
6. **场景 3 分裂喊人（两种原因）**：一挺一反（`verdict_conflict`）以及双 `uphold_qc` 但 `failed_criteria` 不一致（`criteria_mismatch`）→ 均写暂停 checkpoint 并返回 `StatusWaitingHuman`；
7. **单次仲裁上限**：`max_qc_rounds = 4`、`trigger_after_round = 2`，场景 1 进 `e3` 后仍被打回 → 断言不会再次拉起专家；
8. **宿主模式双专家篡改检测**：若 `expert1` 偷偷改写文件 → 立刻判定失败并报错。

### 3.3 Step 2（Green）& Step 3（Verify & Commit）

```powershell
gofmt -w internal/worker/runner
go vet ./...
go test ./internal/worker/runner/... -count=1
go test ./... -count=1
```
全绿后原子 `git commit` & `git push`。
