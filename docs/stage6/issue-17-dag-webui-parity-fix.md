# Issue #17 保姆级修复规格书：恢复 DAG 画布原型对齐、实时图更新、连线动效与顶栏 Run ID

## 1. 背景与总体目标

针对 GitHub Issue #17（`fix(webui): restore DAG canvas prototype parity, live graph updates, edge animations, and run_id header`），基于 `main` 分支最新基线（`d8676e6`），一次性修复以下 6 项问题并确保前后端全部单测、类型检查与内嵌静态产物全绿：

1. **展开态面板尺寸失控且无法滚动**：桌面端单击节点卡片错误挂载了无高度上限的旧版 `NodeInspectorDrawer` 挤空画布，且图内 `NodeInlinePanel` 缺少 Flex 高度约束链与 `.custom-scroll` 导致内容截断及滚轮抢缩放。
2. **收起态卡片关键信息缺失**：`258 × 88 px` 卡片顶栏 6 个徽标折行把节点标题顶出 `overflow: hidden` 裁切区，且缺少状态语义边框、分支/提交/扇出数/错误摘要。
3. **顶栏 `run_id` 被截断**：`.run-id` 硬编码 `max-width: 16rem`，导致 40 字符标准 UUID 被强制省略且无一键复制。
4. **节点连线实虚状态切换与流动动画丢失**：静态边缺少已完成实线与未激活虚线区分及箭头 `marker`，`v-memo` 漏绑边状态，活跃边未校验上游状态。
5. **运行期间拓扑展开与节点状态不主动刷新**：后端 `RunActor` 在节点状态流转和 `dynamic_worker` 展开时未发布 `sofa.run.events`，前端 `RunDetailView.vue` 收到无 `node_addr` 事件时也未重新拉取 `getRun`。
6. **`DagCanvas.spec.ts` 中 `QC-009` 偶发/必现失败**：真实时钟下 `panX` 从 `+160` 向 `-791` 插值，仅需 `22.6ms` 即穿过 `0` 变负，JSDOM `16ms` 定时器抖动超 `6.7ms` 即报错。

## 2. 涉及修改文件清单与严禁触碰红线

### 2.1 允许修改与新增的文件清单

| 层级 | 文件路径 | 操作类型 | 核心职责 |
| :--- | :--- | :--- | :--- |
| 后端 Actor | `internal/actor/run/run_actor.go` | 修改 | 补充节点状态跃迁与拓扑变更的 `sofa.run.events` 发布 |
| 后端 Actor | `internal/actor/run/after_chain.go` | 修改 | `after` 链步骤状态变更落盘后发布节点状态事件 |
| 后端单测 | `internal/actor/run/run_events_test.go` | 新增 | 验证节点流转与 `dynamic_worker` 展开均发出 `sofa.run.events` |
| 前端布局 | `web/src/lib/dagLayout.ts` | 修改 | 补齐 `serialized_worker` 下游边向链尾切片汇聚 |
| 前端布局单测 | `web/src/lib/dagLayout.spec.ts` | 修改 | 补充 `serialized_worker` 链尾汇聚回归用例 |
| 前端组件 | `web/src/components/LogTable.vue` | 修改 | 支持在图内展开面板内自适应填满剩余 Flex 高度 |
| 前端组件 | `web/src/components/NodeInlinePanel.vue` | 修改 | 打通 Flex 高度链、`.custom-scroll`、`refreshSeq` 与备注展示 |
| 前端组件 | `web/src/components/DagCanvas.vue` | 修改 | 收起态三行紧凑卡片、状态色边、实虚连线与流动边 `v-memo` |
| 前端视图 | `web/src/views/RunDetailView.vue` | 修改 | 完整 `run_id` 与复制、移除旧抽屉劫持、防抖实时刷新 |
| 前端单测 | `web/src/components/DagCanvas.spec.ts` | 修改 | 修复 `QC-009` 时钟抖动，新增收起态卡片与连线状态测试 |
| 前端单测 | `web/src/components/NodeInlinePanel.spec.ts` | 修改 | 新增滚动容器类名、`refreshSeq` 与决策备注不丢失测试 |
| 前端单测 | `web/src/views/RunDetailView.spec.ts` | 修改 | 新增完整 `run_id` 复制、拓扑展开与节点状态实时刷新测试 |
| 前端集成测试 | `web/src/__tests__/run-dag-ws.spec.ts` | 修改 | 对齐 `inline-wait-for-confirmation` 选择器并补充实时拓扑断言 |
| 前端集成测试 | `web/src/__tests__/board-conversation.spec.ts` | 修改 | 将 `RunDetailView` 集成段选择器对齐至图内 `NodeInlinePanel` |
| 内嵌静态产物 | `internal/webui/dist/*` | 脚本生成 | 执行 `go run ./scripts/build-webui.go` 自动同步 |

### 2.2 必须死守的 8 条防翻车红线（违反任意一条都会破坏既有测试！）

1. **严禁修改 `dagLayout.ts` 导出的 10 个几何常量**：`CARD_COLLAPSED_W = 258`、`CARD_COLLAPSED_H = 88`、`CARD_EXPANDED_W = 456`、`CARD_EXPANDED_H = 336`、`PORT_OFFSET_Y = 44`、`RANK_GAP_X = 96`、`NODE_GAP_Y = 22`、`PADDING_LEFT = 80`、`PADDING_TOP = 76`、`COMPOUND_THRESHOLD = 6` 必须原封不动，`dagLayout.spec.ts` 对它们有精确数值相等断言。
2. **严禁删除 `web/src/components/NodeInspectorDrawer.vue` 文件**：`execution-logs.spec.ts`、`node-inspector-artifacts.spec.ts`、`node-session-details.spec.ts`、`trap-decision-cards.spec.ts`、`waiting-human-contract.spec.ts` 等 6 个单测文件直接独立挂载该组件。只能从 `RunDetailView.vue` 中移除对它的挂载。
3. **严禁在 `DagCanvas.vue` 的 SVG `<defs><marker>` 内部使用 `<path>` 标签**：画箭头三角形时**必须使用 `<polygon points="1,1.5 8.5,5 1,8.5" />`**！因为 `DagCanvas.spec.ts` 的 `QC-001` 使用 `wrapper.findAll('.dag-edges-static path')` 收集所有边路径，一旦 `<marker>` 里出现 `<path>` 就会混入边列表导致断言失败。
4. **严禁省略 `e0` 轮次显示**：`DagCanvas.vue` 节点卡片必须无条件渲染 `e{{ epochOf(item) }}`（当 `epoch === 0` 时渲染 `e0`，绝不能照抄原型写成 `epoch > 0` 才显示），且卡片文本中必须包含 `item.kind` 与 `statusOf(item)`，根元素必须保留 `data-testid="dag-node-card"` 和 `:data-node-addr="item.id"`。
5. **严禁把 `NodeInlinePanel.vue` 的标签页 `v-show` 改成 `v-if`**：3 个 `<section>` 必须继续使用 `v-show`，这样默认在 `logs` 标签页时，`actions` 标签页内的 `<form class="interject-form">` 与 `<form class="rerun-form">` 依然存在于 DOM 中，保证既有单测无需先点切 Tab 即可设值提交。
6. **严禁对 worker 类节点调用 `listDecisions`**：`NodeInlinePanel.spec.ts` 严格断言挂载 `worker` 节点时 `expect(listDecisions).not.toHaveBeenCalled()`。只有当 `detail.status === 'WAITING_HUMAN'` 且 `detail.decision_cards` 中无 `PENDING` 卡且 `detail.summary?.kind` 不属于 `'worker' | 'dynamic_worker' | 'serialized_worker'`（例如 `action` 门禁宿主）时，才允许调用一次 `listDecisions`。
7. **严禁在 `DagCanvas.vue` 的 `<template>` 中直接读取相机响应式变量**：`panX`、`panY`、`zoom`、`lodFar`、`isInteracting`、`animatingCamera` **绝对不能**出现在模板绑定中！它们必须继续只通过 `publishCamera()` 直接操作 DOM。一旦在模板中读取，平移/缩放就会触发 Vue 组件重渲染，直接导致 `QC-006`（`assertSameTree`）失败。
8. **严禁给 `RunDetailView.vue` 的 `connectWS` 传 `topics` 参数**：保持 `connectWS(props.runId, ...)`，确保 WebSocket URL 精确为 `/api/v1/ws?run_id=<runId>`。

