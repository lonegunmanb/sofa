# 分片 136：`sofa worker` 启动期嵌套虚拟化与 `katacontainer` / `gvisor` 自动探测打标（`cpu.nested_virt` & `--nested-virt`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [multi-runtime-sandbox-and-nested-virt-scheduling-design.md](./multi-runtime-sandbox-and-nested-virt-scheduling-design.md) §1–§4。
> **前置依赖**：`135`（`cpu.nested_virt` 与 `katacontainer`/`gvisor` Schema 契约）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：在 `internal/sysinfo` 与 `internal/cli` 中完成：
  1. `sofa worker`（及 `sofa server --dev` 内置 worker）启动时自动探测本机（Linux 原生 `sysfs` + `/dev/kvm`，或 Windows/macOS Rancher Desktop 下经 `rdctl shell` 探测 containerd 宿主 Linux VM）是否开启嵌套虚拟化，写入节点标签 **`Attributes["cpu.nested_virt"] = "true" | "false"`**；
  2. 当本机 `LookPath("nerdctl")` 命中时，自动探测是否存在 gVisor shim（`containerd-shim-runsc-v1` / `runsc`）与 Kata shim（`containerd-shim-kata-v2` / `kata-runtime` + `/dev/kvm` 字符设备），按升序去重写入 `Attributes["runtime"]`（如 `"docker,gvisor,katacontainer,nerdctl,podman"`）；
  3. 提供 `--nested-virt=auto|true|false` CLI 参数与 `SOFA_WORKER_NESTED_VIRT` 环境变量覆盖开关。
- **严禁触碰的禁区**：
  - **严禁**修改 `HostReader` 原有 5 个方法签名（必须像 `internal/sysinfo/ip.go` 的 `IPReader` 一样使用**可选伴生接口 `VirtReader`**，否则会破坏全仓所有 `fakeReader` 单测！）；
  - **严禁**在 `sofa server` **非 `--dev` 模式**（纯控制面模式，`server_cmd.go:169` `if dev` 块之外）读取或校验 `--nested-virt` / 探测宿主机硬件！
  - **严禁**修改 `internal/sandbox/runtime/*`、`internal/actor/*` 或 `wontonsched`。

---

## 2. 精确修改与新增文件清单（共 7 个文件）

| 操作 | 相对路径 | 职责说明 |
| :---: | :--- | :--- |
| Create | `internal/sysinfo/nested_virt.go` | `NestedVirtMode`、`ParseNestedVirtMode`、可选伴生接口 `VirtReader`、Linux 原生纯文件探测与非 Linux `rdctl shell` 3s 超时只读探测 |
| Create | `internal/sysinfo/nested_virt_test.go` | 全平台 Tier 1 单测：Intel/AMD/ARM64、`rdctl` 输出解析（含忽略 `stderr` 噪声）、缺失 `/dev/kvm` Fail-Closed、`nerdctl` + shim 发现矩阵 |
| Modify | `internal/sysinfo/probe.go` | `ProbeOptions.NestedVirtMode`、输出 `attrs["cpu.nested_virt"]`、扩展 `detectRuntimes` |
| Modify | `internal/sysinfo/cdi.go` | `HasContainerRuntime` switch 增加 `"katacontainer", "gvisor"` |
| Modify | `internal/cli/worker_cmd.go` | `EnvWorkerNestedVirt`、`ResolveWorkerNestedVirt`、`--nested-virt` Flag、`hostCapacityFlags.NestedVirtMode` |
| Modify | `internal/cli/server_cmd.go` | 注册 `--nested-virt` Flag，**仅在 `if dev { ... }` 分支内**调用 `ResolveWorkerNestedVirt` 并填入 `capacityFlags.NestedVirtMode` |
| Modify | `internal/cli/worker_cmd_test.go` | 单测 `--nested-virt` > `SOFA_WORKER_NESTED_VIRT` > `auto` 优先级、非法值用法报错与 `Attributes["cpu.nested_virt"]` 透传 |

---

## 3. 手把手保姆级执行步骤（严格按 Step 1 → Step 5 顺序执行）

### Step 1（Red）：先编写 `internal/sysinfo/nested_virt_test.go` 与 `internal/cli/worker_cmd_test.go` 失败单测

