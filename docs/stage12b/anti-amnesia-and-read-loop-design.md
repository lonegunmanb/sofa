# `sofa` Worker 防压缩失忆与防只读空转架构设计规格书

> **文档角色**：本规格书是阶段十二 B（Stage 12b，分片 `219`–`231`）的上位设计真源。所有分片实现必须与本文档定义的协议字段编号、状态机转移、并发栅栏与边界豁免 1:1 对齐。

---

## 1. 问题根因与分层治理架构

在大单文件（8000+ 行）、高耦合代码库上运行高推理强度（如 `deepseek-v4.1-flash-1214` + `reasoning_effort = "high"`）自动化任务时，存在四个相互放大的故障环：

1. **90%~95% 随机静默压缩引发断崖式失忆**：底层 CLI/SDK 在推理半途自动压缩，生成的自然语言摘要丢失精确行号与函数签名，导致约 75% 的压缩后首步退化为从头重读磁盘，且持续背负数十K残留摘要 Token。
2. **轮转式只读逃逸**：模型以 `sed 1,200p → rg foo → sed 201,400p → git status` 轮转探索，传统“连续 3 次同名同参”死循环检测命中率为 `0%`。
3. **单次提交免死金牌漏洞**：原 `nib/session/checkpoint_watchdog.go` 仅凭 `NoChanges` 或 `CommitSHA` 是否推进判定进度，模型只需提交一次小改动即可清零看门狗，随后原地空转近百次只读命令。
4. **推理增量洪泛打穿 16 MiB 日志上限**：单会话数万帧 `assistant_reasoning_delta` 迅速耗尽 `DefaultMaxLogBufferBytes (16 MiB)`，导致后续 `tool_execution_start`、`tool_shell_output` 与 `assistant_message` 被 `log_truncated` 吞没。

### 核心分层原则（“策略收口宿主，插件薄遥测”）

为确保 `codex`、`claude`、`copilot`、`agy` 四款现有插件与未来接入的任意新 Harness 行为一致，且严格遵守 Stage 13 `nib/session` 零 Git 边界（`TestProductionFilesNeverInvokeGit`）与 Stage 11 `Sidecar Ask` 会话注册同步：

- **协议层（`proto/sofa/harness/v1/harness.proto`）**：新增 `ContextPressure`、`SESSION_EVENT_KIND_COMPACTION_COMPLETED`、`ToolCategory` + `command_preview`、`PostToolUseAck.additional_context`、`DenyFeedbackMode` 与 `OpenSessionRequest.{context_window_tokens, auto_compact_token_limit}`。
- **通用会话控制层（`nib/session`，100% 零 Git / 零 `os/exec`）**：收口全部核心状态机——`CappedReadOnlyBucket`、`SnapshotReadDedup`、`ExecutionFactLedger`、80% 水位 `HANDOFF_DRAINING` 门禁、受控 `TurnPreemptReason` 双栅栏退出、串行换新会话（`CloseSession → OpenWithRetry` + `OnSessionOpened`）、`sessionGeneration` 代际过滤与 `highWaterTokens` 幂等压缩回注。
- **宿主执行与日志层（`internal/worker/runner` & `daemon`）**：提供带 `GIT_OPTIONAL_LOCKS=0` 与 `-uall` 的 `GitWorkspaceProbe`（联合覆盖 `workWorkspaceDir` 与 `artifactsDir`），并在日志管道内对 `assistant_reasoning_delta` 实施 `4 MiB` 独立子配额与 `4 KiB` 聚合刷盘。
- **外部插件适配层（`plugins/sofa-harness-*`）**：仅负责下推窗口配置、过滤主会话上报 `ContextPressure` / `CompactionCompleted`、标注 `ToolCategory` 及回传钩子上下文，**严禁在插件内部私自切会话**。

---

## 2. 协议扩展契约（`proto/sofa/harness/v1/harness.proto`）

### 2.1 精确 Protobuf 增量定义

