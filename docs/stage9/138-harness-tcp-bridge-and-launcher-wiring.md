# 分片 138：跨内核 `go-plugin` 回环 TCP 握手接线与全 4 处外部容器启动器 `nerdctl` 统一路由

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [multi-runtime-sandbox-and-nested-virt-scheduling-design.md](./multi-runtime-sandbox-and-nested-virt-scheduling-design.md) §2–§3。
> **前置依赖**：`137`（`ResolveContainerBackend`、`RequiresTCPPluginTransport`、`NormalizePublishedLoopbackAddr`）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：消除主仓除 `PodmanEngine` 以外其余 **4 处容器启动入口**原先直接把 `sandbox.Runtime` 当作可执行文件名（这会导致执行不存在的 `"katacontainer"` 或 `"gvisor"` 二进制报错）以及 CLI 启动时把默认 `RuntimeBin` 死锁为 `"podman"` 的问题：
  1. `internal/harness/runtime/{container_runner,exec_runner}.go`：接入 `ResolveContainerBackend`（用 `"nerdctl"` 执行 `exec` / `run` / `rm`）、支持 Linux 隔离内核 `UseTCPPlugin`（走 `127.0.0.1:<HostPluginPort>` `AutoMTLS` TCP 握手）、`ContainerRunner.Kill()` 对 `docker`/`nerdctl` 去掉 `-t 2`、以及 `ContainerRunner` 在 `gvisor`（`RequiresDetachedExec == true`）下先 `run -d` 再 `exec -i` 防止前台丢握手输出；
  2. `internal/worker/runner/{host_launcher,node_container,types}.go`：放行 `"katacontainer"` / `"gvisor"`，将 `NodeContainerTarget.RuntimeBin` 设为解析后的 `backend.CLIBin`（`"nerdctl"`）并透传 `UseTCPPlugin`；
  3. `internal/worker/daemon/daemon.go`：`OneShotContainerRunner.RunOnce`（`action "tool"` 与 `trap "probe"`）通过 `ResolveContainerBackend` 调用 `"nerdctl"`，并在 `gvisor`（`RequiresDetachedExec == true`）下走 `run -d` + `exec -i` + `defer rm -f -v` 保真捕获工具 `stdout`；
  4. `internal/cli/{worker_cmd,server_cmd}.go`：当用户未显式传 `--runtime-bin` 时，不再强行赋默认值 `"podman"`，而是传 `""` 让 `PodmanEngine` 按每次任务的 `sandbox.Runtime` 动态分派！
- **严禁触碰的禁区**：
  - **严禁**修改 `internal/actor/*`、`wontonsched`、`web/*` 或 `sidecar*.go`（嵌套 Sidecar 在 `139`–`140` 处理）。

---

## 2. 精确修改文件清单（共 11 个文件）

| 操作 | 相对路径 | 修改要点 |
| :---: | :--- | :--- |
| Modify | `internal/harness/runtime/exec_runner.go` | `ExecRunnerSpec.UseTCPPlugin`、`tcpPluginMode()` 替换硬编码 `HostOS != "linux"` |
| Modify | `internal/harness/runtime/container_runner.go` | `ResolveContainerBackend`、`RequiresTCPPluginTransport`、`NormalizePublishedLoopbackAddr`、`Kill()` 按 `SupportsRmTimeout` 决定是否传 `-t 2`、`gvisor` `RequiresDetachedExec` 守护+`exec -i` |
| Modify | `internal/harness/runtime/bridge_test.go` | 新增 Linux 下 `katacontainer`/`gvisor` TCP 翻译、`nerdctl port` 箭头格式与无 `-t` `Kill` 单测 |
| Modify | `internal/worker/runner/host_launcher.go` | `isContainerSandboxRuntime` switch 加入 `"katacontainer", "gvisor"` |
| Modify | `internal/worker/runner/node_container.go` | `startNodeContainerForEpoch` 用 `RequiresTCPPluginTransport` 与 `ResolveContainerBackend` 填充 `NodeContainerTarget` |
| Modify | `internal/worker/runner/types.go` | `NodeContainerTarget.UseTCPPlugin`；`ContainerSessionLauncher.Launch` 用 `ResolveContainerBackend` 取 `CLIBin` 并透传 `UseTCPPlugin` |
| Modify | `internal/worker/runner/host_launcher_test.go`、`node_container_test.go` | 验证 `katacontainer`/`gvisor` 走容器启动器、调用 `"nerdctl"` 且在 Linux 上启用回环 TCP 端口 |
| Modify | `internal/worker/daemon/daemon.go`、`daemon_test.go` | `OneShotContainerRunner.RunOnce` 用 `ResolveContainerBackend` 取 `CLIBin`、支持 `gvisor` `run -d` + `exec -i` + `rm -f -v` 并完整透传 `ToolIPCDir: req.ToolIPCDir` |
| Modify | `internal/cli/worker_cmd.go`、`server_cmd.go` | **[Blocker 修复]** 清空 `--runtime-bin` Cobra Flag 默认值 `"podman"` → `""`（第 `303` 与 `262` 行），并删除第 `170`、`429`、`720` 行的 `"podman"` 强制回退 |

