# 分片 291b：跨 Namespace 读视图与实时流隔离（`Workers` 脱敏、`WSHub` 过滤与 `TaskEvents` 归属核验）

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§4.3）与前置分片 [291a-multi-principal-auth-and-endpoint-isolation.md](./291a-multi-principal-auth-and-endpoint-isolation.md)、[290c-batch-submit-api-and-depgate-wiring.md](./290c-batch-submit-api-and-depgate-wiring.md)。
> **所属阶段**：Stage 17 Track C（多租户 Namespace 鉴权与跨命名空间隔离第 2 片：控制面共享节点视图脱敏、WebSocket 三态 Fail-Closed 按 Namespace 帧过滤与任务日志事件归属隔离）
> **前置依赖**：`290c`、`291a`。
> **工作量预算**：`C=3, B=2 (nib/server Workers/WS/TaskEvents 隔离投影 + nib/actor/task & nib/worker/task_event_sink 事件 Namespace 传播), L=3 (实测存量非测试代码: nib/server/ws.go(250) + handlers.go(1,241) + dispatcher.go(1,433) + task_events.go(107) + events.go(26) + nib/client/types.go(232) + nib/actor/task/task_event.go(209) + nib/worker/task_event_sink.go(156) = 3,654 LOC <= 4,000，另含前置 290c/291a 引入的 depgate_forwarder.go/batch.go/auth_principal.go 局部接线与新建 workers_filter.go), S=2 (非通配节点负载守恒脱敏、WSHub 三态 fail-closed 广播与 TaskEvent 未截断归属核验), G=0 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **`Workers` 污点管理员门禁与跨 Namespace Fail-Closed 租约/队列脱敏投影（新建 `nib/server/workers_filter.go` + 修改 `nib/server/{auth_principal,handlers}.go` / `nib/client/types.go`）**：
     - 在 `nib/server/auth_principal.go` 新增 `requireClusterAdmin(w, r) bool`（要求 `principal != nil && principal.IsAdmin() && principal.IsWildcard()`；`principal == nil` 返 `401 UNAUTHORIZED`，否则返 `403 FORBIDDEN_ROLE`）与包内助手 `wildcardAdminPrincipal() *AuthPrincipal`；
     - 在 `nib/server/handlers.go`：
       - `handleUpdateWorkerTaints`（`L836-875`）入口强制调用 `requireClusterAdmin(w, r)`（`controller`/`readonly` 或受限于单 Namespace 的 `admin` 均返回 `403 FORBIDDEN_ROLE`，防止单租户操作共享集群节点污点）；
       - `handleListWorkers`（`L676-689`）先校验 `principal := principalFromContext(r.Context())`，若 `principal == nil` 则 fail-closed 返回 `401 UNAUTHORIZED`，否则委托 `buildWorkersResponseForPrincipal(resp, includeDead, principal)`；
     - 在 `nib/client/types.go` 为 `WorkerLeaseView`、`WorkerReservedForDrain`、`WorkerPendingClaimView` 与 `WorkerActiveDrainView` 新增 `OwnerNamespace string \`json:"owner_namespace,omitempty"\``；
     - 将 `nib/server/handlers.go` `L691-814` 的 `buildWorkersResponse`、`buildWorkerView` 以及 4 个视图构造助手（`workerLeaseView`、`workerReservedForDrain`、`workerActiveDrainView`、`workerPendingClaimView`）整体迁入新建的 **`nib/server/workers_filter.go`**，并改造如下：
       - 4 个视图构造助手均从既有 `registry.SlotLease.OwnerNamespace`、`DrainReservation.OwnerNamespace`、`PendingClaim.OwnerNamespace` 透传填充 `OwnerNamespace`；
       - 既有包内助手 `buildWorkersResponse(resp, includeDead)` 委托 `buildWorkersResponseForPrincipal(resp, includeDead, wildcardAdminPrincipal())` 保持 `workers_decisions_test.go`/`auth_test.go` 100% 兼容；
       - **`buildWorkersResponseForPrincipal` 对 `principal == nil` 强制 Fail-Closed**（与非通配主体一致：隐藏全部租约/排队/排空明细，仅保留聚合计数），杜绝 nil 旁路；
       - **集群聚合指标严格守恒**：单节点的 `ActiveSlots`、`MaxConcurrency`、`TotalMilliCPU`、`AllocatableMilliCPU`、**`UsedMilliCPU`（在过滤 `ActiveLeases` 之前累加该节点全部租约）**、`TotalMemoryBytes`、`AllocatableMemoryBytes`、**`UsedMemoryBytes`（过滤前累加）**、`Attributes`、`Devices`、`AllowHostSandbox`、`SupportedExecutors`、`Taints` 与顶层 `PendingQueueDepth`（全集群 `len(resp.PendingQueue)`）对所有已认证主体原样保留；
       - **跨 Namespace 明细脱敏**：当 `principal == nil || !principal.IsWildcard()` 时：
         1. `view.ActiveLeases` 保持非 nil 空切片 `[]client.WorkerLeaseView{}`，仅保留 `lease.OwnerNamespace != "" && principal != nil && principal.AllowsNamespace(lease.OwnerNamespace)` 的租约；
         2. `view.ReservedForDrain` 与顶层 `out.ActiveDrain` 仅在 `drain != nil && drain.OwnerNamespace != "" && principal != nil && principal.AllowsNamespace(drain.OwnerNamespace)` 时返回，否则置为 `nil`；
         3. `out.PendingClaims` 保持非 nil 空切片 `[]client.WorkerPendingClaimView{}`，仅保留 `claim.OwnerNamespace != "" && principal != nil && principal.AllowsNamespace(claim.OwnerNamespace)` 的项；
       - 当 `principal != nil && principal.IsWildcard()`（包括集群 `admin` 与全局 `readonly` `["*"]`）时返回完整明细视图。
  2. **打通全链路 `TaskEvent` / `WSEvent` 的 `Namespace` 传播并实现 `WSHub` 三态 Fail-Closed 按 Namespace 广播过滤**：
     - 在 `nib/actor/task/task_event.go` 为 `TaskEvent` 新增 `Namespace string \`json:"namespace,omitempty"\``，并在 `TaskEventBuffer.Append`（`L79-85`）入库时执行 `ev.Namespace = strings.TrimSpace(ev.Namespace)`；在 `nib/worker/task_event_sink.go` `taskEventForAssignment` 填充 `Namespace: strings.TrimSpace(assign.Spec.Owner.Namespace)`；
     - 在 `nib/client/types.go` 为 `WSEvent` 新增 `Namespace string \`json:"namespace,omitempty"\``；
     - 升级 `nib/server/ws.go`：
       - 保留既有 `hub.subscribe(topics, cancel)` 签名（内部委托 `hub.subscribeForPrincipal(topics, nil, cancel)`，仅供进程内直接单测 `events_test.go`/`task_events_test.go`/`ws_internal_test.go` 使用）；
       - 在 `handleWebSocket` 中移除 `291a` 对 `!principal.IsWildcard()` 的临时 `403`，严格守卫 `if !ok || principal == nil { writeAPIError(..., 401, ...); return }`，并调用 `s.hub.subscribeForPrincipal(topics, principal, cancel)` 绑定主体；
       - 以显式**三态广播作用域** `wsScope`（`wsScopeTenant` / `wsScopeCluster` / `wsScopeAdminOnly`）替代布尔开关，导出 `Publish(ev WSEvent)`（`wsScopeTenant`）、`PublishCluster(ev WSEvent)`（`wsScopeCluster`）与 `PublishAdminOnly(ev WSEvent)`（`wsScopeAdminOnly`）：
         - 在统一内部入口 `h.publish(ev WSEvent, scope wsScope)` **序列化与路由前**先规范化 `ev.Namespace = strings.TrimSpace(ev.Namespace)`；
         - `c.canReceive(ev WSEvent, scope wsScope) bool` 严格规则：
           1. `!c.wantsTopic(ev.Topic)` → 丢弃；
           2. `c.principal == nil`（仅进程内直接 `hub.subscribe` 单测）→ 放行；
           3. `scope == wsScopeAdminOnly` → 仅放行 `c.principal.IsAdmin() && c.principal.IsWildcard()`；
           4. `scope == wsScopeCluster` → 放行所有已认证订阅者；
           5. `scope == wsScopeTenant`（**所有默认 `Publish` 调用，无论 Topic 为何**）：若 `ev.Namespace != ""` → 仅放行 `c.principal.AllowsNamespace(ev.Namespace)`；**若 `ev.Namespace == ""` → 一律 Fail-Closed 仅放行 `c.principal.IsWildcard()`**（杜绝未来任何新增 Topic 漏填 `Namespace` 导致跨租户广播）；
       - 在 `WSHub.HandleWorkerLifecycle` 实施**严格白名单**：仅当 `ev.Kind ∈ {registry.WorkerEventDrained, registry.WorkerEventTaintsCleared, registry.WorkerEventLivenessChanged}` **且** `ev.LeaseID == "" && ev.LeaseKey == "" && ev.RunID == "" && ev.NodeAddr == ""` 时调用 `h.PublishCluster(...)`；`WorkerEventTaskStarted` 及任何其他/未知类型一律走 `h.PublishAdminOnly(...)`（零改动 `ProcessRegistryActor` 与 TLA+）；
     - **全量补齐 `WSEvent.Namespace` 发射点（零遗漏）**：
       - `nib/server/dispatcher.go`（`L1317-1346` `publishDispatched`）：在发出的 `WSEvent`（`task_dispatched`）中填充 `Namespace: strings.TrimSpace(taskResp.Spec.Owner.Namespace)`；
       - `nib/server/handlers.go`：将 `publishTaskEvent` 更新为 `publishTaskEvent(namespace, eventType string, payload any)`（填充 `WSEvent.Namespace = strings.TrimSpace(namespace)`），同步更新 `completeResumeAcceptance` 接收 `namespace string`（从 `L247`/`L270` 传入 `snap.Spec.Owner.Namespace`），并更新 `handleSubmitTask`（`req.Spec.Owner.Namespace`）、`handlePauseTask`/`handleCancelTask`（`snap != nil` 传 `snap.Spec.Owner.Namespace`，否则 `""`）、`handleCreateDecision`（`decision.OwnerRef.Namespace`）与 `handleAnswerDecision`（`saved.OwnerRef.Namespace`）；
       - `nib/server/events.go`：`publishTaskTerminal` 传入 `owner.Namespace`；
       - `nib/server/depgate_forwarder.go`：`task_released` 发布时传入上游/当前门控的 `namespace`（以及若 `nib/server/batch.go` 发射 `task_submitted`，同步传入 `batchNS`）。
  3. **`TaskEvents` 实时与未截断归属核验隔离（`nib/server/task_events.go`）与全量安全测试**：
     - `EmitTaskEvent` 推送至 `s.hub` 时填充 `WSEvent.Namespace = strings.TrimSpace(stored.Namespace)`；
     - `handleListTaskEvents`（`GET /api/v1/tasks/{task_id}/events`）：
       - 校验 `principal := principalFromContext(r.Context())`（`nil` 返 `401 UNAUTHORIZED`）；允许三类角色；
       - 当 `principal.IsWildcard()` 时保持既有行为（兼容 `task_events_test.go`）；
       - 当 `!principal.IsWildcard()` 时，**先获取未截断完整缓冲列表 `all, _ := s.ListTaskEvents(taskID, generation, 0)`**，杜绝 `?tail_lines=1` 绕过截断校验或截断后过滤导致空窗口：
         1. 若 `s.cfg.Tasks == nil`：要求 `len(all.Events) > 0` 且**每一条事件**满足 `ns := strings.TrimSpace(ev.Namespace); ns != "" && principal.AllowsNamespace(ns)`（否则 fail-closed 返 `403 FORBIDDEN_NAMESPACE`），通过后再按 `tailLines` 裁剪并重算 `Truncated`；
         2. 若 `s.cfg.Tasks != nil`：先调 `GetTask(ctx, &task.GetTaskReq{TaskID: taskID, Generation: generation})`（`502`/`404`/`403 FORBIDDEN_NAMESPACE`），随后从 `all.Events` 防御性剔除 `ns := strings.TrimSpace(ev.Namespace); ns != "" && !principal.AllowsNamespace(ns)` 的事件（保持非 nil `[]task.TaskEvent{}`），最后按 `tailLines` 裁剪并重算 `Truncated`；
     - 新增 `nib/server/workers_ws_isolation_test.go`：覆盖 `PUT/PATCH /workers/{id}/taints` 仅允许集群 `admin`、`GET /workers` 对 `principal == nil` 返 `401` 及 `buildWorkersResponseForPrincipal(..., nil)` fail-closed、跨 NS 脱敏与 `UsedMilliCPU`/`UsedMemoryBytes`/`PendingQueueDepth` 守恒、`WSHub` 三态路由（含 `task_dispatched` 同 NS 可达/跨 NS 隔离、未标 `Namespace` 任意 Topic 帧 fail-closed、空白 `Namespace` 规范化、`HandleWorkerLifecycle` 白名单与 `task_started`/未知类型仅推集群 `admin`）、`GET /tasks/{id}/events` 在 `Tasks != nil` 与 `Tasks == nil`（含混合 NS + `?tail_lines=1` 防绕过）下的 `403` 拦截及 `taskEventForAssignment` / `TaskEventBuffer.Append` 的 `Namespace` 透传与去空白。