```protobuf
// 标识插件在 PreToolUse 返回 allow=false 时能否把 deny_reason 原文直接喂给当前轮次的模型。
// 0 (UNSPECIFIED) 在宿主侧按 INLINE 处理，保持对既有单测桩与旧插件的 100% 向后兼容。
enum DenyFeedbackMode {
  DENY_FEEDBACK_MODE_UNSPECIFIED = 0;
  DENY_FEEDBACK_MODE_INLINE = 1; // deny_reason 直接作为工具拒绝结果进入当前 Turn 上下文
  DENY_FEEDBACK_MODE_BLIND = 2;  // 底层协议仅点“拒绝”（如裸 ACP 弹窗），不向当前 Turn 传递 deny_reason 文本
}

enum ToolCategory {
  TOOL_CATEGORY_UNSPECIFIED = 0;
  TOOL_CATEGORY_READ = 1;  // 纯读取内置工具（如 Read/Glob/Grep/view_file）
  TOOL_CATEGORY_WRITE = 2; // 结构化写文件内置工具（如 Edit/Write/apply_patch/fileChange）
  TOOL_CATEGORY_EXEC = 3;  // 通用命令执行工具（如 Bash/commandExecution/run_command）
}

message GetCapabilitiesResponse {
  // ... 1..9 保持不变 ...
  DenyFeedbackMode deny_feedback_mode = 10;
  bool supports_post_tool_context = 11; // PostToolUseAck.additional_context 能否同步附加进模型可见上下文
}

message OpenSessionRequest {
  // ... 1..20 保持不变 ...
  int64 context_window_tokens = 21;    // 0 表示未显式覆盖，由插件读取底层上报或 options 回退
  int64 auto_compact_token_limit = 22; // 0 表示未显式覆盖，由插件按 context_window_tokens 与平台系数折算
}

message PostToolUseAck {
  string hook_call_id = 1;
  string additional_context = 2; // 可选：追加到本次工具结果尾部的预算/重复读客观提示
}

message PreToolUseRequest {
  string hook_call_id = 1;
  string tool_call_id = 2;
  string tool_name = 3;
  bytes arguments_json = 4;
  ToolCategory tool_category = 5;
  string command_preview = 6; // 当 tool_category == TOOL_CATEGORY_EXEC 时填入原始命令文本供纯读快拒分析
}

message PostToolUseRequest {
  string hook_call_id = 1;
  string tool_call_id = 2;
  string tool_name = 3;
  bool succeeded = 4;
  string error_message = 5;
  string command_preview = 6; // 可选：供 ExecutionFactLedger 记录最近命令摘要
  int32 exit_code = 7;        // 可选：命令真实退出码
  bool has_exit_code = 8;     // 区分 exit_code=0 与未上报退出码
}

enum SessionEventKind {
  // ... 0..15 保持不变 ...
  SESSION_EVENT_KIND_CONTEXT_PRESSURE = 16;
  SESSION_EVENT_KIND_COMPACTION_COMPLETED = 17;
}

message ContextPressure {
  bool known = 1;                        // 是否成功解析出有效分母（未知野模型为 false）
  int64 current_context_tokens = 2;      // 最新单次请求实际占用的上下文 Token 数（严禁填多轮累加计费值）
  int64 reported_window_tokens = 3;      // 底层原始上报或配置覆盖的物理窗口大小
  int64 effective_auto_compact_limit = 4;// 折算平台提前压缩系数或显式覆盖后的真实自动压缩触发线
  double fill_ratio = 5;                 // current_context_tokens / effective_auto_compact_limit
}

message SessionEvent {
  // ... 1..13 保持不变 ...
  ContextPressure context_pressure = 14; // kind == SESSION_EVENT_KIND_CONTEXT_PRESSURE 时填充
}
```

### 2.2 分母 `EffectiveAutoCompactLimit` 三级计算优先级

1. **优先级 1（显式 `auto_compact_token_limit`）**：若 `OpenSessionRequest.auto_compact_token_limit > 0`（或 `harness.options` 对应键），直接锁定为该值并下推给底层 CLI/SDK。
2. **优先级 2（显式 `context_window_tokens` 或底层动态窗口 × 平台系数）**：先取 `OpenSessionRequest.context_window_tokens`（非零优先，并下推覆盖底层假默认值如 Codex 272K），否则取底层实时上报窗口，再乘以各平台自动压缩系数（Codex `× 0.90`；Claude 下推 `CLAUDE_CODE_AUTO_COMPACT_WINDOW` 后 `× 1.0`；Copilot `TokenLimit × 1.0`；AGY ACP 1M 模型默认按 `512,000` 封顶）。
3. **优先级 3（未知模型安全降级）**：分母不可得或 `<= 0` 时置 `Known = false`，自动停用 80% 主动水位换脑，无缝由“被动压缩回注（含 Token 骤降 `>50%` 推断）+ 只读令牌桶”兜底。

