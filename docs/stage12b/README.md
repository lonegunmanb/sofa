# 阶段十二 B（Stage 12b）开发总纲：Worker 防压缩失忆与防只读空转加固（`219`–`231`）

> **面向下游开发与 QC Agent 的强制阅读说明（NON-NEGOTIABLE）**：
> - 阶段十二 B（Stage 12b）旨在根治高耦合、大单文件（8000+ 行）任务中，配置了高推理强度（如 `deepseek-v4.1-flash-1214` + `reasoning_effort = "high"`）的 Worker 陷入**“高频轮转只读探索 → 撑满上下文触发底层 90%~95% 随机静默压缩 → 自然语言摘要丢失精确行号与函数签名 → 失忆后从头重读 → 提交少量文件清零看门狗后继续空转近百次只读命令 → 海量 `assistant_reasoning_delta` 打穿 16 MiB 日志上限（`log_truncated`）”**的系统性顽疾。
> - 本阶段通过**“75%~80% 水位宿主受控落盘换新会话 + 被动静默压缩物理账本回注”**与**“基于工作树+产物目录物理指纹（`ProgressBit`）的封顶只读令牌桶 + 同快照重复读锁 + 提交后空转看门狗”**两套正交机制彻底闭环，并对未来接入的任何新 Harness 提供 **L1（黑盒零改动自动生效）→ L2（单事件回注）→ L3（水位主动换脑满血版）** 渐进式兼容。
> - 在为任一切片执行 `/speckit-specify`、`/speckit-plan`、`/speckit-tasks` 或编写任何生产/测试代码之前，必须逐字通读本总纲、架构设计真源 [anti-amnesia-and-read-loop-design.md](./anti-amnesia-and-read-loop-design.md) 以及对应编号的保姆级分片蓝图（`219`–`231`）。

---

## 一、 四条核心业务红线与十二条保姆级实施铁律（违反任意一条立即拒绝合入）

### 四条核心业务红线

1. **零降智妥协**：严禁通过更换弱推理模型或强行篡改/调低用户配置的 `reasoning_effort = "high"` 规避问题。
2. **100% 与开发流派解耦（Workflow-Agnostic）**：严禁硬编码 `specs/` 目录名、`.md` 与 `.go` 后缀歧视或 Spec-Driven Development（SDD）阶段名词。无论是写代码、TDD、修 Bug、重构还是编写纯文档/纯分析报告 Artifact，均以统一的物理文件状态指纹判定推进，**绝不误杀合法的纯文档或纯产物任务**。
3. **100% Append-Only（严禁篡改历史消息前缀）**：所有预算警告、工具拒止与压缩恢复信息只能追加在最新交互步（`PreToolUseDecision`、`PostToolUseAck`、`turn/steer` 或新会话首轮输入），**严禁回溯删改或裁剪已发送过的历史轮次消息**，保护前缀匹配 Prompt Cache（KV Cache）。
4. **只读角色 100% 自动豁免只读上限**：封顶只读令牌桶仅对承担写职责的主执行会话（`worker` Work 阶段）启用；纯只读会话（`qc`、`expert1`、`expert2`、`qc-negotiation`、以及 `permission_mode == "read_only"` 的 Sidecar Ask 与只读调研会话）自动豁免只读总额上限，仅保留同快照完全等价查询的 3 次重复死循环防呆。

### 十二条保姆级 Coding Agent 实施铁律

