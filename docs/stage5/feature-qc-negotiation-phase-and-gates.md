# Stage 5 特性：Worker ↔ QC 逐条协商阶段（Negotiation Phase）与严格宿主工具门禁

> **优先级**：**P0（从协议层根治 QC 来回找茬、前后矛盾与 Worker 无脑顺从改坏代码）**
> **编号**：`feature-qc-negotiation-phase-and-gates`
> **适用前置**：`feature-qc-severity-and-review-ledger`（必须先完成合并）
> **面向开发与 QC Agent 的强制约束**：
> - **宿主门禁不可绕过**：进入商议阶段后，必须由宿主 `GateController` 在 `PreToolUse` / `WrapHostTool` 层**物理锁定 Worker 的一切非协商工具**（严禁仅靠 prompt 劝阻！）。
> - **逐条表态粒度**：Worker 可在单次协商响应中对部分 `blocker` 接受、对部分 `blocker` 反驳；仅被反驳项送回只读 QC 裁决。
> - **耗尽即失败**：协商轮次达到 `max_qc_negotiation_rounds`（默认 `10`）仍未达成一致时，直接返回 **`StatusFailed`**（不进入 `WAITING_HUMAN`，与 `max_qc_rounds` 耗尽语义一致）。
> - 严禁跳过 Red → Green TDD。

---

## 1. 端到端状态机与交互协议

当一轮 QC 结束且 `verdict.Decision == "revise"`（即存在 `>= 1` 条未关闭的 `blocker`）时：
- 若 `max_qc_negotiation_rounds == 0`：跳过商议阶段，保持既有直接进入 Work 返工的行为（向后兼容）。
- 若 `max_qc_negotiation_rounds > 0`（默认 `10`）：**在解锁 Worker 业务工具修改代码之前，强制进入商议阶段（Negotiation Phase）**：

```mermaid
flowchart TD
    A["QC 返回 revise (>=1 open blocker)"] --> B["进入商议阶段 (round = 1)"]
    B --> C["Worker 商议回合<br/>宿主锁定一切非协商工具<br/>注入历次 QC 评审历史 + 批判性系统提示词"]
    C --> D["Worker 调用 sofa_qc_respond_review<br/>逐条选择 accept / dispute"]
    D -->|全部 blocker 均 accept| E["结束商议：解锁 Worker 业务工具<br/>开始修复已接受的 blocker"]
    D -->|存在 >=1 条 dispute| F{"negotiation_round > max_qc_negotiation_rounds?"}
    F -->|是| G["节点 FAILED<br/>(qc negotiation exhausted)"]
    F -->|否| H["只读 QC 协商回合<br/>仅审理被 dispute 的 blocker + 历次评审历史"]
    H --> I["QC 逐条裁决：withdraw / downgrade / uphold<br/>并调用 sofa_qc_finish_negotiation"]
    I --> J{"仍有被 uphold 的 dispute?"}
    J -->|是| K["round++，回到 Worker 商议回合"]
    K --> C
    J -->|否，检查剩余 open blocker 数| L{"open blocker == 0?"}
    L -->|是 (全部被撤回/降级)| M["直接 PASS，零返工进入 Publish!"]
    L -->|否 (仍有此前 accept 的 blocker)| E
```

---

## 2. 冻结设计契约

### 2.1 新增宿主协议工具（`internal/session/protocol_tools.go`）

1. **Worker 商议工具（仅在商议阶段解锁，替代其他所有工具）**：
   - 工具名：`ToolSofaQCRespondReview = "sofa_qc_respond_review"`
   - 参数 JSON Schema：
     ```json
     {
       "type": "object",
       "required": ["decisions"],
       "additionalProperties": false,
       "properties": {
         "decisions": {
           "type": "array",
           "minItems": 1,
           "items": {
             "type": "object",
             "required": ["issue_id", "action", "rationale"],
             "additionalProperties": false,
             "properties": {
               "issue_id": { "type": "string" },
               "action": { "type": "string", "enum": ["accept", "dispute"] },
               "rationale": { "type": "string", "minLength": 1 }
             }
           }
         }
       }
     }
     ```
   - 宿主强校验规则：
     - 必须覆盖当前所有待表态（未 accepted 的 open `blocker`）`issue_id`，不可漏报、不可重复、不可引用不存在或已关闭/非 `blocker` 的 ID；
     - 每条 `rationale` 去除空白后非空；
     - 校验通过后：将每条决策写入 `QCLedger.AppendNegotiation(...)`，记录本轮 `acceptedIDs` 与 `disputedIDs`，并标记当前商议 turn 完成（`negotiationTurnDone = true`）。

