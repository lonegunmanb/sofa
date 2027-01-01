# 分片 311b：外部 Dapr (`state.postgresql` v2) 重启恢复 E2E 与三角色部署模板

> **上位规范**：执行本分片前必须通读 [external-dapr-postgres-and-migration-design.md](./external-dapr-postgres-and-migration-design.md)（§2、§3.2、§5）。
> **所属阶段**：Stage 19（外部 Dapr + PostgreSQL 全栈端到端验收与生产部署文档收敛）
> **前置依赖**：`307`、`309`、`310`、`311a`。
> **工作量预算**：`C=3 (外部 daprd+scheduler state.postgresql v2 与 nib/sofa CLI+Server 重启恢复 E2E / 生产 statestore.yaml 与三角色最小权限部署指南 / architecture-contract 与 nib README 刷新), B=3 (真实 PostgreSQL + 外部 daprd/scheduler 进程 + nib & sofa 双端 CLI/HTTP 边界), L=0 (新增 E2E 测试、部署模板与文档更新), S=3 (未初始化启动拒止->db migrate 初始化->重跑幂等 / 重启后 Actor 与 Store 全量恢复且零本地 .db-.json-.jsonl 文件 / 缺失依赖本地 Skip 与 CI 强门禁), G=2 (跨进程外部 Dapr + 真实 PostgreSQL Tier 2 E2E 门禁) => SWU=11`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **外部 Dapr (`state.postgresql` v2) + `nib`/`sofa` 重启恢复 E2E（`tests/postgres/external_dapr_postgres_e2e_test.go`，`//go:build postgres_e2e`）**：
     - 环境变量与跳过策略：读取 `SOFA_TEST_POSTGRES_DSN`（回退 `NIB_TEST_POSTGRES_DSN`）；若 DSN 或 `daprd`/`scheduler` 二进制缺失，当 `NIB_REQUIRE_POSTGRES_E2E=1`（或 `SOFA_REQUIRE_POSTGRES_E2E=1`）时 `t.Fatal(...)`，否则 `t.Skip(...)`；
     - **完整外部 Dapr 测试夹具**：
       - 创建隔离临时 Schema（`t.Cleanup` 执行 `DROP SCHEMA ... CASCADE`），使 Dapr 表（`<schema>.dapr_actor_state` / `<schema>.dapr_actor_metadata`）与 `nib_*` 表全部落入同一临时 Schema，杜绝跨次污染；
       - 启动独立 Dapr `scheduler --mode=standalone --placement-enabled=true`；
       - 使用 `daprhost.RenderPostgresStateStoreYAML`（`Schema: tempSchema`, `AllowPlaintextConnectionString: true`）渲染 `statestore.yaml`，配合 `pubsub.yaml`（`pubsub.in-memory`），**绝不生成 `dapr-config.yaml`（无 `nameresolution.sqlite`）**；
       - 启动外部 `daprd --mode=standalone --resources-path=... --scheduler-host-address=...`（配置 `DAPR_API_TOKEN` / `APP_API_TOKEN`）；
     - **全链路端到端验证**：
       - 未初始化空 Schema 启动 `nib server --dapr-grpc-port ... --store-backend=postgres` 与分布式 `sofa server --store-backend=postgres` -> 均在启动门禁 Fail-Fast 拒绝启动；
       - 分别执行真实 CLI `nib db migrate --json` / `nib db status --json` 与 `sofa db migrate --json` / `sofa db status --json` -> 首次初始化至 `v1`，二次幂等返回 `up_to_date`；
       - 启动 `nib server` 与 `sofa server`（使用独立 `--blob-dir` + `--store-backend=postgres`），写入 Run / Decision / Schema / Event / Pin 与 Actor 状态 -> 停止并重启服务 -> 断言全部数据与 Actor 状态 100% 恢复；
       - **零本地状态文件强断言**：检查工作目录，断言**不存在**任何 `actor-state.db`、`nameresolution.db`、`nib-decisions.json`、`artifact-pins.json`、`nib-runs.json`、`nib-schemas.json`、`nib-events.jsonl`。
  2. **生产部署参考模板与三角色最小权限指南**：
     - `deploy/external-dapr-postgres/statestore.yaml`：基于 `secretKeyRef`（零明文密码）、`spec.type: state.postgresql`、`spec.version: v2`、`tablePrefix: "dapr_actor_"`、`metadataTableName: "dapr_actor_metadata"`、`actorStateStore: "true"` 的标准组件模板；
     - `deploy/external-dapr-postgres/README.md`：完整记录 **三角色最小权限模型**（`nib_migrator` 仅用于 InitContainer `nib db migrate`/`sofa db migrate`、`nib_runtime` 零 DDL 权限仅用于服务 Pod、`dapr_state` 受限 DDL/DML 仅用于外部 `daprd` `state.postgresql` 启动建表，并附 DBA 预建表替代方案与升级注意）及 Kubernetes InitContainer 示例。
  3. **文档收敛**：
     - `docs/architecture-contract.md`：补充外部 Dapr + PostgreSQL 持久化矩阵、三角色权限模型与 `db migrate` / `VerifySchema` 启动门禁契约；
     - `nib/README.md`：更新 L0 Layer Map（加入 `pgstore`、`pgmigrate`），补充 `nib db migrate|status` 与 `--store-backend=postgres` 使用说明。
- **严禁触碰的禁区**：
  - 严禁修改任何生产 Go 业务代码（除非 E2E 暴露真实 bug，否则本片仅含测试、部署模板与文档）；
  - 严禁在无 `postgres_e2e` build tag 下引入外部 Postgres / `daprd` 强依赖。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `tests/postgres/external_dapr_postgres_e2e_test.go` | `//go:build postgres_e2e` 外部 `daprd`+`scheduler` (`state.postgresql` v2) + `nib`/`sofa` CLI 与服务重启恢复及零本地文件 E2E |
| Create | `deploy/external-dapr-postgres/statestore.yaml` | 外部 Dapr `state.postgresql` v2 参考组件清单（`secretKeyRef`，零明文密码） |
| Create | `deploy/external-dapr-postgres/README.md` | InitContainer 一次性迁移与三角色最小权限 PostgreSQL 部署指南 |
| Modify | `docs/architecture-contract.md` | 补充外部 Dapr + PostgreSQL 持久化矩阵、三角色模型与迁移门禁契约 |
| Modify | `nib/README.md` | 更新 L0 Layer Map（`pgstore`/`pgmigrate`）并补充 `nib db` 与 `--store-backend=postgres` 说明 |

---

## 3. 实施要点与验收门禁

1. **编译与质量门禁**：
   - 使用 `go test -tags=postgres_e2e -run=^$ ./tests/postgres/...` 验证编译且不残留 `*.test` 二进制；
   - 有真库与 `daprd` 环境时运行 `go test -tags=postgres_e2e -race -v ./nib/pgmigrate/... ./nib/artifact/... ./nib/server/... ./tests/postgres/...`。
2. **验收命令**：
   - `go test -tags=postgres_e2e -run=^$ ./tests/postgres/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/verify-nib-standalone.go -skip-web`
   - `go run ./scripts/check-go-quality.go`