---

## 3. 手把手保姆级执行步骤（严格按 Step 1 → Step 6 顺序执行）

### Step 1（Red）：先在 `bridge_test.go`、`host_launcher_test.go`、`node_container_test.go`、`daemon_test.go` 写失败单测

1. 在 `internal/harness/runtime/bridge_test.go`：
   - **定位并更新第 `755` 行存量断言**：将 `{"tcp", "0.0.0.0:19500"}` 从“不转换（原样返回）”用例移至**正向转换断言**，断言 `PluginToHost("tcp", "0.0.0.0:19500")` 与 `PluginToHost("tcp", "[::1]:19500")` 均返回 `("tcp", "127.0.0.1:49152", nil)`（对齐 `pkg/harnessplugin/plugin.go:180` 与 Python `handshake.py:450` 真实的 `"0.0.0.0:19500"` 握手输出！）；
   - 新增 `TestExecContainerRunnerLinuxIsolatedKernelUsesTCP`：构造 `ExecRunnerSpec{RuntimeBin: "nerdctl", HostOS: "linux", UseTCPPlugin: true, ContainerName: "c1", Entrypoint: "/.sofa/harness/work/p", HostPluginPort: 54321}`，断言生成的 `Args()` 含 `PLUGIN_MIN_PORT=19500` 与 `PLUGIN_MAX_PORT=19500`、**不含** `PLUGIN_UNIX_SOCKET_DIR`，且 `PluginToHost("tcp", "0.0.0.0:19500")` 与 `PluginToHost("tcp", "127.0.0.1:19500")` 均返回 `("tcp", "127.0.0.1:54321", nil)`；
   - 新增 `TestContainerRunnerResolvesNerdctlForKataOnLinux`：`SessionMountLayout{HostOS: "linux", Sandbox: SandboxConfig{Runtime: "katacontainer", Image: "alpine", Network: "bridge"}, HostWorkspaceDir: ws}`，`runtimeBin` 传 `""`，断言内部 `runtimeBin == "nerdctl"`、`runArgs` 含 `--runtime`、`io.containerd.kata.v2` 与 `-p`、`127.0.0.1::19500`。
2. 在 `internal/worker/runner/host_launcher_test.go` 第 `53` 行循环中加入 `"katacontainer", "gvisor"`；在 `node_container_test.go` 新增测试断言 `p.Sandbox.Runtime = "katacontainer"`（`HostOS: "linux"`）返回的 `NodeContainerTarget` 满足 `RuntimeBin == "nerdctl"` 且 `UseTCPPlugin == true`。
3. 在 `internal/worker/daemon/daemon_test.go` 新增测试：
   - `OneShotContainerRunner` 执行 `Sandbox.Runtime = "katacontainer"` 时，`Exec` 回调收到的 `runtimeBin == "nerdctl"` 且 `args` 含 `"--runtime", "io.containerd.kata.v2"`；
   - `OneShotContainerRunner` 执行 `Sandbox.Runtime = "gvisor"` 时，`Exec` 回调依次收到 `nerdctl run -d --log-driver=none --runtime io.containerd.runsc.v1 ...`、`nerdctl exec -i ...`、`nerdctl rm -f -v ...`，并完整返回 `exec` 的 `stdout`！

