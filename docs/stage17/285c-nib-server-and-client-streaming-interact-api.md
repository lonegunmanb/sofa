# 分片 285c：`nib/server` 与 `nib/client` 流式 `POST /api/v1/tasks/{task_id}/interact`（Dapr HTTP 流）

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§1、§3.3）与前置分片 [285b-executor-interact-proto-and-worker-endpoint.md](./285b-executor-interact-proto-and-worker-endpoint.md)。
> **所属阶段**：Stage 17 Track A（`Interact` 旁路交互协议第 2 片：控制面路由与客户端）
> **前置依赖**：`285b`。
> **工作量预算**：`C=3, B=2, L=1 (nib/server/{interfaces.go(51), adapters.go L293-364(~75), server.go 局部, interact.go 新增} + nib/client/interact.go 新增 + cmd/nib/server_cmd.go & internal/cli/server_cmd.go 端口与路由接线 ≈ 820 LOC), S=2, G=0 => SWU=8`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **新增可选流式扩展接口 `WorkerInteractInvoker`、基于 Dapr HTTP Service Invocation 的流式调用实现与独立/嵌入式控制面接线**：
     - 在 `nib/server/interfaces.go` 新增独立可选接口（**严禁修改 `WorkerInvoker` 既有 4 个方法签名**，保障存量 15+ 处单测 mock 零破坏）：
       ```go
       type WorkerInteractInvoker interface {
           InteractTask(
               ctx context.Context,
               appID string,
               req *worker.InteractTaskReq,
               onEvent func(executor.InteractEvent) error,
           ) (*worker.InteractTaskResp, error)
       }
       ```
     - 在 `nib/server/adapters.go`（`L293-364`）扩展 `DaprWorkerInvoker` 新增可选字段 `HTTPPort int`、`HTTPPortProvider func() int`、`APIToken string`、`APITokenProvider func() string` 与 `HTTPClient *http.Client`，实现 `var _ WorkerInteractInvoker = DaprWorkerInvoker{}`：
       - **为什么必须走 Dapr HTTP 而非 `InvokeMethodWithContent`**：`InvokeMethodWithContent` 走 Dapr 一元 gRPC 会整包缓冲直至完成（最长 `10m` 且易撞 4 MiB gRPC 帧上限）；
       - **端口与流式客户端复用**：解析顺序为 `HTTPPortProvider()` → `HTTPPort` → `DAPR_HTTP_PORT` 环境变量；**若解析端口 `<= 0`，立即返回传输层错误（绝不拨号 `:0`）**；`i.HTTPClient == nil` 时复用**包级单例 `defaultStreamingHTTPClient = &http.Client{Timeout: 0}`**（避免每次请求泄漏 `http.Transport`），请求生命周期仅受 `ctx` 控制；
       - 向 **`POST http://127.0.0.1:<port>/v1.0/invoke/<url.PathEscape(appID)>/method/interact_task`** 发起流式 HTTP 请求（非空 token 附 `dapr-api-token`；`req.Stream == true` 时附 `Accept: application/x-ndjson`）；
       - **非 200 响应兼容 Worker 与 Dapr 双错误信封**：解析响应体同时识别 Worker `{"code","message"}` 与 Dapr `{"errorCode","message"}`（例如 Worker 不可达时 Dapr 返回 `500 {"errorCode":"ERR_DIRECT_INVOKE",...}`），构造 `*WorkerHTTPStatusError{StatusCode int, Code string, Message string}`（`Code = firstNonEmpty(env.Code, env.ErrorCode)`）；
       - **流式 NDJSON 逐帧回调与提前中止**：`req.Stream == true` 时以 `bufio.Scanner`（初始 64 KiB、上限 **`4 MiB`**）逐行解码 `executor.InteractEvent` 并立即调用 `onEvent(ev)`；**一旦 `onEvent` 返回非 nil 错误立即停止扫描并关闭 `resp.Body` 返回该错误**；`req.Stream == false` 时整包解码 `*worker.InteractTaskResp`。
     - **双控制面端口与路由精确接线**：
       - `cmd/nib/server_cmd.go`（`L185`/`L230`/`L256`）：给 `newServerBundle` 新增 `httpPortProvider func() int, apiTokenProvider func() string` 参数传入 `DaprWorkerInvoker`；`runManagedServer` 传 `mgr.HTTPPort` 与 `mgr.DaprAPIToken`（`mgr` 已在 `L162` 构造且闭包在请求期求值）；`runExternalServer` 传 `nil`（走 `DAPR_HTTP_PORT` 环境变量回落）与 `func() string { return cfg.daprAPIToken }`；
       - `internal/cli/server_cmd.go`（`L646-651`, `L799-835`, `L1239-1244`）：
         1. 在 `runDevServer` 中将 `var sidecarMgr atomic.Pointer[daprhost.Manager]` **上提至 `newDevNibWorkPlane` 调用之前**，将 `&sidecarMgr` 透传给 `newDevNibWorkPlane` → `newEmbeddedNibWorkPlane` → `newEmbeddedNibServer`，以 nil-safe 闭包读取 `sidecarMgr.Load()` 的 `HTTPPort()` / `DaprAPIToken()`（与 `localBlockedWebhookPorts` 模式一致）；
         2. 在 `mountNibWorkerHandlers`（`L1239-1244`）路由白名单中**补充 `"/interact_task"`**，避免嵌入式 `--dev` 模式下 `POST /v1.0/invoke/sofa-dev/method/interact_task` 返回 `404`。
  2. **实现 `nib/server` 公开端点 `POST /api/v1/tasks/{task_id}/interact`（完整错误边界 + 延迟发头 SSE + 同步 JSON）**：
     - 新建 `nib/server/interact.go` 并在 `nib/server/server.go` 的 `mountAuthedRoutes` 挂载 `authed.Post("/tasks/{task_id}/interact", s.handleInteractTask)`；
     - 复用 `client.InteractTaskRequest` 解码请求体（上限 `1 MiB`、`DisallowUnknownFields` 且拒绝尾随多 token → `400 INVALID_ARGUMENT`）；
     - **校验与租约解析顺序**：
       1. `if !s.requireTaskClient(w) { return }`（`503 TASK_SERVICE_UNAVAILABLE`）；
       2. 解码请求体并校验 `task_id` 与 `req.Method` 非空 → 否则 `400 INVALID_ARGUMENT`；
       3. 校验 `inv, ok := s.cfg.Workers.(WorkerInteractInvoker)` → 否则 `422 UNSUPPORTED_CAPABILITY`；
       4. 调用 `s.cfg.Tasks.GetTask(ctx, &task.GetTaskReq{TaskID: taskID})` → RPC 失败返回 `502 TASK_SERVICE_ERROR`；`resp == nil || !resp.Found` 返回 `404 TASK_NOT_FOUND`；若 `resp.Status != model.TaskStatusRunning || resp.AppID == "" || resp.LeaseID == ""` 或（`req.Generation > 0 && resp.Generation != req.Generation`）返回 `409 TASK_NOT_RUNNING`；
       5. 构造 `worker.InteractTaskReq{TaskID: taskID, Generation: resp.Generation, Attempt: resp.Attempt, LeaseID: resp.LeaseID, ProcessID: resp.ProcessID, InteractionID: req.InteractionID, Channel: req.Channel, Method: req.Method, Payload: req.Payload, Stream: wantsSSE}`；
     - **响应模式协商与 `headerSent` 状态机**：
       - `Accept` 含 `text/event-stream`（`wantsSSE == true`）：
         - **延迟发头**：仅当首帧到达回调时写出 `200 OK` + `Content-Type: text/event-stream` + `Cache-Control: no-cache` + `X-Accel-Buffering: no` 并置 `headerSent = true`；每帧写出 `event: interact\ndata: <json>\n\n` 后 `flusher.Flush()`；
         - **零事件成功结束（`!headerSent && err == nil`）**：仍正常写出上述 `200 OK` SSE 头并 `Flush()` 后结束；
         - **发头前失败（`!headerSent && err != nil`）**：走 `writeInteractError(w, err)` 返回精确 HTTP 状态码 JSON；
         - **发头后流中失败（`headerSent && err != nil`）**：**严禁再调用 `writeAPIError`**；若 `r.Context().Err() == nil`，补发一帧合成终端 SSE 帧 `event: interact\ndata: {"interaction_id":...,"event_type":"failed","terminal":true,"error_code":"WORKER_UNAVAILABLE","error_message":...}\n\n` 并 `Flush()`；
       - 同步 JSON 模式（`wantsSSE == false`）：返回 `200 OK` + `client.InteractTaskResponse`（与 `worker.InteractTaskResp` 1:1 线协议同构）；
     - **精确错误映射 `writeInteractError(w, err)`**：
       - 若非 `*WorkerHTTPStatusError`（传输层错误/端口缺失）：`503 WORKER_UNAVAILABLE`；
       - 若 `e.Code == "ERR_DIRECT_INVOKE"` 或 `e.StatusCode ∈ {502, 503}`：输出 `503`，若来自 Worker `WORKER_STOPPING` 则保留 `WORKER_STOPPING`，否则归一为 `WORKER_UNAVAILABLE`；
       - 若 `e.StatusCode ∈ {400, 409, 422, 504}`：原样透传 Worker 状态码与 `e.Code`；
       - 其他未预期 Worker `5xx`：`502 BAD_GATEWAY`。
  3. **实现 `nib/client/interact.go` 冻结线协议 DTO、无默认超时流式客户端与端到端测试**：
     - 在 `nib/client/interact.go` 冻结与 `executor.InteractEvent` / `worker.InteractTaskResp` 1:1 对齐的 JSON 线协议类型（`nib/server/interact.go` 直接复用 `client.InteractTaskRequest` 与 `client.InteractTaskResponse`，零双套漂移）：
       ```go
       type InteractTaskRequest struct {
           Generation    uint64          `json:"generation,omitempty"`
           InteractionID string          `json:"interaction_id,omitempty"`
           Channel       string          `json:"channel,omitempty"`
           Method        string          `json:"method"`
           Payload       json.RawMessage `json:"payload,omitempty"`
       }

       type InteractEvent struct {
           InteractionID string          `json:"interaction_id,omitempty"`
           EventType     string          `json:"event_type"`
           Payload       json.RawMessage `json:"payload,omitempty"`
           Terminal      bool            `json:"terminal,omitempty"`
           ErrorCode     string          `json:"error_code,omitempty"`
           ErrorMessage  string          `json:"error_message,omitempty"`
       }

       type InteractTaskResponse struct {
           InteractionID string          `json:"interaction_id"`
           Events        []InteractEvent `json:"events,omitempty"`
           Terminal      *InteractEvent  `json:"terminal,omitempty"`
       }
       ```
     - 提供 `c.streamingHTTPClient() *http.Client`（浅拷贝 `c.httpClient()` 保留 `Transport`/`CheckRedirect`/`Jar`，但强制 `Timeout: 0`），使 **`InteractTask`（最长可达 `10m`）与 `InteractTaskStream` 均不被 `DefaultHTTPTimeout = 30s` 提前掐断**，完全由调用方 `ctx` 控制；
     - `InteractTaskStream(ctx, taskID, req, onEvent)` 发送 `Accept: text/event-stream`，非 200 还原为 `*APIError`；以 `4 MiB` `bufio.Scanner` 解析标准 SSE 帧（忽略 `:` 注释行，拼装 `event:`/`data:` 行并在空行及 EOF 尾缓冲派发 `onEvent`；`onEvent` 返回非 nil 错误时立即关闭连接并返回该错误）；
     - 新增 `nib/server/interact_test.go` 与 `nib/client/interact_test.go`：覆盖 `requireTaskClient` nil、`GetTask` `502`/`404`/`409`、SSE 延迟发头（首帧前 `422`/`409`、发头后流中出错补发合成终端帧、零事件成功）、同步 JSON、`DaprWorkerInvoker` 流式 NDJSON + `ERR_DIRECT_INVOKE` + 端口 `<= 0` + `onEvent` 早停、以及 `Client.InteractTask` / `Client.InteractTaskStream`（含 `>64 KiB` 大帧与长于默认超时的 `ctx` 流式控制）。
