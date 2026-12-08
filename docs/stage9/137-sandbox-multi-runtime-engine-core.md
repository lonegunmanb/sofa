# 分片 137：沙箱引擎多运行时核心（`ResolveContainerBackend`、`PodmanEngine` 动态容器账本与 `gvisor` 标准流保真执行）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [multi-runtime-sandbox-and-nested-virt-scheduling-design.md](./multi-runtime-sandbox-and-nested-virt-scheduling-design.md) §2–§3。
> **前置依赖**：`135`（`katacontainer` / `gvisor` 常量与 `IsIsolatedKernelRuntime`）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：**仅在 `internal/sandbox/runtime` 单包内**升级容器引擎核心，使同一个 `PodmanEngine` 实例能够按每次调用的 `sandbox.Runtime` 精准驱动 5 种容器运行时：
  - `"podman"` → `podman` CLI（保留 `--http-proxy=false` 与 `rm -f -v -t 2`）
  - `"docker"` → `docker` CLI（不带 `--http-proxy=false`，删除用 `rm -f -v` **不带 `-t 2`**）
  - `"nerdctl"` → `nerdctl` CLI（不带 `--http-proxy=false`，删除用 `rm -f -v` **不带 `-t 2`**）
  - `"katacontainer"` → **`nerdctl` CLI + `--runtime io.containerd.kata.v2`**（跨内核模式自动开启 `-p 127.0.0.1::19500`，删除用 `rm -f -v`）
  - `"gvisor"` → **`nerdctl` CLI + `--log-driver=none --runtime io.containerd.runsc.v1`**（跨内核模式自动开启 `-p 127.0.0.1::19500`；且独立短任务 `runGatekeeper` 自动采用 **`run -d --log-driver=none` + `exec -i` + `defer rm -f -v`** 模式，彻底解决 `containerd-shim-runsc-v1` 前台 `--log-driver=none` 无 `stdout` 输出问题！）
- **严禁触碰的禁区**：
  - **严禁**在本分片修改 `internal/harness/runtime`、`internal/worker`、`internal/cli`、`internal/actor` 或 `wontonsched`（跨包启动器接线放在分片 `138`，嵌套 Sidecar 放在 `139`–`140`）！

---

## 2. 精确修改与新增文件清单（共 5 个文件，全在 `internal/sandbox/runtime/`）

| 操作 | 相对路径 | 职责说明 |
| :---: | :--- | :--- |
| Create | `internal/sandbox/runtime/backend.go` | `ContainerBackend`、`ResolveContainerBackend`、`RequiresTCPPluginTransport`、`NormalizePublishedLoopbackAddr` |
| Create | `internal/sandbox/runtime/backend_test.go` | 5 大运行时解析单测、`RequiresTCPPluginTransport` 矩阵与 `podman`/`docker`/`nerdctl` 各种 `port` 输出格式解析单测 |
| Modify | `internal/sandbox/runtime/spec.go` | `BuildRunArgs` 注入 `ExtraRunFlags`（`--log-driver=none`）与 `--runtime <oci>`、仅 `podman` 注入 `--http-proxy=false`、隔离内核校验 `network != "none"` |
| Modify | `internal/sandbox/runtime/podman.go` | `explicitBin` 与 `containers map[string]ContainerBackend` 账本、`CreateVolume`/`RemoveVolume` 读 `sandbox.Runtime`、`removeContainerWithVolumes` 区分 `-t 2`、`NodeContainerLayout` 隔离内核 TCP 端口映射、`Port` 归一化解析、`gvisor` `runGatekeeper` `run -d`+`exec -i` 保真执行、`DetectPlatform` 多 CLI 探测 |
| Modify | `internal/sandbox/runtime/podman_test.go` | 单实例交替操控 `podman`/`docker`/`nerdctl`/`katacontainer`/`gvisor` 的精确 CLI 与参数单测、`gvisor` `runGatekeeper` 标准输出捕获单测 |

---

## 3. 手把手保姆级执行步骤（严格按 Step 1 → Step 5 顺序执行）

### Step 1（Red）：新建 `backend_test.go` 并在 `podman_test.go` 补充失败单测

