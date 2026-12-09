# 阶段十（Stage 10）开发总纲：QC 双专家异构会诊与分歧裁决协议（`arbitrator "duo_review"`）

> **面向下游开发与 QC Agent 的强制阅读说明（NON-NEGOTIABLE）**：
> - 阶段十围绕 [Issue #35](https://github.com/lonegunmanb/sofa/issues/35) 交付 **顶层可插拔仲裁器块 `arbitrator "<type>" "<name>"`** 及首个内置协议 **`duo_review`**（双专家独立只读会诊 + 确定性三方分歧分流 + 无记忆新 QC 验收 + `WAITING_HUMAN` 人工拍板与直通发布），并在 `qc` 块中以可选属性 `arbitrator = arbitrator.duo_review.<name>`（默认值 `null`）挂载。
> - **100% 向后兼容红线**：当 `qc.arbitrator` 省略或为 `null` 时，所有既有 `worker` / `dynamic_worker` / `serialized_worker` 的 QC、协商、返工与 `fallback` 行为**必须与当前版本逐字节一致，零行为变化**。
> - 在为任一切片执行 `/speckit-specify`、`/speckit-plan`、`/speckit-tasks` 或编写任何生产/测试代码之前，下游 Agent **必须逐字通读**本总纲、上位架构设计真源 [qc-duo-review-arbitration-design.md](./qc-duo-review-arbitration-design.md) 以及对应编号的保姆级分片蓝图（`152`–`159`），**严禁自由发挥、跳步合并切片或自创字段/报错文案**。
> - **跨模块隔离与存量保护红线（违反任意一条立即阻断提交）**：
>   1. **零新增 Actor、零调度器改动、Actor 改动严格收敛到声明式白名单**：不新增任何 Dapr Actor；严禁修改 `MergeActor`、`ProcessRegistryActor`、`MCPEventJournalActor` 与 `internal/third_party/wontonsched`；对 `RunActor`（仅 `run_actor.go` 非执行态声明式资源白名单登记 `"arbitrator"`，与 `"action"`/`"trap"` 同级）与 `ConfigActor`（仅 `plan_refs.go` 零信任引用收集扫描 `qc.arbitrator` / `qc.arbitrator_config` 以提取异构专家凭据）**仅允许上述白名单级最小改动**，严禁修改其调度/编排状态机；所有双专家只读会诊均在当前 `WorkerRunner` 所属宿主机/Sandbox 内并发执行，状态机挂起与人工恢复复用既有 `NodeActor` 的 `WAITING_HUMAN` + `DecisionCard` + `POST /api/v1/decisions/{id}/respond` 链路；
>   2. **严禁重造 `golden` 原生能力**：`arbitrator` 块注册、解码、`for_each`、`depends_on`、`precondition`、`variable`/`locals` 全部委托 `github.com/lonegunmanb/golden`；
>   3. **单切片严格按序交付**：必须按 `152 → 153 → 154 → 155 → 156 → 157 → 158 → 159` 拓扑顺序逐片实现、跑通 `gofmt` + `go vet ./...` + `go test ./... -count=1`（前端切片附加 Vitest），每完成一片立即独立 `git commit` & `git push`。

---

## 1. 冻结的核心架构契约（10 条）

1. **三段地址顶层块 `arbitrator "<type>" "<name>"`（`AddressLength() == 3`）**：
   - 与 `action "<type>" "<name>"`、`trap "<type>" "<name>"` 完全同构，平铺语法（无嵌套 `config {}` 块，禁止 `enabled` 属性），当前注册类型仅 **`duo_review`**（未注册类型报 `unregistered arbitrator: <type>`）。
   - `arbitrator "duo_review" "<name>"` **必须且只能**声明两个无标签嵌套块 **`expert1 {}`** 与 **`expert2 {}`**，以及三个可选顶层属性：`trigger_after_round`（正整数，默认 `2`）、`fresh_qc_after_arbitration`（布尔，默认 `true`）、`require_human_confirm_on_override`（布尔，默认 `false`）。
   - `expert1` / `expert2` 仅允许只读诊断所需的会话配置子集（`harness`、`model_provider`、`model`、`profile`、`reasoning_effort`、`permission`、`tool_ids`、`tool_call_quota`、`allowed_tools`、`disallowed_tools`、`skill_directories`、`skills`、`disabled_skills`、`retry`），**严格禁止声明 `sandbox`**（固定继承宿主 `worker` 的 `sandbox`）。
2. **`qc.arbitrator` 绑定与 Plan 期硬校验**：
   - `worker { qc { ... } }` 以及 `dynamic_worker` / `serialized_worker` 元素对象式 `qc = { ... }` 新增可选属性 `arbitrator`（默认 `null`），非 `null` 时必须引用 `arbitrator.<type>.<name>` 块。
   - **强制禁用 Worker ↔ QC 商议**：声明 `qc.arbitrator != null` 时，省略 `max_qc_negotiation_rounds` 自动视为 `0`；显式写 `max_qc_negotiation_rounds = 0` 允许通过；显式写 `max_qc_negotiation_rounds > 0` 在 **Plan 期直接报错拒绝**。
   - **前提条件校验**：声明 `qc.arbitrator != null` 时，要求 `qc.criteria` 非空（纯硬门禁不存在 AI 误判裁决）且 `qc.max_qc_rounds >= arbitrator.trigger_after_round + 1`。
   - **三方异构硬校验**：`qc`、`expert1`、`expert2` 三者有效解析出的 `(harness_name, model)` 二元组必须**两两互不相同**（`expert1 != qc`、`expert2 != qc`、`expert1 != expert2`），否则 Plan 期报错。
3. **硬门禁高于一切 AI 意见**：
   - `gatekeeper` 退出码与干净工作树检查拥有最高否决权；仅当硬门禁全绿且 LLM QC 连续第 `trigger_after_round` 轮返回 `revise` 时才触发 `duo_review`；若硬门禁未通过，任何专家均不得判定代码已达标，状态机直接按既定硬门禁返工/失败路径处理。
4. **QC「判错」与「怎么改」物理结构解耦**：
   - 直接复用 `internal/session.QCIssue` 既有字段边界：未达标判定由 `(Criterion, Code, Message, Path, Evidence)` 承载，修改建议由独立字段 `RepairHint` 承载；进入仲裁驱动的 `e3` 时，引擎**物理剥离**全部 `RepairHint`，只保留未达标条款清单并注入仲裁修复指令。
5. **同容器 / 同宿主只读并发会诊与双端端口隔离**：
   - `NodeContainerSpec` 扩展 `NodeExpert1Role = "expert1"` 与 `NodeExpert2Role = "expert2"` 角色目录挂载（`HarnessDir`、`SessionStoreDir`、`ToolsDir`、`SkillsDir`、`ToolIPCDir`）；
   - Linux 下 `go-plugin` 复用 `/.sofa/plugin` Unix Socket 天然并发；非 Linux（Windows/macOS）容器（含 `container_nesting` 的 `sidecar.go`）额外映射 `19501`（`expert1`）与 `19502`（`expert2`）两个插件端口，并通过 `ExecRunnerSpec.ContainerPluginPort` 贯通容器内 `PLUGIN_MIN_PORT`/`PLUGIN_MAX_PORT`、`PluginToHost`/`HostToPlugin` 与 `NodeContainerTarget.Role(phase)`，实现全平台真并发；
   - 并发进程收割（`reapNodeContainerProcesses`）与容器态篡改守卫必须在双专家 `errgroup.Wait()` 屏障外侧统一执行一次，且专家态检测到写入一律返回 error（绝不降级为 warning）；宿主模式（`runtime = "host"`）为 `expert1`、`expert2` 各自建立独立只读 git 浅克隆（`expert1-workspace-r<n>` / `expert2-workspace-r<n>`）并沿用双重基线篡改检测。
6. **专家结构化结论工具 `sofa_arbitrator_submit_opinion`**：
   - 每个专家在只读会话内独立审查 **Spec（`prompt` + `criteria`）+ `e2` 工作树 + 最近一次 Gatekeeper 真实输出 + 原 QC 拒稿账本**，禁止修改任何文件、禁止跨专家对话，必须调用 `sofa_arbitrator_submit_opinion` 提交结构化结论：
     - `verdict`: `"overrule_qc"` | `"uphold_qc"`
     - `failed_criteria`: `[]string`（`uphold_qc` 时必填非空，且全部键必须属于 `qc.criteria`；`overrule_qc` 时必须为空）
     - `evidence`: `[]ArbitratorEvidence{file, line, quote}`（`overrule_qc` 时必填非空且 `line > 0`）
     - `root_cause`: `string`
     - `remediation_plan`: `string`（`uphold_qc` 时必填非空）
     - `summary`: `string`（必填非空）
7. **确定性三方分歧分流表（选项 2：零额外 LLM 调用）**：
   - **场景 2（2:1 推翻 QC 放行）**：硬门禁全绿，且 `expert1.verdict == "overrule_qc"` 与 `expert2.verdict == "overrule_qc"` → 若 `require_human_confirm_on_override == false`，直接判定 `e2` 通过并发布 `SUCCEEDED`；若 `true`，挂起 `WAITING_HUMAN`（提供「确认放行 `e2`」与「补充人工说明跑 `e3`」）。
   - **场景 1（一致确认有问题，进入 `e3`）**：`expert1.verdict == "uphold_qc"` 与 `expert2.verdict == "uphold_qc"`，**且**两者归一化后的 `failed_criteria` 集合**完全一致** → 物理剥离原 QC 的 `RepairHint`，保留未达标条款清单并并列注入 `expert1` 与 `expert2` 的修复方案启动 `e3`。
   - **场景 3（意见分裂，熔断喊人）**：以下任一情况立即挂起 `WAITING_HUMAN` 停止烧 Token：
     1. 一挺一反（`expert1.verdict != expert2.verdict`）；
     2. 两人均 `uphold_qc`，但归一化后的 `failed_criteria` 集合**不一致**（连哪条 Spec 没达标都未对齐）。
8. **无记忆新 QC + `QCLedger` 未决项归档 + 人类拍板方案同步告知**：
   - 凡经仲裁（场景 1 自动进入，或场景 3 人类选择采纳某专家/补充澄清）进入 `e3` 并在 `fresh_qc_after_arbitration == true` 时，启动新 QC 前**必须先调用 `QCLedger.SupersedeAllOpenIssues("superseded_by_arbitration", qcRound)` 并持久化快照**（解除旧 Blocker 对 `sofa_qc_submit_verdict(decision="pass")` 的死锁阻塞），随后启动**全新无状态 QC Session**（清空 `SessionID`，不继承 `e1`/`e2` 对话记忆），仅喂入 **Spec + 最近一次 Gatekeeper 通过态摘要 + `BaseSHA..HEAD` 最终 Git Diff（带字节上限截断）**；
   - **关键约束**：若 `e3` 由人类拍板触发（采纳 `expert1`、采纳 `expert2` 或补充人工澄清说明），必须把**人类最终拍板的方案/澄清内容明确写入无记忆新 QC 的提示词**，要求新 QC **严格按照人类选定的方案验收**，防止新 QC 反向否决人类决议。
9. **单次仲裁上限 + `approve_e2` 轻量直通发布模式**：
   - `NodeState` 独立持久化 `ArbitrationCompleted bool`（仅在 `ResetForRerun`/`AdvanceForRework` 时清零）与 `PendingArbitrationDirective`（在收到新 `WAITING_HUMAN` 或终态时立即清零，崩溃重试时保留），确保即便 `e3` 途中再次人工暂停也不重放旧指令、不二次触发专家；若 `e3` 仍被无记忆新 QC 打回并耗尽 `max_qc_rounds`，直接走既有 `fallback(on = ["qc_exhausted"])` 或 `FAILED`。
   - 人类在 `WAITING_HUMAN` 选择 **「直接放行 `e2` 通关」**（`approve_e2`）后，节点唤醒在**拉起容器前**短路进入**轻量直通发布模式**：从 `e2` 暂停 checkpoint 恢复工作树、还原持久化的 `e2` `ResultJSON`，**跳过容器启动、Work 与 QC 会话**，直接完成 `artifact` 发布与 `work_branch` 推送并收敛为 `SUCCEEDED`。
10. **复用既有 Decision API（`answer_text` + `release-gate`）与 Web UI 干预面板**：
    - `NodeActor` 新增 `DecisionKindArbitration`（`Category = "release-gate"`，`Tags = ["qc", "duo-review"]`），拦截看板自由发言自动代答，完全复用既有 `POST /api/v1/decisions/{id}/respond` 的 `selected_option` + `answer_text` 契约（零自创字段）；
    - Vue 3 `DecisionCardItem.vue`、`NodeInlinePanel.vue`（禁用 `useCustomAnswer`）与 `NodeInspectorDrawer.vue` 原地展示三方分歧摘要及一键拍板按钮，且 `DagCanvas.vue` 对 `WAITING_HUMAN` 节点在常规、Spotlight 与**搜索框非空**状态下均保持 100% 亮度常亮提醒。

---

## 2. 保姆级微切片开发顺序与索引（`152`–`159`，共 8 个独立闭环切片）

> **执行铁律**：每个切片均严格控制在单子系统内、文件数 `<= 10`、零跨层耦合，专为中等能力执行 Agent 设计。必须按编号顺序逐片开发、TDD 红绿重构、跑通本片与全仓回归测试后**独立 `git commit` & `git push`**。

| 切片编号 | 蓝图文档 | 核心交付范围（严格单领域闭环） | 前置依赖 |
| :---: | :--- | :--- | :---: |
| **`152`** | [152-arbitrator-duo-review-root-block-and-schema.md](./152-arbitrator-duo-review-root-block-and-schema.md) | 新增 `internal/arbitrator/spec`：`arbitrator "duo_review" "<name>"` 顶层块、`expert1`/`expert2` 校验（禁 `sandbox`）、Root 单例解析、`RegisterBlocks()` 与 `.sofaplan` 节点导出 | 无 |
| **`153`** | [153-qc-arbitrator-binding-validation-and-diverge.md](./153-qc-arbitrator-binding-validation-and-diverge.md) | `qc.arbitrator` 属性（`worker` / `dynamic_worker` / `serialized_worker`）、Plan 期跨块校验（禁协商、`criteria` 非空、`max_qc_rounds >= trigger+1`、三方 `(harness, model)` 两两不同）、`.sofaplan`、`applyeval` 与 `diverge` 导出 | `152` |
| **`154`** | [154-arbitration-protocol-tool-and-routing-engine.md](./154-arbitration-protocol-tool-and-routing-engine.md) | `internal/session` 纯领域层：`sofa_arbitrator_submit_opinion` 工具与输入校验、确定性三方分流函数 `EvaluateDuoReview`（硬门禁否决 + 场景 1/2/3 + 条款集合对齐）、剥离 `RepairHint` 提示词与无记忆新 QC（含人类拍板告知）提示词构造 | 无 |
| **`155`** | [155-sandbox-multi-role-mounts-and-concurrent-ports.md](./155-sandbox-multi-role-mounts-and-concurrent-ports.md) | `internal/sandbox/runtime` + `node_container.go`：`NodeExpert1Role`/`NodeExpert2Role` 角色目录挂载、非 Linux 容器并发插件端口 `19501`/`19502` 映射与 `startNodeContainerForEpoch` 接线 | `152` |
| **`156`** | [156-worker-runner-duo-review-execution-and-fresh-qc.md](./156-worker-runner-duo-review-execution-and-fresh-qc.md) | `internal/worker/runner`：`qc.arbitrator != null` 强制禁协商、第 `trigger_after_round` 轮并发拉起 `expert1`/`expert2` 只读会话（容器+宿主双模篡改防护）、场景 1 自动剥建议进 `e3` + 无记忆新 QC、场景 2 直通放行（或高危转人工）、场景 3 写暂停 checkpoint 并返回 `StatusWaitingHuman` | `153`, `154`, `155` |
| **`157`** | [157-node-actor-arbitration-decision-and-resume-directive.md](./157-node-actor-arbitration-decision-and-resume-directive.md) | `internal/actor/node` + `daemon` + `runner/types.go`：`DecisionKindArbitration`、`ArbitrationDecisionContext`、`SubmitDecision` 选项校验（`approve_e2`/`adopt_expert1`/`adopt_expert2`/`clarify_and_rework`）、`NodeState` 持久化 `ArbitrationResumeDirective` 及唤醒时透传至 `StartNodeReq` | `154`, `156` |
| **`158`** | [158-worker-runner-arbitration-resume-and-fast-publish.md](./158-worker-runner-arbitration-resume-and-fast-publish.md) | `internal/worker/runner` 恢复执行：`approve_e2` 跳过 Work/QC 直通发布（artifacts + `work_branch`）、`adopt_expert1`/`adopt_expert2`/`clarify_and_rework` 注入 `e3` Work **并同步告知无记忆新 QC 按人类方案验收**、单次仲裁上限防重入验证 | `156`, `157` |
| **`159`** | [159-webui-arbitration-decision-card-and-canvas-alert.md](./159-webui-arbitration-decision-card-and-canvas-alert.md) | `web/` 前端：`DecisionCardItem.vue` 与 `NodeInspectorDrawer.vue` 渲染 `arbitration` 三方分歧摘要、三选一拍板交互（复用 `POST /api/v1/decisions/{id}/respond`）、无极画布 `WAITING_HUMAN` 100% 亮度常亮提醒与 Vitest 全量单测 | `157` |
