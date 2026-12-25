# 分片 273：双安全域路径常量、新旧前缀双兼容校验器与 `mount_budget` 精确建模

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [sandbox-dual-root-mount-consolidation-design.md](./sandbox-dual-root-mount-consolidation-design.md)（尤其是 §1、§2、§3.5）。
> **所属阶段**：Track B（`/.sofa` 双安全域挂载收敛，Issue #177）
> **前置依赖**：无。
> **工作量预算**：`C=3, B=2, L=1 (nib/sandbox/spec + nib/session + internal/planner 外科手术式新增/扩展), S=2, G=0 => SWU=8`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **定义双安全域规范路径常量（契约先行，不切换现网挂载）**：
     - 在 `nib/sandbox/runtime/spec.go` 新增 `ContainerSofaRORoot = "/.sofa/ro"`、`ContainerSofaRWRoot = "/.sofa/rw"` 及子目录规范常量（`ContainerROBundleDir`、`ContainerROImportsDir`、`ContainerROSkillsDir`、`ContainerROToolsDir`、`ContainerROPreviousEpochDir`、`ContainerROEngineTLSDir`、`ContainerRWArtifactsDir`、`ContainerRWQCReprosDir`、`ContainerRWSessionStoreDir`、`ContainerRWToolIPCDir`、`ContainerRWPluginDir`），以及去重插件槽位辅助函数 `ContainerHarnessSlotDir(index int) string`（返回 `"/.sofa/harness/h" + strconv.Itoa(index)`）。
     - 本片**保持**既有 `ContainerPreviousEpochDir`、`ContainerToolIPCDir`、`ContainerQCReprosDir` 等旧常量原值不变，确保零破坏性引入。
  2. **升级路径/引用/技能校验器为新旧前缀双兼容（精确收窄至各函数原有语义域）**：
     - `nib/session/path_scope.go`：`ResolveQCPathScope` 与 `CanonicalQCPath` 同时识别 `/.sofa/rw/artifacts` 与 `/.sofa/artifacts`（以及相对路径 `.sofa/rw/artifacts/` 与 `.sofa/artifacts/`）为 artifact 根，保持 `QCCanonicalArtifactsTarget` 语义不变；
     - `internal/tool/ctyvalidator/quote.go`：仅在 `resolveQuoteRootAndRel` 新增 `/.sofa/ro/imports/`（-> `qc.ImportsDir`）与 `/.sofa/ro/bundle/`（-> `qc.BundleDir`），并在 `hasContainerQuotePrefix` 同步加入 `"/.sofa/ro/imports/"` 与 `"/.sofa/ro/bundle/"`（确保 Host 模式仍拒绝容器前缀）；保留报错消息中 `"is outside /workspace, /.sofa/imports, and /.sofa/bundle"` 子串以兼容 `internal/tool/runtime/executor_host_quote_test.go`；
     - `internal/plan/skills.go`：仅在 `classifyContainerSkillPath` 新增 `/.sofa/ro/imports` 及 `/.sofa/ro/imports/...`（与既有 `/.sofa/imports` 并列），保持 `path.Clean` 防穿越检查与前缀边界拒绝（严禁放行 `bundle`/`artifacts`）。
  3. **建立双根 `2 + K` 精确 `nerdctl/mounts` 预算模型（消除 Plan 期与 Runtime 期漂移）**：
     - 在 `nib/sandbox/spec/mount_budget.go` 新增 `DualRootMountBudgetOptions{DistinctHarnesses int, HasContainerNesting bool, HasLLMProxy bool}` 与 `DualRootNerdctlMountBudgetForDriver` / `ValidateDualRootNerdctlMountBudgetForDriver`：
       - 按 `/.sofa/ro:ro` + `/.sofa/rw:rw` + `K` 个 `/.sofa/harness/h<i>:ro`（`K <= 0` 钳位为 `1`，`K > 4` 钳位为 `4`）计算固定系统挂载；
       - `HasContainerNesting == true` 时准确计入命名卷的 `Driver: "local"` 与 `NerdctlNamedVolumeMountPath`（`IsIsolatedKernelRuntime` 即 `katacontainer` 计 `/tmp` 1 卷，`nerdctl`/`gvisor` 计 `/.sofa/engine` 与 `/tmp` 2 卷）；
       - `HasLLMProxy == true` 时计入 `/.nib/llm-proxy.sock:ro`；
     - 在 `internal/sandbox/spec/alias.go` 透传 `DualRootMountBudgetOptions`、`DualRootNerdctlMountBudgetForDriver` 与 `ValidateDualRootNerdctlMountBudgetForDriver`；
     - 在 `internal/planner/mount_budget.go` 新增 `plannedWorkerMountBudgetOptions(config workerspec.Config, sandbox sandboxspec.SandboxConfig)`：通过 `workerspec.BlockAddress(...)` 汇总 `config.Harness`、`config.QC.Harness` 及 `arbitrator.DuoReview.{Expert1,Expert2}.Harness`（优先读 `config.QC.ArbitratorConfig`，为空时回退 `c.LookupArbitrator(config.QC.ArbitratorAddr)`）并去重得到 `DistinctHarnesses`（最少 `1`），设置 `HasContainerNesting: sandbox.ContainerNesting != nil`、`HasLLMProxy: false`（Plan 期无运行时 UDS 代理配置）。本片先暴露并单测验证，待分片 `275` 切完节点容器后再由 `validateMountBudgets` 切换调用。
