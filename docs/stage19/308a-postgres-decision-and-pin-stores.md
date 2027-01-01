# 分片 308a：PostgreSQL `DecisionStore` 与 `Artifact PinStore` 后端实现

> **上位规范**：执行本分片前必须通读 [external-dapr-postgres-and-migration-design.md](./external-dapr-postgres-and-migration-design.md)（§2、§4）。
> **所属阶段**：Stage 19（补齐无共享后端的 2 个本地文件 Store）
> **前置依赖**：`306a`。
> **工作量预算**：`C=2 (PostgresDecisionStore / PostgresPinStore), B=2 (nib/server.DecisionStore 接口 + nib/artifact.PinStore 与 blob.KeyGuardProvider 接口), L=1 (≈720 LOC 存量 decision_store_file.go + pin.go 对标), S=4 (TEXT 原始 JSON 字节保真与空 ID/AnsweredAt 可空边界 / Pin KeyGuard 包裹与原子 resolvePinCreatedAt + LEFT JOIN 0-key 保持 / Generation 溢出防截断 / IsProtected DB 故障与关闭后 Fail-Closed + ProtectedBlobKeys 有界超时契约), G=0 => SWU=9`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **实现 `PostgresDecisionStore`（`nib/server/decision_store_postgres.go`）**：
     - 冻结导出构造器与关闭契约：
       - `NewPostgresDecisionStore(pool *pgxpool.Pool, schema string) (*PostgresDecisionStore, error)`
       - `NewPostgresDecisionStoreWithClock(pool *pgxpool.Pool, schema string, clock func() time.Time) (*PostgresDecisionStore, error)`
       - 拒绝 `pool == nil`；表名经 `pgstore.QualifyTable(schema, "nib_decisions")` 构造；实现幂等 `Close() error`（标记关闭，绝不关闭外部共享 `*pgxpool.Pool`），关闭后 `List`/`Get`/`Save` 返回明确错误。
     - 实现 `server.DecisionStore` 接口（`List(ctx)`、`Get(ctx, id)`、`Save(ctx, decision)`）：
       - `Save`：拒绝 `strings.TrimSpace(decision.ID) == ""`；若 `CreatedAt.IsZero()` 自动填 `clock().UTC()`，规范化 `CreatedAt`/`AnsweredAt` 为 UTC；`AnsweredAt.IsZero()` 映射为 SQL `NULL`（`*time.Time = nil`）；`payload_json` 写入 `TEXT` 列（保证 `Metadata`/`Answer` 的 `json.RawMessage` 字节级精确往返，避免 `JSONB` 重排 key 破坏 `decisionsEqualAnswer` 幂等）；同一写入中 `created_at` 列与 `payload_json` 严格来自同一份 `Decision`，通过 `INSERT ... ON CONFLICT (id) DO UPDATE` 原子落库。
       - `Get`：按主键查询并深拷贝返回（未命中返回 `false, nil`）。
       - `List`：查询全量记录并在 Go 层调用 `sortDecisions(out)` 保证与本地后端跨 locale 100% 一致排序。
  2. **实现 `PostgresPinStore`（`nib/artifact/pin_postgres.go`）**：
     - 冻结导出构造器与关闭契约：
       - `NewPostgresPinStore(pool *pgxpool.Pool, schema string) (*PostgresPinStore, error)`（拒绝 `pool == nil`，经 `pgstore.QualifyTable` 构造 `nib_artifact_pins` 与 `nib_artifact_pin_keys`）；
       - 持有 `guard blob.KeyGuard` 并实现 `KeyGuard() *blob.KeyGuard`（满足 `blob.KeyGuardProvider`；文档注明 `KeyGuard` 提供单进程 `Pin`/GC 串行化语义，多副本 GC 需单主协调）；
       - 实现幂等 `Close() error`（不关闭外部共享 `*pgxpool.Pool`），关闭后 `Pin`/`Unpin`/`Get`/`List` 返回明确错误，**`IsProtected` 在关闭后仍 Fail-Closed 返回 `true`**。
     - 实现 `artifact.PinStore` 接口：
       - `Pin(ctx, pin)`：复用 `normalizePin(pin)` 校验，拒绝 `pin.Generation > math.MaxInt64`；**将整个 DB 事务包裹在 `s.guard.Protect(ctx, normalized.BlobKeys, func() error { ... })` 内**；事务内使用 `INSERT ... ON CONFLICT (holder) DO UPDATE SET ..., created_at = CASE WHEN $has_explicit_created_at THEN EXCLUDED.created_at ELSE nib_artifact_pins.created_at END` 原子对齐 `resolvePinCreatedAt` 语义，再清理旧 `nib_artifact_pin_keys` 并插入新 `blob_keys`。
       - `Unpin(ctx, holder)`：`holder = strings.TrimSpace(holder)`，空串返回错误 `errors.New("artifact pin holder is required")`（对齐 `MemoryPinStore.Unpin`）；执行 `DELETE FROM nib_artifact_pins WHERE holder = $1`（外键 `ON DELETE CASCADE` 级联删除 keys），不存在时幂等返回 `nil`。
       - `Get` / `List`：使用**单条 `LEFT JOIN` 查询**（`ORDER BY p.holder ASC, k.blob_key ASC`），以 `pgtype.Text` 扫描可空 `k.blob_key`（保留 0-key pin 且避免双查询撕裂读），扫描 `generation < 0` 时报错拒止。
       - **`IsProtected(key string) bool` Fail-Closed 铁律**：若已关闭直接返回 `true`；否则使用有界超时（`5s`）查询 `SELECT EXISTS(SELECT 1 FROM nib_artifact_pin_keys WHERE blob_key = $1)`；**DB 报错或超时一律 Fail-Closed 返回 `true`**。
       - **`ProtectedBlobKeys() map[string]struct{}` 契约**：使用同样有界超时（`5s`），DB 报错/超时/已关闭时返回非 nil 空 map（绝不 panic）；godoc 明确标注该方法仅用于可观测性/尽力展示，**严禁作为 GC 删除放行依据**（GC 必须走 Fail-Closed 的 `IsProtected`）。
