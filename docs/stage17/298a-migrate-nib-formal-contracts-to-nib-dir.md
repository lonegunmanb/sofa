# 分片 298a：`nib` 所属形式化规约迁入 `nib/contracts/*` 与 TLA+ 证明锁对齐

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§7）与前置分片 [282-generalize-specgen-compose-off-merge-actor.md](./282-generalize-specgen-compose-off-merge-actor.md)、[289a-task-actor-readiness-and-worker-loss-tla.md](./289a-task-actor-readiness-and-worker-loss-tla.md)、[290a-task-actor-waiting-deps-tla.md](./290a-task-actor-waiting-deps-tla.md)、[290b-dependency-gate-actor-and-tla.md](./290b-dependency-gate-actor-and-tla.md)。
> **所属阶段**：Stage 17 Track D（独立拆仓总门禁第 1 片：将全部 `nib` 所属单 Actor 与集群形式化规约从 `contracts/actors/` 迁入 `nib/contracts/*`，完成 `contracts/actors/merge_registry_compose.go` 跨目录引用与 `RegistryCtrl` 导入、`.golangci.yml` 规约豁免、全量形式化/生成器测试路径同步、依赖快照更新与 `proofs.lock.json` 零语义漂移刷新）
> **前置依赖**：`282`、`289a`、`290a`、`290b`。
> **工作量预算**：`C=2 (7 组 nib 规约迁入 nib/contracts/*、merge_registry_compose 跨目录路径与类型导入及 .golangci.yml 规约豁免 / 全量 formal+specgen 测试路径更新、nib 依赖快照与 proofs.lock.json 刷新), B=1 (形式化契约路径与生成器发现边界，零运行时/状态机行为变更), L=3 (实测搬迁与改动非测试代码: task_spec(~850) + registry_spec(859) + claim_gc_spec(414) + dispatcher_registry_spec(594) + task_registry_compose(38) + task_worker_compose(76) + controller_task_compose(45) + controller_participant(8) + merge_registry_compose(138) ≈ 3,022 LOC <= 4,000), S=1 (纯路径内聚零 TLA+ 语义漂移，保证生成 .tla/.cfg/.gen.go 字节一致), G=2 (全量 sofa-spec-gen --update-lock 与 verify-tla.sh --ci 负控门禁) => SWU=9`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **将全部 7 组 `nib` 自身拥有的形式化规约从 `contracts/actors/` 迁入 `nib/contracts/<name>/` 独立一级子包，并完成 `merge_registry_compose.go` 跨目录编译对接与 `.golangci.yml` 规约规则对齐**：
     - 全部 7 组迁入（与既有 `nib/contracts/{turngate,workerstate,depgate}` 并列，原生被 `scripts/verify-tla.sh:108-120`、`scripts/verify-tla.ps1` 与 `cmd/sofa-spec-gen` `discoverNibContractDirs` 自动发现）：
       - `contracts/actors/task_spec.go` → `nib/contracts/task/task_spec.go`（`package task`，零逻辑改动，包含 `289a` 与 `290a` 增量）；
       - `contracts/actors/registry_spec.go` → `nib/contracts/registry/registry_spec.go`（`package registry`，零逻辑改动）；
       - `contracts/actors/claim_gc_spec.go` → `nib/contracts/claimgc/claim_gc_spec.go`（`package claimgc`，零逻辑改动）；
       - `contracts/actors/dispatcher_registry_spec.go` → `nib/contracts/dispatcherregistry/dispatcher_registry_spec.go`（`package dispatcherregistry`，零逻辑改动）；
       - `contracts/actors/task_registry_compose.go` → `nib/contracts/taskregistry/task_registry_compose.go`（`package taskregistry`：更新 `//sofa:compose` 相对路径为 `specs=../task/task_spec.go,../registry/registry_spec.go`，并在包内自含 `RegistryActorBindings` 绑定桩——**保留导入 `regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"` 与强类型 `*regtypes.ClaimSlotReq`/`*regtypes.ReleaseSlotReq` 签名以维持编译期 DTO 防漂移**，彻底解除对 `contracts/actors/merge_registry_compose.go` 的同包依赖）；
       - `contracts/actors/task_worker_compose.go` → `nib/contracts/taskworker/task_worker_compose.go`（`package taskworker`：更新 `specs=../task/task_spec.go,../workerstate/worker_state_spec.go`）；
       - `contracts/actors/controller_task_compose.go` + `contracts/actors/controller_participant.go` → `nib/contracts/controllertask/controller_task_compose.go` + `nib/contracts/controllertask/controller_participant.go`（`package controllertask`：更新 `specs=controller_participant.go,../task/task_spec.go`）；
     - **同步更新唯一跨仓引用的 `sofa` 集群规约 `contracts/actors/merge_registry_compose.go`**（`contracts/actors/` 仅保留 6 份 `sofa` 专属规约：`merge_spec.go`、`merge_registry_compose.go`、`merge_claim_timing_spec.go`、`operator_run_global_spec.go`、`publication_spec.go`、`run_intervention_git_spec.go`）：
       1. 仅更新 `//sofa:compose` 指令中的 `specs=` 属性为 **`specs=merge_spec.go,../../nib/contracts/registry/registry_spec.go`**，**严格保留前置分片 `282` 引入的 `pattern=owner_registry owner_outbox=merge_outbox result_op=MergeResult owner_prefix=Merge` 全部属性**（绝不覆写回落旧单行）；
       2. 新增导入 `nibregistry "github.com/lonegunmanb/sofa/nib/contracts/registry"`（`contracts/actors` 位于 `nib/` 之外，完全符合 `[NIB001]`–`[NIB003]`），并将 `ClusterInv_InFlightClaimConsistent` 与 `ClusterLive_NoLeakedClaimWhenIdle`（`L116`, `L135`）中的 `reg RegistryCtrl` 参数类型更新为 `reg nibregistry.RegistryCtrl`，保证 `go build ./...` 编译通过；
     - **扩展 `.golangci.yml` 形式化规约豁免（防止 `scripts/check-go-quality.go` 对 `./nib/...` 误杀声明式 TLA+ 规约）**：
       - 将既有 `gocritic`（`assignOp`）排除路径由 `^contracts/actors/` 扩展为 `^(contracts/actors|nib/contracts)/`（TLA+ 后端仅下降显式二元 `x = x + 1`、不支持 `x++`/`x += 1`）；
       - 新增针对 `path: ^nib/contracts/.*_spec\.go$` 的 `funlen` 与 `gocognit` 排除规则（声明式 `//sofa:rpc` 动作体受 `specgen` `[SPEC001]`–`[SPEC007]` 约束不可拆分为辅助函数）。
  2. **同步更新全部引用旧路径的形式化/生成器单测与 `nib` 依赖基线快照（12 份测试 + 1 份快照，零遗漏）**：
     - `verification/tla/` 6 份测试文件同步指向新路径：
       - `verification/tla/negative_control_issue163_test.go`（`nib/contracts/task/task_spec.go`）
       - `verification/tla/negative_control_issue164_test.go`（`nib/contracts/dispatcherregistry/dispatcher_registry_spec.go`）
       - `verification/tla/negative_control_stage13_test.go`（`nib/contracts/taskregistry/task_registry_compose.go`、`nib/contracts/controllertask/controller_task_compose.go`）
       - `verification/tla/negative_control_stage15_registry_cluster_test.go`（`nib/contracts/taskregistry/task_registry_compose.go`）
       - `verification/tla/negative_control_stage15_task_worker_test.go`（`nib/contracts/taskworker/task_worker_compose.go`）
       - `verification/tla/task_worker_incremental_test.go`（`nib/contracts/task/task_spec.go`、`nib/contracts/taskworker/task_worker_compose.go`）
     - `nib/specgen/`、`internal/specgen/` 与 `cmd/sofa-spec-gen/` 6 份测试文件同步适配：
       - `nib/specgen/formal_registry_supersede_test.go`（`nib/contracts/registry/registry_spec.go`）
       - `nib/specgen/task_worker_loss_formal_test.go`（`289a` 新增：`nib/contracts/task/task_spec.go`）
       - `nib/specgen/task_waiting_deps_formal_test.go`（`290a` 新增：`nib/contracts/task/task_spec.go`）
       - `internal/specgen/issue49_regression_test.go`（将 `renderActorModule` 改为支持仓库根相对路径，使 `merge_spec.go` 走 `contracts/actors/merge_spec.go`、`registry_spec.go` 走 `nib/contracts/registry/registry_spec.go`）
       - **`internal/specgen/gen_compose_test.go`（`L34-61` `mutateCompose`）**：因为 `merge_registry_compose.go` 的 `specs=` 变为含相对路径的 `../../nib/contracts/registry/registry_spec.go`，在将各参与者文件平铺拷贝至临时目录 `dir` 时，同步将临时 `compose.go` 中的每条跨目录 `rawSpec` 重写为 `filepath.Base(rawSpec)`（或按相对目录结构镜像落盘），保证 `TestGenerateComposeFailsClosedOnDriftedDeclaration` 全部 8 个子用例继续通过；
       - `cmd/sofa-spec-gen/main_test.go`（`TestCommittedRegistryActorResolvesToNibPackage` 指向 `nib/contracts/registry/registry_spec.go`）
     - 运行 `go test ./tests/arch -run TestNibDependencyGraphSnapshot -update` 同步更新 `tests/arch/testdata/nib_dependency_snapshot.json`，登记 7 个新 `nib/contracts/*` 子包且验证全部 0 违规外部耦合目标。
  3. **零语义漂移生成验证与全量 TLC 锁刷新**：
     - 确认运行 `sofa-spec-gen` 后，`nib/actor/gen/{task,registry}/*.gen.go` 与所有 `verification/tla/generated/*.{tla,cfg}` 的模型语义零变更（零状态数回归、零手改生成物）；
     - 先执行 `SOFA_TLC_MAX_HEAP=1536m SOFA_TLC_WORKERS=2 GOMEMLIMIT=3GiB go run ./cmd/sofa-spec-gen --verify --tla-out verification/tla/generated --update-lock --force` 刷新 `verification/tla/generated/proofs.lock.json` 中全部 `source_specs` 路径记录（避免 `verify-tla.sh --force` 触发无谓的 `Publication` 双跑），再执行 `SOFA_TLC_MAX_HEAP=1536m SOFA_TLC_WORKERS=2 GOMEMLIMIT=3GiB bash scripts/verify-tla.sh --ci` 闭环验证全部锁校验与 `//go:build formal` 负控全绿。
