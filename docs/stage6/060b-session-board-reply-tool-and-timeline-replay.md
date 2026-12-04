# 分片 060b（P0 最高优）：`session` 看板回帖工具 `sofa_post_message`、未回帖硬门禁与单轮统一对话重放

## 1. 目标与边界

1. **定义节点看板对话领域模型与可选回帖钩子（`internal/session/diary.go`）**：
   - 新增看板对话条目 `ConversationEntry`（携带单调时序序号 `TimelineSeq`、`Epoch`、关联检查点水位 `CheckpointSeq`、类别 `Kind`：`human_message` | `agent_reply` | `decision_request` | `decision_response` | `rerun_divider`、正文与结构化选项回答元数据）；
   - 新增可选钩子接口 `BoardMessageHooks`（`PostBoardMessage(ctx context.Context, message string) error`，`NoopControlHooks` 提供空实现），保持现有 `ControlHooks` 零破坏向后兼容；
   - 提供纯函数 `FormatInterleavedTimeline(checkpoints []TimelineCheckpoint, entries []ConversationEntry, restoredCheckpointSeq uint64) string`，按 `TimelineSeq` 严格升序穿插渲染历史 Checkpoint 日记与看板人机对话，并在 `restoredCheckpointSeq` 处显式标出工作区恢复水位线（区分“已落盘至当前工作区的历史进展”与“水位线之后已真实发生的人机对话/最新人类指令”）。
2. **新增非阻塞看板回帖宿主工具 `sofa_post_message` 与未回帖硬门禁（`internal/session/protocol_tools.go` & `gates.go`）**：
   - 在 `WorkProtocolTools` 中挂载宿主协议工具 `sofa_post_message`（参数 `{"message": string}`，非空白 Markdown 文本），调用 `BoardMessageHooks.PostBoardMessage` 将 `[Agent]` 回复写入节点看板对话流且**不结束当前会话轮次**；
   - **确定性硬门禁（消灭人类留言石沉大海）**：`GateController` 维护 `unrepliedHumanMessages int`（包括会话启动时传入的待回复人类留言数 `InitialUnrepliedHumanCount`，以及运行期通过 `PreToolUse` / `WrapHostTool` / `DrainTurnInterjections` 新抽到的 `HumanInterjection`）。当 `unrepliedHumanMessages > 0` 时，**物理拦截 `sofa_complete_work` 与任何自定义 `terminate` 工具**（返回明确协议拒绝提示：要求先调用 `sofa_post_message` 在看板正式回复人类提问/指令，或调用 `sofa_request_decision` / `sofa_pause_for_human` 挂起交接，严禁静默结束）；一旦 `sofa_post_message`、`sofa_request_decision` 或 `sofa_pause_for_human` 成功受理，将 `unrepliedHumanMessages` 清零（注：若人类留言同时带 `WaitForConfirmation == true`，原有 `mustPauseForHuman` Gate 1 继续生效，`sofa_post_message` 允许调用以发送回复正文，但仍须调用 `sofa_pause_for_human` 交还控制权）。
3. **修复跨 Epoch 恢复 Turn 倒置缺陷并补齐流式日志可观测性（`internal/session/runner.go`、`internal/harness/runtime/types.go`、`internal/worker/daemon/daemon.go`）**：
   - 新增 `EventKind`：`EventHumanInterjection`（序列化为 `"human_interjection"`）与 `EventBoardMessage`（序列化为 `"board_message"`）；每当宿主在运行期向 Session 注入 `HumanInterjection` 或受理 `sofa_post_message` 时，通过 `OnEvent` 实时发射对应日志事件，消除此前插话/回帖在日志流中完全不可见的黑盒问题；
   - **废除 `driveTurnLoop` 首轮孤立 Pre-turn 插话 + 次轮重复发送原始 `InitialPrompt` 的倒置逻辑**：`driveTurnLoop` 在发送首轮 `InitialPrompt` 之前若 `DrainTurnInterjections` 抽到排队中的人类留言，**绝不单独发一轮缺少主任务背景的孤立插话 Turn 再重发一遍原始 `InitialPrompt`**，而是直接将该批留言合并追加至首轮 `InitialPrompt` 末尾（若含 `WaitForConfirmation` 则同步附带只读回答并调用 `sofa_pause_for_human` 的明确指令），使模型在 Turn 1 即同时看到完整任务、历史时间线与最新人类输入，如同人类直接在对话输入框发言一样自然连贯。

