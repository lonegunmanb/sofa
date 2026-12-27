# 分片 295a：插件 `ExecutorSchema` 契约与纯 Go `SchemaStore` 三后端（`Memory` / `File` / `Dapr`）

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§5.2）与前置分片 [293a-event-journal-store-backends.md](./293a-event-journal-store-backends.md)、[294a-task-run-ref-and-run-store.md](./294a-task-run-ref-and-run-store.md)。
> **所属阶段**：Stage 17 Track D（插件 `TaskTypeSchema` 注册表第 1 片：冻结 Schema 线协议 DTO、全字段防注入校验与零 SQLite `Memory`/`File`/`Dapr` 三后端存储层）
> **前置依赖**：`293a`、`294a`。
> **工作量预算**：`C=3 (冻结 ExecutorSchema DTO+全字段防注入校验 / Memory+File Windows 安全原子存储 / Dapr ETag+3MiB 有界裁剪存储), B=1 (Dapr StateStore 边界), L=0 (实测存量修改仅 nib/client/types.go(232 LOC，叠加 293a/294a 后仍 < 500 LOC)；其余均为新建 nib/server/schema_store*.go), S=2 (服务端权威 UpdatedAt 防淘汰钉扎、三后端统一 MaxSchemas 淘汰优先保护内置 nib 与 Dapr ETag 缓存失效/并发重试), G=0 => SWU=6`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **冻结 `ExecutorSchema` 线协议 DTO（`nib/client/types.go`）**：
     - 在 `nib/client/types.go` 冻结以下结构体（`nib/server` 以类型别名零漂移复用；可选 slice/map 响应字段加 `//nolint:tmgocheck` 满足 `check-go-quality.go`）：
       ```go
       const BuiltinSchemaService = "nib"

       type StageDefinition struct {
           ID    string `json:"id"`
           Label string `json:"label"`
           Color string `json:"color,omitempty"`
       }

       type TaskCapabilities struct {
           Checkpoint bool `json:"checkpoint"`
           Pause      bool `json:"pause"`
           Decision   bool `json:"decision"`
           LiveQuery  bool `json:"live_query"`
           Readiness  bool `json:"readiness"`
       }

       type TaskKindSchema struct {
           Kind          string            `json:"kind"`
           DisplayName   string            `json:"display_name"`
           Description   string            `json:"description,omitempty"`
           Icon          string            `json:"icon,omitempty"`
           PayloadSchema json.RawMessage   `json:"payload_schema,omitempty"` // Draft 2020-12 JSON Schema
           Stages        []StageDefinition `json:"stages,omitempty"`
           Capabilities  TaskCapabilities  `json:"capabilities"`
       }

       type ExecutorSchema struct {
           Service     string           `json:"service"`
           Executor    string           `json:"executor"`
           DisplayName string           `json:"display_name"`
           Version     string           `json:"version,omitempty"`
           TaskKinds   []TaskKindSchema `json:"task_kinds"`
           UpdatedAt   time.Time        `json:"updated_at,omitempty"`
       }

       type CatalogResponse struct {
           Schemas []ExecutorSchema `json:"schemas"`
       }
       ```
  2. **实现纯 Go 零 SQLite `SchemaStore` 契约、全字段防注入校验与 `MemorySchemaStore`（新建 `nib/server/schema_store.go`）**：
     - 导出配置、哨兵错误、接口与构造器：
       - `SchemaStoreConfig{MaxSchemas int (默认 256), MaxPayloadBytes int (Dapr 后端默认 3 << 20), Clock func() time.Time}`；
       - 哨兵错误：`ErrInvalidSchema`、`ErrSchemaPayloadTooLarge`；
       - 接口 `SchemaStore`：`Put(ctx, schema client.ExecutorSchema) (client.ExecutorSchema, error)`、`Get(ctx, service, executor string) (client.ExecutorSchema, bool, error)`、`List(ctx) ([]client.ExecutorSchema, error)`、`Close() error`；
       - 构造器：`NewMemorySchemaStore(cfg)`、`NewFileSchemaStore(path, cfg)`、`NewDaprSchemaStore(client, cfg)`；
     - **全字段严格防注入/防 DoS 校验（全部失败包装 `ErrInvalidSchema`，纯 Go 无包级正则）**：
       - `Service` 与 `Executor`：长度 `1..64`、无首尾空白、ASCII `[A-Za-z0-9._-]` 且严禁 `"."`、`".."`、`"*"`；主键为 `(Service, Executor)`；
       - `ExecutorSchema.DisplayName`：`strings.TrimSpace(s) != ""`、`<= 128` 字节、合法 UTF-8 且无控制字符（`< 0x20` 或 `0x7f`）；
       - `ExecutorSchema.Version`：可选，`<= 64` 字节、合法 UTF-8 且无控制字符；
       - `TaskKinds`：`1..64` 项，每项 `Kind` 唯一（`1..64`、无首尾空白、ASCII `[A-Za-z0-9._:/-]`）：
         - `DisplayName`：`strings.TrimSpace(s) != ""`、`<= 128` 字节、合法 UTF-8 无控制字符；
         - `Description`：可选，`<= 2048` 字节、合法 UTF-8（允许 `\n`/`\t`，禁止其余控制字符 `< 0x20` 或 `0x7f`）；
         - `Icon`：可选，`<= 64` 字节、无首尾空白、ASCII `[A-Za-z0-9._-]`（杜绝 UI 图标名注入）；
         - `PayloadSchema`：先验原始长度 `len(raw) <= 128 << 10`（`128 KiB`），再 `trimmed := bytes.TrimSpace(raw)`；若 `len(trimmed) == 0` 归一化为 `nil`；否则强制 `trimmed[0] == '{' && json.Valid(trimmed)`；
         - `Stages`：`<= 32` 项，每项 `ID` 唯一（`1..64`、无首尾空白、ASCII `[A-Za-z0-9._:-]`）、`Label`（`strings.TrimSpace != ""`、`<= 128` 字节、合法 UTF-8 无控制字符）、`Color`（可选、`<= 32` 字节、ASCII `[A-Za-z0-9#-]`，杜绝前端 CSS 注入）；
     - **防伪造 `UpdatedAt` 淘汰钉扎与三后端统一确定性淘汰**：
       - `Put` **无条件以服务端时钟覆写 `schema.UpdatedAt = clock().UTC()`**（彻底忽略客户端传入的 `UpdatedAt`，防止伪造 `2099-01-01` 永久霸占槽位）；
       - 全部三后端共享同一淘汰函数 `evictOverflowSchemas(items, keepKey, maxSchemas)`：当 `len(items) > maxSchemas`（循环守卫 `len(items) > 1`）时，**绝不淘汰本次写入的 `keepKey`**，优先淘汰非 `BuiltinSchemaService`（`"nib"`）条目再淘汰 `"nib"` 条目，同类内按 `UpdatedAt` 升序、同时间戳按 `(Service, Executor)` 字典序确定性淘汰；
       - **完整递归深拷贝 `cloneExecutorSchema`**：深拷贝 `TaskKinds` 切片、每项的 `PayloadSchema` 字节切片与 `Stages` 切片；`List` 按 `(Service, Executor)` 字典序返回非 nil 深拷贝切片 `[]client.ExecutorSchema{}`。
  3. **实现 `FileSchemaStore`（新建 `nib/server/schema_store_file.go`）、`DaprSchemaStore`（新建 `nib/server/schema_store_dapr.go`）及全量存储单测（新建 `nib/server/schema_store_test.go`）**：
     - **`FileSchemaStore`（Windows 安全原子持久化）**：版本化文档 `{Version: 1, Schemas: []ExecutorSchema}`；`Put` 先基于 `candidate` 执行 `persistLocked`（`0o600` 临时文件 + `Sync` + `Close` + 复用 `293a` Windows 重试替换助手，零长期打开句柄），**落盘成功后再更新内存 `s.items`**；`load()` 对 `os.ErrNotExist` 视为空库，校验 `Version == 1`、逐条运行全字段校验并拒绝重复 `(Service, Executor)`；
     - **`DaprSchemaStore`（复用 `293a` `DaprStateClient` 与懒求值 `DaprStateClientAdapter`）**：键 `"nib:schemas:v1"` 存于 `daprhost.StateStoreComponentName`（`"sofa-statestore"`）；首写传 `Etag: nil` + `StateConcurrencyFirstWrite`/`StateConsistencyStrong` + 最多 `8` 轮重试（遇 `ErrInvalidSchema`/`ErrSchemaPayloadTooLarge`/`ctx.Err()` 立即早停）；写后清空 `cachedEtag = ""`；`Get`/`List` 仅当 `item != nil && len(item.Value) > 0 && item.Etag != "" && item.Etag == cachedEtag` 命中缓存（空/缺失清空缓存返空）；序列化超 `MaxPayloadBytes`（默认 `3 MiB`）时复用上述确定性淘汰规则裁剪（守卫 `len(items) > 1`，单条自身超限返 `ErrSchemaPayloadTooLarge`）；
     - 新增 `nib/server/schema_store_test.go`：覆盖三后端 `Put`/`Get`/`List`、全字段校验（`" "` DisplayName、CSS 注入 `Color`、`Icon`、超 `128 KiB` / 非对象 `PayloadSchema`、重复 `Kind`/`Stage.ID`）、客户端伪造未来 `UpdatedAt` 被服务端时钟覆写、跨三后端统一 `MaxSchemas` 淘汰优先保护 `"nib"` 内置 Schema、递归深拷贝隔离、`FileSchemaStore` 写失败不脏内存/重启加载/重复键拦截，以及 `DaprSchemaStore` 首写 `Etag: nil`/8 轮冲突重试/缓存失效与 `ErrSchemaPayloadTooLarge`。