- **严禁触碰的禁区**：
  - 严禁修改 `ProcessRegistryActor`、`TaskActor` 域状态机或 TLA+ 模型；
  - 严禁破坏 `hub.subscribe(topics, cancel)` 与 `buildWorkersResponse(resp, includeDead)` 既有包内签名；
  - 严禁在本片修改 `nib/model/task.go`、`nib/worker/secrets`、`cmd/nib/worker_cmd.go`（由紧邻分片 `291c` 完成）或 `nib/server/blobs.go`（由 `292` 完成）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/server/auth_principal.go` | 新增 `requireClusterAdmin(w, r) bool` 与包内 `wildcardAdminPrincipal()` |
| Create | `nib/server/workers_filter.go` | 迁入 `buildWorkersResponse`/`buildWorkerView` 及 4 个视图助手（填充 `OwnerNamespace`）并实现 fail-closed `buildWorkersResponseForPrincipal` |
| Modify | `nib/server/handlers.go` | `handleUpdateWorkerTaints`/`handleListWorkers` 鉴权与脱敏接线；`publishTaskEvent` 及 `completeResumeAcceptance` 等 6 处调用点透传 `namespace` |
| Modify | `nib/server/dispatcher.go` | `L1317-1346` `publishDispatched` 在 `task_dispatched` `WSEvent` 中填充 `Namespace: strings.TrimSpace(taskResp.Spec.Owner.Namespace)` |
| Modify | `nib/server/events.go` | `publishTaskTerminal` 向 `publishTaskEvent` 传入 `owner.Namespace` |
| Modify | `nib/server/depgate_forwarder.go` | `task_released` 发布时向 `publishTaskEvent` 传入门控目标 `namespace`（若 `batch.go` 发射 `task_submitted` 同步传入 `batchNS`） |
| Modify | `nib/server/ws.go` | `wsClient` 绑定 `principal`、`subscribeForPrincipal`、`wsScope` 三态 fail-closed 过滤与 `HandleWorkerLifecycle` 白名单路由 |
| Modify | `nib/server/task_events.go` | `EmitTaskEvent` 透传 `WSEvent.Namespace`；`handleListTaskEvents` 先全量未截断校验归属再按 `tail_lines` 裁剪 |
| Modify | `nib/client/types.go` | `WSEvent` 新增 `Namespace`；4 个 Worker 租约/排队/排空视图结构体新增 `OwnerNamespace` |
| Modify | `nib/actor/task/task_event.go` | `TaskEvent` 新增 `Namespace` 并在 `TaskEventBuffer.Append` 去首尾空白 |
| Modify | `nib/worker/task_event_sink.go` | `taskEventForAssignment` 填充 `Namespace: strings.TrimSpace(assign.Spec.Owner.Namespace)` |
| Create | `nib/server/workers_ws_isolation_test.go` | 覆盖 `Workers` 脱敏/守恒/污点权限、`WSHub` 三态与 `task_dispatched`/白名单隔离及 `TaskEvents` 未截断防绕过测试 |

---

## 3. 实施要点与验收门禁

1. **Fail-Closed 全链守恒与复杂度纪律**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`UsedMilliCPU`/`UsedMemoryBytes`/`PendingQueueDepth` 必须在过滤外租户租约/排队明细**之前**完成累加；`WSHub` 默认 `Publish` 对空 `Namespace` 无论 Topic 一律 fail-closed 至通配订阅者；`handleListTaskEvents` 必须在 `tail_lines` 截断前完成全量归属核验。
2. **验收命令**：
   - `go test -race ./nib/server/... ./nib/actor/task/... ./nib/worker/... ./nib/client/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