---

## 3. 机制一：75%~80% 水位受控落盘换新会话与静默压缩兜底

### 3.1 状态机与并发防死锁时序

```mermaid
sequenceDiagram
    participant P as Harness Plugin
    participant G as GateController (nib/session)
    participant W as RetryExecutor / Watchdog
    participant L as driveTurnLoop (nib/session)

    P->>G: SessionEvent(CONTEXT_PRESSURE, gen=N, FillRatio=0.82)
    Note over G: 校验 gen==currentGen && !handoffDraining<br/>置 handoffDraining=true, graceRemaining=5
    P->>G: PreToolUse(READ or pure-read EXEC)
    G-->>P: Allow=false, DenyReason="80% watermark: save edits & call sofa_checkpoint"
    P->>G: InvokeHostTool("sofa_checkpoint", DiaryInput)
    Note over G: 允许空树(NoChanges=true)落盘!<br/>不计入 consecutiveNoChangeCheckpoints!<br/>计入 handoffRotations++ (<=4)
    G-->>P: HostToolResultSuccess (正常返回 gRPC 响应)
    G->>W: 异步发送 PreemptCh <- PreemptContextHandoff
    W->>P: AbortTurn + 等待 2s grace / cancelTurn
    Note over W: WaitForZeroActiveTools(ctx) 双栅栏排空<br/>吞掉中断 turnErr，跳过 retryTurnFailure
    W-->>L: TurnSummary{Preempted: PreemptContextHandoff}
    L->>P: CloseSession(oldSession)
    Note over L: sessionGeneration++ (N+1)<br/>清零 lastContextPressure & highWaterTokens
    L->>P: OpenSession(fresh, ResumeSessionID="")
    Note over L: 触发 OnSessionOpened 更新 Sidecar LiveSessionRegistry
    L->>P: RunTurn(4段高密度交接 Prompt, 16KiB Diary)
```

### 3.2 关键边界与二阶死锁防护规则

1. **Turn 内实时刹停（Mid-Turn Gate）**：`HANDOFF_DRAINING` 在单长 Turn 内部立即生效，无需等待当前 Turn 自然结束。排空期 `graceRemaining = 5`：
   - 放行：`ToolCategory == WRITE`、构建/测试 `EXEC`、以及协议控制白名单工具（`sofa_checkpoint`、`sofa_complete_work`、`sofa_request_decision`、`sofa_post_message`、`sofa_pause`、`sofa_pause_for_human`、`sofa_escalate`）；
   - 拒止：一切 `READ` 工具、显式纯查看 `EXEC` 命令及只读业务 Host Tools；
   - **结项短路**：若模型在 `HANDOFF_DRAINING` 期间直接调用 `sofa_complete_work`（或 `sofa_pause` / `sofa_request_decision`）并获通过，直接按正常阶段终态退出，**严禁再多开一个空的新会话**；
   - **5 步超时截断**：若消耗完 5 次放行工具调用仍未调 `sofa_checkpoint` 或终态工具，`GateController` 自动向 `PreemptCh` 发送 `PreemptContextHandoff`，退回 `driveTurnLoop` 后使用 `ExecutionFactLedger` + `WorkspaceSnapshot` 作为兜底交接单直接换新会话。
2. **空工作树换脑免死锁与旋转上限**：
   - 模型在纯排查阶段（`NoChanges == true`）冲到 80% 水位时，调用 `sofa_checkpoint` 必须 100% 允许落盘纯 `DiaryInput`（复用 `checkpoint.Manager.SaveCheckpoint` 原生干净工作树能力）；
   - 由 `HANDOFF_DRAINING` 触发的 Checkpoint **绝不递增 `consecutiveNoChangeCheckpoints`**，而是递增 `handoffRotations++`；
   - 每个 Work Attempt 最多允许 `DefaultMaxHandoffRotations = 4` 次主动换脑；第 4 次之后停用该 Attempt 的主动水位换脑，交由 `CallsSinceLastMutation` 看门狗或被动压缩回注收敛，防止无限换脑空转。
