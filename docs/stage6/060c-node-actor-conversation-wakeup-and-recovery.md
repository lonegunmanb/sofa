# 分片 060c（P0 最高优）：`NodeActor` 全局 `TimelineSeq` 看板对话持久化、智能唤醒与跨机器恢复

## 1. 目标与边界

1. **`NodeActor` 全局单调 `TimelineSeq` 与统一看板对话持久化（`internal/checkpoint/model.go` & `internal/actor/node/`）**：
   - `checkpoint.CheckpointRecord` 新增 `TimelineSeq uint64 \`json:"timeline_seq,omitempty"\``；
   - `NodeActor` 持久化状态新增 `NextTimelineSeq uint64`、`Conversation []session.ConversationEntry` 与 `PendingUnrepliedHumanCount int`：
     - 每次 `BeginCheckpoint`、`EnqueueInterjection`、`PostBoardMessage`（新增 Actor RPC）、`ReportNodeOutcome(StatusWaitingHuman)`（生成 `request_decision` / `pause_for_human` 卡片）、`SubmitDecision`（记录 `decision_response`）、`AdvanceForRework` 及 `ResetForRerun` 时，统一从 `NextTimelineSeq` 分配全局严格递增序号并记录当时的最新已完成检查点序号 `CheckpointSeq`；
     - 保持原有 `PendingInterjections`、`InterjectionLog`、`DecisionCards` 字段同步更新，确保既有 API、CLI 与后续 Stage 7 IM 网关零退化兼容。
2. **非运行态人类留言智能唤醒与 `Rerun` 历史对话开关（`internal/actor/node/` & `internal/actor/run/`）**：
   - **智能唤醒（对齐 `/grill-me` 契约）**：扩展 `EnqueueInterjectionReq` 新增可选 `RunPaused bool`；当人类向节点发送留言时：
     - `RUNNING` / `QUEUED_SLOT`：入队 `PendingInterjections` 并写入 `Conversation`，由运行中 Worker 实时 `Drain`；
     - `WAITING_HUMAN`（当前挂起卡片为 `request_decision` 或 `pause_for_human`）：自动将该挂起卡片结算（若留言直接代替了点选卡片，将卡片标为 `ANSWERED` 并填入 `AnswerText`），若 `!ManualPaused && !req.RunPaused`，**立即递增 `CurrentEpoch++` 进入 `QUEUED_SLOT` 调度恢复执行**；若当前挂起卡片为 `trap_human` 或 `trap_pr_closed`，返回 `ErrInvalidDecision` 明确拒绝（提示 `trap` 后置审批卡必须选择声明的审批选项，禁止绕过 `after` 链路由）；
     - `FAILED`：写入 `Conversation`（累加未回复计数），若 `!ManualPaused && !req.RunPaused`，**立即递增 `CurrentEpoch++` 进入 `QUEUED_SLOT` 定向唤醒该节点恢复执行**（新 Epoch 自动获得满额 `max_qc_rounds` / `max_gatekeeper_reworks` / `tool_call_quota`，同时保留 `QCLedgerSnapshot` 未决问题账本）；同时 `RunActor` 新增/扩展唤醒支持（如 `NotifyNodeEvent` 收到 `StatusQueuedSlot`/`StatusRunning` 或专用 `WakeFailedNode` 方法时，若 `RunActor.Status == RunStatusFailed` 且未手动暂停，自动将 `RunActor.Status` 切回 `RunStatusRunning` 并重挂 `ReconcileReminder`，**仅恢复该目标节点而不误唤醒同 Run 下其他无关 `FAILED` 兄弟节点**）；
     - `PAUSED`（或 `RunPaused == true`）：仅持久化写入 `Conversation` 与待回复计数，保持暂停态待 `Resume` 时一并生效；
     - `SUCCEEDED` / `FALLBACK_TRIGGERED`：拒绝直接静默改写已完成节点（返回明确冲突错误提示需调用 `Rerun` 以级联重置下游）。
   - **修复 `ResetForRerun` 丢弃 `Reason` 的缺陷并支持 `ClearConversation`**：
     - `ResetForRerunReq` 新增 `ClearConversation bool \`json:"clear_conversation,omitempty"\``，同时 `run.RerunNodeReq` 同步新增 `ClearConversation bool \`json:"clear_conversation,omitempty"\``：
       - **重要防串台修复**：`RunActor.RerunNode` 级联重置下游节点时，**仅向 `addr == targetAddr` 的目标重跑节点传递 `Reason: req.Reason`**，被级联波及的下游节点传空 `Reason`；
       - 当 `ClearConversation == true` 时，`NodeActor.ResetForRerun` 将此前所有 `Conversation` 条目标记为 `Archived = true`（清空 `PendingInterjections` 与 `PendingUnrepliedHumanCount`），仅在 `req.Reason != ""` 时追加新的 `human_message`；
       - 当 `ClearConversation == false`（默认）时，保留历史 `Conversation`（使人类此前声明的业务约束继续生效），插入一条 `ConversationKindRerunDivider` 分界记录（说明工作区已重置回初始 `BaseSHA`），若 `req.Reason != ""` 则紧跟追加一条 `human_message` 并计入未回复门禁。
