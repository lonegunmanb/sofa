# 分片 214b：`sofa server` 双运行模式装配（`--dev` 内嵌与 `--nib-endpoint` 外置）与双模式 E2E

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 G（`sofa` 双模式全面接入：内嵌 `--dev` 与外置 `--nib-endpoint`）
> **前置依赖**：`210`、`214a`。
> **工作量预算**：`C=2, B=3, L=3 (≈1.7k LOC), S=1, G=2 => SWU=11`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  改造 `internal/cli/server_cmd.go` 服务装配入口，严格落实设计文档 3.3 节与铁律 10 的双运行模式，并用真实 Run 端到端集成测试闭环验收：
  1. **双模式装配（`internal/cli/server_cmd.go`）**：
     - **单机 `--dev` 内嵌共置模式（未传 `--nib-endpoint`）**：保持 `sofa server --dev` 单命令零配置红线；同进程挂载 `sofa` 控制面 Actor、内嵌 `nib` Actor（`TaskActor`、`ProcessRegistryActor`）与共置 `nib/worker`（以 `BuiltinExecutor` 注册 `sofa.worker.v1` 与 `sofa.merge.v1`），且进程内 `RunActor`/`MergeActor`/`internal/server` 100% 经 `nib/client` 访问内嵌 `nib/server`；
     - **外置集群 `--nib-endpoint <url>` 模式**：`sofa server` **严禁**启动本地 `TaskActor`、`ProcessRegistryActor` 与本地 Worker，仅作为纯控制面通过 `nib/client` 连接外置 `nib server`，由外置 `nib worker` 经 `ProcessExecutor`（`209`）拉起 `cmd/sofa-executor` 执行任务；
  2. **双模式真实 Run 端到端集成测试**：新建 `tests/integration/sofa_dual_mode_test.go`，验证内嵌 `--dev` 与外置 `--nib-endpoint`（独立 `nib server` + `nib worker` + `sofa-executor` + `sofa server --nib-endpoint`）均能完整跑通真实 `sofa` Run（计划提交 → 节点执行 → 检查点/产物发布 → `SUCCEEDED`）。
- **严禁触碰的禁区**：
  - 严禁破坏 `sofa server --dev` 单命令零配置启动体验；
  - 严禁在 `--nib-endpoint` 模式下偷偷启动本地 `TaskActor`/`ProcessRegistryActor` 或本地 Worker；
  - 严禁在本片顺手删除 `sofa/internal/legacy/...`（留待阶段 H `215a`–`215c`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/cli/server_cmd.go` | 新增 `--nib-endpoint` 标志，实现内嵌 `--dev`（共置 `nib` + `BuiltinExecutor`）与外置 `--nib-endpoint`（纯控制面）双模式装配 |
| Modify | `internal/cli/server_cmd_test.go` | 单元测试断言 `--nib-endpoint` 模式下 0 个本地 `TaskActor`/`ProcessRegistryActor`/Worker 实例 |
| Create | `tests/integration/sofa_dual_mode_test.go` | 内嵌 `--dev` 与外置 `--nib-endpoint` 双模式真实 Run 端到端集成测试 |

---

## 3. 核心契约与验收标准

1. `sofa server --dev` 单命令零配置启动并跑通真实 `sofa` Run；链路日志/埋点证实全程经 `nib/client` 调用。
2. `sofa server --nib-endpoint http://...` 进程内 0 个本地 `TaskActor`/`ProcessRegistryActor`/Worker，完整驱动外置 `nib server` + `nib worker` + `sofa-executor` 跑通真实 `sofa` Run。
3. 门禁验收：`go test ./internal/cli/... -run TestServer`、`go test ./tests/integration/... -run TestSofaDualMode` 与 `go run scripts/check-go-quality.go` 全绿。
