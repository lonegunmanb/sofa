# 分片 075：服务端 `/api/v1/vars`、`/api/v1/runs/{run_id}/vars` 与 `/fork` 改参重跑闭环

## 1. 目标与边界

1. 在 `internal/server` 扩展 `Backend` 接口并新增 5 个受 Bearer Token 与 Anti-CSRF 中间件保护的 REST 端点：
   - `GET /api/v1/vars`：查询指定作用域（`global` / `namespace` / `run`）已保存的输入变量列表（敏感值零线索遮盖）；
   - `PUT /api/v1/vars`：批量创建或更新指定作用域的输入变量；
   - `DELETE /api/v1/vars/{name}`：删除指定作用域的单个输入变量；
   - `GET /api/v1/runs/{run_id}/vars`：读取目标 Run 的 `.sofaplan` 源码包扫描 `VariableSchema`，结合 `Plan.Context()["var"]` 与 `ConfigActor` 三级存储返回前端可直接渲染的合并表单视图；
   - `POST /api/v1/runs/{run_id}/fork`：可选先将变更持久化到 `namespace` / `global`，再基于原 `.sofaplan` 源码包与合并后的三级变量离线重编译生成新 `.sofaplan` 并拉起全新 `run_id`。
2. **联动分片 `068` 敏感输入变量日志脱敏**：在控制面收集算力机脱敏词表时，递归提取当次 `Plan.Context()["var"]` 中所有携带 `specpkg.HasSensitiveMark` 的字符串叶子值（如敏感 `git_https_token`、`work_api_key` 等 HCL 输入变量），一并送入 `068` 的 `Redactor`，确保沙盒误打印敏感输入变量时同样被替换为 `[redacted]`。

**前置依赖**：`068`, `072`, `073`, `074`。

---

## 2. 涉及包与文件清单（严格限定 4 个核心位置）

- `internal/server/server.go`（注册新路由）
- `internal/server/handlers.go`（`Backend` 接口新增 4 个 `ConfigActor` 变量方法转发）
- `internal/server/vars_handlers.go`（新增：实现全部 `vars` 与 `fork` 处理器及 `.sofaplan` 离线重编译辅助函数）
- `internal/server/vars_fork_test.go`（新增：端到端 HTTP 单测）
- *(联动小改)* `internal/actor/node/actor.go`（或 `068` 提取计划敏感凭据的辅助函数处：追加收集 `Plan.Context()["var"]` 中带 `SensitiveMark` 的字符串值）

---

## 3. 保姆级实现细则与防坑约束

### 3.1 `Backend` 接口扩展（`internal/server/handlers.go`）

在 `Backend` 接口与 `daprBackend`（及测试 Mock Backend）中新增：
```go
UpsertVars(ctx context.Context, req *config.UpsertVarsReq) (*config.UpsertVarsResp, error)
DeleteVar(ctx context.Context, req *config.DeleteVarReq) (*config.DeleteVarResp, error)
ListVars(ctx context.Context, req *config.ListVarsReq) (*config.ListVarsResp, error)
ResolveVarsForPlan(ctx context.Context, req *config.ResolveVarsForPlanReq) (*config.ResolveVarsForPlanResp, error)
```

### 3.2 REST 契约与状态码规范（`internal/server/vars_handlers.go`）

1. **`GET /api/v1/vars?scope=global|namespace|run&namespace=...&run_id=...`**：
   - 默认 `scope=namespace`、`namespace="default"`；调用 `Backend.ListVars`，非法 `scope` 返回 `400 Bad Request`；返回 `{ scope, namespace, run_id, vars: [...] }`。
2. **`PUT /api/v1/vars`**：
   - 请求体：`{ "scope": "namespace", "namespace": "default", "run_id": "", "entries": [{ "name": "parallelism", "value": 6, "sensitive": false }, { "name": "work_api_key", "value": "sk-xxx", "sensitive": true }] }`；
   - 若 `ErrInvalidKeyName` / `ErrInvalidScope` / `ErrInvalidVarValue` 返回 `400`；若 `ErrKindConflict` 返回 `409 Conflict`；成功返回 `200 OK` `{ "updated": [...] }`。
3. **`DELETE /api/v1/vars/{name}?scope=...&namespace=...&run_id=...`**：
   - 调用 `Backend.DeleteVar`，返回 `200 OK` `{ "deleted": true|false }`。
