# 分片 296a：领域无关 `nib` WebUI 嵌入式 SPA 挂载与 `nib/web` 独立前端骨架

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§5.1–§5.3、§7）与前置分片 [285c-nib-server-and-client-streaming-interact-api.md](./285c-nib-server-and-client-streaming-interact-api.md)、[289a-task-actor-readiness-and-worker-loss-tla.md](./289a-task-actor-readiness-and-worker-loss-tla.md)、[290a-task-actor-waiting-deps-tla.md](./290a-task-actor-waiting-deps-tla.md)、[291a-multi-principal-auth-and-endpoint-isolation.md](./291a-multi-principal-auth-and-endpoint-isolation.md)、[291b-workers-ws-and-task-events-isolation.md](./291b-workers-ws-and-task-events-isolation.md)、[293b-events-http-sse-dual-ws-and-client.md](./293b-events-http-sse-dual-ws-and-client.md)、[294b-runs-api-hybrid-topology-and-client.md](./294b-runs-api-hybrid-topology-and-client.md)、[295b-schema-catalog-rest-client-and-cli.md](./295b-schema-catalog-rest-client-and-cli.md)、[295c-task-stage-read-aggregator.md](./295c-task-stage-read-aggregator.md)。
> **所属阶段**：Stage 17 Track D（统一 `nib` WebUI 第 1 片：纯 Go 嵌入式 `nib/webui` SPA 处理器与安全头、`nib/server` 静态挂载、独立构建脚本 `nib/scripts/build-webui.go`，以及完全独立于根仓库 `web/` 的 Vue 3 + TypeScript + Vite + Vitest 骨架与认证 REST/SSE/WS 客户端）
> **前置依赖**：`285c`、`289a`、`290a`、`291a`、`291b`、`293b`、`294b`、`295b`、`295c`。
> **工作量预算**：`C=4 (nib/webui 嵌入式 SPA+双路径安全边界 / nib/scripts 独立构建与 nib/server 挂载 / nib/web Vue3+TS+Vite+Vitest 骨架与路由鉴权壳 / 1:1 强类型 REST+fetch-SSE+nib.v1 WS 前端 SDK), B=2 (Go HTTP 静态服务与安全边界 + 浏览器 TypeScript 线协议边界), L=1 (实测存量非测试代码: 仅修改 nib/server/server.go(581 LOC，叠加 291a–295c 后 ~720 LOC <= 1,500)；其余全部为新建文件), S=3 (raw+clean 保留路径防 //api 绕过、严格 CSP/frame-ancestors/form-action 防护、sessionStorage 单一令牌与 fetch-SSE 跨块 UTF-8/CRLF+动态重连令牌), G=0 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **构建完全自包含于 `nib/` 内的嵌入式 SPA 处理器 `nib/webui`、原子构建脚本与 `nib/server` 挂载（新建 `nib/webui/{dist/.keep,handler.go,handler_test.go}`、`nib/scripts/build-webui.go` + 修改 `nib/server/server.go` + 新建 `nib/server/webui_test.go`）**：
     - **`nib/webui/dist/.keep`**：提交占位文件（注释仅提及 `nib/webui/dist`，零 `sofa` 残留），确保未执行前端构建时 `//go:embed all:dist` 仍可零失败编译；
     - **`nib/webui/handler.go`**（仅依赖 Go 标准库，零 `internal/`/`sofa` 引用，100% 满足 `[NIB001]`）：
       - 导出 `NewHandler() http.Handler`（基于 `//go:embed all:dist`）与 `NewHandlerFromFS(distFS fs.FS) http.Handler`（当 `distFS == nil` 或缺少 `index.html` 时返回轻量 `nib Web UI — Not Built` 提示页，指引运行 `go run ./nib/scripts/build-webui.go` 或 `npm --prefix nib/web run build`）；
       - **防绕过保留路径与隐藏文件校验（同时在 `spaHandler.ServeHTTP` 与 `serveUnbuiltFallback` 生效）**：
         - 对 **原始 `r.URL.Path` 与 `cleaned := path.Clean("/" + r.URL.Path)` 双重执行 `isReservedPath`**（拦截 `/api`、`/actors`、`/dapr`、`/healthz` 精确匹配及加 `/` 前缀，彻底封堵 `//api/v1/tasks`、`//actors/foo`、`/x/../api/v1/foo` 绕过），命中一律返回 `404` 绝不回落 `index.html`；
         - 拦截任意含前导 `.` 路径段（如 `.keep`、`.env`）避免将其作为静态文件直出（缺失静态文件后缀如 `.js`/`.mjs`/`.css`/`.map`/`.png`/`.svg`/`.woff2`/`.json`/`.wasm` 返 `404`）；仅允许 `GET`/`HEAD`（其余 `405`）；
       - 缓存与压缩契约：`assets/*` 设 `Cache-Control: public, max-age=31536000, immutable`，`index.html`、其余非指纹静态文件与**未构建降级页 `serveUnbuiltFallback`** 均设 `Cache-Control: no-cache`；支持强 `ETag`（含 `-gzip` 独立校验与 `If-None-Match` → `304`）、`Accept-Encoding: gzip`（尊重 `q=0`）与 `Vary: Accept-Encoding`；
       - **强制安全响应头**（静态文件、SPA 回落与未构建降级页均须设置）：
         - `X-Content-Type-Options: nosniff`
         - `Referrer-Policy: no-referrer`
         - `X-Frame-Options: DENY`
         - 对 HTML 响应额外设置：`Content-Security-Policy: default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; connect-src 'self' ws: wss:; img-src 'self' data:; font-src 'self' data:; object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'`；
     - **`nib/scripts/build-webui.go`**（`//go:build ignore`，错误前缀 `nib-build-webui:`，零 `sofa` 残留）：
       - **明确单仓/拆仓探针优先级**：首先检查 `filepath.Join(cwd, "nib", "web", "package.json")`（配输出目标 `nib/webui/dist`），仅当其不存在时才回退检查独立拆仓后的 `filepath.Join(cwd, "web", "package.json")` + `filepath.Join(cwd, "webui", "handler.go")`（配输出目标 `webui/dist`），**杜绝在 monorepo 根目录误构建 `sofa` 的 `web/`**；Windows 下自动使用 `npm.cmd`，通过 `.dist-stage`/`.dist-backup` 原子替换并保留 `.keep`；
     - **`nib/server/server.go`**：
       - 在 `Config` 新增 `WebUI http.Handler` 与 `DisableWebUI bool`；在 `applyServerDefaults` 中按确定优先级处理：**当 `cfg.DisableWebUI == true` 时强制清空 `cfg.WebUI = nil`**；否则当 `cfg.WebUI == nil` 时默认绑定 `cfg.WebUI = webui.NewHandler()`；
       - 在 `buildPublicRouter()` 中加固所有保留路径与自定义 `WebUI` 隔离边界：
         - 在 `/api/v1` 子路由挂载 `api.NotFound(...)` 返回 JSON `404 {"code":"NOT_FOUND","message":"not found"}`；
         - 保留 `/actors/*` 与 `/dapr/*` 返回 `http.NotFound`，并新增 `handlePublicNotFound(w, r)` 挂载于顶层 `r.NotFound`：**先对 raw `r.URL.Path` 与 `path.Clean("/" + r.URL.Path)` 双重检查保留前缀**：
           - 命中 `/api`（精确或前缀）→ 返回 JSON `404 {"code":"NOT_FOUND","message":"not found"}`；
           - 命中 `/actors`、`/dapr`、`/healthz`（精确或前缀）→ 返回 `http.NotFound`；
           - 其余路径：若 `s.cfg.WebUI != nil` 则委托 `s.cfg.WebUI.ServeHTTP(w, r)`，否则返回 JSON `404 {"code":"NOT_FOUND","message":"not found"}`；
     - 新增 `nib/webui/handler_test.go`（覆盖降级页 `no-cache` + 安全头、已构建 `fstest.MapFS` 静态资源、History 回落、缺失 `.js` 404、点文件屏蔽、raw 与 uncleaned 路径 `//api/v1/x`/`//actors/a`/`/x/../dapr/cfg`/`/healthz/sub` 404、`gzip`/`ETag`/`304`/`q=0` 与 CSP）与 `nib/server/webui_test.go`（覆盖默认 SPA 挂载、`/runs/r1` 回落、`/api/v1/does-not-exist` 与 `//api/v1/x` 返 JSON 404、精确 `/actors` & `/dapr` & `/healthz/x` 即使注入自定义 `Config.WebUI` 亦返 404、以及 `DisableWebUI: true` 同时传入非 nil `WebUI` 仍返 JSON 404）。
  2. **初始化完全独立于根仓库 `web/` 的 Vue 3 + TypeScript + Vite + Vitest 工程骨架与鉴权壳（`nib/web/`）**：
     - **`nib/web/.gitignore`**：忽略 `node_modules/` 与 `dist/`（保持 monorepo 与拆仓后 `npm run build` 工作树均干净）；
     - **`nib/web/package.json`**：`"name": "nib-webui"`, `"private": true`, `"type": "module"`，脚本 `dev` / `build` / `typecheck` / `test`（`vitest run`），锁定与仓库已验证一致的依赖版本（`vue@^3.5.13`，devDependencies：`@vitejs/plugin-vue@^5.2.1`、`@vue/test-utils@^2.4.6`、`jsdom@^26.0.0`、`typescript@^5.7.3`、`vite@^6.2.0`、`vitest@^3.0.7`），零 CodeMirror/HCL 或 `sofa` 依赖；
     - **`nib/web/tsconfig.json`**（`strict: true`, `noEmit: true`, `types: ["vitest/globals"]`）、**`nib/web/vite.config.ts`**（明确配置 `server.proxy` 代理 `/api`（`ws: true`）与 `/healthz` 至 `http://127.0.0.1:8080`、`build: { outDir: 'dist', emptyOutDir: true }`、`test: { environment: 'jsdom', environmentOptions: { jsdom: { url: 'http://127.0.0.1:8080/' } }, setupFiles: ['./src/__tests__/setup.ts'], globals: true }`）、**`nib/web/index.html`**（`<title>nib Control Plane</title>`）、`nib/web/src/env.d.ts`、`nib/web/src/main.ts`、`nib/web/src/style.css`（语义 CSS 变量支持暗色/亮色主题，零 `sofa` 品牌残留）；
     - **`nib/web/src/router.ts`**：零外部路由依赖的轻量 History 路由器，使用 realm singleton（`__nibRouterState__`）防止 HMR/`vi.resetModules` 重复绑定 `popstate`；冻结路由与导出签名：
       - `/` 或 `/runs` → `{ name: 'runs' }`
       - `/runs/:runId`（可选 `?task=<task_id>`，单次 `safeDecode` + `URLSearchParams.get('task')` 防双重解码）→ `{ name: 'run-detail', runId, taskId? }`
       - `/catalog`（可选 `?service=<svc>&executor=<exec>`）→ `{ name: 'catalog', service?, executor? }`
       - `/workers` → `{ name: 'workers' }`
       - 其余未知路径回落 `{ name: 'runs' }`；导出 `parsePath(pathname, search?)`、`buildPath(route)`、`navigate(route)`、`replaceQuery(params: Record<string, string | undefined>)` 与响应式 `currentRoute`；
     - **`nib/web/src/App.vue`**：顶部导航栏（`nib` 标识、`Runs` / `Catalog` / `Workers` 导航、主题切换、`Token` 按钮）+ 非阻塞 Bearer Token 认证条（`<input type="password" autocomplete="off">`；仅读写 `window.sessionStorage['nib_api_token']`；在 `onMounted` 注册 `onUnauthorized` 并在 `onUnmounted` 释放其返回的注销函数防止监听器泄漏）；本片内为 4 个路由渲染带 `data-testid` 的轻量占位视图，供紧邻分片 `296b` 与 `297` 无缝替换。
  3. **实现与 Stage 17 Go 线协议 1:1 对齐的强类型 REST / `fetch`-SSE / `nib.v1` WS 前端 SDK 及全量 Vitest 单测（`nib/web/src/api/*`）**：
     - **`nib/web/src/api/types.ts`**：严格 1:1 对齐冻结 Go DTO 符号名与 JSON 字段（含 `285c`/`289a`/`290a`/`291b`/`293a`/`294a`/`294b`/`295a`/`295c`）：
       - 通用与错误：`ApiErrorPayload{code, message}`、`TaskStatus`（全部 12 个冻结状态，含 `WAITING_DEPS`）、`OwnerRef`、`RunRef`、`ResourceRequest`（含 `affinities?`）、`ArtifactRef`（含 `grant_token?`）、`SecretRef`、`TaskDependency`、`TaskSpec`、`NodeDeviceGroup`；
       - Runs 与混合拓扑（`294a`/`294b`）：`PlannedNode`（`task_id`, `task_kind?`, `executor?`, `display_name?`, `depends_on?`, `parent_task_ids?`）、`RunRecord`、`RunSummary`、`ListRunsResponse`、`TopologyNode`、`TopologyEdge`、`RunTopologyResponse`；
       - Schema 与阶段（`295a`/`295c`）：`StageDefinition`（`id`, `label`, `color?`）、`TaskCapabilities`、`TaskKindSchema`、`ExecutorSchema`、`CatalogResponse`、`TaskStageEvent`、`TaskStageEntry`、`TaskStageSnapshot`；
       - Workers（`nib/client/types.go` + `291b`）：`WorkerLeaseView`、`WorkerReservedForDrain`、`WorkerPendingClaimView`、`WorkerActiveDrainView`（**全部 4 个子视图均含 `owner_namespace?: string`**）、`WorkerPlacementRejections`、`WorkerView`、`WorkersResponse`、`UpdateWorkerTaintsRequest`、`WorkerTaintsResponse`；
       - Task / Events / Control / Decision / Journal / Interact / WS：`CheckpointRef`、`TerminalReceipt`（含 `289a` `termination_reason?`）、`GetTaskResp`（含 `289a` `last_attempt_reason?`/`ready?`/`readiness_message?`/`status_annotations?` 与 `294b` `issued_at?`/`updated_at?`）、`PauseTaskRequest`/`PauseTaskResp`、`ResumeTaskRequest`/`ResumeTaskResp`（含 `generation?`/`control_version?`/`decision_id?`）、`CancelTaskRequest`/`CancelTaskResp`、`TaskEvent`（含 `291b` `namespace?`）、`ListTaskEventsResp`、`Decision`、`ListDecisionsResponse`、`AnswerDecisionRequest`/`AnswerDecisionResponse`、`JournalEvent`、`EventPage`、`EventGap`、`InteractTaskRequest`/`InteractEvent`/`InteractTaskResponse`、`WSEvent`（含 `291b` `namespace?`）；
     - **`nib/web/src/api/client.ts`**：
       - `ApiError{status, code, message, payload}`（解析 `{"code","message"}`；任何 `401` 触发 `onUnauthorized` 监听器）；
       - `getApiToken()` / `setApiToken(token)` / `clearApiToken()`（仅操作 `sessionStorage['nib_api_token']`）与 `onUnauthorized(listener: () => void): () => void`；
       - **显式冻结全部 14 个强类型 REST 方法签名、HTTP 动词、路径 `encodeURIComponent` 转义与查询参数名**：
         1. `listRuns(filter?: { namespace?: string; service?: string; run_kind?: string; status?: string; limit?: number })`: `GET /api/v1/runs` → `Promise<ListRunsResponse>`；
         2. `getRun(runId: string)`: `GET /api/v1/runs/${enc(runId)}` → `Promise<RunSummary>`；
         3. `getRunTopology(runId: string)`: `GET /api/v1/runs/${enc(runId)}/topology` → `Promise<RunTopologyResponse>`；
         4. `getCatalog(filter?: { service?: string; executor?: string })`: `GET /api/v1/catalog` → `Promise<CatalogResponse>`；
         5. `listWorkers(opts?: { include_dead?: boolean })`: `GET /api/v1/workers`（`include_dead=true`）→ `Promise<WorkersResponse>`；
         6. `updateWorkerTaints(processId: string, req: UpdateWorkerTaintsRequest, method: 'PUT' | 'PATCH' = 'PUT')`: `PUT|PATCH /api/v1/workers/${enc(processId)}/taints` → `Promise<WorkerTaintsResponse>`；
         7. `getTask(taskId: string, opts?: { generation?: number })`: `GET /api/v1/tasks/${enc(taskId)}`（`generation`）→ `Promise<GetTaskResp>`；
         8. `listTaskEvents(taskId: string, opts?: { generation?: number; tail_lines?: number })`: `GET /api/v1/tasks/${enc(taskId)}/events`（`generation`, `tail_lines`）→ `Promise<ListTaskEventsResp>`；
         9. `pauseTask(taskId: string, req?: PauseTaskRequest)`: `POST /api/v1/tasks/${enc(taskId)}/pause` → `Promise<PauseTaskResp>`；
         10. `resumeTask(taskId: string, req?: ResumeTaskRequest)`: `POST /api/v1/tasks/${enc(taskId)}/resume` → `Promise<ResumeTaskResp>`；
         11. `cancelTask(taskId: string, req?: CancelTaskRequest)`: `POST /api/v1/tasks/${enc(taskId)}/cancel` → `Promise<CancelTaskResp>`；
         12. `listDecisions(filter?: { owner_namespace?: string; owner_kind?: string; owner_id?: string; owner_sub_id?: string; task_id?: string; status?: string })`: `GET /api/v1/decisions` → `Promise<ListDecisionsResponse>`；
         13. `answerDecision(decisionId: string, req: AnswerDecisionRequest)`: `POST /api/v1/decisions/${enc(decisionId)}/answer` → `Promise<AnswerDecisionResponse>`；
         14. `listEvents(filter?: { after_cursor?: number; limit?: number; namespace?: string; service?: string; owner_kind?: string; owner_id?: string; run_id?: string; task_id?: string; types?: string[] })`: `GET /api/v1/events`（`types` 逗号拼接）→ `Promise<EventPage>`；
     - **`nib/web/src/api/sse.ts`**：**基于 `fetch()` + `ReadableStream`（严禁使用无法携带 `Authorization` 头的原生 `EventSource`）**：
       - 非 `2xx` 响应立即复用 `parseApiError`（`401` 触发 `onUnauthorized`）抛出 `ApiError`；守卫 `resp.body == null` 抛错；始终在 `finally` 中 `reader.cancel().catch(() => {})` 与 `reader.releaseLock()` 杜绝取消或回调抛错时连接泄漏；
       - 标准 SSE 解码器：使用 `new TextDecoder('utf-8')`（流式 `decode(chunk, { stream: true })` + EOF 尾刷 `decoder.decode()`），同时兼容 `\r\n` 与 `\n`；忽略 `:` 注释行（如 `: keepalive`）；仅剥离 `:` 后**至多 1 个可选空格**（`data:  x` 保留第二个空格）；多行 `data:` 以 `\n` 拼接；空行与 EOF 非空尾缓冲均派发帧；
       - `streamEvents(filter, handlers: { onEvent: (ev: JournalEvent) => void; onGap?: (gap: EventGap) => void; onError?: (err: ApiError) => void }, opts?: { lastEventId?: string; signal?: AbortSignal })` → `GET /api/v1/events?follow=true...`（附 `Accept: text/event-stream`、`Authorization: Bearer` 与可选 `Last-Event-ID`）：`event: gap` → `onGap(EventGap)`、`event: error` → 解码 `ApiError` 交由 `onError`（缺省则抛出终止）、其余事件名（含动态 `ev.Type` 如 `task.status_changed`/`worker.drained` 或省略 `event:`）→ `onEvent(JournalEvent)`；
       - `streamInteractTask(taskId, req: InteractTaskRequest, handlers: { onEvent: (ev: InteractEvent) => void }, signal?: AbortSignal)` → `POST /api/v1/tasks/${enc(taskId)}/interact`（附 `Accept: text/event-stream`、`Content-Type: application/json`、`Authorization: Bearer`），逐帧解码 `event: interact`（含 `285c` 流中合成终端错误帧 `{event_type:"failed",terminal:true,error_code:"WORKER_UNAVAILABLE"}`）；
     - **`nib/web/src/api/ws.ts`**：导出 `base64UrlEncode(input: string)`（基于 `TextEncoder` 的无填充 URL-safe Base64，与 `nib/server/auth.go:108-115` 1:1 匹配）、`buildWSUrl(topics: string[])`、`buildWSProtocols(token: string)`（`['nib.v1']` 或 `['nib.v1', 'nib.bearer.' + base64UrlEncode(token)]`，严禁通过 URL 查询参数传 Token）与 `connectEventStream({ topics, onEvent, onStatusChange?, autoReconnect? })`（**每次重连动态读取最新 `getApiToken()`**，确保用户在 `App.vue` 更新 Token 后无需重建页面即可恢复连接，含指数退避与 `close()` 清理）；
     - 新增 4 份前端测试：`nib/web/src/__tests__/setup.ts`、`nib/web/src/router.spec.ts`、`nib/web/src/App.spec.ts`（覆盖 SFC 挂载、顶栏导航占位、主题切换、`401` 认证条弹出与 `sessionStorage` 写入/清除及 `onUnmounted` 取消订阅）、`nib/web/src/api/client.spec.ts`（覆盖 `ApiError`、`401` 钩子、14 个 REST 方法路径/查询/动词编码及 WS 动态重连令牌）、`nib/web/src/api/sse.spec.ts`（覆盖非 2xx `ApiError`、`401` 通知、跨块 UTF-8 中文拆分、`CRLF`、冒号后保留次空格、多行 `data:`、`event: gap`/`event: error`/动态事件名、EOF 尾帧、`streamInteractTask` 合成失败帧与 `AbortSignal` reader 释放）。
