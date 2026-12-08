# 分片 146：`NodeActor`、`MergeActor` 与 `RunActor`（`after` 动作及轮询 `trap` 占槽/释放）全链路 `tolerations` 调度接线

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [worker-taints-tolerations-and-lifecycle-events-design.md](./worker-taints-tolerations-and-lifecycle-events-design.md) §2.2、§2.3。
> **前置依赖**：`144`（全块 `applyeval` `tolerations` 动态求值）、`145`（`ProcessRegistryActor` `ClaimSlotReq.{Tolerations,TaskKind,NoQueue}` 与 `UpdateTaints`）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：将任务级动态求值出的 `Tolerations` 与统一的 `ClaimSlot` / `ReleaseSlot` 槽位生命周期打通至全部 4 类落 Worker 执行的任务入口：
  1. **`NodeActor`（`internal/actor/node`）**：
     - `ClaimSlotReq` 填充 `Tolerations: slices.Clone(spec.Worker.Tolerations)` 与 `TaskKind: "worker"`（`worker`、`dynamic_worker` 实例与 `serialized_worker` 实例已由 `RunActor` 调 `applyeval.EvalReadyWorker` 动态求值后填入 `StartOrResumeReq.Worker.Tolerations`）；
  2. **`MergeActor`（`internal/actor/merge` + `internal/actor/run` 入队侧）**：
     - `merge.EnqueueCandidateReq` 与持久化排队票据 `MergeTicket`（及 `contracts/actors/merge_spec.go` 无需改动，因为票据负载在 `merge/domain` 或持久化票据结构内；先核实 `internal/actor/merge/types.go`）新增 `Tolerations []string`；
     - `RunActor` 调 `applyeval.EvalReadyMerge` 后将 `mat.Tolerations` 传入 `EnqueueCandidateReq`，`MergeActor` 在 `ClaimSlotReq` 中透传 `Tolerations: slices.Clone(ticket.Tolerations)` 与 `TaskKind: "merge"`；
  3. **`RunActor` `after` 链 `action` 步骤（`internal/actor/run/{after_chain,task_dispatcher,run_actor}.go`）**：
     - `buildAfterStepRequest` 调 `applyeval.EvalAfterActionTolerations` 求值出当步 `Tolerations` 附入 `afterStepDispatch`；
     - **废弃无租约裸选机**：`executeAfterStepTask` 改用 `SlotManager.ClaimSlot` 申请租约键 `fmt.Sprintf("after-action/%s/%s/e%d/s%d", runID, hostCanon, epoch, stepIndex)`（`TaskKind: "action"`，`Tolerations: act.tolerations`；若 `act.req.Action.Type == "tool"` 且携带 `Sandbox` 则按 `sandboxspec.SchedulerDemandFor(act.req.Sandbox)` 填入 CPU/Memory/Devices/Constraints/Affinities/RequireHostSandbox，否则使用默认最小 floor）；
     - **无可用机器时排队重试而非报错**：若 `ClaimSlot` 返回 `Granted == false`（如所有机器均打了该 `action` 未容忍的污点或满载），`AfterStepResultNotification` 标记 `SlotQueued: true, RetryReason: claimResp.Reason`；`RunActor.OnAfterStepResult` 将该 `AfterStepRecord.Status` 置为 `node.StatusQueuedSlot`（写入 `ErrorMessage` 便于观测排队原因，绝不将 Run 置为 `FAILED`！），并在下一轮 `Reconcile` 中继续尝试派发 `QUEUED_SLOT` 的 `action` 步骤！
     - **即用即放与取消清理**：`executeAfterStepTask` 拿到租约后将 `act.req.ProcessID = claimResp.ProcessID`、`act.req.AllocatedDevices = claimResp.AllocatedDevices`，在 `ExecuteAction` 返回后**无条件 `defer SlotManager.ReleaseSlot`**；若宿主节点在 `QUEUED_SLOT` 期间遭遇 `DeleteRun`、`PauseRun(immediate)` 或 `RerunNode`/返工重置，同步调用 `ReleaseSlot` 释放该排队项；
  4. **`RunActor` 轮询型 `trap`（`probe` / `github_pr`）（`internal/actor/run/{after_chain_poll,task_dispatcher}.go`）**：
     - `buildTrapPollRequest` 调 `applyeval.EvalPollTrapTolerations` 求值出 `Tolerations`；
     - `pollTrapOnce` 改用 `SlotManager.ClaimSlot`（租约键 `fmt.Sprintf("after-trap/%s/%s/e%d/s%d/t%d", req.RunID, req.HostNodeAddr, req.Epoch, req.StepIndex, token.UnixNano())`，`TaskKind: "trap_poll"`，`NoQueue: true`，`Tolerations: tolerations`；`trap "probe"` 按 `req.Sandbox` 计算 `SchedulerDemandFor`）；
     - 若 `Granted == false`（无可用未封锁机器），返回可重试错误（`RunActor` 清除 `PollInFlight` 等待下一轮 `poll_interval` 周期重试，不入持久队列也不污染 `ActiveDrain`）；若 `Granted == true`，在 `PollTrap` 完成后**无条件 `defer SlotManager.ReleaseSlot`**。