- **严禁触碰的禁区**：
  - 严禁在 `go.mod` 引入 SQLite 或 CGo；
  - 严禁信任客户端传入的 `ExecutorSchema.UpdatedAt`；
  - 严禁在本片修改 `nib/server/{server,task_events}.go`、`cmd/nib/server_cmd.go`、`executor.proto` 或实现 `TaskStageAggregator`（依次由 `295b`、`295c`、`295d` 完成）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/client/types.go` | 冻结 `BuiltinSchemaService` 与 `StageDefinition`/`TaskCapabilities`/`TaskKindSchema`/`ExecutorSchema`/`CatalogResponse` |
| Create | `nib/server/schema_store.go` | 定义 `SchemaStoreConfig`/`SchemaStore`、哨兵错误、全字段防注入校验、递归深拷贝、统一确定性淘汰与 `MemorySchemaStore` |
| Create | `nib/server/schema_store_file.go` | 实现 Windows 安全的 `FileSchemaStore`（先落盘后更新内存、`0o600` 原子替换、`os.ErrNotExist` 容错与重复键拒绝） |
| Create | `nib/server/schema_store_dapr.go` | 实现 `DaprSchemaStore`（首写 `Etag: nil`、8 轮重试与确定性早停、ETag 缓存失效与 `3 MiB` 裁剪） |
| Create | `nib/server/schema_store_test.go` | 覆盖 `Memory`/`File`/`Dapr` 三后端全字段校验、防时间钉扎、内置 `"nib"` 优先保护、深拷贝与 ETag/`3 MiB` 边界单测 |

---

## 3. 实施要点与验收门禁

1. **防注入、防时间钉扎与三后端一致铁律**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`StageDefinition.Color` 与 `TaskKindSchema.Icon` 必须严格限制为安全 ASCII 字符集杜绝前端注入；`Put` 必须以服务端时钟强制覆写 `UpdatedAt`；三后端共享同一确定性 `MaxSchemas` 淘汰规则且优先保护 `"nib"` 内置 Schema。
2. **验收命令**：
   - `go test -race ./nib/server/... ./nib/client/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