**前置依赖**：`057`, `068`（可直接基于当前主干立即实施，零未完成前置阻塞）。

---

## 2. 涉及包与文件清单（严格限定 6 个核心文件 + 测试）

- `internal/harness/runtime/types.go`
- `internal/worker/daemon/daemon.go`（仅 `eventKindString` 映射新增 2 个枚举分支）
- `internal/session/diary.go`
- `internal/session/gates.go`
- `internal/session/protocol_tools.go`
- `internal/session/runner.go`
- `internal/session/session_test.go`（及新增 `internal/session/board_conversation_test.go`）

> **严禁越界修改**：本分片专注 `session` 协议工具、门禁与单轮 Prompt 组装逻辑，不修改 `NodeActor`、`RunActor`、`WorkerRunner`、REST Server 或 `web/` 前端文件（分别由 `060c` 与 `060d` 承接）。

---

## 3. 保姆级实现细则与防坑约束

### 3.1 `ConversationEntry` 与 `TimelineSeq` 穿插渲染（`internal/session/diary.go`）

```go
type ConversationKind string

const (
	ConversationKindHumanMessage     ConversationKind = "human_message"
	ConversationKindAgentReply       ConversationKind = "agent_reply"
	ConversationKindDecisionRequest  ConversationKind = "decision_request"
	ConversationKindDecisionResponse ConversationKind = "decision_response"
	ConversationKindRerunDivider     ConversationKind = "rerun_divider"
)

type ConversationEntry struct {
	ID                  string           `json:"id"`
	TimelineSeq         uint64           `json:"timeline_seq"`
	Epoch               uint64           `json:"epoch"`
	CheckpointSeq       uint64           `json:"checkpoint_seq,omitempty"`
	Kind                ConversationKind `json:"kind"`
	Text                string           `json:"text,omitempty"`
	WaitForConfirmation bool             `json:"wait_for_confirmation,omitempty"`
	CardID              string           `json:"card_id,omitempty"`
	DecisionKind        string           `json:"decision_kind,omitempty"`
	Question            string           `json:"question,omitempty"`
	Context             string           `json:"context,omitempty"`
	Options             []string         `json:"options,omitempty"`
	Recommended         string           `json:"recommended,omitempty"`
	SelectedOption      string           `json:"selected_option,omitempty"`
	Archived            bool             `json:"archived,omitempty"`
	CreatedAt           time.Time        `json:"created_at"`
}

// TimelineCheckpoint projects checkpoint metadata needed for chronological prompt interleaving
// without creating an import cycle between internal/session and internal/checkpoint.
type TimelineCheckpoint struct {
	Seq         uint64
	TimelineSeq uint64
	Epoch       uint64
	FinalSHA    string
	Diary       DiaryInput
}

type BoardMessageHooks interface {
	PostBoardMessage(ctx context.Context, message string) error
}
```
- `FormatInterleavedTimeline` 规则：
  - 自动忽略 `Archived == true` 的已归档旧轮条目；
  - 将 `TimelineCheckpoint` 与未归档 `ConversationEntry` 按 `TimelineSeq` 严格升序合并排序（兼容旧数据：若某条历史 `TimelineCheckpoint.TimelineSeq == 0`，排在所有 `TimelineSeq > 0` 条目之前并按 `Seq` 升序排列）；
  - 当存在 `restoredCheckpointSeq > 0` 时，在命中 `cp.Seq == restoredCheckpointSeq` 的检查点块正下方插入清晰水位线标记：
    `--- [Restored Workspace HEAD: Checkpoint #<seq> (<sha>) — uncommitted file edits after this point were rolled back on recovery, but all board messages below are authoritative and remain in effect] ---`；
  - 对 `ConversationKindDecisionRequest` 与 `ConversationKindDecisionResponse` 以清晰的 `[Agent Question]` / `[Human Decision Reply]` 对话轮格式渲染，让模型直观识别已提问过的问题和人类已给出的正式答复，绝不重复发起相同 `sofa_request_decision`。

### 3.2 `sofa_post_message` 工具与 `unrepliedHumanMessages` 门禁细则