3. **新会话首轮四段式高密度 Prompt（16 KiB Diary 预算）**：
   - ① 节点原始任务目标（`InitialPrompt`）；
   - ② 上一会话刚提交的交接 Diary（使用 `DefaultHandoffDiaryMaxBytes = 16384` 预算格式化，确保多文件 `file:line:func` 坐标不被默认的 4 KiB 截断；若为 5 步超时强制换脑则注入 `ExecutionFactLedger`）；
   - ③ `WorkspaceSnapshot.DiffStat`（`git diff --stat <base_sha>...HEAD`）与 `RecentCommits`（最近 3 条 `git log --stat`）；
   - ④ `WorkspaceSnapshot.StatusShort`（当前未提交文件 + `artifactsDir` 已生成产物清单）及未送达的人类插话（`PendingTurnInterjections`）。
4. **被动静默压缩回注、子代理混流过滤与 `highWaterTokens` 零定时器去重**：
   - **主会话隔离**：各插件仅在事件属于 Root Session/Thread 时才发射 `CONTEXT_PRESSURE`（过滤 Copilot/Claude sub-agent、AGY 子对话、Codex 非主 Thread）；宿主额外校验事件归属当前 `sessionGeneration`。
   - **双触发源 + 零定时器去重**：宿主维护当前会话代际下的峰值输入 `highWaterTokens` 与 `lastReinjectedStep`：
     1. 收到显式 `SESSION_EVENT_KIND_COMPACTION_COMPLETED`：若当前采样步尚未回注，立即将 `ExecutionFactLedger`（`<= 6 KiB`）+ `RecentDiarySummary` 排入高优先级回注通道（Codex 活跃 Turn 且 `!compacting` 时同步支持 `turn/steer`，通用路径写入 `pendingAdvisoryContext` 在下一步工具交互立即送达），并**立刻将 `highWaterTokens = 0` 清零**——随后新采样（如 `40K`）到达时为 `0 -> 40K` 上涨，天然不会二次触发骤降启发式！
     2. 收到同代际新的上下文采样 `CurrTokens`：若 `highWaterTokens >= max(32000, EffectiveLimit * 0.35)` 且 `CurrTokens > 0 && CurrTokens * 2 < highWaterTokens`（骤降 `>50%`），判定发生未发收据的底层静默压缩，触发同款物理账本回注，重置 `highWaterTokens = CurrTokens` 并记录本步已回注（忽略紧随其后迟到的显式 `COMPACTION_COMPLETED`）。
   - **`ExecutionFactLedger` 修改失效铁律**：账本记录当前快照下已读过的文件/行段或规范化只读命令摘要；一旦后续 `WorkspaceSnapshot.ChangedFiles` 显示某路径发生了修改（或跨快照 `Digest` 变化涉及该文件），必须将该路径标记为 `[MODIFIED SINCE READ]`（或移出“已读无需重读”列表），防止模型按旧行号盲打补丁。

---

## 4. 机制二：带物理推进位（`ProgressBit`）的只读熔断、重复读锁与日志保护

### 4.1 宿主 `GitWorkspaceProbe` 物理指纹采集契约

1. **双目录联合采样**：在 `internal/worker/runner/workspace_probe.go` 中同时扫描：
   - `workWorkspaceDir`（普通模式为 `roots.workspaceDir`，`container_nesting` 模式为容器实时挂载的 `work-workspace`）；
   - `artifactsDir`（容器模式为宿主 `roots.artifactsDir` 即容器内 `/.sofa/artifacts`，Host 模式为 `.sofa/artifacts`）。
2. **零抢锁与未跟踪子目录全展开**：
   - Git 子进程强制注入环境变量 `GIT_OPTIONAL_LOCKS=0`、`GIT_TERMINAL_PROMPT=0`；
   - 执行 `git --no-optional-locks rev-parse HEAD` 与 `git --no-optional-locks status --porcelain=v1 -z -uall`（**必须带 `-uall`** 展开新建未跟踪子目录如 `specs/213a/` 下的每个具体文件，自动排除 `.gitignore` 已忽略的测试缓存目录）；
   - 过滤排除 `.git/` 及 `.sofa/{session-store,tool-ipc,skills,tools,imports}` 运行时内部目录；
   - **越权路径不回血**：仅对满足 `WritablePaths` 且未命中 `forbiddenPrefixes` 的合法路径（及 `artifactsDir` 下的合法产物文件）采集 `(relpath, size, mtime_ns)` 计算 SHA-256 `Digest`（单次最多 `stat` 前 `5,000` 个变更/未跟踪文件并附加总条目数，保障 `PostToolUse` 耗时 `< 20ms`）。

