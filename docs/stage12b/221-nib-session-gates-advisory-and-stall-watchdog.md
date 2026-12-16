# 分片 221：`GateController` 双通道预算门禁接线、单次原子尾注缓冲与提交后空转看门狗升级

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [anti-amnesia-and-read-loop-design.md](./anti-amnesia-and-read-loop-design.md)（尤其第 4.2、4.4 节）。
> **前置依赖**：`220`。
> **工作量预算**：`C=3, B=2, L=2 (≈1.1k LOC 相关门禁段), S=2, G=0 => SWU=9`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  将分片 `220` 的 `WorkspaceProbe`、`CappedReadOnlyBucket` 与 `SnapshotReadDedup` 正式接入 `nib/session/GateController` 与 `checkpoint_watchdog.go`：
  1. **双通道全覆盖（铁律 7）**：在非宿主工具通道（`PreToolUse` + `PostToolUseContext`）与宿主受管工具通道（`WrapHostTool` 的 `admitHostToolCall` + `finishHostToolCall`）上同步执行重复读锁、只读令牌桶准入与事后 `WorkspaceProbe.Snapshot` 指纹结算；
  2. **原子尾注缓冲 `pendingAdvisoryContext`（铁律 9）**：支持插件 `SupportsPostToolContext == true` 时直接通过 `PostToolUseOutput.AdditionalContext` 回传；否则缓存至 `pendingAdvisoryContext`，在下次 `PreToolUse` 最终判定 `Allow == true` 时单次原子取出填入 `AdditionalContext`，或在 `Allow == false` 时拼入 `DenyReason`（零重复、零吞没）；
  3. **升级 `checkpoint_watchdog.go` 提交后空转检测**：引入 `CallsSinceLastMutation`（默认软阈值 `45`、硬阈值 `60`），堵死“先交一次 Git Commit 清零 `consecutiveNoChangeCheckpoints`，随后原地空转近百次只读命令”的免死金牌漏洞，同时为换脑强制 Checkpoint 预留 `IsHandoffCheckpoint` 免记过失开关。