2. **QC 商议裁决工具（在只读 QC 协商回合暴露）**：
   - 工具名：`ToolSofaQCResolveDisputes = "sofa_qc_resolve_disputes"`
   - 参数 JSON Schema：
     ```json
     {
       "type": "object",
       "required": ["rulings"],
       "additionalProperties": false,
       "properties": {
         "rulings": {
           "type": "array",
           "minItems": 1,
           "items": {
             "type": "object",
             "required": ["issue_id", "ruling", "rationale"],
             "additionalProperties": false,
             "properties": {
               "issue_id": { "type": "string" },
               "ruling": { "type": "string", "enum": ["withdraw", "downgrade", "uphold"] },
               "rationale": { "type": "string", "minLength": 1 }
             }
           }
         }
       }
     }
     ```
   - 宿主强校验与账本更新规则：
     - 必须覆盖本轮所有 `disputedIDs`，不可漏判、重复或越界；
     - `withdraw` → 调用 `ledger.ResolveIssues([]string{id}, "withdrawn during negotiation: " + rationale)` 并追加 `QCNegotiationEntry{Actor: "qc", Action: "withdraw", ...}`；
     - `downgrade` → 调用 `ledger.DowngradeIssue(id, rationale)`（降级为 `suggestion`，不再阻塞 `pass`）；
     - `uphold` → 追加 `QCNegotiationEntry{Actor: "qc", Action: "uphold", Rationale: rationale}`，该 issue 仍保持为待协商 `blocker`；
     - 校验并落账后，标记本轮 QC 协商 turn 完成。

### 2.2 宿主 `GateController` 严格工具锁（`internal/session/gates.go`）
- 新增 `HostToolNegotiation` 类别与 `negotiationOnly bool` 模式开关：
  - 当 `negotiationOnly == true`（Worker 商议会话中）：
    - `PreToolUse`：**无条件拒绝一切非宿主工具**（包括 `bash`、`powershell`、`edit`、`create`、`view`、`grep`、`glob`、MCP 工具等），返回清晰拒绝理由：`Denied by preToolUse hook: negotiation phase active — all workspace/shell tools are locked; call sofa_qc_respond_review to accept or dispute each open blocker.`；
    - `WrapHostTool`：**仅允许 `HostToolNegotiation`（即 `sofa_qc_respond_review`）**，拒绝 `sofa_checkpoint`、`sofa_complete_work`、`sofa_request_decision`、自定义工具等其他一切宿主工具！
  - 在 `RunNegotiationWorkTurn`（或复用持久化 Worker session 发起协商回合）结束后，商议阶段结束时解除 `negotiationOnly = false`，恢复正常 Work 工具集。

### 2.3 Worker 内建批判性系统提示词（`internal/worker/runner/prompt_contract.go`）
在 Worker 商议提示词（及常规 Work 返工系统提示词补充段）中内置明确规则：
- **禁止无脑顺从 QC**：收到评审意见后，必须结合原始蓝图、冻结契约、以及宿主注入的**完整历史评审账本（`QCLedger.FormatHistoryForPrompt()`）**，逐条批判性核实每条 `blocker` 是否真正成立；
- **强制横向查重与抓矛盾**：明确要求 Worker 比对历轮评审记录——如果 QC 本轮要求与上一轮 QC 要求自相矛盾（来回找茬），或把非阻塞文档/措辞/风格细节误标为 `blocker`，或事实判断错误，**必须使用 `action: "dispute"` 带着具体证据和历史矛盾点直接反驳，严禁盲目妥协修改代码**；
- 只有确认确实成立的工程缺陷，才标记 `action: "accept"`。

### 2.4 `WorkerRunner` 编排闭环（`internal/worker/runner/worker_runner.go` & `internal/session/runner.go`）
1. 在 `internal/session/runner.go` 新增：
   - `RunWorkNegotiationTurn(ctx, cfg)`：以 `negotiationOnly = true` 打开/恢复 `lastWorkSessionID`（复用 Worker 已有上下文，无需重新读代码！），注入当前待协商的 `blocker` 列表 + `ledger.FormatHistoryForPrompt()`，驱动单次协商回合直到 Worker 成功调用 `sofa_qc_respond_review`（受 `MaxProtocolAttempts` 保护）；
   - `RunQCNegotiationTurn(ctx, cfg)`：在当前只读 QC 工作区恢复 `lastQCSessionID`（只读沙箱，允许 QC 复查代码事实，并暴露 `sofa_qc_resolve_disputes`），注入 Worker 的反驳理由与完整评审历史，驱动直到 QC 成功调用 `sofa_qc_resolve_disputes`。