- **严禁触碰的禁区**：
  - 严禁修改任何规约的状态机逻辑、不变量、活性属性或 `//tla:bound` 上界，严禁丢弃 `merge_registry_compose.go` 中前置分片 `282` 的 `pattern=owner_registry` 等属性；
  - 严禁手改 `*.gen.go`、`verification/tla/generated/*.{tla,cfg}` 或 `proofs.lock.json`；
  - 严禁将 `sofa` 专属的 6 份规约（`merge_*`/`operator_run_global`/`publication`/`run_intervention_git`）迁入 `nib/contracts/`；
  - 严禁在本片编写四类负载全栈 E2E 或独立拆仓脚本（由紧邻最终验收片 `298b` 独立完成）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Move | `contracts/actors/task_spec.go` → `nib/contracts/task/task_spec.go` | 改 `package task`，零模型逻辑变动 |
| Move | `contracts/actors/registry_spec.go` → `nib/contracts/registry/registry_spec.go` | 改 `package registry`，零模型逻辑变动 |
| Move | `contracts/actors/claim_gc_spec.go` → `nib/contracts/claimgc/claim_gc_spec.go` | 改 `package claimgc`，零模型逻辑变动 |
| Move | `contracts/actors/dispatcher_registry_spec.go` → `nib/contracts/dispatcherregistry/dispatcher_registry_spec.go` | 改 `package dispatcherregistry`，零模型逻辑变动 |
| Move | `contracts/actors/task_registry_compose.go` → `nib/contracts/taskregistry/task_registry_compose.go` | 改 `package taskregistry`、更新 `specs=../task/task_spec.go,../registry/registry_spec.go` 并自含强类型 `RegistryActorBindings` |
| Move | `contracts/actors/task_worker_compose.go` → `nib/contracts/taskworker/task_worker_compose.go` | 改 `package taskworker` 并更新 `specs=../task/task_spec.go,../workerstate/worker_state_spec.go` |
| Move | `contracts/actors/controller_task_compose.go` → `nib/contracts/controllertask/controller_task_compose.go` | 改 `package controllertask` 并更新 `specs=controller_participant.go,../task/task_spec.go` |
| Move | `contracts/actors/controller_participant.go` → `nib/contracts/controllertask/controller_participant.go` | 改 `package controllertask`，零逻辑变动 |
| Modify | `contracts/actors/merge_registry_compose.go` | 仅更新 `specs=` 至 `../../nib/contracts/registry/registry_spec.go`（保留 `282` 属性）；导入 `nibregistry` 并将 `reg RegistryCtrl` 改为 `reg nibregistry.RegistryCtrl` |
| Modify | `.golangci.yml` | 将 `assignOp` 排除扩至 `^(contracts/actors|nib/contracts)/`，新增 `^nib/contracts/.*_spec\.go$` 的 `funlen`/`gocognit` 排除 |
| Modify | `verification/tla/negative_control_issue163_test.go` | 更新 `task_spec.go` 路径至 `nib/contracts/task/task_spec.go` |
| Modify | `verification/tla/negative_control_issue164_test.go` | 更新 `dispatcher_registry_spec.go` 路径至 `nib/contracts/dispatcherregistry/dispatcher_registry_spec.go` |
| Modify | `verification/tla/negative_control_stage13_test.go` | 更新 `task_registry_compose.go` 与 `controller_task_compose.go` 至 `nib/contracts/*` |
| Modify | `verification/tla/negative_control_stage15_registry_cluster_test.go` | 更新 `task_registry_compose.go` 至 `nib/contracts/taskregistry/task_registry_compose.go` |
| Modify | `verification/tla/negative_control_stage15_task_worker_test.go` | 更新 `task_worker_compose.go` 至 `nib/contracts/taskworker/task_worker_compose.go` |
| Modify | `verification/tla/task_worker_incremental_test.go` | 更新 `task_spec.go` 与 `task_worker_compose.go` 至 `nib/contracts/*` |
| Modify | `nib/specgen/formal_registry_supersede_test.go` | 更新 `registry_spec.go` 至 `nib/contracts/registry/registry_spec.go` |
| Modify | `nib/specgen/task_worker_loss_formal_test.go` | 更新 `task_spec.go` 至 `nib/contracts/task/task_spec.go` |
| Modify | `nib/specgen/task_waiting_deps_formal_test.go` | 更新 `task_spec.go` 至 `nib/contracts/task/task_spec.go` |
| Modify | `internal/specgen/issue49_regression_test.go` | `renderActorModule` 改为接受仓库根相对路径并指向 `nib/contracts/registry/registry_spec.go` |
| Modify | `internal/specgen/gen_compose_test.go` | `L34-61` `mutateCompose` 重写临时 `compose.go` 中的跨目录 `specs=` 路径至 `filepath.Base`（或镜像相对目录） |
| Modify | `cmd/sofa-spec-gen/main_test.go` | `TestCommittedRegistryActorResolvesToNibPackage` 指向 `nib/contracts/registry/registry_spec.go` |
| Modify | `tests/arch/testdata/nib_dependency_snapshot.json` | 经 `go test ./tests/arch -run TestNibDependencyGraphSnapshot -update` 同步新增 7 个 `nib/contracts/*` 子包 |
| Modify | `verification/tla/generated/proofs.lock.json` | 由 `sofa-spec-gen --verify --update-lock --force` 刷新 `source_specs` 路径 |