1. 新建 `internal/sandbox/runtime/backend_test.go`，编写测试：
   - `TestResolveContainerBackendMatrix`：验证 `""`/`"podman"`、`"docker"`、`"nerdctl"`、`"katacontainer"`（`CLIBin=="nerdctl"`, `OCIRuntime=="io.containerd.kata.v2"`, `IsolatedKernel==true`）、`"gvisor"`（`CLIBin=="nerdctl"`, `OCIRuntime=="io.containerd.runsc.v1"`, `ExtraRunFlags==[]string{"--log-driver=none"}`, `RequiresDetachedExec==true`, `IsolatedKernel==true`），以及传入 `explicitRuntimeBin="/custom/nerdctl"` 时仅覆盖 `CLIBin` 不丢失其余标志；
   - `TestRequiresTCPPluginTransport`：
     - `("linux", "podman")` / `("linux", "docker")` / `("linux", "nerdctl")` → `false`
     - `("linux", "katacontainer")` / `("linux", "gvisor")` → **`true`**
     - `("windows", "podman")` / `("darwin", "docker")` → `true`
   - `TestNormalizePublishedLoopbackAddr`：
     - `"127.0.0.1:49152\n"` → `("127.0.0.1:49152", 49152, nil)`
     - `"0.0.0.0:49153\n"` → `("127.0.0.1:49153", 49153, nil)`
     - `"19500/tcp -> 0.0.0.0:55001\n"`（`nerdctl port` 箭头格式）→ `("127.0.0.1:55001", 55001, nil)`
     - `"-> 127.0.0.1:55002\n"` → `("127.0.0.1:55002", 55002, nil)`
     - `""` 或 `"garbage"` → 返回非 `nil` 错误。

2. 在 `internal/sandbox/runtime/podman_test.go` 新增测试：
   - `TestPodmanEngineMultiRuntimeDispatch`：使用单个 `NewPodmanEngine(PodmanEngineOptions{Runner: fakeRunner})`（注意 `RuntimeBin` 留空！）：
     - 启动 `katacontainer` 节点容器（`HostOS: "linux"`）：断言调用 `"nerdctl"`，参数含 `"--runtime", "io.containerd.kata.v2"` 和 `"-p", "127.0.0.1::19500"`，**不含** `"--http-proxy=false"` 且**不挂载** `/.sofa/plugin`；随后对该容器调 `Exec`、`ReapProcesses`、`StopNodeContainer`，断言全部调用 `"nerdctl"` 且 `StopNodeContainer` 参数为 `["rm", "-f", "-v", name]`（**无 `"-t", "2"`**）；
     - 启动 `docker` 节点容器（`HostOS: "linux"`）：断言调用 `"docker"`，挂载 `/.sofa/plugin`，`StopNodeContainer` 参数为 `["rm", "-f", "-v", name]`；
     - 启动 `podman` 节点容器（`HostOS: "linux"`）：断言调用 `"podman"`，含 `"--http-proxy=false"`，`StopNodeContainer` 参数仍为 `["rm", "-f", "-v", "-t", "2", name]`；
   - `TestPodmanEngineGVisorStandaloneGatekeeperUsesDetachedExec`：
     - 子用例 1（`ExistingContainerName == ""`、`Sandbox.Runtime == "gvisor"`、无 `ContainerNesting`）：调用 `RunGatekeepers`，断言引擎依次执行 `nerdctl run -d --log-driver=none --runtime io.containerd.runsc.v1 ...` → `nerdctl exec -i ...`（正确拿到 `ExecResult.Stdout` 与退出码）→ **在 `snap.reconcileAndRestore` 恢复脏文件之前** 同步执行 `nerdctl rm -f -v <gkContainer>`；
     - 子用例 2（`ExistingContainerName == ""`、`Sandbox.Runtime == "gvisor"`、且 `Sandbox.ContainerNesting != nil`）：同样走后台 `run -d` + `exec -i` + 同步 `RemoveContainer` 路径（绝不因配置了 `ContainerNesting` 而退回前台 `run --rm` 丢弃输出！）；
   - `TestPodmanEngineCrossInstanceRemoveContainerNeverSilentlyLeaks`：由引擎实例 `e1` 启动一个 `katacontainer` 容器（记录在包级进程共享账本中，或模拟进程重启后新建空账本引擎实例 `e2`）：当对 `e2.RemoveContainer(ctx, name)` 发起清理时，即使 `podman rm` 返回 `"Error: no such container"`（`isAbsentResource`），也**绝对不能提前把 `nerdctl` 管理的 Kata MicroVM 当作已删除返回 `nil`**，必须精确路由或遍历本机可用 CLI 调用 `nerdctl rm -f -v <name>` 真正销毁该容器！