1. 新建 `internal/sysinfo/nested_virt_test.go`，覆盖以下用例：
   - `TestParseNestedVirtMode`：`""`→`"auto"`、`"AUTO"`→`"auto"`、`"true"`→`"true"`、`"false"`→`"false"`；`"1"`、`"yes"`、`"bogus"` 均返回非 `nil` 错误；
   - `TestProbeLinuxVirtMatrix`（直接测试可注入文件系统读取器 `probeLinuxContainerVM(arch, statFn, readFileFn, lookPathFn)`，使测试在 Windows/macOS/Linux 上 100% 一致运行）：
     - Intel：`kvm_intel/parameters/nested = "Y\n"` + `/dev/kvm` 为 `os.ModeDevice|os.ModeCharDevice` → `HasKVM=true, NestedVirt=true`；
     - Intel 关闭：`kvm_intel/parameters/nested = "N\n"` → `HasKVM=true, NestedVirt=false`；
     - AMD：`kvm_amd/parameters/nested = "1\n"` + `/dev/kvm` 字符设备 → `NestedVirt=true`；`"0"` → `NestedVirt=false`；
     - ARM64：无 `sysfs` `nested` 文件，`arch == "arm64"`，`/proc/cpuinfo` 含 `"Features\t: fp asimd evtstrm nv2\n"` + `/dev/kvm` 字符设备 → `NestedVirt=true`；不含 `nv`/`nv2` → `NestedVirt=false`；
     - `/opt/kata/bin` 默认安装路径回退发现：`lookPathFn` 未命中 `containerd-shim-kata-v2`（不在 `PATH` 中），但 `statFn("/opt/kata/bin/containerd-shim-kata-v2")`（或 `"/usr/local/bin/containerd-shim-kata-v2"`）返回具备执行位（`0o755`）的常规文件 → **`HasKataShim == true`**；若为目录或无执行位 `0o644` → `HasKataShim == false`；
     - `/dev/kvm` 缺失或为普通文件（非字符设备）：即使 `nested = "Y"`，`HasKVM` 与 `NestedVirt` **必须全部为 `false`**！
   - `TestParseRdctlVMProbeOutput`：输入 `"kvm=1\nnested=1\nkata=1\ngvisor=1\n"`（含 Apple Silicon Rancher Desktop ARM64 VM 输出场景）解析出全 `true`；同时断言 `rdctlProbeScript` 包含 `aarch64|arm64` `/proc/cpuinfo` `nv|nv2` 回退分支与 `/opt/kata/bin/containerd-shim-kata-v2` 检查；输入空或乱码安全降级为全 `false`；
   - `TestProbeEmitsNestedVirtAndDiscoversKataGVisor`：构造实现 `HostReader` + `VirtReader` 的测试桩：
     - 当 `lookPath` 含 `nerdctl` 且 `VirtReader` 返回 `{Available: true, HasKVM: true, NestedVirt: true, HasKataShim: true, HasGVisorShim: true}` 时：`info.Attributes["runtime"] == "gvisor,katacontainer,nerdctl"` 且 `info.Attributes["cpu.nested_virt"] == "true"`；
     - 当 `lookPath` **不含** `nerdctl` 时：即使 `HasKataShim`/`HasGVisorShim` 为 `true`，`runtime` 中也**绝不能出现** `katacontainer` 或 `gvisor`；
     - 当 `NestedVirtMode: NestedVirtTrue` 时，即使 `VirtReader` 返回 `NestedVirt: false`，`info.Attributes["cpu.nested_virt"]` 仍被覆盖为 `"true"`；`NestedVirtFalse` 同理覆盖为 `"false"`。

2. 在 `internal/cli/worker_cmd_test.go` 新增测试：
   - 验证 `--nested-virt=true`、`SOFA_WORKER_NESTED_VIRT=false`（Flag 优先于环境变量）、以及 `--nested-virt=invalid` 在连接 Dapr 前直接报用法错误退出。

---

### Step 2（Green）：创建 `internal/sysinfo/nested_virt.go`

在 `internal/sysinfo/nested_virt.go` 中按如下结构实现（零 CGo）：

```go
package sysinfo

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

type NestedVirtMode string

const (
	NestedVirtAuto  NestedVirtMode = "auto"
	NestedVirtTrue  NestedVirtMode = "true"
	NestedVirtFalse NestedVirtMode = "false"

	rdctlProbeTimeout = 3 * time.Second
)

func ParseNestedVirtMode(raw string) (NestedVirtMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return NestedVirtAuto, nil
	case "true":
		return NestedVirtTrue, nil
	case "false":
		return NestedVirtFalse, nil
	default:
		return "", fmt.Errorf("sysinfo: invalid nested-virt mode %q: want auto, true, or false", raw)
	}
}

// ContainerVMProbe describes low-level virtualization and containerd shim availability on the
// Linux kernel that actually hosts nerdctl/containerd (the host itself on Linux, or the Rancher
// Desktop VM on Windows/macOS).
type ContainerVMProbe struct {
	Available     bool
	HasKVM        bool
	NestedVirt    bool
	HasKataShim   bool
	HasGVisorShim bool
}

// VirtReader is an optional companion interface to HostReader (mirroring IPReader).
type VirtReader interface {
	ProbeContainerVM(ctx context.Context) (ContainerVMProbe, error)
}
```