## 3. 分步保姆级修改指南

### Step 1：后端 `RunActor` 补齐节点状态与动态拓扑事件发布

#### 1.1 在 `internal/actor/run/run_actor.go` 新增事件发布辅助方法

定位到 `internal/actor/run/run_actor.go` 第 `571` 行附近的 `syncOperatorAndEvents` 方法，在其正下方新增两个辅助方法 `publishNodeStateEvent` 与 `publishTopologyChangedEvent`：

```go
func (a *RunActor) publishNodeStateEvent(ctx context.Context, st persistedRunState, rec *nodeStateRecord) {
	if a.opts.EventPublisher == nil || rec == nil {
		return
	}
	addr := rec.CanonicalAddress
	if addr == "" {
		addr = rec.Address
	}
	if addr == "" {
		return
	}
	_ = a.opts.EventPublisher.PublishEvent(ctx, a.opts.PubSubName, a.opts.EventsTopic, map[string]any{
		"kind":          "node_status",
		"run_id":        st.RunID,
		"namespace":     st.Namespace,
		"run_status":    st.Status,
		"node_addr":     addr,
		"status":        rec.Status,
		"epoch":         rec.CurrentEpoch,
		"work_branch":   rec.WorkBranch,
		"commit_sha":    rec.CommitSHA,
		"error_message": rec.ErrorMessage,
		"updated_at":    st.UpdatedAt,
	})
}

func (a *RunActor) publishTopologyChangedEvent(ctx context.Context, st persistedRunState) {
	if a.opts.EventPublisher == nil {
		return
	}
	_ = a.opts.EventPublisher.PublishEvent(ctx, a.opts.PubSubName, a.opts.EventsTopic, map[string]any{
		"kind":          "topology_changed",
		"run_id":        st.RunID,
		"namespace":     st.Namespace,
		"status":        st.Status,
		"error_message": st.ErrorMessage,
		"updated_at":    st.UpdatedAt,
	})
}
```

> **原理说明**：`internal/server/ws_hub.go` 的 `HandlePubSubEvent` 已原生解析 JSON 中的 `kind`、`run_id`、`node_addr`、`epoch`、`status`、`updated_at` 并封装进 `WSEvent`（`ev.Type = meta.Kind`、`ev.NodeAddr = meta.NodeAddr`、`ev.Epoch = meta.Epoch`），无需修改 `ws_hub.go`。

#### 1.2 在 `Reconcile`、`OnNodeEvent`、`OnMergeCandidateResult` 与 `after_chain.go` 接入发布

按以下 4 个精确位置逐一补齐调用（注意：**所有发布调用必须在 `a.mu.Unlock()` 释放锁之后执行**，严禁持锁做网络 I/O）：

1. **`Reconcile`（`internal/actor/run/run_actor.go` 第 `1473`–`1720` 行区间）**：
   - 在 `1501` 行 `if planResult.statusChanged || st.Status != prevStatus` 分支后面增加 `else if planResult.mutated` 分支：当 `Reconcile` 展开了 `dynamic_worker` / `serialized_worker` 子切片或推进了内部节点状态（`planResult.mutated == true`）但顶层 `st.Status` 未变时，调用 `a.publishTopologyChangedEvent(ctx, st)`（若 `req != nil && req.Reason == "operator-recovery"` 则同样使用 `snapshot := st; go a.publishTopologyChangedEvent(context.Background(), snapshot)`）。
   - 在 `1540`–`1578` 行的 `for _, act := range planResult.dispatches` 循环内：每次成功修改 `rec.Status` 并执行 `_ = a.saveStateLocked(ctx, cur)` 时，将变更后的节点快照拷贝出来（例如 `var changedRec nodeStateRecord; hasChanged := true; changedRec = *rec; runSnap := cur`），在 `a.mu.Unlock()` 之后若 `!failedRun && hasChanged`，调用 `a.publishNodeStateEvent(ctx, runSnap, &changedRec)`。
   - 在 `1660`–`1715` 行的 `for _, enq := range planResult.enqueues`（Merge 候选入队将 `merge` 节点推进到 `RUNNING` 或 `SUCCEEDED`）落盘解锁后，若状态发生了变化且未触发 `syncOperatorAndEvents`，调用 `a.publishTopologyChangedEvent(ctx, cur)`。

2. **`OnNodeEvent`（`internal/actor/run/run_actor.go` 第 `3790`–`3805` 行区间）**：
   - 在 `a.mu.Unlock()` 之前拷贝当前节点记录快照：`recCopy := *rec`（同时如果 `len(resetActs) > 0 || advanceAct != nil || rec.ParentDynamicAddr != ""` 标记 `topologyTouched := len(resetActs) > 0 || advanceAct != nil || rec.ParentDynamicAddr != ""`）。
   - 在 `a.mu.Unlock()` 之后：
     ```go
     if statusChanged {
     	a.syncOperatorAndEvents(ctx, st)
     }
     a.publishNodeStateEvent(ctx, st, &recCopy)
     if topologyTouched {
     	a.publishTopologyChangedEvent(ctx, st)
     }
     ```

3. **`OnMergeCandidateResult`（`internal/actor/run/run_actor.go` 第 `4264`–`4275` 行区间）**：
   - 在 `a.mu.Unlock()` 之前拷贝 `mRecCopy := *mRec`。
   - 在 `a.mu.Unlock()` 之后：保留原有 `if statusChanged { a.syncOperatorAndEvents(ctx, st) }`，并追加 `a.publishNodeStateEvent(ctx, st, &mRecCopy)` 与 `a.publishTopologyChangedEvent(ctx, st)`（因为合流结果会同时更新候选分支状态、制品或触发下游解锁）。

4. **`after_chain.go`（`internal/actor/run/after_chain.go` 第 `806`–`818` 行区间）**：
   - 在 `OnAfterStepResult` 完成 `saveStateLocked` 并 `a.mu.Unlock()` 后（第 `812` 行后），除了原有的 `if statusChanged { a.syncOperatorAndEvents(ctx, st) }`，追加拷贝并调用 `a.publishNodeStateEvent(ctx, st, &recCopy)`，使 `after` 门禁步骤状态变化（如进入 `ARMED`、`WAITING_HUMAN` 或全部完成转为 `SUCCEEDED`）实时推送到前端。

#### 1.3 新增后端单测 `internal/actor/run/run_events_test.go`

