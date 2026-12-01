# 分片 059：`internal/third_party/wontonsched` 显卡设备账本 `DeviceAccounter` 与多条件选卡

## 1. 目标与边界

1. 在 `internal/third_party/wontonsched/`（继续遵循 MPL-2.0 版权头隔离规范）中移植并精简 OpenWonton 的设备数据结构与 `DeviceAccounter` 设备分配器。
2. 支持单机多卡/MIG 切分实例的精确租约占用追踪（保证同一设备实例 ID 绝不被两个在途租约重复分配）、设备名称层级匹配（`"gpu"`、`"nvidia/gpu"`、`"nvidia/gpu/<Model>"`、`"apple/gpu"`）、设备级 `Constraint` 过滤、设备级 `Affinity` 优选打分，以及故障卡（`Healthy == false`）自动剔除。

**前置依赖**：`058`。

---

## 2. 涉及包与文件清单

- `internal/third_party/wontonsched/{devices.go,device_accounter.go}`（新增，含 MPL-2.0 SPDX 头）
- `internal/third_party/wontonsched/{devices_test.go,device_accounter_test.go}`（新增）

---

## 3. 实现细则与防坑约束

1. **统一设备描述模型（`devices.go`）**：
   ```go
   type NodeDeviceGroup struct {
       Vendor     string            `json:"vendor"`     // "nvidia" | "apple"
       Type       string            `json:"type"`       // "gpu"
       Model      string            `json:"model"`      // 如 "NVIDIA H100 80GB HBM3"、"Apple M4 Max"
       Attributes map[string]string `json:"attributes"` // "memory" (字节数字符串), "is_mig" ("true"|"false") 等
       Instances  []DeviceInstance  `json:"instances"`
   }

   type DeviceInstance struct {
       ID          string `json:"id"`           // GPU-xxxx 或 MIG-xxxx 或 apple-gpu-0
       Healthy     bool   `json:"healthy"`
       HealthDesc  string `json:"health_desc,omitempty"`
   }
   ```
   - 设备请求 `RequestedDevice{ Name string, Count int, Constraints []Constraint, Affinities []Affinity }`：
     - `Name` 支持 1～3 段格式：`<type>`（如 `"gpu"`）、`<vendor>/<type>`（如 `"nvidia/gpu"`、`"apple/gpu"`）、`<vendor>/<type>/<model>`（如 `"nvidia/gpu/NVIDIA A100-SXM4-80GB"`）；
     - 为每张候选卡构造属性字典时自动合并内建键 `"vendor"`、`"type"`、`"model"` 及 `Group.Attributes`（如 `"memory"`、`"is_mig"`）。
2. **`DeviceAccounter` 防重借与选卡算法（`device_accounter.go`）**：
   - 初始化时注入该算力机当前已存在的所有活跃租约已占用的 `AllocatedDeviceIDs` 标记为不可用；
   - 对单个节点的多个 `RequestedDevice` 项按顺序尝试分配：
     1. 仅从 `inst.Healthy == true` 且未被已存在租约或同次请求前序项占用的实例中筛选；
     2. 校验 `Name` 匹配与全部设备级 `Constraints`；
     3. 若某机器拥有多个不同型号/MIG 规格的 `NodeDeviceGroup` 均满足条件，计算设备级 `Affinities` 得分，优先从高分组中按稳定 ID 字典序挑满 `Count` 张卡（同组不足时允许跨合格组凑齐 `Count`，只要均满足约束）；
     4. 任一 `RequestedDevice` 无法凑够 `Count` 张健康空闲卡时，整次分配判定不满足并返回 `fit = false`。

---

## 4. 必测 TDD Red → Green 用例清单

- **`devices_test.go` & `device_accounter_test.go`**：
  - 8 卡机器已借出 `GPU-0, GPU-1` 时，新请求 `count = 2` 精确返回 `GPU-2, GPU-3`，绝不与在途租约重叠；
  - 混合插有 `RTX 4090 (24g)` 与 `H100 (80g)` 的节点：请求 `memory >= 40g` 仅选中 `H100`；无硬约束但带 `affinity { attribute = "model", operator = "regexp", value = "H100", weight = 80 }` 时优先选 `H100`；
  - MIG 切分实例（`is_mig = "true"`）与整卡混合追踪互不冲突；
  - 将 `GPU-2` 标为 `Healthy = false` 后，`DeviceAccounter` 自动跳过 `GPU-2` 分配 `GPU-3`，若健康空闲卡不足 `Count` 则返回 `fit = false`。
