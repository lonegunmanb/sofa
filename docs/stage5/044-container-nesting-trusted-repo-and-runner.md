# 分片 044：`WorkerRunner` 按需 `trusted-repo` 双目录隔离、跨轮存储卷复用与全链路集成

## 1. 目标与边界

1. 在 `internal/git` 与 `internal/worker/runner` 中实现**按需双目录隔离**：
   - 当节点的 Work 与 QC `sandbox` 均**未配置** `container_nesting` 时，完全保持现有单目录 `workspaceDir` 路径，零额外克隆与文件同步开销；
   - 一旦 Work 或 QC 任一阶段选中的 `sandbox.ContainerNesting != nil`，将宿主机检出的初始工作区作为**永不挂载进任何容器的私有可信仓 `<execRoot>/trusted-repo`**，并通过本地 `git clone --no-local --no-hardlinks`（保留当前分支完整 `BaseSHA..HEAD` 提交历史，不使用截断历史的 `--depth=1`）派生容器挂载用的 `<execRoot>/work-workspace` 与每轮独立的 `<execRoot>/qc-workspace-r<n>`。
2. 打通 `sofa_checkpoint` 与 `sofa_complete_work` 的双向安全同步闭环：
   - 每次检查点或完成提交前，将 `work-workspace` 中除 `.git/` 与 `.sofa/` 外的全部工作树增删改精确镜像至宿主机 `trusted-repo`；
   - 在从未暴露给任何特权容器的 `trusted-repo` 上执行 `GitAdapter.StatusPaths` 与 `FindUnauthorizedPaths` 强门禁：
     - 若触发未授权路径写入：立即将 `trusted-repo` 与 `work-workspace` 双双硬重置回上一可信提交（若 `work-workspace/.git` 曾被特权子容器损坏，则直接从 `trusted-repo` 重新克隆重建 `work-workspace`！）；
     - 若校验通过：在 `trusted-repo` 中生成检查点提交并推送远端 `sofa/ckpt/*`，随后将新提交快进同步至 `work-workspace`（若 `work-workspace/.git` 异常则重建），保证容器内后续轮次的 `git status` 干净且 `git log` / `git diff <base>..HEAD` 连续完整。
3. 实现 **Work 跨返工轮次复用专属镜像存储命名卷 vs Gatekeeper / QC 每次全新干净 Sidecar**：
   - 当 `workSandbox.ContainerNesting != nil` 时，`WorkerRunner.Run` 在节点执行开始时创建一个节点级命名卷 `sofa-work-store-<shortID>` 传入每轮 Work 会话的 `SessionLaunchRequest.NestingStorageVolume`，并在 `WorkerRunner.Run` 退出时通过 `defer` 强制删除该卷；
   - `GatekeeperRunSpec` 与 QC 会话始终保持 `NestingStorageVolume == ""`，确保每次门禁和每轮独立 QC 均运行在零历史残留的全新 Sidecar 上。
4. 扩展 `SessionLaunchRequest` 与 `WorkerDaemon` 容器会话启动器，将 `Sandbox.ContainerNesting` 与 `NestingStorageVolume` 无缝透传至 `PodmanEngine`。

**前置依赖**：`042`、`043`。

---

## 2. 涉及包与文件清单

- `internal/git/{adapter.go,cli.go,cli_integration_test.go}`（`CloneLocalIsolated` `--no-local --no-hardlinks` 与 `SyncWorktreeFiles` 工作树镜像辅助）
- `internal/sandbox/runtime/{spec.go,podman.go}`（暴露 `VolumeManager` / `CreateVolume` & `RemoveVolume` 接口至 `Engine`）
- `internal/worker/runner/{types.go,worker_runner.go,nesting_workspace.go,runner_test.go,runner_integration_test.go}`
- `internal/worker/daemon/{daemon.go,daemon_test.go}`

---

## 3. 实现细则与防坑约束

