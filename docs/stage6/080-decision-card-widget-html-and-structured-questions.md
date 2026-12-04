# 分片 080：`DecisionCard` 内联 HTML 概念图（`widget_html`）与多选/多题表单后端协议

## 1. 目标与边界

1. 扩展 `internal/session.DecisionRequest` 与 `sofa_request_decision` 工具 Schema（`internal/session/protocol_tools.go`）：
   - **内联交互概念图（`widget_html`）**：允许 AI Agent 在调用 `sofa_request_decision` 时可选附带一段单文件自包含 HTML/SVG/JS 概念线框图（上限 `256 KiB`），无需提前在 HCL 中声明 `artifact` 块即可随决策卡直接呈现给人类审阅；
   - **多选与多题分组（`questions`）**：在保持原有顶层 `question` / `options` / `recommended` 100% 向后兼容的前提下，可选支持 `questions: []DecisionQuestion`（每题含 `id`、`question`、`multi_select: bool`、`options: []string`、`recommended?: string`），支持 AI 一次提交一组结构化选择题。
2. 扩展 `internal/actor/node` 的 `DecisionCard` 与 `SubmitDecisionReq`（及 `internal/actor/node/actor.go` 持久化与恢复注入）：
   - `DecisionCard` 透传 `WidgetHTML`、`Questions` 与结构化回答 `Answers map[string]DecisionAnswer`；
   - `SubmitDecisionReq` 接收可选 `Answers`（与旧版 `SelectedOption` + `AnswerText` 兼容共存），在 `SubmitDecision` 验证后同步写入 `060c` 引入的 `NodeActor.Conversation`（`decision_request` / `decision_response`）时间线，格式化为确定性文本随跨 Epoch 时间线回灌给下一轮 Agent 会话上下文。

**前置依赖**：`060c`（可独立于 `061`–`079` 演进）。

---

## 2. 涉及包与文件清单（严格限定 4 个核心文件 + 测试）

- `internal/session/diary.go`
- `internal/session/protocol_tools.go`
- `internal/actor/node/types.go`
- `internal/actor/node/actor.go`
- `internal/session/gates_test.go` & `internal/actor/node/node_test.go`（补充单测）

> **严禁越界修改**：本分片不修改 `internal/server`（`server` 透传 `node.DecisionCard` 与 `node.SubmitDecisionReq`，无需额外改路由）或 `web/` 前端文件。

---

## 3. 保姆级实现细则与防坑约束

### 3.1 `internal/session/diary.go` 结构与校验

```go
const MaxDecisionWidgetHTMLBytes = 256 << 10 // 256 KiB

type DecisionQuestion struct {
	ID          string   `json:"id"`
	Question    string   `json:"question"`
	MultiSelect bool     `json:"multi_select,omitempty"`
	Options     []string `json:"options,omitempty"`
	Recommended string   `json:"recommended,omitempty"`
}

type DecisionRequest struct {
	Question    string             `json:"question"`
	Context     string             `json:"context,omitempty"`
	Options     []string           `json:"options,omitempty"`
	Recommended string             `json:"recommended,omitempty"`
	WidgetHTML  string             `json:"widget_html,omitempty"`
	Questions   []DecisionQuestion `json:"questions,omitempty"`
}
```
- `DecisionRequest.Validate()`：
  - 保留原有 `strings.TrimSpace(r.Question) == ""` 与 `validateStringSlice("options", r.Options)` 校验；
  - 若 `len(r.WidgetHTML) > MaxDecisionWidgetHTMLBytes`，返回 `fmt.Errorf("decision widget_html exceeds maximum %d bytes", MaxDecisionWidgetHTMLBytes)`；
  - 若 `len(r.Questions) > 0`，逐题校验 `ID` 非空且不重复、`Question` 非空、`validateStringSlice("questions.options", q.Options)` 合法。
- 在 `internal/session/protocol_tools.go` 的 `requestDecisionSchemaJSON()` 中同步追加 `widget_html`（`type: "string"`）与 `questions`（`type: "array"`）Schema 描述，让模型知道可以通过 `widget_html` 直接画交互概念图辅助人类决策。

### 3.2 `internal/actor/node` 结构扩展与 `SubmitDecision` 处理

1. `internal/actor/node/types.go` 新增结构：
   ```go
   type DecisionAnswer struct {
   	SelectedOptions []string `json:"selected_options,omitempty"`
   	Text            string   `json:"text,omitempty"`
   }
   ```
   - `DecisionCard` 新增：
     - `WidgetHTML string \`json:"widget_html,omitempty"\``
     - `Questions []session.DecisionQuestion \`json:"questions,omitempty"\``
     - `Answers map[string]DecisionAnswer \`json:"answers,omitempty"\``
   - `SubmitDecisionReq` 新增：
     - `Answers map[string]DecisionAnswer \`json:"answers,omitempty"\``
2. 在 `NodeActor` 创建 `DecisionCard`（处理 `PauseReasonRequestDecision`）时，将 `req.WidgetHTML` 与深拷贝后的 `req.Questions` 写入卡片。
3. 在 `NodeActor.SubmitDecision` 校验时：
   - 若 `len(req.Answers) > 0`（且至少有一项 `SelectedOptions` 非空或 `Text` 非空），视为有效回答并记录到 `card.Answers`（同时保持旧版仅传 `SelectedOption` 或 `AnswerText` 100% 有效）；
   - 生成注入恢复会话的摘要文本时，按 `Questions` 顺序（或键字典序）附带每题的用户选项与补充文本，确保容器内 Agent 恢复后能准确读取所有多选题与补充说明。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`internal/session/gates_test.go`**：
   - `sofa_request_decision` 传入合法 `widget_html` 与 `questions`（含 `multi_select: true`）通过校验并记录；
   - `widget_html` 超过 `256 KiB` 或 `questions` 出现重复 `id` 时被协议工具明确拒绝。
2. **`internal/actor/node/node_test.go`**：
   - 验证 `DecisionCard` 完整持久化并对外返回 `WidgetHTML` 与 `Questions`；
   - 验证 `SubmitDecision` 提交多题 `Answers`（含多选数组与文本）成功持久化并自动恢复节点状态。
