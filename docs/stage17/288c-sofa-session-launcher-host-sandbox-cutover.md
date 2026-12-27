# 分片 288c：`sofa` `SessionLauncher` 与 `SidecarExecutor` 切流至宿主托管 Sandbox RPC（全量零本地容器 CLI）

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§3.1–§3.3）与前置分片 [285d-sofa-sidecar-migration-and-interact-bridge.md](./285d-sofa-sidecar-migration-and-interact-bridge.md)、[286a-sandbox-manager-spi-and-runtime-rpcs.md](./286a-sandbox-manager-spi-and-runtime-rpcs.md)、[288b-sofa-runner-host-sandbox-cutover.md](./288b-sofa-runner-host-sandbox-cutover.md)。
> **所属阶段**：Stage 17 Track B（Track B 收官片：替换 `ExecContainerRunner`/`ContainerRunner` 的直接本地容器 CLI 调用，实现外部 `cmd/sofa-executor` 模式 100% 零宿主机容器特权）
> **前置依赖**：`285d`、`286d`、`288a`、`288b`。
> **工作量预算**：`C=3, B=2 (hashicorp/go-plugin runner.Runner + executor.SandboxManager), L=3 (sofa_worker_executor.go(3,357) 局部接线 + sidecar_manager.go/sandbox_rpc_engine.go 局部 + 新增 sandbox_plugin_runner.go(~280) 与 sandbox_session_launcher.go(~250)), S=3 (io.Pipe 防死锁与后代进程树强杀、TCP 五主机/108B UDS AddrTranslator、LLMProxy 包装与孤儿侧车回滚), G=0 => SWU=11`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **实现基于 `executor.SandboxManager.ExecStream` 的 `hashicorp/go-plugin` `runner.Runner` + `runner.AddrTranslator` + `ForceStop`（`internal/worker/runner/sandbox_plugin_runner.go`）**：
     - 定义 `sandboxPluginRunner` 实现 `var _ runner.Runner = (*sandboxPluginRunner)(nil)`、`var _ runner.AddrTranslator = (*sandboxPluginRunner)(nil)` 及 `ForceStop(ctx context.Context) error`（供 `nib/harness/runtime/client.go:370-383,940-965` `runnerCapture.forceStop` 强杀调用）：
       - **握手环境变量过滤与重写（对齐 `exec_runner.go:154-156` + 守卫 `286d` 代理保留键）**：从 `go-plugin` 传入的 `cmd.Env` 中**仅白名单保留 `NIB_HARNESS_PLUGIN`、`SOFA_HARNESS_PLUGIN` 与 `PLUGIN_*`**（完整保留 AutoMTLS 所需的 `PLUGIN_CLIENT_CERT` 等，天然绝不透传会被 `286d` 拒绝的 `SOFA_LLM_PROXY_*`/`NIB_LLM_PROXY_*`）；TCP 模式下剔除 `PLUGIN_UNIX_SOCKET_DIR`/`PLUGIN_MIN_PORT`/`PLUGIN_MAX_PORT` 并固定注入 `PLUGIN_MIN_PORT=<containerPort>` 与 `PLUGIN_MAX_PORT=<containerPort>`；UDS 模式下强制注入 `PLUGIN_UNIX_SOCKET_DIR=<containerPluginDir>`；
       - **`Start(ctx)` 生命周期与防 `io.Pipe` 死锁**：入口先校验 `ctx.Err()`，随后派生独立的 **`execCtx, execCancel := context.WithCancel(context.Background())`**（绝不绑定 `Start(ctx)`——`go-plugin` 在 `Start` 返回后会立即取消该 `ctx`！）驱动后台 `sb.ExecStream` 协程（以 `/bin/sh -c 'echo $$ > <pidFile>; exec "$@"'` 包装插件入口记录容器内 PID）；`onChunk` 回调中对 `stderr` 先无阻塞写入 `tailBuffer(8192)` 诊断缓冲，再写 `stdoutW`/`stderrW`，遇 `execCtx.Err() != nil` 或 `io.ErrClosedPipe` 立即干净退出不死锁；`ExecStream` 返回后将非零 `res.ExitCode` 转为非 nil 错误存入 `waitErr`，关闭写端并关闭 `waitDone`；
       - **`ID()` 与 `Wait(ctx)`**：共享长驻容器模式下 `ID()` 返回 **`req.NodeContainer.ContainerName`**（对齐 `ExecContainerRunner.ID()`，确保 `WorkerRunner` 将 `handle.ContainerID()` 传入 `ToolExecFactory` → `sandboxRPCEngine.Exec` 时键 100% 匹配）；独立侧车模式返回独立容器名；`Wait(ctx)` 阻塞至 `waitDone` 并返回 `waitErr`（非零退出码必返非 nil 错误）；
       - **精确 `PluginToHost` / `HostToPlugin`**：
         - **TCP 模式**（`UseTCPPlugin || hostOS != "linux"`）：`PluginToHost` 严格对齐 `exec_runner.go:356-365`，匹配全部 5 种回环/通配主机写法 **`{"127.0.0.1", "0.0.0.0", "::", "::1", ""}`** 且端口等于 `strconv.Itoa(containerPort)`，翻译为 `("tcp", fmt.Sprintf("127.0.0.1:%d", hostPort))`；`HostToPlugin` 对称翻译；
         - **Unix Socket 模式**（Linux 非隔离内核）：校验裸 socket 文件名合法（`validPluginSocketName`），若调 `sb.ForwardEndpoint` 做校验须剥离其返回的 `"unix://"` 前缀，返回 `("unix", filepath.Join(dialSocketDir, name))`（Linux 下路径长度 `> 64` 时复用 `node_container.go:296-326` `shortNodePluginSocketDir` 规避 108 字节 `sockaddr_un.sun_path` 上限）；
       - **防死锁 `Kill(ctx)` / `ForceStop(ctx)` 与进程树/侧车回收**：
         1. 调用 `execCancel()` 并立即执行 **`stdoutW.CloseWithError(io.EOF)` 与 `stderrW.CloseWithError(io.EOF)`**（无锁解除 `onChunk` 写端与 `go-plugin` 读端双向阻塞）；
         2. 经 `sync.Once` 以脱离上下文（`15s` 超时）执行清理：共享容器模式下通过 `sb.ExecStream` 运行 `/proc/[0-9]*/stat` 后代进程树强杀脚本并 `rm -f <pidFile>`（对齐 `exec_runner.go:254-279`，杜绝孤儿 CLI/工具子进程）；独立 Sidecar 容器模式下逆序执行 `sb.RemoveContainer(containerID)` + `sb.DestroySandbox(ownedSandboxID)` 并清理 `scratch_dir` 内 socket 目录及短路径别名；
         3. 以有界超时（`3s`）等待 `waitDone` 结束，杜绝 `-race` 下 goroutine 泄漏。
  2. **实现 `sandboxRPCSessionLauncher` 与非破坏性接线（`sandbox_session_launcher.go`、`sandbox_rpc_engine.go`、`sidecar_manager.go`、`sofa_worker_executor.go`）**：
     - 在 `internal/worker/runner/sandbox_rpc_engine.go` 新增包内并发安全辅助方法 `func (e *sandboxRPCEngine) lookupContainer(containerName string) (sandboxID, containerID string, ok bool)`（持 `e.mu.RLock()`，nil-safe）；
     - 新建 `internal/worker/runner/sandbox_session_launcher.go` 实现 `var _ SessionLauncher = (*sandboxRPCSessionLauncher)(nil)`：
       - 使用既有导出 API 组合 `go-plugin` 客户端（**对齐 `exec_runner.go:473-488`，绝不使用不存在的 `OpenPluginWithRunner` 或会泄漏 `/tmp/s-XXXX` 的 `NewRunnerOpener`**）：
         ```go
         cfg := harnessruntime.NewClientConfig(openerOpts) // 保留 AutoMTLS: true, SkipHostEnv: true, sdk.Handshake, v2GRPCPlugin
         cfg.RunnerFunc = func(l hclog.Logger, cmd *exec.Cmd, tmpDir string) (runner.Runner, error) {
             return newSandboxPluginRunner(...) // 每次调用均返回全新实例以支持 GRPCClientOpener.Relaunch
         }
         opener, err := harnessruntime.NewOpenerFromClientConfig(cfg) // ownRunnerSocket = false
         ```
       - **共享长驻节点容器路径（`req.NodeContainer != nil`）**：经 `rpcEngine.lookupContainer(req.NodeContainer.ContainerName)` 取 `(sandboxID, containerID)`，按 `req.NodeContainer.PluginPortForRole(req.NodeContainer.Role(req.Phase))` 取 `(containerPort, roleHostPort)`（支持 `19500`/`19501`/`19502` `duo_review` 三专家并发），构造 `sandboxPluginRunner`；
       - **独立只读 Sidecar 容器路径（`req.NodeContainer == nil`，供 `SidecarExecutor` 调用）**：
         - 调用 `prepareHarnessPlugin` + `sessionMountLayoutFor`（及 `len(req.GoTools) > 0` 时 `prepareLaunchTools`）；
         - 复用 `288b` `sandbox_rpc_mounts.go` 单挂载转换逻辑将 `SessionMountLayout` 挂载（`ComputeWorkspaceMounts(HostWorkspaceDir, true, nil)`、`BundleDir`、`ImportsDir`、`ArtifactsDir`、`HarnessDir`、`SessionStoreDir` rw、可选 `ToolsDir`、`Sandbox.Mounts`）转为 `scratch_dir`/`named:` `ContainerMount`（**显式忽略 `layout.LLMProxySocketPath`**，改由 `UseLLMProxy: l.useLLMProxy` 让宿主挂载 `/.nib/llm-proxy.sock`，避免 `llmProxySessionLauncher` 触碰牢笼拒载）；
         - 在 `RunnerFunc`/`Start` 内调用 `sb.CreateSandbox` → `sb.CreateContainer`（显式传 `Command: []string{"/bin/sh"}`、`Args: []string{"-c", sandboxruntime.NodeContainerBlockingScript}` 防止 `KeepAlive: false` 导致容器立即退出、`WorkingDir: DefaultContainerWorkingDir`、`Env: {"HOME": "/tmp/sofa-home", "TMPDIR": "/tmp", "GIT_OPTIONAL_LOCKS": "0"}`、`UseLLMProxy: l.useLLMProxy`；由 `sandboxruntime.RequiresTCPPluginTransport(hostOS, req.Sandbox.Runtime)` 判定 `useTCP`，`useTCP == true` 时传 `ExposePorts: []uint32{19500}`，`useTCP == false` 时在 `scratchDir` 下 `os.MkdirTemp(scratchDir, "sidecar-pl-*")` (`0o700`) 并挂载至 `ContainerPluginDirForRoot(root)`）→ `sb.StartContainer`（任一步失败或 TCP 模式缺失 `ForwardedPorts[19500]` 时立即以脱离上下文回滚 `RemoveContainer` + `DestroySandbox`）；
     - 在 `internal/worker/runner/sidecar_manager.go` 新增向后兼容方法 **`RegisterTaskWithOpener(..., opener SidecarOpener)`**（既有 `RegisterTask` 透传 `opener = nil`，保障 `285d` 全部单测零破坏；非 nil 时该任务优先使用 per-task `opener`）；
     - 在 `internal/worker/runner/sofa_worker_executor.go`（`L2436-2450` 及 `prepareRun`/`Execute`）：
       - 当 `e.SandboxEngine == nil && e.SessionLauncher == nil && rt != nil && rt.Sandboxes() != nil`（外部 `cmd/sofa-executor` 模式）时：
         1. 主执行 `resolveSessionLauncher` 构造 `&DispatchSessionLauncher{Host: &HostSessionLauncher{Installer: installer}, Container: rpcLauncher}`，并**当 `proxy != nil` 时沿用 `&llmProxySessionLauncher{inner: ..., proxy: proxy}` 包装**（对齐 `L2440-2449`）；
         2. 为每任务构造携带 `LLMProxy` 包装的 `taskSidecarOpener`（`ContainerLauncher` 包装 `&llmProxySessionLauncher{inner: rpcLauncher, proxy: proxy}`，`HostLauncher` 保留 `GIT_OPTIONAL_LOCKS=0` 并在 `proxy != nil` 时同样包装 `&llmProxySessionLauncher`，挂于 `workerRunBundle` 传给 `RegisterTaskWithOpener`），确保 LLMProxy 下 Sidecar Ask 正常注入 `cfg.LLMProxy` 端点而非直发虚拟 token；
       - 当 `e.SandboxEngine != nil` 或 `e.SessionLauncher != nil` 时，100% 保留原有嵌入式 `--dev` 与单测行为。
  3. **全量零本地容器 CLI 验收单测（`internal/worker/runner/sandbox_session_launcher_test.go`）**：
     - 覆盖 `sandboxPluginRunner` 共享容器与独立 Sidecar 容器模式：`cmd.Env` 白名单重写（保留 `PLUGIN_CLIENT_CERT`、剥离 `SOFA_LLM_PROXY_*`）、`Start` 独立上下文与 `io.Pipe` 握手、TCP 5 种主机写法（含 `0.0.0.0:19501`/`[::]:19502`）与 Linux 108B UDS `PluginToHost`/`HostToPlugin`、`Wait` 非零退出码、`Kill`/`ForceStop` 解除管道阻塞 + 后代进程树清理 + 独立侧车 `RemoveContainer`/`DestroySandbox` 回收、`StartContainer` 失败回滚；
     - 验证 `SofaWorkerExecutor` 外部插件模式下主会话与 `LLMProxy` Sidecar Ask 均 100% 经 `rt.Sandboxes()` 完成且正常注入 `cfg.LLMProxy`，彻底达成外部 `cmd/sofa-executor` 零本地 `podman`/`docker`/`nerdctl` CLI 调用。
