# 分片 308b：PostgreSQL `RunStore` 与 `SchemaStore` 后端实现

> **上位规范**：执行本分片前必须通读 [external-dapr-postgres-and-migration-design.md](./external-dapr-postgres-and-migration-design.md)（§2、§4）。
> **所属阶段**：Stage 19（Run 与 Executor Schema 的原生 PostgreSQL 关系表存储）
> **前置依赖**：`306a`。
> **工作量预算**：`C=2 (PostgresRunStore / PostgresSchemaStore), B=2 (nib/server.RunStore 接口 + nib/server.SchemaStore 接口), L=1 (≈730 LOC 对标 run_store_dapr.go + schema_store_dapr.go), S=3 (RunStore 并发新建 ON CONFLICT DO NOTHING 重试防命名空间劫持 / AttachTasks 无变更跳过 / SchemaStore 事务咨询锁 + BuiltinSchemaService 优先保留淘汰), G=0 => SWU=8`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **实现 `PostgresRunStore`（`nib/server/run_store_postgres.go`）**：
     - 冻结导出构造器：`NewPostgresRunStore(pool *pgxpool.Pool, schema string, cfg RunStoreConfig) (RunStore, error)`（拒绝 `pool == nil`，经 `pgstore.QualifyTable(schema, "nib_runs")` 构造表名，`normalizeRunStoreConfig(cfg)` 仅用于规范化 `Clock`）。
     - **显式不淘汰契约**：与 `MemoryRunStore`、`FileRunStore` 及 `nib/cmd/nib/server_cmd.go`（`"other backends do not evict"`）保持 100% 一致，**`PostgresRunStore` 不执行 `MaxRuns` 或 `MaxPayloadBytes` 淘汰**。
     - **防新建竞态的事务重试循环（`runStorePostgresMaxAttempts = 8`）**：
       - `Upsert(ctx, req, replacePlanned)` 与 `AttachTasks(ctx, runRef, namespace, taskIDs)` 先校验关闭状态、`checkRunStoreContext(ctx)` 与请求合法性（`validateUpsertRunRequest` / `validateRunAttachment`）；
       - 事务内先 `SELECT record_json FROM <table> WHERE run_id = $1 FOR UPDATE`：
         - **行存在**：调用 `buildUpsertRunRecord` / `buildAttachRunRecord`；若 `changed == false`（`AttachTasks` 幂等命中），跳过 `UPDATE` 直接提交返回深拷贝；否则执行 `UPDATE <table> SET namespace = $2, updated_at = $3, record_json = $4 WHERE run_id = $1` 并提交（`updated_at` 与 `record_json` 中 UTC 时间严格一致）；
         - **`pgx.ErrNoRows`**：调用 `buildUpsertRunRecord` / `buildAttachRunRecord` 构造新记录，执行 `INSERT INTO <table> (run_id, namespace, updated_at, record_json) VALUES ($1, $2, $3, $4) ON CONFLICT (run_id) DO NOTHING`；若 `RowsAffected() == 0` 说明并发事务抢先插入，立即回滚并进入下一次重试（下一轮 `SELECT ... FOR UPDATE` 必锁定已提交行并严格触发 `ErrRunNamespaceConflict` 或合法合并）。
     - `Get(ctx, runID)`：检查 `checkRunStoreContext(ctx)` 与关闭状态，不做额外 `runID` 合法性拒止，未命中返回 `(client.RunRecord{}, false, nil)`，命中返回深拷贝。
     - `List(ctx)`：查询全量记录并在 Go 层调用 `sortRunRecords(out)` 保证跨 locale 排序一致。
     - `Close()`：并发安全（`sync.RWMutex` / `atomic.Bool`）标记关闭，绝不关闭共享 `*pgxpool.Pool`，关闭后返回 `"run store is closed"`。
  2. **实现 `PostgresSchemaStore`（`nib/server/schema_store_postgres.go`）**：
     - 冻结导出构造器：`NewPostgresSchemaStore(pool *pgxpool.Pool, schema string, cfg SchemaStoreConfig) (SchemaStore, error)`（拒绝 `pool == nil`，经 `pgstore.QualifyTable(schema, "nib_executor_schemas")` 构造表名）。
     - `Put(ctx, schema)`：检查关闭与 `checkSchemaStoreContext(ctx)`，复用 `prepareSchemaForPut(schema, cfg.Clock())`；事务内首先获取 schema 级事务咨询锁 `SELECT pg_advisory_xact_lock($1)`（基于 `(schema, "nib_executor_schemas")` 的 FNV-1a 键，防并发 `Put` 超出 `MaxSchemas` 或死锁），执行 `INSERT ... ON CONFLICT (service, executor) DO UPDATE`，随后在超过 `MaxSchemas` 时严格对齐 `schemaEvictionBefore` 语义（**优先淘汰非 `client.BuiltinSchemaService`，永不淘汰当前 `(service, executor)`，按 `(service == BuiltinSchemaService) ASC, updated_at ASC, service ASC, executor ASC` 确定性裁剪**）。
     - `Get(ctx, service, executor)`：仅检查 `checkSchemaStoreContext(ctx)` 与关闭状态，不做额外标识符校验（与 `Memory`/`File`/`Dapr` 100% 对齐），未命中返回 `(client.ExecutorSchema{}, false, nil)`，命中返回深拷贝。
     - `List(ctx)`：查询并在 Go 层调用 `sortSchemaSlice(out)` 保证跨 locale 排序一致；`Close()` 并发安全且返回 `"schema store is closed"`。
- **严禁触碰的禁区**：
  - 严禁修改 `RunStore`、`SchemaStore` 接口或破坏既有 `File`/`Dapr` 后端；
  - 严禁与 `308a` 的非导出测试接口重名（使用独立命名的 `runStorePool`/`runStoreTx` 与 `schemaStorePool`/`schemaStoreTx`，确保 `308a`/`308b` 可并行开发）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/server/run_store_postgres.go` | 实现 `PostgresRunStore`（含 `runStorePool`/`runStoreTx` 注入接口、`ON CONFLICT DO NOTHING` 重试循环与查询） |
| Create | `nib/server/run_store_postgres_test.go` | 覆盖新建并发竞争触发 `ErrRunNamespaceConflict`、同命名空间合并、`AttachTasks` 无变更跳过与关闭后拒止单测 |
| Create | `nib/server/schema_store_postgres.go` | 实现 `PostgresSchemaStore`（含 `schemaStorePool`/`schemaStoreTx` 注入接口、事务咨询锁与 `BuiltinSchemaService` 优先保留淘汰） |
| Create | `nib/server/schema_store_postgres_test.go` | 覆盖 `Put`/`Get`（含未命中不报错）/`List`、内置 Schema 保护、同时间戳确定性淘汰与关闭后拒止单测 |

---

## 3. 实施要点与验收门禁

1. **核心测试覆盖**：
   - 模拟 `Upsert` 首次 `ErrNoRows` -> `ON CONFLICT DO NOTHING` (`RowsAffected == 0`) -> 重试命中已存不同命名空间行 -> 返回 `ErrRunNamespaceConflict`；
   - 模拟 `SchemaStore.Put` 触发 `MaxSchemas` 淘汰，验证 `client.BuiltinSchemaService` 在时间戳更旧时仍不被非内置 Schema 挤出。
2. **验收命令**：
   - `go test -race ./nib/server/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