3. **跨机器恢复上下文组装、`068` 出站脱敏与只读 QC 对话共享（`internal/worker/runner/` & `internal/worker/daemon/`）**：
   - **暂停前兜底 Diary 补全**：当 `WorkerRunner` 因 `OutcomeWaitingHuman` 自动保存 Checkpoint 且模型本轮未手动调用过 `sofa_checkpoint` 时，将 `DecisionRequest.Question`（或 `PauseReason`）自动写入兜底 `DiaryInput.OpenQuestions` / `Completed`，不再只写笼统硬编码文本；
   - **新 Epoch 统一对话重放**：`WorkerRunner` 启动时从 `NodeControlPlane.ListConversation(ctx)` 读取节点看板对话流（及 `UnrepliedHumanCount`）：
     - 若存在历史 Checkpoint 或历史看板对话，使用 `session.FormatInterleavedTimeline` 将历史 Checkpoint 日记与看板对话按 `TimelineSeq` 穿插组装进首轮任务 `Prompt`（将原先塞在 `SystemPrompt` 的 `diaryContext` 统一合流到时间线视图，避免重复注入两份日记，同时消费掉已包含在 `Conversation` 时间线内的历史 `PendingInterjections` 防止重复投递！），并将 `InitialUnrepliedHumanCount` 传给 `WorkSessionConfig`；
   - **只读 QC 与仲裁共享看板对话**：在 `buildQCPrompt`、`buildWorkNegotiationPrompt` 与 `buildQCNegotiationPrompt` 中附带当前未归档看板对话摘要（特别是人类的指令与 `decision_response` 拍板结论），明确指示只读 QC 将人类操作员在看板拍板的范围/方案裁决视为权威契约，避免把人类已批准的取舍误判成 `blocker` 打回；
   - **全链路 `068` Secret 脱敏**：在 `WorkerDaemon`（或注入 `Runner` 的脱敏包装层）对 Agent 调用 `PostBoardMessage` 发出的文本以及 `Outcome.DecisionRequest`（`Question`、`Context`、`Options`）统一执行 `redactor.Scrub`，确保敏感凭据绝不写入 `NodeActor.Conversation` 或 `DecisionCard`。

**前置依赖**：`060b`。

---

## 2. 涉及包与文件清单（严格限定 6 个核心包范围）

- `internal/checkpoint/model.go`
- `internal/actor/node/{types.go,actor.go,control_plane_client.go,node_test.go}`
- `internal/actor/run/{types.go,run_actor.go,run_actor_test.go}`
- `internal/worker/runner/{types.go,worker_runner.go,prompt_contract.go,runner_test.go}`
- `internal/worker/daemon/{daemon.go,daemon_test.go}`

> **严禁越界修改**：本分片不修改 `internal/server`、`internal/cli` 或 `web/` 前端文件（由 `060d` 统一接入）。

---

## 3. 保姆级实现细则与防坑约束

1. **防止同一条留言在恢复时被「时间线 + `DrainInterjections`」双投递（核心防坑）**：
   - 当人类在节点 `WAITING_HUMAN` 或 `FAILED` 时发留言（或提交 `SubmitDecision`），消息既写入了 `Conversation`（带 `TimelineSeq`），也可能在旧兼容路径下进入 `PendingInterjections`。
   - **精确去重机制**：`NodeActor` 新增原子 RPC `BootstrapSessionContext(ctx, &BootstrapSessionContextReq{Epoch: epoch})`（或在 `ListConversation` 时附带 Epoch 围栏自动将已纳入初始时间线快照的 `PendingInterjections` 标记为已投递 `DRAINED` 并返回 `UnrepliedHumanCount`）！这样：
     - 启动前已存在的所有人类留言 / 决策答复，100% 通过 `FormatInterleavedTimeline` 作为连贯对话上下文一次性出现在首轮末尾；
     - 只有在 `BootstrapSessionContext` **之后**（即容器正在运行途中）人类新发的留言，才留在 `PendingInterjections` 中由运行期 `PreToolUse` / `WrapHostTool` 增量 `Drain` 注入，**绝不漏投、也绝不双投**！
