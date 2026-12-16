# 分片 223：`nib/session` 80% 水位受控落盘换新会话、被动压缩幂等回注与盲拒两击抢占编排

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [anti-amnesia-and-read-loop-design.md](./anti-amnesia-and-read-loop-design.md)（第 3 节全节与第 4.3 节）。
> **前置依赖**：`222`。
> **工作量预算**：`C=3, B=2, L=2 (≈1.1k LOC runner.go 主循环段), S=3, G=0 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在 `nib/session` 中把主动水位换脑、被动静默压缩回注与 `DENY_FEEDBACK_MODE_BLIND` 防瞎撞全部串入 `GateController` 与 `driveTurnLoop` 闭环：
  1. 新建 `nib/session/context_governor.go`：封装 `sessionGeneration` 代际栅栏、80% 水位触发 `HANDOFF_DRAINING`（5 步宽限期锁只读、放写/验证/协议工具）、`sofa_checkpoint` 成功后置位换脑并异步发 `TurnPreemptContextHandoff`（上限 `4` 次换脑）、`highWaterTokens` 零定时器幂等压缩回注（显式 `EventCompactionCompleted` + 同代际 `>= max(32000, 35% limit)` 骤降 `>50%` 双触发去重）、以及 `DENY_FEEDBACK_MODE_BLIND` 两击受控抢占（`TurnPreemptBlindGateDeny`）；
  2. 在 `nib/session/runner.go` 的 `driveTurnLoop` 中处理两类受控抢占返回：
     - `TurnPreemptContextHandoff`：若未结项（`!Gates.RoundComplete()`），串行执行 `CloseSession(current)` → `sessionGeneration++` → `OpenWithRetry(fresh, ResumeSessionID="")` → 触发 `OnSessionOpened`（保障 Stage 11 `Sidecar Ask` 不断链） → 组装四段式高密度交接首轮 Prompt（含 `16 KiB` 交接 Diary 或 `ExecutionFactLedger` + `WorkspaceProbe` 的 `DiffStat`/`RecentCommits`/`StatusShort`）继续下一轮；
     - `TurnPreemptBlindGateDeny`：不关会话，立即抽出按类别去重的 `pendingNextTurnDenyReasons` 作为下一轮 `StartTurn` Prompt 送入当前会话。
- **严禁触碰的禁区**：
  - **严禁在 `InvokeHostTool` 回调内同步调 `CloseSession`（铁律 4）**：所有 `CloseSession` + `OpenWithRetry` 必须且只能在 `RunTurnWithPreemption` 返回到 `driveTurnLoop` 顶层后串行执行；
  - **严禁在已结项时多开空会话（铁律 5）**：若模型在 `HANDOFF_DRAINING` 期间成功调用了 `sofa_complete_work`（或 `sofa_pause` / `sofa_request_decision` / `sofa_escalate`），`Gates.Outcome()` 为 `true`，`driveTurnLoop` 必须立即返回该终态，绝不再开新会话；
  - **严禁单函数超过 80 行（铁律 1）**：`driveTurnLoop` 现有约 70 行，必须把换脑动作抽成独立函数 `rotateSessionForContextHandoff(ctx, &p)`（`<= 55` 行），主循环内仅增加 `<= 10` 行分发调用！

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/session/context_governor.go` | `ContextGovernor` 状态机：代际栅栏、80% `HANDOFF_DRAINING`、`highWaterTokens` 压缩回注去重、盲拒两击计数 |
| Modify | `nib/session/gates.go`、`nib/session/gates_read_budget.go` | 接入 `ContextGovernor` 与 `ExecutionFactLedger`；`HANDOFF_DRAINING` 只读拒止与 `sofa_checkpoint` 成功后异步发 `PreemptCh` |
| Modify | `nib/session/protocol_tools.go` | `sofa_checkpoint` 成功落盘后通知 `Gates.OnCheckpointPersisted()` 以在 `HANDOFF_DRAINING` 时触发异步换脑抢占 |
| Modify | `nib/session/runner.go` | `openWorkPhaseSession` 读取 `Capabilities` 注入门禁；转发 `EventContextPressure`/`EventCompactionCompleted`；`driveTurnLoop` 处理换脑与盲拒续跑 |
| Create | `nib/session/context_handoff_test.go` | 覆盖 80% 水位换脑、空树换脑免记过失、结项短路不开空会话、旧代际迟到高水位忽略、压缩回注去重、盲拒 2 击中断 |

---

## 3. 保姆级实现步骤与精确代码骨架

