# 分片 275：宿主机 `<execRoot>/sofa-{ro,rw}` 目录编排、`stageBundleDir` 与角色宿主机路径收口

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [sandbox-dual-root-mount-consolidation-design.md](./sandbox-dual-root-mount-consolidation-design.md)（尤其是 §2.1、§3.1、§3.3）。
> **所属阶段**：Track B（`/.sofa` 双安全域挂载收敛，Issue #177）
> **前置依赖**：`274`。
> **工作量预算**：`C=3, B=1, L=1 (run_state + previous_epoch + run_attempt_helpers + arbitration + run_phases + worker_runner 宿主机目录路径收口，新增独立 staging 辅助文件), S=2, G=0 => SWU=7`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **在容器模式下将 `<execRoot>` 内的宿主机运行时目录统一收口到 `sofa-ro` 与 `sofa-rw` 两棵目录树（不改变容器挂载协议）**：
     - 在 `internal/worker/runner/run_state.go`（`runRoots`、`computeRunRoots`、`createRunRootDirs`、`startRunNodeContainer`）中，仅对容器模式（`!cfg.workIsHost`）：
       - 先执行 `os.MkdirAll(roots.execRoot, 0o700)` + `os.Chmod(roots.execRoot, 0o700)` 锁定 `<execRoot>` 为 `0700`，再创建两个 `0755` 根目录（显式 `os.Chmod(dir, 0o755)` 覆盖 umask）：
         - `<execRoot>/sofa-ro`（`0755`）：`bundle/`、`imports/`、`skills/{work,qc,expert1,expert2}/`、`tools/{work,qc,expert1,expert2}/`、`prev_epoch/`；
         - `<execRoot>/sofa-rw`（`0755`）：`artifacts/`、`qc-repros/`（`0777`）、`session-store/{work,qc,expert1,expert2}/`、`tool-ipc/{work,qc,expert1,expert2}/`（`0711`）、`plugin/`（Linux UDS 模式）；
       - 同步将 `startRunNodeContainer` 中 `nodeContainerStartParams.SkillsRootDir` 从硬编码 `filepath.Join(s.roots.execRoot, "skills")` 更新为 `s.roots.skillsRoot`（即 `<execRoot>/sofa-ro/skills`），确保 `WorkSkillsDir`/`QCSkillsDir` 与 `Expert*SkillsDir` 共享父目录、`canConsolidateRoleGroup` 正常合并。
     - Host 模式（`cfg.workIsHost == true`）保持既有目录布局与 Windows `PROTECTED_DACL` 行为完全不变。
  2. **新增安全 `stageBundleDir` 并在容器模式落盘外部 `BundleDir` 与 `prev_epoch`**：
     - 新建 `internal/worker/runner/dual_root_staging.go` 实现 `stageBundleDir(srcBundleDir, destBundleDir string) error`：拒绝源树内任意 symlink（`Lstat` 校验），优先同盘 `os.Link`，遇 `EXDEV`/不支持错误回退为流式内容拷贝，目录 `0755`、文件保持可读权限（`0644`/`0755`）；在 `prepareRunWorkspace` 中当容器模式且 `req.BundleDir != ""` 时落盘至 `<execRoot>/sofa-ro/bundle`。
     - 在 `internal/worker/runner/previous_epoch.go` 新增 `preparePreviousEpochReferenceTo(ctx, req, execRoot, destRoot)`（保留原 `preparePreviousEpochReference(ctx, req, execRoot)` 作为薄包装以兼容既有 `previous_epoch_internal_test.go`），在 `prepareRunWorkspace` 中容器模式直接原子 `os.Rename` 至 `<execRoot>/sofa-ro/prev_epoch`。
  3. **修复两处绕过 `st.roots` 的宿主机子目录硬编码，并同步更新两处断言旧宿主机路径的单测**：
     - `internal/worker/runner/worker_runner.go`（`qcRoundParams`）新增 `QCSkillsRoot string`，`internal/worker/runner/run_phases.go` 透传 `s.roots.qcSkillsRoot`，`internal/worker/runner/run_attempt_helpers.go`（`prepareQCRoundSkills`）优先读取 `p.QCSkillsRoot`（为空时回退 `dirJoin(p.ExecRoot, "skills", "qc")` 兼容最小测试构造）；
     - `internal/worker/runner/arbitration.go`（`duoReviewArbitrationParams`、`expertRolePathsFor`、`resolveDuoReviewExpert`）与 `internal/worker/runner/run_phases.go`（`duoReviewParams`）：支持透传已计算的 `Expert1Paths`/`Expert2Paths`（或 `SofaRORoot`/`SofaRWRoot`），零值时回退 `expertRolePathsFor(p.ExecRoot, role)` 兼容最小测试构造（如 `issue176_qc_repros_test.go`）；
     - 同步更新 `host_qc_test.go`（改读 `req.MountLayout.{ArtifactsDir,ImportsDir}` 替代旧 `<execRoot>/artifacts` glob）与 `sofa_worker_executor_scope_issue108_unit_test.go`（容器模式断言 `<execRoot>/sofa-ro/prev_epoch/workspace/.git`）。
