# 分片 308c：PostgreSQL `EventJournalStore` 后端实现（单调游标、幂等去重与跨副本唤醒）

> **上位规范**：执行本分片前必须通读 [external-dapr-postgres-and-migration-design.md](./external-dapr-postgres-and-migration-design.md)（§2、§4）。
> **所属阶段**：Stage 19（事件日志的原生 PostgreSQL 关系表实现）
> **前置依赖**：`306a`。
> **工作量预算**：`C=3 (事务内单调游标-幂等去重-索引裁剪与 pg_notify / ListAfter 键集分批扫描全维度过滤与 journalRing 边界对齐 / 独立连接 LISTEN 跨副本唤醒与断连重连), B=2 (nib/server.EventJournalStore 接口 + pgx 事务与独立 LISTEN 连接边界), L=1 (≈334 LOC 对标 event_journal_dapr.go), S=3 (journalRing Gap/EarliestCursor/读时 MaxAge 精确对齐 / query.Allow 键集分批防分页截断与 uint64 溢出保护 / 固定 23 字节通道名防截断与 Close 零泄漏), G=0 => SWU=9`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **实现 `PostgresEventJournalStore` 核心读写（`nib/server/event_journal_postgres.go`）**：
     - 冻结导出构造器：`NewPostgresEventJournalStore(pool *pgxpool.Pool, schema string, cfg EventJournalConfig) (*PostgresEventJournalStore, error)`（拒绝 `pool == nil`，经 `pgstore.QualifyTable` 构造 `nib_event_journal` 与 `nib_event_journal_meta`）。
     - **事务前锁外校验**：检查关闭状态（`"event journal store is closed"`）与 `ctx.Err()`，调用 `normalizeJournalEvent(ev, s.cfg.Clock().UTC())`（要求非空 `EventID` 与 `Type`），序列化 `event_json` 并在事务外校验 `len(eventJSON) <= s.cfg.MaxPayloadBytes`（超限返回 `ErrEventPayloadTooLarge`）。
     - **事务内单调游标、幂等去重、索引裁剪与 `pg_notify`**：
       - 原子引导并锁定单例元数据行：`INSERT INTO <meta> (id, earliest_cursor, last_cursor) VALUES (1, 0, 0) ON CONFLICT (id) DO NOTHING;` 后 `SELECT earliest_cursor, last_cursor FROM <meta> WHERE id = 1 FOR UPDATE;`；
       - 若 `SELECT event_json FROM <journal> WHERE event_id = $1` 命中，直接提交/回滚并返回原记录且 `inserted = false`（绝不推进游标）；
       - 否则分配 `nextCursor = last_cursor + 1`，回填 `ev.Cursor = nextCursor`，写入 `<journal>`（`event_type = ev.Type`，`created_at = ev.Timestamp.UTC()`，绝不使用 Postgres `NOW()`），首次写入且 `earliest_cursor == 0` 时置 `earliest_cursor = nextCursor`；
       - **低开销索引裁剪**：按 `created_at < $cutoff` 删除过期行；仅当 `nextCursor - earliest_cursor >= uint64(cfg.MaxEvents)` 时执行 B-tree 索引裁剪 `DELETE FROM <journal> WHERE cursor <= (SELECT cursor FROM <journal> ORDER BY cursor DESC OFFSET $maxEvents LIMIT 1)`；仅当任一 `DELETE` 的 `RowsAffected() > 0` 时查询 `SELECT MIN(cursor) FROM <journal>`：若有存活行则 `earliest_cursor = GREATEST(earliest_cursor, minCursor)`，若全部被裁剪则 `earliest_cursor = GREATEST(earliest_cursor, last_cursor + 1)`（精确对齐 `journalRing.advanceEarliestLocked`）；
       - **在 `tx.Commit(ctx)` 之前**于同一事务内执行 `SELECT pg_notify($1, $2)`（仅在 `COMMIT` 成功时由 PostgreSQL 原子广播）；`Commit` 成功后触发本进程 `subs.notify()`。
     - **`ListAfter(ctx, query)`（精确对齐 `client.EventPage{Events, NextCursor, EarliestCursor, Gap}` 与全 7 维 `EventFilter`）**：
       - **读时 `MaxAge` 过滤与水位计算**：计算 `cutoff = s.cfg.Clock().UTC().Add(-s.cfg.MaxAge)`，查询元数据并结合 `created_at >= $cutoff` 下的 `MIN(cursor)` 计算 `effectiveEarliest`（若 `lastCursor > 0` 且无存活行，则 `effectiveEarliest = max(meta.earliestCursor, lastCursor+1)`）；
       - **精确 `Gap` 公式**（100% 对齐 `journalRing.listAfterCount`）：`gap := effectiveEarliest > 1 && after > 0 && after < effectiveEarliest-1`（`after == 0` 或 `after == effectiveEarliest - 1` 均为 `Gap == false`）；
       - **`uint64` 溢出守卫**：若 `after > math.MaxInt64`，跳过事件扫描直接返回 `{Events: []JournalEvent{}, NextCursor: after, EarliestCursor: effectiveEarliest, Gap: false}`；
       - **键集分批扫描防 `query.Allow` 截断**：按 `WHERE cursor > $batchCursor AND created_at >= $cutoff`（下推 `Namespace` 与 `event_type = ANY($types)`，再由 `journalEventMatches(ev, query.Filter)` 覆盖其余 5 维 `Service`/`OwnerKind`/`OwnerID`/`RunID`/`TaskID` 及 `query.Allow`），以 `batchSize = max(limit*2, 128)` 循环键集扫描直至凑满 `limit` 或表尾；精确设置 `NextCursor`（截断时取 `matched[len(matched)-1].Cursor`，否则取 `max(lastCursor, after)`）。
  2. **实现独立连接 `LISTEN/NOTIFY` 跨副本唤醒（`nib/server/event_journal_postgres_listen.go`）**：
     - 通道名固定 23 字节防 PostgreSQL 63 字节静默截断：`fmt.Sprintf("nib_ej_%016x", fnv64a(schema))`；
     - 使用独立连接 `pgx.ConnectConfig(ctx, pool.Config().ConnConfig.Copy())`（绝不占用 `*pgxpool.Pool` 槽位，避免 `MaxConns=1` 饿死）；支持可注入 listener 拨号钩子；断连后指数退避重连并在重连成功时补发 `subs.notify()`；`Close()` 取消监听协程并等待退出（零 goroutine 泄漏），绝不关闭共享 `*pgxpool.Pool`。
