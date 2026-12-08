# 分片 146：`NodeActor`、`MergeActor` 与 `RunActor`（`after` 动作及轮询 `trap` 占槽/释放）全链路 `tolerations` 调度接线

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [worker-taints-tolerations-and-lifecycle-events-design.md](./worker-taints-tolerations-and-lifecycle-events-design.md) §2.2、§2.3。
> **前置依赖**：`129c`（`MergeActor` 模型驱动生成版 `internal/actor/gen/merge` 已硬接线上线，老包 `internal/actor/merge/types.go` 提供共享协议 DTO）、`144`（全块 `applyeval` `tolerations` 动态求值）、`145`（`ProcessRegistryActor` `ClaimSlotReq.{Tolerations,TaskKind,NoQueue}` 与 `UpdateTaints`）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：将任务级动态求值出的 `Tolerations` 与统一的 `ClaimSlot` / `ReleaseSlot` 槽位生命周期打通至全部 4 类落 Worker 执行的任务入口：
  1. **`NodeActor`（`internal/actor/node`）**：
     - `ClaimSlotReq` 填充 `Tolerations: slices.Clone(spec.Worker.Tolerations)` 与 `TaskKind: "worker"`（`worker`、`dynamic_worker` 实例与 `serialized_worker` 实例已由 `RunActor` 调 `applyeval.EvalReadyWorker` 动态求值后填入 `StartOrResumeReq.Worker.Tolerations`）；
  2. **`MergeActor`（共享协议 `internal/actor/merge/types.go` + 线上生成版 `internal/actor/gen/merge` + `internal/actor/run` 流式入队侧）**：
     - `merge.EnqueueCandidateReq` 与持久化排队票据 `CandidateTicket`（`internal/actor/merge/types.go`）新增 `Tolerations []string`；
     - `RunActor` 流式合并（`run_actor.go:3126-3153`）：① 在 `areMergeBaseDepsSucceeded`（`run_actor.go:6952-6991`）中通过 `readCtyStringAttr(mergeNode.Config, "tolerations_expr")` 解析引用块并入必等前置依赖（防止引用了上游候选 `worker` 输出的 `tolerations` 抢跑求值失败）；② 调用 `applyeval.EvalMergeBase` 取得 `mat.Tolerations`，并在第 `3148-3153` 行 `diverge` 节点覆盖分支显式补齐 `mat.Tolerations = slices.Clone(overridden.Tolerations)`；③ 随 `EnqueueCandidateReq` 传入线上 `gen/merge`（`MergeActor`），`gen/merge/effects.go` 在 `ClaimSlotReq` 中透传 `Tolerations: slices.Clone(ticket.Tolerations)` 与 `TaskKind: "merge"`；
  3. **`RunActor` `after` 链 `action` 步骤（覆盖 `TaskDispatcher` 与内联双路径、防热自旋退避与无死信 `OwnerActorType`）**：
     - `buildAfterStepRequest` 调 `applyeval.EvalAfterActionTolerations` 求值出当步 `Tolerations`，同步填入 `afterStepDispatch.tolerations` 与 `AfterStepTaskRequest.Tolerations`（覆盖 `run_actor.go:2368-2380` 的 `TaskDispatcher.DispatchAfterStep` 生产路径与 `go a.dispatchAfterStep` 单测回退路径）；
     - **废弃无租约裸选机（三态沙箱需求映射）**：`executeAfterStepTask` 改用 `SlotManager.ClaimSlot` 申请租约键 `fmt.Sprintf("after-action/%s/%s/e%d/s%d", runID, hostCanon, epoch, stepIndex)`，固定填 `OwnerActorType: registry.EphemeralSyncOwnerActorType`（`"TaskDispatcher"`）、`OwnerActorID: runID`、`RunID: runID`、`NodeAddr: hostCanon`、`TaskKind: "action"`、`Tolerations: tolerations`；沙箱需求按三态映射：① `Sandbox.Runtime == ""`（`git_push`/`github_pr` 及合成空沙箱单测）→ `RequireHostSandbox: false, RequiredArch: ""`, 默认最小资源地板；② `Sandbox.Runtime == "host"` → `RequireHostSandbox: true, RequiredArch: ""`, `SchedulerDemandFor(Sandbox)`；③ 容器运行时 → `RequireHostSandbox: false, RequiredArch: req.RequiredArch`, `SchedulerDemandFor(Sandbox)`；
     - **带退避 `QUEUED_SLOT` 防热自旋重试（严禁零延迟递归/自旋）**：若 `ClaimSlot` 返回 `Granted == false`，`AfterStepResultNotification` 标记 `SlotQueued: true, RetryAfter: claimResp.RetryAfter, RetryReason: claimResp.Reason`；`RunActor.OnAfterStepResult` 将 `AfterStepRecord.Status` 置为 `node.StatusQueuedSlot`、清除 `step.DispatchInFlight = false`、记录 `step.NextSlotRetryAt = now.Add(clampSlotRetry(notice.RetryAfter))`（基于 `registry.DefaultClaimRetryInterval`），**严禁在此分支调用 `wakeReconcileAsync` 或同步 `a.Reconcile`**（改为注册退避定时器，且若步骤此前已是 `StatusQueuedSlot` 则抑制重复节点状态事件防风暴）；`planAfterStepsForHostLocked`（`after_chain.go:941`）遇到 `StatusQueuedSlot` 时，仅当 `!step.DispatchInFlight`（配 `DispatchStartedAt` 超时自愈）且 `!now.Before(step.NextSlotRetryAt)` 时置 `step.DispatchInFlight = true` 重新派发（重试期间保持 `StatusQueuedSlot` 不改回 `StatusRunning`）；
     - **即用即放与全路径取消清理**：拿到租约后将 `act.req.ProcessID = claimResp.ProcessID`、`act.req.AllocatedDevices = claimResp.AllocatedDevices`，在 `ExecuteAction` 返回后**无条件 `defer SlotManager.ReleaseSlot`**；若宿主节点或 Run 在 `AfterSteps` 含 `QUEUED_SLOT` 期间遭遇 `DeleteRun`、`PauseRun(immediate)`、`RerunNode` 或返工重置 `rec.AfterSteps = nil`（`run_actor.go:7638,7668,7688,7707,8835,9280`），同步调用 `ReleaseSlot` 释放 `after-action/<run>/<host>/e<epoch>/s<step>` 排队项；
  4. **`RunActor` 轮询型 `trap`（`probe` / `github_pr`）（`internal/actor/run/{after_chain_poll,task_dispatcher}.go`）**：
     - `buildTrapPollRequest` 调 `applyeval.EvalPollTrapTolerations` 求值出 `Tolerations` 并同步填入 `trapPollAction.tolerations` 与 `TrapPollTaskRequest.Tolerations`；
     - `pollTrapOnce` 签名扩展接收 `token time.Time` 与 `tolerations []string`，改用 `SlotManager.ClaimSlot`（租约键 `fmt.Sprintf("after-trap/%s/%s/e%d/s%d/t%d", req.RunID, req.HostNodeAddr, req.Epoch, req.StepIndex, token.UnixNano())`，`OwnerActorType: registry.EphemeralSyncOwnerActorType`，`OwnerActorID: req.RunID`，`RunID: req.RunID`，`NodeAddr: req.HostNodeAddr`，`TaskKind: "trap_poll"`，`NoQueue: true`，`Tolerations: tolerations`；沙箱需求同上三态映射）；
     - 若 `Granted == false`，直接返回可重试未就绪结果（`RunActor` 清除 `PollInFlight` 等待下一轮 `poll_interval` 周期重试，不入持久队列、不污染 `ActiveDrain`）；若 `Granted == true`，在 `PollTrap` 完成后**无条件 `defer SlotManager.ReleaseSlot`**。