1. **本地非硬链接克隆与工作树镜像（`internal/git/`）**：
   - `CloneLocalIsolated(ctx, srcRepoDir, dstDir string) error`：
     - 将 `srcRepoDir` 规范化为 `file://` URL（Windows 下处理为 `file:///D:/...`），执行 `git clone --no-local --no-hardlinks <fileURL> <dstDir>` 并运行 `isolatedRepoInitCommands()`（含 `core.autocrlf = false`），确保 `dstDir/.git/objects` 与 `srcRepoDir/.git/objects` 物理完全独立（特权 Sidecar 即使篡改 `dstDir/.git/objects/pack` 也绝不会通过硬链接污染 `trusted-repo`！），同时完整保留 `srcRepoDir` 当前分支从 `BaseSHA` 起的提交历史；
   - `SyncWorktreeFiles(srcWorktree, dstWorktree string) error`：
     - 递归比对普通文件与可执行权限位（严格跳过顶层 `.git` 与 `.sofa` 目录；若发现指向工作区外部的逃逸符号链接立即拒绝报错），将 `srcWorktree` 的新增/修改文件写入 `dstWorktree`，并删除 `dstWorktree` 中存在但 `srcWorktree` 已删除的普通文件/目录。
2. **篡改免疫与双目录对齐（`internal/worker/runner/nesting_workspace.go`）**：
   - 当 `work-workspace/.git` 在回合中被特权内嵌子容器意外删除或篡改 `HEAD` 时，由于同步只读取普通工作树文件、且提交与 `FindUnauthorizedPaths` 均在 `trusted-repo` 上执行，**安全校验完全不依赖 `work-workspace/.git` 的可信度**；
   - 在 `trusted-repo` 完成新检查点提交（或执行违规回滚）后，尝试在 `work-workspace` 执行 `git fetch --no-tags <fileURL> HEAD` + `git reset --hard FETCH_HEAD` + `git clean -fd`；一旦任一步骤报错（说明 `work-workspace/.git` 已被破坏），立即删除 `work-workspace` 并调用 `CloneLocalIsolated` 从 `trusted-repo` 重建干净副本。
3. **QC 与 Gatekeeper 的副本隔离**：
   - 进入每轮 QC 阶段（先跑 `qc.gatekeeper`、再跑只读 LLM `qc`）前，从 `trusted-repo` 调用 `CloneLocalIsolated` 创建 `<execRoot>/qc-workspace-r<n>`（若存在未提交工作树变更则通过 `SyncWorktreeFiles` 叠加），使 `qc.gatekeeper` 与只读 `qc`（及其各自伴生的全新 Sidecar）只接触一次性副本，`trusted-repo` 物理零触碰；该轮结束后立即 `os.RemoveAll(qcWorkspaceDir)`。
4. **节点级 `sofa-work-store-<id>` 生命周期**：
   - 仅当 `workSandbox.ContainerNesting != nil` 时调用 `SandboxEngine.CreateVolume(ctx, workSandbox, storeVolName)`，注册顶层 `defer` 使用独立 `context.WithTimeout(context.Background(), 10*time.Second)` 调用 `SandboxEngine.RemoveVolume`，确保无论成功、失败、超时或人工中止均不泄漏命名卷。

---

## 4. 必测 TDD Red → Green 用例清单

- **Tier 1 单测（`runner_test.go` & `daemon_test.go`）**：
  - 未配置 `ContainerNesting` 时：不调用 `CreateVolume`、不创建双目录，行为与耗时保持零变化；
  - 配置 `ContainerNesting` 时：
    1. Work 多轮返工传入同一个 `NestingStorageVolume`，而 `RunGatekeepers` 与 QC 会话的 `NestingStorageVolume` 始终为空，节点退出时 `RemoveVolume` 精确调用一次；
    2. 模拟容器在 `work-workspace` 中一方面删除/破坏 `work-workspace/.git`、另一方面写入 `writable_paths` 之外的未授权文件：验证宿主 `trusted-repo` 完好无损、未授权写入被 `FindUnauthorizedPaths` 精准拦截回滚，且 `work-workspace` 被自动重建恢复；
    3. 模拟 QC 阶段在 `qc-workspace-r<n>` 中发生文件写入：验证 `trusted-repo` 与最终发布的提交 SHA 完全不受影响。
- **Tier 2 真实 Git + Podman 端到端集成测试（`cli_integration_test.go` / `runner_integration_test.go`，`//go:build integration`）**：
  - 跑通启用 `container_nesting {}` 的 Worker + Gatekeeper + 只读 QC 闭环：Worker 在容器内执行 `podman run --rm -v /workspace:/app:ro alpine:latest sh -c "git -C /app log -n 1 && ls /app"` 成功读取代码与 Git 提交历史，随后 Gatekeeper 与只读 QC 各自在独立干净 Sidecar 中同样跑通真实 `podman run` 校验并产出干净分支提交，退出后宿主无任何残留容器或命名卷。
