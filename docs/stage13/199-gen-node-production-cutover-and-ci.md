# 分片 199：`internal/actor/gen/node` 全链路生产硬接线切换与 CI 差量门禁对齐

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [node-actor-formal-verification-design.md](./node-actor-formal-verification-design.md)。
> **参考样例**：直接对照 [129c-gen-merge-actor-cutover-and-lease-leak-fix.md](../stage9/129c-gen-merge-actor-cutover-and-lease-leak-fix.md) 与 [129d-gen-registry-actor-cutover-and-process-cleanup.md](../stage9/129d-gen-registry-actor-cutover-and-process-cleanup.md)。
> **前置依赖**：`197`、`198`。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 将全仓 **全部 4 处跨包宿主**中的 `NodeActor` 工厂统一硬接线切换至 `gennode.NewNodeActor(gennode.Options{...})`；
  2. 更新 `.github/workflows/formal-actor-specs.yml`，将 `internal/actor/node/**`、`--spec contracts/actors/node_spec.go` 与 `--compose contracts/actors/node_registry_compose.go` 纳入 PR / `main` 智能差量 TLC 门禁；
  3. 更新 `AGENTS.md` 中 Stage 13 蓝图索引记录，完成全仓 `-race` 测试、`hookspurity`、`check-go-quality` 与全模型 `--check-lock` 终验。
- **严禁触碰的禁区**：
  - **严禁删除或破坏**老包 `internal/actor/node` 源码及其自身单测（`internal/actor/node/node_test.go`、`branch_local_fence_test.go`、`node_integration_test.go` 等继续测老包，老包 DTO 继续作为全仓共享协议锚点）；
  - **严禁修改** `RunActor`、`MergeActor`、`ProcessRegistryActor`、`OperatorActor`、`ConfigActor`、`MCPEventJournalActor` 或 `web/**` 的任何业务逻辑。

---

## 2. 保姆级硬接线切换清单（精确到文件与行号，逐个核对）

| 序号 | 目标文件 | 现状位置（`main` 分支） | 修改操作 |
| :---: | :--- | :--- | :--- |
| **1** | `internal/cli/server_cmd.go` | `L967`（`registerControlPlaneActors`） | 新增 import `gennode "github.com/lonegunmanb/sofa/internal/actor/gen/node"`，将 `node.NewNodeActor(node.Options{...})` 替换为 `gennode.NewNodeActor(gennode.Options{...})` |
| **2** | `internal/server/server_integration_test.go` | `L363`、`L1165` | 同上，切至 `gennode.NewNodeActor(gennode.Options{...})` |
| **3** | `internal/actor/run/run_integration_test.go` | `L408`、`L1007` | 同上，切至 `gennode.NewNodeActor(gennode.Options{...})` |
| **4** | `internal/actor/run/real_node_wakeup_test.go` | `L99`、`L462`、`L536` | 同上，切至 `gennode.NewNodeActor(gennode.Options{...})` |

> **核对防漏命令**：改完后执行以下 PowerShell 命令，确认除老包自身 `internal/actor/node/` 目录外，全仓**零残留**跨包调用 `node.NewNodeActor`：
> ```powershell
> Get-ChildItem -Path internal,cmd -Recurse -Filter "*.go" |
>   Where-Object { $_.FullName -notmatch "\\internal\\actor\\node\\" } |
>   Select-String -Pattern "node\.NewNodeActor"
> ```
> 预期输出：**空**（仅允许 `gennode.NewNodeActor`）。

---

## 3. `.github/workflows/formal-actor-specs.yml` 精确改动

1. 在 `on.push.paths` 与 `on.pull_request.paths` 中补充：
   ```yaml
   - 'internal/actor/node/**'
   ```
2. 在 `Verify affected models` 步骤的 `go run ./cmd/sofa-spec-gen` 命令中补充：
   ```yaml
   --spec contracts/actors/node_spec.go
   --compose contracts/actors/node_registry_compose.go
   ```
3. 确认 `Formal negative controls` 步骤运行 `go test -tags formal ./internal/specgen/... -run TestFormal -count=1 -v` 会自动涵盖 `TestFormalNode*` 与 `TestFormalNodeRegistryCluster*`。

---

## 4. 精确修改文件清单

| 操作 | 相对路径 | 职责说明 |
| :---: | :--- | :--- |
| Modify | `internal/cli/server_cmd.go`<br/>`internal/server/server_integration_test.go`<br/>`internal/actor/run/run_integration_test.go`<br/>`internal/actor/run/real_node_wakeup_test.go` | 全仓 4 处跨包宿主硬接线切至 `internal/actor/gen/node` |
| Modify | `.github/workflows/formal-actor-specs.yml` | 纳入 `Node` 与 `NodeRegistryCluster` 差量 TLC CI 门禁 |
| Modify | `AGENTS.md` | 登记 Stage 13（`193`–`199`）蓝图索引 |

---

## 5. 最终验收命令（全部绿灯方可完成 Stage 13）

```powershell
# 1. 领域纯净性门禁
go run ./cmd/hookspurity ./internal/actor/...

# 2. 全模型账本一致性与差量验证
go run ./cmd/sofa-spec-gen `
  --spec contracts/actors/merge_spec.go `
  --spec contracts/actors/registry_spec.go `
  --spec contracts/actors/node_spec.go `
  --compose contracts/actors/merge_registry_compose.go `
  --compose contracts/actors/node_registry_compose.go `
  --tla-out verification/tla/generated `
  --check-lock

# 3. 跨包集成测试与新老包全量竞态测试
go test -race -count=1 ./internal/actor/gen/node/... ./internal/actor/node/... ./internal/actor/run/... ./internal/server/... ./internal/cli/...

# 4. Formal 正负控全套验证
go test -tags formal -count=1 ./internal/specgen/... ./internal/actor/gen/node/... -run TestFormal -v

# 5. 全仓静态质量检查
go run scripts/check-go-quality.go
```