---

### Step 2（Green）：修改 `internal/harness/runtime/exec_runner.go` 与 `container_runner.go`

1. 在 `internal/harness/runtime/exec_runner.go`：
   - `ExecRunnerSpec`（第 `28` 行）新增字段：`UseTCPPlugin bool`；
   - 新增方法：`func (s ExecRunnerSpec) tcpMode() bool { return s.UseTCPPlugin || s.HostOS != "linux" }`；
   - 在 `normalize()`（第 `100-105` 行）：将 `s.HostOS == "linux"` 改为 `!out.tcpMode()`，将 `s.HostOS != "linux"` 改为 `out.tcpMode()`；
   - 在 `newExecContainerRunner()`（第 `120-124` 行）：调用 `buildContainerHandshakeEnv(srcEnv, norm.tcpMode())`，并将 `if norm.HostOS == "linux"` 改为 `if !norm.tcpMode()`；
   - `ExecContainerRunner` 结构体新增 `useTCP bool`（赋值为 `norm.tcpMode()`），在 `PluginToHost`（第 `296` 行）与 `HostToPlugin`（第 `320` 行）将 `if r.hostOS == "linux"` 统一替换为 `if !r.useTCP`；
   - **[Blocker 修复] 在 `ExecContainerRunner.PluginToHost`（第 `311` 行）接纳 `"0.0.0.0"` 与 `"::1"`**：
     ```go
     switch host {
     case "127.0.0.1", "0.0.0.0", "::", "::1", "":
     default:
     	return pluginNet, pluginAddr, nil
     }
     ```
2. 在 `internal/harness/runtime/container_runner.go`：
   - `ContainerRunner` 结构体新增字段：`supportsRmTimeout bool`、`useTCP bool`、`detachedBeforeExec bool`、`execArgs []string`；
   - 在 `newContainerRunner`（第 `65-105` 行）：
     - 调用 `backend, err := sandboxruntime.ResolveContainerBackend(baseLayout.Sandbox.Runtime, override)`（其中 `override := strings.TrimSpace(runtimeBin); if strings.EqualFold(override, strings.TrimSpace(baseLayout.Sandbox.Runtime)) { override = "" }`，防止把虚拟运行时名当成显式二进制路径）；
     - `useTCP := sandboxruntime.RequiresTCPPluginTransport(hostOS, baseLayout.Sandbox.Runtime)`；
     - 调用 `buildContainerHandshakeEnv(srcEnv, useTCP)`（将第 2 个参数从 `hostOS string` 改为 `useTCP bool`：`!useTCP` 走原 Linux Unix Socket 分支，`useTCP` 走原 TCP 19500 分支）；
     - `if !useTCP { layout.PluginSocketDir = tmpDir; layout.PublishPluginPort = false } else { layout.PluginSocketDir = ""; layout.PublishPluginPort = true }`；
     - 若 `backend.RequiresDetachedExec` 为 `true`（`gvisor`）：
       - 令后台守护容器 `bgLayout := layout`：`bgLayout.Detached = true`、`bgLayout.SharedNodeContainer = true`、`bgLayout.HandshakeEnv = nil`、`bgLayout.Entrypoint = "/bin/sh"`、`bgLayout.Args = []string{"-c", sandboxruntime.NodeContainerBlockingScript}`，生成 `runArgs`；
       - 生成 `execArgs`：`["exec", "-i", "-w", resolvedWorkDir, "-e", <sorted HandshakeEnv & Env>..., layout.ContainerName, layout.Entrypoint, <layout.Args>...]`；
       - 在 `Start(ctx)` 中：先用 `30s` 超时上下文 `bgCtx, cancel := context.WithTimeout(ctx, 30*time.Second)` 同步执行 `exec.CommandContext(bgCtx, r.runtimeBin, r.runArgs...).CombinedOutput()` 拉起后台 gVisor 容器，再将 `r.cmd = exec.Command(r.runtimeBin, r.execArgs...)` 绑定 `StdoutPipe`/`StderrPipe` 启动插件进程——**若 `StdoutPipe`、`StderrPipe` 或 `r.cmd.Start()` 任一步报错，必须立即用 `5s` 超时执行 `rm -f` 回滚销毁已拉起的后台容器**！并在 `doWait()` 中待 `r.cmd.Wait()` 结束后，若 `r.detachedBeforeExec` 为 `true` 则主动用 `5s` 超时执行一次 `rm -f <containerName>` 销毁后台 `sleep 3600` 守护容器；
   - 在 `Kill(ctx)`（第 `223` 行）：
     - `rmArgs := []string{"rm", "-f", r.containerName}`；若 `r.supportsRmTimeout` 为 `true` 则用 `[]string{"rm", "-f", "-t", "2", r.containerName}`；
   - 在 `PluginToHost`（第 `273`、`296-308` 行）：
     - 将 `if r.hostOS == "linux"` 改为 `if !r.useTCP`；
     - **防 WSL2 `stderr` 污染**：第 `296` 行 `exec.Command(r.runtimeBin, "port", r.containerName, portArg)` **必须改用 `.Output()`**（严禁再用 `.CombinedOutput()` 把 `wsl.exe` 代理告警混进端口输出；报错时可从 `*exec.ExitError` 提取 `Stderr` 拼入错误消息），再将纯净 `stdout` 送入 `sandboxruntime.NormalizePublishedLoopbackAddr(string(out))` 返回 `"tcp", addr, nil`！

