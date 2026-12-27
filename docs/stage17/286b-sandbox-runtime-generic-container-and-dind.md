# 分片 286b：`nib/sandbox/runtime` 通用容器、原始流式执行与沙箱级 DinD 侧车原语

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§3.1–§3.2）与前置分片 [283a-neutralize-sandbox-container-root-and-sidecar-tls.md](./283a-neutralize-sandbox-container-root-and-sidecar-tls.md)、[283b-generalize-managed-container-spec-and-roles.md](./283b-generalize-managed-container-spec-and-roles.md)、[286a-sandbox-manager-spi-and-runtime-rpcs.md](./286a-sandbox-manager-spi-and-runtime-rpcs.md)。
> **所属阶段**：Stage 17 Track B（宿主托管通用 Sandbox 能力第 2 片：仅扩展 `nib/sandbox/runtime` 通用容器/流式执行/网络/mTLS DinD 侧车原语，零改动既有 `Engine` 接口与 `StartManagedContainer`/`RunCommands`/`PodmanEngine.ExecStream`）
> **前置依赖**：`283a`、`283b`、`286a`。
> **工作量预算**：`C=3, B=1 (仅 nib/sandbox/runtime 包内增量扩展), L=3 (复用 podman.go/sidecar.go/sidecar_tls.go 既有内部原语，新增 generic_sandbox.go(~260) + generic_dind.go(~220) + dispatch.go(106) 透传), S=2, G=0 => SWU=9`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **冻结 `GenericSandboxEngine` 扩展接口与通用容器/原始流式执行（`nib/sandbox/runtime/generic_sandbox.go` + `dispatch.go` 透传）**：
     - 直接复用既有 `BindMount`（`spec.go:79`）与 `model.AllocatedDevice`（`spec.go:924` `deviceRunArgs`），在 `nib/sandbox/runtime/generic_sandbox.go` 冻结全部导出类型与接口（**包含 `RemoveContainer`**，不修改既有 `Engine` 接口，全仓零回归）：
       ```go
       type GenericContainerSpec struct {
           ContainerName    string                  // 空则生成 "nib-ctr-<uuid12>"
           Backend          ContainerBackend
           Image            string
           Command          []string
           Args             []string
           KeepAlive        bool                    // 仅当 KeepAlive && len(Command)==0 && len(Args)==0 时注入 /bin/sh -c NodeContainerBlockingScript
           WorkingDir       string                  // 空则省略 -w 沿用镜像 WORKDIR；非空须为干净 POSIX 绝对路径（拒绝 \、NUL、任意 .. 段）
           Env              map[string]string       // 拒绝空 key、=、NUL、\r、\n；按 key 升序渲染
           Labels           map[string]string       // 同上校验；按 key 升序渲染
           Network          string                  // ""/"none"/"host"/具体网络名
           Mounts           []BindMount
           ExposePorts      []uint32                // 每项须在 1..65535，去重升序渲染 -p 127.0.0.1::<port>
           MilliCPU         int64                   // >0 时按浮点核数（如 "1.5"）渲染 --cpus
           MemoryBytes      uint64                  // >0 时渲染 --memory "<bytes>b"
           AllocatedDevices []model.AllocatedDevice // 复用 deviceRunArgs
       }

       type GenericContainerResult struct {
           ContainerName  string
           ForwardedPorts map[uint32]uint32 // container_port -> loopback host_port
           ContainerIP    string            // 仅 bridge/自定义网络非空时探测；none/host 返回 ""
       }

       type GenericDinDSpec struct {
           SidecarName         string           // 空则生成 "nib-dind-<uuid12>"
           Backend             ContainerBackend
           NetworkName         string           // 必须非空，由 CreateSandboxNetwork 预先创建
           Image               string           // 空则默认 "docker:27-dind"
           TLSTempRoot         string           // 宿主私有目录（必须位于 scratch_dir 之外；空则 os.TempDir()）
           ClientExportHostDir string           // scratch_dir 内供主容器只读挂载的客户端证书导出目录
           StartupTimeout      time.Duration    // <=0 默认 30s
       }

       type GenericDinDHandle struct {
           SidecarName       string
           NetworkName       string
           DockerHost        string // "tcp://<sidecarIP>:2376"
           ClientCertHostDir string
           OuterTLSHostDir   string
           Backend           ContainerBackend
       }

       type GenericSandboxEngine interface {
           CreateSandboxNetwork(ctx context.Context, backend ContainerBackend, name string) error
           RemoveSandboxNetwork(ctx context.Context, backend ContainerBackend, name string) error
           StartSandboxDinDSidecar(ctx context.Context, spec GenericDinDSpec) (GenericDinDHandle, error)
           StopSandboxDinDSidecar(ctx context.Context, handle GenericDinDHandle) error
           StartGenericContainer(ctx context.Context, spec GenericContainerSpec) (GenericContainerResult, error)
           ExecStreamRaw(ctx context.Context, containerName, workDir string, command []string, env map[string]string, stdin io.Reader, stdout, stderr io.Writer) (ExecResult, error)
           RemoveContainer(ctx context.Context, containerName string) error
       }
       ```
     - **`StartGenericContainer` 关键不变量**：
       - **不破坏镜像默认入口**：`len(Command) > 0` 时渲染 `--entrypoint Command[0]` + `<image>` + `Command[1:]` + `Args`；`len(Command) == 0 && !KeepAlive` 时不传 `--entrypoint`，保留镜像自带 `ENTRYPOINT`/`CMD` 并将 `Args` 置于 `<image>` 之后；仅当 `KeepAlive && len(Command) == 0 && len(Args) == 0` 时注入 `--entrypoint /bin/sh <image> -c <NodeContainerBlockingScript>`；
       - **运行时兼容、并发端口锁与失败回滚**：统一不传 `--rm`（兼容 `nerdctl -d` 限制 `spec.go:687-690`）；`backend.DisablePodmanHTTPProxy` 时附加 `--http-proxy=false`（`spec.go:714-719`）；当 `len(ExposePorts) > 0 && backend.CLIBin == "nerdctl"` 时持有 `nerdctlPortAllocMu`（`podman.go:167-171`）直至全部 `e.Port()` 查询完成；先 `e.rememberContainer(name, backend)` 再执行 `run -d`；若 `run -d` 成功后任何 `e.Port()` 或 IP 探测失败，必须立即用 `e.cleanupContext()` 调用 `e.RemoveContainer` 回滚，绝不泄漏孤儿容器；
       - **网络 IP 探测**：仅当 `Network != "" && Network != "none" && Network != "host"` 时通过 `inspect --format isolatedSidecarIPFormat` 探测 `ContainerIP`（未分配时返回 `""` 而非报错）；
     - **`ExecStreamRaw` 关键不变量**：
       - 校验 `workDir` 为空或干净 POSIX 绝对路径（拒绝 `\`、NUL、任意 `..` 段，不经过强限 `/workspace` 的 `ResolveContainerWorkDir`）；
       - 复用 `e.containerBin`、`NewCappedBuffer(DefaultMaxCapturedStdioBytes + 1)` 与 `NewSafeStreamWriter`；子进程非零退出码返回 `(ExecResult{ExitCode: code}, nil)`，与 `PodmanEngine.ExecStream` 保持一致；
     - 在 `nib/sandbox/runtime/dispatch.go` 为 `*DispatchEngine` 实现 `var _ GenericSandboxEngine = (*DispatchEngine)(nil)`（全部透传至 `d.container`）。
  2. **实现沙箱级网络与跨运行时 RSA-4096 mTLS DinD 侧车（`nib/sandbox/runtime/generic_dind.go`）**：
     - `CreateSandboxNetwork` / `RemoveSandboxNetwork`：直接委托 `*PodmanEngine` 既有 `createNetwork`/`removeNetwork`（`podman.go:627-669`）；
     - `StartSandboxDinDSidecar`（**绝不误调仅支持 `katacontainer`+`/workspace` 的 `BuildIsolatedSidecarRunArgs` 或仅探测 UDS 的 `waitForSidecar`**）：
       1. 在宿主私有目录 `TLSTempRoot`（**严禁位于 `scratch_dir` 内**，防止插件触达 `server-key.pem`/`caKey`）调用 `PrepareSidecarTLSBundle`（`sidecar_tls.go:62`）；
       2. 编写专用的 `buildGenericDinDSidecarRunArgs`：仅当 `backend.OCIRuntime != ""` 时附加 `--runtime`、当 `backend.DisablePodmanHTTPProxy` 时附加 `--http-proxy=false`、挂载只读服务端证书至 `283a` 的 `NestingTLSServerDir(DefaultContainerRoot)`、**绝不调用 `ComputeWorkspaceMounts`**、对 `katacontainer` 使用 `--cap-add all --security-opt seccomp=unconfined`（不传 `--privileged`），对 `podman`/`docker`/`nerdctl` 仅对侧车自身使用 `--privileged` + `--tmpfs /var/lib/docker:exec`（严禁授予主容器），复用 `buildIsolatedSidecarScript`；
       3. **精确 E-Stop 与清理账本登记（避免双重删容、冷账本全 CLI 扫描与 `OuterTLSHostDir` 泄漏）**：在 `run -d` 前调用 `e.rememberContainer(sidecarName, backend)` 并调用 `e.storeSidecar(sidecarName, sidecarResources{tlsOuterDir: bundle.OuterHostDir})`（**刻意保持 `res.sidecarName == ""`、`res.networkName == ""`、`res.isolatedBridge == false`**）；
       4. 复刻 `awaitIsolatedNestingSidecar`（`podman.go:967-1015`）mTLS 就绪链路：`pollIsolatedSidecar` + `inspect --format isolatedSidecarIPFormat` + `parseIsolatedSidecarIP` 获取 `sidecarIP` → `bundle.ActivateServerCert(sidecarIP)` 签发服务端证书并写 `ready` → `pollIsolatedSidecar` 执行 `isolatedSidecarProbeArgs(sidecarName)`（`sidecar.go:591-604` 探测 `tcp://127.0.0.1:2376 --tlsverify`）；任一步骤失败均用 `e.cleanupContext()` 完整回滚侧车容器与 `bundle.OuterHostDir`；
       5. **跨平台安全导出客户端证书**：校验 `ClientExportHostDir` 非符号链接后执行 `os.MkdirAll(dir, 0o711)` + `os.Chmod(dir, 0o711)`（与 `sidecar_tls.go:84-92` 一致，允许容器内非 root UID 遍历），以 `writeAtomicFile` 写入 **`0o644`** 的 `ca.pem`、`cert.pem`、`key.pem`（**绝不使用 `0o444`**，避免破坏 Windows `os.RemoveAll`/`t.TempDir()` 与重试覆写；容器内只读由调用方绑定挂载 `:ro` 强保）；
     - `StopSandboxDinDSidecar`：直接委托 `e.RemoveContainer(ctx, handle.SidecarName)`（走 `releaseSidecarResources` 一次精确删除侧车并清理 `tlsOuterDir` 及账本条目），并在账本已冷时对 `handle.OuterTLSHostDir` 做幂等 `os.RemoveAll` 兜底（绝不删除外部共享网络 `handle.NetworkName`）。
  3. **完整单测覆盖（`nib/sandbox/runtime/generic_sandbox_test.go`）**：
     - 覆盖 `StartGenericContainer`（镜像默认入口 vs `Command`/`Args` vs `KeepAlive`、任意 `WorkingDir`、`ExposePorts` + `nerdctlPortAllocMu`、`--http-proxy=false`、端口查询失败回滚、bridge vs none IP 探测）、`ExecStreamRaw`（非 `/workspace` 工作目录、双流回调与非零退出码）、`StartSandboxDinDSidecar`/`StopSandboxDinDSidecar`（覆盖 `podman`/`docker`/`katacontainer` 参数差异、`0o711`/`0o644` 导出权限、就绪失败回滚、以及 `PlanForceCleanupContainers` 单次精确清理且不触发全 CLI 扫描）。