实现细节要求：
1. `var linuxNestedParamPaths = []string{"/sys/module/kvm_intel/parameters/nested", "/sys/module/kvm_amd/parameters/nested", "/sys/module/kvm_hv/parameters/nested", "/sys/module/kvm/parameters/nested"}`；
2. `probeLinuxContainerVM(arch string, statFn func(string) (fs.FileInfo, error), readFileFn func(string) ([]byte, error), lookPathFn func(string) (string, bool)) ContainerVMProbe`：
   - `HasKVM`：`info, err := statFn("/dev/kvm")` 无错且 `info.Mode()&os.ModeDevice != 0 && info.Mode()&os.ModeCharDevice != 0`；
   - `HasKataShim`：`_, ok1 := lookPathFn("containerd-shim-kata-v2")` 或 `_, ok2 := lookPathFn("kata-runtime")`，**或者回退检查官方 `kata-static` / `kata-deploy` 默认路径** `isExecutableRegularFile(statFn, "/opt/kata/bin/containerd-shim-kata-v2") || isExecutableRegularFile(statFn, "/usr/local/bin/containerd-shim-kata-v2")`（其中 `isExecutableRegularFile` 要求 `err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0`）；
   - `HasGVisorShim`：`_, ok1 := lookPathFn("containerd-shim-runsc-v1")` 或 `_, ok2 := lookPathFn("runsc")`，或 `isExecutableRegularFile(statFn, "/usr/local/bin/containerd-shim-runsc-v1")`；
   - `NestedVirt`：仅当 `HasKVM == true` 时检查：
     - 遍历 `linuxNestedParamPaths`：若 `readFileFn(p)` 成功，置 `sawParam = true`；若 `strings.TrimSpace(string(b))` 为 `"1"`、`"Y"` 或 `"y"`，置 `NestedVirt = true` 并停止遍历；
     - 若 `!sawParam && (arch == "arm64" || arch == "aarch64")`：读取 `/proc/cpuinfo`，扫描以 `"Features"` 开头的行，按 `:` 切出右侧后用 `strings.Fields` 精确检查是否存在 `"nv"` 或 `"nv2"` token；
3. `(r defaultHostReader) ProbeContainerVM(ctx context.Context) (ContainerVMProbe, error)`：
   - 若 `runtime.GOOS == "linux"`：直接返回 `probeLinuxContainerVM(runtime.GOARCH, os.Stat, os.ReadFile, r.LookPath), nil`（零子进程）；
   - 若 `runtime.GOOS != "linux"`：检查 `_, hasNerdctl := r.LookPath("nerdctl")` 与 `rdctlBin, hasRdctl := r.LookPath("rdctl")`，任一缺失立即返回 `ContainerVMProbe{}, nil`；否则用 `probeCtx, cancel := context.WithTimeout(ctx, rdctlProbeTimeout)` 执行（**必须包含 `saw=0` 标记与 Apple Silicon `aarch64|arm64` `/proc/cpuinfo` `nv|nv2` 回退及 `/opt/kata/bin` 发现**）：
     ```go
     const rdctlProbeScript = `kvm=0; [ -c /dev/kvm ] && kvm=1; nv=0; saw=0; ` +
     	`for f in /sys/module/kvm_*/parameters/nested /sys/module/kvm/parameters/nested; do ` +
     	`if [ -r "$f" ]; then saw=1; v=$(tr -d "[:space:]" < "$f"); case "$v" in 1|Y|y) nv=1;; esac; fi; done; ` +
     	`if [ "$kvm" = "1" ] && [ "$saw" = "0" ]; then case "$(uname -m)" in aarch64|arm64) ` +
     	`awk -F: '/^Features[[:space:]]*:/ { for (i=1; i<=NF; i++) if ($i ~ /(^|[[:space:]])(nv|nv2)([[:space:]]|$)/) found=1 } END { exit(found ? 0 : 1) }' /proc/cpuinfo 2>/dev/null && nv=1 ;; esac; fi; ` +
     	`kata=0; (command -v containerd-shim-kata-v2 >/dev/null 2>&1 || command -v kata-runtime >/dev/null 2>&1 || [ -x /opt/kata/bin/containerd-shim-kata-v2 ] || [ -x /usr/local/bin/containerd-shim-kata-v2 ]) && kata=1; ` +
     	`gv=0; (command -v containerd-shim-runsc-v1 >/dev/null 2>&1 || command -v runsc >/dev/null 2>&1 || [ -x /usr/local/bin/containerd-shim-runsc-v1 ]) && gv=1; ` +
     	`printf "kvm=%d\nnested=%d\nkata=%d\ngvisor=%d\n" "$kvm" "$nv" "$kata" "$gv"`
     ```
     设置 `cmd.WaitDelay = 2 * time.Second`，**只捕获并解析 `stdoutBuf`**（彻底免疫 Windows `wsl.exe` 输出到 `stderr` 的代理警告！）；若 `cmd.Run()` 报错，返回 `ContainerVMProbe{}, fmt.Errorf("rdctl probe: %w", err)`（由 `Probe` 记入 `info.Warnings` 并按 `false` 降级，绝不中断 Worker 启动）。

