# Stage 19 总体设计：外部 Dapr 模式全面 PostgreSQL 支持与版本化数据库迁移体系

> **状态**：已完成 9 路独立对抗审查与修订收敛（Stage 19：`306a`–`311b`，共 10 片，全部 `SWU <= 11`）
> **前置基线**：Stage 18（`299a`–`305`，`nib/` 拆仓就绪、`nib/cmd/nib` 独立入口、`[NIB001]`–`[NIB004]` 边界门禁）。
> **零破坏承诺**：
> - 本地单机模式（`sofa server --dev`、托管模式 `nib server`）默认行为 **100% 保持不变**（继续使用嵌入式 `daprhost` + SQLite + 本地文件，零外部数据库依赖）。
> - **零 TLA+ 状态机改动**，**零 `nib/model` 外部依赖引入**，**零 `CGO` 依赖**（PostgreSQL 驱动严格选用纯 Go `github.com/jackc/pgx/v5`）。

---

## 1. 背景与目标

当前在外部 Dapr（Distributed / External）模式下，`sofa` 与 `nib` 仍存在明显的本地 SQLite 与本地文件耦合，无法在生产级多副本 / 容器化环境中以 PostgreSQL 作为统一持久化底座：

1. **Dapr Actor 状态存储（`sofa-statestore`）**：`nib/daprhost` 仅硬编码渲染 `state.sqlite`；外部 Dapr 缺少权威的 `state.postgresql`（v2）配置生成、校验与安全凭据引用模板。
2. **`nib` 与 `sofa` 服务端辅助存储**：
   - `DecisionStore`（`nib-decisions.json`）与 `Artifact PinStore`（`artifact-pins.json`）目前仅支持 `file` / `memory`，完全缺失多副本共享存储后端；
   - `EventJournalStore`、`RunStore`、`SchemaStore` 虽然有 `dapr` 后端，但其为单 key JSON + ETag 乐观锁，在高并发写入、条件查询与容量扩展上不如原生 PostgreSQL 关系表。
3. **数据库初始化与 Schema 版本演进缺失**：缺乏独立的一次性迁移子命令（适配 Kubernetes `InitContainer` / Helm `pre-upgrade` Job），无法自动检测未初始化数据库、执行版本化增量升级、校验已执行脚本篡改或在旧二进制面对新 Schema 时 Fail-Closed 拒止。

**Stage 19 核心目标**：
- 在**外部 Dapr 模式**下，将所有当前依赖 SQLite 或本地 state-dir 文件的持久化点全部提供一等 **PostgreSQL** 支持；
- 提供版本化、事务安全、带咨询锁防并发竞争的数据库迁移引擎 `nib/pgmigrate`；
- 提供专用一次性 CLI 子命令 `nib db migrate|status` 与 `sofa db migrate|status`，自动检测未初始化并初始化，检测低版本并执行增量升级；
- 在 `nib server` 与 `sofa server` 启动时强制执行只读 Schema 版本门禁（未初始化或版本不匹配即 Fail-Fast，运行时服务进程无需 DDL 权限）。

---

## 2. 持久化面全量映射矩阵（本地 SQLite/File vs 外部 Dapr + PostgreSQL）