新建 `internal/actor/run/run_events_test.go`，复用包内已有的 `newRunHarness` 与 `fakeEventPublisher`（注意先检查 `run_test.go` 第 `895` 行 `fakeEventPublisher` 是否已记录发布的 `data` 切片；若当前 `fakeEventPublisher` 是空实现，可在其结构体上增加线程安全的 `mu sync.Mutex` 与 `published []map[string]any` 字段，不影响任何旧测试），编写两个测试函数：
- `TestRunActor_PublishesNodeStatusEventsWhileRunStaysRunning`：验证 Run 处于 `RUNNING` 期间，节点从 `PENDING` `->` `RUNNING` `->` `SUCCEEDED` 时，`fakeEventPublisher` 收到 `kind == "node_status"`、`node_addr` 匹配且 `status` 分别为 `RUNNING` 与 `SUCCEEDED` 的事件。
- `TestRunActor_PublishesTopologyChangedOnDynamicWorkerExpansion`：验证上游规划节点完成后触发 `dynamic_worker` 展开子切片时，`fakeEventPublisher` 收到 `kind == "topology_changed"` 事件。

### Step 2：修复 `web/src/lib/dagLayout.ts` 中 `serialized_worker` 链尾汇聚

打开 `web/src/lib/dagLayout.ts`，查看第 `155`–`184` 行与第 `232`–`248` 行：
- 当前 `157` 行写了 `if (parent.kind !== 'dynamic_worker') { continue }`，导致当工作流使用 `serialized_worker` 展开串行子切片 `[s0, s1, s2]` 时，依赖该 `serialized_worker` 的下游节点（如 `merge` 或 `action`）仍然直接连在父协调节点上，而不是连在串行链的最后一个切片 `s2` 上。
- 在**不改动 `dynamic_worker` 分支任何一行逻辑**的前提下，在 `184` 行循环结束后补充对 `serialized_worker` 的链尾重写记录：

```ts
  const serializedTailByParent = new Map<string, string>()
  for (const parentId of [...childrenByParent.keys()].sort(compareIds)) {
    const parent = byId.get(parentId)
    if (!parent || parent.kind !== 'serialized_worker') {
      continue
    }
    const children = childrenByParent.get(parentId) ?? []
    if (children.length === 0) {
      continue
    }
    // Prefer the explicit slice declaration order from `parent.slices` when present;
    // otherwise find the child that no sibling slice depends on.
    let tailId = ''
    if (parent.slices && parent.slices.length > 0) {
      const lastAddr = parent.slices[parent.slices.length - 1]?.address ?? ''
      if (lastAddr && byId.has(lastAddr)) {
        tailId = lastAddr
      }
    }
    if (!tailId) {
      const childIds = children.map(nodeId)
      const dependedOn = new Set<string>()
      for (const child of children) {
        for (const dep of child.depends_on ?? []) {
          dependedOn.add(dep)
        }
      }
      const sinks = childIds.filter((id) => !dependedOn.has(id)).sort(compareIds)
      tailId = sinks[sinks.length - 1] ?? childIds[childIds.length - 1]
    }
    if (tailId) {
      serializedTailByParent.set(parentId, tailId)
    }
  }
```

接着在 `220`–`249` 行处注意两点：
1. 在 `220`–`230` 行（`// A dynamic child that omits its coordinator from depends_on still hangs off it.`）：仅当 `(entry.deps.length === 0)` 或父节点不是 `serialized_worker` 时才自动补挂 `parent`！因为 `serialized_worker` 的第 2 个及后续切片已经显式依赖前序切片 `slice[idx - 1]`，如果强行给每个切片都补一条连向 `parent` 的跨列边，会画出多余的扇出线。将其条件收紧为：
   ```ts
   const parentNode = parent ? byId.get(parent) : undefined
   if (parentNode?.kind === 'serialized_worker' && entry.deps.length > 0) {
     continue
   }
   ```
2. 在 `248` 行 `visibleChildrenByParent` 循环之后，将非同组下游节点对 `serialized_worker` 父节点的依赖重写为 `tailId`：
   ```ts
   for (const [parentId, tailId] of serializedTailByParent) {
     const childSet = new Set((childrenByParent.get(parentId) ?? []).map(nodeId))
     for (const entry of work.values()) {
       if (entry.id === parentId || childSet.has(entry.id) || !entry.deps.includes(parentId)) {
         continue
       }
       entry.deps = entry.deps.map((dep) => (dep === parentId ? tailId : dep))
     }
   }
   ```

在 `web/src/lib/dagLayout.spec.ts` 末尾新增 1 个 `describe('dagLayout.ts — serialized_worker chain routing')` 用例验证 `serialized_worker -> s0 -> s1 -> merge` 的线性拓扑连线，运行确认既有全部 `dagLayout.spec.ts` 用例 100% 通过。

### Step 3：打通 `LogTable.vue` 与 `NodeInlinePanel.vue` 高度约束链与内部滚动

#### 3.1 修改 `web/src/components/LogTable.vue` 样式（第 `230`–`236` 行）

打开 `web/src/components/LogTable.vue`，将 `.log-viewer` 样式修改为支持 Flex 容器自适应收缩（保留独立挂载时的 `max-height: 420px` 默认上限，同时允许父面板通过 CSS 变量或 Flex 覆盖）：

```css
.log-viewer {
  width: 100%;
  flex: 1 1 auto;
  min-height: 0;
  max-height: var(--log-viewer-max-height, 420px);
  overflow-y: auto;
  overflow-x: auto;
  font-size: 0.78rem;
  line-height: 1.45;
}
```

#### 3.2 升级 `web/src/components/NodeInlinePanel.vue`

打开 `web/src/components/NodeInlinePanel.vue`，完成以下 5 处精确修改：

1. **新增 `refreshSeq` Prop 与非 Worker 门禁宿主兜底查询**：
   - 在第 `10` 行 `import { ... } from '../api/client'` 中引入 `listDecisions`。
   - 在第 `31`–`45` 行 `defineProps` 中新增可选属性 `refreshSeq?: number`（默认 `0`）：
     ```ts
     const props = withDefaults(
       defineProps<{
         runId: string
         nodeAddr: string
         liveLogs?: Array<LogEvent | FormattedLogLine>
         liveLogsRevision?: number
         refreshSeq?: number
         active?: boolean
       }>(),
       { liveLogs: () => [], liveLogsRevision: 0, refreshSeq: 0, active: true }
     )
     ```
   - 监听 `() => props.refreshSeq`：当值递增时调用 `scheduleBoardRefresh()`（复用第 `282` 行已有的 `150ms` 尾部防抖函数，轻量拉取 `getNode(props.runId, props.nodeAddr, { projection: 'board' })`，不重拉日志！）。
   - 在 `loadDetail` 成功拿到 `data` 后（第 `270` 行），增加对非 Worker 门禁宿主的单次有界兜底（**注意红线 6：绝不能对 `worker` / `dynamic_worker` / `serialized_worker` 触发**）：
     ```ts
     const WORKER_KINDS = new Set(['worker', 'dynamic_worker', 'serialized_worker'])
     async function maybeHydrateHostTrapCards(gen: number, data: NodeDetailResponse) {
       if (data.status !== 'WAITING_HUMAN') return
       if ((data.decision_cards ?? []).some((c) => c.status === 'PENDING')) return
       const kind = data.summary?.kind ?? ''
       if (!kind || WORKER_KINDS.has(kind)) return
       try {
         const cards = await listDecisions({ run_id: props.runId, status: 'PENDING' })
         if (unmounted || gen !== detailGen) return
         const matched = cards.filter(
           (c) =>
             c.status === 'PENDING' &&
             (c.node_addr === props.nodeAddr ||
               c.node_addr === data.node_addr ||
               c.node_addr === data.summary?.canonical_address)
         )
         if (matched.length > 0 && detail.value) {
           detail.value = {
             ...detail.value,
             decision_cards: [...(detail.value.decision_cards ?? []), ...matched]
           }
         }
       } catch {
         // keep primary detail intact if fallback fails
       }
     }
     ```
     在 `loadDetail` 中 `detail.value = data` 之后调用 `await maybeHydrateHostTrapCards(gen, data)`；并且对于没有对应 `conversation` 条目的孤儿待办决策卡（如 `action.gate` 的 `trap_human` 卡），计算 `orphanPendingCards` 并在 `inline-panel-actions` 顶部渲染 `<DecisionCardItem>`（绑定 `:data-decision-id="card.card_id"`），确保 `action` 节点的门禁卡可直接在面板内审批。

