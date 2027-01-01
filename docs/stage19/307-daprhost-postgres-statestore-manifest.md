# 分片 307：`nib/daprhost` 外部 Dapr `state.postgresql` v2 组件配置渲染与校验

> **上位规范**：执行本分片前必须通读 [external-dapr-postgres-and-migration-design.md](./external-dapr-postgres-and-migration-design.md)（§2、§3.2、§3.4）。
> **所属阶段**：Stage 19（Dapr Actor State Store 的 PostgreSQL v2 组件配置契约）
> **前置依赖**：无。
> **工作量预算**：`C=2 (StateStoreOptions 抽象支持 state.sqlite 与 state.postgresql v2 / RenderPostgresStateStoreYAML 渲染与安全校验), B=2 (nib/daprhost ComponentsOptions API + Dapr state.postgresql v2 manifest 契约), L=1 (433 LOC nib/daprhost/components.go), S=2 (明文 DSN 默认拒止与单一 auth.secretStore 校验 / Schema 限定 tablePrefix 与 nib_ 前缀冲突拦截), G=0 => SWU=7`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **扩展 `nib/daprhost/components.go` 支持 `StateStoreOptions`（并加入 `ComponentsOptions.StateStore`）**：
     - 常量：
       - `StateStoreTypeSQLite = "state.sqlite"`（默认值，100% 保持现有本地嵌入式 `daprhost` 行为）
       - `StateStoreTypePostgres = "state.postgresql"`（Dapr `v2` 组件，`spec.version: v2`）
     - 类型定义：
       - `SecretRef{Name string, Key string}`（`Name` 必填，`Key` 可选 `omitempty`）；
       - `StateStoreOptions`：
         - `Type string`（空则默认 `state.sqlite`）
         - `Schema string`（可选 PostgreSQL Schema，校验 `^[a-z_][a-z0-9_]{0,62}$`；非空时渲染为 `<schema>.<tablePrefix>` 与 `<schema>.<metadataTableName>`）
         - `TablePrefix string`（默认 `"dapr_actor_"`，对应 Dapr v2 `tablePrefix`，生成表 `dapr_actor_state`；允许空串或满足 `^[a-z_][a-z0-9_]{0,57}$` 以保证 `len(prefix)+len("state") <= 63`）
         - `MetadataTableName string`（默认 `"dapr_actor_metadata"`，校验 `^[a-z_][a-z0-9_]{0,62}$`）
         - `CleanupInterval string`（默认 `"1h"`；非空时必须通过 `time.ParseDuration` 或为非负十进制整数秒字符串）
         - `SecretStore string`（单一顶层 `auth.secretStore` 真源）
         - `ConnectionString string` + `AllowPlaintextConnectionString bool`（默认 `false`；仅当显式开启 `AllowPlaintextConnectionString: true` 时允许渲染明文 `connectionString`，否则 Fail-Closed 拒止且报错绝不回显 DSN）
         - `ConnectionStringSecretRef *SecretRef`（生产推荐，通过 `secretKeyRef` 引用连接串）
         - `PrimaryEncryptionKeySecretRef *SecretRef`（可选，通过 `secretKeyRef` 启用客户端加密）
     - 校验规则（`normalized()`）：
       - `state.sqlite` 禁止携带任何 Postgres 专属字段；
       - `state.postgresql` 必须二选一提供 `ConnectionString`（配合 `AllowPlaintextConnectionString: true`）或 `ConnectionStringSecretRef`（不可同空或同设）；
       - 只要 `ConnectionStringSecretRef != nil || PrimaryEncryptionKeySecretRef != nil`，`SecretStore` 必填；若两者皆空，`SecretStore` 必须为空；
       - 计算有效状态表名 `effectiveStateTable := tablePrefix + "state"`，禁止 `effectiveStateTable` 或 `MetadataTableName` 使用 `nib_` 前缀，且禁止两者重名；
       - 渲染 YAML 固定 `metadata.name: sofa-statestore`、`spec.type: state.postgresql`、`spec.version: v2`、`actorStateStore: "true"`、`tablePrefix`、`metadataTableName`、`cleanupInterval`，并在存在任意 `secretKeyRef` 时输出顶层 `auth.secretStore`。
  2. **`WriteComponentsWithOptions` 兼容与 `RenderPostgresStateStoreYAML(opts StateStoreOptions) ([]byte, error)`**：
     - `RenderPostgresStateStoreYAML` 将空 `opts.Type` 默认补全为 `StateStoreTypePostgres`，若显式传入非 `StateStoreTypePostgres`（如 `state.sqlite`）则报错。
     - `WriteComponentsWithOptions` 当 `opts.StateStore.Type == StateStoreTypePostgres` 且 `keyFilePath == ""` 时跳过 `local-secrets.yaml`（但若 `opts.StateStore.SecretStore == SecretStoreComponentName` 则报错要求提供 `keyFilePath`）；`state.sqlite` 路径行为 100% 不变。
- **严禁触碰的禁区**：
  - 严禁改变 `WriteComponents(stateDir, keyFilePath)`、零值 `ComponentsOptions{}` 或 `nib/daprhost/manager.go` 的默认嵌入式 SQLite 行为；
  - 严禁在 `nib/daprhost` 中引入 `pgx` 驱动或数据库连接逻辑。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/daprhost/components.go` | 新增 `StateStoreOptions`、`SecretRef`、`StateStoreTypePostgres`、`RenderPostgresStateStoreYAML` 并接入 `ComponentsOptions.StateStore` |
| Modify | `nib/daprhost/components_test.go` | 覆盖 `state.postgresql` v2 `tablePrefix`/Schema 渲染、明文 DSN 默认拒止、`secretKeyRef` 与单一 `auth.secretStore`、`nib_` 冲突拒止、`CleanupInterval` 校验与零值 `state.sqlite` 回归测试 |

---

## 3. 实施要点与验收门禁

1. **核心测试覆盖**：
   - 验证 `WriteComponentsWithOptions` 零值 `ComponentsOptions{}` 输出与改造前逐字节一致；
   - 验证未设 `AllowPlaintextConnectionString: true` 时传入 `ConnectionString` 被拒绝且报错不含密码原文；
   - 验证 `RenderPostgresStateStoreYAML` 启用 `Schema: "app_ns"` + `ConnectionStringSecretRef` + `PrimaryEncryptionKeySecretRef` 时输出 `spec.version: v2`、`tablePrefix: "app_ns.dapr_actor_"`、`metadataTableName: "app_ns.dapr_actor_metadata"`、`auth.secretStore`。
2. **验收命令**：
   - `go test -race ./nib/daprhost/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
