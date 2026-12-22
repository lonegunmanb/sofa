# 阶段十六（Stage 16）开发总纲：`nib worker` 优雅关机与任务级热迁移（`264`–`272`）

> **关联 Issue**：[#160](https://github.com/lonegunmanb/sofa/issues/160)
> **面向下游开发与 QC Agent 的强制阅读说明（NON-NEGOTIABLE）**：
> - 阶段十六（Stage 16）的核心目标，是在 `nib` 工作面原生实现 **`nib worker` 收到 `SIGINT` / `SIGTERM` 时的优雅关机与任务级热迁移协议**（Graceful Shutdown & Live Task Evacuation），并在确认关机后自动将成功暂停的任务重调度至其他健康 worker（或在单机重启场景下进入 `QUEUED_SLOT` 等待新 worker 上线无缝续跑），同时严格隔离手动暂停、#149 全局 `SystemPause` 与 #150 `E-Stop`。
> - 在为任一切片执行 `/speckit-specify`、`/speckit-plan`、`/speckit-tasks` 或编写代码之前，必须逐字通读本总纲、总体设计真源 [worker-graceful-shutdown-and-evacuation-design.md](./worker-graceful-shutdown-and-evacuation-design.md) 以及对应编号分片蓝图（`264`–`272`）。

---

## 一、 十条 Coding Agent 实施铁律（违反任意一条立即拒绝合入）

1. **严格遵守 `.golangci.yml` 复杂度硬门禁**：所有新增或修改的生产 Go 函数必须满足 **`funlen <= 80`、`gocognit <= 30`**，严禁添加无充分理由的 `//nolint`。
2. **死守 `nib/` 依赖边界（`[NIB001]` / `[NIB002]`）**：`nib/...`（含 `_test.go`）严禁导入 `sofa/internal/...`、`sofa/cmd/...`、`sofa/tools/...`；分布式与嵌入式部署下对 #149 全局暂停的隔离，通过 `ProcessRegistryActor` 工作面 `AutoResumeBlocked` 锁存 + `PauseSourceManual` 单调升级实现，绝不反向依赖 `sofa`。
3. **死守 `hookspurity`（`HP001`–`HP005`）纯度铁律**：`nib/actor/registry/domain`、`nib/actor/task/domain` 与 `nib/worker/gen/workerstate/domain` 严禁出现 `sync`、`go`、`chan`、`context`、`os`、`net`、`nib/turnrt`、`time.Now()`、`uuid.New()` 或包级可变变量。
4. **死守不新增 `ProcessStatus` 枚举与免标 `DEAD` 铁律**：`ProcessRegistryActor` 继续沿用 `HEALTHY` / `SUSPECT` / `DEAD` 三态枚举；系统保留污点 `nib.system/shutting-down` 禁止被外部 `untaint` 清除；当携带该污点且 `ActiveSlots == 0` 时（无论处于 `HEALTHY` 还是 `SUSPECT`），通过 `ArchiveShutdownWorker` 及探活分支**静默归档**免标 `DEAD`；排空中途若仍有 `ActiveSlots > 0` 发生真实崩溃失联，仍必须按常规探活兜底转 `DEAD`。
5. **死守“先 `POST /pause_task`、后 `TaskActor.PauseTask`”时序铁律**：`TaskActor` 永不主动调用 worker，且 `TaskActor.PauseTask` 会立即释放租约导致后续 `Checkpoint()` 失败；因此 `EvacuationCoordinator` 必须在异步协程中**先调用 `Workers.PauseTask`（`POST /pause_task`）等待协作 checkpoint 落盘，再调用 `Tasks.PauseTask(Source=evacuation)`**，严禁在 PubSub handler 同步阻塞或颠倒顺序。
6. **死守暂停归属隔离（Provenance）铁律**：疏散暂停（`PauseSourceEvacuation`）**绝不触碰**原本已 `PAUSED`、`WAITING_HUMAN`、`DECISION_ANSWERED` 或终态的任务；排空期间若叠加人工手动暂停、#149 全局 `SystemPause` 或 #150 `E-Stop`，归属必须单调升级且**绝不被关机完成事件误恢复**。
7. **死守无默认超时、子进程组隔离与二次信号强退铁律**：`daprhost` 必须为托管子进程配置独立进程组（Unix `Setpgid: true` / Windows `CREATE_NEW_PROCESS_GROUP`），防止首次 `Ctrl+C` 直接杀死 `daprd`；首次 `SIGINT` / `SIGTERM` 进入无限等待协作暂停（期间保持心跳、回调 HTTP 与 `daprd` 存活，本地拒接新单）；二次 `SIGINT` / `SIGTERM` 立即强退（不发 `worker.shutdown_completed`）。
8. **死守 `TaskWorker` 单一非 I/O 控制锁 `w.mu` 与 `selfFence` 停机守卫铁律**：`OnBeginShutdown`、在途任务快照及所有 4 处 `w.active` 归零唤醒（`notifyDrainedLocked`）必须在 `w.mu` 内原子完成；`selfFence` 在 `Draining == true` 时严禁再调用 `RegisterOnce`；PubSub 发布与 I/O 严禁持锁执行。
9. **死守生成产物零手改与状态空间红线**：严禁手改 `*.gen.go` 与 `verification/tla/generated/*.{tla,cfg}`；`ProcessRegistry <= 500k`、`WorkerState <= 100k`、`TaskWorkerCluster <= 200k`；`WorkerShuttingDown[w]` 约束为 `WorkerTainted[w]` 子集，严禁对外部信号/故障注入加 `WF_vars`，配套 `//go:build formal` 负向反例测试并刷新 `proofs.lock.json`。
10. **按片独立闭环交付**：每片严格控制在 `SWU <= 10`；优先完成 Phase 1（`264`–`271` 核心协议与形式化验证），再交付 Phase 2（`272` 可观测性与 CLI/WebUI 展示）。

---

## 二、 拓扑依赖图与 SWU 量化工作量预算总表（`264`–`272`，共 9 个微切片）

```mermaid
flowchart LR
    S264["264 ProcessRegistry\n关机污点保护、静默归档与 TLA+\n(SWU=10)"]
    S265["265 TaskActor\n疏散暂停归属与隔离语义\n(SWU=8)"]
    S266["266 TaskWorker\nDraining 状态机 + TLA+ 与排空\n(SWU=10)"]
    S267["267 daprhost 与 cmd/nib\n进程组隔离与双信号二次强退\n(SWU=9)"]
    S268["268 nib/server 基础设施\nPubSub、Dispatcher 与 AutoResume 锁存\n(SWU=8)"]
    S269["269 nib/server 疏散协调器\n异步 Pause 先行与无状态 Resume\n(SWU=9)"]
    S270["270 sofa 控制面适配\n嵌入式/分布式接线与 #149/#150 隔离\n(SWU=9)"]
    S271["271 Stage 16 总验收\n多机/单机混沌与形式化门禁\n(SWU=9)"]
    S272["272 Phase 2 可观测性\nWS/SEP-3415 事件与 CLI/UI\n(SWU=6)"]

    S264 --> S266 --> S267 --> S268 --> S269 --> S270 --> S271
    S264 --> S268
    S265 --> S269
    S264 --> S272
    S269 --> S272
```

### SWU 量化评估总表（全部 `SWU <= 10`，实测存量 LOC 校准，零 `*.go` 通配）

| 切片编号 | 蓝图文档 | 阶段 | C | B | L | S | G | SWU | 等级 | 前置依赖 |
| :---: | :--- | :-: | :-: | :-: | :-: | :-: | :-: | :-: | :-: | :---: |
| **`264`** | [264-registry-shutdown-taint-silent-archive-and-tla.md](./264-registry-shutdown-taint-silent-archive-and-tla.md) | Phase 1 | 2 | 1 | 2 | 3 | 2 | **10** | M | 无 |
| **`265`** | [265-task-evacuation-pause-provenance-and-isolation.md](./265-task-evacuation-pause-provenance-and-isolation.md) | Phase 1 | 2 | 2 | 1 | 3 | 0 | **8** | S | 无 |
| **`266`** | [266-worker-state-draining-tla-and-graceful-shutdown.md](./266-worker-state-draining-tla-and-graceful-shutdown.md) | Phase 1 | 3 | 2 | 1 | 2 | 2 | **10** | M | `264` |
| **`267`** | [267-nib-cli-dual-signal-and-shutdown-lifecycle.md](./267-nib-cli-dual-signal-and-shutdown-lifecycle.md) | Phase 1 | 2 | 2 | 2 | 3 | 0 | **9** | M | `266` |
| **`268`** | [268-nib-server-shutdown-wiring-and-dispatcher-draining.md](./268-nib-server-shutdown-wiring-and-dispatcher-draining.md) | Phase 1 | 2 | 3 | 1 | 2 | 0 | **8** | S | `264`, `267` |
| **`269`** | [269-nib-server-evacuation-coordinator.md](./269-nib-server-evacuation-coordinator.md) | Phase 1 | 3 | 2 | 1 | 3 | 0 | **9** | M | `265`, `268` |
| **`270`** | [270-sofa-control-plane-passthrough-and-pause-isolation.md](./270-sofa-control-plane-passthrough-and-pause-isolation.md) | Phase 1 | 2 | 2 | 2 | 3 | 0 | **9** | M | `269` |
| **`271`** | [271-stage16-end-to-end-chaos-and-formal-gate.md](./271-stage16-end-to-end-chaos-and-formal-gate.md) | Phase 1 | 2 | 2 | 0 | 3 | 2 | **9** | M | `270` |
| **`272`** | [272-shutdown-lifecycle-events-cli-and-webui.md](./272-shutdown-lifecycle-events-cli-and-webui.md) | Phase 2 | 2 | 2 | 1 | 1 | 0 | **6** | S | `264`, `269` |

---

## 三、 阶段验收总览（Phase 1 + Phase 2）

1. **多机热迁移闭环**：对运行任务的 `nib worker` 发送 `SIGINT`/`SIGTERM`，控制面立即加 `nib.system/shutting-down` 污点、不标 `DEAD`；`EvacuationCoordinator` 异步先发 `POST /pause_task` 等 worker 完成协作 checkpoint 落盘，再调 `TaskActor.PauseTask(Source=evacuation)` 释放租约；worker 退出并静默归档后，控制面自动 `ResumeTask` + `Dispatcher.TrackTask` + `Wake()` 调度至其他健康 worker 续跑；其他 worker 上的无关任务零受影响；
2. **单机重启无缝续跑**：单机模式下发 `SIGTERM`/`SIGINT` 优雅退出，任务进入 `QUEUED_SLOT`，新 worker 拉起后自动接管续跑；
3. **跨进程与嵌入式暂停隔离**：原本已手动暂停的任务、或在排空期间叠加手动暂停 / #149 全局 `SystemPause`（无论 `sofa server --dev` 嵌入式还是 `--nib-endpoint` 分布式）/ #150 `E-Stop` 的任务，绝不被自动误恢复；
4. **二次信号强退与崩溃兜底**：排空期间首次 `Ctrl+C` 不会误杀托管 `daprd`；二次发送 `SIGINT`/`SIGTERM` 立即强制退出；若排空中途因 `SIGKILL`/OOM 崩溃且 `ActiveSlots > 0`，仍按常规探活兜底转 `DEAD` 触发故障转移；
5. **形式化与质量门禁全绿**：`ProcessRegistry`、`WorkerState`、`TaskWorkerCluster` TLA+ 模型及负向反例测试全部通过并更新 `proofs.lock.json`；`hookspurity`、`nibboundary`、`-race`、`tests/arch` 与 `scripts/check-go-quality.go` 全绿。
