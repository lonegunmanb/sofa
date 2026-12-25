# 分片 276：`NodeContainer` 双根切换、`ExecRunnerSpec.ContainerPluginDir`、节点角色路径与 Plan/Executor 预算切流

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [sandbox-dual-root-mount-consolidation-design.md](./sandbox-dual-root-mount-consolidation-design.md)（尤其是 §1、§2、§3.2、§3.4）。
> **所属阶段**：Track B（`/.sofa` 双安全域挂载收敛，Issue #177）
> **前置依赖**：`275`。
> **工作量预算**：`C=3, B=3, L=1 (exec_runner + node_container + types + 节点角色容器路径 + Plan/Executor 预算切流，约 350 LOC diff), S=2, G=0 => SWU=9`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **打通双根模式下的 Linux UDS 插件通道（兼容 root 与 `USER nonroot` 镜像）**：
     - 在 `nib/harness/runtime/exec_runner.go` 为 `ExecRunnerSpec` 新增可选字段 `ContainerPluginDir string`，在 `ExecRunnerSpec.normalize()` 中做 `strings.TrimSpace` + `path.Clean`/去尾斜杠并在为空时默认回退 `sandboxruntime.ContainerPluginDir`（`"/.sofa/plugin"`）；在 `ExecContainerRunner` 保存 `containerPluginDir` 字段，`newExecContainerRunner`、`HostToPlugin` 与 `PluginToHost` 统一将其传入 `containerPluginSocketRel`（严禁依赖容器内软链）。
     - 在 `internal/worker/runner/types.go`：
       - `NodeContainerTarget` 新增 `HarnessMountByRole map[string]string`、`HarnessDirForRole(role string) string`（查不到时回退 `path.Join("/", sandboxruntime.ContainerHarnessDir, role)` 兼容最小测试构造）与 `ContainerPluginDir string`；
       - `sessionMountLayoutFor` 结合 `req.NodeContainer.HarnessDirForRole(role)` 生成去重入口 `/.sofa/harness/h<i>/<exe>`；
       - `openNodeContainerLauncher` 将 `req.NodeContainer.ContainerPluginDir` 透传给 `ExecRunnerSpec.ContainerPluginDir`。
  2. **原子切换 `NodeContainer` 至双根挂载，并同步节点容器内 4 类角色路径**：
     - 在 `internal/worker/runner/node_container.go`：
       - `nodeContainerStartParams` 新增 `SofaRORootDir` 与 `SofaRWRootDir`；`newNodeContainerSpec` 传入双根目录及各角色 `HarnessDir`；
       - `startNodeContainerForEpoch` 调用 `sandboxruntime.DeduplicateHarnessMounts` 填充 `NodeContainerTarget.HarnessMountByRole`、在双根生效（`p.SofaRORootDir != "" && p.SofaRWRootDir != ""`）时设置 `ContainerPluginDir: sandboxruntime.ContainerRWPluginDir`，并改用 `sandboxspec.ValidateDualRootNerdctlMountBudgetForDriver`（携带去重 harness 数 `DistinctHarnesses`、`HasContainerNesting: p.Sandbox.ContainerNesting != nil`、`HasLLMProxy: nodeContainerProxyInfo(engine) != nil`）与既有 `ValidateRenderedNerdctlMountBudgetForDriver`；
     - 在 `internal/worker/runner/run_state.go`（`(s *runState) nodeContainerStartParams` 透传 `SofaRORootDir`/`SofaRWRootDir`；`initContainerDirs` 切 `ContainerROToolsDir`/`ContainerROSkillsDir`）、`internal/worker/runner/run_attempt_helpers.go`（`workSkillsRoots`、`workBaseSession`、`workAttemptToolExecutor`、`qcRoundToolExecutor`、`qcRoundBaseSession`）与 `internal/worker/runner/arbitration.go`（`prepareDuoExpertSkills`、`buildDuoExpertToolExecutor`、`duoExpertWorkingDirs`）中：
       - 将共享节点容器内的 `skills`、`tools`、`session-store`、`tool-ipc` 路径切换为分片 `273` 定义的 `ContainerROSkillsDir`、`ContainerROToolsDir`、`ContainerRWSessionStoreDir`、`ContainerRWToolIPCDir`（按角色拼接 `/<role>`）。
       - 至此 UDS `plugin`、`harness/h<i>`、`skills`、`tools`、`session-store`、`tool-ipc` 与 `engine-tls` 在 root 与 `USER nonroot` 镜像下均无需软链直接工作；其余 5 条共享路径（`bundle`/`imports`/`artifacts`/`qc-repros`/`prev_epoch`）在标准 root 镜像下由 `NodeContainerDualRootBlockingScript` 兼容软链衔接，其 `USER nonroot` 规范路径切换在分片 `277` 完成。
     - 确认 `internal/worker/runner/sidecar_executor.go` 继续只单独挂载 `rec.HostSessionStoreDir`（`:rw`）与 `rec.ArtifactsDir`（`:ro`），绝不整挂 `SofaRWRootDir`。
  3. **同步切换 Plan 期与 Runtime Executor 期的 `mount_budget` 门禁（零漂移）**：
     - `internal/planner/mount_budget.go`（`validateMountBudgets`）与 `internal/worker/runner/sofa_worker_executor.go`（`validateEffectiveWritablePathMountBudget`，从 `payload.Worker` 统计去重 `DistinctHarnesses` 及 `HasContainerNesting: sandbox.ContainerNesting != nil`）同步切换调用 `ValidateDualRootNerdctlMountBudgetForDriver`。