1. **严格遵守 `.golangci.yml` 函数复杂度硬门禁**：所有新增或修改的生产 Go 函数必须满足 **`funlen <= 80` 行、`gocognit <= 30`**，严禁添加无充分理由的 `//nolint` 绕过门禁。每个分片蓝图已给出明确的小函数拆分方案，请按蓝图拆分辅助函数。
2. **死守 `nib/` 零 Git / 零 `sofa/internal` 边界（`[NIB001]` / `[NIB002]` / `TestProductionFilesNeverInvokeGit`）**：`nib/session` 严禁 `import "os/exec"`、严禁包含字面量 `"git"`（见 `nib/session/git_free_guard_test.go`）、严禁导入 `sofa/internal/...` 或 `hcl`/`cty`/`golden`。`nib/session` 只能调用抽象的 `WorkspaceProbe` 接口，真实 Git 命令只能在 `internal/worker/runner` 中执行。
3. **死守主动换脑 100% 宿主侧收口**：4 个 Harness 插件（`codex`/`claude`/`copilot`/`agy`）**只负责上报 `ContextPressure` 与 `CompactionCompleted` 事件，严禁在插件内部私自调用 `thread/start` 或重建底层 Session 替换句柄**。换新会话必须统一在 `nib/session` (`driveTurnLoop`) 中串行执行 `CloseSession → OpenWithRetry` 并回调 `OnSessionOpened`，确保 Stage 11 `LiveSessionRegistry`（`sofa runs ask`）会话 ID 100% 同步。
4. **死守受控 `AbortTurn` 穿透 `RetryExecutor` 与防重入时序**：严禁在 `InvokeHostTool("sofa_checkpoint")` 同步处理函数内直接调用 `CloseSession`。必须在 `sofa_checkpoint` 落盘成功并返回后异步发受控抢占信号（`PreemptContextHandoff` / `PreemptBlindGateDeny`），经 `WatchdogTurnOptions` 双栅栏（`RunTurn` 退出且 `WaitForZeroActiveTools` 归零）退回 `driveTurnLoop` 顶层，且 **`RetryExecutor` 必须吞掉受控抢占引起的 `turnErr`、严禁原地重试旧会话或扣减 `ModelCallRetries`/`protocolAttempts`**。
5. **死守空工作树换脑零死锁**：`HANDOFF_DRAINING` 期间触发的 `sofa_checkpoint` 即使工作树无文件变更（`NoChanges == true`）也必须正常落盘 `DiaryInput`，**严禁递增 `consecutiveNoChangeCheckpoints`**，仅递增 `handoffRotations++`（每 Work Attempt 上限 `4` 次）。若在排空期调用了 `sofa_complete_work` 成功结项，直接正常退出阶段，**严禁多开一个空的新会话**。
6. **死守宿主 Git 探测 `--no-optional-locks` + `-uall` + `workWorkspaceDir` + `artifactsDir`**：宿主 `GitWorkspaceProbe` 必须注入 `GIT_OPTIONAL_LOCKS=0` 与 `GIT_TERMINAL_PROMPT=0`，运行 `git --no-optional-locks status --porcelain=v1 -z -uall`（`-uall` 展开新建未跟踪子目录如 `specs/<slice>/` 下的单文件，防子目录 `mtime` 不变导致漏检），采集目标必须同时覆盖 **`workWorkspaceDir`（兼容 `container_nesting` 实时写目录）与 `artifactsDir`（`/.sofa/artifacts`）**，且未落入 `WritablePaths` 的越权改动绝不计入 `WorktreeMutated` 回血。
7. **死守“开门看类别，回血只看物理指纹”与协议工具白名单**：`ToolCategory == WRITE` 仅跳过只读配额锁与 `HANDOFF_DRAINING` 只读禁令，**绝不跳过 `mustPauseForHuman`、`pauseRequested`、`checkpointPending` 或 `WritablePaths` 安全门禁**；写失败或无实际字节变化的空写（`Digest` 未变）绝不回血。协议工具（`sofa_checkpoint`、`sofa_complete_work`、`sofa_request_decision`、`sofa_post_message`、`sofa_pause`、`sofa_pause_for_human`、`sofa_escalate`）在 `Tokens == 0` 与 `HANDOFF_DRAINING` 下始终豁免放行且不扣只读券。
8. **死守 `Tokens == 0` 时 `EXEC` 显式纯读命令快拒不扣试探票**：当 `Tokens == 0 && ToolCategory == EXEC` 时，若 `command_preview` 经子段剥离（剥去前导 `cd` 与 `KEY=VAL`）后全部为显式纯查看命令（`cat`/`sed -n`/`head`/`tail`/`rg`/`grep`/`find`/`ls`/`git status|diff|log|show|blame`），直接 `deny` **且不消耗 `ProbationPass`**，把每快照 `2` 张 `ProbationPass` 留给 `go test` / 编译命令或 `UNKNOWN` 工具。
9. **死守 `pendingAdvisoryContext` 原子消费零重复、零丢失**：当底层插件不支持 `PostToolUse` 注入上下文时，软预算提醒存入 `pendingAdvisoryContext`；仅在下一次 `PreToolUse` 最终判定 `Allow == true` 时通过原子交换单次填入 `AdditionalContext`，若判定 `Allow == false` 则拼接到 `DenyReason` 尾部（防并发 4 工具重复刷 4 遍，也防被 `Allow == false` 吞没）。
10. **死守 `sessionGeneration` 代际栅栏、子代理混流过滤与 `highWaterTokens` 幂等去重**：换新会话时递增 `sessionGeneration` 并清零 `lastContextPressure` 与 `highWaterTokens`；各插件只对主会话（Root Session/Thread）上报 `ContextPressure`（过滤 sub-agent 小请求）；宿主“Token 骤降 `>50%`”兜底必须满足 `PrevTokens >= max(32000, EffectiveLimit*0.35)`，且收到显式 `CompactionCompleted` 回注后立即置 `highWaterTokens = 0` 实现零定时器 100% 幂等去重。
11. **死守 `sofa-harness-agy` 容器受管 `hooks.json` 与 Host 模式零污染**：容器沙箱（隔离 `HOME`）下写入会话私有 `$HOME` 的 `hooks.json`（拦截脚本任何分支均 `exit 0` 输出 `{"decision":"deny","reason":"..."}` 防 Fail-Open，不误杀同轮并发写工具），报 `DENY_FEEDBACK_MODE_INLINE`；`sandbox.runtime = "host"` 共享宿主机真实 `$HOME` 时**严禁触碰 `~/.gemini`**，报 `DENY_FEEDBACK_MODE_BLIND` 走宿主“盲撞 2 次受控 `AbortTurn` + 下一轮去重 Prompt 回注”。
12. **死守上下文探索纪律与按片独立验证**：查阅已有符号优先用 `go doc <pkg>.<Symbol>` 或 `gopls`，只读当前分片修改清单涉及的 1~2 个文件；严格执行 **Red → Green → Refactor**（先写失败单测再写实现），每片完成后必跑本片指定测试与 `go run ./scripts/check-go-quality.go`。