1. 工具常量：`ToolSofaPostMessage = "sofa_post_message"`，归类为新增 `HostToolBoardReply`（计入业务进展活动但不抢占业务工具自定义配额，且在 `mustPauseForHuman == true` 期间**允许调用**，方便模型先发看板回复再调 `sofa_pause_for_human`）。
2. `GateControllerConfig` 新增：
   - `InitialUnrepliedHumanCount int`（供 `060c` 在新 Epoch 恢复时传入尚未被 Agent 回复过的人类留言数，例如人类对 `FAILED` 节点发留言唤醒、或在上一 Epoch 崩溃前发了留言但 Agent 尚未回帖；注：对 `sofa_request_decision` 的纯选项答复 `decision_response` 默认不强制要求额外回帖即可直接干活完成，而自由提问/指令 `human_message` 必须回帖反馈）；
   - `OnEvent func(runtime.Event)`（用于在 `PreToolUse`、`WrapHostTool`、`DrainTurnInterjections` 及 `sofa_post_message` 内发射 `EventHumanInterjection` 与 `EventBoardMessage`）。
3. 门禁拦截点：
   - 在 `WrapHostTool`（或 `completeWorkHandler` / `WrapCustomTerminateHandler`）中，若目标工具属于 `HostToolCompleteWork` 或 `HostToolCustomTerminate` 且 `g.unrepliedHumanMessages > 0`：
     - 调用 `g.recordRejectedHandoff()`；
     - 返回 `modelProtocolRejection("unanswered human board message(s) pending: call sofa_post_message to reply to the human operator on the node board before completing work")`！
   - 当 `sofa_post_message` 校验 `message` 非空白且 `PostBoardMessage` 成功后，原子执行 `g.clearUnrepliedHumanMessages()` 并通过 `OnEvent` 发射 `EventBoardMessage{Text: trimmedMsg}`。

### 3.3 `driveTurnLoop` 首轮合并规则（`internal/session/runner.go`）

- 当 `!scheduledSent` 时调用 `p.Gates.DrainTurnInterjections(ctx)`：
  - 若 `len(drained) > 0`：将其格式化为追加在 `nextPrompt`（即 `p.InitialPrompt`）之后的 `## Latest Human Board Messages` 段落（若 `p.Gates.MustPauseForHuman()` 为真，末尾追加只读回答并调用 `sofa_pause_for_human` 的要求），然后将 `scheduledSent = true` 并**在同一个首轮 `runOneTurn(ctx, p, nextPrompt)` 中一并发送**！
  - 彻底删除原先“先跑一轮无 `InitialPrompt` 的 `interjectionPrompt`，下一轮再重发原始 `InitialPrompt`”的双 Turn 分裂分支。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`internal/session/board_conversation_test.go`**：
   - **时序穿插与水位线渲染**：构造 `#1 human_message` -> `#2 agent_reply` -> `#3 Checkpoint #1` -> `#4 decision_request + Checkpoint #2` -> `#5 decision_response` -> `#6 human_message`（模拟崩溃前未打 Checkpoint #3），断言 `FormatInterleavedTimeline(..., restoredCheckpointSeq=2)` 严格按 `#1..#6` 顺序输出，且水位线精确落在 `#4 (Checkpoint #2)` 之后、`#5` 之前；同时验证 `Archived: true` 条目被过滤。
   - **`unrepliedHumanMessages` 硬门禁拦截与放行**：
     - 注入一条 `HumanInterjection`（`WaitForConfirmation: false`）后，模型直接调 `sofa_complete_work`（及自定义 `terminate` 工具）被宿主拒绝并提示需先调用 `sofa_post_message`；
     - 模型随后调用 `sofa_post_message({"message": "已完成路径兼容处理"})` 成功触发 `PostBoardMessage` 钩子并发射 `EventBoardMessage`，再次调用 `sofa_complete_work` 立即放行通过。
   - **`WaitForConfirmation == true` 组合验证**：人类发送带 `WaitForConfirmation: true` 的插话后，模型可调用只读工具与 `sofa_post_message` 回复，但调用修改工具或 `sofa_complete_work` 仍被拦截，直至调用 `sofa_pause_for_human` 进入 `OutcomeWaitingHuman`。
   - **首轮单 Turn 合一验证**：启动前队列中已有待消费插话，调用 `RunWorkPhase` 验证模型在**第 1 个 Turn** 同时收到 `InitialPrompt` 与该插话内容，且不会在第 2 个 Turn 重复收到原始 `InitialPrompt`；同时 `OnEvent` 收到 `EventHumanInterjection`。
2. **`internal/worker/daemon/daemon_log_metadata_test.go`**：
   - 验证 `EventHumanInterjection` 与 `EventBoardMessage` 经 `WorkerDaemon` 映射为 `"human_interjection"` 与 `"board_message"` 并正常走通 `068` 脱敏管线。
