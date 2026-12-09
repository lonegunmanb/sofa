# QC 双专家异构会诊与分歧裁决协议（`arbitrator "duo_review"`）架构设计

> **文档角色**：阶段十（`152`–`159`）唯一上位架构与契约真源。关联需求：[Issue #35](https://github.com/lonegunmanb/sofa/issues/35)。

---

## 1. 背景与设计目标

当一个 `worker` 节点在 QC 阶段连续两轮（`e1`、`e2`）被同一个 QC 模型打回时，常见两类病灶：
1. **原 QC 看走眼 / 抓错根因 / 给出错误修改建议**，导致 Worker 被错误建议带着跑偏，白白消耗 `max_qc_rounds`；
2. **上游 Spec 本身存在歧义或漏项**，继续让 Worker 与 QC 互相拉扯只会无止境烧 Token。

本设计引入顶层可插拔块 **`arbitrator "<type>" "<name>"`** 及首个内置协议 **`duo_review`**，在 `qc` 块中通过可选属性 `arbitrator = arbitrator.duo_review.<name>`（默认 `null`）启用：
- **未声明（`arbitrator = null`）**：100% 保持现行行为不变（含既有 `max_qc_negotiation_rounds` Worker ↔ QC 商议）；
- **已声明（`arbitrator = arbitrator.duo_review.<name>`）**：强制禁用 Worker ↔ QC 商议，在第 `trigger_after_round`（默认 `2`）轮被 QC 打回后，由引擎状态机直接并发拉起 `expert1` 与 `expert2` 两个与原 QC 异构的只读专家会话，按确定性规则在启动 `e3` 之前完成裁决分流。

---

## 2. 端到端状态机与分流全景

```mermaid
flowchart TD
    Start["Work e1 / e2 完成并 Freeze"] --> GK{"Gatekeeper 硬门禁全绿?"}
    GK -- "否（硬门禁报错）" --> GKRework["按既有 Gatekeeper 返工/失败路径<br/>(硬门禁高于一切 AI 意见，绝不触发仲裁)"]
    GK -- "是" --> QC["只读 LLM QC 审查 (qcRound)"]
    QC -- "pass" --> Publish["Step 3: 终态 Checkpoint + 发布 Artifacts + 推 work_branch"]
    QC -- "revise & qcRound < trigger_after_round" --> ReworkNormal["常规返工进入下一轮"]
    QC -- "revise & qcRound == trigger_after_round & 未触发过仲裁" --> Arb["并发拉起只读 expert1 + expert2<br/>(输入: Spec + e2代码树 + Gatekeeper输出 + 原QC拒稿账本)"]
    QC -- "revise & 已触发过仲裁且耗尽 max_qc_rounds" --> Exhausted["走既有 qc_exhausted Fallback 或 FAILED"]

    Arb --> Route{"EvaluateDuoReview 确定性分流"}
    Route -- "场景 2: 双专家均 overrule_qc<br/>(且均附 file:line 依据)" --> Confirm{"require_human_confirm_on_override?"}
    Confirm -- "false" --> Publish
    Confirm -- "true" --> HumanOverride["写入 e2 暂停 Checkpoint<br/>WAITING_HUMAN (确认放行 / 人工澄清跑 e3)"]

    Route -- "场景 1: 双专家均 uphold_qc<br/>且 failed_criteria 集合完全一致" --> E3Auto["物理剥离原 QC repair_hint<br/>保留未达标条款 + 注入双专家修复方案 -> 启动 e3"]

    Route -- "场景 3: 一挺一反 OR<br/>双 uphold_qc 但 failed_criteria 集合不一致" --> HumanSplit["写入 e2 暂停 Checkpoint<br/>WAITING_HUMAN (三选一拍板)"]

    HumanSplit -- "approve_e2" --> FastPublish["直通发布模式:<br/>恢复 e2 Checkpoint -> 跳过 Work/QC -> 发布 Artifacts + 推 work_branch"]
    HumanOverride -- "approve_e2" --> FastPublish
    HumanSplit -- "adopt_expert1 / adopt_expert2" --> E3Human["剥离原 QC repair_hint<br/>注入选定专家方案 -> 启动 e3"]
    HumanSplit -- "clarify_and_rework" --> E3Human
    HumanOverride -- "clarify_and_rework" --> E3Human

    E3Auto --> FreshQC["e3 完工 -> Gatekeeper -> 无记忆新 QC 验收<br/>(仅喂入 Spec + 最新 Gatekeeper + 最终 Diff)"]
    E3Human --> FreshQCHuman["e3 完工 -> Gatekeeper -> 无记忆新 QC 验收<br/>(显式告知人类拍板方案，按人类方案验收)"]
    FreshQC -- "pass" --> Publish
    FreshQCHuman -- "pass" --> Publish
    FreshQC -- "revise" --> Exhausted
    FreshQCHuman -- "revise" --> Exhausted
```

---

## 3. HCL 语言契约

### 3.1 顶层块 `arbitrator "<type>" "<name>"`

地址结构：`arbitrator.<type>.<name>`（`AddressLength() == 3`，同 `action` 与 `trap`），支持 `golden` 原生 `for_each`、`depends_on`、`precondition`。

```hcl
arbitrator "duo_review" "default" {
  trigger_after_round               = 2     # 可选，正整数，默认 2
  fresh_qc_after_arbitration        = true  # 可选，布尔，默认 true
  require_human_confirm_on_override = false # 可选，布尔，默认 false

  expert1 {
    harness           = harness.claude           # 可选：省略时遵循 Root 单例 0/1/>=2 规则
    model_provider    = null                     # 可选：省略继承 Root 单例，显式 null 豁免继承
    model             = "claude-opus-4-6"        # 必填非空字符串
    profile           = null                     # 可选
    reasoning_effort  = "high"                   # 可选
    permission        = "approve_all"            # 可选
    tool_ids          = []                       # 可选
    tool_call_quota   = {}                       # 可选
    allowed_tools     = null                     # 可选
    disallowed_tools  = null                     # 可选
    skill_directories = []                       # 可选
    skills            = []                       # 可选
    disabled_skills   = []                       # 可选
    retry {                                      # 可选，0..1
      lifecycle_retries    = 3
      model_call_retries   = 3
      interval_seconds     = 5
      max_interval_seconds = 60
    }
  }

  expert2 {
    harness = harness.codex
    model   = "gpt-5.3-codex"
  }
}
```

**只读暴露（`Value()`）**：
```hcl
{
  address = "arbitrator.duo_review.default"
  kind    = "arbitrator"
  type    = "duo_review"
  name    = "default"
}
```

### 3.2 `qc.arbitrator` 挂载与 Plan 期校验矩阵

| 校验项 | 规则 | 精确报错子串 |
| :--- | :--- | :--- |
| 引用类型 | 非 `null` 时必须是 `arbitrator` 块引用 | `qc arbitrator must reference an arbitrator block` |
| 协商禁用 | `qc.arbitrator != null` 且未显式写 `max_qc_negotiation_rounds` → 有效值为 `0`；显式写 `0` 允许；显式写 `> 0` 拒绝 | `qc max_qc_negotiation_rounds must be 0 or omitted when arbitrator is configured` |
| `criteria` 必填 | `qc.arbitrator != null` 时 `qc.criteria` 不能为空 | `qc arbitrator requires non-empty qc criteria` |
| 轮次下界 | `qc.max_qc_rounds >= arbitrator.trigger_after_round + 1` | `qc max_qc_rounds (%d) must be at least trigger_after_round + 1 (%d) when arbitrator is configured` |
| 三方异构 | 有效解析后的 `(harness_name, model)` 满足 `expert1 != qc`、`expert2 != qc`、`expert1 != expert2` | `qc arbitrator %q expert1 (%s, %s) must differ from qc (%s, %s)` / `expert2 ...` / `expert1 and expert2 must not use identical (harness, model)` |
| 禁止 `sandbox` | `arbitrator` 外层或 `expert1`/`expert2` 块内写 `sandbox` 一律拒绝 | `unsupported argument "sandbox" in arbitrator block` / `unsupported argument "sandbox" in expert1 block` |

> **有效 `(harness_name, model)` 解析规则**：`qc` 省略 `harness`/`model` 时继承所属 `worker` 的有效 `harness`/`model`；`expert1`/`expert2` 省略 `harness` 时继承模块唯一单例 `harness`。比较时均按最终解析出的 `(harness.Name, strings.TrimSpace(model))` 执行精确相等判断。

---

## 4. 容器与宿主并发执行架构

### 4.1 角色隔离目录（容器模式）

复用 `internal/sandbox/runtime.NodeContainerSpec` 既有的 `RoleMounts []BindMount` 机制，新增角色常量：
- `NodeExpert1Role = "expert1"`
- `NodeExpert2Role = "expert2"`

当节点配置了 `qc.arbitrator != null` 时，`startNodeContainerForEpoch` 额外准备并绑定挂载 `expert1` 与 `expert2` 的 5 类角色目录（不存在 `arbitrator` 时零新增挂载、零开销）：
- `/.sofa/harness/{expert1,expert2}`（只读 `:ro`）
- `/.sofa/skills/{expert1,expert2}`（只读 `:ro`）
- `/.sofa/tools/{expert1,expert2}`（只读 `:ro`）
- `/.sofa/session-store/{expert1,expert2}`（读写 `:rw`）
- `/.sofa/tool-ipc/{expert1,expert2}`（读写 `:rw`，`0711`）

### 4.2 非 Linux 并发插件端口映射（贯通容器、Sidecar 与 `exec_runner` 全链路）

- **Linux 宿主机**：`go-plugin` 走 `/.sofa/plugin` 挂载目录内的独立 Unix Socket 文件（每次会话随机命名），`expert1` 与 `expert2` 天然并发。
- **Windows / macOS 宿主机**：
  1. 扩展 `NodeContainerSpec.ExtraPluginPorts []int`（配置 `arbitrator` 时固定 `[19501, 19502]`），常规容器在 `podman.go`、开启 `container_nesting` 时在 `sidecar.go` 同步追加 `-p 127.0.0.1::19501 -p 127.0.0.1::19502`，并通过 `e.Port(ctx, name, port)` + `parseHostPort` 回填 `NodeContainerHandle.ExtraHostPluginPorts map[int]int`；
  2. 扩展 `ExecRunnerSpec.ContainerPluginPort int`（默认 `19500`），使 `buildContainerHandshakeEnv` 按角色注入 `PLUGIN_MIN_PORT`/`PLUGIN_MAX_PORT`（`19501` 或 `19502`），并同步更新 `PluginToHost`/`HostToPlugin` 的端口重写；
  3. 扩展 `NodeContainerTarget.Role(phase)` 正确识别 `"expert1"` / `"expert2"`，使 `ContainerSessionLauncher.Launch` 路由至对应 `/.sofa/harness/{expert1,expert2}` 与端口。

### 4.3 宿主模式（`runtime = "host"`）只读克隆隔离与并发屏障

- 宿主模式下，为 `expert1` 与 `expert2` 各自独立创建浅克隆 `<execRoot>/expert1-workspace-r<n>` 与 `<execRoot>/expert2-workspace-r<n>`（禁止共用 `qc-workspace-r%d`），沿用双重基线篡改检测；
- 容器模式下，`captureContainerQCGuard` / `verify` 与 `reapNodeContainerProcesses` 必须在双专家 `errgroup.Wait()` 并发屏障外侧统一执行一次，避免先退出的一方误杀兄弟专家进程或竞态修改 Git 索引；专家态检测到任何工作区写入**一律返回 error**（不降级为 warning）。

---

## 5. 专家协议工具与确定性分流引擎（`internal/session`）

### 5.1 工具契约：`sofa_arbitrator_submit_opinion`

专家会话的只读保证与 `RunQCPhase` 对齐（提示词只读契约 + 只读工作区隔离克隆 / 快照篡改校验失败报错，**不套用**仅用于 Work Gate 1 冻结的 `isReadOnlyBuiltInTool`），允许专家运行只读检查命令（如 `git diff`/`git log`）与已注册的只读自定义工具，且必须通过 `sofa_arbitrator_submit_opinion` 终止回合：

```go
type ArbitratorEvidence struct {
    File  string `json:"file"`
    Line  int    `json:"line"`
    Quote string `json:"quote,omitempty"`
}

type ArbitratorOpinion struct {
    ExpertRole      string               `json:"expert_role"` // "expert1" | "expert2"，由宿主强制覆写
    Verdict         string               `json:"verdict"`     // "overrule_qc" | "uphold_qc"
    FailedCriteria  []string             `json:"failed_criteria,omitempty"`
    Evidence        []ArbitratorEvidence `json:"evidence,omitempty"`
    RootCause       string               `json:"root_cause,omitempty"`
    RemediationPlan string               `json:"remediation_plan,omitempty"`
    Summary         string               `json:"summary"`
}
```

**工具输入强校验**：
1. `verdict` 仅允许 `"overrule_qc"` 或 `"uphold_qc"`；
2. `summary` 必须非空；
3. `verdict == "overrule_qc"` 时：`len(evidence) > 0`（每条 `file` 非空且 `line > 0`），且 `len(failed_criteria) == 0`；
4. `verdict == "uphold_qc"` 时：`len(failed_criteria) > 0`（每个键必须存在于 `qc.criteria` 中，归一化去重排序），且 `remediation_plan` 必须非空。

### 5.2 纯函数确定性分流：`EvaluateDuoReview`

```go
type ArbitrationAction string

const (
    ArbitrationActionProceedE3             ArbitrationAction = "proceed_e3"
    ArbitrationActionPassOverride          ArbitrationAction = "pass_override"
    ArbitrationActionConfirmOverrideHuman  ArbitrationAction = "confirm_override_human"
    ArbitrationActionEscalateSplitHuman    ArbitrationAction = "escalate_split_human"
)

type DuoReviewInput struct {
    GatekeepersPassed             bool
    RequireHumanConfirmOnOverride bool
    Expert1                       ArbitratorOpinion
    Expert2                       ArbitratorOpinion
}

type DuoReviewOutcome struct {
    Action      ArbitrationAction `json:"action"`
    Reason      string            `json:"reason"`
    SplitReason string            `json:"split_reason,omitempty"` // "verdict_conflict" | "criteria_mismatch"
}
```

**确定性路由规则**：
1. `GatekeepersPassed == false` → 返回错误（防御性不变量，调用方不应在硬门禁失败时调用）；
2. `Expert1.Verdict == "overrule_qc" && Expert2.Verdict == "overrule_qc"`：
   - `RequireHumanConfirmOnOverride == false` → `ArbitrationActionPassOverride`；
   - `RequireHumanConfirmOnOverride == true` → `ArbitrationActionConfirmOverrideHuman`；
3. `Expert1.Verdict == "uphold_qc" && Expert2.Verdict == "uphold_qc"`：
   - 对比去重升序归一化后的 `Expert1.FailedCriteria` 与 `Expert2.FailedCriteria`：
     - **完全一致** → `ArbitrationActionProceedE3`；
     - **不一致** → `ArbitrationActionEscalateSplitHuman`（`SplitReason = "criteria_mismatch"`）；
4. 其余情况（一挺一反） → `ArbitrationActionEscalateSplitHuman`（`SplitReason = "verdict_conflict"`）。

---

## 6. `WAITING_HUMAN` 决策卡片、恢复指令与无记忆新 QC

### 6.1 `NodeActor` 新增 `DecisionKindArbitration`

- `DecisionCard.Kind = "arbitration"`，`Category = "release-gate"`（复用既有宿主专属最高优分类），`Tags = ["qc", "duo-review"]`（符合 `DecisionTagPattern` 禁止下划线规则），随 `DecisionCard` 持久化 `Arbitration *ArbitrationDecisionContext`（含 `TriggerRound`、`RouteReason`、`SplitReason`、`FailedCriteria`、`QCSummary`、`Expert1`、`Expert2`、`IsOverrideConfirm`、`ResultJSON`）。
- 可选动作 ID（固定枚举，前后端共用）：
  - `approve_e2` — 「直接放行 `e2` 通关」
  - `adopt_expert1` — 「采纳 `expert1` 方案跑 `e3`」（仅在 `IsOverrideConfirm == false` 时出现）
  - `adopt_expert2` — 「采纳 `expert2` 方案跑 `e3`」（仅在 `IsOverrideConfirm == false` 时出现）
  - `clarify_and_rework` — 「补充人工澄清说明后重跑」（必填非空 `answer_text`）
- 挂起期间拦截看板自由发言（`EnqueueInterjection`）自动代答，强制经 `SubmitDecision` 解决；校验通过后在 `NodeState` 持久化 `PendingArbitrationDirective` 与 `ArbitrationCompleted = true` 并拉起新 epoch 透传至 `StartNodeReq`。

### 6.2 `WorkerRunner` 恢复路径与无记忆新 QC

| `ArbitrationResumeDirective.Action` | `WorkerRunner` 行为 | `e3` 无记忆新 QC 提示词 |
| :--- | :--- | :--- |
| `approve_e2` | **轻量直通发布模式**：在拉起容器之前短路，从 `e2` 暂停 checkpoint 恢复工作树并还原 `ResultJSON`，**跳过容器启动、Work 与 QC**，直接执行 Step 3（发布不可变 `artifacts` + 推送 `work_branch`）并收敛 `SUCCEEDED` | 不运行 QC |
| `adopt_expert1` / `adopt_expert2` | 剥离原 QC 的 `RepairHint`，注入选定专家的 `RemediationPlan`（及可选人类备注）启动 `e3` Work | 先 `QCLedger.SupersedeAllOpenIssues` 归档旧 Blocker，再建无记忆新 QC Session，并**显式写入人类已拍板采纳 `expert1`/`expert2` 的方案及方案正文，要求新 QC 严格按该方案验收** |
| `clarify_and_rework` | 剥离原 QC 的 `RepairHint`，注入人类澄清说明启动 `e3` Work | 先 `QCLedger.SupersedeAllOpenIssues` 归档旧 Blocker，再建无记忆新 QC Session，并**显式写入人类澄清说明，要求新 QC 严格按人类澄清标准验收** |

---

## 7. Web UI 干预面板（`web/`）

复用 `POST /api/v1/decisions/{id}/respond`（零新 HTTP 端点，负载为 `{ selected_option, answer_text }`）：
- 无极 DAG 画布（`DagCanvas.vue`）对 `WAITING_HUMAN` 节点在常规、Spotlight 与**搜索框非空**状态下均保持 100% 亮度常亮高亮提醒；
- `DecisionCardItem.vue`、`NodeInlinePanel.vue`（对 `arbitration` 卡片禁用 `useCustomAnswer`）与 `NodeInspectorDrawer.vue` 识别 `card.kind === 'arbitration'`，以结构化三栏/卡片展示原 QC 拒稿条款、`expert1` 与 `expert2` 诊断，并在底部提供一键按钮：
  - 「直接放行 `e2` 通关」（提交 `{ selected_option: "approve_e2" }`）
  - 「采纳 `expert1` 方案跑 `e3`」 / 「采纳 `expert2` 方案跑 `e3`」（提交对应 `selected_option`，可选 `answer_text`）
  - 「补充人工澄清说明后重跑」（展开必填文本框，提交 `{ selected_option: "clarify_and_rework", answer_text }`）。