- **严禁触碰的禁区**：
  - 严禁修改既有 `WorkerInvoker` 接口 4 个方法（零改动存量 15+ 处单测 mock）；
  - 严禁在本片修改 `internal/server/sidecar_handlers.go` 或删除 `nib/worker/sidecar*.go`（依次由 `285d`、`285e` 完成）；
  - 严禁 `nib/...` 导入 `internal/...`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/server/interfaces.go` | 新增可选接口 `WorkerInteractInvoker`（保持 `WorkerInvoker` 签名零变动） |
| Modify | `nib/server/adapters.go` | `L293-364` `DaprWorkerInvoker` 新增 `HTTPPortProvider`/`APITokenProvider`/`HTTPClient`、包级 `Timeout: 0` 客户端与流式 `InteractTask` / `*WorkerHTTPStatusError`（兼容 `code` 与 Dapr `errorCode`） |
| Create | `nib/server/interact.go` | 实现 `POST /api/v1/tasks/{task_id}/interact`（复用 `client.InteractTaskRequest`/`Response`、租约核验、SSE `headerSent` 状态机、同步 JSON 与完整 `writeInteractError`） |
| Modify | `nib/server/server.go` | `mountAuthedRoutes` 注册 `POST /tasks/{task_id}/interact` |
| Modify | `cmd/nib/server_cmd.go` | `newServerBundle` 接收 `httpPortProvider`/`apiTokenProvider` 并按 `runManagedServer`/`runExternalServer` 注入 `DaprWorkerInvoker` |
| Modify | `internal/cli/server_cmd.go` | `runDevServer` 上提 `sidecarMgr` 透传给 `newEmbeddedNibServer`；`mountNibWorkerHandlers`（`L1239-1244`）补充 `"/interact_task"` |
| Create | `nib/client/interact.go` | 冻结 `InteractTaskRequest`/`InteractEvent`/`InteractTaskResponse` DTO、`Timeout: 0` `streamingHTTPClient`、`InteractTask` 与 `InteractTaskStream`（标准 SSE 解码） |
| Create | `nib/server/interact_test.go` | 覆盖 `DaprWorkerInvoker` 流式 NDJSON/`ERR_DIRECT_INVOKE`/端口校验、SSE 延迟发头与流中失败合成终端帧、`400`/`404`/`409`/`422`/`502`/`503`/`504` 全错误映射 |
| Create | `nib/client/interact_test.go` | 覆盖 `Client.InteractTask`、`Client.InteractTaskStream`（含注释行、尾帧 EOF、`>64 KiB` 大帧、`onEvent` 早停、`Timeout: 0`）与 `*APIError` 还原 |

---

## 3. 实施要点与验收门禁

1. **流式安全与复杂度不变量**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；服务端（`DaprWorkerInvoker`）与客户端（`nib/client`）的流式调用均必须设 `Timeout: 0` 仅受请求 `ctx` 控制（并复用/继承 Transport 不泄漏连接），NDJSON/SSE 扫描缓冲上限 `4 MiB`；`appID` 必须经 `url.PathEscape` 转义防止路径注入。
2. **验收命令**：
   - `go test -race ./nib/server/... ./nib/client/... ./cmd/nib/... ./internal/cli/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
