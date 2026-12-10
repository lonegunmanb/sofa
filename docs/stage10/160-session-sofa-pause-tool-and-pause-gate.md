# 分片 160：`sofa_pause` 协议工具、`pausePending` 暂停门控与 `OutcomePaused`（`internal/session`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) Track B 章节与 [cooperative-pause-design.md](./cooperative-pause-design.md) 全文（尤其 D2、D3、D4、§6 红线）。
> **前置依赖**：无（纯 `internal/session` 领域包，零 Actor / daemon / HTTP 依赖）。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 新增 `GateControllerConfig.PauseRequested func() bool`，并在 `GateController` 的**两个**工具门控点（`PreToolUse` 与 `WrapHostTool`）增加「暂停门控」：暂停被请求时拒绝除 `sofa_pause` 与豁免工具外的所有工具；
  2. 新增 typed tool `sofa_pause`（常量 `ToolSofaPause`），成功后保存检查点并以新的 `OutcomePaused` 结束本轮；
  3. `driveTurnLoop` 在暂停被请求时改用暂停提醒提示词推动模型调用 `sofa_pause`；
  4. `WorkSessionConfig` 新增 `PauseRequested func() bool` 并仅在 **Work 阶段**传给 `GateControllerConfig`。
- **严禁触碰的禁区**：
  - 严禁修改 `internal/worker/**`、`internal/actor/**`、`internal/sandbox/**`、`web/**`；
  - 严禁改变 `sofa_checkpoint` 既有行为与文案；
  - 严禁给 QC / 协商 / 仲裁专家会话接线 `PauseRequested`（设计 D4）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/session/gates.go` | `OutcomePaused` 常量；`GateControllerConfig.PauseRequested`；`GateController.pauseRequested` 字段；`PauseRequested()` 访问器；两个门控点；`completePause` 辅助 |
| Modify | `internal/session/protocol_tools.go` | `ToolSofaPause` 常量；在 `WorkProtocolTools` 注册 `sofa_pause`（`HostToolHandoff`）；`pauseHandler`；`pauseSchemaJSON`（复用 `checkpointSchemaJSON()` 结构） |
| Modify | `internal/session/remediation.go` | 新增 `pauseRequestedDenialReason` 常量（紧邻 `checkpointRequiredDenialReason`） |
| Modify | `internal/session/runner.go` | `WorkSessionConfig.PauseRequested`；`RunWorkPhase` 构造 `GateController` 时透传；`driveTurnLoop` 暂停提醒提示词 |
| Create | `internal/session/pause_gate_test.go` | 全部新增 Tier 1 单测（见 §3.5） |

> 开始前先执行 `Select-String -Path internal/session/*.go -Pattern 'checkpointReminderPrompt'` 找到该提示词定义文件，新提示词 `pauseReminderPrompt` 与它放在同一个文件。

---

## 3. 核心契约与保姆级步骤

### 3.1 常量与文案（逐字）

```go
// gates.go
OutcomePaused OutcomeStatus = "paused" // 与既有 OutcomeSucceeded 等并列

// protocol_tools.go
ToolSofaPause = "sofa_pause" // 与 ToolSofaCheckpoint 并列

// remediation.go
const pauseRequestedDenialReason = "pause requested: call sofa_pause with a structured diary entry (completed, next_steps) to hand control back to the controller before continuing"

// 提示词文件（与 checkpointReminderPrompt 同文件）
const pauseReminderPrompt = "The run controller has requested a pause. Do not call any other tool. Call sofa_pause now with a structured diary entry (completed and next_steps) so your progress is saved and control returns to the controller."
```

`sofa_pause` 的 `HostToolSpec.Description` 逐字：`"Hand control back to the run controller after it requested a pause: persist a structured progress diary and workspace checkpoint, then stop."`

### 3.2 `GateController` 改动

1. `GateControllerConfig` 末尾追加字段 `PauseRequested func() bool`；`GateController` 增加同名不可变字段 `pauseRequested func() bool`（和 `onActivity` 等一样在 `NewGateController` 里拷贝）。
2. 新增方法：
   ```go
   // PauseRequested reports whether the controller asked this session to hand in its work.
   func (g *GateController) PauseRequested() bool {
       return g.pauseRequested != nil && g.pauseRequested()
   }
   ```
   注意：**不要**在持有 `g.mu` 时依赖它做长耗时操作；`pauseRequested()` 是原子读，可以在锁内调用。
3. **门控点 A — `PreToolUse`**（`gates.go` 约 L527–541 的 Gate 2 之后、Gate 1 `mustPauseForHuman` 之前）插入：
   ```go
   // Gate 2b: pause requested locks every tool except sofa_pause and the human-escalation tools.
   if g.PauseRequested() && input.ToolName != ToolSofaPause && !isExemptFromCheckpointGate(input.ToolName) {
       g.mu.Unlock() // 仅当该处实际持锁时才需要；以该函数既有的返回方式为准，照抄 Gate 2 deny 分支的写法
       return runtime.PreToolUseOutput{Allow: false, DenyReason: pauseRequestedDenialReason, AdditionalContext: additionalCtx}, nil
   }
   ```
   > 上面的解锁/返回方式必须**逐行照抄紧邻的 Gate 2 deny 分支**（它如何处理 `g.mu`、`additionalCtx`），不要自己发明。
4. **门控点 B — `WrapHostTool`**（约 L667–682 的 Gate 2 之后）插入。`sofa_pause` 的 kind 是 `HostToolHandoff`，**不要**新增 kind，判断一律用工具名 `toolName != ToolSofaPause`：
   ```go
   if g.PauseRequested() && toolName != ToolSofaPause && !isExemptFromCheckpointGate(toolName) {
       g.mu.Unlock()
       return gateDenyFailure(appendContext(pauseRequestedDenialReason, interjectionCtx)), nil
   }
   ```
   （`g.mu.Unlock()` 与返回写法同样照抄 Gate 2 的 `!allowed` 分支。）
5. **顺序与互斥要求**：暂停门控排在 `checkpointPending` Gate 2 **之后**、`mustPauseForHuman` Gate 1 **之前**。若不处理，检查点 pending 且暂停被请求时，Gate 2 会先拒绝并要求模型调用 `sofa_checkpoint`，而该调用又会被暂停门控拒绝，两个门控互相驱赶、模型无所适从。因此**必须在两处 Gate 2 加前置短路**：暂停被请求时跳过 Gate 2，即把条件改为 `if !g.PauseRequested() && g.checkpointPending && ...`（两个门控点各改一处）。这样暂停被请求时，模型读到的拒绝文案永远是 `pauseRequestedDenialReason`。

### 3.3 `sofa_pause` 处理器 `pauseHandler`

逐步照抄 `checkpointHandler`（`protocol_tools.go` L406–449），差异如下：

1. 在严格 JSON 解码前先判断：`if !gates.PauseRequested() { return modelProtocolRejection("sofa_pause is only available after the controller requested a pause"), nil }`（返回类型以同文件其他 `modelProtocolRejection` 用法为准）。
2. 解码、`completed`/`next_steps` 非 nil 校验、`diary.Validate()`、`gates.hooks.ValidateWorkspaceForHandoff(ctx)`（失败走与 `checkpointHandler` 相同的 `RecordRemediableWorkspaceFailure` 分支）、`gates.hooks.OnCheckpointRequested(ctx, diary)`（失败返回 `"checkpoint failed: %v"` 同款）——**全部沿用**。
3. 成功后调用 `gates.completePause(diary)`（新增，见下），返回 `modelAcceptedJSON(map[string]any{"accepted": true})`。
4. `completePause(diary DiaryInput)`：持锁依次执行 `completeCheckpoint` 里清零计数器的同款字段重置（`checkpointPending=false`、`roundsSinceCheckpoint=0`、`businessToolsSinceCheckpoint=0`、`lastCheckpointAt=g.now()`、`turnBusinessTools=0`、`turnCheckpointCalls++`、`diaries=append(diaries, diary)`），然后调用 `g.completeRoundLocked`/`completeRound`（以现有 `completeRound(PhaseOutcome)` 的真实签名为准）写入 `PhaseOutcome{Status: OutcomePaused, Summary: "paused at controller request"}`。**不要**复制粘贴重置逻辑：把 `completeCheckpoint` 里的重置抽成私有 `resetCheckpointCountersLocked(diary)`，`completeCheckpoint` 与 `completePause` 共用，并确认 `checkpoint_threshold_test.go` 仍全绿。
5. 注册：在 `WorkProtocolTools` 中、`sofa_checkpoint` 注册之后追加：
   ```go
   specs = append(specs, runtime.HostToolSpec{Name: ToolSofaPause, Description: "...(§3.1 逐字)...", ParametersJSONSchema: checkpointSchemaJSON()})
   handlers[ToolSofaPause] = gates.WrapHostTool(ToolSofaPause, HostToolHandoff, "", pauseHandler(gates, opts.WritablePaths))
   ```
   变量名以该函数实际使用的为准。`HostToolHandoff` 保证它受「并发工具屏障」与「未回复人类留言硬门禁」约束（后者由豁免的 `sofa_post_message` 解开）。
6. 注册 `sofa_pause` 会使「工具清单」类测试的期望值变化：执行 `Select-String -Path internal -Recurse -Pattern 'sofa_pause_for_human' -Include *_test.go` 找出枚举工具名的断言并**补上 `sofa_pause`**，不得删除断言。

### 3.4 `runner.go` 改动

1. `WorkSessionConfig` 增加 `PauseRequested func() bool`；`RunWorkPhase`（约 L209–212 构造 `GateControllerConfig` 处）透传 `PauseRequested: cfg.PauseRequested`。其余 3 处 `NewGateController`（QC / 协商 / 仲裁，约 L348、L507、L621、L691）**不得**设置该字段。
2. `driveTurnLoop`（约 L761–825）：在选择下一轮提示词的位置，**最先**判断 `if p.Gates.PauseRequested() { prompt = pauseReminderPrompt }`，排在 `CheckpointPending` 与 `MustPauseForHuman` 分支之前；同时第一轮开始前（`DrainTurnInterjections` 之后）同样判断一次，保证「暂停请求先于会话启动」时首轮提示词就是暂停提醒。
3. 轮末 `if out, ok := p.Gates.Outcome(); ok { return out, nil }` 已能返回 `OutcomePaused`，无需改动；但要确认后续对 `PhaseOutcome.Status` 做 `switch` 的代码（`Select-String -Path internal -Recurse -Pattern 'OutcomeWaitingHuman'`）是否有 `default: error` 分支——**只记录不修改**（`internal/worker/**` 属于分片 `161`），并把发现写进提交说明。

### 3.5 TDD 测试清单（`internal/session/pause_gate_test.go`，`package session_test`，风格对齐 `checkpoint_threshold_test.go` / `gates_test.go`）

先新建文件并写全部测试，运行 `go test ./internal/session/ -run Pause -count=1` 确认**编译失败或断言失败**（Red），再实现。

| 测试名 | 断言 |
| :--- | :--- |
| `TestPauseGate_DeniesBusinessToolsWhenRequested` | `PauseRequested` 恒真：`PreToolUse("bash")` 返回 `Allow=false` 且 `DenyReason` 逐字等于 `pauseRequestedDenialReason` 的值 |
| `TestPauseGate_AllowsToolsWhenNotRequested` | `PauseRequested` 为 `nil` 与恒假两种配置：`PreToolUse("bash")` 均 `Allow=true`（向后兼容红线） |
| `TestPauseGate_ExemptsAskAndBoardTools` | 暂停被请求时 `sofa_request_decision` / `sofa_pause_for_human` / `sofa_escalate`(需 `AgentEscalatedFallbacks`) / `sofa_post_message` 经 `callHostTool` **不**返回 `pause requested` |
| `TestPauseGate_DeniesCheckpointAndCompleteWork` | 暂停被请求时 `sofa_checkpoint`、`sofa_complete_work` 的 `TextResultForLLM` 包含 `pause requested` |
| `TestPauseGate_SkipsCheckpointGateWhenPauseRequested` | `checkpointPending` 为真且暂停被请求：业务工具被拒的文案是 `pause requested…`，不含 `checkpoint required` |
| `TestSofaPause_RejectedWhenNotRequested` | 未请求暂停时调用 `sofa_pause`：返回协议拒绝，文案包含 `only available after the controller requested a pause`，`gates.Outcome()` 返回 `ok=false` |
| `TestSofaPause_SuccessSetsOutcomePaused` | 请求暂停后调用 `sofa_pause`，入参 `{"completed":["work"],"next_steps":["continue"]}`：结果含 `"accepted":true`；`gates.Outcome()` 返回 `OutcomePaused`；`OnCheckpointRequested` 钩子被调用恰好 1 次 |
| `TestSofaPause_ValidatesDiary` | 缺 `next_steps` → 失败且 `Outcome()` 无 |
| `TestSofaPause_WorkspaceValidationFailureIsRemediable` | `ValidateWorkspaceForHandoff` 返回错误 → 失败，且与 `sofa_checkpoint` 一样累加可整改失败计数、`Outcome()` 无 |
| `TestSofaPause_AfterOutcomeFurtherToolsDenied` | `OutcomePaused` 之后任意工具走既有 Gate 3（`round already complete`） |
| `TestDriveTurnLoop_UsesPauseReminderPrompt` | 用 `session_test.go` 里现成的脚本化 fake runtime 写：`PauseRequested` 为真时第一轮提示词等于 `pauseReminderPrompt`；fake 在该轮调用 `sofa_pause` 后 `RunWorkPhase` 返回 `OutcomePaused` |
| `TestQCGatesIgnorePauseRequested` | `RunQCPhase`（或其构造的 gates）在 `WorkSessionConfig.PauseRequested` 为真时仍正常放行业务工具（D4） |

> 辅助函数（如脚本化 runtime）先在 `session_test.go` / `negotiation_test.go` 里找现成的并复用；`pause_gate_test.go` 里只写测试，不重复造 helper。

### 3.6 验证与提交

```powershell
gofmt -w internal/session
go vet ./...
go test ./internal/session/... -count=1
go test ./... -count=1
git diff --name-only HEAD | Select-String -Pattern 'contracts/actors|internal/actor/gen/(merge|registry)|verification/tla|wontonsched'
```

最后一条默认预期无输出；若有输出，按 [设计文档 §6.1](./cooperative-pause-design.md) 评估处理（允许修改，但须重跑 TLC 并单独成片）。全绿后原子 `git commit` & `git push`，`git status` 干净再进入分片 `161`。