---

### Step 2（Green）：创建 `internal/sandbox/runtime/backend.go`

完整实现以下导出类型与函数：

```go
package runtime

import (
	"fmt"
	"net"
	"strconv"
	"strings"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
)

const (
	KataOCIRuntime   = "io.containerd.kata.v2"
	GVisorOCIRuntime = "io.containerd.runsc.v1"
)

type ContainerBackend struct {
	SandboxRuntime         string
	CLIBin                 string
	OCIRuntime             string
	ExtraRunFlags          []string
	RequiresDetachedExec   bool
	SupportsRmTimeout      bool
	DisablePodmanHTTPProxy bool
	IsolatedKernel         bool
}

func ResolveContainerBackend(sandboxRuntime, explicitRuntimeBin string) (ContainerBackend, error) {
	rt := strings.ToLower(strings.TrimSpace(sandboxRuntime))
	var b ContainerBackend
	switch rt {
	case "", sandboxspec.PodmanRuntime:
		b = ContainerBackend{
			SandboxRuntime:         sandboxspec.PodmanRuntime,
			CLIBin:                 "podman",
			SupportsRmTimeout:      true,
			DisablePodmanHTTPProxy: true,
		}
	case sandboxspec.DockerRuntime:
		b = ContainerBackend{
			SandboxRuntime: sandboxspec.DockerRuntime,
			CLIBin:         "docker",
		}
	case sandboxspec.NerdctlRuntime:
		b = ContainerBackend{
			SandboxRuntime: sandboxspec.NerdctlRuntime,
			CLIBin:         "nerdctl",
		}
	case sandboxspec.KataRuntime:
		b = ContainerBackend{
			SandboxRuntime: sandboxspec.KataRuntime,
			CLIBin:         "nerdctl",
			OCIRuntime:     KataOCIRuntime,
			IsolatedKernel: true,
		}
	case sandboxspec.GVisorRuntime:
		b = ContainerBackend{
			SandboxRuntime:       sandboxspec.GVisorRuntime,
			CLIBin:               "nerdctl",
			OCIRuntime:           GVisorOCIRuntime,
			ExtraRunFlags:        []string{"--log-driver=none"},
			RequiresDetachedExec: true,
			IsolatedKernel:       true,
		}
	case "kirk":
		b = ContainerBackend{
			SandboxRuntime: "kirk",
			CLIBin:         "kirk",
		}
	default:
		return ContainerBackend{}, fmt.Errorf("unsupported container sandbox runtime %q", sandboxRuntime)
	}
	if override := strings.TrimSpace(explicitRuntimeBin); override != "" {
		b.CLIBin = override
	}
	return b, nil
}

// RequiresTCPPluginTransport reports whether go-plugin must use 127.0.0.1::<port> TCP + AutoMTLS
// instead of a bind-mounted Unix domain socket. Non-Linux hosts and isolated-kernel Linux runtimes
// (Kata MicroVM virtiofs, gVisor Sentry) cannot forward host AF_UNIX connect() across kernels.
func RequiresTCPPluginTransport(hostOS, sandboxRuntime string) bool {
	h := strings.ToLower(strings.TrimSpace(hostOS))
	return h != "linux" || sandboxspec.IsIsolatedKernelRuntime(sandboxRuntime)
}

// NormalizePublishedLoopbackAddr parses the first non-empty line of `<runtime> port <c> <port>`
// (supporting "127.0.0.1:49152", "0.0.0.0:49152", "[::]:49152", and nerdctl's "19500/tcp -> 0.0.0.0:49152")
// into ("127.0.0.1:<port>", <port>, nil).
func NormalizePublishedLoopbackAddr(raw string) (string, int, error) {
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if idx := strings.LastIndex(trimmed, "->"); idx >= 0 {
			trimmed = strings.TrimSpace(trimmed[idx+2:])
		}
		colonIdx := strings.LastIndex(trimmed, ":")
		if colonIdx < 0 || colonIdx == len(trimmed)-1 {
			return "", 0, fmt.Errorf("container runtime reported malformed port mapping %q", line)
		}
		port, err := strconv.Atoi(strings.TrimSpace(trimmed[colonIdx+1:]))
		if err != nil || port <= 0 || port > 65535 {
			return "", 0, fmt.Errorf("container runtime reported malformed port mapping %q", line)
		}
		return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), port, nil
	}
	return "", 0, fmt.Errorf("container runtime returned empty port mapping")
}
```