| 持久化面 | 归属模块 | 本地/托管模式现状 | 外部 Dapr + PostgreSQL 模式 | 对应分片 |
| :--- | :--- | :--- | :--- | :---: |
| Dapr Actor State (`sofa-statestore`) | `nib/daprhost` / 外部 `daprd` | `state.sqlite` (`actor-state.db`) | 外部 `daprd` 挂载 `state.postgresql` (v2)，使用 `tablePrefix: "dapr_actor_"`（建表 `dapr_actor_state`）与 `metadataTableName: "dapr_actor_metadata"`（支持可选 `<schema>.` 前缀） | `307` |
| Dapr Name Resolution | `nib/daprhost` / 外部 `daprd` | `nameresolution.sqlite` (`nameresolution.db`) | 外部 Dapr 原生服务发现（Kubernetes DNS / Consul / mDNS），绝不创建 `nameresolution.db` | `307`, `309` |
| `DecisionStore` | `nib/server` | `file` (`nib-decisions.json`) / `memory` | `PostgresDecisionStore` (`nib_decisions`) | `308a` |
| `Artifact PinStore` | `nib/artifact` | `file` (`artifact-pins.json`) / `memory` | `PostgresPinStore` (`nib_artifact_pins` + `nib_artifact_pin_keys`) | `308a` |
| `RunStore` | `nib/server` | `file` (`nib-runs.json`) / `dapr` | `PostgresRunStore` (`nib_runs`) | `308b` |
| `SchemaStore` | `nib/server` | `file` (`nib-schemas.json`) / `dapr` | `PostgresSchemaStore` (`nib_executor_schemas`) | `308b` |
| `EventJournalStore` | `nib/server` | `file` (`nib-events.jsonl`) / `dapr` | `PostgresEventJournalStore` (`nib_event_journal` + `nib_event_journal_meta`) | `308c` |
| `sofa` 分布式控制面 | `internal/cli/server_cmd.go` | `PinStore`=`file`/`memory`（供 `RunActor`、`BlobGC` 与内嵌 `TaskActor` 共享；分布式 `sofa server` 不实例化 `nibserver.Server`） | 支持 `--postgres-dsn` + `--store-backend=postgres` 接入 `PostgresPinStore` + 启动 Schema 门禁 | `310` |

> **说明**：`internal/checkpoint/local_store.go` 仅作为单测与本地节点内存/临时缓存辅助，生产节点状态权威持久化在 Dapr `NodeActor`/`TaskActor`（经由 `sofa-statestore` 落入 PostgreSQL），无需单独建表。

---

## 3. 核心架构与安全不变量

### 3.1 零 CGO 与包边界（`[NIB001]`–`[NIB004]`）
- 驱动选型：纯 Go `github.com/jackc/pgx/v5`（含 `pgxpool`），不引入 `database/sql` CGO 驱动，维持跨平台 `CGO_ENABLED=0` 构建。
- 所有 PostgreSQL 基础能力归属 `nib/`（L0 基础设施层）：
  - `nib/pgstore`：DSN 解析校验、敏感凭据脱敏、`search_path` 绑定、Schema 标识符校验、`pgxpool.Pool` 生命周期管理；
  - `nib/pgmigrate`：嵌入式 SQL 迁移（`//go:embed migrations/*.sql`）、PostgreSQL Advisory Lock、初始化检测、增量升级、SHA-256 校验和核验、`VerifySchema` 只读启动门禁；
  - `sofa` 通过 `internal/cli` 直接复用 `nib/pgstore`、`nib/pgmigrate`、`nib/artifact`、`nib/server`，严禁反向依赖，且 `nib/**` 内严格使用 `NIB_*` 环境变量（严禁 `SOFA_*`）。

### 3.2 Schema 命名、Dapr 表隔离与三角色最小权限模型
- 支持通过 `--postgres-schema`（环境变量 `NIB_POSTGRES_SCHEMA` / `SOFA_POSTGRES_SCHEMA`，默认 `public`）指定目标 PostgreSQL Schema。
- Schema 名称严格白名单校验：`^[a-z_][a-z0-9_]{0,62}$`，`OpenPool` 通过 `ConnConfig.RuntimeParams["search_path"] = pgx.Identifier{schema}.Sanitize()` 锁定（**严禁**追加 `, public` 回退）；SQL 标识符一律使用 `pgstore.QualifyTable(schema, table)`。
- 所有 `nib`/`sofa` 业务表统一 `nib_` 前缀，与 Dapr `state.postgresql` v2 的表（`tablePrefix: "dapr_actor_"` -> `dapr_actor_state` / `metadataTableName: "dapr_actor_metadata"`）天然零冲突。
- **生产三角色最小权限模型**（解决 Dapr `state.postgresql` v2 启动时自动 `CREATE TABLE IF NOT EXISTS` 与零 DDL 运行时角色的矛盾）：
  1. `nib_migrator`（仅 InitContainer `nib db migrate` / `sofa db migrate` 使用）：对 `nib` Schema 拥有 DDL + DML 权限；
  2. `nib_runtime`（`nib server` / `sofa server` 运行时 Pod 使用）：**零 DDL 权限**，仅拥有目标 Schema 的 `USAGE` 与 `nib_*` 表的 `SELECT, INSERT, UPDATE, DELETE`（及 `nib_schema_migrations` 只读权限）；
  3. `dapr_state`（仅外部 `daprd` 的 `statestore.yaml` `secretKeyRef` 使用）：仅对独立 Schema（如 `dapr_state`）或 `dapr_actor_state` / `dapr_actor_metadata` 拥有受限 DDL + DML 权限，与 `nib_*` 业务表完全隔离。

