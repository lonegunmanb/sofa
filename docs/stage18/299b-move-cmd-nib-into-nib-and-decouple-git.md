# 分片 299b：将 `cmd/nib` 迁入 `nib/cmd/nib` 并彻底解耦 `pkg/hosthelper/git`

> **上位规范**：执行本分片前必须通读 [nib-extraction-readiness-and-versioned-plugins-design.md](./nib-extraction-readiness-and-versioned-plugins-design.md)（§2）。
> **所属阶段**：Stage 18 Track A（`cmd/nib` 归位与 Git 解耦第 2 片）
> **前置依赖**：`299a`。
> **工作量预算**：`C=2 (cmd/nib 整体迁入 nib/cmd/nib + 全部路径与测试引用切换 / --host-helper-plugin 与 NIB_WORKER_* 接线移除 Git 硬编码), B=2 (nib worker CLI 边界 + sofa 双模集成边界), L=3 (cmd/nib 非测试 2306 LOC 机械迁移与 worker_cmd 接线), S=2 (环境变量 compat 切换 + 相对路径深度与自测同步), G=2 (双模集成 + nibboundary + TestStage17NibPurity 全绿) => SWU=11`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **将 `cmd/nib` 整体迁入 `nib/cmd/nib`（并保持全仓库 100% 绿灯）**：
     - 迁移原 `cmd/nib/` 下全部源码与测试文件到 `nib/cmd/nib/`，删除旧 `cmd/nib/` 目录（检查并修正因目录深度从 2 变为 3 导致的测试相对路径）；
     - 同步更新仓库中所有编译或引用 `./cmd/nib` 的位置：
       - `scripts/check-go-quality.go`（deadcode 目标 `./cmd/nib` → `./nib/cmd/nib`）与 `scripts/deadcode-allowlist.txt`（头部注释）；
       - `nib/server/blob_grant_test.go`（`buildNibCLIForGrantTest` 改为动态定位 `./nib/cmd/nib` 或 standalone `./cmd/nib`，避免在 `300` 之前破坏 `nib/server` 测试）；
       - `nib/examples/checkpoint_failover/failover_e2e_test.go`（动态定位 `./nib/cmd/nib` 或 `./cmd/nib`）；
       - `tests/integration/sofa_dual_mode_test.go`；
       - `scripts/verify-nib-standalone.go`（移除 `sofaParentMarkers` 中的 `cmd/nib` 判据，并同步更新同文件 `selfTestStandaloneParentIsolation` 自测）。
  2. **彻底移除 `nib/cmd/nib/worker_cmd.go` 对 `pkg/hosthelper/git` 的依赖并满足 `TestStage17NibPurity`**：
     - 删除 `githosthelper "github.com/lonegunmanb/sofa/pkg/hosthelper/git"` 导入与默认硬编码注册，`nib worker` 默认 `HostHelpers` 为空（零内置 Git）；
     - 新增 `--host-helper-plugin <name>=<binary>`（可重复，使用 `299a` 固定 `<binary> host-helper <name>` 约定，无需易碎分隔符；对应逗号分隔环境变量 `NIB_WORKER_HOST_HELPER_PLUGINS`）；默认仅授予最小权限 `model.SecretScopeHostHelper`（另提供显式 `--host-helper-legacy-git-scope` 开关仅在 `sofa` 旧任务需要 `SecretScopeGitCredHelper` 时按需开启）；
     - 将 `envWorkerTaints` 与 `envWorkerExecutorPlugins` 主名均切为 `NIB_WORKER_TAINTS` / `NIB_WORKER_EXECUTOR_PLUGINS`（保留 `SOFA_WORKER_TAINTS` / `SOFA_WORKER_EXECUTOR_PLUGINS` 兼容回退并加 `// compat:` 注释），同时中立化两条 flag help 文案，确保迁入 `nib/` 后 `TestStage17NibPurity` 直接全绿。
  3. **更新双模集成测试**：
     - 在 `tests/integration/sofa_dual_mode_test.go` 中启动 `nib worker` 时传入 `--host-helper-plugin git-credential=<sofa-executor>`（及必要 scope 开关），验证零 Git 代码的通用 `nib worker` 仍可驱动 `sofa-executor` 完成仓库拉取与推送。