---

### Step 3（Green）：修改 `internal/worker/runner/{host_launcher,node_container,types}.go`

1. `internal/worker/runner/host_launcher.go` 第 `142` 行：
   - `case "", "podman", "docker", "nerdctl", "katacontainer", "gvisor", "kirk": return true`
2. `internal/worker/runner/types.go`：
   - `NodeContainerTarget`（第 `133` 行）新增字段：`UseTCPPlugin bool`；
   - `ContainerSessionLauncher.Launch`（第 `292-325` 行）：
     - 在 `req.NodeContainer != nil` 分支：
       ```go
       rawBin := strings.TrimSpace(req.NodeContainer.RuntimeBin)
       if strings.EqualFold(rawBin, strings.TrimSpace(req.Sandbox.Runtime)) {
           rawBin = ""
       }
       backend, bErr := sandboxruntime.ResolveContainerBackend(req.Sandbox.Runtime, rawBin)
       if bErr != nil {
           return nil, bErr
       }
       runtimeBin := backend.CLIBin
       ```
       并在 `ExecRunnerSpec` 中传入 `UseTCPPlugin: req.NodeContainer.UseTCPPlugin || backend.IsolatedKernel`；
     - 在第 `319` 行单会话回退分支：调用 `backend, bErr := sandboxruntime.ResolveContainerBackend(req.Sandbox.Runtime, "")`，向 `OpenerOptions` 传 `RuntimeBin: backend.CLIBin`。
3. `internal/worker/runner/node_container.go`：
   - 第 `101` 行：`publishPluginPort := sandboxruntime.RequiresTCPPluginTransport(p.HostOS, p.Sandbox.Runtime)`；`if !publishPluginPort { pluginSocketDir = p.PluginSocketDir }`；
   - 第 `139` 行：`if !publishPluginPort { dialSocketDir = ... }`；
   - 第 `145-151` 行：通过 `backend, bErr := sandboxruntime.ResolveContainerBackend(p.Sandbox.Runtime, "")` 获取 `backend.CLIBin`，填入：
     ```go
     return &NodeContainerTarget{
         ContainerName:   handle.ContainerName,
         HostOS:          p.HostOS,
         RuntimeBin:      backend.CLIBin,
         PluginSocketDir: dialSocketDir,
         HostPluginPort:  handle.HostPluginPort,
         UseTCPPlugin:    publishPluginPort,
     }, nil
     ```