### 3.3 版本化数据库迁移状态机（`nib/pgmigrate`）

版本元数据表：
```sql
CREATE TABLE IF NOT EXISTS nib_schema_migrations (
    version          INTEGER PRIMARY KEY CHECK (version > 0),
    name             TEXT NOT NULL,
    checksum_sha256  CHAR(64) NOT NULL,
    applied_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
```

一次性任务 `db migrate` 执行流程（**全程在单条 `*pgxpool.Conn` 上执行，杜绝 `MaxConns=1` 自锁与连接池污染**）：
1. **建立连接并获取咨询锁**：从 `*pgxpool.Pool` 独占获取 1 条 `*pgxpool.Conn`，通过 `SELECT set_config('lock_timeout', $1, false)`（默认 `30000ms`）+ context 超时，执行 `SELECT pg_advisory_lock($1)`（基于 `schema` 的确定性 64 位 FNV-1a 键）。释放时使用 `context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)` 执行 `pg_advisory_unlock` 与 `RESET lock_timeout`；**若释放或重置任一失败，直接关闭底层连接（`conn.Conn().Close`）再 `Release()`**，确保绝不将持锁连接归还连接池。
2. **检测初始化状态**：通过 `to_regclass(format('%I.%I', $1, 'nib_schema_migrations'))` 与已应用行数判定：表不存在或行数为 `0` 均视为**未初始化**：
   - **`DryRun=true`**：严禁执行任何 DDL（包括 `CREATE SCHEMA` 与 `CREATE TABLE`），仅返回计划执行的版本列表。
   - **未初始化**：若 `CreateSchema && schema != "public"` 则执行 `CREATE SCHEMA IF NOT EXISTS <schema>`；随后在 `v1` 的同一事务内先 `SET LOCAL search_path TO <schema>`、创建 `nib_schema_migrations`、执行 `v1` DDL 并写入版本记录（失败即全量回滚，绝不遗留空元数据表），再依次执行后续版本至 `CurrentVersion`。
   - **已初始化（`db_version < CurrentVersion`）**：验证已应用版本严格连续（`1..db_version`）且每条 `checksum_sha256` 与内置脚本（LF + 去 BOM 规范化）一致（否则 Fail-Closed 返回 `ErrSchemaCorrupted` / `ErrChecksumMismatch`），随后按序在独立事务内执行 `SET LOCAL search_path TO <schema>` + `(db_version+1)..CurrentVersion`。
   - **已初始化（`db_version == CurrentVersion`）**：校验连续性与 checksum 后幂等返回 `action="up_to_date"`。
   - **未来版本（`db_version > CurrentVersion`）**：Fail-Closed 返回 `ErrSchemaTooNew`，绝不降级或放行。
3. **运行时只读门禁（`VerifySchema`）**：`nib server` / `sofa server` 启动时在绑定内部/公开监听端口前仅执行只读查询，**绝不执行任何 DDL**；未初始化（`ErrSchemaNotInitialized`）、过旧（`ErrSchemaOutdated`）、过新（`ErrSchemaTooNew`）或篡改/断号（`ErrChecksumMismatch` / `ErrSchemaCorrupted`）均立即 Fail-Fast 并提示执行 `nib db migrate` / `sofa db migrate`。

### 3.4 DSN 凭据脱敏铁律
- PostgreSQL DSN 中的密码（URL `userinfo`、`?password=` 查询参数、带单引号/转义的 KV `password='...'` 及解析失败的畸形串）严禁出现在日志、报错信息、CLI `--help` 默认值、stdout/stderr 输出或 `daprhost` 默认生成的 YAML 中。
- `nib/pgstore.RedactDSN(dsn string) string` 在所有错误包装与诊断输出前强制执行，解析失败时 Fail-Closed 脱敏。
- `daprhost.StateStoreOptions` 默认禁止明文 `ConnectionString` 写入 YAML，仅在显式设置 `AllowPlaintextConnectionString: true`（测试/本地非生产场景）时放行。

