# 分片 066：`ProcessRegistryActor` 多维资源调度器、GPU 软保护与队首排空预留防饿死

## 1. 目标与边界

1. 升级 `internal/actor/registry`：将原本只看 `ActiveSlots < MaxConcurrency` 的一维分配器全面切换至 `058`–`059` `wontonsched` 多维账本（同时保留 `MaxConcurrency` 作为单进程最大任务数安全上限）。
2. 为 `sofa server` 新增 `--scheduler-alg` 参数（`"binpack"` 默认 | `"spread"`），在 `ClaimSlot` 中综合执行硬约束过滤、CPU/内存余量判定、`DeviceAccounter` 选卡、亲和度加权、GPU 软保护扣分与装箱/分散打分。
3. 实现 **FIFO 队首单机排空预留（Head-of-Line Drain Reservation）**：防止高规格或多卡大任务被源源不断的小任务插队饿死。

**前置依赖**：`059`, `061`, `064`, `065`。

---

## 2. 涉及包与文件清单

- `internal/actor/registry/{types.go,actor.go,scheduler.go,registry_test.go}`
- `internal/actor/node/actor.go`、`internal/actor/merge/actor.go`（从节点绑定的 `SandboxConfig` 构造完整多维 `ClaimSlotReq`）
- `internal/cli/{server_cmd.go,server_cmd_test.go}`（新增 `--scheduler-alg=binpack|spread`）

---

## 3. 实现细则与防坑约束

1. **单任务多维需求汇总公式（`scheduler.go`）**：
   - 主沙盒 CPU：显式设置了 `sandbox.resources.cpus` 则按 `ParseMilliCPU` 取值，否则取保底 `DefaultFloorMilliCPU`（`500` 毫核）；
   - 主沙盒内存：显式设置了 `sandbox.resources.memory` 则按 `ParseMemoryBytes` 取值，否则取保底 `DefaultFloorMemoryBytes`（`1 GiB`）；
   - 嵌套引擎叠加：若 `sandbox.container_nesting != nil && sandbox.container_nesting.resources != nil`，将其显式声明的 `cpus` / `memory` 累加至上述总额（`container_nesting.resources` 未填项不重复加保底）；
   - 向后兼容兜底：对于测试或旧调用方未上报 `AllocatableMilliCPU`（值为 `0`）的内存桩 Worker，自动按 `MaxConcurrency * (DefaultFloorMilliCPU, DefaultFloorMemoryBytes)` 折算虚拟容量，保证既有全量单测平滑兼容。