---

### Step 3（Green）：更新 `internal/sysinfo/probe.go` 与 `internal/sysinfo/cdi.go`

1. 在 `internal/sysinfo/probe.go`：
   - `ProbeOptions` 新增字段：`NestedVirtMode NestedVirtMode`；
   - 在 `Probe()` 中（`detectRuntimes` 调用之前）：
     - 若 `vr, ok := reader.(VirtReader); ok`，调用 `vmProbe, vmErr := vr.ProbeContainerVM(ctx)`（若 `vmErr != nil` 追加到 `info.Warnings`）；
     - 计算 `nestedVirt`：
       - `opts.NestedVirtMode == NestedVirtTrue` → `"true"`
       - `opts.NestedVirtMode == NestedVirtFalse` → `"false"`
       - 其余（`""` 或 `NestedVirtAuto`）→ 当 `vmProbe.Available && vmProbe.HasKVM && vmProbe.NestedVirt` 时为 `"true"`，否则为 `"false"`；
     - 写入 `attrs["cpu.nested_virt"] = nestedVirt`；
   - 将 `detectRuntimes(reader, opts.AllowHostSandbox)` 扩展为 `detectRuntimes(reader, opts.AllowHostSandbox, vmProbe)`：
     - 当 `nerdctl` 在 `reader.LookPath("nerdctl")` 中命中且 `vmProbe.Available` 为 `true` 时：
       - `if vmProbe.HasGVisorShim { found = append(found, "gvisor") }`
       - `if vmProbe.HasKataShim && vmProbe.HasKVM { found = append(found, "katacontainer") }`
     - 排序并去重返回。
2. 在 `internal/sysinfo/cdi.go` 第 `78` 行：
   - 将 `case "docker", "nerdctl", "podman":` 扩展为 `case "docker", "gvisor", "katacontainer", "nerdctl", "podman":`。

---

### Step 4（Green）：在 `internal/cli/worker_cmd.go` 与 `server_cmd.go` 暴露 `--nested-virt`

1. 在 `internal/cli/worker_cmd.go`：
   - 定义 `const EnvWorkerNestedVirt = "SOFA_WORKER_NESTED_VIRT"`；
   - 实现 `ResolveWorkerNestedVirt(flagValue string, lookup func(string) (string, bool)) (sysinfo.NestedVirtMode, error)`（逻辑结构完全照搬第 `321` 行的 `ResolveWorkerAdvertiseIP`：`flagValue` 非空优先，否则查 `lookup(EnvWorkerNestedVirt)`，均为空返回 `sysinfo.NestedVirtAuto`；非法值报错分别指明 `invalid --nested-virt %q` 或 `invalid SOFA_WORKER_NESTED_VIRT %q`）；
   - 在 `newWorkerCommand` 中声明 `var nestedVirt string`，注册 `cmd.Flags().StringVar(&nestedVirt, "nested-virt", "", "Host nested virtualization capability override (auto, true, or false; env SOFA_WORKER_NESTED_VIRT)")`；
   - 在第 `67` 行 `ResolveWorkerAdvertiseIP` 紧后方调用 `resolvedNestedVirt, nvErr := ResolveWorkerNestedVirt(nestedVirt, lookup)`，出错返回 `&usageError{err: nvErr}`；
   - `hostCapacityFlags` 新增 `NestedVirtMode sysinfo.NestedVirtMode`，在 `resolveHostCapacity` 第 `459` 行传入 `sysinfo.ProbeOptions{..., NestedVirtMode: flags.NestedVirtMode}`。
2. 在 `internal/cli/server_cmd.go`：
   - 声明 `var nestedVirt string` 并注册同名 `--nested-virt` Flag；
   - **注意（极易踩坑点）**：**必须且只能在 `if dev {` 块内部（第 `169` 行之后）** 调用 `ResolveWorkerNestedVirt(nestedVirt, lookup)`（出错返回 `&usageError{err: nvErr}`）并填入 `capacityFlags.NestedVirtMode`！切勿放在 `if dev` 之外。

---

### Step 5（Verify & Commit Gate）：格式化、全仓回归测试与提交

```powershell
gofmt -s -w ./internal/sysinfo ./internal/cli
git diff --exit-code internal/actor/ internal/third_party/wontonsched/ internal/sandbox/runtime/
go vet ./...
go test -v -race ./internal/sysinfo/... ./internal/cli/... -count=1
go test ./... -count=1
```