---

### Step 4（Green）：修改 `internal/worker/daemon/daemon.go` 与 `internal/cli/{worker_cmd,server_cmd}.go`

1. 在 `internal/worker/daemon/daemon.go` 的 `OneShotContainerRunner.RunOnce`（第 `2955-3007` 行）：
   - 将 `runtimeBin := strings.TrimSpace(req.Sandbox.Runtime)` 替换为：
     ```go
     backend, err := sandboxruntime.ResolveContainerBackend(req.Sandbox.Runtime, "")
     if err != nil {
         return actionruntime.ContainerRunResult{}, fmt.Errorf("action tool container runner: %w", err)
     }
     runtimeBin := backend.CLIBin
     ```
   - 当 `!backend.RequiresDetachedExec` 时：保持原有单次 `BuildRunArgs` → `execFn(ctx, runtimeBin, args, nil, req.Stdin)` 路径不变；
   - 当 `backend.RequiresDetachedExec` 为 `true`（`gvisor`）时：
     1. 用 `Detached: true`、`SharedNodeContainer: true`、`Entrypoint: "/bin/sh"`、`Args: []string{"-c", sandboxruntime.NodeContainerBlockingScript}`（其余挂载与 `AllocatedDevices` 保持一致，**若仓库已落地 Track C 分片 `133` 包含 `req.ToolIPCDir` 字段，必须同步透传 `ToolIPCDir: req.ToolIPCDir`**，`Env: nil`）构造 `bgArgs`；
     2. 调用 `_, bgStderr, bgExit, bgErr := execFn(ctx, runtimeBin, bgArgs, nil, nil)` 启动后台容器（失败或非 0 退出码时调 `r.removeContainer` 并返回错误）；
     3. 注册 `defer r.removeContainer(execFn, runtimeBin, containerName)`（将 `removeContainer` 参数升级为 `[]string{"rm", "-f", "-v", containerName}`）；
     4. 构造 `execArgs`：`["exec", "-i", "-w", resolvedWorkDir]` + 排序后的 `"-e", k+"="+v` + `[containerName]` + `req.Command...`，调用 `execFn(ctx, runtimeBin, execArgs, nil, req.Stdin)` 返回真实 `Stdout`/`Stderr`/`ExitCode`！
2. **[Blocker 修复] 清空 `--runtime-bin` 的 Cobra 默认值 `"podman"` 与强制回退**：
   - 在 `internal/cli/worker_cmd.go:303` 与 `internal/cli/server_cmd.go:262`：将两处 `cmd.Flags().StringVar(&runtimeBin, "runtime-bin", "podman", ...)` 的默认值 **`"podman"` 全部改为 `""`**，描述文案更新为 `"explicit container runtime CLI binary override (defaults to dynamic dispatch per sandbox.runtime)"`（若保留 `"podman"` 作为 Cobra 默认值，会直接覆盖全套动态分派逻辑导致多运行时失效！）；
   - 删除 `internal/cli/worker_cmd.go`（第 `170-173` 行）与 `internal/cli/server_cmd.go`（第 `429-432` 行与第 `720-723` 行）这 3 处 `if rtBin == "" { rtBin = "podman" }` 强制回退，直接将 `strings.TrimSpace(runtimeBin)`（未传时为 `""`）传给 `PodmanEngineOptions{RuntimeBin: ...}`！

---

### Step 5（Verify & Commit Gate）：格式化、全仓回归测试与提交

```powershell
gofmt -s -w ./internal/harness/runtime ./internal/worker ./internal/cli
git diff --exit-code internal/actor/ internal/third_party/wontonsched/
go vet ./...
go test -v -race ./internal/harness/runtime/... ./internal/worker/... ./internal/cli/... -count=1
go test ./... -count=1
```
