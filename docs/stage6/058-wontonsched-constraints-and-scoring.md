# 分片 058：移植 `internal/third_party/wontonsched` 约束/偏好求值器、容量判定与装箱打分内核

## 1. 目标与边界

1. 新建独立隔离包 `internal/third_party/wontonsched/`，放置完整 MPL-2.0 `LICENSE` 文本并在每个移植源码文件顶部保留 `// SPDX-License-Identifier: MPL-2.0` 与原始版权声明（源自 `openwonton/openwonton`），零外部重型依赖。
2. 实现纯内存计算模型：
   - 算力单位转换与 `CPUSet` 核号集合工具（CPU 统一使用**毫核整数 `MilliCPU int64`**，内存统一使用**字节整数 `MemoryBytes int64`**，解析 `"0.5"` → `500`、`"16g"` / `"1024MiB"` → 精确字节数）；
   - Nomad 风格 `Constraint` 与 `Affinity` 求值器（支持全部 10 种冻结操作符）；
   - 机器容量余量判定 `AllocsFit`、`ScoreFitBinPack`（紧凑装箱）与 `ScoreFitSpread`（均匀分散）归一化打分，以及纯 CPU 任务避让含健康 GPU 机器的软保护扣分（GPU Soft-Avoidance）。

**前置依赖**：无运行时耦合（纯标准库计算包，可独立验证）。

---

## 2. 涉及包与文件清单

- `internal/third_party/wontonsched/LICENSE`（MPL-2.0 原文）
- `internal/third_party/wontonsched/{units.go,cpuset.go,constraints.go,scoring.go}`（新增）
- `internal/third_party/wontonsched/{units_test.go,cpuset_test.go,constraints_test.go,scoring_test.go}`（新增）

---

## 3. 实现细则与防坑约束

1. **单位换算与默认保底常量（`units.go`）**：
   - 定义默认保底账本扣减常量：`DefaultFloorMilliCPU = 500`（`0.5` 核）、`DefaultFloorMemoryBytes = 1024 * 1024 * 1024`（`1 GiB`）；
   - `ParseMilliCPU(raw string) (int64, error)`：支持正整数/浮点数核数（如 `"4"` → `4000`、`"0.25"` → `250`，向上取整至至少 `1` 毫核）；
   - `ParseMemoryBytes(raw string) (int64, error)`：对齐 `sandbox` 内存单位（`b`、`k`/`kb`/`kib`、`m`/`mb`/`mib`、`g`/`gb`/`gib`，大小写不敏感，按二进制 1024 进制折算字节数，如 `"16g"` → `16 * 1024^3`）。
2. **`Constraint` 与 `Affinity` 10 种操作符精确语义（`constraints.go`）**：
   - 严禁属性名含 `${...}` 插值外壳；属性查找表接收扁平 `map[string]string`（如 `"os": "linux"`, `"arch": "arm64"`, `"memory.total": "68719476736"`, `"runtime": "podman,host"`, `"meta.pool": "gpu-ci"`）；
   - 支持操作符：
     - `"="` / `"!="`：精确字符串相等 / 不等；
     - `">"` / `">="` / `"<"` / `"<="`：优先尝试将两侧解析为容量字节（`ParseMemoryBytes`）或浮点数做数值比较，均无法解析为数值时回退字典序比较；
     - `"regexp"`：Go `regexp.Compile` 正则匹配；
     - `"set_contains"`：目标属性值按逗号分隔集合包含指定元素（用于匹配 `"runtime"` 等多值集合）；
     - `"version"`：语义化版本号约束匹配（如 `">= 1.2.0"`）；
     - `"is_set"` / `"is_not_set"`：属性键存在且非空 / 不存在或为空；
   - `Affinity.Weight` 范围强制校验在 `[-100, 100]`（非 0），求值返回加权归一化得分 `[-1.0, 1.0]`。
3. **容量判定、装箱/分散打分与 GPU 软保护（`scoring.go`）**：
   - `AllocsFit(allocatable, used, req ResourceTuple) bool`：严格校验 `used.MilliCPU + req.MilliCPU <= allocatable.MilliCPU` 且 `used.MemoryBytes + req.MemoryBytes <= allocatable.MemoryBytes`；
   - 移植 OpenWonton `ScoreFitBinPack`（使用率越接近满载分越高，范围 `[0, 1]`）与 `ScoreFitSpread`（空闲率越高分越高，范围 `[0, 1]`）；
   - **GPU 软保护**：当 `req.RequestsGPU == false` 且候选节点拥有 `HealthyGPUCount > 0` 时，从综合分中扣除固定软惩罚 `GPUSoftAvoidancePenalty = 0.5`（保证有合格纯 CPU 节点时必选纯 CPU 节点；所有纯 CPU 节点均不满足或已满时，仍允许落入 GPU 节点而不饿死）。

---

## 4. 必测 TDD Red → Green 用例清单

- **`units_test.go` & `cpuset_test.go`**：覆盖核数/毫核换算、`b/m/g/mib/gib` 字节换算、非法输入报错及 `CPUSet` 并交差运算。
- **`constraints_test.go`**：表驱动覆盖全部 10 种操作符（特别是 `"memory" >= "24g"` 对 `"25769803776"` 字节字符串的数值比较、`"runtime" set_contains "host"`、`Affinity` 正负权重打分）。
- **`scoring_test.go`**：
  - 验证 `BinPack` 优先选已半载节点、`Spread` 优先选空闲节点；
  - 验证纯 CPU 任务在“空闲 GPU 机 vs 半载纯 CPU 机”之间优先选纯 CPU 机，而在纯 CPU 机全满时仍能成功选中 GPU 机。