- **严禁触碰的禁区**：
  - 严禁修改 `EventJournalStore` 接口签名或 `client.EventPage`/`EventFilter` DTO；
  - 严禁将全表加载到内存做分页或裁剪。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/server/event_journal_postgres.go` | 实现 `PostgresEventJournalStore` 核心 `Append`/`ListAfter` 事务、索引裁剪、键集分批扫描与非导出 DB/Tx 注入接口 |
| Create | `nib/server/event_journal_postgres_listen.go` | 实现 23 字节通道名派生、独立 `pgx.ConnectConfig` `LISTEN` 协程、指数退避重连与优雅关闭 |
| Create | `nib/server/event_journal_postgres_test.go` | 覆盖单调游标、重复 `EventID` 幂等、全 4 项 `Gap`/`EarliestCursor`/读时 `MaxAge` 边界、`query.Allow` 跨批分页、`after > MaxInt64` 溢出防护与 `Subscribe`/`Close` 零泄漏单测 |

---

## 3. 实施要点与验收门禁

1. **核心测试覆盖**：
   - 验证 `AfterCursor == 0`、`AfterCursor == earliestCursor - 1` 时 `Gap == false`，`AfterCursor < earliestCursor - 1` 且 `earliestCursor > 1` 时 `Gap == true`，全量裁剪后 `earliestCursor == lastCursor + 1`；
   - 验证前一批事件全部被 `query.Allow` 拒绝时，键集分批扫描能继续向后取满 `Limit` 且不丢事件；
   - 验证 `pg_notify` 在 `tx.Commit` 前调用，通道名长度恒为 `23 <= 63` 字节，且 `Close()` 在 `-race` 下无协程泄漏。
2. **验收命令**：
   - `go test -race ./nib/server/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
