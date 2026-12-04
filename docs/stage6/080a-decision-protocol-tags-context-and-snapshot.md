# 分片 080a：人工决策协议升级（受控标签、必填背景、全字段脱敏）、`WidgetHTML` Blob 卸载与现场微快照

> **上位规范**：执行本分片前必须先通读 [decision-command-center-design.md](./decision-command-center-design.md) §2–§3。

## 1. 目标与边界

1. **升级 `internal/session` 的 `DecisionRequest` 与 `sofa_request_decision` 协议工具**：
   - 新增受控一级领域枚举 `DecisionCategory`（模型调用允许 5 种值：`security`、`architecture`、`schema-api`、`env-compat`、`product-ux`；保留 `release-gate` 仅供宿主 `trap` 注入，模型伪造时协议拒绝）；
   - 新增二级规范化标签 `tags`（最多 `3` 个，自动转小写、去首尾空白与前导 `#`、去重，校验匹配 `^[a-z0-9][a-z0-9-]{0,23}$`）；
   - **强制结构化背景**：`sofa_request_decision` Schema 将 `["question", "context", "category"]` 设为 `required`，并在工具入口强制校验 `context` 非空且不少于 `8` 个有效 Unicode 字符，彻底杜绝模型只抛孤立问题不写触发事实；
   - 支持 `recommended_reason`、`option_hints: map[string]string`、单文件概念图 `widget_html`（上限 `256 KiB`）与多选/多题数组 `questions: []DecisionQuestion`（严格实施字节与数量配额上限，防超长文本/百题洪水攻击）；
   - 新增纯函数 `(DecisionRequest).Scrub(fn func(string) string) DecisionRequest`，并在 `internal/worker/daemon/daemon.go` 的 `scrubDecisionRequest` 中统一调用，确保所有新增字段 100% 经过 `068` 密钥脱敏。
2. **升级 `internal/actor/node` 状态结构、概念图 `BlobStore` 卸载、客观微快照与围栏唤醒**：
   - **概念图卸载防 Actor 膨胀**：当 `NodeActor` 收到非空 `WidgetHTML` 且 `a.blobStore != nil` 时，在加锁前将 HTML 写入 `BlobStore`（键 `runs/{run_id}/decisions/{card_id}/widget.html`），在 `DecisionCard` 中仅持久化 `HasWidget: true`、`WidgetBlobKey` 与 `WidgetSHA256`（清空 `WidgetHTML = ""` 使 Actor JSON 状态恒 `< 2 KB`；仅当单元测试未注入 `BlobStore` 时保留内存 `WidgetHTML` 兜底）；
   - **零 Token、零敏感变量自动微快照（`DecisionContextSnapshot`）**：创建 `DecisionCard` 时从 `persistedNodeState` 自动提取客观现场（`NodeKind`、受管 `WorkBranch`、`CommitSHA`、最新完成 `Checkpoint` 的 `Seq`/`Completed` 最后 3 条/`TestEvidence` 最后 2 条、当前轮次最近一条人类留言摘要 `RecentHumanContext`）——**严禁摘抄 `DispatchSpec.Prompt` 或 `SystemPrompt`**；宿主 `RaiseTrapDecision` 自动标记 `Category = DecisionCategoryReleaseGate`；
   - **`SubmitDecision` 多题校验与防注入围栏**：支持 `Answers map[string]DecisionAnswer` 多选/多题校验（上限 `AnswerText <= 16 KiB`、单题 `Text <= 4 KiB`），并在 `formatDecisionInterjection` 中用 `<human_decision_response card_id="...">...</human_decision_response>` 包裹回灌文本。

**前置依赖**：`060c`, `068`。

---

## 2. 涉及包与文件清单（严格限定 5 个核心实现文件 + 单测）

- `internal/session/diary.go`
- `internal/session/protocol_tools.go`
- `internal/worker/daemon/daemon.go`（仅更新 `scrubDecisionRequest` 1 处调用）
- `internal/actor/node/types.go`
- `internal/actor/node/actor.go`
- 单测与存量夹具对齐：`internal/session/gates_test.go`、`internal/session/board_conversation_test.go`（第 710 行补 `"context"`）、`internal/worker/runner/runner_test.go`（第 1711 行补 `"context"`）、`internal/worker/daemon/daemon_test.go`、`internal/actor/node/node_test.go`

> **严禁越界修改**：本分片不修改 `internal/server/*`、`internal/actor/run/*` 或 `web/*` 前端文件。

---

## 3. 保姆级实现细则与防坑约束

### 3.1 `internal/session/diary.go` 与 `protocol_tools.go` 配额、归一化与脱敏

