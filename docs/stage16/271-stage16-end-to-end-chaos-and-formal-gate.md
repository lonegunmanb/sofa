# 分片 271：Stage 16 端到端混沌验收与形式化总门禁

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [worker-graceful-shutdown-and-evacuation-design.md](./worker-graceful-shutdown-and-evacuation-design.md)（尤其是 §4、§5）。
> **所属阶段**：Phase 1（核心协议与形式化验证收官）
> **前置依赖**：`270`。
> **工作量预算**：`C=2, B=2, L=0 (纯测试与门禁验收), S=3, G=2 => SWU=9`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 编写端到端真实接线混沌测试（覆盖多机热迁移、单机重启排队续跑、`nib server` 中途重启无状态恢复、二次信号强退、排空中途 `SIGKILL` 崩溃兜底、嵌入式与分布式 #149/#150 隔离），验证 Phase 1 全部协议闭环与零竞态。
  2. 校验 `TaskWorkerCluster` 组合 TLA+ 模型（`nib/specgen/testdata/task_worker/`）对 `Draining` 排空迁移路径的覆盖并运行全套 Stage 16 形式化与工程质量总门禁。
  3. 同步更新 `tests/arch/testdata/nib_dependency_snapshot.json`（如有新增依赖边）与 `AGENTS.md` 中的 Stage 16 进度记录。
- **严禁触碰的禁区**：
  - 严禁为了绕过失败而放宽不变量、删除负向反例测试或给 `verify-tla.sh` 加 `--force`；
  - 严禁跳过 `-race` 检测；
  - 严禁在本片顺带做 Phase 2（`272`）的 UI/事件改动。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/server/stage16_evacuation_chaos_test.go` | 真实接线多机/单机/无状态重启/二次强退/中途崩溃/PubSub 乱序与重复投递混沌集成测试 |
| Create | `tests/integration/stage16_worker_shutdown_migration_test.go` | 跨 `sofa` 控制面（`OperatorActor` + `RunActor`）与 `nib` 工作面的端到端迁移与 #149/#150 隔离验收测试 |
| Modify | `nib/specgen/testdata/task_worker/worker_spec.go`、`nib/specgen/gen_compose_task_worker_formal_test.go` | 补充 `TaskWorkerCluster` 排空态组合验证路径与负向反例（确保 `<= 200k` 状态红线） |
| Update | `verification/tla/generated/proofs.lock.json`、`tests/arch/testdata/nib_dependency_snapshot.json` | 校验并锁定全部 Stage 16 TLA+ 指纹与依赖快照 |

---

## 3. 验收总门禁命令（必须全部通过）

- `go run ./cmd/hookspurity ./internal/actor/... ./nib/...`
- `go run ./cmd/nibboundary ./nib/...`
- `./scripts/verify-tla.ps1`（默认 `--check-lock`）
- `go test -tags=formal ./nib/specgen -run "TestFormalRegistryShutdown|TestFormalWorkerDraining|TestFormalTaskWorkerCluster"`
- `go test -race ./nib/daprhost/... ./cmd/nib/... ./nib/worker/... ./nib/actor/registry/... ./nib/actor/task/... ./nib/actor/gen/... ./nib/server/... ./internal/actor/run/... ./internal/server/... ./internal/cli/...`
- `go test -race ./tests/integration -run TestStage16`
- `go test ./tests/arch/...`
- `go run ./scripts/check-go-quality.go`