### 4.2 封顶只读令牌桶（`CappedReadOnlyBucket`）与 `Probation Gate`

- **适用范围**：仅在 `!isReadOnlyRole && permissionMode != "read_only"` 的可写会话启用。
- **状态变量**：`Cap = 35`（可通过 HCL `read_only_call_cap` 覆盖），初始 `Tokens = Cap`，`CallsSinceLastMutation = 0`，`verifierUsedAtDigest = ""`，`probationUsedAtDigest = 0`。
- **推进判定（事后在 `PostToolUse` / `finishHostToolCall` 基于最新 `Digest` 结算）**：
  1. `WorktreeMutated`（`newDigest != prevDigest`）：`Tokens = Cap`（严格封顶），`CallsSinceLastMutation = 0`，重置当前 `SnapshotReadDedup` 表；
  2. `FreshVerifierRun`（`Digest` 未变，命令经 `ShellCommandClassifier` 识别为测试/构建/静态检查命令且 `verifierUsedAtDigest != currentDigest`）：`verifierUsedAtDigest = currentDigest`，`Tokens = min(Cap, Tokens + 15)`（`CallsSinceLastMutation` **不归零**，迫使最终必须落盘改文件）；
  3. 无推进非协议调用：`Tokens = max(0, Tokens - 1)`，`CallsSinceLastMutation++`。
- **分级拦截与提示**：
  - `0 < Tokens <= 10`：生成单行预算提醒 `[HARNESS BUDGET] Read-only exploration quota remaining: <Tokens>/<Cap> calls without workspace file changes. Converge on a hypothesis and edit files or run a verification test soon.`；
  - `Tokens == 0` 门前裁决（`PreToolUse` / `admitHostToolCall`）：
    - 协议控制工具白名单：无条件放行，不扣票；
    - `ToolCategory == WRITE`：放行（仍须通过 `mustPauseForHuman`/`pauseRequested`/`checkpointPending`/`WritablePaths` 门禁；若事后 `Digest` 未变则 `Tokens` 保持 `0` 不回血）；
    - `ToolCategory == READ` 或只读 Host Tool：立即 `deny`；
    - `ToolCategory == EXEC` 且 `command_preview` 非空：按 `;` / `&&` / `||` / `|` 切分子段并剥离前导 `cd` 与 `KEY=VAL`，若**所有子段首词均属显式纯查看命令**（`cat`/`sed -n`/`head`/`tail`/`grep`/`rg`/`find`/`ls`/`tree`/`wc`/`stat`/`file`/`git status|log|show|diff|blame|grep`），**立即 `deny` 且不扣 `ProbationPass`**；
    - 其余 `EXEC` 或 `UNKNOWN` 工具：若当前 `Digest` 下 `probationUsed < 2`，扣 1 张 `ProbationPass` 放行；一旦 2 张试探票耗尽且均未触发 `WorktreeMutated` 或 `FreshVerifierRun`，彻底锁死当前快照下的 `EXEC`/`UNKNOWN` 通道，仅允许 `WRITE` 或协议工具（如 `sofa_request_decision`）解锁。

### 4.3 `DenyFeedbackMode == BLIND` 单轮失明防撞墙机制

当插件上报 `DENY_FEEDBACK_MODE_BLIND`（如 `runtime = "host"` 下的裸 `agy acp`）时：
1. 每次 `PreToolUse` 返回 `Allow = false`，宿主按门禁类别将 `DenyReason` 去重写入 `pendingNextTurnDenyReasons`；
2. 若当前处于 `HANDOFF_DRAINING` 首次触发盲拒，或处于 `Tokens == 0` 在同一 Turn 内累计触发 **第 2 次** 盲拒，宿主立即通过 `PreemptCh <- PreemptBlindGateDeny` 发起受控中断，结束当前“失明” Turn，由 `driveTurnLoop` 立即开启下一轮 `StartTurn` 将去重后的拒止原因与解锁指令直接送入模型输入。