1. **常量与类型定义（`internal/session/diary.go`）**：
   - 配额常量：`MaxDecisionWidgetHTMLBytes = 256 << 10`、`MaxDecisionQuestionBytes = 512`、`MaxDecisionContextBytes = 8 << 10`、`MinDecisionContextRunes = 8`、`MaxDecisionReasonBytes = 1 << 10`、`MaxDecisionOptionHintBytes = 512`、`MaxDecisionOptionBytes = 256`、`MaxDecisionOptions = 16`、`MaxDecisionQuestions = 10`、`MaxDecisionTags = 3`；
   - `DecisionCategory` 常量：`security`、`architecture`、`schema-api`、`env-compat`、`product-ux`、`release-gate`；
   - 标签正则：`^[a-z0-9][a-z0-9-]{0,23}$`；问题 ID 正则：`^[a-zA-Z0-9_-]{1,64}$`。
2. **`NormalizeAndValidate(requireContext bool) error` 与向后兼容**：
   - `(r *DecisionRequest) NormalizeAndValidate(requireContext bool) error`：
     - `Category == ""` 时默认填充 `DecisionCategoryArchitecture`；若等于 `DecisionCategoryReleaseGate` 或不在 5 个受控枚举内，返回明确错误列出合法枚举值；
     - 若 `requireContext == true` 且 `utf8.RuneCountInString(strings.TrimSpace(r.Context)) < MinDecisionContextRunes`，返回 `"decision context is required (at least 8 characters): explain what concrete fact or trade-off triggered this decision"`；
     - 归一化去重 `r.Tags` 并校验数量 `<= 3` 与格式；
     - 校验 `Question`、`Context`、`RecommendedReason`、`Options`、`OptionHints`、`WidgetHTML` 与 `Questions`（子题 `ID` 唯一、`Question` 非空、`Options` 非空无空白且满足字节上限）；
   - 保留值接收者 `(r DecisionRequest) Validate() error` 内部调用 `(&r).NormalizeAndValidate(false)` 以兼容直接构造结构体的旧单测；在 `protocol_tools.go` 的 `requestDecisionHandler` 中调用 `req.NormalizeAndValidate(true)` 拦截偷懒 LLM 调用！
   - **存量测试夹具同步提醒**：仓库中有且仅有 2 处脚本化工具调用单测未传 `"context"`（`internal/session/board_conversation_test.go:710` 与 `internal/worker/runner/runner_test.go:1711`），修改后一并补上一句简短 `"context"` 即可保证全仓 `go test ./...` 零回归。
3. **全字段脱敏 `(r DecisionRequest) Scrub(fn func(string) string) DecisionRequest`**：
   - 当 `fn == nil` 时返回深拷贝副本；否则对 `Question`、`Context`、`Recommended`、`RecommendedReason`、`WidgetHTML`、`Options`、`OptionHints`（对 key 与 value 均调用 `fn`）及 `Questions` 中每道题的全部字段调用 `fn`；
   - 在 `internal/worker/daemon/daemon.go` 的 `scrubDecisionRequest` 中直接改为：`scrubbed := dr.Scrub(r.Scrub); return &scrubbed`。

### 3.2 `internal/actor/node` 概念图落 Blob、零泄密快照与多题回答

1. **`ReportNodeOutcome` 无锁预写 `WidgetHTML` Blob**：
   - 在 `ReportNodeOutcome` 进入 `a.mu.Lock()` **之前**（避免持锁做磁盘/S3 I/O）：若 `!req.Aborted && req.Outcome.Status == runner.StatusWaitingHuman && req.Outcome.DecisionRequest != nil && strings.TrimSpace(req.Outcome.DecisionRequest.WidgetHTML) != ""`：
     - 预生成 `cardID := uuid.NewString()`；
     - 若 `a.blobStore != nil`：计算 `raw := []byte(req.Outcome.DecisionRequest.WidgetHTML)` 的 SHA-256 十六进制摘要 `shaHex`，写入 `blobKey := fmt.Sprintf("runs/%s/decisions/%s/widget.html", req.RunID, cardID)`（若 `req.RunID` 为空可从 `a.effectiveActorID()` 解码），调用 `a.blobStore.Put(ctx, blobKey, bytes.NewReader(raw), int64(len(raw)), shaHex)`；写成功后在组装 `DecisionCard` 时设 `HasWidget = true`、`WidgetBlobKey = blobKey`、`WidgetSHA256 = shaHex` 且 **`WidgetHTML = ""`**；
     - 若 `a.blobStore == nil`（无 BlobStore 的纯内存单测）：设 `HasWidget = true` 并保留 `WidgetHTML` 字符串作兜底。
