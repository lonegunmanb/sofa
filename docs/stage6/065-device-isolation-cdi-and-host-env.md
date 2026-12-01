# 分片 065：容器引擎 CDI `--device` 注入、宿主机 `CUDA_VISIBLE_DEVICES` 隔离与显式硬限额规则

## 1. 目标与边界

1. 打通租约设备分配结果（`AllocatedDevices []AllocatedDevice`）从 `ClaimSlotResp` → `NodeActor` / `MergeActor` / `ActionExecutor` → `WorkerDaemon` → `WorkerRunner` / `PodmanEngine` / `HostEngine` 的透传链路。
2. 在容器运行时（`podman` / `docker` / `nerdctl`）中：
   - 对租约分配的每张 NVIDIA 物理卡或 MIG 实例，在启动长驻节点容器（`057`）及一次性容器（`merge` / `action "tool"` / `trap "probe"`）时逐张追加 `--device nvidia.com/gpu=<id>`；
   - **严格落实“记账有保底，显式才封顶”**：仅当 `SandboxConfig.Resources` 中显式非空填写了 `CPUs` 或 `Memory` 时才生成 `--cpus=<cpus>` / `--memory=<memory>` 参数；未填写时绝不把调度保底值（`0.5` 核 / `1g`）写成容器硬上限！
3. 在宿主机运行时（`runtime == "host"`）中：当租约包含 `nvidia/gpu` 设备时，向宿主会话插件、`Gatekeeper` 及工具子进程自动注入 `CUDA_VISIBLE_DEVICES=<id_1>,<id_2>`（若请求未申请任何 NVIDIA GPU 且宿主机存在 NVIDIA GPU，则在 Linux `host` 模式下显式注入 `CUDA_VISIBLE_DEVICES=""` 防止纯 CPU 宿主任务偷用显卡！）。

**前置依赖**：`057`, `060`。

---

## 2. 涉及包与文件清单

- `internal/actor/registry/types.go`（`AllocatedDevice{ Vendor, Type, ID }` 加入 `SlotLease` 与 `ClaimSlotResp`）
- `internal/worker/daemon/daemon.go`、`internal/worker/runner/{types.go,worker_runner.go,host_launcher.go}`
- `internal/sandbox/runtime/{spec.go,podman.go,host.go,podman_test.go,host_test.go}`

---

## 3. 实现细则与防坑约束

1. **容器 CDI 参数拼装与安全校验（`internal/sandbox/runtime/podman.go`）**：
   - 在 `SessionMountLayout`、`NodeContainerSpec` 与 `GatekeeperRunSpec` 中新增 `AllocatedDevices []AllocatedDevice`；
   - 对每个 `Vendor == "nvidia" && Type == "gpu"` 的设备项，校验 `ID` 严格匹配安全字符集 `^[A-Za-z0-9_.:-]+$`（防御命令行注入），随后按分配顺序追加 `"--device", "nvidia.com/gpu=" + d.ID`；
   - 若启用了 `container_nesting`，主容器（跑编译/推理业务命令）挂载 `--device nvidia.com/gpu=<id>`（若用户在嵌套引擎内也需调 GPU，Sidecar 同步挂载相同 `--device` 列表）。
2. **宿主机 `CUDA_VISIBLE_DEVICES` 双向隔离（`internal/sandbox/runtime/host.go` & `host_launcher.go`）**：
   - 当 `AllocatedDevices` 含 `nvidia/gpu` 时，按分配顺序拼接 `CUDA_VISIBLE_DEVICES=GPU-aaa,MIG-bbb`（置于宿主基础环境净化之后、显式覆盖宿主机原有 `CUDA_VISIBLE_DEVICES`）；
   - 当节点未申请 `nvidia/gpu`（`len(nvidiaAllocated) == 0`）且运行在 `host` 模式下时，注入 `CUDA_VISIBLE_DEVICES=""` 隐藏宿主机物理 N 卡，确保物理可见性与调度账本 100% 一致；`apple/gpu` 无需额外环境变量，依赖 `066` 账本单卡独占控制并发。

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/sandbox/runtime/podman_test.go`**：
  - 分配 2 张卡 `["GPU-111", "MIG-222"]` 时，`BuildRunArgs` 精确包含 `--device nvidia.com/gpu=GPU-111 --device nvidia.com/gpu=MIG-222`；
  - `Resources == nil` 时命令行不含 `--cpus` 与 `--memory`；显式设置 `CPUs: "4", Memory: "16g"` 时精确包含 `--cpus=4 --memory=16g`；非法设备 ID 字符立即报错。
- **`internal/sandbox/runtime/host_test.go`**：
  - 分配 `["GPU-111"]` 时宿主子进程环境精确含 `CUDA_VISIBLE_DEVICES=GPU-111`；未分配 GPU 的宿主任务含 `CUDA_VISIBLE_DEVICES=`（空值屏蔽）。