### 4.4 升级提交后空转看门狗与日志双配额保护

1. **提交后空转（Post-Commit Stall）**：在 `checkpoint_watchdog.go` 中保留连续空 Checkpoint 阈值（默认 `4` 软 / `8` 硬），同时并入 `CallsSinceLastMutation`（默认 `Soft = 45` / `Hard = 60`）：即使更早之前有过 Git Commit，只要连续 `60` 次工具调用无任何工作树/产物文件变更，立即在预算提示与 Checkpoint 响应中下发硬 Stall 警告（引导立刻写文件或调 `sofa_request_decision`）。
2. **日志 `4 MiB` 推理子配额 + `4 KiB` 聚合**：
   - `sofa-harness-codex` 默认在 `initialize` 开启 `capabilities.optOutNotificationMethods: ["item/reasoning/textDelta"]`（保留 `summaryTextDelta` 与完成态 `reasoning` 项，可通过 `options.stream_raw_reasoning_deltas = "true"` 显式打开）；
   - 宿主日志写入层（`nodeLogPipeline` 与 `SofaWorkerExecutor` 事件转发器）在不改变 Issue #22 `16 MiB + 1 MiB` 总上限契约的前提下，对 `assistant_reasoning_delta` 按同 `(SessionRole, Round, MessageID)` 做 `4 KiB`（或遇到非推理事件 / Flush 周期）聚合成块，并施加独立的 `4 MiB` 推理字节上限；超限后写单条 `reasoning_log_truncated` 标记并仅丢弃后续 `assistant_reasoning_delta`，为工具调用、Shell 输出与助手正文保底留出 `>= 12 MiB` 空间。

---

## 5. 四大插件协议映射速查表

| 插件 | 单步上下文分子 `CurrentContextTokens` | 生效压缩分母 `EffectiveAutoCompactLimit` | 压缩完成信号 | 钩子反馈能力 | 必防底层深坑 |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **`sofa-harness-codex`** | 主 Thread `thread/tokenUsage/updated` 的 `last.totalTokens`（严禁用 `total`，严禁重复加 `cachedInputTokens`） | 显式 `auto_compact_token_limit` > `(context_window \|\| modelContextWindow) * 0.90`（`config.toml` 写入覆盖 272K 假默认） | `item/completed` (`type=="contextCompaction"`) | `INLINE` + `supports_post_tool_context=true` | `item/started(contextCompaction)` 期间置 `compacting=true` 严禁发 `turn/steer`；兼容 camelCase/snake_case 双 JSON 标签；`PreToolUse` allow 禁塞多余字段 |
| **`sofa-harness-claude`** | 主会话（`parent_tool_use_id == None`）最新单步响应 `input_tokens + cache_creation_input_tokens + cache_read_input_tokens`（严禁取 `ResultMessage` 汇总） | 启动环境注入 `CLAUDE_CODE_AUTO_COMPACT_WINDOW` 钉死（防 1M 模型 400K 抢跑压缩） | `PostCompact` 钩子 / `compact_boundary` 系统消息 | `INLINE` + `supports_post_tool_context=true` | 过滤 sub-agent 用量防假暴跌；通过现有 loopback proxy / 流式单步提取最新单次 `/v1/messages` 输入总和 |
| **`sofa-harness-copilot`** | 主会话（非 sub-agent）`session.usage_info.CurrentTokens` | 显式覆盖 > `session.usage_info.TokenLimit` | `session.compaction_complete` 事件 | `INLINE` + `supports_post_tool_context=true` | `compaction_complete` 可能晚于该轮 `session.idle` 到达，收到 `session.idle` 严禁清空待回注状态 |
| **`sofa-harness-agy`** | 主会话（`conversationId == root`）ACP `usage_update.used` | 显式覆盖 > `agy acp` 对 `size >= 1000000` 默认按 `512,000` 封顶 | 相邻主会话采样骤降 `>50%`（宿主通用兜底） | 容器隔离 `HOME` 为 `INLINE`；共享宿主 `host` 模式为 `BLIND` | 容器受管 `hooks.json` 拦截器任何路径必须 `exit 0` 输出 JSON（非零退出码会被 `agy` Fail-Open 放行！）；`host` 模式严禁污染宿主机 `~/.gemini` |
