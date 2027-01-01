# 阶段十九（Stage 19）开发总纲：外部 Dapr 模式全面 PostgreSQL 支持与版本化数据库迁移体系（`306a`–`311b`，共 10 片）

> **总体设计真源**：[external-dapr-postgres-and-migration-design.md](./external-dapr-postgres-and-migration-design.md)
> **重要约束（NON-NEGOTIABLE）**：
> - **本地/托管模式零破坏**：`sofa server --dev` 与托管模式 `nib server` 继续默认使用嵌入式 `daprhost` + SQLite + 本地文件，不引入任何强制外部数据库依赖。
> - **外部 Dapr 模式全量 PostgreSQL 覆盖**：外部 Dapr 模式下，所有原本使用 SQLite（`actor-state.db`、`nameresolution.db`）或本地 JSON/JSONL 文件（`nib-decisions.json`、`artifact-pins.json`、`nib-runs.json`、`nib-schemas.json`、`nib-events.jsonl`）的持久化点全部提供一等 PostgreSQL 支持。
> - **专用一次性迁移任务与运行时只读门禁**：通过 `nib db migrate` / `sofa db migrate` 执行一次性初始化与版本化增量升级；服务进程启动时仅做只读 Schema 版本校验，绝不静默执行 DDL。
> - **零 CGO 与边界铁律**：纯 Go `github.com/jackc/pgx/v5`；严守 `[NIB001]`–`[NIB004]`、`nib/model` 零外部依赖与零 TLA+ 状态机改动。
> - **对抗审查状态**：本目录全部 12 份文档（总体设计 + 总纲 + 10 片微蓝图）已经过逐片独立子 Agent 对抗审查并完成全部 BLOCKER / MAJOR / MINOR 修订收敛（原 `311` 经 SWU 审计拆分为 `311a` 与 `311b`），全部 10 片均满足 `SWU <= 11 <= 12`。

---

## 一、 依赖拓扑图

```mermaid
flowchart TB
    S306a["306a\nnib/pgstore 连接池与\nnib/pgmigrate 版本化迁移引擎"]
    S306b["306b\n一次性迁移子命令\nnib db / sofa db migrate|status"]
    S307["307\nnib/daprhost 外部 Dapr\nstate.postgresql v2 渲染与校验"]
    S308a["308a\nPostgres DecisionStore &\nArtifact PinStore 后端"]
    S308b["308b\nPostgres RunStore &\nSchemaStore 后端"]
    S308c["308c\nPostgres EventJournalStore\n(单调游标/幂等/LISTEN-NOTIFY)"]
    S309["309\nnib server 外部 Dapr 模式\nPostgres 接线与启动门禁"]
    S310["310\nsofa server 外部 Dapr 分布式\nPostgres PinStore 接线与门禁"]
    S311a["311a\n真实 Postgres 迁移全生命周期\n与 5 Store 真库契约 Tier 2 E2E"]
    S311b["311b\n外部 daprd state.postgresql\n重启恢复 E2E 与三角色部署模板"]

    S306a --> S306b
    S306a --> S308a
    S306a --> S308b
    S306a --> S308c
    S306b --> S309
    S308a --> S309
    S308b --> S309
    S308c --> S309
    S306b --> S310
    S308a --> S310
    S308a --> S311a
    S308b --> S311a
    S308c --> S311a
    S307 --> S311b
    S309 --> S311b
    S310 --> S311b
    S311a --> S311b
```

---

## 二、 全量 10 切片 SWU 量化预算索引表（`306a`–`311b`）

| 切片 | 蓝图文档 | C | B | L | S | G | SWU | 等级 | 前置依赖 |
| :---: | :--- | :-: | :-: | :-: | :-: | :-: | :-: | :-: | :---: |
| **`306a`** | [306a-pgstore-and-versioned-migration-engine.md](./306a-pgstore-and-versioned-migration-engine.md) | 5 | 2 | 0 | 4 | 0 | **11** | M | 无 |
| **`306b`** | [306b-db-migrate-cli-subcommands.md](./306b-db-migrate-cli-subcommands.md) | 3 | 2 | 0 | 3 | 0 | **8** | S | `306a` |
| **`307`** | [307-daprhost-postgres-statestore-manifest.md](./307-daprhost-postgres-statestore-manifest.md) | 2 | 2 | 1 | 2 | 0 | **7** | S | 无 |
| **`308a`** | [308a-postgres-decision-and-pin-stores.md](./308a-postgres-decision-and-pin-stores.md) | 2 | 2 | 1 | 4 | 0 | **9** | M | `306a` |
| **`308b`** | [308b-postgres-run-and-schema-stores.md](./308b-postgres-run-and-schema-stores.md) | 2 | 2 | 1 | 3 | 0 | **8** | S | `306a` |
| **`308c`** | [308c-postgres-event-journal-store.md](./308c-postgres-event-journal-store.md) | 3 | 2 | 1 | 3 | 0 | **9** | M | `306a` |
| **`309`** | [309-nib-server-external-dapr-postgres-wiring.md](./309-nib-server-external-dapr-postgres-wiring.md) | 3 | 2 | 1 | 4 | 0 | **10** | M | `306b`, `308a`–`308c` |
| **`310`** | [310-sofa-server-distributed-postgres-wiring.md](./310-sofa-server-distributed-postgres-wiring.md) | 3 | 2 | 3 | 3 | 0 | **11** | M | `306b`, `308a` |
| **`311a`** | [311a-postgres-migration-and-stores-e2e.md](./311a-postgres-migration-and-stores-e2e.md) | 3 | 2 | 0 | 4 | 2 | **11** | M | `308a`–`308c` |
| **`311b`** | [311b-external-dapr-postgres-e2e-and-deploy-docs.md](./311b-external-dapr-postgres-e2e-and-deploy-docs.md) | 3 | 3 | 0 | 3 | 2 | **11** | M | `307`, `309`, `310`, `311a` |