2. **修复 `decision_response` 补充说明被吞噬的缺陷（第 `453`–`457` 行）**：
   - 当前 `bubbleText` 写了 `if (entry.kind === 'decision_response') return entry.selected_option || entry.text`，当既有 `selected_option` 又有审批备注 `text` 时会丢掉 `text`！
   - 改为：若两者同时存在且不相同，返回 `` `${entry.selected_option} — ${entry.text}` ``；否则返回 `entry.selected_option || entry.text`。

3. **在标签栏右侧增加紧凑 `Refresh` 按钮（第 `531`–`562` 行）**：
   - 在 `.inline-tabs` 末尾增加：
     ```html
     <button
       type="button"
       class="inline-tab-refresh"
       data-testid="inline-refresh"
       :disabled="loadingDetail || loadingLogs"
       @click="loadDetail()"
     >
       Refresh
     </button>
     ```

4. **将 `<form class="interject-form">` 移入 `inline-panel-actions` 标签页内，并为可滚动区域统一加上 `.custom-scroll`**：
   - 把原本在第 `815`–`838` 行（位于 `</section>` 外部）的 `<form class="interject-form">...</form>` 剪切移动到 `<section v-show="activeTab === 'actions'" ...>` 内部（放在 `.conversation-stream` / `archived-section` 下方、`.rerun-form` 上方）。因为外层 `<section>` 使用的是 `v-show="activeTab === 'actions'"`，表单 DOM 在挂载首帧依然存在，既有测试 `wrapper.find('form.interject-form')` 100% 兼容！
   - 为 `Diary & Artifacts` 的 `<section>`（第 `615` 行）加上 `custom-scroll` 类：`class="inline-panel-body inline-panel-scroll custom-scroll"`。
   - 为 `Actions` 的 `<section>`（第 `692` 行）加上 `custom-scroll` 类：`class="inline-panel-body inline-panel-scroll custom-scroll"`。
   - 为 `Logs` 的 `<section>`（第 `591` 行）加上专用类：`class="inline-panel-body inline-panel-logs-body"`。

5. **重写 `NodeInlinePanel.vue` 的 Flex 高度与滚动样式（第 `896`–`1035` 行）**：
   - 确保外层 `.node-inline-panel` 占满 `.dag-card-expanded-body` 的全部剩余高度且不向外溢出，内部每个 Tab 各自形成唯一的垂直 `.custom-scroll` 滚动容器（移除 `.conversation-stream` 原本嵌套的 `max-height: 340px; overflow: auto`，消除双层滚动条卡死）：

```css
.node-inline-panel {
  width: 100%;
  height: 100%;
  flex: 1 1 auto;
  min-height: 0;
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 0.4rem;
  overflow: hidden;
  --log-viewer-max-height: none;
}

.inline-tabs {
  display: flex;
  align-items: center;
  gap: 0.25rem;
  flex-shrink: 0;
  border-bottom: 1px solid var(--border, #1f2937);
}

.inline-tab-refresh {
  margin-left: auto;
  font-size: 0.72rem !important;
  padding: 0.15rem 0.45rem !important;
}

.inline-provenance {
  flex-shrink: 0;
}

.inline-panel-body {
  flex: 1 1 auto;
  min-height: 0;
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 0.45rem;
}

.inline-panel-logs-body {
  overflow: hidden;
}

.inline-panel-scroll {
  overflow-y: auto;
  overflow-x: hidden;
  padding-right: 0.2rem;
  overscroll-behavior: contain;
}

.conversation-stream {
  display: flex;
  flex-direction: column;
  gap: 0.45rem;
}
```

### Step 4：重构 `web/src/components/DagCanvas.vue` 卡片密度与连线状态动画

打开 `web/src/components/DagCanvas.vue`，严格在不触碰相机管道（红线 7）的前提下完成以下修改：

#### 4.1 补充边状态实时投影与收起态摘要计算函数（第 `218`–`235` 行区间）

将原本只看 `edgeTargetStatus` 的逻辑替换为同时读取源/目标实时状态的完整分类函数：

```ts
function edgeSourceStatus(edge: DagLayoutEdge): NodeStatus {
  return liveNodes.value.get(edge.sourceId)?.status ?? edge.sourceStatus
}

function edgeTargetStatus(edge: DagLayoutEdge): NodeStatus {
  return liveNodes.value.get(edge.targetId)?.status ?? edge.targetStatus
}

function isRunningFlowEdge(edge: DagLayoutEdge): boolean {
  const target = edgeTargetStatus(edge)
  const source = edgeSourceStatus(edge)
  return target === 'RUNNING' && (source === 'SUCCEEDED' || source === 'RUNNING')
}

function edgeStateClass(edge: DagLayoutEdge): string {
  const source = edgeSourceStatus(edge)
  const target = edgeTargetStatus(edge)
  if (source === 'SUCCEEDED' && target === 'SUCCEEDED') {
    return 'edge-done'
  }
  if (source === 'FAILED' || target === 'FAILED' || target === 'FALLBACK_TRIGGERED') {
    return 'edge-failed'
  }
  if (target === 'WAITING_HUMAN' || target === 'ARMED') {
    return 'edge-waiting'
  }
  return 'edge-pending'
}

function edgeMarkerUrl(edge: DagLayoutEdge): string {
  if (edgeDimClass(edge) === 'edge-causal') {
    return 'url(#dag-arrow-focus)'
  }
  const stateCls = edgeStateClass(edge)
  if (stateCls === 'edge-done') return 'url(#dag-arrow-done)'
  if (stateCls === 'edge-failed') return 'url(#dag-arrow-failed)'
  if (stateCls === 'edge-waiting') return 'url(#dag-arrow-waiting)'
  return 'url(#dag-arrow-pending)'
}

const staticEdges = computed(() =>
  layout.value.edges.filter((edge) => !isRunningFlowEdge(edge))
)
const activeEdges = computed(() =>
  layout.value.edges.filter((edge) => isRunningFlowEdge(edge))
)
```

同时增加收起态卡片的次要标签与第三行关键摘要计算函数：

