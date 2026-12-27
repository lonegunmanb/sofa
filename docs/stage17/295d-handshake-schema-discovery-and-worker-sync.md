# 分片 295d：`HandshakeResponse.schemas` 自动发现、内置 `sandbox.container` Schema 与 Worker 同步

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§3.3、§3.4、§5.2）与前置分片 [287-builtin-sandbox-container-executor.md](./287-builtin-sandbox-container-executor.md)、[289b-worker-status-report-and-last-attempt-reason.md](./289b-worker-status-report-and-last-attempt-reason.md)、[292b-worker-cross-ns-artifact-fetch.md](./292b-worker-cross-ns-artifact-fetch.md)、[295b-schema-catalog-rest-client-and-cli.md](./295b-schema-catalog-rest-client-and-cli.md)。
> **所属阶段**：Stage 17 Track D（插件 `TaskTypeSchema` 注册表第 4 片：Proto `HandshakeResponse.schemas`、进程/内置执行器 Schema 聚合与防伪造过滤、`sandbox.container` 内置 Schema 及 Worker 尽力同步接线）
> **前置依赖**：`287`、`289b`、`292b`、`295b`。
> **工作量预算**：`C=3 (Proto HandshakeResponse.schemas+executor SchemaProvider / process 插件防伪造采集+sandbox.container 内置 Schema / Worker RegisterOnce 尽力同步与 CLI 适配器), B=2 (ExecutorPlugin gRPC Proto 边界 + Worker->ControlPlane HTTP SchemaSyncer 边界), L=3 (实测存量非测试代码: executor.proto(320) + builtin.go(140) + composite.go(136) + process/{convert,plugin,process}.go(888) + worker/{types,worker}.go(881) + cmd/nib/worker_cmd.go(539) = 2,904 LOC，另含前置 287 的 container/executor.go ~250 LOC，总计 ~3,154 LOC <= 4,000), S=1 (外部插件跨执行器/内置 nib 防伪造过滤、执行器归属优先级与 RegisterOnce 尽力非阻塞同步), G=2 (executor.proto 增量扩展与 nib/pkg/nibexecutor/v1 生成回归) => SWU=11`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **增量扩展 `executor.proto` `HandshakeResponse.schemas` 与零循环依赖的 `executor.SchemaProvider` SPI（`nib/proto/nib/executor/v1/executor.proto` + 生成 `executor.pb.go` + 新建 `nib/worker/executor/schema.go` + 修改 `nib/worker/executor/{builtin,composite}.go`）**：
     - 在 `nib/proto/nib/executor/v1/executor.proto` 的 `HandshakeResponse` 新增向后兼容字段 **`repeated ExecutorSchema schemas = 5;`**（严格沿用总设计稿 §3.3 字段号 `= 5`，旧版 `v1`/`v2` 插件省略该字段视为零 Schema），并定义与 `295a` 1:1 对应（不含服务端权威 `UpdatedAt`）的消息：
       ```protobuf
       message StageDefinition {
         string id = 1;
         string label = 2;
         string color = 3;
       }

       message TaskCapabilities {
         bool checkpoint = 1;
         bool pause = 2;
         bool decision = 3;
         bool live_query = 4;
         bool readiness = 5;
       }

       message TaskKindSchema {
         string kind = 1;
         string display_name = 2;
         string description = 3;
         string icon = 4;
         bytes payload_schema_json = 5;
         repeated StageDefinition stages = 6;
         TaskCapabilities capabilities = 7;
       }

       message ExecutorSchema {
         string service = 1;
         string executor = 2;
         string display_name = 3;
         string version = 4;
         repeated TaskKindSchema task_kinds = 5;
       }
       ```
       运行仓库 Proto 生成脚本刷新 `nib/pkg/nibexecutor/v1/executor.pb.go`（严禁手改生成文件）；
     - 新建 `nib/worker/executor/schema.go`（纯 Go 标准库，绝不导入 `nib/client`/`nib/server`）：定义与 `client.ExecutorSchema` 线协议 1:1 同构的 `StageDefinition`、`TaskCapabilities`、`TaskKindSchema`（含 `PayloadSchema json.RawMessage`）、`ExecutorSchema`（不含 `UpdatedAt`）、递归深拷贝 `CloneExecutorSchemas` 以及可选扩展接口（**严禁破坏既有 `TaskExecutor` 或 `ExecutorRegistry` 接口签名**）：
       ```go
       type SchemaProvider interface {
           ExecutorSchemas() []ExecutorSchema
       }
       ```
     - **`nib/worker/executor/builtin.go`**：为 `*BuiltinExecutor` 实现 `ExecutorSchemas() []ExecutorSchema`：遍历已注册 `TaskExecutor`，对实现 `SchemaProvider` 的执行器采集其 Schema，规范化并仅保留 `svc := strings.TrimSpace(s.Service); execName := strings.TrimSpace(s.Executor); svc != "" && execName == registeredName` 的条目，按 `(svc, execName)` 去重、深拷贝并按 `(Service, Executor)` 升序返回；
     - **`nib/worker/executor/composite.go`**：为 `*CompositeExecutor` 实现 `ExecutorSchemas() []ExecutorSchema`：**实施与 `Lookup`/`Execute` 完全一致的执行器归属优先级**——按注册顺序记录每个执行器名在 `SupportedExecutors()` 中首个胜出的子 `ExecutorRegistry`（`ownerByExecutor`），仅采纳该胜出归属者对该 `schema.Executor` 声明的 Schema（彻底阻断被遮蔽外部插件为 `BuiltinExecutor` 已占有的 `"sandbox.container"` 注入 `("evil", "sandbox.container")` 伪影），并在归属者内按 `(Service, Executor)` 去重、深拷贝排序返回。
  2. **实现外部插件防伪造 Schema 采集与 1:1 对齐 `287` 的 `sandbox.container` 内置 Schema（`nib/worker/executor/process/{convert,plugin,process}.go`、`nib/worker/executor/container/executor.go`）**：
     - **`nib/worker/executor/process/convert.go`**：实现 `executorSchemasFromProto(in []*nibexecutorv1.ExecutorSchema) []executor.ExecutorSchema`（跳过 nil `ExecutorSchema`/`TaskKindSchema`/`StageDefinition` 元素、安全处理 nil `Capabilities` 并深拷贝 `PayloadSchemaJson`）；
     - **`nib/worker/executor/process/plugin.go`**：在 `applyHandshake(resp)` 中采集 `resp.GetSchemas()` 并实施**严格规范化防伪造过滤**：
       - 先规范化 `svc := strings.TrimSpace(schema.Service)` 与 `execName := strings.TrimSpace(schema.Executor)`；
       - 仅接受同时满足以下 3 条件的条目：(a) `execName` 属于该插件自身已通过握手验证的 `inst.executors`（`supported_executors`）集合；(b) **`svc != "" && !strings.EqualFold(svc, "nib")`**（同时封堵 `"nib"`、`" nib "` 与大小写变体冒充官方内置服务）；(c) 写回规范化后的 `svc`/`execName` 并在同一插件内按 `(svc, execName)` 去重（先声明者胜出）；
       - 跳过非法/伪造条目（不中断正常握手），深拷贝存至 `inst.schemas`；插件死亡退场（`onDead`）后，`ProcessExecutor` 不再对外暴露其 Schema；
     - **`nib/worker/executor/process/process.go`**：为 `*ProcessExecutor` 实现 `ExecutorSchemas() []executor.ExecutorSchema`：按存活插件注册顺序实施与 `Execute` 路由一致的**执行器归属优先级**（仅采纳首个占有该 `executor` 名的存活插件所声明的 Schema），按 `(Service, Executor)` 去重排序深拷贝返回；
     - **`nib/worker/executor/container/executor.go`（严格 1:1 对齐 `287` `ContainerTaskPayload` 与 `nib.task.stage`）**：实现 `executor.SchemaProvider`，声明标准内置 Schema：
       - `Service: "nib"`、`Executor: "sandbox.container"`、`DisplayName: "Container Sandbox"`、`Version: "v1"`；
       - `TaskKinds` 包含 2 项（均含满足 `295a` 校验规则的 Draft 2020-12 JSON Schema 对象，`required: ["image", "command"]`，属性名 1:1 匹配 `287` `DisallowUnknownFields` 载荷：`runtime`、`driver`、`image`、`command`、`args`、`env`、`working_dir`、`network`、`mode`、`expose_ports`、`readiness_probe`、`output_paths`、`grace_seconds`；阶段 `ID`/`Label`/`Color` 1:1 匹配 `287` 与 `295a` 校验）：
         1. `kind: "oneshot"`（`DisplayName: "One-Shot Job"`，`Stages: ["prepare", "pull", "run", "collect_outputs"]`，`Capabilities: {Readiness: false}`）；
         2. `kind: "service"`（`DisplayName: "Long-Running Service"`，`Stages: ["prepare", "pull", "run"]`，`Capabilities: {Readiness: true}`）。
  3. **打通 Worker `RegisterOnce` 尽力非阻塞 Schema 同步与 `cmd/nib worker` 适配器（`nib/worker/{types,worker}.go`、`cmd/nib/worker_cmd.go`）及严格无环分层测试**：
     - **`nib/worker/types.go`**：新增零 `nib/client` 耦合的同步边界 `type SchemaSyncer interface { SyncSchemas(ctx context.Context, schemas []executor.ExecutorSchema) error }` 与 `Options.SchemaSyncer`；
     - **`nib/worker/worker.go`**：
       - 导出 `func (w *TaskWorker) SupportedSchemas() []executor.ExecutorSchema`（查询 `w.executors.(executor.SchemaProvider)` 返回深拷贝）；
       - 在 `RegisterOnce(ctx)`（`L189-218`）于 `RegisterProcess` 成功且释放 `w.mu` 之后调用 `w.syncSchemasBestEffort(ctx)`：当 `w.opts.SchemaSyncer != nil` 且 `len(schemas) > 0` 时，派生 `5s` 有界超时上下文调用 `SyncSchemas(syncCtx, schemas)`；若返回错误仅通过 `w.warnf("sync executor schemas: %v", err)` 告警，**绝不阻塞或导致 `RegisterOnce`/心跳/任务调度失败**（天然覆盖首次注册、`selfFence` 重注册与执行器集合变化重注册）；
     - **`cmd/nib/worker_cmd.go`**：
       - 在 `newTaskWorker` 补齐 `Warnf: func(format string, args ...any) { warnWorker(cmd, format, args...) }` 接线，确保 `w.warnf` 告警真实输出至 stderr；
       - 复用 `292b` 的 `--server-url` 与 `--server-token`，配置 `--server-url` 时注入 `clientSchemaSyncer`（位于 `package main`）：逐条转换并调用 `client.PutSchema`，每条调用前检查 `ctx.Err()` 及时中止；单条失败（如非集群 `admin` Worker 同步 `"nib"` 收到 `403`）记录并继续同步其余授权服务的 Schema，最终以 `errors.Join` 汇总返回；
     - **严格无环的五份分层测试**：
       - `nib/worker/executor/schema_test.go`（**`package executor_test`，零导入 `container`/`client`/`server`**）：使用 stub `SchemaProvider` 覆盖 `BuiltinExecutor`/`CompositeExecutor` 聚合、执行器归属优先级防遮蔽注入、`CloneExecutorSchemas` 深拷贝与空白 `Service`/不匹配注册名过滤；
       - `nib/worker/executor/container/schema_test.go`：验证 `container.New().ExecutorSchemas()` 的 Draft 2020-12 JSON Schema 字段（`working_dir`/`output_paths` 等）与 `287` `ContainerTaskPayload` 1:1 匹配、`Stages` 与 `287` `nib.task.stage` ID 一致；
       - `nib/worker/executor/process/schema_handshake_test.go`：覆盖 `HandshakeResponse.schemas` 透传、拦截跨 `supported_executors` 与 `"nib"`/`" nib "`/`"NIB"` 伪造条目、多插件执行器归属优先级及插件死亡退场清理；
       - `nib/worker/schema_sync_test.go`（`package worker`，零导入 `nib/server`/`nib/client`）：覆盖 `RegisterOnce` 尽力同步与失败仅告警不阻断注册；
       - `cmd/nib/worker_cmd_schema_test.go`（`package main`，位于全部包 DAG 之上）：将真实 `container.New().ExecutorSchemas()` 经 `clientSchemaSyncer` 同步至真实 `nib/server.Server`（实测通过 `295a` `SchemaStore` 校验与 `GET /api/v1/catalog` 读出），并覆盖 `controller` 遇 `"nib"` `403` 不中断自有服务 Schema 同步及 `ctx` 取消早停。
