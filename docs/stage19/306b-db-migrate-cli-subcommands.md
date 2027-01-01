# 分片 306b：一次性数据库迁移子命令（`nib db` 与 `sofa db`）

> **上位规范**：执行本分片前必须通读 [external-dapr-postgres-and-migration-design.md](./external-dapr-postgres-and-migration-design.md)（§3.3、§3.4）。
> **所属阶段**：Stage 19（一次性数据库初始化与升级 CLI 入口）
> **前置依赖**：`306a`。
> **工作量预算**：`C=3 (nib/cmd/nib 统一 usageError 退出码 2 支持 / nib db migrate|status 子命令 / sofa db migrate|status 子命令), B=2 (nib CLI 命令树 + sofa CLI 命令树对接 pgmigrate.Runner), L=0 (新增命令文件 + main.go/command.go 轻量注册), S=3 (退出码真值表 0/1/2 与多余位置参数拒止 / 凭据非默认绑定防 --help 泄漏与脱敏输出 / DryRun 与 CreateSchema 边界), G=0 => SWU=8`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **补齐 `nib/cmd/nib/main.go` 退出码 `2` 契约**：
     - 引入 `usageError` 与 `root.SetFlagErrorFunc`，使参数解析错误、非法 flag 值或多余位置参数统一返回退出码 `2`（与 `internal/cli/command.go` 保持一致），其余运行期错误返回 `1`，成功返回 `0`。
  2. **新增 `nib db` 命令组（`nib/cmd/nib/db_cmd.go`，注册到 `nib/cmd/nib/main.go`）**：
     - `migrate` 与 `status` 均强制 `Args: noArgsUsage`（拒绝意外位置参数，防止把原始 DSN 误传为位置参数被忽略）。
     - **精确标志划分**：
       - `db` 持久标志（`migrate` 与 `status` 共享）：`--postgres-dsn`（Cobra 默认值**必须为 `""`**，严禁将 env 写入 `DefValue` 以防 `--help` 泄漏明文密码；帮助文本注明推荐通过环境变量 `NIB_POSTGRES_DSN` 传入避免 `ps` 暴露）、`--postgres-schema`（默认 `""`，运行期解析 `NIB_POSTGRES_SCHEMA` -> `"public"`）、`--connect-timeout`（默认 `10s`，必须 `> 0`）、`--json`（默认 `false`）；
       - `db migrate` 专属标志：`--create-schema`（默认 `false`）、`--lock-timeout`（默认 `30s`，必须 `> 0`）、`--dry-run`（默认 `false`）。
     - **连接前参数校验（全部返回 `usageError` 退出码 `2`，不拨号数据库）**：缺失 DSN、`pgstore.ValidateDSN` 失败（报错脱敏）、`pgstore.ValidateSchemaName` 失败、`--connect-timeout <= 0` 或 `--lock-timeout <= 0`。
     - **`--create-schema` 边界契约**：`schema == "public"` 时为幂等 no-op；`--create-schema --dry-run` 严禁执行 `CREATE SCHEMA`；缺少建 Schema 权限时 Fail-Closed 返回脱敏错误并退出 `1`。
     - **JSON 输出契约**：直接序列化 `306a` 冻结的 `pgmigrate.MigrateResult`（`db migrate --json`）与 `pgmigrate.SchemaStatus`（`db status --json`）；发生错误时 `stdout` 保持为空，脱敏错误输出到 `stderr`。
     - **`db status` 退出码真值表**：
       - `up_to_date` / `uninitialized` / `outdated`：查询成功即退出 `0`（通过 `state` 字段清晰报告状态，便于脚本判断）；
       - `too_new` / `checksum_mismatch` / `corrupted`：先将 `SchemaStatus` 输出至 `stdout`（便于机器诊断），再返回错误退出 `1`（Fail-Closed）；
       - 连接/查询失败：退出 `1`；参数非法：退出 `2`。
     - 真实连接池必须 `defer pool.Close()`。
  3. **新增 `sofa db` 命令组（`internal/cli/db_cmd.go`，注册到 `internal/cli/command.go`）**：
     - 共享完全一致的标志、退出码真值表与 `pgmigrate.MigrateResult` / `SchemaStatus` JSON 契约；
     - 环境变量必须通过 `lookupEnvFunc(opts)` 读取（禁止裸 `os.Getenv`），优先级：`--postgres-dsn` > `SOFA_POSTGRES_DSN` > `NIB_POSTGRES_DSN`（`schema` 同理回退 `"public"`），均做 `strings.TrimSpace`；
     - `Args: usageArgs(cobra.NoArgs)`；提供可注入测试钩子（包内工厂函数）支持 Tier 1 单测。
- **严禁触碰的禁区**：
  - 严禁本片修改 `nib server` 或 `sofa server` 启动流程（留给 `309`、`310`）；
  - 严禁在 `nib/cmd/nib/db_cmd.go` 中出现 `SOFA_*` 环境变量或 `sofa` 领域词（死守 `[NIB001]`–`[NIB004]`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/cmd/nib/main.go` | 新增 `usageError` 退出码 `2` 支持、`SetFlagErrorFunc` 并注册 `newDBCommand()` |
| Create | `nib/cmd/nib/db_cmd.go` | 实现 `nib db migrate` 与 `nib db status`（含 Runner 工厂钩子与 `defer pool.Close()`） |
| Create | `nib/cmd/nib/db_cmd_test.go` | 覆盖退出码 `0/1/2`、`--help` 不泄漏 env 密码、`status` 六态真值表、`--dry-run`/`--json` 与脱敏单测 |
| Create | `internal/cli/db_cmd.go` | 实现 `sofa db migrate` 与 `sofa db status`（`lookupEnvFunc(opts)` 回退与 `*usageError`） |
| Modify | `internal/cli/command.go` | 将 `newDBCommand(opts)` 注册到 `sofa` 根命令 |
| Create | `internal/cli/db_cmd_test.go` | 覆盖 `sofa db` 退出码 `0/1/2`、env 优先级、`--help` 不泄漏密码与脱敏断言 |

---

## 3. 实施要点与验收门禁

1. **核心测试覆盖**：
   - 设置 `NIB_POSTGRES_DSN` / `SOFA_POSTGRES_DSN` 为含明文密码串后执行 `--help`，断言输出不含明文密码；
   - 缺失 DSN、非法 schema、非正 timeout、多余位置参数均退出 `2` 且不触发建连；
   - `db status` 覆盖全部 6 种状态退出码与 JSON 字段断言。
2. **验收命令**：
   - `go test -race ./nib/cmd/nib/... ./internal/cli/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