2. 在 `internal/worker/runner/worker_runner.go` 的主 Work → Gatekeeper → QC 循环中（第 880–930 行附近，`verdict.Decision == "revise"` 且 `qcRound < maxQCRounds` 时）：
   - 先持久化 `r.persistQCLedger(ctx, req.Epoch, qcLedger)`；
   - 若 `maxNegRounds > 0`（取 `req.Worker.QC.MaxQCNegotiationRounds`，`<= 0` 时若未显式设 0 则默认 `10`）：
     - 维护 `acceptedIDs := map[string]bool{}` 与 `pendingDisputeIDs := openBlockerIDs`；
     - 循环 `negRound := 1; ; negRound++`：
       1. 调用 `RunWorkNegotiationTurn`（仅展示 `pendingDisputeIDs` 给 Worker 表态）；
       2. 将 Worker 标记为 `accept` 的 ID 加入 `acceptedIDs`，收集 `disputed` IDs；
       3. 若 `len(disputed) == 0`：跳出协商循环，构造只包含 `acceptedIDs`（仍为 open blocker）的 `reworkPrompt`，进入下一轮 Work 修复！
       4. 若 `negRound > maxNegRounds`：持久化最新 `qcLedger`，直接返回 `NodeOutcome{Status: StatusFailed, FailureReason: fmt.Sprintf("qc negotiation exhausted after %d rounds: ...", maxNegRounds)}`！
       5. 调用 `RunQCNegotiationTurn` 审理 `disputed`；持久化 `qcLedger`；
       6. 计算新的 `upheldIDs`：
          - 若 `len(upheldIDs) == 0`：
            - 若 `len(qcLedger.OpenBlockerIssuesSnapshot()) == 0`（全部 blocker 均已被 QC 撤回或降级！）→ **直接视作 QC `PASS` 跳出整个 Work/QC 外层循环，零返工进入 Step 3 Publish！**
            - 否则（仍有之前 `accept` 的 open blocker）→ 跳出协商循环，构造只含剩余 open blocker 的 `reworkPrompt`，解锁工具开始修复！
          - 若 `len(upheldIDs) > 0`：`pendingDisputeIDs = upheldIDs`，继续下一轮 `negRound + 1`！

---

## 3. 精确文件改动范围

| 文件 | 变更说明 |
| :--- | :--- |
| `internal/session/gates.go` | 新增 `HostToolNegotiation` 与 `negotiationOnly` 严格工具锁（`PreToolUse` 与 `WrapHostTool` 双层拦截） |
| `internal/session/protocol_tools.go` | 新增 `sofa_qc_respond_review` 与 `sofa_qc_resolve_disputes` 协议工具及强校验 handler |
| `internal/session/runner.go` | 新增 `RunWorkNegotiationTurn` 与 `RunQCNegotiationTurn` |
| `internal/worker/runner/prompt_contract.go` | 新增 Worker 批判性商议提示词模板与 QC 协商复核提示词模板（均注入 `QCLedger.FormatHistoryForPrompt()`） |
| `internal/worker/runner/worker_runner.go` | 在 `verdict == "revise"` 后接入商议循环、全撤回直通 `PASS`、部分接受仅修剩余项、耗尽直接 `StatusFailed` |
| `internal/session/negotiation_test.go`（新建）与 `internal/worker/runner/qc_negotiation_test.go`（新建） | 完整 Red → Green TDD 单元测试 |

---

## 4. 强制 Red → Green TDD 测试清单

1. **宿主工具锁铁律（`internal/session/negotiation_test.go`）**：
   - `negotiationOnly == true` 时，Worker 尝试调用 `bash`、`edit`、`view`、`sofa_checkpoint`、`sofa_complete_work`、自定义工具全部被 `PreToolUse` / `WrapHostTool` 拒绝；唯独 `sofa_qc_respond_review` 放行。
   - 漏报某个 open blocker 或传入非法 `action` 时 `sofa_qc_respond_review` 返回错误且不结束回合。
2. **全部接受路径（`internal/worker/runner/qc_negotiation_test.go`）**：
   - QC 打开 2 条 `blocker` → 进入商议阶段 → Worker 在第 1 轮全部 `accept` → 解锁工具进入 Work 修复 → 第 2 轮 QC `pass` → 节点 `StatusSucceeded`。
3. **全部反驳且 QC 撤回/降级 → 零返工直通 `PASS`**：
   - QC 打开 2 条 `blocker` → Worker 全部 `dispute` → QC 协商回合将 1 条 `withdraw`、1 条 `downgrade` 为 `suggestion` → 0 open blocker → **不触发第 2 轮 Work 修复**，直接进入 Publish 并返回 `StatusSucceeded`！
4. **部分接受 + 部分反驳**：
   - QC 打开 `#1`、`#2`、`#3` → Worker `accept` `#1`/`#2`、`dispute` `#3` → 仅 `#3` 送回 QC → QC 将 `#3` `downgrade` → 结束商议，Worker 仅修复 `#1`/`#2` 后通过 QC。
5. **多轮拉锯与耗尽即 `StatusFailed`**：
   - 配置 `max_qc_negotiation_rounds = 2`：Worker 连续 3 轮 `dispute` 且 QC 连续 `uphold` → 第 3 次反驳超过上限 2 轮，立即返回 `StatusFailed`（错误信息含 `qc negotiation exhausted after 2 rounds`），且历史账本持久化完整保存双方历轮辩论记录。
6. **`max_qc_negotiation_rounds = 0` 向后兼容**：
   - 跳过商议阶段，直接进入既有 Work 返工流程。

---

## 5. 验收门禁

- `gofmt -l .` 输出为空
- `go vet ./...` 零告警
- `go test ./... -count=1` 全部通过
- 定向验证：`go test -v ./internal/session ./internal/worker/runner -run "Negotiation|Severity|CheckpointThreshold"` 全绿