---

## 二、 拓扑依赖图与 SWU 量化工作量预算总表

```mermaid
flowchart LR
    S219["219 Proto & Runtime 契约\n(SWU=9)"]
    S220["220 Probe 接口与只读令牌桶\n(SWU=7)"]
    S221["221 GateController & 空转看门狗\n(SWU=9)"]
    S222["222 物理账本与受控抢占通道\n(SWU=8)"]
    S223["223 80% 换脑与压缩回注编排\n(SWU=10)"]
    S224["224 HCL 窗口与配额属性\n(SWU=8)"]
    S225["225 Runner Git 指纹探测器\n(SWU=8)"]
    S226["226 日志 4MiB 推理子配额\n(SWU=8)"]
    S227["227 Codex 插件水位与降噪\n(SWU=9)"]
    S228["228 Claude 插件单步用量与钩子\n(SWU=7)"]
    S229["229 Copilot 插件用量与乱序防护\n(SWU=7)"]
    S230["230 AGY 插件窗口封顶与双模钩子\n(SWU=7)"]
    S231["231 十大场景回归矩阵与文档收口\n(SWU=7)"]

    S219 --> S220 --> S221 --> S222 --> S223 --> S225
    S224 --> S225
    S219 --> S226
    S219 --> S227
    S219 --> S228
    S219 --> S229
    S219 --> S230
    S225 --> S231
    S226 --> S231
    S227 --> S231
    S228 --> S231
    S229 --> S231
    S230 --> S231
```