- **严禁触碰的禁区**：
  - **严禁**修改 `internal/server/*`、`internal/mcpserver/*`、`internal/cli/*` 或 `web/*`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/actor/node/actor.go`、`node_test.go` | `ClaimSlotReq` 传入 `Tolerations: spec.Worker.Tolerations`、`TaskKind: "worker"` |
| Modify | `internal/actor/merge/types.go`、`actor.go`、`merge_test.go` | `EnqueueCandidateReq.Tolerations`、排队票据持久化 `Tolerations`、`ClaimSlotReq` 传入 `Tolerations` 与 `TaskKind: "merge"` |
| Modify | `internal/actor/run/types.go`、`run_actor.go`、`after_chain.go`、`after_chain_poll.go`、`task_dispatcher.go` | `RunActor` 注入 `SlotManager`（复用 `ProcessRegistryActor` 客户端桩，`server_cmd.go` 若已有 `ProcessLister` 同步适配接口），`after` `action` `QUEUED_SLOT` 重试与释放、`poll_trap` `NoQueue: true` 单 Tick 占槽即放 |
| Modify | `internal/actor/run/run_actor_test.go`（或新建 `after_taints_test.go`） | 全链路上游动态输出 → `worker`/`merge`/`action`/`poll_trap` 污点调度、耗时 `action` 防提前误报 `drained`、全员污点时 `action` `QUEUED_SLOT` 等待 `untaint` 后自动恢复成功单测 |
| Modify | `internal/cli/server_cmd.go`（仅当 `RunActor` 选项需补绑 `SlotManager` 1 行接线时） | 将已有 `regStub` 同时赋给 `run.Options.SlotManager` |

---

## 3. 保姆级 TDD 执行步骤

### Step 1（Red）：编写失败单测

1. **`internal/actor/node/node_test.go` & `internal/actor/merge/merge_test.go`**：
   - 断言 `NodeActor` 与 `MergeActor` 调用 `fakeSlotManager.ClaimSlot` 时准确携带 `Tolerations` 与 `TaskKind`（`"worker"` / `"merge"`）。
2. **`internal/actor/run/after_taints_test.go`**：
   - **场景 A（防提前排干核心回归）**：Worker `w1` 完成宿主 `worker.build` 主任务释放主槽位后，进入耗时 `after = [action.tool.deploy]`；在 `ExecuteAction` 阻塞执行期间，向 `w1` 打上 `["upgrading"]` 污点——断言此时 `w1.ActiveSlots == 1`（**绝不提前发出 `drained` 事件**！），直到 `ExecuteAction` 返回触发 `ReleaseSlot` 后，`w1.ActiveSlots` 才从 `1 -> 0` 并精确发出 1 条 `drained` 事件！
   - **场景 B（全员打污点时 `action` 排队自愈）**：集群唯一机器 `w1` 被打上 `["maint"]`，宿主完成主任务后派发未容忍该污点的 `action.git_push.push`——断言该 step 进入 `QUEUED_SLOT`（Run 保持 `RUNNING` 不失败）；调用 `reg.UpdateTaints` 清空 `w1` 污点并触发下一轮 `Reconcile` 后，`action.git_push.push` 自动获槽执行成功，Run 转为 `SUCCEEDED`！
   - **场景 C（运行期动态容忍度）**：上游 `worker.plan_target` 输出 JSON `{"taint": "canary-zone"}`，下游 `worker.exec`、`merge.join`、`action.tool.verify` 与 `trap.probe.check` 的 `tolerations` 引用该运行期输出，成功穿透被打上 `["canary-zone"]` 污点的专用 Worker 完成执行！

运行红灯验证：
```powershell
go test ./internal/actor/node/... ./internal/actor/merge/... ./internal/actor/run/... -count=1
```

---

### Step 2（Green）：完成三处 Actor 接线与 `after` 槽位闭环

1. 在 `RunActor` `Options` 定义最小消费者接口 `AfterSlotManager`（包含 `ClaimSlot` 与 `ReleaseSlot`；为兼容存量只注入了 `ProcessLister` 而未注入 `AfterSlotManager` 的旧单测，当 `AfterSlotManager == nil` 时平滑回退旧 `ProcessLister` + `corespec.ToleratesAll` 过滤逻辑，生产 `server_cmd.go` 与新测试一律注入真实 `ProcessRegistryActor` / `regStub`！——这一招可确保全仓数百个存量 `RunActor` 单测 **0 改动全绿**！）。
2. 在 `advanceAfterChainLocked`（`after_chain.go:987`）中：除 `case node.StatusPending:` 外，对 `case node.StatusQueuedSlot:`（且当前无在途并发派发标记 `step.DispatchInFlight`）同样允许重入派发尝试！

---

### Step 3（Verify）：全套验收命令

```powershell
gofmt -s -w internal/actor/node internal/actor/merge internal/actor/run internal/cli
go vet ./...
go test ./... -count=1
```
