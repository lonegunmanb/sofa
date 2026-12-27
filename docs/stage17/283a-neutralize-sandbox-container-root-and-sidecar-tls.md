# 分片 283a：`nib/sandbox/runtime` 中性化 `ContainerRoot`/`HomeDir`/`sidecar_tls` 并解耦 `llm_proxy` 碰撞

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§1、§2、§3）。
> **所属阶段**：Stage 17 Track A（`nib` 去 `sofa` 领域化清理）
> **前置依赖**：无。
> **工作量预算**：`C=3, B=2, L=3 (核心改动面 nib/sandbox/runtime/{spec.go(1183), sidecar_tls.go(371), sidecar.go(712), llm_proxy.go(194), node_container_mounts.go(299)} + nib/harness/runtime/container_runner.go(413) + nib/tool/runtime/executor.go 局部(L399) ≈ 3,200 有效 LOC), S=2, G=0 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **引入可校验 `ContainerRoot` / `HomeDir` / `ExtraMounts` 并修复 `DefaultContainerRoot = "/.nib"` 与 `llm_proxy.go` 的保留挂载碰撞**：
     - 在 `nib/sandbox/runtime/spec.go` 新增领域中立默认常量 `DefaultContainerRoot = "/.nib"`、`DefaultContainerHomeDir = "/tmp/nib-home"`，并导出安全校验与派生函数：
       - `NormalizeContainerRoot(raw string) (string, error)`：为空返回 `DefaultContainerRoot`（`"/.nib"`）；非空必须是合法 POSIX 绝对路径（以 `"/"` 开头、无 `\`、无 `..`、非 `"/"`、且不得等于 `"/workspace"` 或以 `"/workspace/"` 开头）；
       - `ContainerPluginDirForRoot(containerRoot string) string`（返回 `<root>/plugin`，供 `nib/harness/runtime/container_runner.go` 复用，避免重复实现校验）；
       - `normalizeHomeDir(raw string) (string, error)`：为空返回 `DefaultContainerHomeDir`（`"/tmp/nib-home"`）；非空必须是干净 POSIX 绝对路径（无控制字符与空白）；
     - 在 `SessionMountLayout` 新增 `ContainerRoot string`、`HomeDir string`、`ExtraMounts []BindMount`，移除硬编码 `QCReprosDir` / `ReadOnlyQCRepros` 字段及 `ContainerQCReprosDir` / `QCReprosEnvVar` 常量（迁至 `internal/worker/runner/types.go`）；`BuildRunArgs`（`spec.go:709, 846-856`）与 `node_container_mounts.go:64-75` 统一按 `root` 推导全部 10 个系统挂载目标：`<root>/{bundle,skills,imports,artifacts,prev_epoch,tools,tool-ipc,harness,session-store,plugin}` 并渲染 `HOME=<homeDir>`；
     - **保持 `podman.go` 在 `283b`/`284` 之前 100% 编译且无路径漂移**：
       - `NodeContainerLayout`（`podman.go:2257-2258`）显式设置过渡 `ContainerRoot: "/.sofa"`，并在 `strings.TrimSpace(spec.QCReprosDir) != ""` 时将 `BindMount{Source: spec.QCReprosDir, Target: "/.sofa/qc-repros", ReadOnly: false}` 追加进 `layout.ExtraMounts`（取代已删除的 `layout.QCReprosDir` 字段）；
       - `podmanGatekeeperLayout`（`podman.go:1553-1575`）显式设置过渡 `ContainerRoot: "/.sofa"`（与尚未迁出的 3 参数 `RelocateBundleCommandArgs` 在 `L1543` 对齐，保障 `TestPodmanEngineRunGatekeepersRelocatesBundleScripts` 全绿，直至 `284` 迁出 Gatekeeper）；
     - **修复 `nib/sandbox/runtime/llm_proxy.go:13-17, 39-57` 保留挂载碰撞（关键不变量）**：
       - 保留 `ContainerLLMProxySocketDir = "/.nib"` 与 `ContainerLLMProxySocketPath = "/.nib/llm-proxy.sock"`（`harnessruntime.DefaultContainerLLMProxySocket` 依赖）；
       - 对用户配置的 `layout.Sandbox.Mounts`：继续禁止挂载 `"/.nib"` 及 `"/.nib/..."`；
       - 对运行时管理的 `layout.RoleMounts` 与 `layout.ExtraMounts`：仅禁止精确挂载 `"/.nib"`（遮蔽整个目录）或 `"/.nib/llm-proxy.sock"`（覆盖套接字），**允许兄弟子目录如 `"/.nib/harness/..."`、`"/.nib/bundle"` 与活跃 `LLMProxySocketPath` 共存**。
  2. **中性化 `sidecar_tls.go`、`sidecar.go` 与 `node_container_mounts.go:154`（零 `sofa-etls-` / `sofa-home` 硬编码）**：
     - `nib/sandbox/runtime/sidecar_tls.go`：`sidecarTLSBundlePrefix` 从 `"sofa-etls-*"` 改为 `"nib-etls-*"`；RSA-4096 证书 `CommonName`/`Organization` 从 `"sofa-container-nesting-{ca,client,probe,server}"`/`["sofa"]` 改为 `"nib-container-nesting-{ca,client,probe,server}"`/`["nib"]`；删除 `L19-22` 固定常量 `ContainerNestingTLSClientDir` 与 `ContainerNestingTLSServerDir`，替换为 `NestingTLSClientDir(containerRoot string) string`（`<root>/engine-tls`）与 `NestingTLSServerDir(containerRoot string) string`（`<root>/engine-tls-server`）；
     - `nib/sandbox/runtime/sidecar.go`（`L38, 228-229, 253, 399, 420, 434-437, 473, 483, 591-593`）与 `podman.go:1004`、`spec.go:881-912`：将 `HOME=/tmp/sofa-home`、`XDG_RUNTIME_DIR=/tmp/sofa-xdg`、`/.sofa/docker-backing`、TLS 客户端/服务端容器目录全部改为基于 `containerRoot` / `homeDir` 推导（默认 `/.nib/*`、`/tmp/nib-home`、`/tmp/nib-xdg`）；同步将 `nib/sandbox/runtime/node_container_mounts.go:154` 从 `"sofa-etls-" + strings.Repeat("0", 10)` 更新为 `"nib-etls-" + strings.Repeat("0", 10)`；
     - **明确延期边界（避免越界）**：`SOFA_NESTING_HOST`（`spec.go:906`）、`sofa-sc-`/`sofa-sock-`/`sofa-tmp-`/`sofa-net-` 容器/卷命名前缀（`sidecar.go`）与 `sofa-gk-`（`podman.go:1544`，随 `284` 迁出）本片保持不变，不破坏 `prompt_contract.go:499` 与既有集成测试。
  3. **参数化 `RelocateBundleCommandArgsWithRoot` 并对齐 `container_runner.go`/`exec_runner.go`、`tool/runtime/executor.go` 与全部 `sofa` 调用方**：
     - 在 `nib/sandbox/runtime/spec.go` 新增 `RelocateBundleCommandArgsWithRoot(args []string, bundleDir, hostWorkspaceDir, containerBundleRoot string) []string`（`containerBundleRoot == ""` 默认 `"/.nib/bundle"`），保留既有 3 参数 `RelocateBundleCommandArgs` 委派至 `"/.sofa/bundle"` 直至分片 `284` 迁出 `podman.go:1543,1651`；
     - 在 `nib/tool/runtime/executor.go:399` 为 `ExecutorOptions` 新增可选 `ContainerBundleRoot string`（空则 `"/.nib/bundle"`），改调 `RelocateBundleCommandArgsWithRoot`；
     - 在 `nib/harness/runtime/container_runner.go:23, 118, 130, 326` 将硬编码 `containerPluginUnixDir = "/.sofa/plugin"` 改为通过 `sandboxruntime.ContainerPluginDirForRoot(req.ContainerRoot)` 推导（空默认 `"/.nib/plugin"`），并同步更新共享 `buildContainerHandshakeEnv` 的调用点 **`nib/harness/runtime/exec_runner.go:153`**（透传 `sandboxruntime.ContainerPluginDirForRoot(req.ContainerRoot)` / 既有 `ContainerPluginDir`）；
     - 更新全部 `sofa` 侧 `SessionMountLayout`、`ExecutorOptions` 与 `QCRepros` 调用方：
       - `internal/worker/runner/types.go`：本地定义 `ContainerQCReprosDir = "/.sofa/qc-repros"` 与 `QCReprosEnvVar = "SOFA_QC_REPROS_DIR"`；
       - `internal/worker/runner/sidecar_executor.go:286-299`：显式设 `ContainerRoot: "/.sofa"`；
       - `internal/worker/runner/arbitration.go`：`L462` 显式设 `ContainerRoot: "/.sofa"` 并改用 `ExtraMounts` 挂载 `qc-repros`；`L500-516`（`buildDuoExpertToolExecutor`）显式传 `ContainerBundleRoot: "/.sofa/bundle"`；
       - `internal/worker/runner/run_attempt_helpers.go`：`L79`/`L379`/`L509` 显式设 `ContainerRoot: "/.sofa"` 并用 `ExtraMounts` 替代 `QCReprosDir`；`L240`/`L400` 显式传 `ContainerBundleRoot: "/.sofa/bundle"`；`L532`/`L544` 改用本地 `ContainerQCReprosDir` / `QCReprosEnvVar`；
       - `internal/worker/runner/prompt_contract.go`（`L70, 82, 365, 454`）与 `worker_runner.go`（`L1515, 1559, 1574`）：改用本地 `ContainerQCReprosDir` / `QCReprosEnvVar`；
     - 同步更新 `internal/sandbox/runtime/{podman_test.go, host_test.go, sidecar_tls_test.go}` 断言（含 `podman_test.go:933` `/tmp/nib-xdg`、`"nib-etls-*"`、CN/Org `"nib"` 与默认/显式 `ContainerRoot` 双场景），新增 `nib/sandbox/runtime/container_root_test.go`。
- **严禁触碰的禁区**：
  - 严禁在本片修改 `NodeContainerSpec`、`NodeContainerHandle`、`StartNodeContainer`、`BuildNodeContainerMounts`、4 角色常量或 `dispatch.go`/`host.go` 的 `Engine` 接口签名（全部留待紧邻分片 `283b` 集中替换）；
  - 严禁在本片修改 `RunGatekeepers`、`GatekeeperRunSpec` 或删除 `nib/spec/gatekeeper.go`（留待分片 `284`）；
  - 严禁 `nib/...` 导入 `internal/...`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/sandbox/runtime/spec.go` | 新增 `DefaultContainerRoot`/`DefaultContainerHomeDir`/`NormalizeContainerRoot`/`ContainerPluginDirForRoot`/`ExtraMounts`/`RelocateBundleCommandArgsWithRoot`；移除 `QCReprosDir`/`ContainerQCReprosDir`/`QCReprosEnvVar` |
| Modify | `nib/sandbox/runtime/llm_proxy.go` | 收窄 `isReservedLLMProxyMount` 对 `RoleMounts`/`ExtraMounts` 仅拦截 `"/.nib"` 与 `"/.nib/llm-proxy.sock"`，允许兄弟子目录共存 |
| Modify | `nib/sandbox/runtime/node_container_mounts.go` | 按 `ContainerRoot` 渲染全部 10 项系统挂载与 `ExtraMounts`；`L154` `"sofa-etls-"` 改 `"nib-etls-"` |
| Modify | `nib/sandbox/runtime/sidecar_tls.go` | `"sofa-etls-*"` → `"nib-etls-*"`、证书 CN/Org `"sofa"` → `"nib"`；移除固定 TLS 常量，新增 `NestingTLS{Client,Server}Dir(root)` |
| Modify | `nib/sandbox/runtime/sidecar.go` | `L38`/`L228-229`/`L253`/`L399`/`L420`/`L434-437`/`L473`/`L483`/`L591-593` 按 `containerRoot`/`homeDir` 推导路径与家目录/XDG |
| Modify | `nib/sandbox/runtime/podman.go` | `L1004` 透传 `containerRoot`；`L1553-1575` 与 `L2257-2258` 显式设过渡 `ContainerRoot: "/.sofa"` 并将 `spec.QCReprosDir` 映射为 `ExtraMounts` |
| Modify | `nib/harness/runtime/container_runner.go` | `L23`/`L118`/`L130`/`L326` 按 `ContainerPluginDirForRoot` 推导插件 UDS 目录 |
| Modify | `nib/harness/runtime/exec_runner.go` | `L153` 对齐 `buildContainerHandshakeEnv` 参数化签名 |
| Modify | `nib/tool/runtime/executor.go` | `ExecutorOptions` 新增 `ContainerBundleRoot`；`L399` 改调 `RelocateBundleCommandArgsWithRoot` |
| Create | `nib/sandbox/runtime/container_root_test.go` | 验证 `NormalizeContainerRoot`/`normalizeHomeDir` 拒绝逃逸、`/.nib/...` 与 `LLMProxySocketPath` 共存及 `/.nib`/`/.nib/llm-proxy.sock` 拒绝 |
| Modify | `internal/worker/runner/types.go` | 本地定义 `ContainerQCReprosDir = "/.sofa/qc-repros"` 与 `QCReprosEnvVar = "SOFA_QC_REPROS_DIR"` |
| Modify | `internal/worker/runner/sidecar_executor.go` | `L286-299` `SessionMountLayout` 显式设置 `ContainerRoot: "/.sofa"` |
| Modify | `internal/worker/runner/arbitration.go` | `L462` 显式设 `ContainerRoot: "/.sofa"` 与 `ExtraMounts`；`L500-516` 传入 `ContainerBundleRoot: "/.sofa/bundle"` |
| Modify | `internal/worker/runner/run_attempt_helpers.go` | `L79`/`L379`/`L509` 设 `ContainerRoot`/`ExtraMounts`；`L240`/`L400` 设 `ContainerBundleRoot`；`L532`/`L544` 改用本地常量 |
| Modify | `internal/worker/runner/prompt_contract.go` | `L70`/`L82`/`L365`/`L454` 改用本地 `ContainerQCReprosDir` / `QCReprosEnvVar` |
| Modify | `internal/worker/runner/worker_runner.go` | `L1515`/`L1559`/`L1574` 改用本地 `ContainerQCReprosDir` |
| Modify | `internal/sandbox/runtime/podman_test.go` | 适配默认 `"/.nib"` / `"/tmp/nib-home"` / `"/tmp/nib-xdg"` / `"nib-etls-*"` 与显式 `"/.sofa"` 断言 |
| Modify | `internal/sandbox/runtime/host_test.go` | 适配 `ExtraMounts` 与中性常量 |
| Modify | `internal/sandbox/runtime/sidecar_tls_test.go` | 适配 `"nib-etls-*"`、证书 CN/Org `"nib"` 与 `NestingTLS{Client,Server}Dir` |

---

## 3. 实施要点与验收门禁

1. **安全不变量与挂载预算对齐**：`NormalizeContainerRoot` 严禁 `"/"`、`"/workspace"`、`"/workspace/..."` 与 `..` 穿越；`BuildRunArgs` 与 `NodeContainerMountDescriptors` 挂载顺序保持一致（`Sandbox.Mounts` → `System/ExtraMounts` → `LLMProxy` → `RoleMounts` → `SidecarVolumes` → `WorkspaceMounts`）；`LLMProxySocketPath` 仍对 `/.nib` 与 `/.nib/llm-proxy.sock` 强保护。
2. **本片定向残留审计**：完成后 `nib/sandbox/runtime/{sidecar_tls.go, sidecar.go, node_container_mounts.go}` 中 `sofa-home`、`sofa-xdg`、`sofa-etls-`、`sofa-container-nesting`、`/.sofa/docker-backing`、`ContainerQCReprosDir`、`QCReprosEnvVar` 命中数均为 **`0`**。
3. **验收命令**：
   - `go test -race ./nib/sandbox/... ./nib/harness/... ./nib/tool/... ./internal/sandbox/... ./internal/worker/runner/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
