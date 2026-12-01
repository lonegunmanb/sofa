# 分片 062：零 CGo 宿主机 CPU/内存硬件探测、默认保命预留与 `--meta` 节点标签

## 1. 目标与边界

1. 引入纯 Go 零 CGo 依赖 `github.com/shirou/gopsutil/v4`（`mem` / `cpu`），新建 `internal/sysinfo` 包采集宿主机硬件容量与内建节点属性字典（`os`、`arch`、`hostname`、`cpu.model`、`cpu.cores`、`memory.total`、`runtime` 及 `meta.<key>`），全程保证 `CGO_ENABLED=0` 跨平台编译通过。
2. 实现可分配容量扣减计算：默认预留 `--memory-reserve = "1g"`（当机器物理总内存 `< 10 GiB` 时，默认预留自动按 `total * 10%` 封顶；显式指定如 `--memory-reserve 0` 或 `--memory-reserve 2g` 时按显式值执行，但不得超过物理总内存）与 `--cpu-reserve = "0"`。
3. 为 `sofa worker` 与 `sofa server --dev` 新增 `--memory-reserve`、`--cpu-reserve` 与可重复 `--meta key=value` 启动参数，并将采集到的容量与属性随 `RegisterProcessReq` 上报。

**前置依赖**：`060`。

---

## 2. 涉及包与文件清单

- `go.mod`, `go.sum`（新增 `github.com/shirou/gopsutil/v4`）
- `internal/sysinfo/{probe.go,reserve.go,probe_test.go}`（新增）
- `internal/actor/registry/types.go`（`RegisterProcessReq` 与 `ProcessRecord` 新增容量与 `Attributes` 字段）
- `internal/cli/{worker_cmd.go,server_cmd.go,worker_cmd_test.go}`

---

## 3. 实现细则与防坑约束

1. **属性与容量采集契约（`internal/sysinfo/probe.go`）**：
   - 将外部系统调用抽象为小接口 `HostReader`（默认实现调用 `runtime.NumCPU()`、`os.Hostname()`、`gopsutil/v4/mem.VirtualMemoryWithContext`、`gopsutil/v4/cpu.InfoWithContext` 及 `exec.LookPath` 检测可用沙盒运行时），方便单测纯内存注入任意机型配置；
   - 生成标准内建属性表 `map[string]string`：
     - `"os"`：`runtime.GOOS`（如 `"linux"`、`"darwin"`、`"windows"`）；
     - `"arch"`：`runtime.GOARCH`（如 `"amd64"`、`"arm64"`）；
     - `"hostname"`：机器主机名；
     - `"cpu.model"`：首颗 CPU 型号名（无法读取时为空字符串省略）；
     - `"cpu.cores"`：逻辑核数整数字符串（如 `"16"`），总物理毫核 `TotalMilliCPU = int64(cores) * 1000`；
     - `"memory.total"`：物理总内存字节数字符串（如 `"68719476736"`）；
     - `"runtime"`：当前节点可用运行时逗号集合（如容器引擎可用时含 `"podman"`/`"docker"`/`"nerdctl"`，开启 `AllowHostSandbox` 时追加 `"host"`）；
     - `"meta.<key>"`：校验 `--meta` 传入的 `key=value`（`key` 仅允许 `[a-zA-Z0-9_.-]+` 且非空，非法格式在启动期立即报错）。
2. **默认保命预留公式（`internal/sysinfo/reserve.go`）**：
   - **未显式传 `--memory-reserve` 时**：`reserveBytes = min(1 GiB, totalMemoryBytes / 10)`；
   - **显式传 `--memory-reserve` 时**：支持 `"0"`（零预留）或 `wontonsched.ParseMemoryBytes` 容量格式；若 `reserveBytes >= totalMemoryBytes`，启动期直接报错拒绝启动（防止可分配内存 `<= 0`）；
   - **`--cpu-reserve`**：默认 `"0"`，显式传入支持 `"0"` 或正核数（`wontonsched.ParseMilliCPU`），同样校验 `reserveMilliCPU < totalMilliCPU`；
   - 计算出 `AllocatableMilliCPU = TotalMilliCPU - ReserveMilliCPU` 与 `AllocatableMemoryBytes = TotalMemoryBytes - ReserveMemoryBytes` 填入 `RegisterProcessReq`。

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/sysinfo/probe_test.go`**：
  - `64 GiB` 机器默认预留精确扣减 `1 GiB`，可分配 `63 GiB`；`4 GiB` 小内存机器默认预留自动按 10% 封顶扣减 `409.6 MiB`；
  - 显式 `--memory-reserve=0` 零扣减；预留大于等于总内存或总核数时返回明确错误；
  - `--meta pool=gpu-ci --meta rack=a1` 准确生成 `"meta.pool": "gpu-ci"`, `"meta.rack": "a1"`，非法 key（如空 key、含空格或 `${`）报错；
  - 验证 `CGO_ENABLED=0 go test ./internal/sysinfo/...` 100% 编译通过。