### 步骤 3.1：实现 `nib/session/context_governor.go`（纯状态机，每函数 `<= 55` 行）

1. 常量定义：
   ```go
   const (
   	DefaultHandoffWatermarkRatio    = 0.80
   	DefaultHandoffGraceToolCalls    = 5
   	DefaultMaxHandoffRotations      = 4
   	minTokenDropBaselineFloor       = 32000
   	minTokenDropLimitFraction       = 0.35
   	tokenDropRatioThreshold         = 0.50
   	blindDenyPreemptStrikeThreshold = 2
   )
   ```
2. **代际栅栏（Epoch / Generation Fencing）**：
   - 初始 `generation = 1`；
   - `AdvanceGeneration()`：`g.generation++`，清空 `g.handoffDraining = false`、`g.handoffGraceRemaining = 0`、`g.lastPressure = runtime.ContextPressure{}`、`g.highWaterTokens = 0`、`g.reinjectedAtSample = 0`、`g.sampleSeq = 0`、`g.turnBlindDenies = 0`；
   - 所有事件入口携带事件产生时的 `gen uint64`：若 `gen != g.generation`，直接丢弃（防刚换完新会话或刚压缩完，上一代延迟到达的 `85%` 水位包误触发二次 `HANDOFF_DRAINING`！）。
3. **主动水位判定 `ObserveContextPressure(gen uint64, p runtime.ContextPressure) (enterDraining bool, inferredCompaction bool)`**：
   - 若 `gen != g.generation || isExemptReadOnly`，返回 `(false, false)`；
   - `g.sampleSeq++`；`g.lastPressure = p`；
   - **先判 Token 骤降 `>50%` 静默压缩推断**：
     - 计算跌落门槛：`floor := int64(minTokenDropBaselineFloor)`；若 `p.Known && int64(float64(p.EffectiveAutoCompactLimit)*minTokenDropLimitFraction) > floor`，取较大者；
     - 若 `g.highWaterTokens >= floor && p.CurrentContextTokens > 0 && float64(p.CurrentContextTokens) < float64(g.highWaterTokens)*tokenDropRatioThreshold`：
       - `g.highWaterTokens = p.CurrentContextTokens`；
       - `g.reinjectedAtSample = g.sampleSeq`；
       - `inferredCompaction = true`（若此前因上一波高水位进入了 `handoffDraining`，因底层已经抢先压缩完，同步解除 `g.handoffDraining = false`，改为走本次压缩物理回注！）；
     - 否则若 `p.CurrentContextTokens > g.highWaterTokens`：更新 `g.highWaterTokens = p.CurrentContextTokens`。
   - **再判 80% 主动换脑触发**：
     - 条件：`!inferredCompaction && p.Known && p.EffectiveAutoCompactLimit > 0 && p.FillRatio >= DefaultHandoffWatermarkRatio && !g.handoffDraining && g.handoffRotations < DefaultMaxHandoffRotations`；
     - 命中时：置 `g.handoffDraining = true`、`g.handoffGraceRemaining = DefaultHandoffGraceToolCalls`，返回 `(true, false)`。
4. **显式压缩完成事件 `ObserveCompactionCompleted(gen uint64) (shouldReinject bool)`**：
   - 若 `gen != g.generation` 返回 `false`；
   - 同步解除尚未完成的 `g.handoffDraining = false`；
   - 若 `g.reinjectedAtSample != 0 && g.reinjectedAtSample == g.sampleSeq`（同一步骤已被骤降启发式回注过）：置 `g.highWaterTokens = 0`，返回 `false`；
   - **关键去重动作**：置 `g.highWaterTokens = 0`、`g.reinjectedAtSample = g.sampleSeq`，返回 `true`（几秒后新采样报上来是 `0 -> 40K` 上涨，100% 不会重复触发骤降回注！）。
5. **只读 `ASSISTANT_USAGE` 极简黑盒 L1 兜底**：
   - 若某新接入的黑盒插件完全不发 `EventContextPressure`，仅发传统的 `EventAssistantUsage`（`ev.Usage != nil` 且 `ev.SubagentName == ""`）：将 `curr := ev.Usage.InputTokens + ev.Usage.CacheReadTokens + ev.Usage.CacheWriteTokens`（若插件未填 cache 或 OpenAI 已含在 `InputTokens` 内，仅对单调跌落比值 `>50%` 且峰值 `>= 32000` 敏感）喂给同一套 `ObserveRawInputTokens(gen, curr)`，让 L1 零适配黑盒插件同样自动获得被动压缩回注！