- **严禁触碰的禁区**：
  - 严禁修改 `internal/cli/worker_cmd.go`（`sofa worker` 嵌入式模式仍由 `sofa` 自行注册 `githosthelper.New()`）；
  - 严禁在 `nib/cmd/nib` 中保留任何 `sofa/pkg/...` 或 `sofa/internal/...` import；
  - 严禁本片删除 `verify-nib-standalone.go` 的 `monorepoOnlyTests`（留给 `300`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Move/Modify | `cmd/nib/main.go` → `nib/cmd/nib/main.go` | 迁移主入口 |
| Move/Modify | `cmd/nib/flags.go` → `nib/cmd/nib/flags.go` | 迁移公共标志 |
| Move/Modify | `cmd/nib/blob_gc.go` → `nib/cmd/nib/blob_gc.go` | 迁移 Blob GC 命令（含 `blob_gc_safety_test.go`） |
| Move/Modify | `cmd/nib/harness_verify_cmd.go` → `nib/cmd/nib/harness_verify_cmd.go` | 迁移 harness verify 命令（含 `harness_verify_cmd_test.go`） |
| Move/Modify | `cmd/nib/server_cmd.go` → `nib/cmd/nib/server_cmd.go` | 迁移 server 命令（含 `server_cmd_*_test.go`、`server_gc_test.go`） |
| Move/Modify | `cmd/nib/signals.go` → `nib/cmd/nib/signals.go` | 迁移信号处理 |
| Move/Modify | `cmd/nib/supervision.go` → `nib/cmd/nib/supervision.go` | 迁移监督循环（含 `supervision*_test.go`） |
| Move/Modify | `cmd/nib/wait_cmd.go` → `nib/cmd/nib/wait_cmd.go` | 迁移 wait 命令（含 `wait_cmd_test.go`） |
| Move/Modify | `cmd/nib/worker_cmd.go` → `nib/cmd/nib/worker_cmd.go` | 移除 `pkg/hosthelper/git`；新增 `--host-helper-plugin`；切 `NIB_WORKER_{TAINTS,EXECUTOR_PLUGINS}` 并中立化 help 文案 |
| Move/Modify | `cmd/nib/worker_cmd_test.go` → `nib/cmd/nib/worker_cmd_test.go` | 更新 HostHelper 与 env 测试（含 `worker_cmd_{blob,schema}_test.go`、`worker_signal_test.go`） |
| Modify | `nib/server/blob_grant_test.go` | `buildNibCLIForGrantTest` 动态兼容 `./nib/cmd/nib` 与 standalone `./cmd/nib` |
| Modify | `nib/examples/checkpoint_failover/failover_e2e_test.go` | 动态定位并编译 `./nib/cmd/nib`（兼容 standalone `./cmd/nib`） |
| Modify | `tests/integration/sofa_dual_mode_test.go` | 编译 `./nib/cmd/nib` 并通过 `--host-helper-plugin` 注入 `git-credential` |
| Modify | `scripts/check-go-quality.go` | deadcode 目标 `./cmd/nib` → `./nib/cmd/nib` |
| Modify | `scripts/deadcode-allowlist.txt` | 更新头部 `./cmd/nib` 注释 |
| Modify | `scripts/verify-nib-standalone.go` | 更新 `sofaParentMarkers` 与 `selfTestStandaloneParentIsolation` |

---

## 3. 实施要点与验收门禁

1. **零破坏切片铁律**：本片完成后，`nib/server`、`tests/arch`、`tests/integration` 与 `scripts/verify-nib-standalone.go -self-test` 必须全部立即可通过。
2. **验收命令**：
   - `go run ./cmd/nibboundary ./nib/...`
   - `go test -race ./nib/cmd/nib/... ./nib/server/... ./nib/examples/checkpoint_failover/...`
   - `go test -race ./tests/integration/... -run TestSofaDualMode`
   - `go test -race ./tests/arch/...`
   - `go run ./scripts/verify-nib-standalone.go -self-test`
   - `go run ./scripts/check-go-quality.go`
