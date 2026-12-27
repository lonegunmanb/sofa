# 分片 297b：`nib` WebUI `TaskInspectorDrawer`（阶段时间线、Schema/Payload、分阶段日志、决策表单与 `Interact` 流式面板）

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§5.1–§5.3、§7）与前置分片 [285c-nib-server-and-client-streaming-interact-api.md](./285c-nib-server-and-client-streaming-interact-api.md)、[289a-task-actor-readiness-and-worker-loss-tla.md](./289a-task-actor-readiness-and-worker-loss-tla.md)、[291b-workers-ws-and-task-events-isolation.md](./291b-workers-ws-and-task-events-isolation.md)、[294b-runs-api-hybrid-topology-and-client.md](./294b-runs-api-hybrid-topology-and-client.md)、[295a-schema-dtos-and-schema-store.md](./295a-schema-dtos-and-schema-store.md)、[295c-task-stage-read-aggregator.md](./295c-task-stage-read-aggregator.md)、[296a-nib-webui-embed-mount-and-spa-scaffold.md](./296a-nib-webui-embed-mount-and-spa-scaffold.md)、[296b-nib-webui-runs-catalog-and-workers-views.md](./296b-nib-webui-runs-catalog-and-workers-views.md)、[297a-nib-webui-run-detail-and-dag-canvas.md](./297a-nib-webui-run-detail-and-dag-canvas.md)。
> **所属阶段**：Stage 17 Track D（统一 `nib` WebUI 第 4 片：领域无关 `TaskInspectorDrawer` 侧边检视抽屉，含阶段时间线、Schema/Payload 检视、按 `stage_id` 过滤的实时脱敏日志、Checkpoint 历史、按 `TaskCapabilities` 门控的 Pause/Resume/Cancel、通用 Decision 表单与 `Interact` SSE 流式提问面板）
> **前置依赖**：`285c`、`289a`、`291b`、`294b`、`295a`、`295c`、`296a`、`296b`、`297a`。
> **工作量预算**：`C=5 (taskLogs 有状态环形缓冲+TaskLogPanel Subscribe-Before-Snapshot 实时日志 / TaskInteractPanel SSE 流式交互 / TaskInspectorDrawer 只读五页签与脱敏元数据 / TaskInspectorDrawer 能力门控控制与通用决策提交 / RunDetailView 抽屉集成), B=1 (纯前端 nib/web/src 消费 296a/296b/297a 冻结契约，零 Go 变动), L=0 (仅修改 297a 新建的 RunDetailView.vue 与 RunDetailView.spec.ts < 500 LOC), S=3 (SecretRef/ArtifactRef.grant_token 零明文泄露、DECISION_ANSWERED 免死锁 Resume 与 control_version 自愈、跨淘汰阶段归因与 Subscribe-Before-Snapshot、全维度切换/卸载状态复位与 AbortController 释放), G=0 => SWU=9`（上限 `<=12`；单文件行子能力 `<=2`；禁止通配符）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **实现有状态日志阶段归因容器与 `Subscribe-Before-Snapshot` 实时日志面板（新建 `nib/web/src/lib/taskLogs.ts`、`taskLogs.spec.ts`、`nib/web/src/components/TaskLogPanel.vue`、`TaskLogPanel.spec.ts`）**：
     - **`taskLogs.ts`**：
       - 导出常量 `MAX_LOG_ENTRIES = 2000` 及类型：
         ```ts
         export interface AttributedTaskEvent {
           event: TaskEvent
           stageId: string
           formattedPayload: string
         }

         export interface TaskLogState {
           entries: AttributedTaskEvent[]
           activeStages: Record<string, string> // key: `${generation}:${attempt}` -> active stage_id
           evicted: boolean
         }
         ```
       - 导出 `createTaskLogState(): TaskLogState`、`mergeTaskEvents(state: TaskLogState, incoming: readonly TaskEvent[], maxEntries = MAX_LOG_ENTRIES): TaskLogState` 与 `formatEventPayload(payload: unknown): string`（安全将对象/字符串/空值格式化为纯文本，绝不抛错、绝不输出 HTML）；
       - 按 `event.event_id` 去重（若 `event_id` 为空退化为 `${generation}:${attempt}:${type}:${created_at}:${formattedPayload}`），超出 `maxEntries` 淘汰最旧条目并置 `evicted = true`；
       - **跨淘汰不丢失的三步确定性阶段归因**：
         1. 若 `ev.type === 'nib.task.stage'`：安全解析 `ev.payload`（兼容对象或 JSON 字符串）取得非空 `stage_id` 作为本条归属；记 `key = "${ev.generation}:${ev.attempt ?? 0}"`：当 `status === 'RUNNING'` 时写入 `activeStages[key] = stage_id`，当 `status !== 'RUNNING'` 且 `activeStages[key] === stage_id` 时清除 `delete activeStages[key]`；
         2. 否则若 `ev.payload` 解析为对象且含非空字符串 `stage_id`：直接使用该 `stage_id`；
         3. 否则继承 `activeStages[key] ?? ''`（**因为 `activeStages` 独立持久化在 `TaskLogState` 中，即使原始 `nib.task.stage` 行超过 `2000` 条被环形缓冲淘汰，后续日志仍能准确归属当前阶段**）；
     - **`TaskLogPanel.vue`**：
       - **受控双向 `stageFilter` 契约**（彻底杜绝与父抽屉时间线跳转失步）：
         - Props：`{ taskId: string; generation?: number; stages?: readonly StageDefinition[]; stageFilter?: string; authVersion: number }`；
         - Emits：`{ 'update:stageFilter': [stageId: string] }`；
       - **`Subscribe-Before-Snapshot` 无丢帧加载与增量合并**：
         - 先连接 `connectEventStream({ topics: ['nib.task.logs'] })` 并将首次 HTTP 快照返回前到达的匹配帧暂存于 `pendingLive: TaskEvent[]`；
         - 同时发起 `listTaskEvents(taskId, { generation, tail_lines: 500 })`（`fetchSeq` + `disposed` 守卫，`Array.isArray(resp.events)` 规范化）；快照成功后先以 `resp.events` 再以 `pendingLive` 按序调用 `mergeTaskEvents` 并切换至实时直入模式；
         - 收到 WS 帧时仅受理 `ev.topic === 'nib.task.logs'`，安全兼容对象与 JSON 字符串形式的 `ev.payload`（非法帧静默丢弃不抛错），匹配 `parsed.task_id === props.taskId`（当 `props.generation && props.generation > 0` 时额外要求 `parsed.generation === props.generation`）；
         - 遇到 `401`/`403`/`404` 立即重置为 `createTaskLogState()`、**断开 WS 并忽略后续帧**，展示明确错误；服务端 `truncated === true` 或 `state.evicted === true` 时显示轻量截断提示；
       - 顶部渲染阶段筛选胶囊（`All` + `props.stages` + 日志动态 `stage_id`，点击发射 `update:stageFilter`）与关键字搜索框；`props.taskId`/`props.generation`/`props.authVersion` 变化时重置状态与 WS，`onUnmounted` 置 `disposed = true` 并关闭 WS。
  2. **实现 `Interact` SSE 流式提问面板（新建 `nib/web/src/components/TaskInteractPanel.vue` + `TaskInteractPanel.spec.ts`）**：
     - Props：`{ taskId: string; generation?: number; status: string; enabled: boolean; authVersion: number }`；
     - 仅在 `enabled === true`（`capabilities.live_query === true`）时展示；当 `status !== 'RUNNING'` 或 `streaming === true` 时禁用 `Send`（防止并发流相互覆盖 `abortController`），非 `RUNNING` 时显示清晰状态提示；
     - 表单字段：`method`（默认 `'ask'`，提交前非空去空白校验）、可选 `channel`（空白时省略 `undefined`）、`payload` 模式切换（`Text` 模式非空时封装 `{ prompt: text }`，**空白时省略 `payload: undefined`** 兼容 `get`/`reset` 等无参交互；`Raw JSON` 模式非空时经 `JSON.parse` 校验，空白同样省略 `undefined`），以及流中 `Abort` 按钮；
     - 调用 `296a` 的 **`streamInteractTask(taskId, { generation, method, channel, payload }, { onEvent }, controller.signal)`**：
       - 逐帧追加 `InteractEvent` 至有界对话记录（`MAX_INTERACT_TURNS = 50`、`MAX_EVENTS_PER_TURN = 500`）；
       - 妥善呈现 `285c` 流中合成终端错误帧（`event_type === 'failed' && terminal === true`，显示 `error_code`/`error_message`）、HTTP `ApiError`（`403 FORBIDDEN_ROLE`、`403 FORBIDDEN_NAMESPACE`、`409 TASK_NOT_RUNNING`、`409 INTERACT_BUSY`、`422 UNSUPPORTED_CAPABILITY`、`503 WORKER_UNAVAILABLE`、`504`）；用户主动中止触发 `AbortError` 时将当前回合标记为 `Aborted` 而非报错；
       - **`props.taskId` 或 `props.authVersion` 变化时**：立即 `abortController.abort()`、**清空 `turns = []` 与 `error = null`**（杜绝跨任务/跨租户对话残留）；`onUnmounted` 置 `disposed = true` 并中止在途请求。
  3. **实现领域无关五页签 `TaskInspectorDrawer` 并接入 `RunDetailView`（新建 `nib/web/src/components/TaskInspectorDrawer.vue`、`TaskInspectorDrawer.spec.ts` + 修改 `nib/web/src/views/RunDetailView.vue`、`RunDetailView.spec.ts`）**：
     - **`TaskInspectorDrawer.vue`**：
       - Props：`{ runId: string; taskId: string; node?: TopologyNode; runService?: string; catalogIndex?: ReadonlyMap<string, ExecutorSchema>; authVersion: number }`；
       - Emits：`{ close: []; mutated: [] }`；
       - **全维度响应式状态复位与生命周期守卫**：
         - `props.taskId` 变更：递增 `fetchSeq` 并**完整复位** `taskDetail = null`、`decisions = []`、`actionError = null`、`decisionError = null`、`confirmingCancel = false`、`selectedStageFilter = ''`、`activeTab = 'overview'` 与草稿输入（杜绝任务 A 的取消确认态/决策/筛选泄漏至任务 B）；
         - `props.authVersion` 变更：递增 `fetchSeq`、清除 `decisions = []` 与错误态并重拉 `getTask`（遇 `401`/`403`/`404` 立即清空 `taskDetail = null` 与 `decisions = []`）；
         - **`props.node?.planned` 从 `true -> false` 跃迁**（规划节点被提交并经 WS 拓扑刷新转实态）：立即触发 `getTask(taskId)` 加载真实任务数据，绝不滞留 `PLANNED` 占位态；
         - **不可用页签自动回落**：每次任务/Schema 更新后，若当前 `activeTab` 不再被允许（如 `planned === true`、`interact` 失去 `live_query === true`、`checkpoints` 被隐藏），自动回落至 `'overview'`；
       - **规划态与 Schema 解析**：
         - 当 `node?.planned === true` 时跳过 `getTask`/`listDecisions`/`listTaskEvents` RPC，渲染 `PLANNED` 概览与匹配的 `<JsonSchemaViewer>` 并禁用运行时页签；
         - 其余情况拉取 `getTask(taskId)`（`fetchSeq` + `disposed` 守卫）；调用 `297a` 的 `resolveNodeSchema`（若 `props.node` 缺省但已拉到 `taskDetail`，按 `taskDetail.spec.executor`/`task_kind` 与 `props.runService` 构造最小节点查找，确保 `nib/*` 内置回退生效）；
       - **防死锁能力门控控制按钮与变更安全**：
         - `Pause`（当 `caps?.pause !== false` 且 `status ∈ {'QUEUED','CLAIMING','LAUNCHING','RUNNING'}`）：调 `pauseTask(taskId, { generation: detail.generation, control_version: (detail.control_version ?? 0) + 1, reason })`；
         - **`Resume`（绝不死锁 `DECISION_ANSWERED`）**：可见条件为 **`detail.status === 'DECISION_ANSWERED' || (detail.status === 'PAUSED' && caps?.pause !== false)`**（即使 Schema 声明 `pause: false, decision: true`，任务在 `DECISION_ANSWERED` 态仍必须允许 Resume 恢复）；与 `nib/server/handlers.go:274-278` `RequiresDecisionIDForResume` 1:1 对齐：当 `detail.status === 'DECISION_ANSWERED' || (!!detail.pending_decision_id && detail.decision_answer != null)` 时自动透传 `decision_id: detail.pending_decision_id`；
         - `Cancel`（非终态 `status ∉ {'SUCCEEDED','FAILED','CANCELED'}`，二次行内确认防误触）：调 `cancelTask(taskId, { generation: detail.generation, control_version: (detail.control_version ?? 0) + 1, reason })`；
         - 共享在途锁 `mutatingAction` 防重复提交；映射 `403 FORBIDDEN_ROLE` 与 `409 CONTROL_VERSION_STALE`/`CONTROL_REJECTED`/`RESUME_REJECTED`/`DECISION_ID_MISMATCH`（`409` 立即重拉 `getTask` 自愈版本号）；成功后重拉 `getTask` 并发射 `emit('mutated')`；
       - **五页签结构（全部纯文本安全渲染、零 `v-html`、零 Secret/Token 明文暴露）**：
         1. **`Overview & Stages`**：状态、`generation`/`attempt`/`process_id`/`lease_id`、`ready` + `readiness_message`、`last_attempt_reason`、`terminal`（`termination_reason`/`error_message`/`outcome_digest` 与仅含安全元信息的 `artifact_refs`）、按字典序展示的 `status_annotations`；完整 **Stage Timeline**（取 `parseStageSnapshot(props.node?.stage_snapshot)` 的全部有序 `(stage_id, iteration)` 条目，展示 Schema `StageDefinition.label` + `safeHexColor` 色点、`status`、`summary`、`started_at`/`finished_at` 与 `metrics`；点击任意阶段设 `selectedStageFilter = entry.stage_id` 并切至 `Logs` 页签）；
            - **通用 Pending Decision 表单**（当 `detail.status === 'WAITING_HUMAN' || !!detail.pending_decision_id || caps?.decision === true` 时调 `listDecisions({ task_id: taskId, status: 'PENDING' })`，受 `fetchSeq` + `disposed` 守卫、`Array.isArray(resp.decisions)` 规范化、过滤 `!d.generation || d.generation === detail.generation` 且置顶 `d.id === detail.pending_decision_id`；`listDecisions` 失败如 `503 DECISION_STORE_UNAVAILABLE` 仅在决策区展示非致命提示，**绝不清空 `taskDetail`**）：
              - 展示 `decision.id`、`decision.prompt`、`decision.metadata`（安全 JSON 预览）；
              - **防双重编码答复提交**：`AnswerDecisionRequest.answer` 作为未编码 JS 值（`unknown`）交由 `client.ts` 单次 `JSON.stringify`——`Plain Text` 模式校验非空后**直接传入原始字符串**（严禁先 `JSON.stringify` 导致双引号转义）；`Raw JSON` 模式校验非空并经 `JSON.parse(raw)` 解析后传入结果值；提交 `answerDecision(decision.id, { task_id: taskId, generation: detail.generation, answer })`，映射 `400 INVALID_ANSWER` / `403 FORBIDDEN_ROLE` / `403 FORBIDDEN_NAMESPACE` / `409 DECISION_CONFLICT` / `409 DECISION_ALREADY_ANSWERED` / `409 DECISION_REJECTED`（`409` 重拉任务与决策列表），成功后重拉并发射 `emit('mutated')`；
         2. **`Schema & Payload`（严格 Secret / GrantToken 零明文泄露）**：
            - 复用 `296b` 的 `<JsonSchemaViewer :schema="taskKind?.payload_schema" />` + `spec.payload` 安全检视器（兼容 JSON 对象、合法 JSON 字符串与不透明文本）；
            - 只读展示 `spec.resources`、`spec.depends_on`；
            - **`spec.secret_refs`**（1:1 对齐 `nib/model/task.go:53-79`）：仅渲染 **`name`、`source`、`scope`** 三个真实字段（无不存在的 `env_var` 字段，绝无 Secret 值）；
            - **`spec.inputs` 与 `terminal.artifact_refs`**：**仅白名单渲染安全元信息 `name`、`type`、`rel_path`、`blob_key`、`digest`、`size_bytes`；当 `grant_token` 非空时仅显示布尔徽章 `Cross-NS Grant: attached`，严禁将原始 `grant_token` Bearer 能力令牌明文渲染到 DOM**；
         3. **`Logs`**：挂载 `<TaskLogPanel v-model:stage-filter="selectedStageFilter" ... />`；
         4. **`Checkpoints`**（当 `caps?.checkpoint !== false || (detail?.checkpoint_seq ?? 0) > 0 || (detail?.checkpoint_history?.length ?? 0) > 0` 时显示）：展示 `checkpoint_seq`、`checkpoint_digest`、`checkpoint_blob_key` 与 `Array.isArray` 规范化后的 `checkpoint_history[]`（`CheckpointRef`: `seq`/`generation`/`attempt`/`blob_key`/`outcome_digest`/`saved_at`）；
         5. **`Interact`**（严格仅当 `caps?.live_query === true` 时显示）：挂载 `<TaskInteractPanel>`；
     - **`RunDetailView.vue` 与 `RunDetailView.spec.ts` 接线**：
       - 将 `297a` 的 `data-testid="task-inspector-placeholder"` 替换为 `<TaskInspectorDrawer :run-id="props.runId" :task-id="selectedTaskId" :node="selectedNode" :run-service="topology?.run.service" :catalog-index="catalogIndex" :auth-version="props.authVersion" @close="handleCloseDrawer" @mutated="handleTaskMutated" />`（`@mutated` 立即刷新拓扑）；同步更新 `RunDetailView.spec.ts`（为既有 `?task=` 测试补充 `getTask` mock 或抽屉 stub，并断言关闭清理 `?task=` 及 `@mutated` 触发拓扑刷新）。