- **严禁触碰的禁区**：
  - **严禁**修改 `internal/server/*`、`internal/mcpserver/*`、`internal/cli/*` 或 `web/*`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/actor/node/actor.go`、`node_test.go` | `ClaimSlotReq` 传入 `Tolerations: spec.Worker.Tolerations`、`TaskKind: "worker"` |
| Modify | `internal/actor/merge/types.go`、`internal/actor/gen/merge/{domain,effects,merge_test}.go` | `EnqueueCandidateReq.Tolerations`、排队票据持久化 `Tolerations`、线上 `gen/merge` `ClaimSlotReq` 传入 `Tolerations` 与 `TaskKind: "merge"`（不动老包手写状态机） |
| Modify | `internal/actor/run/types.go`、`run_actor.go`、`after_chain.go`、`after_chain_poll.go`、`task_dispatcher.go` | `RunActor.Options.SlotManager` 与 **`TaskDispatcherOptions.SlotManager`** 双路径注入、`AfterStepTaskRequest.Tolerations`、`TrapPollTaskRequest.Tolerations`、`areMergeBaseDepsSucceeded` `tolerations_expr` 前置门控、`diverge` `mat.Tolerations` 覆盖拷贝、`after` `action` 带退避 `QUEUED_SLOT` 重试与取消释放、`poll_trap` `NoQueue: true` 占槽即放 |
| Modify | `internal/actor/run/run_actor_test.go`（或新建 `after_taints_test.go`） | 全链路上游动态输出 → `worker`/流式 `merge`/`diverge merge`/`action`/`poll_trap` 污点调度、耗时 `action` 防提前误报 `drained`、同步/异步双模式下全员污点 `action` `QUEUED_SLOT` 零自旋退避与取消释放单测 |
| Modify | `internal/cli/server_cmd.go` | 将已有 `regStub` 同时赋给 `run.Options.SlotManager` 与 `NewDefaultTaskDispatcher` 的 `TaskDispatcherOptions.SlotManager` |

---

## 3. 保姆级 TDD 执行步骤

### Step 1（Red）：编写失败单测

1. **`internal/actor/node/node_test.go` & `internal/actor/gen/merge/merge_test.go`**：
   - 断言 `NodeActor` 与线上 `gen/merge` `MergeActor` 调用 `fakeSlotManager.ClaimSlot` 时准确携带 `Tolerations` 与 `TaskKind`（`"worker"` / `"merge"`）。
2. **`internal/actor/run/after_taints_test.go`**：
   - **场景 A（防提前排干核心回归）**：Worker `w1` 完成宿主 `worker.build` 主任务释放主槽位后，进入耗时 `after = [action.tool.deploy]`；在 `ExecuteAction` 阻塞执行期间，向 `w1` 打上 `["upgrading"]` 污点——断言此时 `w1.ActiveSlots == 1`（**绝不提前发出 `drained` 事件**！），直到 `ExecuteAction` 返回触发 `ReleaseSlot` 后，`w1.ActiveSlots` 才从 `1 -> 0` 并精确发出 1 条 `drained` 事件！
   - **场景 B（全员打污点时 `action` 零自旋退避排队、取消释放与解封自愈）**：集群唯一机器 `w1` 被打上 `["maint"]`，在同步模式（`TaskDispatcher == nil`）下派发未容忍该污点的 `action.git_push.push`——断言不会递归栈溢出或重复刷事件，step 稳定停在 `QUEUED_SLOT`（`NextSlotRetryAt > now`）；验证 `PauseRun(immediate)` / `DeleteRun` 会主动从 `ProcessRegistryActor.PendingQueue` 释放该排队项；在未取消场景下推进虚拟时钟越过 `NextSlotRetryAt` 并清空 `w1` 污点后调用 `Reconcile`，`action.git_push.push` 自动获槽成功（且 `task_started` 事件携带非空 `run_id` 与 `node_addr`），Run 转为 `SUCCEEDED`！
   - **场景 C（运行期动态容忍度 + 流式 `merge` 前置等待 + `diverge` 覆盖）**：上游 `worker.plan_target` 输出 JSON `{"taint": "canary-zone"}`，下游 `worker.exec`、流式 `merge.join`（含 `diverge` 覆盖 `merge.tolerations`）、`action.tool.verify` 与 `trap.probe.check` 的 `tolerations` 引用该运行期输出，确认 `merge.join` 等到 `worker.plan_target` 完成后再求值 `EvalMergeBase` 并成功穿透 `["canary-zone"]` 专用 Worker 完成执行！

运行红灯验证：
```powershell
go test ./internal/actor/node/... ./internal/actor/gen/merge/... ./internal/actor/run/... -count=1
```

---

### Step 2（Green）：完成三处 Actor 接线与 `after` 槽位闭环

1. 在 `RunActor.Options` 与 `TaskDispatcherOptions` 中同步定义可选 `SlotManager AfterSlotManager`（包含 `ClaimSlot` 与 `ReleaseSlot`；当 `SlotManager == nil` 时平滑回退旧 `ProcessLister` + `corespec.ToleratesAll` 过滤逻辑，保证全仓存量 `RunActor` 单测 **0 改动全绿**；生产 `server_cmd.go` 与新测试在两处均注入真实 `ProcessRegistryActor` / `regStub`）。
2. 在 **`planAfterStepsForHostLocked`**（`after_chain.go:941`）中：除 `case node.StatusPending:` 外，对 `case node.StatusQueuedSlot:` 校验 `!afterDispatchStillInFlight(step, now) && !now.Before(step.NextSlotRetryAt)` 后置 `step.DispatchInFlight = true`、`step.DispatchStartedAt = now` 重入派发，且保持 `step.Status = node.StatusQueuedSlot` 不翻回 `StatusRunning`；在 `OnAfterStepResult` 的 `SlotQueued: true` 分支严禁调用 `wakeReconcileAsync` 或递归 `a.Reconcile`。

---

### Step 3（Verify）：全套验收命令

```powershell
gofmt -s -w internal/actor/node internal/actor/merge internal/actor/run internal/cli
go vet ./...
go test ./... -count=1
```
