# 分片 210：纯资源驱动调度改革与多维扣账属性测试

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 F（异构插件 `ProcessExecutor`、Outbox/决策、纯资源调度与 UDS 网关）
> **前置依赖**：`206`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  严格按设计文档 4.6 节与铁律 12，将调度器从固定并发槽位升级为**纯资源驱动调度**，并补齐多维扣账属性测试：
  1. **`--max-concurrency` 默认值改为 `0`**：未显式限制并发数时，由 CPU/内存/GPU 多维资源账本主导准入；
  2. **最小显式计费地板（`nib/sched/units.go`）**：为未声明或声明极小资源需求的任务强制施加 `50m CPU / 64 MiB` 最小显式计费地板，防止零成本任务无限挤占节点；
  3. **系统句柄护栏 `DefaultSafetyMaxLeases = 256`**：作为单节点最大并发租约硬护栏（兼容既有 TLA+ `WorkerMaxSlots` 抽象，严禁设为 `math.MaxInt32`）；
  4. **未上报硬件容量时的乘法解耦（`nib/actor/registry/domain/scheduler.go:40`）**：同步引入 `DefaultFallbackCapacityUnits = 10` 解耦未上报硬件容量时的容量兜底乘法，防止 `256` 护栏被直接乘进兜底 CPU/RAM 容量导致账本失真；
  5. **Go 多维扣账属性测试（`nib/actor/registry/domain/scheduler_prop_test.go`）**：
     - 穷举 **10,000+ 随机操作序列**（混合 `Register`、`Claim`、`ReleaseFreed`、`ReleaseReservation`、`ReleaseClosed`、心跳掉卡、污点/容忍度、`SupportedExecutors` 变更、边界零资源请求与满载排队）；
     - 每一步强制断言不变量：① 已分配 CPU/RAM/GPU 恒 ≥ 0 且 ≤ 节点总容量；② 所有任务释放后各维度资源 100% 归零（零漂移）；③ 单节点活跃租约数恒 ≤ `DefaultSafetyMaxLeases`（256）；④ `SupportedExecutors` 硬筛选零越界分配；⑤ `50m / 64 MiB` 最小计费地板恒生效。
- **严禁触碰的禁区**：
  - **铁律 12**：严禁将并发上限粗暴设为 `math.MaxInt32`，严禁在落地 `DefaultSafetyMaxLeases = 256` 时漏掉 `DefaultFallbackCapacityUnits = 10` 或 `50m / 64 MiB` 最小计费地板；
  - 严禁破坏 `ProcessRegistry` 既有 TLA+ 形式化证明与 `proofs.lock.json`；
  - `nib/actor/registry/domain` 必须持续通过 `hookspurity` 零告警。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/sched/units.go` | 新增 `50m CPU / 64 MiB` 最小显式计费地板常量与归一化逻辑 |
| Modify | `nib/actor/registry/domain/scheduler.go` | 落地 `DefaultSafetyMaxLeases = 256`、`DefaultFallbackCapacityUnits = 10` 解耦未上报容量乘法 |
| Modify | `cmd/nib/worker_cmd.go`、`internal/cli/worker_cmd.go`（如适用） | `--max-concurrency` 默认值切换为 `0`（纯资源驱动模式） |
| Create | `nib/actor/registry/domain/scheduler_prop_test.go` | 10,000+ 随机序列多维扣账、`SupportedExecutors`、计费地板与 256 护栏属性测试 |

---

## 3. 核心契约与验收标准

1. `go test ./nib/actor/registry/domain/... -run TestSchedulerProperty -count=1` 跑满 10,000+ 随机序列，资源扣账与释放归零零漂移。
2. 未上报硬件容量节点按 `DefaultFallbackCapacityUnits = 10` 计算兜底容量，不与 `DefaultSafetyMaxLeases = 256` 产生乘法放大。
3. `go run ./cmd/hookspurity ./nib/...` 零告警；`scripts/verify-tla.sh` 全绿。
4. 门禁验收：`go run scripts/check-go-quality.go` 全绿。