- **严禁触碰的禁区**：
  - 严禁在本片向 `NodeContainerSpec` 传入 `SofaRORootDir`/`SofaRWRootDir` 或切换 `validateMountBudgets`（留待 `276` 一次性原子切流，避免中继断路）；
  - 严禁修改容器内路径常量（留待 `276`/`277`）；
  - 严禁修改 `SidecarExecutor` 或 `plugins/` 目录。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `internal/worker/runner/dual_root_staging.go` | 实现 `stageBundleDir(srcBundleDir, destBundleDir string) error`（拒绝 symlink、同盘 hardlink + 流式拷贝回退、`0755`/`0644` 权限归一化） |
| Modify | `internal/worker/runner/run_state.go` | 容器模式 `computeRunRoots`/`createRunRootDirs` 编排 `<execRoot>`（`0700`）与 `sofa-{ro,rw}`（`0755`）、更新 `SkillsRootDir`；`prepareRunWorkspace` 接入 `stageBundleDir` 与 `preparePreviousEpochReferenceTo` |
| Modify | `internal/worker/runner/previous_epoch.go` | 抽出 `preparePreviousEpochReferenceTo(ctx, req, execRoot, destRoot)`（保留原函数签名作为薄包装，兼容既有单测） |
| Modify | `internal/worker/runner/worker_runner.go` | `qcRoundParams` 新增 `QCSkillsRoot string` |
| Modify | `internal/worker/runner/run_phases.go` | 向 `qcRoundParams` 透传 `QCSkillsRoot`、向 `duoReviewParams` 透传双根/专家宿主机路径 |
| Modify | `internal/worker/runner/run_attempt_helpers.go` | `prepareQCRoundSkills` 优先使用 `p.QCSkillsRoot`（零值回退旧路径） |
| Modify | `internal/worker/runner/arbitration.go` | `expertRolePathsFor` 与 `resolveDuoReviewExpert` 优先使用双根/透传的专家宿主机路径（零值回退） |
| Modify | `internal/worker/runner/host_qc_test.go` | 容器分支改读 `req.MountLayout.{ArtifactsDir,ImportsDir}` 替代旧 `<execRoot>/artifacts` glob |
| Modify | `internal/worker/runner/sofa_worker_executor_scope_issue108_unit_test.go` | 容器模式 `prev_epoch` 断言路径更新为 `<execRoot>/sofa-ro/prev_epoch/workspace/.git` |
| Create | `internal/worker/runner/dual_root_staging_test.go` | 验证容器模式 `<execRoot>` `0700` / `sofa-{ro,rw}` `0755` / `tool-ipc` `0711` / `qc-repros` `0777` 权限链、`stageBundleDir` 拒绝 symlink 与拷贝回退、Host 模式布局不变、`expertRolePathsFor` 与 `prepareQCRoundSkills` 落盘位置 |

---

## 3. 实施要点与验收门禁

1. **复杂度与零回归门禁**：每个新增/修改函数严格满足 `funlen <= 80`、`gocognit <= 30`；`captureContainerQCGuard` 与 `qcReprosGuard` 自动沿用 `st.roots.{artifactsDir,importsDir,qcReprosDir}` 无需改签名。
2. **验收命令**：
   - `go test -race ./internal/worker/runner/...`
   - `go run ./scripts/check-go-quality.go`
