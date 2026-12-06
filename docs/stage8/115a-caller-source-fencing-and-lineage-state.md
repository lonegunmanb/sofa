# 分片 115a：Session/Actor 结构化调用来源围栏、血缘状态持久化与 `RunClient.SubmitTrapDecision` 客户端桩

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [mcp-and-sep3415-events-design.md](./mcp-and-sep3415-events-design.md) §2.3–§2.4。

## 1. 目标与边界

本分片仅修改会话与 Actor 领域层，不引入外部依赖，补齐控制面承载外部 MCP 调用所需的底层状态、沙箱提示围栏与 `RunActor.SubmitTrapDecision` 客户端调用桩：

1. **`session.CallerSource` 类型与沙箱提示围栏（展示与提示分离）**：
   - 在 `internal/session/diary.go` 定义 `CallerKind`（`CallerKindHuman = "human"`, `CallerKindMCP = "mcp"`）、`CallerSource` 与 `SanitizeClientName(raw string) string`（保留 `[A-Za-z0-9._-]`、截断至 `64` 字节、空串回退 `"unknown"`）；
   - 为 `session.HumanInterjection` 与 `session.ConversationEntry` 新增 `Source CallerSource` 字段；更新 `FormatInterleavedTimeline`（`writeConversationEntry`）将 MCP 留言标题渲染为 `[MCP: <client_name>]`；
   - 在 `internal/session/gates.go`（`formatInterjectionsContext`）、`internal/session/runner.go`（`mergePreTurnInterjections`）以及 `internal/worker/runner/worker_runner.go`（`mergePendingInterjections`）透传并按 `Source` 区分包装：当 `item.Source.EffectiveKind() == CallerKindMCP` 时，单条消息包裹为 `<mcp_agent_guidance client="<sanitized>">\n<message>\n</mcp_agent_guidance>`，避免被误标为人类权威指令。
2. **`NodeActor` 原始文本保真、门禁行为与决策围栏统一**：
   - `EnqueueInterjectionReq`、`SubmitDecisionReq` 与 `DecisionCard` 新增 `Source CallerSource`；
   - `NodeActor.EnqueueInterjection` 继续保存未包裹 XML 的原始 `msg`（确保 Web UI `GET /messages` 展示干净文本），将 `req.Source.Normalize()` 存入 `ConversationEntry.Source` 与 `HumanInterjection.Source`：
     - MCP 留言同样递增 `PendingUnrepliedHumanCount`（要求活跃 Worker 调用 `sofa_post_message` 正式回应）；
     - **关键门禁**：当 `state.Status == StatusWaitingHuman` 且存在待决 `DecisionCard` 时，若 `req.Source.EffectiveKind() == CallerKindMCP`，拒绝自动触发 `answerPendingCardsWithMessageLocked` 代答卡片（返回 `ErrInvalidState`，提示显式调用 `SubmitDecision`）；
   - `formatDecisionInterjection`（单题）与 `formatMultiQuestionInterjection`（多题）在 `card.Source.EffectiveKind() == CallerKindMCP` 时统一包裹 `<mcp_agent_decision_response card_id=%q client=%q>\n...\n</mcp_agent_decision_response>`；
   - `buildDecisionSnapshotLocked` 扫描 `RecentHumanContext` 时仅匹配 `entry.Source.EffectiveKind() == CallerKindHuman`。
3. **`RunActor` / `OperatorActor` 血缘状态全链路保留与 `RunClient.SubmitTrapDecision` 补齐**：
   - `RunSummary`、`StartRunReq`、`GetRunStateResp` 新增 `CreatedBy session.CallerSource` 与 `MCPLineageDepth uint32`；`SubmitTrapDecisionReq` 新增 `Source session.CallerSource`；
   - 在 `persistedRunState`、`summaryFromState`（`run_actor.go:927`）及 `OperatorActor.UpsertRun`（`operator_actor.go:131`）同步拷贝并保留既有 `CreatedBy` 与 `MCPLineageDepth`（防止状态同步将其覆盖归零）；
   - 为 `RunClient` 接口、`RunClientStub`、`directRunClient` 与 `daprRunClient`（`internal/actor/run/types.go`）补齐 `SubmitTrapDecision(ctx, *SubmitTrapDecisionReq) (*SubmitTrapDecisionResp, error)` 方法。

**前置依赖**：Stage 7（`112`）。

---

## 2. 涉及包与文件清单（9 个生产文件 + 3 个测试文件）

| 层级 | 文件路径 | 操作类型 | 核心职责 |
| :--- | :--- | :--- | :--- |
| 会话模型与围栏 | `internal/session/diary.go`、`internal/session/gates.go`、`internal/session/runner.go` | Modify | `CallerSource`、`SanitizeClientName`、时间线标签与 `<mcp_agent_guidance>` 提示拼装 |
| Worker 恢复桥接 | `internal/worker/runner/worker_runner.go` | Modify | `mergePendingInterjections` 透传 `item.Source` 至合成 `ConversationEntry` |
| 节点 Actor | `internal/actor/node/types.go`、`internal/actor/node/actor.go` | Modify | 原始留言落盘、禁 MCP 留言代答待决卡、单/多题 `<mcp_agent_decision_response>` 与 `RecentHumanContext` 隔离 |
| 运行与索引 Actor | `internal/actor/run/types.go`、`internal/actor/run/run_actor.go`、`internal/actor/run/operator_actor.go` | Modify | `CreatedBy` + `MCPLineageDepth` 跨状态同步保留；`RunClient` 全套 `SubmitTrapDecision` 客户端桩 |
| 单元测试 | `internal/session/gates_test.go`、`internal/actor/node/node_test.go`、`internal/actor/run/run_actor_test.go` | Modify | 覆盖围栏清洗、Web 原始文本不污染、禁代答待决卡、快照隔离及 `UpsertRun` 血缘保留 |