- **严禁触碰的禁区**：
  - 严禁修改既有 `Engine` 接口、`StartManagedContainer`、`RunCommands` 或 `PodmanEngine.ExecStream`；
  - 严禁在本片修改 `nib/worker/` 或 `cmd/nib/`（`WorkerSandboxPolicy` 与 `scratch_dir` 路径牢笼留待紧邻分片 `286c`，`taskSandboxManager` 与运行时接线留待 `286d`）；
  - 严禁 `nib/...` 导入 `internal/...`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/sandbox/runtime/generic_sandbox.go` | 冻结 `GenericSandboxEngine` 接口/DTO，实现 `*PodmanEngine.StartGenericContainer` 与 `ExecStreamRaw` |
| Create | `nib/sandbox/runtime/generic_dind.go` | 实现 `*PodmanEngine` 的沙箱网络包装、`StartSandboxDinDSidecar`（含 `buildGenericDinDSidecarRunArgs` 与 `0o711`/`0o644` 客户端证书导出）与 `StopSandboxDinDSidecar` |
| Modify | `nib/sandbox/runtime/dispatch.go` | `*DispatchEngine` 实现 `GenericSandboxEngine` 全部 7 个方法透传至 `d.container` |
| Create | `nib/sandbox/runtime/generic_sandbox_test.go` | 覆盖通用容器启动/回滚、`ExecStreamRaw`、跨运行时 mTLS DinD 侧车就绪/回滚与 `PlanForceCleanupContainers` 账本单测 |

---

## 3. 实施要点与验收门禁

1. **账本与安全不变量**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`PrepareSidecarTLSBundle` 的 `OuterHostDir` 严禁落入 `scratch_dir`；独立侧车登记 `e.storeSidecar(sidecarName, sidecarResources{tlsOuterDir: ...})` 时 `res.sidecarName`/`res.networkName` 必须为空且 `res.isolatedBridge == false`；客户端证书导出权限严格沿用 `0o711` 目录 + `0o644` 文件，绝不使用 `0o444`；`run -d` 后任何探测失败必须经 `e.cleanupContext()` 回滚容器。
2. **验收命令**：
   - `go test -race ./nib/sandbox/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
