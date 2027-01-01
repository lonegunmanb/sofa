# 分片 306a：`nib/pgstore` 连接池基础设施与 `nib/pgmigrate` 版本化迁移引擎

> **上位规范**：执行本分片前必须通读 [external-dapr-postgres-and-migration-design.md](./external-dapr-postgres-and-migration-design.md)（§3、§4）。
> **所属阶段**：Stage 19（外部 Dapr PostgreSQL 与数据库迁移底座第 1 片）
> **前置依赖**：无。
> **工作量预算**：`C=5 (DSN 校验与全形态脱敏 / Schema 校验与 pgxpool search_path 锁定 / 嵌入式 v1 SQL 与校验和规范化 / 单连接咨询锁与防泄漏释放 / Runner Migrate-Status-VerifySchema 状态机), B=2 (pgx/v5 连接池边界 + pgmigrate Runner/VerifySchema SPI), L=0 (纯新增包), S=4 (咨询锁释放失败销毁连接与 lock_timeout 重置 / v1 同事务建元数据表防半初始化 / 连续版本与校验和漂移-未来版本 Fail-Closed / DryRun 零写与事务回滚), G=0 => SWU=11`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **引入零 CGO 驱动并建设 `nib/pgstore` 包**：
     - 在根 `go.mod` / `go.sum` 引入纯 Go `github.com/jackc/pgx/v5`（满足 `depguard` `no_cgo`）。
     - `nib/pgstore/config.go`：
       - `Config{DSN string, Schema string, MaxConns int32, MinConns int32, ConnectTimeout time.Duration}`（默认 `Schema="public"`, `MaxConns=16`, `MinConns=1`, `ConnectTimeout=10s`）；
       - `ValidateSchemaName(name string) error`（正则 `^[a-z_][a-z0-9_]{0,62}$`）；
       - `QualifyTable(schema, table string) (string, error)`（校验双方标识符后经 `pgx.Identifier{schema, table}.Sanitize()` 安全引用）。
     - `nib/pgstore/dsn.go`：
       - `ValidateDSN(dsn string) error`：先拒绝空/纯空白串（避免 `pgxpool.ParseConfig("")` 静默回退 `PG*` 环境变量/Unix socket），再调用 `pgxpool.ParseConfig`；若失败，返回不含原始 DSN/密码的脱敏错误；
       - `RedactDSN(dsn string) string`：覆盖 `postgres://` 与 `postgresql://` URL 的 `userinfo` 密码及不区分大小写的 `?password=` 查询参数；采用符合 libpq 规则的词法扫描器处理 KV 形态（含单引号 `'...'` 与 `\'`/`\\` 转义）；对无法解析的畸形 URL/字符串 **Fail-Closed**（掩码 `://...:` 至最后一个 `@` 并清扫 `password=...`，无法安全识别时直接返回 `<redacted-invalid-dsn>`，绝不回吐原文）。
     - `nib/pgstore/pool.go`：
       - `OpenPool(ctx context.Context, cfg Config) (*pgxpool.Pool, error)`：校验 `DSN` 与 `Schema`，强制设置 `poolCfg.ConnConfig.RuntimeParams["search_path"] = pgx.Identifier{schema}.Sanitize()`（**严禁**追加 `, public` 回退），执行 `Ping` 验证连通性；任何错误均经 `RedactDSN` 脱敏且在失败时关闭池。
  2. **建设 `nib/pgmigrate` 版本化迁移引擎**：
     - 冻结导出错误哨兵与契约结构体（供 `306b`、`309`、`310` 直接消费与 JSON 序列化）：
       - 哨兵：`ErrSchemaNotInitialized`、`ErrSchemaOutdated`、`ErrSchemaTooNew`、`ErrChecksumMismatch`、`ErrSchemaCorrupted`；
       - `Migration{Version int, Name string, SQL string, ChecksumSHA256 string}`；
       - `SchemaStatus{Schema string json:"schema", Initialized bool json:"initialized", State string json:"state", CurrentVersion int json:"current_version", TargetVersion int json:"target_version", PendingVersions []int json:"pending_versions", ChecksumOK bool json:"checksum_ok", MismatchedVersion int json:"mismatched_version,omitempty"}`（`State` 枚举：`"uninitialized"` | `"outdated"` | `"up_to_date"` | `"too_new"` | `"checksum_mismatch"` | `"corrupted"`）；
       - `MigrateOptions{CreateSchema bool, DryRun bool, LockTimeout time.Duration}`（默认 `LockTimeout=30s`）；
       - `MigrateResult{Schema string json:"schema", Action string json:"action", DryRun bool json:"dry_run", PreviousVersion int json:"previous_version", CurrentVersion int json:"current_version", TargetVersion int json:"target_version", AppliedVersions []int json:"applied_versions", PendingVersions []int json:"pending_versions"}`（`Action` 枚举：`"initialized"` | `"upgraded"` | `"up_to_date"` | `"dry_run"`）；
       - 构造器与门禁：`NewRunner(pool *pgxpool.Pool, schema string) (*Runner, error)`、`VerifySchema(ctx context.Context, pool *pgxpool.Pool, schema string) error`；另提供包内非导出 `newRunner(exec, schema, migrations)` 以便单测注入合成 `v1`/`v2` 迁移。
     - `nib/pgmigrate/migrations.go`：`//go:embed migrations/*.sql` 加载按 `1, 2, ...` 严格连续递增的脚本，校验和按去除 UTF-8 BOM + `\r\n -> \n` 规范化后计算 SHA-256。
     - `nib/pgmigrate/migrations/0001_initial_schema.sql`：使用**无 Schema 前缀**的纯表/索引 DDL（不含 `BEGIN`/`COMMIT` 与 `CONCURRENTLY`），严格按 Design §4 定义全部 7 张业务表（含 `nib_decisions.payload_json TEXT`、`nib_artifact_pins.task_id TEXT NOT NULL DEFAULT ''`、`nib_executor_schemas (updated_at ASC)` 索引、`nib_event_journal.event_type`、部分唯一索引 `idx_nib_event_journal_event_id WHERE event_id <> ''` 与预置 `nib_event_journal_meta (1, 0, 0)`）。
     - `nib/pgmigrate/lock.go`：基于 `schema` 计算确定性 FNV-1a 64 位锁键 `AdvisoryLockKey(schema string) int64`（如需绕过 `gosec` G115 显式标注原因）；**整个 `Migrate` 临界区（加锁 -> 检测 -> 建 Schema -> 逐版事务 -> 解锁）在单条 `*pgxpool.Conn` 上执行**（杜绝 `MaxConns=1` 自锁）；使用参数化 `SELECT set_config('lock_timeout', $1, false)` 设置超时；释放时使用 `context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)` 执行 `pg_advisory_unlock($1)` 与 `RESET lock_timeout`，**任一失败或返回 `false` 时立即 `conn.Conn().Close(cleanupCtx)` 销毁底层连接再 `Release()`**。
     - `nib/pgmigrate/migrate.go`：
       - `to_regclass` 为 `NULL` 或 `nib_schema_migrations` 行数为 `0` 均视为未初始化；
       - `DryRun=true` 严禁执行任何写操作（包括 `CREATE SCHEMA` 与 `CREATE TABLE`）；
       - 未初始化时在 `v1` 同一事务内先 `SET LOCAL search_path TO <schema>`、建 `nib_schema_migrations`、执行 `v1` SQL 并写入版本行（抽离 `applyOneMigration` 避免 `gocritic` `deferInLoop`）；
       - 已初始化时校验 `1..db_version` 严格连续且 checksum 匹配；`db_version > target` 返回 `ErrSchemaTooNew`；
       - `VerifySchema` 纯只读查询（零 DDL），返回精确哨兵错误。
