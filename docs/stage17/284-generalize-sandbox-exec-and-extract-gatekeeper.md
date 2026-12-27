# 分片 284：`nib/sandbox/runtime` 执行器去 `Gatekeeper` 硬编码、宿主擦除策略泛化与迁出 `nib/spec/gatekeeper.go`

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§1、§2、§3）与前置分片 [283b-generalize-managed-container-spec-and-roles.md](./283b-generalize-managed-container-spec-and-roles.md)。
> **所属阶段**：Stage 17 Track A（`nib` 去 `sofa` 领域化清理）
> **前置依赖**：`283b`。
> **工作量预算**：`C=3, B=3, L=3 (核心改动面 nib/spec/gatekeeper.go(24) + nib/sandbox/runtime/{spec.go Gatekeeper段, host.go(538), podman.go L1540-1780(~240), dispatch.go(106), utf8.go L70-84} + nib/harness/runtime/client.go 局部 + internal/worker/runner/gatekeeper_runner.go ≈ 2,100 有效 LOC；严格与既有 RunGatekeepers 行为 1:1 等价，不新增流式 OnOutput/Env 扩展), S=2, G=0 => SWU=11`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **将 `nib/sandbox/runtime` 中的 `RunGatekeepers` / `Gatekeeper*` 1:1 行为等价泛化为 `RunCommands` / `Command*`（不引入未要求的 `OnOutput`/`Env` 新特性）**：
     - 在 `nib/sandbox/runtime/spec.go` 中定义领域中立结构替代 `GatekeeperRunSpec`/`GatekeeperRunResult`/`GatekeeperFailure`/`GatekeeperResultOutputLimit`（保留原 `GatekeeperFailure` 全部 8 个字段，**含 `Command []string`**）：
       ```go
       const CommandResultOutputLimit = 8 << 10

       type CommandSpec struct {
           Name                 string
           Command              []string
           WorkingDir           string
           Timeout              string
           ExpectExitCode       int
           RequireCleanWorktree bool
       }

       type CommandBatchSpec struct {
           Sandbox              sandboxspec.SandboxConfig
           Commands             []CommandSpec
           HostWorkspaceDir     string
           ContainerName        string // 非空时在既有长驻容器内 exec；空则按批起短命容器
           ContainerPrefix      string // 空默认 "nib-cmd-"；校验仅允许 [a-z0-9-] 且禁止路径分隔符与空白
           ContainerRoot        string // 空默认 DefaultContainerRoot ("/.nib")
           ContainerBundleRoot  string // 空默认 NormalizeContainerRoot(ContainerRoot) + "/bundle"
           BundleDir            string
           ImportsDir           string
           ArtifactsDir         string
           HostOS               string
           NestingStorageVolume string
           NestingEnv           map[string]string
           AllocatedDevices     []model.AllocatedDevice
           Results              *[]CommandRunResult
       }

       type CommandRunResult struct {
           Name       string
           ExitCode   int
           OutputTail string
       }

       type CommandFailure struct {
           CommandName string
           Command     []string
           ExitCode    int
           Expected    int
           Stdout      string
           Stderr      string
           DirtyPaths  []string
           TimedOut    bool
       }
       ```
     - 将 `Engine.RunGatekeepers(ctx, GatekeeperRunSpec) (*GatekeeperFailure, error)` 在 `spec.go`、`host.go`、`podman.go`、`dispatch.go` 中统一替换为 **`RunCommands(ctx context.Context, spec CommandBatchSpec) (*CommandFailure, error)`**；
     - 在 `nib/sandbox/runtime/utf8.go:70-84` 将 `newGatekeeperFailure(GatekeeperFailure)` 替换为 `newCommandFailure(CommandFailure) *CommandFailure`（清洗 `CommandName`、`Command`、`DirtyPaths`、`Stdout`、`Stderr`）；
     - 在 `nib/sandbox/runtime/podman.go` 中：
       - 移除 `"sofa-gk-"`（`L1544`，改用校验后的 `ContainerPrefix` 默认 `"nib-cmd-"`）与 **`L1686` `"sofa-gk-snap-*"`**（改为 `"nib-cmd-snap-*"`）；
       - 移除 `283a` 在 `podmanGatekeeperLayout` 保留的过渡 `ContainerRoot: "/.sofa"`（改读 `spec.ContainerRoot`）；
       - **同时更新 `podman.go:1543`（短命容器）与 `podman.go:1651`（长驻容器 `execGatekeeper`）两处**调用 `RelocateBundleCommandArgsWithRoot(..., bundleRoot)`（其中 `bundleRoot` 为空时默认 `NormalizeContainerRoot(spec.ContainerRoot) + "/bundle"`），并删除 `nib/sandbox/runtime/spec.go` 中旧 3 参数过渡函数 `RelocateBundleCommandArgs`；
       - 同步重命名 `podman.go`/`host.go`/`spec.go` 内部全部 `gatekeeper` 辅助函数与错误文案（`capturePodmanCommandSnapshot`、`discardHostCommandSnapshot`、`reconcileHostCommandSnapshot`、`commandOutputTail`、`appendCommandResult`、`pre-command`/`post-command`/`command host workspace directory is required`），并清理 `host.go`、`dispatch.go`、`spec.go` 不再使用的 `nib/spec` import（注：`podman.go:1841` 仍使用 `corespec.ChangedPath`）。
  2. **中性化 `nib/sandbox/runtime/host.go` 环境变量擦除策略并守住全部 6 处 `sofa` 宿主安全入口**：
     - 在 `nib/sandbox/runtime/host.go:23-60` 中：
       - 默认擦除集合保留并中性化为：**`"NIB_API_TOKEN"`、`"NIB_HARNESS_PLUGIN"`、`"APP_API_TOKEN"`**（保留 `go-plugin` 与控制面安全）、4 个既有 `GIT_*` 键，以及前缀 **`"NIB_TOOL_"` 与 `"PLUGIN_"`**（保留 `go-plugin` 安全，移除 `"SOFA_API_TOKEN"`、`"SOFA_HARNESS_PLUGIN"`、`"SOFA_TOOL_"` 硬编码）；
       - 在 `HostEngineOptions` 与 `HostEngine`（`L106-116`）新增 `ExtraStripEnvKeys []string` 与 `ExtraStripEnvPrefixes []string`（构造时防御性拷贝，并在 **`WithAllocatedDevices` (`L123-131`) 中完整保留**），导出 `SanitizeHostBaseEnvWithPolicy(environ, extraKeys, extraPrefixes []string) []string`，并在 `HostEngine` 的 **`ExecStream`（`L213`）与 `RunCommands`（`L354`）两处**均调用 `SanitizeHostBaseEnvWithPolicy`；
     - 在 `internal/sandbox/host_env.go`（或供 `internal/worker/runner` 与 `internal/cli` 共用的包）提供单一真源常量与辅助函数：`SofaExtraStripEnvKeys = []string{"SOFA_API_TOKEN", "SOFA_HARNESS_PLUGIN"}`、`SofaExtraStripEnvPrefixes = []string{"SOFA_TOOL_"}`、`SanitizeSofaHostBaseEnv(environ []string) []string`、`ApplySofaHostEnvPolicy(opts sandboxruntime.HostEngineOptions) sandboxruntime.HostEngineOptions`，并**一次性接入全部 6 处 `sofa` 生产入口（零凭据泄漏回归）**：
       1. `internal/worker/runner/sofa_merge_executor.go:251`（`NewHostEngine`）
       2. `internal/worker/runner/sofa_worker_executor.go:2415`（`baseSandboxEngine` `NewHostEngine`）
       3. `internal/worker/runner/host_launcher.go:33`（`baseEnv()` 改调 `SanitizeSofaHostBaseEnv`）
       4. `internal/worker/runner/sidecar_executor.go:239`（`hostBaseEnv()` 改调 `SanitizeSofaHostBaseEnv`）
       5. `internal/cli/server_cmd.go:1878-1884`（`devSandboxEngine` `NewHostEngine`）
       6. `internal/cli/worker_one_shot_routes.go:228`（`hostEngineFor` `NewHostEngine`）
     - 同步更新 `nib/harness/runtime/client.go:171-190`（清理过时 `"sofa/git"` 注释）与 `nib/harness/runtime/client_test.go:24-137`（断言默认擦除 `NIB_API_TOKEN`、`NIB_HARNESS_PLUGIN`、`APP_API_TOKEN`、`PLUGIN_`）及 `internal/worker/runner/host_launcher_test.go:219`。
  3. **迁出 `nib/spec/gatekeeper.go` 并在 `internal/worker/runner` 建立 `sofa` 门禁适配器（同步覆盖全部受影响测试）**：
     - **Delete** `nib/spec/gatekeeper.go`（24 LOC），在 `internal/spec/gatekeeper.go` 本地定义 `GatekeeperConfig` 并从 `internal/spec/spec_alias.go` 删除过渡别名（注：`internal/actor/mergeapi/types.go`、`internal/actor/run/eval_hooks.go`、`internal/worker/runner/daemon_types.go`、`internal/worker/spec/gatekeeper.go` 已导入 `internal/spec`，无需改导入；`internal/actor/{merge,gen/merge}` 仅含纯 `string` 字段，严禁无谓触碰）；
     - 新建 `internal/worker/runner/gatekeeper_runner.go`：本地定义 `sofa` 领域 `GatekeeperRunSpec`、`GatekeeperRunResult`、`GatekeeperFailure` 与 `RunGatekeepers(ctx, engine, spec)`，将 `[]spec.GatekeeperConfig` 转为 `sandboxruntime.CommandBatchSpec`（显式设 `ContainerRoot: "/.sofa"`、`ContainerBundleRoot: "/.sofa/bundle"`、`ContainerPrefix: "sofa-gk-"`）调用 `engine.RunCommands`，并做精确字段回映射（`CommandName -> Name`、`Command -> Command`、`Expected -> ExpectedExitCode`、`DirtyPaths -> DirtyFiles`、`ExitCode`/`Stdout`/`Stderr`/`TimedOut`）；
     - 更新 `internal/worker/runner/{run_phases.go, run_state.go, arbitration.go, merge_primitive.go, executor_merge.go, worker_runner.go}` 与全部受影响测试文件（含遗漏的 5 个 `internal/worker/runner/*_test.go`：`arbitration_test.go:395`、`node_container_test.go:61,75,385`、`host_qc_test.go:542,591,603,667`、`nesting_workspace_test.go:44,251`、`sofa_executors_test.go:863,1649`，以及 `runner_test.go` 中的 `mockSandboxEngine` + `engineWithoutVolumes:L612` + 字面量，`internal/sandbox/runtime/*_test.go`、`internal/action/runtime/tool_handler_test.go`、`internal/trap/runtime/probe_handler_test.go`、`internal/cli/dev_engine_test.go:34,62`）。
