# 分片 310：`sofa server` 外部 Dapr 分布式模式 PostgreSQL `PinStore` 接线与启动门禁

> **上位规范**：执行本分片前必须通读 [external-dapr-postgres-and-migration-design.md](./external-dapr-postgres-and-migration-design.md)（§2、§3.3、§3.4）。
> **所属阶段**：Stage 19（`sofa server` 分布式外部 Dapr 模式的 PostgreSQL 接线）
> **前置依赖**：`306b`、`308a`。
> **工作量预算**：`C=3 (独立 server_postgres.go 标志/环境解析与前置校验 / 分布式 PinStore 切 Postgres 与启动 VerifySchema 门禁 / LIFO 停机清理与 Tier 1 测试钩子), B=2 (internal/cli 分布式配置 + nib/pgstore & nib/pgmigrate & nib/artifact 边界), L=3 (3010 LOC internal/cli/server_cmd.go 最小化挂钩接入), S=3 (--dev 冲突-非法后端-缺 DSN 确定性 usageError / 全部 VerifySchema 哨兵前置阻断 / 部分启动失败与正常停机 LIFO 关闭池且排在 stopBlobGC 之后), G=0 => SWU=11`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **新建 `internal/cli/server_postgres.go` 隔离分布式 Postgres 解析、启动门禁与测试钩子（避免继续膨胀 3010 行的 `server_cmd.go`）**：
     - 扩展 `sofa server` CLI 参数：
       - `--postgres-dsn`（Cobra 默认值严格为 `""`，通过 `lookupEnvFunc(opts)` 读取 `SOFA_POSTGRES_DSN` -> `NIB_POSTGRES_DSN`，严禁裸 `os.Getenv`）；
       - `--postgres-schema`（默认 `""`，通过 `lookupEnvFunc(opts)` 读取 `SOFA_POSTGRES_SCHEMA` -> `NIB_POSTGRES_SCHEMA` -> `"public"`）；
       - `--store-backend`（`file` | `postgres`，默认 `"file"`；归一化 `strings.ToLower(strings.TrimSpace(...))`，拒绝 `dapr` 及任何未知值并返回 `*usageError` 退出码 `2`）。
     - **前置校验（在 `resolveServerStartup` 内执行，不触发 GPU 探测、Dapr 拨号或建连）**：
       - `--dev` 与 `--store-backend=postgres` 同时传入 -> `*usageError`（退出码 `2`）；
       - `--store-backend=postgres` 但 DSN 为空、`pgstore.ValidateDSN` 失败或 `pgstore.ValidateSchemaName` 失败 -> `*usageError`（退出码 `2`，错误经 `pgstore.RedactDSN` 脱敏）；
       - `--dev` 或 `--store-backend=file` 模式下，即使环境中存在 `SOFA_POSTGRES_DSN` / `NIB_POSTGRES_DSN`，必须完全忽略并 100% 保持既有行为。
  2. **分布式环境真实接线（`prepareDistributedEnvironment` & `runDistributedServer`）**：
     - **精确作用域**（与现有 `internal/cli/server_cmd.go` 架构严格对齐）：分布式 `sofa server` **不实例化 `nibserver.Server`**，其唯一本地持久化 Store 为 `env.pinStore`（供 `RunActor` 的 `artifactPinner`、`startControlPlaneBlobGC` 以及未传 `--nib-endpoint` 时内嵌的 `TaskActor` 通过 `nibTaskPinAdapter` 共享）；工作面的 `DecisionStore`/`RunStore`/`SchemaStore`/`EventJournalStore` 由外部 `nib server`（分片 `309`）独立管理。
     - 当 `--store-backend=postgres` 时：
       - `prepareDistributedEnvironment` 先打开 `BlobStore`，再打开共享 `*pgxpool.Pool` 并执行只读 `pgmigrate.VerifySchema(ctx, pool, cfg.PostgresSchema)`；任何失败（`ErrSchemaNotInitialized` / `ErrSchemaOutdated` / `ErrSchemaTooNew` / `ErrChecksumMismatch` / `ErrSchemaCorrupted`）均立即关闭池并返回引导运行 `sofa db migrate` 的脱敏错误；
       - 通过 `artifact.NewPostgresPinStore(pool, schema)` 构造 `env.pinStore`（即使设置了 `cfg.StateDir` 也绝不创建 `artifact-pins.json`）；
       - 在 `distributedEnvironment` 上挂载幂等 `Close()`（`sync.Once` 依次关闭 `pinStore` 与 `pool`），在 `runDistributedServer` 中**紧跟 `prepareDistributedEnvironment` 之后、`defer stopBlobGC()` 之前**注册 `defer env.Close()`，保证正常停机与全部 5 条部分启动失败路径均按 LIFO 顺序执行：`shutdownDistributedServer` -> `stopBlobGC()` -> `daprClient.Close()` -> `env.Close()`（`pool.Close()` 精确调用一次）。
     - 提供包内可注入测试钩子（与既有 `runDevServerFn` / `runDistributedServerFn` 风格一致，如 `openDistributedPostgresFn`），支持 Tier 1 `-race` 观测 `VerifySchema` 拦阻与 `closePool` 精确计数。
- **严禁触碰的禁区**：
  - 严禁在 `sofa server` 启动时自动执行 DDL 或 `Migrate`；
  - 严禁在分布式 `sofa server` 中凭空引入 `nibserver.Server` 或修改 `nib/` 内部代码。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `internal/cli/server_postgres.go` | 实现 `ResolveServerPostgresConfig`、`openDistributedPostgres`、`VerifySchema` 门禁、LIFO 清理回调与 Tier 1 测试钩子 |
| Modify | `internal/cli/server_cmd.go` | 最小化挂钩：绑定 3 个标志、在 `resolveServerStartup` 校验、在 `prepareDistributedEnvironment` 接入并在 `runDistributedServer` 注册 `defer env.Close()` |
| Create | `internal/cli/server_cmd_postgres_test.go` | 覆盖 `--dev` 冲突、未知后端、缺 DSN、环境残留无副作用、`VerifySchema` 全部哨兵阻断、部分启动失败与正常停机 `closePool` 恰好调用一次、不生成 `artifact-pins.json` 与 DSN 脱敏单测 |

---

## 3. 实施要点与验收门禁

1. **核心测试覆盖**：
   - 验证 `sofa server --dev --store-backend=postgres` 与 `--store-backend=dapr` 返回退出码 `2`；
   - 验证 `VerifySchema` 返回 `ErrSchemaNotInitialized` / `ErrSchemaOutdated` / `ErrSchemaTooNew` / `ErrChecksumMismatch` 时不启动公开监听，报错引导 `sofa db migrate` 且不含明文密码；
   - 验证在 `connectExternalDaprClient` 失败（部分启动失败）与正常取消退出两种路径下，`closePool` 均被调用恰好一次。
2. **验收命令**：
   - `go test -race ./internal/cli/...`
   - `go run ./scripts/check-go-quality.go`