---

## 3. 实施要点与验收门禁

1. **零语义漂移与物理拆仓自包含铁律**：迁移后的 7 个 `nib/contracts/*` 包仅允许导入标准库与 `github.com/lonegunmanb/sofa/nib/...`，严禁任何反向导入 `contracts/actors` 或 `internal/`；`contracts/actors/merge_registry_compose.go` 必须完整保留 `282` 的 `pattern=owner_registry` 属性并编译通过；迁移前后 `verification/tla/generated/*.{tla,cfg}` 与 `nib/actor/gen/*/*.gen.go` 语义完全一致，`proofs.lock.json` 不得出现非预期状态数回归。
2. **验收命令**：
   - `go run ./cmd/nibboundary ./nib/...`
   - `go test -race ./contracts/... ./nib/contracts/... ./nib/specgen/... ./internal/specgen/... ./cmd/sofa-spec-gen/... ./verification/tla/... ./tests/arch/...`
   - `SOFA_TLC_MAX_HEAP=1536m SOFA_TLC_WORKERS=2 GOMEMLIMIT=3GiB go run ./cmd/sofa-spec-gen --verify --tla-out verification/tla/generated --update-lock --force`
   - `SOFA_TLC_MAX_HEAP=1536m SOFA_TLC_WORKERS=2 GOMEMLIMIT=3GiB bash scripts/verify-tla.sh --ci`
   - `go run ./scripts/check-go-quality.go`
