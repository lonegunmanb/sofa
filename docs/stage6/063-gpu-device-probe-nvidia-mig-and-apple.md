# 分片 063：零 CGo 显卡探测（Linux/WSL2 `nvidia-smi` 整卡 + MIG 与 macOS `apple/gpu`）

## 1. 目标与边界

1. 在 `internal/sysinfo` 中实现纯命令行解析的零 CGo GPU 探测器（通过可注入的 `CommandRunner` 接口隔离进程调用，严禁引入 `go-nvml` 或任何 CGo 依赖）。
2. 支持两大家族：
   - **Linux 与 Windows WSL2 NVIDIA GPU**：调用 `nvidia-smi` 采集物理 GPU（UUID、型号、显存字节数、ECC/掉线健康状态）及已启用的数据中心 MIG 切分实例（`MIG-...` UUID 与切分显存，`is_mig = "true"`），并支持 `--ignored-gpu-ids` 屏蔽指定物理卡或 MIG UUID；
   - **macOS Apple Silicon GPU（`apple/gpu`）**：在 `darwin/arm64` 且开启 `AllowHostSandbox` 时，通过 `sysctl` 与 `system_profiler SPDisplaysDataType -json` 解析芯片型号（如 `Apple M4 Max`）与统一内存字节数，生成 1 张 `apple/gpu` 设备组。

**前置依赖**：`062`。

---

## 2. 涉及包与文件清单

- `internal/sysinfo/{gpu_nvidia.go,gpu_apple.go,gpu_test.go}`（新增）
- `internal/cli/{worker_cmd.go,server_cmd.go}`（新增 `--ignored-gpu-ids` 逗号分隔/可重复参数）

---

## 3. 实现细则与防坑约束

1. **NVIDIA 整卡与 MIG 解析规则（`gpu_nvidia.go`）**：
   - 若 `nvidia-smi` 不在 `PATH` 中，静默返回空设备列表（无显卡普通机器正常启动）；
   - 执行 `nvidia-smi --query-gpu=index,uuid,name,memory.total,mig.mode.current --format=csv,noheader,nounits` 获取全部物理卡：
     - **未开启 MIG（`mig.mode.current != "Enabled"`）**：若 `uuid` 不在 `IgnoredGPUIDs` 中，按 `(Model, MemoryBytes, IsMIG="false")` 归入 `wontonsched.NodeDeviceGroup{ Vendor: "nvidia", Type: "gpu" }`，实例 `ID = uuid`；
     - **已开启 MIG（`mig.mode.current == "Enabled"`）**：不把整张母卡作为可分配实例（若母卡 `uuid` 在 `IgnoredGPUIDs` 中则连同其下全部 MIG 子卡一并忽略），而是进一步解析 `nvidia-smi -L` 中该母卡缩进下的 `MIG <profile> ... (UUID: MIG-xxxx)` 行，将每个未被忽略的 `MIG-...` 作为独立 `DeviceInstance` 上报（`Attributes["is_mig"] = "true"`，显存按 Profile 如 `1g.10gb` / `3g.40gb` 提取对应字节数）；
   - 单卡查询异常或返回 `"Unknown Error"` / `"ERR!"` 时，保留该实例并将其标为 `Healthy: false, HealthDesc: <err>`，供心跳与调度器感知。
2. **macOS Apple Silicon `apple/gpu` 解析规则（`gpu_apple.go`）**：
   - 仅当 `goos == "darwin" && goarch == "arm64" && allowHostSandbox` 时触发探测（未开 `allowHostSandbox` 的 Mac 仅跑 Linux VM 容器，而容器不支持透传 Apple GPU，故绝不上报虚假 `apple/gpu`！）；
   - 解析 `system_profiler SPDisplaysDataType -json` 获取 `sppci_model`（如 `"Apple M4 Max"`）及 `sysctl -n hw.memsize` 统一内存字节数，产出 `NodeDeviceGroup{ Vendor: "apple", Type: "gpu", Model: model, Attributes: {"memory": memStr, "is_mig": "false"}, Instances: [{ID: "apple-gpu-0", Healthy: true}] }`。

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/sysinfo/gpu_test.go`（100% 基于真实输出样本夹具驱动，不依赖测试机装有真显卡）**：
  - 多卡同型号（2× `NVIDIA RTX 4090`）聚合为 1 个 `NodeDeviceGroup` 含 2 个 `DeviceInstance`；异构双卡（`A100` + `L4`）拆分为 2 个 `NodeDeviceGroup`；
  - `A100` 开启 MIG 切出 `3× MIG-1g.10gb` + `1× MIG-3g.40gb` 样本：准确解析出 `MIG-...` 实例、`is_mig == "true"` 及各自显存字节数，且不重复暴露母卡 UUID；
  - `--ignored-gpu-ids` 同时覆盖忽略整卡 UUID、忽略单个 MIG UUID、忽略母卡级联屏蔽全部子 MIG；
  - `darwin/arm64` 在 `allowHostSandbox = true` 时产出 `apple/gpu`，在 `allowHostSandbox = false` 或 `darwin/amd64` 时返回空。
