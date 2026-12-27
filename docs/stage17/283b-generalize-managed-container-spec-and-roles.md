# 分片 283b：`nib/sandbox/runtime` 长驻容器去 4 角色硬编码（`ManagedContainerSpec` 与 `canConsolidateRoleGroup` 迁回）

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§1、§2、§3）与前置分片 [283a-neutralize-sandbox-container-root-and-sidecar-tls.md](./283a-neutralize-sandbox-container-root-and-sidecar-tls.md)。
> **所属阶段**：Stage 17 Track A（`nib` 去 `sofa` 领域化清理）
> **前置依赖**：`283a`。
> **工作量预算**：`C=2, B=2, L=3 (核心改动面 nib/sandbox/runtime/{spec.go NodeContainer段, node_container_mounts.go(299), podman.go L2063-2443(~381), dispatch.go(106), host.go 局部} + internal/worker/runner/node_container.go ≈ 2,150 有效 LOC), S=2, G=0 => SWU=9`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **以全字段、领域中立的 `ManagedContainerSpec` / `ManagedContainerHandle` 取代硬编码 4 角色的 `NodeContainerSpec` / `NodeContainerHandle`**：
     - 在 `nib/sandbox/runtime/spec.go` 定义完整结构体（覆盖现网全部必填与可选字段；保留固定主插件端口 `ContainerPluginPort = 19500`，扩展端口统一走 `ExtraPluginPorts`）：
       ```go
       type ManagedContainerSpec struct {
           ContainerName        string
           Sandbox              sandboxspec.SandboxConfig
           HostOS               string
           HostWorkspaceDir     string
           WorkingDir           string
           Entrypoint           string // 空默认 "/bin/sh"
           ReadOnlyWorkspace    bool
           WritablePaths        []string
           ContainerRoot        string // 空默认 DefaultContainerRoot ("/.nib")；sofa 传 "/.sofa"
           HomeDir              string // 空默认 DefaultContainerHomeDir ("/tmp/nib-home")
           PluginSocketDir      string // 非隔离 Linux 容器且 !PublishPluginPort 时使用
           SystemMounts         []BindMount
           RoleMounts           []BindMount
           ExtraPluginPorts     []int
           PublishPluginPort    bool
           LLMProxySocketPath   string
           LLMProxyToken        string
           LLMProxyUpstreamHost string
           NestingStorageVolume string
           NestingEnv           map[string]string
           AllocatedDevices     []model.AllocatedDevice
           Env                  map[string]string // 按 key 字典序稳定渲染为 KEY=VALUE
       }

       type ManagedContainerHandle struct {
           ContainerName        string
           HostPluginPort       int
           SidecarContainerName string
           ExtraHostPluginPorts map[int]int
       }
       ```
     - 将 `Engine` 接口（`spec.go:255`）及其全部实现（`podman.go:2063-2443`、`dispatch.go:87-105`、`host.go:343-361`）中的 `StartNodeContainer(ctx, NodeContainerSpec) (NodeContainerHandle, error)` 与 `StopNodeContainer(ctx, containerName string) error` 统一替换为 **`StartManagedContainer(ctx, ManagedContainerSpec) (ManagedContainerHandle, error)`** 与 **`StopManagedContainer(ctx, containerName string) error`**（保持 `containerName string` 参数与空名 no-op / 非空 fail-closed 语义完全一致）；
     - **精确定义 `ManagedContainerLayout(spec ManagedContainerSpec) (SessionMountLayout, error)` 映射与安全校验契约**：
       - 调用 `NormalizeContainerRoot(spec.ContainerRoot)` 与 `normalizeHomeDir(spec.HomeDir)` 强校验容器根与家目录；
       - 固定设置 `Detached: true`、`SharedNodeContainer: true`、`WorkingDir: spec.WorkingDir`、`ReadOnlyWorkspace: spec.ReadOnlyWorkspace`、`Entrypoint`（空默认 `"/bin/sh"`）、`Args: []string{"-c", NodeContainerBlockingScript}`、`ContainerRoot`、`HomeDir`、`LLMProxy{SocketPath,Token,UpstreamHost}`、`NestingStorageVolume`、`NestingEnv`、`AllocatedDevices`、`RoleMounts: append([]BindMount(nil), spec.RoleMounts...)`、`ExtraPluginPorts`；
       - 将 `spec.SystemMounts` 校验（每项 `Source`/`Target` 非空且 `Target` 为合法绝对 POSIX 路径、经 `llm_proxy` 保留路径校验）后映射至 `layout.ExtraMounts`；
       - **插件通道校验语义**：若 `spec.PublishPluginPort || strings.TrimSpace(spec.PluginSocketDir) != ""`（即启用了插件通道），保持与原 `NodeContainerLayout` 完全一致的传输约束（`RequiresTCPPluginTransport` 时强制 `PublishPluginPort == true` 并设 `ForAgentSession: true`；非隔离 Linux 且 `!PublishPluginPort` 时强制 `PluginSocketDir != ""`）；若 `!spec.PublishPluginPort && strings.TrimSpace(spec.PluginSocketDir) == ""`（纯通用容器场景，供后续 Track B `sandbox.container` 复用），允许无插件通道启动且设 `ForAgentSession: false`；
       - **`Env` 键安全校验与确定性排序**：遍历 `spec.Env` 时严格拒绝空 key、含 `"="`、NUL 或控制字符的 key（防止 `"A=B": "C"` 绕过 `strings.Cut(entry, "=")` 键污染），保留 `validateLLMProxyReservedEnv` 拦截 `SOFA_LLM_PROXY_*`，按 key 字典序升序渲染为 `layout.Env`；
     - 在 `nib/sandbox/runtime/podman.go:2063-2443` 移除 4 角色硬编码的 `roleMountEntry`、`canConsolidateRoleGroup`、`BuildNodeContainerMounts`、`NodeContainerLayout`、`prepareNodeContainer`、`populateNodeContainerHandle`、`StartNodeContainer`、`StopNodeContainer`，替换为通用 `ManagedContainerLayout`、`prepareManagedContainer`、`populateManagedContainerHandle`、`StartManagedContainer`、`StopManagedContainer`；在 `nib/sandbox/runtime/node_container_mounts.go` 将 `NodeContainerMountDescriptors` 替换为 `ManagedContainerMountDescriptors(ManagedContainerSpec, tlsTempRoot string)`，与 `BuildRunArgs` 保持完全一致的挂载顺序（`Sandbox.Mounts` → `ExtraMounts`/`PluginSocketDir` → `LLMProxy` → `RoleMounts` → `SidecarVolumes` → `WorkspaceMounts` 末尾 `/workspace/.git:ro`）；
     - 从 `nib/sandbox/runtime/spec.go` 删除全部 4 角色、专家端口与分角色 IPC 常量及旧结构体：`NodeWorkRole`、`NodeQCRole`、`NodeExpert1Role`、`NodeExpert2Role`、`ContainerExpert1PluginPort`、`ContainerExpert2PluginPort`、`NodeWorkToolIPCDir`、`NodeQCToolIPCDir`、`NodeExpert1ToolIPCDir`、`NodeExpert2ToolIPCDir`、`NodeContainerSpec`、`NodeContainerHandle`；清理 `spec.go:110,151`、`nib/harness/runtime/exec_runner.go:46-50`、`nib/harness/runtime/container_runner.go:126` 注释中的 `duo_review`/`work and the qc` 耦合描述；保留既有 `spec.go:31-63` 通用路径常量（标 `// compat:` 避免破坏 Stage 16 Track B）。
  2. **将 `sofa` 4 角色挂载拼装器与 `canConsolidateRoleGroup`（4096 B 标签预算保护）整体迁回 `internal/worker/runner/node_container_spec.go`**：
     - 新建 `internal/worker/runner/node_container_spec.go`：本地定义 `NodeWorkRole`、`NodeQCRole`、`NodeExpert1Role`、`NodeExpert2Role`、`ContainerExpert1PluginPort = 19501`、`ContainerExpert2PluginPort = 19502`、`Node{Work,QC,Expert1,Expert2}ToolIPCDir`、`SofaNodeContainerSpec`，**完整迁入 `roleMountEntry`、`canConsolidateRoleGroup` 与 `BuildSofaNodeContainerMounts`**（合并同父目录下的 `skills`/`tools`/`tool-ipc` 角色挂载，确保 Issue #40 `4096 B` `nerdctl/mounts` 预算零退化），并实现 `BuildManagedContainerSpec(s SofaNodeContainerSpec) sandboxruntime.ManagedContainerSpec`：
       - 显式设 `ContainerRoot: "/.sofa"`，透传 `ContainerName`/`HostOS`/`HostWorkspaceDir`/`WorkingDir`/`Entrypoint`/`WritablePaths`/`PluginSocketDir`/`PublishPluginPort`/`ExtraPluginPorts`/`LLMProxy{SocketPath,Token,UpstreamHost}`/`Nesting*`/`AllocatedDevices`；
       - 精确构造 5 条 `SystemMounts`（空路径跳过）：
         1. `BundleDir` → `/.sofa/bundle` (`ReadOnly: true`)
         2. `ImportsDir` → `/.sofa/imports` (`ReadOnly: true`)
         3. `ArtifactsDir` → `/.sofa/artifacts` (`ReadOnly: false`)
         4. `PreviousEpochDir` → `/.sofa/prev_epoch` (`ReadOnly: true`)
         5. `QCReprosDir` → `/.sofa/qc-repros` (`ReadOnly: false`)
       - 将 `BuildSofaNodeContainerMounts(s)` 赋给 `RoleMounts`；
     - 精确更新全部调用方与受影响单测（零遗漏）：
       - `internal/worker/runner/node_container.go`：改用 `BuildManagedContainerSpec`、`StartManagedContainer`、`StopManagedContainer(ctx, containerName)`、`ManagedContainerMountDescriptors` 与本地端口常量（`L108,111,274,275`）；
       - `internal/worker/runner/arbitration.go`：`L222,226,303,508-511` 改用本地 `NodeExpert{1,2}Role` 与 `NodeExpert{1,2}ToolIPCDir`；
       - `internal/worker/runner/run_attempt_helpers.go`：改用本地 `Node{Work,QC}Role` 与 `Node{Work,QC}ToolIPCDir`；
       - `internal/worker/runner/run_phases.go`（`L216`）、`run_state.go`（`L342-352, 1126-1130, 1179-1181`）、`types.go`（`L93-102`）：改用本地 `Node*Role` 常量；
       - `internal/worker/runner/sofa_worker_executor.go`（`L818-835`）：`applyLLMProxyToNodeContainer` 与 `llmProxySandboxEngine.StartNodeContainer` 切至 `sandboxruntime.ManagedContainerSpec` / `ManagedContainerHandle` / `StartManagedContainer`；
       - 补齐 3 个必改跨包单测与 3 个核心单测：
         - `nib/harness/runtime/exec_runner_test.go:29-30`：将 `ContainerExpert{1,2}PluginPort` 换为中性端口字面量 `19501`/`19502` 并清理注释；
         - `nib/sandbox/runtime/llm_proxy_test.go:130-156`：`TestNodeContainerLayoutPropagatesLLMProxyConfig` 切至 `ManagedContainerSpec` / `ManagedContainerLayout`；
         - `internal/sandbox/runtime/host_test.go:499-509`：切至 `StopManagedContainer`（并验证 `StartManagedContainer` 返回错误）；
         - `internal/worker/runner/runner_test.go:471-620`：更新 `mockSandboxEngine`/`engineWithoutVolumes` 为 `StartManagedContainer`/`StopManagedContainer(ctx, containerName string)`；
         - `internal/worker/runner/node_container_test.go`：`L69`/`L385` 回调切至 `sandboxruntime.ManagedContainerSpec`，`L678-683` 切至导出 `runner.NodeWorkRole` / `runner.NodeExpert1Role`；
         - 将 `internal/sandbox/runtime/podman_test.go:2557-2633`（`TestNodeContainerExpertRoleMounts` 4 角色挂载展开用例）迁入新建的 `internal/worker/runner/node_container_spec_test.go`（叠加 `canConsolidateRoleGroup` 合并与非合并测试），`internal/sandbox/runtime/podman_test.go` 改用领域中立 `ManagedContainerSpec` 覆盖引擎生命周期、端口锁、回滚与 `ExtraPluginPorts`；
         - 新增 `nib/sandbox/runtime/managed_container_test.go` 验证自定义 `SystemMounts`/`RoleMounts`、`Env` key 含 `=` 拒绝与字典序排序、纯通用无插件通道容器启动、LLMProxy 三元组及 `.git:ro` 末尾保护。