- **严禁触碰的禁区**：
  - 严禁修改任何 Go 源码或后端 REST/SSE/WS 协议；
  - 严禁在决策表单、阶段时间线或交互面板中硬编码 `sofa`/`r42`/`nerv` 专属字段（如 `qc`、`approve_e2`、`arbitration`、`hcl`、`sidecar-ask`）；
  - 严禁在 DOM 中渲染原始 `ArtifactRef.grant_token` 或任何 Secret 明文值，严禁使用 `v-html`；
  - 严禁遗留未中止的 `AbortController`、未释放的定时器或未关闭的 WebSocket 连接。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/web/src/lib/taskLogs.ts` | 有状态去重环形缓冲（`TaskLogState`/`activeStages`/`2000` 条跨淘汰不丢失阶段归因）与安全载荷格式化 |
| Create | `nib/web/src/lib/taskLogs.spec.ts` | 覆盖 `event_id` 去重、超 `2000` 条淘汰后仍保持活跃 `stage_id` 归因、阶段完成清空活跃态与显式 `payload.stage_id` 优先 |
| Create | `nib/web/src/components/TaskLogPanel.vue` | 受控双向 `v-model:stageFilter` 与 `Subscribe-Before-Snapshot` 实时分阶段日志面板（`401`/`403`/`404` 清空断连与卸载清理） |
| Create | `nib/web/src/components/TaskLogPanel.spec.ts` | 覆盖快照与在途 WS 合并零丢帧、外任务忽略、双向阶段筛选、截断提示、`403` 清空断连与卸载清理 |
| Create | `nib/web/src/components/TaskInteractPanel.vue` | `streamInteractTask` SSE 流式提问面板（空白载荷/channel 省略、在途发送锁、`Abort`、流中错误帧与切换清空） |
| Create | `nib/web/src/components/TaskInteractPanel.spec.ts` | 覆盖非 `RUNNING` 禁用、在途锁、流式渲染、`AbortError` 洁净处理、流中失败帧、错误映射与切换 `taskId`/`authVersion` 清空 |
| Create | `nib/web/src/components/TaskInspectorDrawer.vue` | 五页签领域无关检视抽屉（全维度状态复位、`planned` 跃迁拉取、防死锁 `Resume`、防双编码决策、`grant_token` 零泄露与 `SecretRef` 3 字段） |
| Create | `nib/web/src/components/TaskInspectorDrawer.spec.ts` | 覆盖 `planned: true->false` 跃迁、`taskId`/`authVersion` 复位、`pause: false` 下 `DECISION_ANSWERED` 可 `Resume`、防双编码决策、`listDecisions` `503` 隔离、`grant_token` 零 DOM 泄露与阶段跳日志 |
| Modify | `nib/web/src/views/RunDetailView.vue` | 将 `task-inspector-placeholder` 替换为 `<TaskInspectorDrawer>` 并接入 `@close`/`@mutated` 刷新 |
| Modify | `nib/web/src/views/RunDetailView.spec.ts` | 补充 `?task=` 测试 `getTask` mock/stub、抽屉关闭清理 `?task=` 及 `@mutated` 触发拓扑刷新断言 |

---

## 3. 实施要点与验收门禁

1. **安全零泄露、防死锁与资源防泄漏铁律**：`spec.inputs` 与 `terminal.artifact_refs` 严禁渲染 `grant_token` 明文（仅显示 `Cross-NS Grant: attached`），`spec.secret_refs` 仅渲染 `name`/`source`/`scope`；`Resume` 在 `DECISION_ANSWERED` 态绝不受 `capabilities.pause === false` 隐藏且必按 `RequiresDecisionIDForResume` 透传 `decision_id`；`Plain Text` 决策答复绝不双重 `JSON.stringify`；`TaskLogState.activeStages` 必须跨环形缓冲淘汰保留活跃阶段；所有 `fetch`-SSE 流必须绑定 `AbortController` 并在切换与 `onUnmounted` 时中止，全组件零 `v-html` 与零 `sofa` 字符串。
2. **验收命令**：
   - `npm --prefix nib/web run typecheck`
   - `npm --prefix nib/web test`
   - `npm --prefix nib/web run build`