- **严禁触碰的禁区**：
  - 严禁触碰 `internal/actor/merge` 或 `internal/actor/gen/merge`（已验证零 `sandboxruntime` 依赖）；
  - 严禁删除 `nib/checkpoint/gatekeeper.go` 或修改 `nib/worker/execute.go` 的 `PutMarker` 校验（留待紧邻分片 `285` 一并迁出）；
  - 严禁在本片向 `CommandBatchSpec`/`CommandSpec` 添加 `OnOutput`/`Env` 新特性，严禁 `nib/...` 导入 `internal/...`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Delete | `nib/spec/gatekeeper.go` | 整体迁回 `internal/spec/gatekeeper.go` |
| Create | `internal/spec/gatekeeper.go` | 本地定义 `GatekeeperConfig` |
| Modify | `internal/spec/spec_alias.go` | 移除 `type GatekeeperConfig = nibspec.GatekeeperConfig` 过渡别名 |
| Modify | `nib/sandbox/runtime/spec.go` | 替换 `Gatekeeper*`/`Engine.RunGatekeepers` 为 `Command*`/`Engine.RunCommands`（含 `CommandFailure.Command []string`）；删除 3 参数 `RelocateBundleCommandArgs` |
| Modify | `nib/sandbox/runtime/host.go` | `RunGatekeepers` → `RunCommands`；中性化 `hostEnvStripKeys`（保留 `APP_API_TOKEN`/`PLUGIN_`），新增 `ExtraStripEnv*`（`WithAllocatedDevices` 保留并在 `ExecStream`/`RunCommands` 生效） |
| Modify | `nib/sandbox/runtime/podman.go` | `RunGatekeepers` → `RunCommands`；移除 `"sofa-gk-"`/`L1686 "sofa-gk-snap-*"` 与过渡 `/.sofa`；`L1543`/`L1651` 均调 `RelocateBundleCommandArgsWithRoot` |
| Modify | `nib/sandbox/runtime/dispatch.go` | 路由 `RunGatekeepers` → `RunCommands` 并清理 `nib/spec` import |
| Modify | `nib/sandbox/runtime/utf8.go` | `L70-84` 将 `newGatekeeperFailure` 重命名为 `newCommandFailure`（保留 `Command` 清洗） |
| Modify | `nib/harness/runtime/client.go` | `L171-190` 清理 `"sofa/git"` 过时注释 |
| Modify | `nib/harness/runtime/client_test.go` | `L24-137` 更新默认擦除断言为 `NIB_API_TOKEN`/`NIB_HARNESS_PLUGIN`/`APP_API_TOKEN`/`PLUGIN_` |
| Create | `internal/sandbox/host_env.go` | 定义 `sofa` 共享宿主擦除策略常量与 `SanitizeSofaHostBaseEnv`/`ApplySofaHostEnvPolicy` |
| Create | `internal/worker/runner/gatekeeper_runner.go` | 实现 `sofa` 门禁适配器（`GatekeeperRunSpec`/`GatekeeperFailure`/`RunGatekeepers` 经 `engine.RunCommands` 双向精确映射） |
| Modify | `internal/worker/runner/run_phases.go` | 改调本地 `RunGatekeepers` 适配器与本地 `GatekeeperFailure` |
| Modify | `internal/worker/runner/run_state.go` | 改用本地 `GatekeeperRunResult` / `GatekeeperFailure` |
| Modify | `internal/worker/runner/arbitration.go` | 改用本地 `GatekeeperFailure` |
| Modify | `internal/worker/runner/merge_primitive.go` | 改调本地 `RunGatekeepers` 适配器 |
| Modify | `internal/worker/runner/executor_merge.go` | 改用本地 `GatekeeperFailure` |
| Modify | `internal/worker/runner/worker_runner.go` | 改用本地 `GatekeeperFailure`（`formatGatekeeperFailurePrompt` 读取 `Command`） |
| Modify | `internal/worker/runner/sofa_merge_executor.go` | `L251` `NewHostEngine` 注入 `ApplySofaHostEnvPolicy` |
| Modify | `internal/worker/runner/sofa_worker_executor.go` | `L2415` `baseSandboxEngine` `NewHostEngine` 注入 `ApplySofaHostEnvPolicy` |
| Modify | `internal/worker/runner/host_launcher.go` | `L33` `baseEnv()` 改调 `SanitizeSofaHostBaseEnv` |
| Modify | `internal/worker/runner/sidecar_executor.go` | `L239` `hostBaseEnv()` 改调 `SanitizeSofaHostBaseEnv` |
| Modify | `internal/cli/server_cmd.go` | `L1878-1884` `devSandboxEngine` 注入 `ApplySofaHostEnvPolicy` |
| Modify | `internal/cli/worker_one_shot_routes.go` | `L228` `hostEngineFor` 注入 `ApplySofaHostEnvPolicy` |
| Modify | `internal/sandbox/runtime/host_test.go` | 切至 `RunCommands`/`CommandBatchSpec`；更新 `L41-55`/`L440-460` 验证中性默认策略与 `ExtraStripEnv*` 扩展 |
| Modify | `internal/sandbox/runtime/podman_test.go` | 切至 `RunCommands`/`CommandBatchSpec` 与 `"nib-cmd-"` / `"nib-cmd-snap-*"` |
| Modify | `internal/sandbox/runtime/podman_integration_test.go` | 切至 `RunCommands`/`CommandBatchSpec` |
| Modify | `internal/sandbox/runtime/podman_nesting_qc_test.go` | 切至 `RunCommands`/`CommandBatchSpec` |
| Modify | `internal/sandbox/runtime/multi_runtime_integration_test.go` | 切至 `RunCommands`/`CommandBatchSpec` |
| Modify | `internal/sandbox/runtime/utf8_test.go` | 切至 `RunCommands`/`CommandFailure` |
| Modify | `internal/worker/runner/runner_test.go` | `mockSandboxEngine`、`engineWithoutVolumes`（`L612`）与直接字面量切至 `RunCommands`/本地 `GatekeeperFailure` |
| Modify | `internal/worker/runner/arbitration_test.go` | `L395` 切至本地 `GatekeeperFailure` |
| Modify | `internal/worker/runner/node_container_test.go` | `L61`/`L75`/`L385` 切至本地 `GatekeeperFailure` / `sandboxruntime.CommandBatchSpec` |
| Modify | `internal/worker/runner/host_qc_test.go` | `L542`/`L591`/`L603`/`L667` 切至本地 `GatekeeperFailure` / `sandboxruntime.CommandBatchSpec` |
| Modify | `internal/worker/runner/nesting_workspace_test.go` | `L44`/`L251` 切至本地 `GatekeeperFailure` |
| Modify | `internal/worker/runner/sofa_executors_test.go` | `L863`/`L1649` 切至本地 `GatekeeperFailure` |
| Modify | `internal/worker/runner/host_launcher_test.go` | `L219` 改调 `SanitizeSofaHostBaseEnv` 验证真实生产擦除策略 |
| Modify | `internal/action/runtime/tool_handler_test.go` | mock `Engine` 切至 `RunCommands` |
| Modify | `internal/trap/runtime/probe_handler_test.go` | mock `Engine` 切至 `RunCommands` |
| Modify | `internal/cli/dev_engine_test.go` | `L34`/`L62` 直接调用 `engine.RunCommands` |

---

## 3. 实施要点与验收门禁

1. **安全擦除与复杂度不变量**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`nib/sandbox/runtime/host.go` 默认擦除必须保留 `"APP_API_TOKEN"` 与 `"PLUGIN_"` 前缀；`CommandBatchSpec.ContainerPrefix` 必须校验仅含 `[a-z0-9-]` 拒绝路径分隔符；全部 6 处 `sofa` 宿主入口必须经 `internal/sandbox/host_env.go` 注入 `SOFA_API_TOKEN`/`SOFA_HARNESS_PLUGIN`/`SOFA_TOOL_`。
2. **残留审计**：完成后 `nib/spec/*.go` 与 `nib/sandbox/runtime/*.go`（非测试）中 `Gatekeeper`、`gatekeeper`、`RunGatekeepers`、`sofa-gk-`、`SOFA_API_TOKEN`、`SOFA_HARNESS_PLUGIN`、`SOFA_TOOL_` 命中数均为 **`0`**。
3. **验收命令**：
   - `go test -race ./nib/spec/... ./nib/sandbox/... ./nib/harness/... ./internal/spec/... ./internal/sandbox/... ./internal/worker/... ./internal/action/... ./internal/trap/... ./internal/cli/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