```ts
function shortMetaTagOf(item: DagLayoutNode): string {
  if (item.isCompoundGroup) {
    return `${item.groupedNodes?.length ?? 0} 切片`
  }
  const n = liveNode(item)
  if (n?.dynamic_keys?.length) {
    return `${n.dynamic_keys.length} 路扇出`
  }
  if (n?.commit_sha) {
    return n.commit_sha.slice(0, 7)
  }
  return item.modulePrefix || ''
}

function summaryLineOf(item: DagLayoutNode): { text: string; tone: 'error' | 'warn' | 'muted' } {
  if (item.isCompoundGroup) {
    return { text: `已收拢 ${item.groupedNodes?.length ?? 0} 个已完成切片`, tone: 'muted' }
  }
  const n = liveNode(item)
  if (n?.error_message) {
    return { text: n.error_message, tone: 'error' }
  }
  const activeStep = n?.after_steps?.find(
    (s) => s.status === 'WAITING_HUMAN' || s.status === 'ARMED' || s.status === 'RUNNING'
  )
  if (activeStep) {
    const label = activeStep.trap_name || activeStep.address || activeStep.kind || 'after'
    return { text: `门禁: ${label} (${activeStep.status})`, tone: 'warn' }
  }
  if (n?.work_branch) {
    const shortBranch = n.work_branch.replace(/^sofa\/work\/[^/]+\//, '⎇ ')
    return { text: shortBranch, tone: 'muted' }
  }
  if (n?.dynamic_keys?.length) {
    return { text: `并行实例: ${n.dynamic_keys.length}`, tone: 'muted' }
  }
  if (item.deps.length > 0) {
    return { text: `← ${item.deps.join(', ')}`, tone: 'muted' }
  }
  return { text: item.modulePrefix || item.id, tone: 'muted' }
}
```

#### 4.2 更新 `<template>` 中的双层 SVG 连线与节点卡片结构（第 `941`–`1088` 行）

1. **双层 SVG 连线（谨记红线 3：`<marker>` 内部必须用 `<polygon>`，严禁用 `<path>`！且静态边 `v-memo` 必须加入 `edgeStateClass(edge)`！）**：

```html
      <svg
        class="dag-edges-static"
        :width="layout.worldWidth"
        :height="layout.worldHeight"
        :viewBox="`0 0 ${layout.worldWidth} ${layout.worldHeight}`"
        aria-hidden="true"
      >
        <defs>
          <marker id="dag-arrow-done" viewBox="0 0 10 10" refX="8" refY="5" markerWidth="6" markerHeight="6" orient="auto">
            <polygon points="1,1.5 8.5,5 1,8.5" fill="#10b981" fill-opacity="0.85" />
          </marker>
          <marker id="dag-arrow-focus" viewBox="0 0 10 10" refX="8" refY="5" markerWidth="6.5" markerHeight="6.5" orient="auto">
            <polygon points="1,1.5 8.5,5 1,8.5" fill="#facc15" />
          </marker>
          <marker id="dag-arrow-failed" viewBox="0 0 10 10" refX="8" refY="5" markerWidth="6" markerHeight="6" orient="auto">
            <polygon points="1,1.5 8.5,5 1,8.5" fill="#f43f5e" />
          </marker>
          <marker id="dag-arrow-waiting" viewBox="0 0 10 10" refX="8" refY="5" markerWidth="6" markerHeight="6" orient="auto">
            <polygon points="1,1.5 8.5,5 1,8.5" fill="#f59e0b" />
          </marker>
          <marker id="dag-arrow-pending" viewBox="0 0 10 10" refX="8" refY="5" markerWidth="6" markerHeight="6" orient="auto">
            <polygon points="1,1.5 8.5,5 1,8.5" fill="#64748b" />
          </marker>
        </defs>
        <path
          v-for="edge in staticEdges"
          :key="edge.key"
          v-memo="[edge.key, edge.path, geometryVersion, edgeStateClass(edge), edgeDimClass(edge)]"
          class="dag-edge"
          :class="[edgeStateClass(edge), edgeDimClass(edge)]"
          :marker-end="edgeMarkerUrl(edge)"
          :d="edge.path"
        />
      </svg>
      <svg
        class="dag-edges-active"
        :width="layout.worldWidth"
        :height="layout.worldHeight"
        :viewBox="`0 0 ${layout.worldWidth} ${layout.worldHeight}`"
        aria-hidden="true"
      >
        <defs>
          <marker id="dag-arrow-running" viewBox="0 0 10 10" refX="8" refY="5" markerWidth="6.5" markerHeight="6.5" orient="auto">
            <polygon points="1,1.5 8.5,5 1,8.5" fill="#38bdf8" />
          </marker>
        </defs>
        <path
          v-for="edge in activeEdges"
          :key="edge.key"
          v-memo="[edge.key, edge.path, geometryVersion, edgeDimClass(edge)]"
          class="dag-edge edge-running-flow"
          :class="edgeDimClass(edge)"
          marker-end="url(#dag-arrow-running)"
          :d="edge.path"
        />
      </svg>
```

2. **三行高密度节点卡片（严格控制在 `88px` 内零折行溢出，保留全部既有 `data-testid` 和文本契约）**：
   - 根 `.dag-node-card` 动态绑定状态边框类 `` `card-status-${statusOf(item)}` ``。
   - **第一行 `.dag-card-head`（`flex-wrap: nowrap` 单行不折行）**：
     - 左侧 `.dag-card-badges`：状态圆点 `<span class="status-dot" :class="`dot-${statusOf(item)}`" />` + `<span class="card-pill kind-badge mono">{{ item.kind }}</span>` + `<span class="card-pill epoch-badge mono">e{{ epochOf(item) }}</span>` + 可选 `Reused` / `Overridden` 胶囊（保留 `data-testid="dag-node-reused"` 与 `data-testid="dag-node-overridden"`）。
     - 右侧 `.dag-card-actions`（`flex-shrink: 0`）：复合节点渲染 `data-testid="dag-compound-expand"`，普通节点渲染 `data-testid="dag-node-share"`（`#URL`）与 `data-testid="dag-node-expand-toggle"`（`{{ isExpanded(item.id) ? '收起 ▲' : '展开 ▼' }}`）。
   - **第二行 `.dag-card-title-row`**：
     - 左侧 `<div class="node-title mono" :title="item.id">{{ item.label }}</div>`（单行 `text-overflow: ellipsis` 截断，绝不折行撑破高度）。
     - 右侧 `<span v-if="shortMetaTagOf(item)" class="node-meta-tag mono">{{ shortMetaTagOf(item) }}</span>`。
   - **第三行 `.dag-card-foot`**：
     - 左侧 `<span class="node-sub mono" :class="`tone-${summaryLineOf(item).tone}`" :title="summaryLineOf(item).text" data-testid="dag-node-summary">{{ summaryLineOf(item).text }}</span>`（单行省略截断）。
     - 右侧 `<span class="status-badge mono" :class="`status-${statusOf(item)}`">{{ statusOf(item) }}</span>`（保证 `el.text()` 始终包含完整状态名如 `SUCCEEDED` / `RUNNING` / `FAILED`）。
   - **展开区 `.dag-card-expanded-body`**：保留 `v-if="!item.isCompoundGroup && item.node && isExpanded(item.id)"`、`data-stop-pan="1"` 与 `@click.stop`，并补充 CSS `display: flex; flex-direction: column; user-select: text; cursor: default;`。

#### 4.3 更新 `DagCanvas.vue` Scoped CSS 中的边与卡片样式