2. **`buildDecisionSnapshotLocked(state *persistedNodeState, commitSHA string) *DecisionContextSnapshot`**：
   - **安全铁律**：**绝不读取 `state.Dispatch.Prompt`、`SystemPrompt`、`QCPrompt` 或 `ResolvedEnv`**；
   - 提取 `NodeKind: "worker"`（`RaiseTrapDecision` 传 `"trap.human"`）、`WorkBranch`（从 `state.RegisteredWorkBranches` 取当前或最近轮次分支名）、`CommitSHA`（优先入参，其次最新完成 `CheckpointRecord.FinalSHA` 或 `state.Dispatch.BaseSHA`）；
   - 找最新一条 `Status == checkpoint.StatusComplete` 的 `CheckpointRecord`：记录 `LastCheckpointSeq = rec.Seq`，截取 `rec.Diary.Completed` 最后最多 `3` 条与 `rec.Diary.TestEvidence` 最后最多 `2` 条（每条按 UTF-8 安全截断至 `<= 200` 字节）；
   - 倒序扫描 `state.Conversation` 找最新一条 `!Archived && Kind == session.ConversationKindHumanMessage`，截断至 `<= 200` 字节写入 `RecentHumanContext`。
3. **`cloneDecisionCard` 深拷贝完整性**：
   - 同步深拷贝 `Tags`、`OptionHints`、`Questions`（含题内 `Options` 与 `OptionHints`）、`Answers`（含 `SelectedOptions` 切片）与 `Snapshot`（含 `Completed`、`TestEvidence`），防止 Actor 内存共享切片被外部调用方篡改。
4. **`SubmitDecision` 结构化多题校验与围栏格式**：
   - 校验 `len(req.AnswerText) <= MaxDecisionAnswerTextBytes`（`16 KiB`）；
   - 当 `len(req.Answers) > 0` 时：
     - 建立 `card.Questions` 的 `id -> DecisionQuestion` 索引（若 `len(card.Questions) == 0` 返回 `ErrInvalidDecision`）；
     - 遍历 `req.Answers`：未知 `questionID` 返回 `ErrInvalidDecision`；`len(ans.Text) > MaxDecisionPerQuestionNoteByte`（`4 KiB`）返回 `ErrInvalidDecision`；`!q.MultiSelect && len(ans.SelectedOptions) > 1` 返回 `ErrInvalidDecision`；每个所选值必须存在于 `q.Options` 中；
     - 至少有一题含非空 `SelectedOptions` / 非空 `Text`，或顶层 `strings.TrimSpace(req.AnswerText) != ""`，否则返回 `ErrInvalidDecision`；
   - `formatDecisionInterjection(card)` 严格按 `card.Questions` 声明顺序生成条目，并用 `<human_decision_response card_id="...">\n...\n</human_decision_response>` 包裹。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`internal/session/gates_test.go`**：
   - `sofa_request_decision` 缺少 `context`（或不足 8 字符）、传入非法 `category` 或伪造 `"release-gate"`、超过 3 个 `tags`、`widget_html > 256 KiB`、`questions` ID 重复时均被协议拒绝；
   - 传入合法 `category`、`tags: ["#S3-Zero-Cred", "presigner", "presigner"]`（自动归一化去重为 `["s3-zero-cred", "presigner"]`）、`option_hints`、`widget_html` 与多选 `questions` 时成功通过；
   - `DecisionRequest.Scrub` 完整脱敏 `RecommendedReason`、`OptionHints`（键值）、`WidgetHTML` 与 `Questions` 内嵌秘密。
2. **`internal/worker/daemon/daemon_test.go`**：
   - 验证 `scrubDecisionRequest` 对含敏感 Token 的 `WidgetHTML`、`OptionHints`、`RecommendedReason` 与 `Questions` 100% 替换为 `[REDACTED]`。
3. **`internal/actor/node/node_test.go`**：
   - 注入 `BlobStore` 时，`ReportNodeOutcome` 创建含 `WidgetHTML` 的卡片后：持久化 `DecisionCard` 中 `HasWidget == true`、`WidgetBlobKey == "runs/<run>/decisions/<card>/widget.html"`、`WidgetHTML == ""`（零状态膨胀），且从 `BlobStore` 可读回完整 HTML；
   - 验证 `Snapshot` 自动携带最新 `Checkpoint` 的 `Completed`/`TestEvidence`、`WorkBranch` 与 `RecentHumanContext`，且即使 `DispatchSpec.Prompt` 含有敏感串也**绝不出现**在 `Snapshot` 中；
   - 验证 `RaiseTrapDecision` 自动设置 `Category == "release-gate"`；
   - 验证 `SubmitDecision` 对多题多选/单选越界、未知题号、超长回答的拒绝，以及合法提交后生成的 `<human_decision_response>` 围栏唤醒摘要。