6. **`HANDOFF_DRAINING` 期间的门禁与异步触发规则**：
   - 进入 `HANDOFF_DRAINING` 时，立即向 `pendingAdvisoryContext` 压入高优收敛指令：
     `[HARNESS HANDOFF 80%] Context window reached 80% of auto-compaction threshold. Read-only exploration is now locked. Within 5 tool calls, save any pending edits and call sofa_checkpoint with exact (1) file:line:function coordinates, (2) verified/ruled-out hypotheses & latest test result, and (3) exact next edit command. A fresh 0%-load session will immediately continue from your checkpoint.`
   - 在 `PreToolUse` / `admitHostToolCall` 中：当 `handoffDraining == true` 时：
     - 协议控制工具白名单 → 无条件放行；
     - `ToolCategoryRead`、`HostToolReadOnly`、以及 `ToolCategoryExec && ClassifyShellCommand(cmd) == ShellCommandPureRead` → 直接 `deny`（不扣 5 步宽限票，提示立即落盘调 `sofa_checkpoint`）；
     - `ToolCategoryWrite` 或非纯读 `EXEC`/`UNKNOWN` → 若 `handoffGraceRemaining > 0`，`handoffGraceRemaining--` 放行；当第 5 次非协议调用在 `PostToolUse` 结束且仍未完成换脑 Checkpoint 时，置 `forcedLedgerHandoff = true` 并向 `preemptCh` 非阻塞发送 `TurnPreemptContextHandoff`！
   - 当 `sofa_checkpoint` 在 `protocol_tools.go` 中成功持久化返回前：
     - 若处于 `handoffDraining`：`handoffRotations++`、`handoffCheckpointReady = true`，并在 `WrapHostTool` **构造好成功返回帧、即将退出的 `defer` 或异步 `time.AfterFunc(10*time.Millisecond)` / buffered `preemptCh`** 中发送 `TurnPreemptContextHandoff`（确保 `sofa_checkpoint` 的 gRPC 响应帧先发回插件！）。
7. **盲拒两击抢占（`DenyFeedbackMode == DenyFeedbackBlind`）**：
   - 每次 `PreToolUse` 返回 `Allow == false` 时，按门禁分类 key（`"handoff"` / `"read_quota"` / `"dup_read"` / `"checkpoint"` / `"pause"`）将 `DenyReason` 去重存入有序表 `pendingBlindDenyReasons`；
   - `turnBlindDenies++`；若 `(handoffDraining && turnBlindDenies >= 1) || (readBucket.Tokens() == 0 && turnBlindDenies >= 2)`，向 `preemptCh` 非阻塞发送 `TurnPreemptBlindGateDeny`。

### 步骤 3.2：在 `nib/session/runner.go` 编排换脑与续跑（严守 `funlen <= 80`）

1. 在 `openWorkPhaseSession` 中：
   - 调用 `caps, _ := cfg.Opener.Capabilities(ctx)`，将 `caps.SupportsPostToolContext` 与 `caps.DenyFeedbackMode` 设置到 `setup.gates`；
   - 调用 `setup.gates.SeedWorkspaceBaseline(ctx)` 建立初始 `WorktreeDigest`；
   - 在事件转发闭包 `emit` 中：拦截 `EventContextPressure` 与 `EventCompactionCompleted`（及 `EventAssistantUsage`）喂给 `setup.gates.ObserveSessionEvent(currentGen, ev)`——当返回需要被动压缩回注时，调用 `setup.gates.EnqueueCompactionRecoverySnapshot()` 将 `ExecutionFactLedger.FormatSnapshot() + "\n\n" + RecentDiarySummary()` 放入 `pendingAdvisoryContext`。