- **严禁触碰的禁区**：
  - **严禁绕过原有安全门禁（铁律 7）**：只读令牌桶放行（包括 `ToolCategoryWrite` 放行）必须排在 `NegotiationOnly`、`roundComplete`、`checkpointPending`、`pauseRequested`、`mustPauseForHuman` 以及 `QuotaTracker` 既有门禁**之后**，绝不可让 `WRITE` 跳过既有门禁；
  - **严禁超过函数长度红线（铁律 1）**：`gates.go` 中现有的 `PreToolUse`、`PostToolUse`、`admitHostToolCall`、`finishHostToolCall` 已接近 40~65 行，**严禁往现有大函数里直接塞 30 行 `if/else`**！必须把新增预算逻辑放入独立新文件 `nib/session/gates_read_budget.go`，主函数每个挂载点只增加 **1~3 行** 方法调用；
  - 本片暂不接入 80% 水位换脑循环（留给 `223`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/session/gates_read_budget.go` | `GateController` 的只读配额准入/结算、`WorkspaceProbe` 采样与 `pendingAdvisoryContext` 原子投递 |
| Modify | `nib/session/gates.go` | `GateControllerConfig` 新增配置项；在 `PreToolUse`/`PostToolUseContext`/`WrapHostTool` 各挂 2~3 行调用 |
| Modify | `nib/session/checkpoint_watchdog.go` | 并入 `CallsSinceLastMutation` 提交后空转软/硬警告及换脑 Checkpoint 免记过失判定 |
| Modify | `nib/session/runner.go` | `WorkSessionConfig` 透传 `WorkspaceProbe`/`ReadOnlyCallCap`/`PostCommitStallThreshold` 并绑定 `PostToolUseContextHook` |
| Create | `nib/session/gates_read_budget_test.go` | 验证双通道扣券/回血、并发 4 工具 `pendingAdvisoryContext` 单次消费与 `Allow=false` 不丢失 |
| Modify | `nib/session/checkpoint_watchdog_test.go` | 新增提交一次后连跑 60 次只读触发 Post-Commit Stall 及持续编辑文档 0 误杀单测 |

---

## 3. 保姆级实现步骤与精确代码骨架

### 步骤 3.1：扩展 `GateControllerConfig` 与 `GateController` 字段（`nib/session/gates.go`）

1. 在 `GateControllerConfig` 中新增：
   ```go
   WorkspaceProbe                  WorkspaceProbe
   PermissionMode                  string
   ReadOnlyCallCap                 int // <= 0 uses DefaultReadOnlyCallCap (35)
   PostCommitStallSoftThreshold    int // <= 0 uses DefaultPostCommitStallSoftThreshold (45)
   PostCommitStallHardThreshold    int // <= 0 uses DefaultPostCommitStallHardThreshold (60)
   SupportsPostToolContext         bool
   DenyFeedbackMode                runtime.DenyFeedbackMode
   ```
2. 在 `GateController` 中新增（由 `g.mu` 保护，并保持 `inFlightReadMeta map[string]inFlightReadRecord` 记录飞行中调用的 `canonicalReadKey` 与 `commandPreview` 以便 `PostToolUse` 关联结算）：
   ```go
   workspaceProbe               WorkspaceProbe
   readBucket                   *CappedReadOnlyBucket
   readDedup                    *SnapshotReadDedup
   inFlightReadMeta             map[string]inFlightReadRecord
   pendingAdvisoryContext       string
   supportsPostToolContext      bool
   denyFeedbackMode             runtime.DenyFeedbackMode
   postCommitStallSoftThreshold int
   postCommitStallHardThreshold int
   handoffDraining              bool // 由 223 置位，本片在 checkpoint_watchdog 中提前识别豁免
   ```
3. 提供 `SeedWorkspaceBaseline(ctx context.Context)` 方法：若 `g.workspaceProbe != nil`，在 `RunWorkPhase` 首轮开始前调一次 `Snapshot(ctx, WorkspaceProbeRequest{})`，将初始 `Digest` 喂给 `readBucket.SeedInitialDigest(snap.Digest)` 与 `readDedup.OnDigestChanged(snap.Digest)`，确保第 1 次工具调用有准确的初始参照基线。

### 步骤 3.2：在 `nib/session/gates_read_budget.go` 中实现锁外采样与原子尾注（严防持锁 I/O！）

1. **铁律：严禁在持有 `g.mu` 期间调用 `g.workspaceProbe.Snapshot(ctx, ...)`**！
   - 正确写法：`PostToolUseContext(ctx, input)` 与 `WrapHostTool` 在工具执行完毕后，**先在锁外**调用 `snap := g.sampleWorkspaceSnapshot(ctx)`（内部若 `g.workspaceProbe == nil` 返回空 `WorkspaceSnapshot{}`；若 `Snapshot` 报错则记录一次会话警告事件并退化为空 `Digest`，绝不因探测瞬态失败把整个节点打崩）；然后再加 `g.mu.Lock()` 调用 `g.settleReadBudgetLocked(...)`。
2. **`PreToolUse` 挂载顺序（在 `gates.go` 第 758 行 `duplicatePreToolOutputLocked` 之后、`reservePreToolQuotaLocked` 之前）**：
   - 调用 `if denyOut := g.preToolReadGuardLocked(input, additionalCtx); denyOut != nil { return *denyOut, nil }`：
     1. 先算 `readKey, isPureRead := BuildCanonicalReadKey(input.Category, input.ToolName, input.ArgumentsJSON, input.CommandPreview)`；
     2. 若 `isPureRead`，调 `g.readDedup.CheckBefore(readKey)`——若不通过，构造 `Allow: false` 并调 `g.attachPendingAdvisoryOnDenyLocked(denyReason)` 返回；
     3. 调 `g.readBucket.Admit(input.Category, input.ToolName, input.CommandPreview)`——若不通过，同样调 `g.attachPendingAdvisoryOnDenyLocked(denyReason)` 返回；
   - 当所有门禁（含 `QuotaTracker`）全部通过、准备返回 `Allow: true` 时，最后一步调用：
     ```go
     if g.denyFeedbackMode.EffectiveInline() {
         additionalCtx = appendContext(additionalCtx, g.consumePendingAdvisoryLocked())
     }
     ```
     其中 `consumePendingAdvisoryLocked()` 读取 `g.pendingAdvisoryContext` 并立即将其置为 `""`；而 `attachPendingAdvisoryOnDenyLocked(reason string) string` 在 `g.denyFeedbackMode.EffectiveInline()` 时同样原子取出 `g.pendingAdvisoryContext`（置空）并换行拼到 `reason` 后面！这样：
     - 同一轮模型并发发 4 个 `PreToolUse` 时，只有第 1 个拿到锁的调用会消费掉 `pendingAdvisoryContext`，其余 3 个拿到 `""`（**零重复刷屏**）；
     - 哪怕第 1 个调用被门禁 `Allow = false` 拒绝，提示也会拼进 `DenyReason` 里喂给模型（**零吞没丢失**）！
3. **`PostToolUseContext(ctx, input) (runtime.PostToolUseOutput, error)` 实现**：
   - 先调用原有的 `g.PostToolUse(ctx, input)` 完成 `inFlightNonHost` 释放与失败配额回滚；
   - 锁外调用 `snap := g.sampleWorkspaceSnapshot(ctx)`；
   - 加锁执行 `advisory := g.settleNonHostReadBudgetLocked(input, snap)`（包含 `readDedup.OnDigestChanged` / `RecordAfter` + `readBucket.Settle` + 若 `CallsSinceLastMutation` 越过 `postCommitStallSoftThreshold`/`HardThreshold` 则追加一行 Stall 告警）；
   - 若 `advisory != ""`：
     - 当 `g.supportsPostToolContext` 为 `true` 时，直接放入 `runtime.PostToolUseOutput{AdditionalContext: advisory}` 返回；
     - 当 `g.supportsPostToolContext` 为 `false` 时，调用 `g.queuePendingAdvisoryLocked(advisory)` 缓存，留给下一次 `PreToolUse` 或 `WrapHostTool` 捎带投递！
   - 在 `runner.go` 的 `assembleSessionConfig` 中同时设置 `cfg.PostToolUseHook = gates.PostToolUse` 与 `cfg.PostToolUseContextHook = gates.PostToolUseContext`。
4. **`WrapHostTool` 双通道对齐**：
   - 在 `admitHostToolCall` 中：对 `kind == HostToolReadOnly` 或 `kind == HostToolBusiness` 调用 `g.readBucket.Admit(...)`（映射 `HostToolReadOnly -> ToolCategoryRead`，`HostToolBusiness -> ToolCategoryUnspecified`；`HostToolCheckpoint`/`CompleteWork`/`Handoff`/`BoardReply`/`Negotiation` 属于协议工具自动豁免）；
   - 在 `finishHostToolCall`（先锁外 `sampleWorkspaceSnapshot`）中：对非协议工具结算 `readBucket.Settle`，并将任何 `advisory` 或 `consumePendingAdvisoryLocked()` 追加到 `out.TextResultForLLM` 尾部。

### 步骤 3.3：升级 `nib/session/checkpoint_watchdog.go`

1. 新增常量：
   ```go
   const (
   	DefaultPostCommitStallSoftThreshold = 45
   	DefaultPostCommitStallHardThreshold = 60
   )
   ```
2. 在 `updateNoChangeWatchdogLocked(result CheckpointResult)` 顶部：若 `g.handoffDraining` 为 `true`，**直接 `return`（不递增 `consecutiveNoChangeCheckpoints`，铁律 5）**！
3. 扩展 `noChangeWatchdogReportLocked()`：
   - 计算 `callsStalled := g.callsSinceLastMutationLocked()`；
   - 若 `count >= g.noChangeHardThreshold || callsStalled >= g.postCommitStallHardThreshold`：输出硬警告（指明连续空 Checkpoint 数或 `callsStalled` 次无任何文件变更调用，要求立即修改文件或调用 `sofa_request_decision`）；
   - 否则若 `count >= g.noChangeSoftThreshold || callsStalled >= g.postCommitStallSoftThreshold`：输出软警告；
   - 在 `checkpointAcceptedPayload` 中当 `callsStalled > 0` 时一并附带 `"calls_since_last_mutation": callsStalled` 字段，方便模型与日志直观可见。

---

## 4. 必过单测清单与精确验收命令

1. `TestGateController_PostCommitStall93ShellCallsBlockedAndWarned`（复现 `s213a` 18:19 故障）：
   - 先模拟一次文件变更并提交 `sofa_checkpoint`（`CommitSHA` 从 `sha1` 推进到 `sha2`，`consecutiveNoChangeCheckpoints == 0`）；
   - 随后连续发互不重复的只读 `shell`：断言第 25 次起收到 `[HARNESS BUDGET]`，第 36 次在 `PreToolUse` 被硬拒；若通过测试回血 +15 后继续只读不改文件，累计 `CallsSinceLastMutation >= 45` / `60` 时精准产出 Post-Commit Stall 软/硬警告！
2. `TestGateController_ContinuousMarkdownOrArtifactEditsZeroFalsePositive`：模拟纯文档任务连续 80 步每隔 5~10 次读取就修改一次文档（`WorkspaceProbe` 返回新 `Digest`），断言全程 **0 次拒止、0 次 Stall 误报**。
3. `TestGateController_PendingAdvisorySingleShotAcrossConcurrentPreToolUse`：当 `SupportsPostToolContext = false` 时，产生一条预算警告后并发发起 4 个 `PreToolUse(Allow=true)`，断言**恰好只有 1 个**响应携带该警告；再测试下一个 `PreToolUse` 被其他门禁判定 `Allow=false` 时，警告被拼入 `DenyReason` 绝不丢失。
4. `TestGateController_HostReadOnlyToolConsumesReadBucket`：验证连续调用 `sofa_prev_epoch_read_file`（`HostToolReadOnly`）同样受 35 次令牌桶与同快照 3 次重复读锁约束，而 `sofa_checkpoint` / `sofa_request_decision` 在 `Tokens == 0` 时畅通无阻。

### 本片验收门禁命令

```bash
go test ./nib/session/... ./internal/session/... -count=1
go run ./cmd/hookspurity ./nib/...
go run ./scripts/check-go-quality.go
```