- **严禁触碰的禁区**：
  - 严禁修改任何现有 CLI 命令、Store 实现或 `nib/daprhost`；
  - 严禁在 `nib/pgstore` / `nib/pgmigrate` 中导入 `sofa/internal/*` 或出现 `SOFA_*` 标识（死守 `[NIB001]`–`[NIB004]`）；
  - 严禁将 `pgx` 引入 `nib/model`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `go.mod` | 引入纯 Go `github.com/jackc/pgx/v5` |
| Modify | `go.sum` | 同步 `pgx/v5` 依赖校验和 |
| Create | `nib/pgstore/config.go` | `Config`、`ValidateSchemaName`、`QualifyTable` |
| Create | `nib/pgstore/dsn.go` | `ValidateDSN` 与全形态 Fail-Closed `RedactDSN` |
| Create | `nib/pgstore/pool.go` | `OpenPool`（`pgxpool`、`search_path` 锁定、`Ping` 与脱敏报错） |
| Create | `nib/pgstore/pgstore_test.go` | DSN 校验/全形态脱敏（含 `?password=`、引号 KV、畸形串）、Schema 白名单注入拒止单测 |
| Create | `nib/pgmigrate/migrations/0001_initial_schema.sql` | `v1` 全量业务表与索引无前缀 DDL |
| Create | `nib/pgmigrate/migrations.go` | `//go:embed` 加载器、连续版本校验与 LF/去 BOM SHA-256 校验和 |
| Create | `nib/pgmigrate/lock.go` | 单连接 `pg_advisory_lock`、`set_config('lock_timeout')` 与安全销毁释放 |
| Create | `nib/pgmigrate/migrate.go` | `Runner`（`Status`、`Migrate`、`VerifySchema`、导出结构体与错误哨兵） |
| Create | `nib/pgmigrate/migrate_test.go` | 注入 Fake 执行器与合成 `v1`/`v2` 迁移验证全状态分支（未初始化/空表/升级/幂等/未来版本/断号/篡改/DryRun/解锁失败销毁连接） |

---

## 3. 实施要点与验收门禁

1. **核心测试覆盖**：
   - `RedactDSN` 覆盖 `postgres://u:p@h/db`、`?password=secret`、单引号含空格 KV `password='a b\'c'`、畸形含 `#`/`%` URL 与空 DSN，断言输出与报错均不含明文密码；
   - `Runner.Migrate` / `VerifySchema` 在 Tier 1 `-race` 下 100% 覆盖全部状态机路径与锁释放失败销毁连接路径。
2. **验收命令**：
   - `go test -race ./nib/pgstore/... ./nib/pgmigrate/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