2. 在 `driveTurnLoop` 中将 `runOneTurn` 升级为返回 `(summary, preemptReason, err)`：
   - 先检查 `if out, ok := p.Gates.Outcome(); ok { return out, nil }`（**铁律 5：哪怕 `preemptReason != TurnPreemptNone`，只要已经拿到了 `sofa_complete_work` / `sofa_pause` / `sofa_request_decision` 终态，立刻直接返回终态，绝不开新会话！**）；
   - 分支 A：`preemptReason == TurnPreemptContextHandoff`：调用独立函数 `nextSess, handoffPrompt, rotErr := rotateSessionForContextHandoff(ctx, &p)`：
     1. 调用 `p.CloseSession(p.Session)` 关闭旧会话；
     2. 调用 `p.Gates.AdvanceGeneration()` 递增代际并清零旧高水位缓存；
     3. 在锁外调用 `snap := p.Gates.SampleHandoffWorkspaceSnapshot(ctx)`（`IncludeHandoffDetails: true`）；
     4. 调用 `p.OpenFreshSession(ctx)`（使用 `cleanSessionCfg`，强制 `SessionID = ""`, `ResumeSessionID = ""` 打开 0% 负载新会话，更新 `holder.set(fresh)` 并回调 `OnSessionOpened(fresh.ID(), caps)`！）；
     5. 组装四段式首轮 Prompt `buildWatermarkHandoffPrompt(p.InitialPrompt, p.Gates, snap)`（包含原始任务目标、`FormatHandoffDiarySummary` 16 KiB 最新交接单或超时兜底的 `ExecutionFactLedger.FormatSnapshot()`、`snap.DiffStat` + `snap.RecentCommits`、`snap.StatusShort` + 未送达的人类插话），赋给 `nextPrompt`（**不递增 `protocolAttempts`**），`continue` 进入新会话首轮！
   - 分支 B：`preemptReason == TurnPreemptBlindGateDeny`：
     - 不关会话，从 `p.Gates.DrainBlindDenyReasons()` 取出合并去重后的拒止原因，拼装 `nextPrompt = buildBlindDenyFeedbackPrompt(reasons)`（同样不乱扣 `protocolAttempts`，但仍受总 `MaxTurns` 安全上限约束），`continue` 立即把原因喂入下一轮！

---

## 4. 必过单测清单与精确验收命令

在 `nib/session/context_handoff_test.go` 编写以下 6 组核心状态机测试：
1. `TestWatermarkHandoff_80PercentDrainsToCheckpointAndOpensFreshSession`：模拟单 Turn 内第 3 步收到 `FillRatio = 0.82`，第 4 步发只读 `rg` 被 `HANDOFF_DRAINING` 拒绝，第 5 步调 `sofa_checkpoint` 提交 10 KiB 代码坐标交接单 → 断言旧会话被 `Abort` + `Close`、新会话以 `ResumeSessionID == ""` 打开、`OnSessionOpened` 收到新会话 ID、新会话首轮 Prompt 完整包含 10 KiB 交接单与 `WorkspaceSnapshot` 的 `DiffStat`/`StatusShort`！
2. `TestWatermarkHandoff_CleanWorktreeCheckpointSucceedsWithoutNoChangePenalty`：工作树 `NoChanges == true` 时冲到 80% 水位调 `sofa_checkpoint` → 断言成功换脑且 `Gates.ConsecutiveNoChangeCheckpoints() == 0`、`Gates.HandoffRotations() == 1`；验证连续换脑达 `4` 次上限后不再触发第 5 次主动换脑。
3. `TestWatermarkHandoff_CompleteWorkDuringDrainingExitsWithoutExtraSession`：`HANDOFF_DRAINING` 期间模型直接调用 `sofa_complete_work` → 断言 `RunWorkPhase` 立即返回 `OutcomeSucceeded`，`Opener.Open` 总调用次数严格为 `1`（绝不多开空会话）。
4. `TestWatermarkHandoff_StaleGenerationHighWatermarkIgnoredAfterRotation`：换到 `gen=2` 新会话后，注入一条延迟到达的 `gen=1, FillRatio=0.88` 旧事件 → 断言被代际栅栏丢弃，新会话绝不误入 `HANDOFF_DRAINING`。
5. `TestPassiveCompaction_ExplicitAndTokenDropIdempotentDedupAndSubagentFilter`：
   - 先发 `CompactionCompleted` → 断言 `highWaterTokens` 归零，紧随其后的 `180K -> 35K` 采样不会二次重复回注；
   - 反过来先测试无显式事件的 `180K -> 35K` 骤降触发回注，紧随其后迟到的 `CompactionCompleted` 也被幂等忽略；
   - 验证初期小波动 `6K -> 2K`（低于 `32K` 门槛）与带 `SubagentName != ""` 的 `12K` 事件 **0 误触发**。
6. `TestBlindDenyFeedback_TwoStrikesPreemptsTurnAndDeliversDeduplicatedPrompt`：模拟 `DenyFeedbackMode = DenyFeedbackBlind` 插件在 `Tokens == 0` 时单 Turn 内连续撞 2 次只读拒止 → 断言触发 `TurnPreemptBlindGateDeny` 中断当前盲跑 Turn，下一轮 `StartTurn` Prompt 收到去重后的单份拒止原因。

### 本片验收门禁命令

```bash
go test ./nib/session/... ./internal/session/... -count=1
go run ./cmd/hookspurity ./nib/...
go run ./scripts/check-go-quality.go
```
