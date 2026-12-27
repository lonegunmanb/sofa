# 分片 295b：`PUT /api/v1/schemas/{service}/{executor}`、`GET /api/v1/catalog`、`nib/client` SDK 与 CLI 接线

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§5.2）与前置分片 [291a-multi-principal-auth-and-endpoint-isolation.md](./291a-multi-principal-auth-and-endpoint-isolation.md)、[291b-workers-ws-and-task-events-isolation.md](./291b-workers-ws-and-task-events-isolation.md)、[294b-runs-api-hybrid-topology-and-client.md](./294b-runs-api-hybrid-topology-and-client.md)、[295a-schema-dtos-and-schema-store.md](./295a-schema-dtos-and-schema-store.md)。
> **所属阶段**：Stage 17 Track D（插件 `TaskTypeSchema` 注册表第 2 片：Schema/Catalog REST 路由、防投毒权限边界、`nib/client` SDK 与服务端 CLI 接线）
> **前置依赖**：`291a`、`291b`、`294b`、`295a`。
> **工作量预算**：`C=3 (PUT schemas+防投毒鉴权 / GET catalog+跨租户与内置 nib 可见性 / nib/client SDK 与 cmd/nib CLI 接线), B=2 (nib/server REST 边界 + nib/client 与 cmd/nib 入口), L=1 (实测存量非测试代码: nib/server/server.go(581) + cmd/nib/server_cmd.go(318) = 899 LOC，叠加 291a–294b 后仍 <= 1,500 LOC；另新建 nib/server/schemas.go 与 nib/client/schemas.go), S=2 (内置 nib 仅集群 admin 可写防全局投毒、2 MiB 请求体 413 映射与多存储失败路径关闭防句柄泄漏), G=0 => SWU=8`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **实现 `PUT /api/v1/schemas/{service}/{executor}` 与 `GET /api/v1/catalog` 并接入 `Server` 生命周期（新建 `nib/server/schemas.go` + 修改 `nib/server/server.go`）**：
     - **`nib/server/server.go`**：
       - `Config` 新增 `Schemas SchemaStore`（为空时在 `applyServerDefaults` 默认构造 `NewMemorySchemaStore(SchemaStoreConfig{Clock: cfg.Clock})`）；
       - 导出 `func (s *Server) Schemas() SchemaStore`（镜像 `Runs()`/`EventJournal()`）；
       - 在 `mountAuthedRoutes` 挂载 `authed.Put("/schemas/{service}/{executor}", s.handlePutSchema)` 与 `authed.Get("/catalog", s.handleGetCatalog)`；
       - 在 `Stop(ctx)` 中置于 `if !notStarted` 之外且在 `s.actorBus.Shutdown()` 之后（绝不在 `StopPublic(ctx)` 中）幂等调用 `s.cfg.Schemas.Close()`；
     - **新建 `nib/server/schemas.go` 实施严格防跨租户及内置 `"nib"` 投毒的鉴权与错误映射**：
       - **`PUT /api/v1/schemas/{service}/{executor}`**：
         1. 提取并校验 URL 路径参数 `service := strings.TrimSpace(chi.URLParam(r, "service"))`、`executor := strings.TrimSpace(chi.URLParam(r, "executor"))`（空串返 `400 INVALID_SCHEMA`）；
         2. **按服务边界实施严格最小权限（早于 `Schemas == nil` 检查与 JSON 解码）**：
            - 当 `service == client.BuiltinSchemaService`（`"nib"`）：强制调用 `291b` 的 **`s.requireClusterAdmin(w, r)`**（要求 `principal.IsAdmin() && principal.IsWildcard()`，`nil` 返 `401 UNAUTHORIZED`，非集群 `admin` 包括通配 `controller` 均返 `403 FORBIDDEN_ROLE`，彻底封堵非管理员向全租户可见内置命名空间投毒）；
            - 其他所有 `service`：依次调用 `s.requireMutateRole(w, r)`（`403 FORBIDDEN_ROLE`）与 `s.requireNamespace(w, r, service)`（`403 FORBIDDEN_NAMESPACE`）；
         3. 检查 `s.cfg.Schemas == nil` → `503 SCHEMA_STORE_UNAVAILABLE`；
         4. 严格解码 `client.ExecutorSchema`（请求体上限 `maxSchemaBodyBytes = 2 << 20` (`2 MiB`)、`DisallowUnknownFields()` + 尾随 EOF 检查）：若错误满足 `errors.As(err, &maxBytesErr)`（`*http.MaxBytesError`）返回 **`413 SCHEMA_PAYLOAD_TOO_LARGE`**，其余解码错返 `400 INVALID_INPUT`；
         5. 路径/正文一致性：若 `schema.Service != "" && schema.Service != service` 或 `schema.Executor != "" && schema.Executor != executor` 返回 `400 INVALID_SCHEMA`；为空时自动回填路径中的 `service`/`executor`；
         6. 调 `saved, err := s.cfg.Schemas.Put(r.Context(), schema)`：映射 `ErrInvalidSchema -> 400 INVALID_SCHEMA`、`ErrSchemaPayloadTooLarge -> 413 SCHEMA_PAYLOAD_TOO_LARGE`、其余错 `502 SCHEMA_STORE_ERROR`；成功返回 `200 OK` + `saved`；
       - **`GET /api/v1/catalog`**：
         1. `principal := principalFromContext(r.Context())`（`nil -> 401 UNAUTHORIZED`）；经 `parseRequestQuery(w, r)` 读取并 `strings.TrimSpace` 可选查询参数 `service` 与 `executor`；
         2. 若 `service != ""` 且 `!principal.IsWildcard()` 且 `service != client.BuiltinSchemaService && !principal.AllowsNamespace(service)` → 立即返 `403 FORBIDDEN_NAMESPACE`；
         3. 检查 `s.cfg.Schemas == nil` → `503 SCHEMA_STORE_UNAVAILABLE`；调 `items, err := s.cfg.Schemas.List(r.Context())`（错返 `502 SCHEMA_STORE_ERROR`）；
         4. 过滤：仅保留满足 `principal.IsWildcard() || item.Service == client.BuiltinSchemaService || principal.AllowsNamespace(item.Service)` 且命中可选 `service`/`executor` 条件的 Schema；返回 `200 OK` + 非 nil `client.CatalogResponse{Schemas: []client.ExecutorSchema{}}`。
  2. **实现 `nib/client/schemas.go` SDK 与 `cmd/nib/server_cmd.go` 启动配置接线**：
     - 新建 `nib/client/schemas.go` 实现：
       - `func (c *Client) PutSchema(ctx context.Context, schema ExecutorSchema) (*ExecutorSchema, error)`：校验 `strings.TrimSpace(schema.Service)` 与 `strings.TrimSpace(schema.Executor)` 非空（否则返回客户端参数错误），经 `url.PathEscape` 构造 `/api/v1/schemas/{service}/{executor}` 发起 `PUT`；
       - `func (c *Client) GetCatalog(ctx context.Context, service, executor string) (*CatalogResponse, error)`：将去空白非空的 `service`/`executor` 编入 `url.Values` 发起 `GET /api/v1/catalog`；
     - 在 `cmd/nib/server_cmd.go` 新增标志 `--schema-store-backend`（默认 `"file"`）与 `--schema-store-max-schemas`（默认 `256`）：
       - 在 `runServerCommand`（`ensureStateDir`/`BlobStore`/`daprhost` 初始化前）规范化 `backend := strings.ToLower(strings.TrimSpace(cfg.schemaStoreBackend))` 并严格校验 `backend ∈ {"file","dapr"}` 与 `cfg.schemaStoreMaxSchemas > 0`；
       - 在 `newServerBundle` 保持零值单测兼容（`"" -> "file"`、非法非空值报错，`<= 0 -> 256`，`backend == "file" && strings.TrimSpace(base.stateDir) == ""` 回落 `NewMemorySchemaStore`），按模式注入 `FileSchemaStore`（`<state-dir>/nib-schemas.json`）或 `DaprSchemaStore`（`DaprStateClientAdapter{ClientProvider: provider}`）；任意后续初始化或 `server.New` 失败时按序关闭已打开的 `eventJournal`、`runStore` 与 `schemaStore`。
  3. **全量分层安全与线协议测试**：
     - 新增 `nib/server/schemas_test.go`：覆盖 `PUT /schemas` 防跨 NS 投毒、**通配 `controller` 写 `"nib"` 返 `403 FORBIDDEN_ROLE` 而集群 `admin` 放行**、`readonly` 返 `403`、超 `2 MiB` 请求体返 `413 SCHEMA_PAYLOAD_TOO_LARGE`、路径与 body `Service`/`Executor` 不一致返 `400`、`Schemas == nil` 返 `503` 与 `List`/`Put` 错返 `502`、`GET /catalog` 对非通配主体同时返回本 NS 与内置 `"nib"` 且隐藏外租户 Schema、显式查外租户 `?service=` 返 `403` 与 `Stop(ctx)` 关闭存储；
     - 新增 `nib/client/schemas_test.go`：覆盖 `Client.PutSchema`（含空字段校验与路径转义）与 `Client.GetCatalog`（含查询编码与 `*APIError` 还原）；
     - 新增 `cmd/nib/server_cmd_schemas_test.go`（`package main`）：覆盖 `--schema-store-*` 启动校验、`newServerBundle` 零值兼容/`"file"`/`"dapr"` 注入与失败关闭零泄漏。