4. **`GET /api/v1/runs/{run_id}/vars`（合并表单视图 + 基于 `PlanSHA256` 的不可变包解析缓存）**：
   - 先调 `Backend.GetRunState(ctx, runID)` 获取 `Namespace`、`PlanBlobKey` 与 `PlanSHA256`（不存在返回 `404`）；
   - **性能红线（禁止每次 GET 重复从 S3/磁盘下载解压 `.sofaplan`）**：由于同一 `PlanSHA256` 对应的 `.sofaplan` 源码包与编译期 `Plan.Context()["var"]` **100% 只读不可变**，`Server` 必须在内存中维护按 `PlanSHA256`（若为空则退化为 `PlanBlobKey`）索引的有界只读缓存（如上限 `128` 个归档指纹，存 `[]planner.VariableSchema` 与编译期快照变量映射）；**仅在首次缓存未命中时**才从 `BlobStore` 下载 `PlanBlobKey` 至 `os.MkdirTemp`、调用 `plan.LoadArchive` 解压（`defer os.RemoveAll`）并执行 `planner.ScanVariableSchemas(ctx, loaded.ConfigDir)`，后续同一或派生同构 Run 的重复查询直接 `O(1)` 内存命中，彻底杜绝刷新页面触发 S3 下载与 ZIP 解压风暴！
   - 结合缓存命中的 `(schemas, planSnapshotVars)` 以及 `Backend.ResolveVarsForPlan(ctx, &config.ResolveVarsForPlanReq{Namespace: runResp.Namespace, RunID: runID})`（仅取其 `SensitiveNames` 与 `SourceScopes`，**绝不把 `ResolveVarsForPlan` 中的敏感明文写入响应！**）；
   - 组装响应 `RunVariablesResponse`：
     ```go
     type RunVariableItemView struct {
         Name         string                 `json:"name"`
         Kind         planner.VariableUIKind `json:"kind"`
         TypeExpr     string                 `json:"type_expr"`
         Description  string                 `json:"description,omitempty"`
         Sensitive    bool                   `json:"sensitive"`
         Nullable     bool                   `json:"nullable"`
         HasDefault   bool                   `json:"has_default"`
         IsCustom     bool                   `json:"is_custom,omitempty"` // Stored in ConfigActor but not declared in *.sofa.hcl
         IsSet        bool                   `json:"is_set"`
         SourceScope  string                 `json:"source_scope"`        // "run" | "namespace" | "global" | "plan_snapshot" | "hcl_default" | "unset"
         Value        json.RawMessage        `json:"value,omitempty"`     // ALWAYS nil when Sensitive == true!
     }
     ```
   - **零线索遮盖铁律**：凡 `schema.Sensitive == true` 或 `specpkg.HasSensitiveMark(planVarVal)` 或在 `SensitiveNames` 中命中，一律令 `Sensitive = true`、`Value = nil`，`IsSet` 设为“在 `ConfigActor` 已存或 `planVarVal` 非空已知”。对于非敏感变量，优先展示 `loaded.Plan.Context()["var"]` 中经 `ctyjson.Marshal` 导出的当次快照值（若未知/空则回退 `ConfigActor` 或 `schema.DefaultValue`）。