### SWU 量化评估总表（全部控制在 `SWU <= 10`，无 `*.go` 通配，无双执行体混绑）

| 切片编号 | 蓝图文档 | C | B | L | S | G | SWU | 等级 | 前置依赖 |
| :---: | :--- | :-: | :-: | :-: | :-: | :-: | :-: | :-: | :---: |
| **`219`** | [219-harness-proto-context-pressure-and-tool-category.md](./219-harness-proto-context-pressure-and-tool-category.md) | 3 | 2 | 1 | 1 | 2 | **9** | M | 无 |
| **`220`** | [220-nib-session-workspace-probe-and-read-only-bucket.md](./220-nib-session-workspace-probe-and-read-only-bucket.md) | 3 | 1 | 0 | 3 | 0 | **7** | S | `219` |
| **`221`** | [221-nib-session-gates-advisory-and-stall-watchdog.md](./221-nib-session-gates-advisory-and-stall-watchdog.md) | 3 | 2 | 2 | 2 | 0 | **9** | M | `220` |
| **`222`** | [222-nib-session-fact-ledger-and-controlled-preemption.md](./222-nib-session-fact-ledger-and-controlled-preemption.md) | 3 | 1 | 2 | 2 | 0 | **8** | S | `221` |
| **`223`** | [223-nib-session-watermark-handoff-and-compaction-reinjection.md](./223-nib-session-watermark-handoff-and-compaction-reinjection.md) | 3 | 2 | 2 | 3 | 0 | **10** | M | `222` |
| **`224`** | [224-hcl-context-window-and-read-quota-attributes.md](./224-hcl-context-window-and-read-quota-attributes.md) | 2 | 2 | 3 | 1 | 0 | **8** | S | 无 |
| **`225`** | [225-worker-runner-git-workspace-probe-and-wiring.md](./225-worker-runner-git-workspace-probe-and-wiring.md) | 3 | 2 | 1 | 2 | 0 | **8** | S | `223`, `224` |
| **`226`** | [226-log-pipeline-reasoning-subquota-and-coalescing.md](./226-log-pipeline-reasoning-subquota-and-coalescing.md) | 2 | 2 | 2 | 2 | 0 | **8** | S | `219` |
| **`227`** | [227-plugin-codex-context-pressure-compaction-steer-and-optout.md](./227-plugin-codex-context-pressure-compaction-steer-and-optout.md) | 3 | 2 | 2 | 2 | 0 | **9** | M | `219` |
| **`228`** | [228-plugin-claude-single-step-usage-compact-window-and-hooks.md](./228-plugin-claude-single-step-usage-compact-window-and-hooks.md) | 3 | 1 | 1 | 2 | 0 | **7** | S | `219` |
| **`229`** | [229-plugin-copilot-usage-compaction-order-and-tool-category.md](./229-plugin-copilot-usage-compaction-order-and-tool-category.md) | 3 | 1 | 2 | 1 | 0 | **7** | S | `219` |
| **`230`** | [230-plugin-agy-acp-window-cap-managed-hooks-and-host-fallback.md](./230-plugin-agy-acp-window-cap-managed-hooks-and-host-fallback.md) | 3 | 1 | 1 | 2 | 0 | **7** | S | `219` |
| **`231`** | [231-anti-amnesia-and-read-loop-regression-matrix-and-docs.md](./231-anti-amnesia-and-read-loop-regression-matrix-and-docs.md) | 2 | 2 | 1 | 2 | 0 | **7** | S | `225`–`230` |