- **严禁触碰的禁区**：
  - 严禁允许非集群 `admin`（含通配 `controller`）写入 `service == "nib"` 的内置 Schema；
  - 严禁在 `StopPublic(ctx)` 中关闭 `SchemaStore`；
  - 严禁在本片修改 `nib/server/task_events.go`、实现 `TaskStageAggregator` 或修改 `executor.proto` / `nib/worker/*`（依次由 `295c` 与 `295d` 完成）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/server/schemas.go` | 实现 `PUT /api/v1/schemas/{service}/{executor}`（集群 admin 保护 `"nib"`、`2 MiB` `413` 映射）与 `GET /api/v1/catalog`（跨 NS 隔离 + `"nib"` 共享可读） |
| Modify | `nib/server/server.go` | `Config` 新增 `Schemas`、导出 `Schemas()`、挂载 2 条路由并在 `Stop(ctx)` 幂等关闭 |
| Create | `nib/client/schemas.go` | 实现 `Client.PutSchema`（路径转义与非空校验）与 `Client.GetCatalog`（查询参数编码） |
| Modify | `cmd/nib/server_cmd.go` | 新增 `--schema-store-{backend,max-schemas}` 校验、`newServerBundle` 零值兼容双后端注入与多存储失败关闭 |
| Create | `nib/server/schemas_test.go` | 覆盖 `/schemas` 与 `/catalog` 全权限矩阵（含通配 `controller` 写 `"nib"` 拦截）、`413`/`503`/`502` 错误映射与停机关闭 |
| Create | `nib/client/schemas_test.go` | 覆盖 `Client.PutSchema` 与 `Client.GetCatalog` 线协议编解码及错误还原 |
| Create | `cmd/nib/server_cmd_schemas_test.go` | `package main` 覆盖 `--schema-store-*` 启动校验、`newServerBundle` 零值兼容与失败清理 |

---

## 3. 实施要点与验收门禁

1. **防全局投毒与零泄漏纪律**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；写入 `service == "nib"` 必须经过 `requireClusterAdmin`；超 `maxSchemaBodyBytes` (`2 MiB`) 必须准确映射 `413 SCHEMA_PAYLOAD_TOO_LARGE`；`Stop(ctx)` 必须在 `if !notStarted` 之外且在 `actorBus.Shutdown()` 之后幂等关闭 `SchemaStore`。
2. **验收命令**：
   - `go test -race ./nib/server/... ./nib/client/... ./cmd/nib/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