- **严禁触碰的禁区**：
  - 严禁修改 `DecisionStore` 或 `PinStore` 接口签名；
  - 严禁本片改动 `nib/cmd/nib/server_cmd.go` 或 `internal/cli/server_cmd.go` 接线（留给 `309`、`310`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/server/decision_store_postgres.go` | 实现 `PostgresDecisionStore`（含非导出 `decisionStoreDB` 注入接口以支持无真库单测） |
| Create | `nib/server/decision_store_postgres_test.go` | 覆盖 `Save`/`Get`/`List`、空 ID 拒止、`TEXT` JSON 字节往返保真、`AnsweredAt` NULL 映射与关闭后拒止单测 |
| Create | `nib/artifact/pin_postgres.go` | 实现 `PostgresPinStore`（含非导出 `pinStoreDB`/`pinStoreTx` 注入接口、`KeyGuard.Protect` 事务替换、单条 `LEFT JOIN` 与 Fail-Closed `IsProtected`） |
| Create | `nib/artifact/pin_postgres_test.go` | 覆盖 `Pin`/`Unpin`/`Get`/`List`、0-key pin、`resolvePinCreatedAt`、`Generation` 溢出与 DB 故障/关闭下 `IsProtected=true` & `ProtectedBlobKeys` 安全单测 |

---

## 3. 实施要点与验收门禁

1. **核心测试覆盖**：
   - `PostgresDecisionStore` 断言带特定键序/空格的 `Metadata`/`Answer` 往返后逐字节一致；
   - `PostgresPinStore` 断言 `Pin` 事务经 `KeyGuard.Protect` 执行、0-key pin 正常读回、DB 断连/超时与 `Close()` 后 `IsProtected` 强制返回 `true`、`ProtectedBlobKeys()` 不 panic 且返回非 nil map。
2. **验收命令**：
   - `go test -race ./nib/server/... ./nib/artifact/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