---

### Step 3（Green）：更新 `internal/sandbox/runtime/spec.go`

在 `buildRunArgs(layout SessionMountLayout, sidecarName string)`（原第 `357-425` 行）：
1. 解析 `backend, err := ResolveContainerBackend(layout.Sandbox.Runtime, "")`（出错直接返回）；
2. 将第 `379` 行的网络检查改为：
   ```go
   if layout.ForAgentSession && RequiresTCPPluginTransport(hostOS, layout.Sandbox.Runtime) && layout.Sandbox.Network == "none" {
       return nil, fmt.Errorf(
           "agent session on host OS %q with runtime %q cannot use sandbox network = \"none\" (loopback port forwarding is required to reach harness plugins)",
           hostOS, layout.Sandbox.Runtime,
       )
   }
   ```
3. 在构造 `args := []string{"run", "--rm"}` 紧后方（`--init` 之前），依次追加：
   ```go
   args = append(args, backend.ExtraRunFlags...)
   if backend.OCIRuntime != "" {
       args = append(args, "--runtime", backend.OCIRuntime)
   }
   ```
   （注意：保持 `podman` 的现有参数顺序 **100% 不变**，确保 `device_args_test.go:109` 的 `TestBuildRunArgsEmptyAllocationIsByteIdenticalToHEAD` 一字不差通过！）
4. 第 `421` 行 `--http-proxy=false` 改为 `if backend.DisablePodmanHTTPProxy { args = append(args, "--http-proxy=false") }`。

---

### Step 4（Green）：更新 `internal/sandbox/runtime/podman.go`

1. **保存 `explicitBin` 与容器账本**：
   - 在 `PodmanEngine` 结构体新增私有字段：
     ```go
     explicitBin string
     containers  map[string]ContainerBackend
     ```
   - 在 `NewPodmanEngine(opts)` 中记录 `explicit := strings.TrimSpace(opts.RuntimeBin)`，当 `explicit == ""` 时 `RuntimeBin` 仍设为 `"podman"`（兼容外部字段读取），`explicitBin: explicit`！
   - 新增辅助方法 `e.effectiveExplicitBin() string`：若 `e == nil` 返回 `""`；若 `e.explicitBin != ""` 返回 `e.explicitBin`；若 `strings.TrimSpace(e.RuntimeBin) != "" && strings.TrimSpace(e.RuntimeBin) != "podman"`（兼容测试直接构造 `&PodmanEngine{RuntimeBin: "custom"}`！）返回 `strings.TrimSpace(e.RuntimeBin)`；否则返回 `""`。
   - 新增 `e.backendForSandbox(cfg sandboxspec.SandboxConfig) (ContainerBackend, error)`：调用 `ResolveContainerBackend(cfg.Runtime, e.effectiveExplicitBin())`。
   - 新增包级进程内共享注册表 `var globalContainerBackends sync.Map`（键 `string` → 值 `ContainerBackend`），使同一进程内不同 `PodmanEngine` 实例（如 `WorkerRunner` 与守护清理器）100% 共享容器归属：`e.rememberContainer(name, b)` 同时写入 `e.containers[name] = b` 与 `globalContainerBackends.Store(name, b)`；`e.forgetContainer(name)` 同时从两处删除；`e.lookupContainerBackend(name) (ContainerBackend, bool)` 先查 `e.containers`，未命中再查 `globalContainerBackends`！