- **连线样式（实线 vs 虚线 + 无缝流动动画）**：
  ```css
  .dag-edge {
    fill: none;
    stroke: #475569;
    stroke-width: 1.75;
  }

  /* 已完成边：翠绿实线 */
  .dag-edge.edge-done {
    stroke: #10b981;
    stroke-width: 2;
    stroke-dasharray: none;
    stroke-opacity: 0.88;
  }

  /* 待执行 / 排队中边：板岩灰虚线 */
  .dag-edge.edge-pending {
    stroke: #475569;
    stroke-dasharray: 6 5;
    stroke-opacity: 0.78;
  }

  /* 待人工 / 定时器挂起边：琥珀虚线 */
  .dag-edge.edge-waiting {
    stroke: #f59e0b;
    stroke-width: 1.9;
    stroke-dasharray: 6 5;
    stroke-opacity: 0.88;
  }

  /* 失败 / 回退边：玫红虚线 */
  .dag-edge.edge-failed {
    stroke: #f43f5e;
    stroke-width: 1.9;
    stroke-dasharray: 6 5;
    stroke-opacity: 0.9;
  }

  /* 活跃流入运行中节点边：青色高亮平滑流动虚线（8 + 6 = 14，28 为严格 2 周期无缝循环） */
  .edge-running-flow {
    stroke: #38bdf8;
    stroke-width: 2.4;
    stroke-dasharray: 8 6;
    stroke-opacity: 0.95;
    animation: dag-edge-flow 750ms linear infinite;
  }

  .dag-edge.edge-causal {
    stroke: #facc15;
    stroke-width: 2.6;
    stroke-opacity: 0.98;
  }

  .dag-edge.edge-dimmed {
    stroke-opacity: 0.18;
  }

  @keyframes dag-edge-flow {
    from {
      stroke-dashoffset: 28;
    }
    to {
      stroke-dashoffset: 0;
    }
  }
  ```

- **卡片与状态语义边框样式（对照 `run-dag-canvas-prototype.html` 第 `661`–`670` 行）**：
  - `.dag-node-card` 设 `padding: 0.5rem 0.65rem; gap: 0.22rem; border-width: 1.5px;`；
  - 新增状态边框与底色类：
    - `.card-status-RUNNING { border-color: #38bdf8; background: #0d1829; }`
    - `.card-status-WAITING_HUMAN, .card-status-ARMED { border-color: rgba(251, 191, 36, 0.9); background: #19150d; box-shadow: 0 0 18px rgba(245, 158, 11, 0.22); }`
    - `.card-status-FAILED, .card-status-FALLBACK_TRIGGERED { border-color: rgba(244, 63, 94, 0.9); background: #1c0f14; box-shadow: 0 0 18px rgba(244, 63, 94, 0.24); }`
    - `.card-status-QUEUED_SLOT { border-color: rgba(192, 132, 252, 0.8); background: #141024; }`
    - `.card-status-SUCCEEDED { border-color: rgba(16, 185, 129, 0.48); background: #0c1622; }`
    - `.card-status-PENDING, .card-status-PAUSED { border-color: rgba(51, 65, 85, 0.85); background: #0b111d; }`
  - `.dag-card-head` 设 `flex-wrap: nowrap; justify-content: space-between; gap: 0.25rem; flex-shrink: 0;`；`.card-pill` 设 `font-size: 0.64rem; padding: 0.05rem 0.35rem; border-radius: 4px; background: #090e1a; border: 1px solid #263449; white-space: nowrap;`；
  - `.node-title`、`.node-sub` 均设 `white-space: nowrap; overflow: hidden; text-overflow: ellipsis;`（`.tone-error { color: #fda4af; }`，`.tone-warn { color: #fde68a; }`）；
  - `.dag-card-expanded-body` 设 `display: flex; flex-direction: column; flex: 1 1 auto; min-height: 0; overflow: hidden; border-top: 1px solid #263449; padding-top: 0.35rem; margin-top: 0.15rem; user-select: text; cursor: default;`；
  - `.lod-far` 隐藏 `.node-sub`、`.node-meta-tag`、`.dag-card-actions` 与 `.dag-card-expanded-body`。

### Step 5：修复 `web/src/views/RunDetailView.vue` 顶栏、卡片展开与实时图刷新

打开 `web/src/views/RunDetailView.vue`，完成以下 3 处精确改造：

#### 5.1 顶栏完整展示 `run_id` 并提供一键复制

1. 在 `<script setup>` 中新增 `runIdCopied = ref(false)` 与复制函数：
   ```ts
   const runIdCopied = ref(false)
   async function copyRunId() {
     if (!props.runId) return
     try {
       await navigator.clipboard?.writeText(props.runId)
       runIdCopied.value = true
       setTimeout(() => {
         runIdCopied.value = false
       }, 1200)
     } catch {
       runIdCopied.value = false
     }
   }
   ```
2. 在 `<template>` 顶栏 `.workspace-ident`（第 `606`–`625` 行）中，为 `<strong class="mono run-id" data-testid="run-id-header" :title="runId">{{ runId }}</strong>` 紧邻添加一个轻量复制按钮：
   ```html
   <button
     type="button"
     class="ghost copy-run-id-btn"
     data-testid="copy-run-id"
     :title="`Copy ${runId}`"
     @click="copyRunId"
   >
     {{ runIdCopied ? 'Copied' : 'Copy ID' }}
   </button>
   ```
3. 在 `<style scoped>`（第 `862`–`867` 行）中，**删除桌面端的 `max-width: 16rem;`**！改为桌面端完整展示且允许鼠标框选文本，仅在小于 `768px` 窄屏媒体查询下才做省略截断：
   ```css
   .run-id {
     white-space: nowrap;
     user-select: text;
   }

   .copy-run-id-btn {
     padding: 0.15rem 0.45rem;
     font-size: 0.72rem;
     white-space: nowrap;
   }
   ```
   并在 `@media (max-width: 767px)` 块内添加：
   ```css
   .run-id {
     max-width: 13rem;
     overflow: hidden;
     text-overflow: ellipsis;
   }
   ```

#### 5.2 移除 `<NodeInspectorDrawer>` 劫持，统一为图内原地展开

1. 从 `RunDetailView.vue` 中移除 `import NodeInspectorDrawer`、`drawerNodeAddr`、`drawerLogs`、`drawerLogsSeq`、`drawerRefreshSeq`、`isDrawerNode` 以及模板第 `765`–`774` 行的 `<NodeInspectorDrawer ... />`（保留 `NodeInspectorDrawer.vue` 原文件不动！）。
2. 新增节点级面板刷新计数器 `const nodeRefreshSeqByAddr = shallowRef<Record<string, number>>({})` 与读取函数 `function nodeRefreshFor(addr: string): number { return nodeRefreshSeqByAddr.value[addr] ?? 0 }`，并在 `#expanded="{ node }"` 插槽与移动端底部抽屉 `<NodeInlinePanel>` 上绑定 `:refresh-seq="nodeRefreshFor(node.canonical_address || node.address)"`。
3. 重写 `handleFocusNode` 与 `handleToggleExpand`（第 `442`–`481` 行），彻底区分**单击卡片主体（单卡聚焦展开）**与**点击右上角「展开 ▼ / 收起 ▲」按钮（多卡并排叠加展开/收起）**：
   - **为什么这样区分**：用户直接单击某张节点卡片时，聚焦该节点并将其作为当前展开卡片（`expandedNodeAddrs.value = new Set([id])`），既不会弹出铺满全屏的旧版抽屉，也不会在连续点击巡检多个节点时在画布上遗留十几个大面板（且使 `live-log-batches.spec.ts` 单击切换节点的两个既有测试零改动 100% 通过！）；而当用户点击卡片右上角的 `展开 ▼ / 收起 ▲` 按钮（`[data-testid="dag-node-expand-toggle"]`）时，在 `expandedNodeAddrs` 集合上做增量 `add / delete`，100% 保留多节点并排同时看实时流的能力（`run-dag-ws.spec.ts` 第 `498`–`507` 行零改动通过！）：