- **严禁触碰的禁区**：
  - 严禁在本片修改 `BuildRunArgs`、`NodeContainerLayout`、`NodeContainerMountDescriptors` 或任何宿主机目录创建逻辑（留待 `274`/`275`）；
  - 严禁在本片修改 `nib/artifact/types.go` 或 `RelocateBundleCommandArgs` 的返回值（留待 `276`）；
  - 严禁让 `nib/...` 导入 `internal/...`（死守 `[NIB001]`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/sandbox/runtime/spec.go` | 新增 `ContainerSofaRORoot`、`ContainerSofaRWRoot`、全部 `ContainerRO*`/`ContainerRW*` 常量及 `ContainerHarnessSlotDir(index int)` |
| Modify | `nib/sandbox/spec/mount_budget.go` | 新增 `DualRootMountBudgetOptions`、`DualRootNerdctlMountBudgetForDriver`、`ValidateDualRootNerdctlMountBudgetForDriver`（`K` 钳位 `[1,4]`、命名卷展开路径与可选 LLM Proxy） |
| Modify | `internal/sandbox/spec/alias.go` | 透传 `DualRootMountBudgetOptions`、`DualRootNerdctlMountBudgetForDriver` 与 `ValidateDualRootNerdctlMountBudgetForDriver` |
| Modify | `internal/planner/mount_budget.go` | 新增 `plannedWorkerMountBudgetOptions` 统计去重 harness 数量 `K` 与 `HasContainerNesting`（`HasLLMProxy: false`） |
| Modify | `nib/session/path_scope.go` | `ResolveQCPathScope` 双前缀支持 `/.sofa/rw/artifacts` 与 `/.sofa/artifacts`（含边界拒绝） |
| Modify | `internal/tool/ctyvalidator/quote.go` | `resolveQuoteRootAndRel` 与 `hasContainerQuotePrefix` 新增 `/.sofa/ro/imports/` 与 `/.sofa/ro/bundle/` |
| Modify | `internal/plan/skills.go` | `classifyContainerSkillPath` 新增 `/.sofa/ro/imports` 与 `/.sofa/ro/imports/...` |
| Create | `nib/sandbox/spec/mount_budget_dual_root_test.go` | 验证 `K=1..4`（含 `<=0`/`>4` 钳位）、Kata/nerdctl/gVisor + `container_nesting` + `LLMProxy` + 8–12 个 `writable_paths` 字节数精确计算与超限报错 |
| Create | `internal/planner/mount_budget_dual_root_test.go` | 验证 `plannedWorkerMountBudgetOptions` 对单 harness、异构 QC、`duo_review`（含同 harness 不同 model 去重）及 `container_nesting` 的统计 |
| Modify | `nib/session/qc_scope_and_hint_test.go` | 补充 `/.sofa/rw/artifacts/summary.md`、`.sofa/rw/artifacts/summary.md` 及 `/.sofa/rw/artifacts-evil/x.md` 边界用例 |
| Create | `internal/tool/ctyvalidator/quote_dual_root_test.go` | 验证 `/.sofa/ro/imports/...`、`/.sofa/ro/bundle/...` 在容器模式放行、Host 模式拒绝及 `..`/前缀边界拒绝 |
| Create | `internal/plan/skills_dual_root_test.go` | 验证 `/.sofa/ro/imports` 及子目录放行、`/.sofa/ro/bundle` 与 `/.sofa/ro/imports-evil` 拒绝 |

---

## 3. 实施要点与验收门禁

1. **复杂度与确定性约束**：每个新增函数严格满足 `funlen <= 80`、`gocognit <= 30`；`DistinctHarnesses` 固定钳位至 `[1, 4]`（不返回校验错误）；`nib/sandbox/spec` 继续使用字符串字面量避免与 `nib/sandbox/runtime` 循环依赖。
2. **验收命令**：
   - `go test -race ./nib/sandbox/spec/... ./nib/sandbox/runtime/... ./nib/session/... ./internal/planner/... ./internal/tool/ctyvalidator/... ./internal/tool/runtime/... ./internal/plan/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
