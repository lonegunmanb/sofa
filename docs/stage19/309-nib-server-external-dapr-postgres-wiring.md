# 分片 309：`nib server` 外部 Dapr 模式 PostgreSQL 接线与启动 Schema 版本门禁

> **上位规范**：执行本分片前必须通读 [external-dapr-postgres-and-migration-design.md](./external-dapr-postgres-and-migration-design.md)（§2、§3.3、§3.4）。
> **所属阶段**：Stage 19（`nib server` 外部 Dapr 模式全量 Postgres 后端装配）
> **前置依赖**：`306b`、`308a`、`308b`、`308c`。
> **工作量预算**：`C=3 (CLI 标志与确定性优先级矩阵 / 共享 pgxpool 装配与前置只读 VerifySchema 门禁 / 无本地状态目录 needsStateDir 与全链路资源清理), B=2 (nib server CLI flags + 5 个 Postgres Store 与 pgmigrate.VerifySchema 边界), L=1 (≈608 LOC server_cmd.go + 221 LOC flags.go), S=4 (任意 postgres 后端缺失 DSN 或误用于托管模式即 Fail-Fast / 未初始化-过旧-过新-篡改在建连 Dapr 前阻断 / 启动失败与优雅停机按 LIFO 关闭 BlobGC-Server-额外 Store-Dapr-pgxpool / 无本地目录外部 Dapr 零文件验证), G=0 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **新增 `nib/cmd/nib/server_postgres.go` 隔离 Postgres 配置解析、门禁与 Store 工厂**：
     - 扩展 `nib server` CLI 参数（`--postgres-dsn` Cobra 默认值严格为 `""`，运行期解析 `NIB_POSTGRES_DSN` 防 `--help` 泄漏；`--postgres-schema` 默认 `""` 运行期解析 `NIB_POSTGRES_SCHEMA` -> `"public"`；`--store-backend` 默认 `""` 支持 `file|dapr|postgres`；`--decision-store-backend` 与 `--pin-store-backend` 默认 `"file"` 支持 `file|postgres`；既有 `--{event-journal,run-store,schema-store}-backend` 保持 Cobra 默认 `"file"` 并更新帮助文本为 `(file, dapr, or postgres)`）。
     - **100% 确定性标志解析（`resolveStoreBackends(cmd, cfg)`）**：
       - 所有后端标志统一 `strings.ToLower(strings.TrimSpace(...))`；
       - 对 5 个 Store 逐一判定：若 `cmd != nil && cmd.Flags().Changed("<flag>")` 则采用显式值；否则若 `cfg.storeBackend != ""` 则继承 `cfg.storeBackend`；否则默认 `"file"`；
       - 若 `--store-backend=dapr` 且 `--decision-store-backend` 或 `--pin-store-backend` 未显式指定为 `file`/`postgres`，**Fail-Fast 报错**（`decision-store-backend and pin-store-backend do not support "dapr"; explicitly set each to "file" or "postgres"`），杜绝多副本静默退化为本地 JSON 脑裂；
       - 若任意 Store 解析为 `"postgres"`：
         - 必须处于外部 Dapr 模式（`strings.TrimSpace(cfg.daprGRPCPort) != ""`），**托管模式明确 Fail-Fast 拒止**（保持 `runManagedServer` 100% 零改动）；
         - 必须通过 `pgstore.ValidateDSN` 与 `pgstore.ValidateSchemaName` 前置校验（在创建目录、打开 BlobStore 或连接 Dapr 之前即失败，报错经 `pgstore.RedactDSN` 脱敏）。
  2. **无本地状态目录判定（`needsStateDir(cfg)`）与前置 Schema 门禁**：
     - `needsStateDir(cfg)` 仅当满足以下任一条件时为 `true`：(a) 托管 Dapr 模式；(b) 默认本地 BlobStore（`--s3-bucket` 与 `--blob-dir` 均为空）；(c) 5 个 Store 中任意一个解析为 `"file"`。
     - 当 `needsStateDir(cfg) == false`（外部 Dapr + S3/`--blob-dir` + 全非文件 Store）时，跳过 `ensureStateDir`，调用 `cfg.blob.open(ctx, "")`，置 `base.stateDir = ""` 与 `base.nameResolutionDB = ""`（兼容只读根文件系统容器）。
     - 当任一 Store 为 `"postgres"` 时，**在 `connectExternalDapr`、`newServerBundle` 与 `StartInternal` 之前**打开共享 `*pgxpool.Pool`（存入 `serverBase` 字段，保持 `newServerBundle` 签名零破坏以兼容既有单测）并调用 `pgmigrate.VerifySchema(ctx, pool, cfg.postgresSchema)`；任何失败（`ErrSchemaNotInitialized` / `ErrSchemaOutdated` / `ErrSchemaTooNew` / `ErrChecksumMismatch` / `ErrSchemaCorrupted`）均立即关闭池并返回引导执行 `nib db migrate` 的脱敏错误。
  3. **严格 LIFO 关闭顺序防竞态与泄漏**：
     - `newServerBundle` 收集需额外关闭的 `DecisionStore` / `PinStore`（`io.Closer`）并在构造中途出错时立即回滚关闭；
     - `runExternalServer` 中按 LIFO 顺序保证：`stopBlobGC()` -> `srv.Stop(ctx)`（关闭 `EventJournal`/`Runs`/`Schemas`）-> 关闭 `DecisionStore`/`PinStore` -> `daprClient.Close()` -> `pool.Close()`（确保所有部分启动失败路径与正常停机均精确关闭池且不与 BlobGC 竞态）。
- **严禁触碰的禁区**：
  - 严禁在 `nib server` 启动时静默执行 DDL 或 `Migrate`；
  - 严禁修改 `runManagedServer` 或 `internal/cli/server_cmd.go`（留给 `310`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/cmd/nib/server_postgres.go` | 实现 Postgres 标志解析、托管模式/DSN 校验、`needsStateDir`、共享池 + `VerifySchema` 门禁、5 Store 工厂与可注入测试钩子 |
| Modify | `nib/cmd/nib/server_cmd.go` | 绑定新标志、在 `serverBase` 挂载共享池、接入 `needsStateDir` 与外部模式 LIFO 停机清理 |
| Create | `nib/cmd/nib/server_cmd_postgres_test.go` | 覆盖参数矩阵、`--store-backend=dapr` Fail-Fast、托管模式拒止、`VerifySchema` 全部哨兵前置拦阻、部分启动失败池关闭、无本地目录零文件生成与 DSN 脱敏单测 |

---

## 3. 实施要点与验收门禁

1. **核心测试覆盖**：
   - 验证 `--store-backend=postgres` 自动切换 5 个 Store，且显式 `--event-journal-backend=dapr` 可局部覆盖；
   - 验证外部 Dapr + `--blob-dir` + `--store-backend=postgres` + `--state-dir=""` 不调用 `ensureStateDir` 且零本地状态文件；
   - 验证 `VerifySchema` 失败及 `newServerBundle`/`StartInternal` 失败均触发 `poolClosed == true`，且含密码 DSN 不出现在任何错误或输出中。
2. **验收命令**：
   - `go test -race ./nib/cmd/nib/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