2. **`PostBoardMessage` Epoch 围栏与计数核销**：
   - `NodeActor.PostBoardMessage(ctx, &PostBoardMessageReq{Epoch: reqEpoch, Message: msg})` 严格校验 `reqEpoch == state.CurrentEpoch`，过期 Epoch 返回 `StaleEpoch: true`（映射为 `checkpoint.ErrStaleEpoch`）；
   - 成功写入 `ConversationKindAgentReply` 后，将 `state.PendingUnrepliedHumanCount` 归零（若节点在随后发生崩溃漂移，下一 Epoch 重建时通过时间线已能看到这条 `agent_reply`，因此无需再次强制重复回帖）。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`internal/actor/node/node_test.go`**：
   - **跨崩溃 `TimelineSeq` 与零双投递验证**：模拟 Epoch 1 人类发留言 -> Agent `PostBoardMessage` 回复 -> 完成 Checkpoint #1 -> Agent `request_decision` 挂起 -> 人类 `SubmitDecision` 拉起 Epoch 2 -> Epoch 2 运行中人类再发一条留言被抽走但未回复即崩溃（`OnWorkerDead` 进入 Epoch 3）。断言 Epoch 3 调用 `BootstrapSessionContext` 拿到的 `Conversation` + `Checkpoints` 严格保持完整 `TimelineSeq` 顺序、`UnrepliedHumanCount == 1`，且后续 `DrainInterjections` 为空不会重复投递旧消息。
   - **非运行态智能唤醒矩阵验证**：
     - `WAITING_HUMAN`（`request_decision` / `pause_for_human`）下发留言：自动将该卡结案并递增 `Epoch` 调度恢复；
     - `WAITING_HUMAN`（`trap_human`）下发留言：拒绝绕过审批并返回 `ErrInvalidDecision`；
     - `FAILED` 下发留言（`RunPaused == false`）：递增 `Epoch` 进入 `QUEUED_SLOT` 定向恢复；
     - `PAUSED` / `RunPaused == true` 下发留言：仅记录不自动调度；
     - `SUCCEEDED` 下发留言：返回冲突错误拒绝直接修改。
   - **`ResetForRerun` `Reason` 修复与 `ClearConversation` 双模式**：验证 `ClearConversation: false` 插入 `rerun_divider` 并保留旧对话 + 追加 `Reason`；`ClearConversation: true` 将旧对话置 `Archived: true` 仅保留新 `Reason`。
2. **`internal/actor/run/run_actor_test.go`**：
   - Run 中 `worker.a` 与 `worker.b` 均处于 `FAILED`（`Run.Status == FAILED`），当仅 `worker.a` 收到看板留言唤醒事件时，断言 `Run.Status` 恢复为 `RUNNING` 且 `worker.a` 继续执行，而 `worker.b` 仍保持 `FAILED` 不被误唤醒；
   - 验证 `RerunNode(target="worker.a", reason="改用流式解析")` 级联重置下游 `worker.downstream` 时，仅 `worker.a` 收到该 `reason`，`worker.downstream` 不会混入 `worker.a` 的 `reason`。
3. **`internal/worker/runner/runner_test.go` & `internal/worker/daemon/daemon_test.go`**：
   - **端到端 `FAILED`（`qc_exhausted`）留言唤醒恢复配额测试**：Epoch 1 因 `max_qc_rounds = 1` 耗尽进入 `FAILED`；人类发留言指导修复并拉起 Epoch 2，断言 Epoch 2 重新获得 `max_qc_rounds = 1` 配额、完整保留 `QC-001` 账本，且只读 QC 会话 Prompt 中包含人类的看板裁决内容并顺利 `pass`；
   - **脱敏验证**：Agent 调用 `sofa_post_message` 或 `sofa_request_decision` 携带已知 `SECRET_TOKEN` 时，落入 `NodeActor` 的文本已被替换为 `[redacted]`。