- **严禁触碰的禁区**：
  - 严禁修改既有 `TaskExecutor` / `ExecutorRegistry` 接口签名或破坏未声明 `schemas` 的旧版插件握手兼容；
  - 严禁让外部插件注册 `strings.EqualFold(svc, "nib")` 或不在自身 `supported_executors` 内或已被高优先级源占有的执行器 Schema；
  - 严禁让 `nib/worker/...`（含其任何测试）导入 `nib/client` 或 `nib/server`，严禁手改 `*.pb.go`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/proto/nib/executor/v1/executor.proto` | `HandshakeResponse` 新增 `repeated ExecutorSchema schemas = 5;` 及 4 个配套 Schema Proto 消息 |
| Modify | `nib/pkg/nibexecutor/v1/executor.pb.go` | 由 Proto 生成脚本重新生成（严禁手改） |
| Create | `nib/worker/executor/schema.go` | 定义纯 Go `ExecutorSchema` 等结构体、`CloneExecutorSchemas` 与可选 `SchemaProvider` 接口 |
| Modify | `nib/worker/executor/builtin.go` | 实现 `(*BuiltinExecutor).ExecutorSchemas()`（校验非空 `Service` 与注册名匹配、去重排序深拷贝） |
| Modify | `nib/worker/executor/composite.go` | 实现 `(*CompositeExecutor).ExecutorSchemas()`（按 `SupportedExecutors` 归属优先级防遮蔽注入并排序深拷贝） |
| Modify | `nib/worker/executor/process/convert.go` | 新增 nil 安全的 `executorSchemasFromProto` 转换并深拷贝 `PayloadSchemaJson` |
| Modify | `nib/worker/executor/process/plugin.go` | `applyHandshake` 规范化采集 `resp.GetSchemas()` 并过滤跨 `supported_executors` 与 `EqualFold(svc, "nib")` 伪造条目 |
| Modify | `nib/worker/executor/process/process.go` | 实现 `(*ProcessExecutor).ExecutorSchemas()`（按存活插件执行器归属优先级聚合排序） |
| Modify | `nib/worker/executor/container/executor.go` | 实现 `SchemaProvider`，1:1 对齐 `287` 声明内置 `nib/sandbox.container`（`working_dir`/`output_paths` 与 `prepare`/`pull`/`run`/`collect_outputs`） |
| Modify | `nib/worker/types.go` | 新增 `SchemaSyncer` 接口与 `Options.SchemaSyncer` |
| Modify | `nib/worker/worker.go` | 导出 `SupportedSchemas()` 并在 `RegisterOnce`（`L189-218`）后调用 `5s` 有界 `syncSchemasBestEffort` |
| Modify | `cmd/nib/worker_cmd.go` | `newTaskWorker` 接入 `Warnf` 并复用 `--server-url`/`--server-token` 注入 `clientSchemaSyncer`（逐条容错 + `ctx.Err()` 检查） |
| Create | `nib/worker/executor/schema_test.go` | `package executor_test` 覆盖 `BuiltinExecutor`/`CompositeExecutor` 聚合、归属优先级与深拷贝 |
| Create | `nib/worker/executor/container/schema_test.go` | 验证 `sandbox.container` 内置 Schema 字段与 `287` `ContainerTaskPayload`/`nib.task.stage` 1:1 对齐 |
| Create | `nib/worker/executor/process/schema_handshake_test.go` | 覆盖 `HandshakeResponse.schemas` 透传、防 `"nib"`/`" nib "`/跨执行器伪造、归属优先级与插件退场清理 |
| Create | `nib/worker/schema_sync_test.go` | `package worker` 覆盖 `RegisterOnce` 尽力同步与失败仅告警不阻断注册 |
| Create | `cmd/nib/worker_cmd_schema_test.go` | `package main` 覆盖真实 `nib/server`（含 `295a` 校验与 `/catalog`）+ `clientSchemaSyncer` + `nib/worker` 端到端同步与部分 `403` 容错 |

---

## 3. 实施要点与验收门禁

1. **防伪造、零循环依赖与尽力非阻塞铁律**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；外部插件声明的 Schema 必须经 `TrimSpace` 规范化并同时满足 `execName ∈ supported_executors` 且 `!strings.EqualFold(svc, "nib")`；`CompositeExecutor` 与 `ProcessExecutor` 必须按 `Execute` 归属优先级仅采纳胜出归属者对某 `executor` 的 Schema；`RegisterOnce` 的 Schema 同步必须限 `5s` 超时且失败仅告警绝不阻断 Worker 启动；`nib/worker/...` 绝不导入 `nib/client`/`nib/server`。
2. **验收命令**：
   - `go test -race ./nib/worker/... ./nib/server/... ./nib/client/... ./cmd/nib/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