---

## 4. 初始 Schema 规划（`v1`: `0001_initial_schema.sql`，无 Schema 前缀，依赖事务内 `SET LOCAL search_path`）

1. `nib_decisions`：`id TEXT PRIMARY KEY`、`owner_namespace TEXT NOT NULL`、`owner_kind TEXT NOT NULL`、`owner_id TEXT NOT NULL`、`owner_sub_id TEXT NOT NULL`、`task_id TEXT NOT NULL`、`status TEXT NOT NULL`、`created_at TIMESTAMPTZ NOT NULL`、`answered_at TIMESTAMPTZ`（可空）、`payload_json TEXT NOT NULL`（使用 `TEXT` 而非 `JSONB`，保证 `Metadata`/`Answer` 的 `json.RawMessage` 字节级精确往返，避免 `JSONB` 重排 key 与插入空格破坏 `decisionsEqualAnswer` 幂等语义）。
2. `nib_artifact_pins` + `nib_artifact_pin_keys`：
   - `nib_artifact_pins`：`holder TEXT PRIMARY KEY`、`scope TEXT NOT NULL`、`task_id TEXT NOT NULL DEFAULT ''`、`generation BIGINT NOT NULL DEFAULT 0`、`created_at TIMESTAMPTZ NOT NULL`；
   - `nib_artifact_pin_keys`：`(holder TEXT REFERENCES nib_artifact_pins(holder) ON DELETE CASCADE, blob_key TEXT NOT NULL)`，主键 `(holder, blob_key)`，二级索引 `idx_nib_artifact_pin_keys_blob_key (blob_key)`。
3. `nib_runs`：`run_id TEXT PRIMARY KEY`、`namespace TEXT NOT NULL`、`updated_at TIMESTAMPTZ NOT NULL`、`record_json JSONB NOT NULL`，索引 `(namespace, updated_at DESC)`。
4. `nib_executor_schemas`：`(service TEXT NOT NULL, executor TEXT NOT NULL)` 联合主键、`updated_at TIMESTAMPTZ NOT NULL`、`schema_json JSONB NOT NULL`，索引 `idx_nib_executor_schemas_updated_at (updated_at ASC)`。
5. `nib_event_journal_meta` + `nib_event_journal`：
   - `nib_event_journal_meta`：单例行 `id SMALLINT PRIMARY KEY CHECK (id = 1)`、`earliest_cursor BIGINT NOT NULL DEFAULT 0`、`last_cursor BIGINT NOT NULL DEFAULT 0`（在 `0001_initial_schema.sql` 中预置 `INSERT ... VALUES (1, 0, 0) ON CONFLICT DO NOTHING`）；
   - `nib_event_journal`：`cursor BIGINT PRIMARY KEY`、`event_id TEXT NOT NULL DEFAULT ''`、`namespace TEXT NOT NULL`、`event_type TEXT NOT NULL`（对应 `JournalEvent.Type`）、`created_at TIMESTAMPTZ NOT NULL`、`event_json JSONB NOT NULL`，部分唯一索引 `idx_nib_event_journal_event_id (event_id) WHERE event_id <> ''`，查询索引 `(namespace, cursor)` 与 `(created_at)`。

---

## 5. 验收红线

- 全部 10 个分片 `SWU <= 11 <= 12`，单文件行子能力 `<= 2`，禁止 `*.go` 通配。
- 所有新增/修改生产代码通过 `go test -race`、`go run ./cmd/nibboundary ./nib/...`、`go run ./scripts/check-go-quality.go`（`funlen <= 80`、`gocognit <= 30`）与 `go run ./scripts/verify-nib-standalone.go -skip-web`。
- Tier 2 E2E（`311a` + `311b`）使用真实 PostgreSQL + 外部 `daprd`/`scheduler` 验证：未初始化拦截 -> `db migrate` 初始化 -> 幂等重跑 -> `v1 -> v2` 升级 -> 篡改与未来版本拒止 -> 4 路并发咨询锁 -> 5 个 Store 真库契约 -> 重启恢复且零本地 `.db`/`.json`/`.jsonl` 文件生成。