- **严禁触碰的禁区**：
  - 严禁在本片修改 `RunGatekeepers`、`GatekeeperRunSpec` 或删除 `nib/spec/gatekeeper.go`（留待紧邻分片 `284`）；
  - 严禁触碰 `nib/worker` 或 `executor.proto`（留待 `285`/`286`），严禁 `nib/...` 导入 `internal/...`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/sandbox/runtime/spec.go` | 移除 4 角色/专家端口/`Node*ToolIPCDir`/`NodeContainerSpec`/`NodeContainerHandle`；新增全字段 `ManagedContainerSpec`/`ManagedContainerHandle`、`Engine` 新签名并清理 `L110`/`L151` 注释 |
| Modify | `nib/sandbox/runtime/node_container_mounts.go` | `NodeContainerMountDescriptors` 替换为 `ManagedContainerMountDescriptors`，与 `BuildRunArgs` 保持严格挂载顺序一致 |
| Modify | `nib/sandbox/runtime/podman.go` | `L2063-2443` 移出 `roleMountEntry`/`canConsolidateRoleGroup`/`BuildNodeContainerMounts`，替换为通用 `ManagedContainerLayout`/`StartManagedContainer`/`StopManagedContainer(ctx, containerName)` |
| Modify | `nib/sandbox/runtime/dispatch.go` | `L87-105` 适配 `StartManagedContainer`/`StopManagedContainer(ctx, containerName)` |
| Modify | `nib/sandbox/runtime/host.go` | `L343-361` 适配 `StartManagedContainer`/`StopManagedContainer(ctx, containerName)` |
| Modify | `nib/harness/runtime/exec_runner.go` | 清理 `L46-50` 注释移除 `duo_review`/`ContainerExpert*` 领域耦合 |
| Modify | `nib/harness/runtime/container_runner.go` | 清理 `L126` 注释移除 `duo_review`/`work/qc` 领域耦合 |
| Modify | `nib/harness/runtime/exec_runner_test.go` | `L29-30` 移除 `ContainerExpert{1,2}PluginPort` 引用改用中性端口 `19501`/`19502` |
| Modify | `nib/sandbox/runtime/llm_proxy_test.go` | `L130-156` 切至 `ManagedContainerSpec` 与 `ManagedContainerLayout` |
| Create | `nib/sandbox/runtime/managed_container_test.go` | 验证自定义 `SystemMounts`/`RoleMounts`、`Env` key `=` 拒绝与排序、无插件通道模式、LLMProxy 三元组与 `.git:ro` 末尾保护 |
| Create | `internal/worker/runner/node_container_spec.go` | 承接 `sofa` 4 角色/端口/IPC 常量、`SofaNodeContainerSpec`、`roleMountEntry`/`canConsolidateRoleGroup` 与 `BuildManagedContainerSpec`（5 条 `SystemMounts`） |
| Create | `internal/worker/runner/node_container_spec_test.go` | 迁入原 `TestNodeContainerExpertRoleMounts` 并验证 `canConsolidateRoleGroup` 合并与非合并场景及预算一致性 |
| Modify | `internal/worker/runner/node_container.go` | 切至 `BuildManagedContainerSpec`、`StartManagedContainer`、`StopManagedContainer(ctx, name)`、`ManagedContainerMountDescriptors` 与本地端口常量 |
| Modify | `internal/worker/runner/arbitration.go` | `L222`/`L226`/`L303`/`L508-511` 改用本地 `NodeExpert{1,2}Role` 与 `NodeExpert{1,2}ToolIPCDir` |
| Modify | `internal/worker/runner/run_attempt_helpers.go` | 改用本地 `Node{Work,QC}Role` 与 `Node{Work,QC}ToolIPCDir` |
| Modify | `internal/worker/runner/run_phases.go` | `L216` 改用本地 `Node*Role` 常量 |
| Modify | `internal/worker/runner/run_state.go` | `L342-352`/`L1126-1130`/`L1179-1181` 改用本地 `Node*Role` 常量 |
| Modify | `internal/worker/runner/types.go` | `L93-102` `NodeContainerTarget.Role` 改用本地 `Node*Role` 常量 |
| Modify | `internal/worker/runner/sofa_worker_executor.go` | `L818-835` 适配 `sandboxruntime.ManagedContainerSpec`/`ManagedContainerHandle`/`StartManagedContainer` |
| Modify | `internal/worker/runner/runner_test.go` | `L471-620` 更新 `mockSandboxEngine`/`engineWithoutVolumes` 为 `StartManagedContainer`/`StopManagedContainer(ctx, name)` |
| Modify | `internal/worker/runner/node_container_test.go` | `L69`/`L385` 回调切至 `sandboxruntime.ManagedContainerSpec`；`L678-683` 切至 `runner.NodeWorkRole`/`runner.NodeExpert1Role` |
| Modify | `internal/sandbox/runtime/host_test.go` | `L499-509` 切至 `StopManagedContainer`（含 `StartManagedContainer` 拒绝断言） |
| Modify | `internal/sandbox/runtime/podman_test.go` | 适配 `ManagedContainerSpec`/`ManagedContainerHandle`/`StartManagedContainer`/`ManagedContainerLayout`（原 `L2557-2633` 4 角色测试迁入 `runner`） |

---

## 3. 实施要点与验收门禁

1. **预算、安全与复杂度不变量**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`canConsolidateRoleGroup` 迁入 `internal/worker/runner/node_container_spec.go` 后 `katacontainer` + `duo_review` + `prev_epoch` + `container_nesting` 的 `nerdctl/mounts` 标签字节数不得增长；`ManagedContainerSpec.Env` 必须拒绝空 key、含 `=` 或控制字符的 key，并按 key 升序排序输出。
2. **残留审计**：完成后 `nib/sandbox/runtime/*.go`（非测试）中 `NodeWorkRole`、`NodeQCRole`、`NodeExpert1Role`、`NodeExpert2Role`、`ContainerExpert1PluginPort`、`ContainerExpert2PluginPort`、`NodeWorkToolIPCDir`、`NodeQCToolIPCDir`、`NodeExpert1ToolIPCDir`、`NodeExpert2ToolIPCDir`、`NodeContainerSpec`、`NodeContainerHandle`、`StartNodeContainer`、`StopNodeContainer`、`NodeContainerLayout`、`BuildNodeContainerMounts`、`NodeContainerMountDescriptors`、`canConsolidateRoleGroup` 命中数均为 **`0`**。
3. **验收命令**：
   - `go test -race ./nib/sandbox/... ./nib/harness/... ./nib/tool/... ./internal/sandbox/... ./internal/worker/runner/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