- **严禁触碰的禁区**：
  - 严禁在本片修改 `nib/artifact/types.go`、`RelocateBundleCommandArgs`、`prompt_contract.go`、`SessionMountLayout` 独立一次性容器目标路径或 `plugins/` 目录（留待 `277`）；
  - 严禁让 `nib/...` 导入 `internal/...`（死守 `[NIB001]`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/harness/runtime/exec_runner.go` | `ExecRunnerSpec` 新增可选 `ContainerPluginDir`（在 `normalize()` 默认回退）并接入 `ExecContainerRunner.containerPluginDir`、`HostToPlugin` 与 `PluginToHost` |
| Modify | `internal/worker/runner/node_container.go` | `newNodeContainerSpec` 传入 `SofaRORootDir`/`SofaRWRootDir`；`startNodeContainerForEpoch` 填充 `HarnessMountByRole`/`ContainerPluginDir` 并切双根预算校验 |
| Modify | `internal/worker/runner/types.go` | `NodeContainerTarget` 新增 `HarnessMountByRole`/`HarnessDirForRole`/`ContainerPluginDir`；更新 `sessionMountLayoutFor` 与 `openNodeContainerLauncher` |
| Modify | `internal/worker/runner/run_state.go` | `(s *runState) nodeContainerStartParams` 传入 `SofaRORootDir`/`SofaRWRootDir`；`initContainerDirs` 切至 `ContainerROToolsDir`/`ContainerROSkillsDir` |
| Modify | `internal/worker/runner/run_attempt_helpers.go` | 节点容器内 `work`/`qc` 的 `skills`/`session-store`/`tool-ipc` 路径切至 `ContainerRO*`/`ContainerRW*` |
| Modify | `internal/worker/runner/arbitration.go` | 节点容器内 `expert1`/`expert2` 的 `skills`/`tools`/`session-store`/`tool-ipc` 路径切至 `ContainerRO*`/`ContainerRW*` |
| Modify | `internal/worker/runner/sofa_worker_executor.go` | `validateEffectiveWritablePathMountBudget` 构造 `DualRootMountBudgetOptions` 并切至 `ValidateDualRootNerdctlMountBudgetForDriver` |
| Modify | `internal/planner/mount_budget.go` | `validateMountBudgets` 切至 `ValidateDualRootNerdctlMountBudgetForDriver` + `plannedWorkerMountBudgetOptions` |
| Modify | `internal/worker/runner/runner_test.go` | 更新两处技能目录断言（`"/.sofa/skills/{work,qc}/dir-00"` -> `"/.sofa/ro/skills/{work,qc}/dir-00"`） |
| Modify | `internal/worker/runner/rendered_mount_budget_issue167_test.go` | 更新渲染挂载预算断言，验证双根下 `katacontainer` + `duo_review` + `prev_epoch` + `nesting` 远低于 `4096 B`（`<= 2100 B`）且支持 8+ `writable_paths` |
| Modify | `internal/planner/mount_budget_test.go` | 新增 `katacontainer` + `duo_review` + 8 个 `writable_paths` 在 Plan 期通过的正向用例 |
| Create | `nib/harness/runtime/exec_runner_dual_root_test.go` | 验证 `ExecRunnerSpec.ContainerPluginDir = "/.sofa/rw/plugin"` 时 `PLUGIN_UNIX_SOCKET_DIR` 与 `PluginToHost`/`HostToPlugin` 双向路径转换 |

---

## 3. 实施要点与验收门禁

1. **复杂度门禁**：每个新增/修改函数严格满足 `funlen <= 80`、`gocognit <= 30`。
2. **验收命令**：
   - `go test -race ./nib/harness/runtime/... ./nib/sandbox/... ./internal/worker/runner/... ./internal/planner/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
