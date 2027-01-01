# 分片 311a：真实 PostgreSQL 迁移全生命周期与 5 Store 真库契约 Tier 2 E2E

> **上位规范**：执行本分片前必须通读 [external-dapr-postgres-and-migration-design.md](./external-dapr-postgres-and-migration-design.md)（§3–§5）。
> **所属阶段**：Stage 19（真实 PostgreSQL Tier 2 验收第 1 片 — 迁移引擎与 5 个 Store 各自归属包测试）
> **前置依赖**：`308a`、`308b`、`308c`。
> **工作量预算**：`C=3 (pgmigrate 真库全生命周期与 4 路并发锁 E2E / PostgresPinStore 真库契约 E2E / nib/server 四 Store 真库契约与 LISTEN-NOTIFY E2E), B=2 (真实 PostgreSQL 协议边界 + NIB_TEST_POSTGRES_DSN 临时 Schema 隔离边界), L=0 (纯新增 postgres_e2e 测试文件), S=4 (未初始化-初始化-幂等-v1升v2-未来版本-篡改拒止 / 4 路并发咨询锁竞争 / RunStore 并发新建命名空间冲突与 SchemaStore 内置保护淘汰 / EventJournalStore 跨连接 LISTEN-NOTIFY 与 Gap-读时 MaxAge 真库验证), G=2 (真实 PostgreSQL 容器 Tier 2 E2E 门禁) => SWU=11`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **严格遵守 `nib` L0→L3 分层与 `[NIB001]`–`[NIB004]`（零反向依赖、零 `SOFA_*` 环境变量）**：
     - 全部 3 个真库测试文件均加 `//go:build postgres_e2e`，读取 `NIB_TEST_POSTGRES_DSN`；
     - **确定性跳过/强门禁策略**：当 `NIB_TEST_POSTGRES_DSN` 为空时，若 `NIB_REQUIRE_POSTGRES_E2E=1` 则 `t.Fatal(...)`（CI 强门禁防假绿），否则 `t.Skip(...)`（本地离线开发零阻碍）；
     - 每个测试用例创建唯一临时 Schema（如 `nib_e2e_<rand>`），`t.Cleanup` 执行 `DROP SCHEMA IF EXISTS ... CASCADE` 保证隔离与可并行。
  2. **迁移引擎真库测试（`nib/pgmigrate/migrate_e2e_test.go`，`package pgmigrate_test`）**：
     - 仅测试 `pgmigrate.Runner` / `VerifySchema`（零导入 `nib/artifact`、`nib/server`、`nib/cmd/nib`）；
     - 场景 1：空库 `VerifySchema` 返回 `ErrSchemaNotInitialized` -> `Runner.Migrate` 初始化到 `v1` -> 二次 `Migrate` 幂等返回 `Action="up_to_date"` -> `Status` 字段全一致；
     - 场景 2：注入附加 `v2` 迁移，验证 `VerifySchema` 返回 `ErrSchemaOutdated` -> `Migrate` 增量升至 `v2` 且保留 `v1` 数据 -> 旧版 Runner（最高 `v1`）面对 `v2` 返回 `ErrSchemaTooNew`；
     - 场景 3：篡改 `nib_schema_migrations` 中 `v1` 的 `checksum_sha256`，验证 `Migrate` 与 `VerifySchema` 均返回 `ErrChecksumMismatch`；
     - 场景 4：4 个 goroutine 并发对同一空 Schema 执行 `Migrate`，验证咨询锁序列化后全部成功且无 DDL 冲突错误。
  3. **`PostgresPinStore` 真库测试（`nib/artifact/pin_postgres_e2e_test.go`，`package artifact_test`）**：
     - 覆盖 `Pin`（含 0-key pin、重复 `Pin` 原子替换与 `resolvePinCreatedAt` 保留）、`Unpin` 外键级联删除、`Get`/`List`、`IsProtected`（含关闭后 Fail-Closed 返回 `true`）与 `ProtectedBlobKeys`。
  4. **`nib/server` 4 个 Postgres Store 真库测试（`nib/server/stores_postgres_e2e_test.go`，`package server_test`）**：
     - `PostgresDecisionStore`：`TEXT` 原始 JSON 字节级往返（含非规范键序/空格 `Metadata` 与 `Answer`）、幂等 `decisionsEqualAnswer`、`AnsweredAt` NULL 映射；
     - `PostgresRunStore`：真实多连接并发 `Upsert` 同一新 `run_id` 验证不同命名空间精确触发 `ErrRunNamespaceConflict`、同命名空间 `AttachTasks` 不丢任务；
     - `PostgresSchemaStore`：`MaxSchemas` 并发 `Put` 淘汰验证 `client.BuiltinSchemaService` 优先保留；
     - `PostgresEventJournalStore`：双实例跨连接 `LISTEN/NOTIFY` 实时唤醒 `Subscribe()`、重复 `EventID` 幂等、`MaxEvents`/`MaxAge` 裁剪与 `Gap`/`EarliestCursor` 边界验证。
- **严禁触碰的禁区**：
  - 严禁在 `nib/pgmigrate/` 中导入 `nib/artifact`、`nib/server` 或 `nib/cmd/nib`；
  - 严禁在 `nib/**` 中使用 `SOFA_*` 环境变量；
  - 严禁在无 `postgres_e2e` build tag 下引入任何真库依赖。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/pgmigrate/migrate_e2e_test.go` | `//go:build postgres_e2e` 真库迁移全生命周期、升级、篡改与 4 路并发咨询锁测试 |
| Create | `nib/artifact/pin_postgres_e2e_test.go` | `//go:build postgres_e2e` `PostgresPinStore` 真库 CRUD、0-key、级联与 Fail-Closed 契约测试 |
| Create | `nib/server/stores_postgres_e2e_test.go` | `//go:build postgres_e2e` Decision/Run/Schema/EventJournal 四 Store 真库并发与 `LISTEN/NOTIFY` 测试 |

---

## 3. 实施要点与验收门禁

1. **双层构建与拆仓兼容验证**：
   - 使用 `go test -tags=postgres_e2e -run=^$` 校验 E2E 包可编译且不在仓库根目录残留 `*.test` 二进制；
   - 通过 `scripts/verify-nib-standalone.go -skip-web` 验证 `nib/` 独立拆仓后真库测试仍零报错编译。
2. **验收命令**：
   - `go test -tags=postgres_e2e -run=^$ ./nib/pgmigrate/... ./nib/artifact/... ./nib/server/...`
   - `go test -race ./nib/pgmigrate/... ./nib/artifact/... ./nib/server/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/verify-nib-standalone.go -skip-web`
   - `go run ./scripts/check-go-quality.go`