2. **显式任务归属元数据、6 维淘汰漏斗计数与队首单机预留状态机（Drain Reservation 防饿死）**：
   - **显式归属字段（供 `067` 精准深链跳转，禁止硬解析 `LeaseKey`！）**：`ClaimSlotReq`、`SlotLease`、`PendingClaim` 与 `DrainReservation` 均新增可选字段 `RunID string`（`json:"run_id,omitempty"`）与 `NodeAddr string`（`json:"node_addr,omitempty"`）：`NodeActor` 传入 `(runID, canonicalAddr)`，`MergeActor` 传入 `(ticket.RunID, ticket.MergeNodeAddr)`（因 `MergeActor` 的 `LeaseKey` 格式为 `merge/<sha256>/<req_id>/a<n>` 不含 `run_id` 与节点地址，必须显式携带！）；同时 `SlotLease` 持久化其占用的 `MilliCPU`、`MemoryBytes` 与 `DeviceIDs`；
   - **6 维淘汰漏斗统计（`PlacementRejections`）**：每次 `ClaimSlot` 未能立即分配时，在遍历候选进程过程中统计各阶段淘汰节点数：
     ```go
     type PlacementRejections struct {
         UnhealthyOrDead int `json:"unhealthy_or_dead,omitempty"`
         HostDisabled    int `json:"host_disabled,omitempty"`
         Constraint      int `json:"constraint,omitempty"`
         CPUMemory       int `json:"cpu_memory,omitempty"`
         Device          int `json:"device,omitempty"`
         ActiveDrain     int `json:"active_drain,omitempty"`
     }
     ```
     将该结构保存在 `PendingClaim.LastRejections` 中，并将非零项浓缩格式化进 `ClaimSlotResp.Reason`（如 `"queued (#1): 2 constraint mismatch, 1 insufficient device"`），使上游节点无需改协议也能展示排队根因；
   - 在 `ProcessRegistryActor` 持久状态中维护等待队列 `PendingQueue []PendingClaim`（按首次请求时间 FIFO 排序，含请求资源 `MilliCPU`/`MemoryBytes`/`RequestedDevices` 与 `LastRejections`；`ReleaseSlot` 或超时未续检自动移除）及至多 1 条活跃预留 `ActiveDrain *DrainReservation{ LeaseKey, RunID, NodeAddr, TargetProcessID, MilliCPU, MemoryBytes, RequestedDevices, ReservedAt }`：
     1. 当某请求 `R` 调用 `ClaimSlot` 当前无任何 `HEALTHY` 机器立即可放时：
        - 检查全集群是否存在至少 1 台 `HEALTHY` 机器在**空载（仅看总可分配容量、全部健康显卡与硬约束）**下能容纳 `R`；
        - **若全集群无机器总容量能容纳 `R`**：返回 `Granted: false, Reason: "insufficient cluster capacity: ... (<funnel summary>)"`，且**不进入排空预留**（绝不阻塞后续能跑的小任务！）；
        - **若有机器总容量能容纳**：将 `R` 加入 `PendingQueue`；若当前 `ActiveDrain == nil` 且 `R` 位于可满足等待项队首，按最高静态亲和度挑定 1 台目标机器 `W_target` 建立 `ActiveDrain`；
     2. 当其他新任务 `S`（`S.LeaseKey != ActiveDrain.LeaseKey`）尝试调往 `W_target` 时：仅当分配 `S` 后 `W_target` 剩余空闲资源 + 即将无需占用的设备**不会推迟或破坏** `ActiveDrain`（即扣除在途 + `S` + `ActiveDrain` 仍装得下）时才允许 `S` 上车，否则累加 `ActiveDrain` 淘汰计数并跳过 `W_target` 派往其他机器或等待；
     3. 若 `W_target` 变为 `SUSPECT`/`DEAD`、或队首任务已在其他刚释放的机器成功拿到租约、或调用方取消（`ReleaseSlot`）/ 超过 `30s` 未再发起 `ClaimSlot` 重试，立即清除或重新选定 `ActiveDrain`。
3. **历史 `DEAD` 进程记录有界自动淘汰（防长跑状态与 `067` 观测接口无限膨胀）**：
   - 算力进程重启后会旋转新 `process_id`；为防止长期运行的集群在 `state.Processes` 中永久堆积成百上千条含 GPU 明细的历史 `DEAD` 记录，在巡检标记 `StatusDead` 及 `RegisterProcess` 时执行有界清理：自动移除死亡超过 `24h` 的 `DEAD` 记录，且按最近死亡时间至多保留最新 `32` 条 `DEAD` 记录（刚刚变为 `DEAD` 的 `process_id` 在淘汰前仍能正常拦截旧进程延迟到达的心跳触发 `FenceRequired: true`）。

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/actor/registry/registry_test.go`**：
  - **多维扣减与保底测试**：`8` 核 `16 GiB` 机器跑 2 个 `4` 核 `8 GiB` 任务即满载拒绝第 3 个；未填 `resources` 的任务精确按 `0.5` 核 + `1 GiB` 扣减，且含 `container_nesting.resources { cpus = "2", memory = "4g" }` 时按累加值 `2.5` 核 + `5 GiB` 扣减；
  - **GPU 软保护与 BinPack/Spread 对比**：验证默认 `binpack` 下小任务紧凑装入同一台纯 CPU 机，避开空闲 4 卡 GPU 机；
  - **防饿死排空预留端到端测试**：1 台 4 卡机当前跑着 2 个单卡任务（剩 2 卡空闲），此时队首排入 1 个 **4 卡大任务**（暂不可放，触发排空预留），紧接着又涌入 3 个单卡小任务——断言这 3 个后来的单卡小任务全部被拦截不许抢占剩余 2 卡，一旦前 2 个存量单卡任务 `ReleaseSlot`，4 卡大任务立即 `Granted: true` 拿到全部 4 张卡！
  - **超集群上限不阻塞与 6 维淘汰漏斗测试**：排入 1 个 `8` 卡任务（而全集群最大机器只有 `4` 卡），断言其不建立 `ActiveDrain` 且 `Reason` 准确反映 `device` 维度淘汰数，后续单卡小任务照常在 4 卡机上顺畅分配；验证 `NodeActor` 与 `MergeActor` 申请租约时均正确透传显式 `RunID` 与 `NodeAddr`。