```ts
function handleFocusNode(nodeAddr: string) {
  cardClickPending = true
  queueMicrotask(() => {
    cardClickPending = false
  })
  const node = findNode(nodeAddr)
  const id = node ? nodeId(node) : nodeAddr
  focusedNodeAddr.value = id
  void nextTick().then(() => dagCanvasRef.value?.focusNode(id, true))
}

function handleToggleExpand(nodeAddr: string) {
  const node = findNode(nodeAddr)
  const id = node ? nodeId(node) : nodeAddr
  if (isNarrow.value) {
    cardClickPending = false
    focusedNodeAddr.value = id
    openSheet(id)
    return
  }
  if (cardClickPending) {
    cardClickPending = false
    focusedNodeAddr.value = id
    if (!expandedNodeAddrs.value.has(id) || expandedNodeAddrs.value.size > 1) {
      expandedNodeAddrs.value = new Set([id])
      void primePanelLogs(id)
    }
    return
  }
  focusedNodeAddr.value = id
  if (expandedNodeAddrs.value.has(id)) {
    collapseNode(id)
  } else {
    expandNode(id)
  }
}
```

4. 同时将 `.mobile-sheet-body`（第 `1044`–`1049` 行）设为 `display: flex; flex-direction: column; flex: 1 1 auto; min-height: 0; overflow: hidden; padding: 0 0.5rem 0.5rem;`，让底部抽屉内的 `NodeInlinePanel` 同样使用自身统一的 `.custom-scroll` 滚动。

#### 5.3 打通 `handleWSEvent` 实时拓扑与状态防抖刷新

1. 在 `RunDetailView.vue` 中新增 `150ms` 尾部防抖的全量快照同步器 `scheduleRunRefresh()`（在 `onUnmounted` 与 `watch(() => props.runId)` 时务必清理 `runRefreshTimer`！）：

```ts
const RUN_REFRESH_DEBOUNCE_MS = 150
let runRefreshTimer: ReturnType<typeof setTimeout> | null = null

function clearRunRefreshTimer() {
  if (runRefreshTimer === null) return
  clearTimeout(runRefreshTimer)
  runRefreshTimer = null
}

function scheduleRunRefresh() {
  if (runRefreshTimer !== null) clearTimeout(runRefreshTimer)
  runRefreshTimer = setTimeout(() => {
    runRefreshTimer = null
    void loadRun()
  }, RUN_REFRESH_DEBOUNCE_MS)
}

function bumpExpandedNodeRefresh(nodeAddr: string) {
  const keys = logBucketKeys(nodeAddr)
  let hit = false
  const next = { ...nodeRefreshSeqByAddr.value }
  for (const k of keys) {
    if (expandedNodeAddrs.value.has(k) || k === sheetNodeAddr.value) {
      next[k] = (next[k] ?? 0) + 1
      hit = true
    }
  }
  if (hit) {
    nodeRefreshSeqByAddr.value = next
  }
}
```

2. 重写 `handleWSEvent`（第 `275`–`322` 行）：
   - **`sofa-events` 分支**：追加 `appendLiveLog(logEv)` 后，检查 `findNode(logEv.node_addr)`：
     - 若该节点**尚不在当前 `run.value?.nodes` 中**（例如动态子切片刚刚展开并开始输出第一行日志），立即调用 `scheduleRunRefresh()` 拉取最新拓扑；
     - 若该节点在本地 `nodes` 中仍处于 `'PENDING'` 或 `'QUEUED_SLOT'`（收到运行日志说明它实际已进入 `'RUNNING'`），原地将其本地 `status` 乐观提升为 `'RUNNING'`，立即点亮卡片呼吸光环与连线流动动画！
   - **`sofa.run.events` 分支**：
     - 提取 `kind = String(payload.kind || ev.type || '')`、`nodeAddr = String(ev.node_addr || payload.node_addr || '')`、`nextStatus = payload.status ? String(payload.status) : ''`、`nextRunStatus = payload.run_status ? String(payload.run_status) : ''`、`nextEpoch = Number(payload.epoch ?? ev.epoch ?? 0)`。
     - **情况 A（拓扑变更事件 `kind === 'topology_changed'`）**：若 `nextStatus` 非空先更新 `run.value = { ...run.value, status: nextStatus as RunStatus }`，然后立即调用 `scheduleRunRefresh()` 重新拉取完整节点列表与连线！
     - **情况 B（带 `nodeAddr` 的节点状态事件）**：
       - 在 `run.value.nodes` 中查找匹配 `canonical_address === nodeAddr || address === nodeAddr` 的节点：
       - 若找到，原地浅拷贝替换 `run.value` 与该节点对象（同步更新 `status`、`current_epoch` 以及载荷中若携带的 `work_branch`、`commit_sha`、`error_message`；若 `nextRunStatus` 非空同步更新 `run.value.status`）。若状态或轮次发生变化，调用 `bumpExpandedNodeRefresh(nodeAddr)` 通知已展开的 `NodeInlinePanel` 刷新看板/产物投影；若该节点是 `dynamic_worker` / `serialized_worker` 或进入 `'SUCCEEDED'` / `'FAILED'` / `'FALLBACK_TRIGGERED'`，顺带调用 `scheduleRunRefresh()` 同步下游扇出或 `outputs`。
       - 若**未找到**该 `nodeAddr`（说明是新展开的动态子切片！），立即调用 `scheduleRunRefresh()`。
     - **情况 C（无 `nodeAddr` 的 Run 级状态事件）**：更新 `run.value = { ...run.value, status: nextStatus as RunStatus }` **并同时调用 `scheduleRunRefresh()`**（彻底修复过去只改顶栏徽标、不刷新节点列表与 Run Outputs 的顽疾）。

### Step 6：修复 `QC-009` 抖动并更新/新增 Vitest 回归测试

#### 6.1 修复 `web/src/components/DagCanvas.spec.ts` 第 `1020`–`1042` 行的 `QC-009`

将依赖真实时钟与 JSDOM `setTimeout(..., 16)` 的 `QC-009` 替换为受控帧队列与受控 `performance.now()`，彻底消除事件循环超过 `22.6ms` 时 `panX` 穿过 `0` 变负的假失败：