2. **替换所有硬编码 `e.runtimeBin()` 调用并封堵跨实例 `isAbsentResource` 静默泄漏**：
   - `CreateVolume` / `RemoveVolume`（及新增 `removeVolumesWithBin(ctx, cliBin, names...)`）：用 `e.backendForSandbox(sandbox)` 解析 `CLIBin`；
   - `removeContainerWithVolumes(ctx, containerName)`：
     - 若 `b, ok := e.lookupContainerBackend(containerName); ok`：直接用 `b.CLIBin` 执行 `rm`（`b.SupportsRmTimeout == true` 时传 `[]string{"rm", "-f", "-v", "-t", "2", containerName}`，否则传 `[]string{"rm", "-f", "-v", containerName}`），成功或 `isAbsentResource(stderr)` 时调用 `e.forgetContainer(containerName)`；
     - **兜底防泄漏（未命中账本，例如 Worker 重启后回收孤儿容器）**：若 `e.effectiveExplicitBin() != ""` 仅调该显式二进制；否则对候选列表 `[]ContainerBackend{{CLIBin: "podman", SupportsRmTimeout: true}, {CLIBin: "docker"}, {CLIBin: "nerdctl"}}` 中满足 `exec.LookPath(cand.CLIBin) == nil`（若本机均不在 `PATH` 如纯 `fakeRunner` 单测，则退回 `e.runtimeBin()`）的**每一个可用 CLI 依次执行幂等 `rm`**——**绝不允许 `podman rm` 报 `no such container` 就提前返回 `nil` 漏删 `nerdctl`/`docker` 容器**！只有全部可用 CLI 均成功或确认 `isAbsentResource` 后才返回 `nil`；
   - `Exec`（以及若 Track C 已存在 `ExecStream` 时一并更新）、`ReapProcesses`、`Port`：优先调 `e.lookupContainerBackend(containerName)` 取 `CLIBin`（未命中回退 `e.runtimeBin()`）；`Port` 内部改用 `NormalizePublishedLoopbackAddr(stdout)` 返回标准化 `127.0.0.1:<port>`，`StartNodeContainer` 复用 `NormalizePublishedLoopbackAddr` 解析 `HostPluginPort`；
   - `StartDetached`、`StartNodeContainer`、`runGatekeeper`：在执行 `run` 之前调用 `e.rememberContainer(name, backend)`，并使用 `backend.CLIBin` 执行 `run`（`prepareNestingRunArgs` 与 `waitForSidecar` 同样传入 `backend.CLIBin`）；
   - `NodeContainerLayout`（原第 `1207` 行）：将 `publishPort := hostOS != "linux"` 替换为 `publishPort := RequiresTCPPluginTransport(hostOS, spec.Sandbox.Runtime)`；并将第 `1239` 行 `if hostOS == "linux"` 替换为 `if !publishPort`！
   - **`runGatekeeper` 的 `gvisor` 标准流保真分支与零 TOCTOU 同步清理**：当 `backend.RequiresDetachedExec` 为 `true` 时（**注意：不加 `spec.Sandbox.ContainerNesting == nil` 限制**，使开启或未开启 `ContainerNesting` 的独立 `gvisor` Gatekeeper 一律走此保真路径）：
     1. 用 `Detached: true`、`SharedNodeContainer: true`、`Entrypoint: "/bin/sh"`、`Args: []string{"-c", NodeContainerBlockingScript}` 经 `e.prepareNestingRunArgs(layout)` 启动后台容器 `containerName`（同时挂兜底 `removed := false; defer func() { if !removed { ... } }()` 防早退泄漏）；
     2. 在 `gkCtx` 超时控制下调用 `e.Exec(gkCtx, containerName, gk.WorkingDir, cmd, nil, nil)` 获取 `result.Stdout`、`result.Stderr`、`result.ExitCode`；
     3. **严格防 TOCTOU 时序（必须在 `if ctx.Err() != nil` 与 `snap.reconcileAndRestore(ctx, ga)` 之前！）**：在 `e.Exec` 返回的下一行，立即用独立 `5s` `cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)` **同步执行 `e.RemoveContainer(cleanupCtx, containerName)`**（置 `removed = true`）彻底杀死后台 gVisor 容器及其可能残留的写盘子进程（以及关联的嵌套 Sidecar），**然后再对静止的宿主机目录执行 `snap.reconcileAndRestore(ctx, ga)`** 与 `GatekeeperFailure` 判定！
   - `DetectPlatform`：若 `e.effectiveExplicitBin() != ""` 仅测该二进制；否则依次尝试 `["podman", "docker", "nerdctl"]`（对每个候选尝试 `formats` 模板，首个解析出合法 `OS/Arch` 的即返回）。

---

### Step 5（Verify & Commit Gate）：格式化、全仓回归测试与提交

```powershell
gofmt -s -w ./internal/sandbox/runtime
git diff --exit-code internal/actor/ internal/third_party/wontonsched/ internal/harness/ internal/worker/
go vet ./...
go test -v -race ./internal/sandbox/runtime/... -count=1
go test ./... -count=1
```