---

## 3. 强制实现不变量（NON-NEGOTIABLE）

1. **零值向后兼容**：`CallerSource{}`（`Kind == ""`）调用 `.EffectiveKind()` 恒返回 `CallerKindHuman`，历史持久化 JSON 反序列化零破坏。
2. **禁止在 `NodeActor` 篡改 `ConversationEntry.Text`**：`ConversationEntry.Text` 必须保留调用方传入的纯文本（已脱敏），XML 标签仅在向 LLM 拼装上下文（`gates.go` / `runner.go` / `formatDecisionInterjection`）时生成。
3. **`OperatorActor.UpsertRun` 非零保留规则**：当后续状态同步传入零值 `CreatedBy` / `MCPLineageDepth` 而 `existing` 已存有非空 `CreatedBy` 时，必须像保留 `PlanSHA256` 一样继承 `existing.CreatedBy` 与 `existing.MCPLineageDepth`；同时 `summaryFromState` 必须直接从 `persistedRunState` 填充这两个字段。

---

## 4. 保姆级实现细则

### 4.1 `CallerSource` 与清洗函数（`internal/session/diary.go`）

```go
type CallerKind string

const (
	CallerKindHuman CallerKind = "human"
	CallerKindMCP   CallerKind = "mcp"
)

type CallerSource struct {
	Kind       CallerKind `json:"kind,omitempty"`
	ClientName string     `json:"client_name,omitempty"`
}

func (s CallerSource) EffectiveKind() CallerKind {
	if s.Kind == CallerKindMCP {
		return CallerKindMCP
	}
	return CallerKindHuman
}

func (s CallerSource) Normalize() CallerSource {
	if s.EffectiveKind() == CallerKindMCP {
		return CallerSource{
			Kind:       CallerKindMCP,
			ClientName: SanitizeClientName(s.ClientName),
		}
	}
	return CallerSource{Kind: CallerKindHuman}
}
```
- `SanitizeClientName(raw string) string`：去首尾空白后逐字节扫描，仅保留 `'A'..'Z'`、`'a'..'z'`、`'0'..'9'`、`'.'`、`'-'`、`'_'`，最多保留 `64` 字节；结果为空时返回 `"unknown"`。

### 4.2 提示词围栏拼装（`gates.go` & `runner.go`）

- 在 `diary.go` 导出辅助函数 `FormatInterjectionForLLM(item HumanInterjection) string`：
  - 若 `item.Source.EffectiveKind() == CallerKindMCP`：返回 `fmt.Sprintf("<mcp_agent_guidance client=%q>\n%s\n</mcp_agent_guidance>", SanitizeClientName(item.Source.ClientName), strings.TrimSpace(item.Message))`；
  - 否则返回 `strings.TrimSpace(item.Message)`；
- 在 `gates.go:formatInterjectionsContext` 与 `runner.go:mergePreTurnInterjections` 中调用该函数输出正文（若批次含 MCP 留言，章节头改为 `"## Latest Board Messages"` / `"[Board Interjection]"`）。

### 4.3 `NodeActor` 决策回灌与 `WAITING_HUMAN` 防代答（`node/actor.go`）

- 在 `EnqueueInterjection`（约 `L2325`）：进入 `StatusWaitingHuman` 分支时，先检查 `hasAnyPendingDecisionCard(&state)` 且 `req.Source.EffectiveKind() == CallerKindMCP`，若命中则解锁并返回 `fmt.Errorf("%w: pending decision card must be answered with SubmitDecision", ErrInvalidState)`；
- 在 `formatDecisionInterjection`：若 `card.Source.EffectiveKind() == CallerKindMCP`，不论单题或多题，外层统一包裹 `<mcp_agent_decision_response card_id=%q client=%q>\n...\n</mcp_agent_decision_response>`。

---

## 5. 必测 TDD Red → Green 用例清单

1. **`internal/session/gates_test.go`**：
   - `TestCallerSource_SanitizeAndInterjectionPromptFencing`：传入恶意 `ClientName: "evil\"><script>"`，验证清洗为 `"evilscript"`，且 `formatInterjectionsContext` 与 `mergePreTurnInterjections` 生成合法的 `<mcp_agent_guidance client="evilscript">` 块。
2. **`internal/actor/node/node_test.go`**：
   - `TestNodeActor_MCPBoardMessagePreservesRawTextBlocksAutoCardAnswerAndIsolatesSnapshot`：验证 ① MCP 留言后 `GetState` 返回的 `ConversationEntry.Text` 为纯文本无 XML；② 节点挂有待决 `request_decision` 卡时，MCP `EnqueueInterjection` 返回 `ErrInvalidState` 而不消掉卡片，人类 `EnqueueInterjection` 保持原行为；③ 单题与多题 MCP `SubmitDecision` 均生成 `<mcp_agent_decision_response>`，且后续新卡的 `Snapshot.RecentHumanContext` 不含 MCP 留言。
3. **`internal/actor/run/run_actor_test.go`**：
   - `TestRunActor_PreservesMCPLineageAcrossStateSyncAndOperatorUpsert`：以 `CreatedBy = {Kind: "mcp", ClientName: "cursor"}`、`MCPLineageDepth = 2` 启动 Run 并推进节点完成，断言 `GetRunState` 与 `OperatorActor.ListRuns` 返回的 `CreatedBy` 及 `MCPLineageDepth` 全程保持 `2` 不归零，且 `RunClient.SubmitTrapDecision` 成功结算 `merge` 宿主 `trap_human` 卡片。