```ts
describe('DagCanvas.vue — one frame publisher for manual and animated input (QC-009)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  it('starts an ease from the queued manual move and commits once for the frame', () => {
    let clockMs = 1000
    const nowSpy = vi.spyOn(performance, 'now').mockImplementation(() => clockMs)
    const rafQueue = new Map<number, FrameRequestCallback>()
    let nextRafId = 1
    const rafSpy = vi.spyOn(window, 'requestAnimationFrame').mockImplementation((cb) => {
      const id = nextRafId++
      rafQueue.set(id, cb)
      return id
    })
    const cafSpy = vi.spyOn(window, 'cancelAnimationFrame').mockImplementation((id) => {
      rafQueue.delete(id)
    })

    try {
      const nodes = fanOutFixture()
      const layout = buildDagLayout(nodes)
      const mergeBox = layout.boxes.get(MERGE)!
      const targetPanX = 480 - (mergeBox.x + mergeBox.w / 2)

      const wrapper = mountCanvas({ nodes })
      const vm = vmOf(wrapper)
      const viewport = wrapper.find('.dag-viewport')

      pointer(viewport.element, 'pointerdown', { pointerId: 201, clientX: 100, clientY: 100 })
      pointer(window, 'pointermove', { pointerId: 201, clientX: 260, clientY: 100 })
      expect(vm.panX).toBe(0)
      expect(rafQueue.size).toBe(1)

      const before = vm.cameraCommitCount
      vm.focusNode(MERGE, true)
      // Pending manual rAF must have been cancelled and adopted by the ease's single rAF.
      expect(rafQueue.size).toBe(1)

      clockMs += 16
      const [[id, step]] = [...rafQueue.entries()]
      rafQueue.delete(id)
      step(clockMs)

      expect(vm.cameraCommitCount - before).toBe(1)
      const eased = 1 - Math.pow(1 - 16 / 380, 3)
      const expectedFromAdopted = 160 + (targetPanX - 160) * eased
      expect(vm.panX).toBeCloseTo(expectedFromAdopted, 5)
      wrapper.unmount()
    } finally {
      nowSpy.mockRestore()
      rafSpy.mockRestore()
      cafSpy.mockRestore()
    }
  })
})
```

#### 6.2 对齐 2 个既有集成单测文件中的旧选择器

1. **`web/src/__tests__/run-dag-ws.spec.ts` 第 `208` 行**：
   - 将 `const waitCheckbox = wrapper.find('[data-testid="wait-for-confirmation"]')` 修改为：
     `const waitCheckbox = wrapper.find('[data-testid="inline-wait-for-confirmation"]')`。
2. **`web/src/__tests__/board-conversation.spec.ts` 第 `198`–`665` 行（仅限 `describe('RunDetailView board conversation integration')` 内的 4 个用例，严禁改动第 `1`–`145` 行独立挂载 `NodeInspectorDrawer` 的用例！）**：
   - 将这 4 个用例里针对旧版 `NodeInspectorDrawer` 的选择器一一替换为 `NodeInlinePanel` 的对应选择器：
     - `[data-testid="board-conversation"]` `->` `[data-testid="inline-panel-actions"]`
     - `[data-testid="conversation-human"]` `->` `[data-testid="inline-conversation-human"]`（注意 `NodeInlinePanel` 头部元信息文案为 `e1 · you` 而非 `[Human]`，保留对消息正文 `please implement` 的断言）
     - `[data-testid="conversation-agent"]` `->` `[data-testid="inline-conversation-agent"]`（保留对消息正文 `implemented` / `agent live reply` 的断言）
     - `[data-testid="conversation-decision-dec-answered"]` `->` `[data-testid="inline-decision-readonly"]`
     - `[data-testid="conversation-response-dec-answered"]` `->` `[data-testid="inline-conversation-decision-response"]`
     - `[data-testid="rerun-divider"]` `->` `[data-testid="inline-rerun-divider"]`
     - `[data-testid="board-stream"]` `->` `.conversation-stream`
     - `[data-testid="node-inspector-drawer"] .drawer-header button` `->` `[data-testid="inline-refresh"]`

#### 6.3 新增覆盖 Issue #17 全部 5 项的 Vitest 回归测试

1. **在 `web/src/components/DagCanvas.spec.ts` 新增**：
   - **收起态卡片密度与状态边框测试**：传入带 `error_message`、`work_branch`、`commit_sha`、`dynamic_keys` 的不同状态节点，断言卡片挂载对应的 `card-status-FAILED` / `card-status-RUNNING` / `card-status-SUCCEEDED` 类，`[data-testid="dag-node-summary"]` 正确呈现错误信息或分支摘要，且顶栏 `.dag-card-head` 不折行。
   - **连线实线/虚线状态切换与实时更新测试**：挂载 `worker.a (SUCCEEDED) -> worker.b (PENDING) -> merge.main (PENDING)`，断言初始静态边均为 `.edge-pending`；通过 `setProps` 将 `worker.b` 更新为 `RUNNING`（几何拓扑不变），断言 `worker.a -> worker.b` 立即迁入 `.dag-edges-active` 且带 `.edge-running-flow`，而 `worker.b -> merge.main` 仍留在 `.dag-edges-static` 且为 `.edge-pending`；再将 `worker.b` 更新为 `SUCCEEDED`，断言 `worker.a -> worker.b` 迁回 `.dag-edges-static` 且类名切换为 `.edge-done`（实线），同时 `buildDagLayout` 未被重复调用。
2. **在 `web/src/components/NodeInlinePanel.spec.ts` 新增**：
   - **展开面板内部 `.custom-scroll` 与高度链测试**：断言 `inline-panel-diary` 与 `inline-panel-actions` 均包含 `custom-scroll` 类，`<form class="interject-form">` 位于 `inline-panel-actions` 内部，且在 `DagCanvas` 内向 `Diary` / `Actions` 派发不带 `ctrlKey` 的 `wheel` 事件不会改变画布 `zoom`。
3. **在 `web/src/views/RunDetailView.spec.ts` 新增**：
   - **顶栏完整 `run_id` 与一键复制测试**：挂载 `runId = "run-ca64fb18-ce02-4503-b33d-e67ec28adca7"`，断言 `[data-testid="run-id-header"]` 完整呈现该 40 字符 ID，点击 `[data-testid="copy-run-id"]` 调用 `navigator.clipboard.writeText` 写入完整 `runId` 并切换按钮文案为 `Copied`。
   - **WebSocket 拓扑展开与无 `node_addr` 事件自动刷新测试**：初始 `getRun` 返回 `worker.plan_slices (RUNNING)`；模拟收到 `sofa.run.events` 的 `kind: "topology_changed"`（或无 `node_addr` 的状态事件），推进 `150ms` 定时器后断言自动触发第 2 次 `getRun`，且新返回的 `dynamic_worker.implement_slices["01"]`、`dynamic_worker.implement_slices["02"]` 卡片与流动连线无需手动刷新立即渲染在画布上；同时断言桌面端单击节点卡片展开 `[data-testid="node-inline-panel"]` 且页面中不存在 `[data-testid="node-inspector-drawer"]`。

## 4. 构建同步与全绿验收步骤（必须按序逐条执行）

所有代码与测试编写完毕后，在仓库根目录按顺序执行以下 5 条命令，**任何一条报错都必须定位修好，严禁跳过**：

1. **运行后端 `RunActor` 与 `Server` 单元测试**：
   ```bash
   go test ./internal/actor/run/... ./internal/server/...
   ```
2. **运行前端全量 Vitest 测试套件（单次非监听模式）**：
   ```bash
   npm --prefix web test -- --run
   ```
   *(为确保 `QC-009` 彻底无偶发抖动，额外单独连跑 5 次 `npx --prefix web vitest run src/components/DagCanvas.spec.ts` 确认 100% 全绿。)*
3. **运行前端 TypeScript 类型检查**：
   ```bash
   npm --prefix web run typecheck
   ```
4. **重新构建前端并同步 Go 内嵌静态产物 `internal/webui/dist/`**：
   ```bash
   go run ./scripts/build-webui.go
   ```
5. **最终全仓静态检查与嵌入式编译验证**：
   ```bash
   go test ./internal/webui/... ./cmd/...
   git status
   ```
   确认 `internal/webui/dist/` 已包含最新编译产物、无多余临时文件残留后即可提交。