- **严禁触碰的禁区**：
  - 严禁 `nib/web/` 引用或导入根仓库 `web/` 下的任何源码、样式或 `node_modules`；
  - 严禁在 `nib/web/`、`nib/webui/` 或 `nib/scripts/build-webui.go` 中出现任何 `sofa`/`r42`/`nerv` 领域硬编码概念（如 `qc`、`arbitrator`、`gatekeeper`、`hcl`、`sofa_api_token`）；
  - 严禁将 Bearer Token 存入 `localStorage`、Cookie 或 URL 查询参数；
  - 严禁在本片实现 `RunsView`/`CatalogView`/`WorkersView`、`RunDetailView` 或 `TaskInspectorDrawer` 的具体业务界面（依次由 `296b` 与 `297` 实现）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/webui/dist/.keep` | 占位文件保证无前端预构建产物时 `//go:embed all:dist` 正常编译 |
| Create | `nib/webui/handler.go` | 纯 Go 嵌入式 SPA 处理器（未构建 `no-cache` 降级页、raw+clean 保留路径 404、点文件拦截、`gzip`/`ETag`/`304` 与 CSP/安全头） |
| Create | `nib/webui/handler_test.go` | 覆盖降级页、History 回落、缺失 `.js`/点文件 404、raw+uncleaned 保留路径 404、压缩缓存与安全响应头 |
| Create | `nib/scripts/build-webui.go` | `//go:build ignore` 独立前端构建脚本（优先探测 `nib/web` 防误构建 `sofa/web`，原子同步至 `nib/webui/dist`） |
| Modify | `nib/server/server.go` | `Config` 新增 `WebUI`/`DisableWebUI`（`DisableWebUI` 优先清空 `WebUI`）、默认挂载 `webui.NewHandler()` 并以 `handlePublicNotFound` 加固 raw+clean 保留路径 404 |
| Create | `nib/server/webui_test.go` | 覆盖默认 SPA 挂载、`/api/*`/`//api/*`/`/actors`/`/dapr`/`/healthz/*` 404 隔离（含自定义 `WebUI`）与 `DisableWebUI` 优先语义 |
| Create | `nib/web/.gitignore` | 忽略 `node_modules/` 与 `dist/` 保证构建不污染工作树 |
| Create | `nib/web/package.json` | 独立 Vue 3 + TypeScript + Vite + Vitest 包清单（零根仓库 `web/` 依赖） |
| Create | `nib/web/tsconfig.json` | 严格 TypeScript 编译配置 |
| Create | `nib/web/vite.config.ts` | Vite 构建/开发代理与 Vitest `jsdom`/`globals: true` 配置 |
| Create | `nib/web/index.html` | SPA 入口 HTML（`nib Control Plane`） |
| Create | `nib/web/src/env.d.ts` | Vue SFC 与 Vite 客户端类型声明 |
| Create | `nib/web/src/main.ts` | Vue 应用挂载入口 |
| Create | `nib/web/src/style.css` | 领域无关暗色/亮色主题变量与基础排版样式 |
| Create | `nib/web/src/router.ts` | 轻量 History 路由器（`__nibRouterState__` 单例、`/runs`、`/runs/:runId?task=`、`/catalog`、`/workers`） |
| Create | `nib/web/src/App.vue` | 顶栏导航、主题切换、`sessionStorage` Bearer Token `password` 认证条（含 `onUnmounted` 退订）与 4 路由占位壳 |
| Create | `nib/web/src/api/types.ts` | 与 Stage 17 Go 线协议 1:1 对齐的领域无关 TypeScript DTO（含 `PlannedNode`、`StageDefinition`、4 处 `owner_namespace` 与 `289a`/`294b` 字段） |
| Create | `nib/web/src/api/client.ts` | `ApiError`、`sessionStorage` Token 管理、`onUnauthorized` 退订钩子与 14 个冻结 REST 方法 |
| Create | `nib/web/src/api/sse.ts` | `fetch` + `ReadableStream` 认证 SSE 解码器（非 2xx 错、reader 释放、UTF-8/CRLF/空格规则）及 `streamEvents` / `streamInteractTask` |
| Create | `nib/web/src/api/ws.ts` | `base64UrlEncode`、`nib.v1`/`nib.bearer.` WS 协议构造与每次重连动态取 Token 的重连客户端 |
| Create | `nib/web/src/__tests__/setup.ts` | Vitest 测试环境初始化（`sessionStorage`/`ResizeObserver` 复位） |
| Create | `nib/web/src/router.spec.ts` | 覆盖全部路由解析、单次解码、`buildPath`/`replaceQuery` 与未知路径回落 |
| Create | `nib/web/src/App.spec.ts` | 覆盖 `App.vue` 挂载、导航、主题切换、`401` 认证条与 `sessionStorage` 生命周期 |
| Create | `nib/web/src/api/client.spec.ts` | 覆盖 `ApiError`、`401` 钩子、14 个 REST 契约与 WS 动态重连令牌 |
| Create | `nib/web/src/api/sse.spec.ts` | 覆盖非 2xx、`401`、跨块 UTF-8/CRLF/空格规则、`gap`/`error`/动态事件/EOF、`streamInteractTask` 与取消释放 |

---

## 3. 实施要点与验收门禁

1. **自包含拆仓、双路径安全与前端流式认证铁律**：Go 侧所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`nib/webui` 与 `nib/server` 必须对 raw 与 cleaned 路径双重拦截 `/api`、`/actors`、`/dapr`、`/healthz` 永不落入 SPA 回落；`nib/scripts/build-webui.go` 必须优先匹配 `nib/web`；前端严禁将 Bearer Token 存入 `localStorage` 或 URL 查询参数，SSE 必须走 `fetch` + `ReadableStream`（附 `Authorization: Bearer` 并在 `finally` 释放 reader），WS 每次重连必须动态读取最新 Token。
2. **验收命令**：
   - `go test -race ./nib/webui/... ./nib/server/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
   - `npm --prefix nib/web install && npm --prefix nib/web run typecheck && npm --prefix nib/web test && npm --prefix nib/web run build`
