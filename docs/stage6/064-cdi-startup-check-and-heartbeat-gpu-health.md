# 分片 064：容器 CDI 启动期强自检（`--disable-gpu` 降级）与心跳期单卡健康度同步

## 1. 目标与边界

1. 在 `internal/sysinfo/cdi.go` 中实现容器 NVIDIA CDI（Container Device Interface）就绪自检：当宿主机探测到至少 1 张未被屏蔽的 NVIDIA GPU 且未传 `--disable-gpu` 时，`sofa worker` 启动期强制校验 CDI 规范文件（`/etc/cdi/*.{yaml,json}`、`/var/run/cdi/*.{yaml,json}`）已注册 `nvidia.com/gpu` 设备。
2. 默认严格阻断：若 CDI 未就绪，`sofa worker` 拒绝启动并返回包含标准修复指引（`sudo nvidia-ctk cdi generate --output=/etc/cdi/nvidia.yaml`）的清晰错误；仅当显式传入 `--disable-gpu` 时，才跳过 GPU 探测与自检、以纯 CPU 算力机启动。
3. 在 `WorkerDaemon` 中新增后台周期（默认 `30s`）显卡健康复查，将最新 `Devices []wontonsched.NodeDeviceGroup` 随 `HeartbeatReq` 上报给 `ProcessRegistryActor`（单卡掉线仅更新 `Healthy = false`）。

**前置依赖**：`063`。

---

## 2. 涉及包与文件清单

- `internal/sysinfo/{cdi.go,cdi_test.go}`（新增）
- `internal/actor/registry/{types.go,actor.go,registry_test.go}`（`RegisterProcessReq` / `HeartbeatReq` / `ProcessRecord` 同步 `Devices`）
- `internal/worker/daemon/{daemon.go,daemon_test.go}`（30 秒周期复查与心跳携带）
- `internal/cli/{worker_cmd.go,server_cmd.go,worker_cmd_test.go}`（新增 `--disable-gpu` 参数）

---

## 3. 实现细则与防坑约束

1. **启动期 CDI 强自检规则（`internal/sysinfo/cdi.go`）**：
   - 检查触发条件：`!disableGPU`、探测到 `len(nvidiaDevices) > 0`、且该节点提供容器沙盒运行时（注：若节点纯跑 `host` 模式且无容器引擎则无需验 CDI）；
   - 通过可注入搜索目录列表（默认 `[]string{"/etc/cdi", "/var/run/cdi"}`）解析 YAML/JSON 中的 `kind` 字段：必须存在 `kind == "nvidia.com/gpu"` 且 `devices` 列表非空；
   - 未通过时返回错误：`NVIDIA GPU detected on host, but container CDI specification for "nvidia.com/gpu" was not found in /etc/cdi or /var/run/cdi; generate it with "sudo nvidia-ctk cdi generate --output=/etc/cdi/nvidia.yaml" or pass --disable-gpu to start as a CPU-only worker`（`sofa server --dev` 下若本机有游戏 N 卡但未配 CDI：在 `--dev` 模式下若未配置 CDI 则打印明确 Warning 并自动将本机内嵌 dev worker 降级为无容器 GPU 节点，保证开发者笔记本 `sofa server --dev` 零门槛开箱即用；独立生产 `sofa worker` 严格阻断退出！）。
2. **30 秒周期健康度复查与单卡摘牌（`internal/worker/daemon` & `registry`）**：
   - `WorkerDaemon` 以独立 `DefaultDeviceHealthInterval = 30 * time.Second` 后台异步调用 GPU 探测器刷新缓存的 `Devices` 快照（绝不阻塞每 `5s` 一次的轻量 `Heartbeat` 发送循环）；
   - `ProcessRegistryActor.Heartbeat` 收到非空 `req.Devices` 时，原地更新 `ProcessRecord.Devices` 中各实例的 `Healthy` / `HealthDesc` 状态，**绝不中断或强制吊销该机器上正在运行的既有健康卡租约与纯 CPU 租约**。

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/sysinfo/cdi_test.go`**：
  - 有效 `/etc/cdi/nvidia.yaml`（含 `kind: nvidia.com/gpu`）通过自检；目录缺失、空 `devices` 或别的 vendor CDI 文件均触发带修复命令的阻断错误；`--disable-gpu` 跳过自检并清空上报 GPU 列表。
- **`internal/worker/daemon/daemon_test.go` & `internal/actor/registry/registry_test.go`**：
  - 模拟运行中途第 2 张卡由 `Healthy: true` 变为 `Healthy: false`，验证下一次 `Heartbeat` 将注册表中该卡精准标为不健康，同时同机第 1 张卡与既有活跃租约保持完好。