- **严禁触碰的禁区**：
  - 严禁修改 `nib/...` 任何包（不调用不存在的 `OpenPluginWithRunner`，也不使用 `NewRunnerOpener`）；
  - 严禁修改 `SidecarManager.RegisterTask` 既有 7 参数签名或破坏 `e.SandboxEngine != nil` / `e.SessionLauncher != nil` 存量路径。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `internal/worker/runner/sandbox_plugin_runner.go` | 实现基于 `SandboxManager.ExecStream` 的 `go-plugin` `runner.Runner`/`AddrTranslator`/`ForceStop` 与 `cmd.Env` 重写 |
| Create | `internal/worker/runner/sandbox_session_launcher.go` | 实现 `NewOpenerFromClientConfig` 驱动的共享节点容器与独立只读 Sidecar 容器 `sandboxRPCSessionLauncher` |
| Modify | `internal/worker/runner/sandbox_rpc_engine.go` | 新增并发安全包内辅助方法 `lookupContainer(containerName)` 供共享容器会话复用 |
| Modify | `internal/worker/runner/sidecar_manager.go` | 新增向后兼容 `RegisterTaskWithOpener` 支持每任务独立 `SidecarOpener` |
| Modify | `internal/worker/runner/sofa_worker_executor.go` | `L2436-2450` 及 `prepareRun`/`Execute` 在外部插件模式接线 `llmProxySessionLauncher` 包装的 `rpcLauncher` 与每任务 `SidecarOpener` |
| Create | `internal/worker/runner/sandbox_session_launcher_test.go` | 覆盖 `sandboxPluginRunner` 全契约、`0.0.0.0`/`[::]` 翻译、`LLMProxy` Sidecar 注入、`StartContainer` 回滚与零本地 CLI 验收 |

---

## 3. 实施要点与验收门禁

1. **零死锁、零孤儿与零本地容器 CLI 铁律**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；必须使用 `NewClientConfig` + `NewOpenerFromClientConfig`（`ownRunnerSocket=false`）且每次 `RunnerFunc` 返回新实例；`Start(ctx)` 严禁将插件执行上下文绑定到 `Start` 的入参 `ctx`；`Kill`/`ForceStop` 必须调用 `CloseWithError(io.EOF)` 解除管道写端阻塞并回收后代进程树或独立侧车容器；`sandboxRPCSessionLauncher` 必须忽略 `LLMProxySocketPath` 并与 `llmProxySessionLauncher` 协同工作。至此 Track B（`286a`–`288c`）全部闭环，外部 `cmd/sofa-executor` 达成 100% 零宿主机容器引擎特权。
2. **验收命令**：
   - `go test -race ./internal/worker/runner/... ./cmd/sofa-executor/...`
   - `go run ./scripts/check-go-quality.go`