5. **`POST /api/v1/runs/{run_id}/fork`（一键改参重编译启动新 Run）**：
   - 请求体：
     ```go
     type ForkRunRequest struct {
         Namespace    string                     `json:"namespace,omitempty"`     // 为空则继承原 Run 的 Namespace
         PersistScope string                     `json:"persist_scope,omitempty"` // "" | "none" | "namespace" | "global"
         Vars         map[string]json.RawMessage `json:"vars,omitempty"`          // 当次修改覆盖项
         NewCustom    []config.VarInput          `json:"new_custom,omitempty"`    // 可选：面板新增并带敏感标记的变量
     }
     ```
   - **Step 1（可选持久化）**：若 `persist_scope` 为 `"namespace"` 或 `"global"`，结合原包 `ScanVariableSchemas` 判断 `Vars` 中各键是否为 `sensitive = true`（以及 `NewCustom` 显式指定的 `Sensitive`），调用 `Backend.UpsertVars` 写入对应作用域（若冲突返回 `409`）。
   - **Step 2（合并生成隔离 `fork.auto.sofavars.json`）**：
     - 调用 `Backend.ResolveVarsForPlan` 获取目标 `Namespace`（及 `Global`）的已存变量 `merged`；
     - **补齐原 Run 非存储快照变量**：若原 `loaded.Plan.Context()["var"]` 中某些变量既不在 `merged` 中也未在本次 `req.Vars` 中覆盖（例如原 Run 启动时通过 CLI `-var` 传入的参数，包括敏感参数！），从 `loaded.Plan.Context()["var"]` Unmark 后用 `ctyjson.Marshal` 填入基础默认值（使得用户只改 1 个参数点击 Fork 时，原 Run 其余 CLI `-var` 参数不丢失！）；
     - 最后用本次请求的 `req.Vars`（及 `req.NewCustom`）覆盖 `merged`；
     - 在独立临时目录 `varDir` 下写入 `0600` 权限的 `fork.auto.sofavars.json`（JSON Object：`{ "<k>": <rawJSON>, ... }`）。
   - **Step 3（离线重编译 `.sofaplan`）**：
     - 判断 `modulesDir := ""`：**仅当 `loaded.ModulesDir` 下存在至少一个子目录条目时才令 `modulesDir = loaded.ModulesDir`**（防坑：若工作流仅用相对路径 `./modules/sub` 放在 `config/` 内，`loaded.ModulesDir` 为空目录，传非空 `ModulesDirectory` 会导致 `planner` 去空缓存目录找模块而报错！）；
     - 调用：
       ```go
       hclLoaded, diags, err := sofacfg.LoadDirectoryContext(ctx, loaded.ConfigDir)
       cfg := planner.NewSofaConfig(planner.ConfigArgs{
           Context:                ctx,
           Directory:              loaded.ConfigDir,
           ModulesDirectory:       modulesDir,
           BundlePath:             "config",
           VarConfigDir:           &varDir,
           IgnoreUnknownVariables: true,
       })
       err = cfg.Init(hclLoaded.Blocks)
       err = cfg.RunPlan()
       newPlanned, err := cfg.ExportPlan(planner.ExportOptions{
           PluginLock:        loaded.PluginLock,
           RequirePluginLock: loaded.PluginLock != nil && len(loaded.PluginLock.Plugins) > 0,
       })
       err = plan.SaveArchive(newArchivePath, newPlanned, plan.ArchiveSource{
           ConfigDir:  loaded.ConfigDir,
           ModulesDir: modulesDir,
           PluginLock: loaded.PluginLock,
       })
       ```
     - **错误码映射**：上述 HCL 诊断、`Init`、`RunPlan`（含 `variable` 类型错误、缺失必填变量、`validation {}` 断言不满足）或 `SaveArchive` 报错，统一返回 **HTTP `422 Unprocessable Entity`** `{ "error": err.Error() }`！
     - **Host Sandbox 门禁校验**：与 `handleCreateRun` 完全一致——若 `!s.cfg.AllowHostSandbox && planHasHostSandbox(newPlanned)`（对齐分片 `061`），拒绝并返回 `403 Forbidden` / `400`。
   - **Step 4（Preflight 与拉起新 Run）**：
     - 生成新 `newRunID := "run-" + uuid.NewString()`；
     - 扫描 `newPlanned` 所需的容器 `Env/Secret` 引用键并调用 `Backend.PreflightCheck`（**仅传 `Namespace: targetNS, RunID: newRunID`，严禁拷贝旧 `runID` 的一次性 `Run`-scoped 容器 `Env/Secret`！** 缺键返回 `422`）；
     - 上传新 `.sofaplan` 至 `BlobStore`（键格式与 `handleCreateRun` 一致：`runs/{newRunID}/plan.sofaplan`），调用 `Backend.StartRun` 并返回 `201 Created` `{ "run_id": newRunID, "namespace": targetNS, "status": resp.Status, "plan_sha256": planSHA }`。

---

## 4. 必测 TDD Red → Green 用例清单（`internal/server/vars_fork_test.go`）

1. **`TestVarsCRUDAndZeroHintSensitiveMasking`**：
   - 测试 `PUT /api/v1/vars`、`GET /api/v1/vars`、`DELETE /api/v1/vars/{name}` 及未携带 Bearer Token 时的 `401` 拦截；
   - 断言敏感变量保存后在 `GET /api/v1/vars` 与 `GET /api/v1/runs/{id}/vars` 响应体中零明文、零长度字段。
2. **`TestForkRunOverridesVariablesValidatesAndStartsNewRun`**：
   - 上传含 `variable "parallelism" { type = number; validation { condition = var.parallelism >= 1 ... } }`、`variable "api_key" { type = string; sensitive = true }` 及条件子模块 `module "opt" { for_each = var.enable_opt ? toset(["1"]) : toset([]) ... }` 的 `.sofaplan` 创建 `run-1`；
   - 调用 `POST /api/v1/runs/run-1/fork` 传 `parallelism: 0`，断言返回 **HTTP `422`** 且包含 `validation` 错误消息；
   - 调用 `POST /api/v1/runs/run-1/fork` 传 `parallelism: 4, enable_opt: true, persist_scope: "namespace"`，断言返回 **HTTP `201`** 新 `run_id`，新 `.sofaplan` 内成功展开了 `module.opt["1"]`，原 `run-1` 的敏感 `api_key` 在未覆盖时自动保留生效，且原 `run-1` 独有的 Run-scoped 容器 `Secret` 未泄漏到新 `run_id`。
3. **`TestSensitiveInputVariablesRedactedInWorkerDispatch`**：
   - 验证 `Plan.Context()["var"]` 中带 `SensitiveMark` 的敏感字符串值自动进入 `068` 脱敏词表，日志中打印该值时被替换为 `[redacted]`。
4. **`TestGetRunVarsCachesImmutablePlanArchiveBySHA256`**：
   - 包装计数 `BlobStore`，对同一 `run_id` 连续发起 3 次 `GET /api/v1/runs/{run_id}/vars`，断言底层 `BlobStore.Get(planBlobKey)` **仅执行 1 次**（后续请求直接命中 `PlanSHA256` 内存缓存，不重复下载与解压 `.sofaplan`）。
