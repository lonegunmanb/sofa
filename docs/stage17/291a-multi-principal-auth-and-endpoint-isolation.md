# 分片 291a：Namespace 级多主体鉴权与 Task/Interact/Batch/Decision 端点隔离

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§4.3）与前置分片 [281b-purge-sofa-from-registry-brand-client-and-blobs.md](./281b-purge-sofa-from-registry-brand-client-and-blobs.md)、[285c-nib-server-and-client-streaming-interact-api.md](./285c-nib-server-and-client-streaming-interact-api.md)、[290c-batch-submit-api-and-depgate-wiring.md](./290c-batch-submit-api-and-depgate-wiring.md)。
> **所属阶段**：Stage 17 Track C（多租户 Namespace 鉴权与跨命名空间隔离第 1 片：多主体鉴权核心、核心读写端点越权拦截、WS 握手鉴权封口与服务端 CLI 配置加载）
> **前置依赖**：`281b`、`285c`、`290c`。
> **工作量预算**：`C=3, B=2 (nib/server 多主体鉴权与端点拦截 + cmd/nib 服务端配置加载), L=3 (实测存量非测试代码: nib/server/auth.go(207) + server.go(581) + blobs.go(398) + ws.go(250) + handlers.go(1,241) + decisions.go(167) + cmd/nib/server_cmd.go(318) = 3,162 LOC，另含前置 285c/290c 引入的 interact.go/batch.go ~400 LOC，总计 ~3,562 LOC <= 4,000；另新建 auth_principal.go), S=2 (全主体 SHA-256 常量时间扫描防侧信道、legacy APIToken/dev 兼容与全端点变更前 fail-closed 鉴权), G=0 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **构建多主体鉴权核心 `AuthPrincipal` / `authRegistry`、WS 握手封口与 `/blobs/presign` 写角色拦截（新建 `nib/server/auth_principal.go` + 扩展 `nib/server/{auth,server,blobs,ws}.go`）**：
     - 在 `nib/server/auth_principal.go` 导出多主体契约与**值接收者**脱敏格式化（确保值与指针在 `%v`/`%+v`/`%#v` 下均绝不泄露 `Token`）：
       ```go
       type AuthRole string

       const (
           RoleAdmin      AuthRole = "admin"
           RoleController AuthRole = "controller"
           RoleReadOnly   AuthRole = "readonly"
       )

       type AuthPrincipal struct {
           ID         string   `json:"id"`
           Token      string   `json:"token"`
           Role       AuthRole `json:"role"`
           Namespaces []string `json:"namespaces"`
       }

       func (p AuthPrincipal) String() string   // 不包含 Token
       func (p AuthPrincipal) GoString() string // 不包含 Token
       ```
     - 为 `*AuthPrincipal` 提供 **nil-safe**（nil 接收者一律返回 `false`）辅助方法：
       - `AllowsNamespace(ns string) bool`：将 `strings.TrimSpace(ns) == ""` 视为空 Namespace（仅对 `IsWildcard()` 放行）；非空 `ns` 按精确字符串比对（不作静默 Trim）；
       - `IsWildcard() bool`、`CanMutate() bool`（仅 `RoleAdmin`/`RoleController`）、`IsAdmin() bool`（仅 `RoleAdmin`）；
     - 在 `nib/server/server.go` `Config` 新增 `AuthPrincipals []AuthPrincipal`；在 `nib/server/auth.go` **保留既有 `ValidateListenSecurity(publicAddr, internalAddr, apiToken string, devMode bool) error` 签名零破坏**，并新增 `ValidateListenSecurityWithPrincipals(publicAddr, internalAddr, apiToken string, principalCount int, devMode bool) error`（只要 `strings.TrimSpace(apiToken) != "" || principalCount > 0` 即满足非 `--dev` / 非回环鉴权要求；仍强制 `internalAddr` 仅限回环）；
     - `newAuthRegistry(apiToken string, principals []AuthPrincipal, devMode bool) (*authRegistry, error)` 启动期严格校验（所有返回错误绝不含原始 Token）：
       1. 校验每个主体 `ID` 非空且无首尾空白（全局唯一，且当 `strings.TrimSpace(apiToken) != ""` 时禁止与合成 ID `"legacy-api-token"` 冲突）、`Token` 非空且无首尾空白（全局去重，若与 `APIToken` 或其他主体重复则拒绝启动）、`Role ∈ {admin, controller, readonly}`、`Namespaces` 非空且每个元素非空、无首尾空白（按序去重；含 `"*"` 时标记 `wildcard = true`）；
       2. 若 `strings.TrimSpace(apiToken) != ""`，合成向后兼容主体 `{ID: "legacy-api-token", Role: RoleAdmin, Namespaces: ["*"]}` 并注册其 Token 哈希（不修改调用方切片）；
       3. 仅当 `devMode == true && strings.TrimSpace(apiToken) == "" && len(principals) == 0` 时启用 `tokenlessDev = true`，请求期注入合成主体 `{ID: "dev-loopback", Role: RoleAdmin, Namespaces: ["*"]}`；**一旦配置了任意 `APIToken` 或 `AuthPrincipals`，即便 `DevMode == true` 也必须严格校验 Bearer Token，绝不旁路**；
     - **零长度/顺序时序侧信道匹配与 Fail-Closed 上下文助手**：
       - 启动期将每个有效主体的 Token 预计算为 `tokenHash [32]byte = sha256.Sum256([]byte(rawToken))`，**`authRegistry` 内存与克隆出的请求上下文 `*AuthPrincipal` 均不保留明文 `Token`**；
       - `authenticateToken(tok string) (*AuthPrincipal, bool)` 对 `tok` 计算 `gotHash := sha256.Sum256([]byte(tok))`，**遍历全部注册条目不提前 `break`**，以 `subtle.ConstantTimeCompare(gotHash[:], entry.tokenHash[:]) == 1` 记录命中下标；
       - `bearerAuthMiddleware` 接入 `*authRegistry`，验证通过后通过 `withAuthPrincipal(r.Context(), principal)` 注入上下文；`requireMutateRole(w, r)` 与 `requireNamespace(w, r, ns)` 若发现 `principalFromContext(r.Context()) == nil` 则 fail-closed 返回 `401 UNAUTHORIZED`（绝不 panic 或旁路），否则越权分别返回 `403 FORBIDDEN_ROLE` 与 `403 FORBIDDEN_NAMESPACE`；
     - **消除 `/api/v1/blobs/presign` 与 `/api/v1/ws` 两条 `mountAuthedRoutes` 外的鉴权旁路**：
       - **`nib/server/blobs.go`（`L113-145`）**：在 `handleBlobPath` 中将 `POST /api/v1/blobs/presign` 的 `s.authorizeBearer(r)` 切换为 `principal, ok := s.authenticateBearer(r)` 并通过 `r = r.WithContext(withAuthPrincipal(r.Context(), principal))` 透传给 `handlePresignBlob`；在 `handlePresignBlob` 内 **于 `normalizePresignRequest(&req)` 成功之后** 执行 `if req.Method == http.MethodPut && !s.requireMutateRole(w, r) { return }`（使 `"put"`/`" put "` 对 `readonly` 返回 `403 FORBIDDEN_ROLE`，空 `""` 归一化为 `"GET"` 放行 `readonly`，非法方法仍返回 `400 INVALID_BLOB_REQUEST`；`/api/v1/blobs/<key>` 仍由签名 capability 令牌鉴权）；
       - **`nib/server/ws.go`（`L188-227` 仅改握手鉴权，不动 `WSHub` 内部结构与广播过滤）**：将 `websocketSubprotocols` / `handleWebSocket` 接入 `s.auth`（支持 `Authorization: Bearer` 与 `Sec-WebSocket-Protocol: sofa.bearer.<b64>`）：当 `!s.auth.tokenlessDev` 时缺少或无效 Token 一律返回 `401 UNAUTHORIZED`（堵死 `APIToken == ""` + `AuthPrincipals != nil` 时的免鉴权漏洞）；本片在 `291b` 实现按 Namespace 帧过滤前，对 `!principal.IsWildcard()` 临时 fail-closed 返回 `403 FORBIDDEN_NAMESPACE`。
  2. **在 Task / Batch / Interact / Decision 全部端点实施变更前 Fail-Closed 角色与 Namespace 边界（同时保持存量通配测试 100% 向后兼容）**：
     - **Tasks（`nib/server/handlers.go`）**：
       - `POST /api/v1/tasks`：`decodeJSONBody` 后立即执行 `requireMutateRole` + `requireNamespace(req.Spec.Owner.Namespace)`（**早于** `validateTaskSecretRefs`、`290c` 的 `KnownUpstreams` `GetTask`、`DepGate.RegisterBatch` 与 `Tasks.SubmitTask`；非通配主体提交空 `Owner.Namespace` 返 `403 FORBIDDEN_NAMESPACE`，通配 `*` 放行空 NS 保持 `auth_test.go:39` 兼容）；
       - `GET /api/v1/tasks/{task_id}`：允许三类角色；`GetTask` 返回 `Found` 后**立即**校验 `requireNamespace(resp.Spec.Owner.Namespace)`（**早于** `validateTaskSecretRefs` 与 `Dispatcher.TrackTask` 副作用，防止 `502 TASK_STATE_INVALID` 侧信道或外租户 `TaskSpec` 泄露）；
       - `POST /api/v1/tasks/{task_id}/{pause,resume,cancel,decisions}`：均须先校验 `requireMutateRole`；获取任务快照 `snap` 后**立即**校验：若 `snap == nil` 且 `!principal.IsWildcard()` 返回 `404 TASK_NOT_FOUND`（通配保持既有行为），若 `snap != nil` 则立即执行 `requireNamespace(snap.Spec.Owner.Namespace)`（**早于** `CONTROL_REJECTED`、`CONTROL_VERSION_STALE`、`DECISION_ID_MISMATCH`、`isResumeReplay`、Worker 转发与 Actor 写入）；
       - `POST /api/v1/tasks/{task_id}/ack`：先校验 `requireMutateRole`，调用 `controlSnapshot(ctx, req.TaskID, req.Generation)`（RPC 错返 `502 TASK_SERVICE_ERROR`）；若 `snap != nil` 立即校验 `requireNamespace(snap.Spec.Owner.Namespace)`；若 `snap == nil`，非通配主体返 `404 TASK_NOT_FOUND`，通配 `*` 保持既有直调 `AckTaskTerminal` 路径（兼容 `tasks_test.go:420-444`）；
     - **Batch & Interact（`nib/server/batch.go`、`nib/server/interact.go`）**：
       - `POST /api/v1/tasks:batch`：入口校验 `requireMutateRole`，在批内同 Namespace 校验通过后立即校验 `requireNamespace(batchNS)`（早于外部 `GetTask` 探测与 `DepGate.RegisterBatch`）；
       - `POST /api/v1/tasks/{task_id}/interact`：先校验 `requireMutateRole`，在 `GetTask` 返回 `Found` 后**立即**校验 `requireNamespace(resp.Spec.Owner.Namespace)`（早于 `409 TASK_NOT_RUNNING` 状态/代际检查与 `WorkerInteractInvoker.InteractTask`）；
     - **Decisions（`nib/server/handlers.go`、`nib/server/decisions.go`）**：
       - `GET /api/v1/decisions`：允许三类角色；若查询参数显式指定了非空 `owner_namespace` 且 `!principal.AllowsNamespace(ownerNamespace)` 返回 `403 FORBIDDEN_NAMESPACE`；否则在返回前强制按 `filterDecisionsForPrincipal`（`principal.AllowsNamespace(item.OwnerRef.Namespace)`）过滤；
       - `POST /api/v1/decisions`：先校验 `requireMutateRole`；
         - `req.TaskID == ""`：**早于** `store.Get` 查重与 `req.OwnerRef.Validate()` 执行 `requireNamespace(w, r, req.OwnerRef.Namespace)`（非通配提交空/越权 NS 返 `403 FORBIDDEN_NAMESPACE` 不暴露 `DECISION_ALREADY_EXISTS`；通配空 NS 仍落入 `400 INVALID_OWNER`）；
         - `req.TaskID != ""`：通配 `*` 保留 `fillLinkedDecisionMetadata` 的“已有完整 `(Generation, OwnerRef)` 跳过 `GetTask`”既有快路径（兼容 `workers_decisions_test.go:397-418`）；非通配主体**早于** `store.Get` 查重与 `WaitHuman` 强制调用 `GetTask`（`Tasks == nil` 返 `503`、RPC 错返 `502`、`!Found` 返 `404 TASK_NOT_FOUND`），校验 `requireNamespace(snap.Spec.Owner.Namespace)`，若调用方同时传入非空 `req.OwnerRef.Namespace` 则先验 `requireNamespace(req.OwnerRef.Namespace)` 且与 `snap.Spec.Owner.Namespace` 不一致时返回 `409 DECISION_CONFLICT`；
       - `POST /api/v1/decisions/{id}/answer`：先校验 `requireMutateRole`、trim `req.TaskID`、校验 `req.Answer` 并加载 `existing, exists, err := store.Get(...)`；
         - 通配 `*` 保留既有路径（不新增额外 `GetTask` RPC，兼容 `workers_decisions_test.go:220-485` 全部 4 个关联决策单测）；
         - 非通配主体在 `validateAnswerConflict`、`DecisionStatusAnswered` 幂等重放、`SubmitDecision` 与 `store.Save` **之前**执行严格归属核验：
           1. 若 `exists`：优先校验 `requireNamespace(existing.OwnerRef.Namespace)`（阻断跨 NS 的 `DECISION_CONFLICT` / 幂等回显泄露）；若 `req.OwnerRef != nil && strings.TrimSpace(req.OwnerRef.Namespace) != ""` 同步校验 `requireNamespace(req.OwnerRef.Namespace)`；
           2. 计算 `linkedTaskID := firstNonEmpty(req.TaskID, existing.TaskID)`：若非空，强制查 `GetTask(linkedTaskID, effectiveGen)`（`503`/`502`/`404 TASK_NOT_FOUND`），校验 `requireNamespace(snap.Spec.Owner.Namespace)`，且若 `existing.OwnerRef.Namespace` 或 `req.OwnerRef.Namespace` 非空且与任务 Namespace 不一致返 `409 DECISION_CONFLICT`（堵死无任务决策 + 伪造跨 NS `req.TaskID` 注入向量）；当 `!exists && (req.OwnerRef == nil || req.OwnerRef.Validate() != nil)` 时用 `snap.Spec.Owner` 回填 `OwnerRef` 后再持久化；
           3. 若 `!exists && linkedTaskID == ""`：要求 `req.OwnerRef != nil` 且 `requireNamespace(req.OwnerRef.Namespace)`（否则 `403 FORBIDDEN_NAMESPACE`）。
  3. **服务端 CLI 多主体配置加载（`cmd/nib/server_cmd.go`）与全量安全测试**：
     - 在 `cmd/nib/server_cmd.go` 新增 `--auth-principals-file`（env: `NIB_AUTH_PRINCIPALS_FILE`）标志与 `loadAuthPrincipalsFile(path string) ([]server.AuthPrincipal, error)`：**在初始化 `BlobStore`/`daprhost` 之前**快速解析，限制文件大小上限 **`1 MiB`**，强制 `DisallowUnknownFields()` 与尾随 JSON token EOF 校验，并**拒绝空/`null` 列表（`len(principals) == 0`）**（杜绝显式配置文件为空时静默降级为 `--dev` 无鉴权模式），且任何错误信息绝不回显原始 Token；
     - 新增 `nib/server/auth_principal_test.go` 与 `cmd/nib/server_cmd_auth_test.go`：覆盖启动校验（重复 Token/ID、与 `"legacy-api-token"` 碰撞、非法 Role、含空白 Namespace）、`AuthPrincipal.String()`/`GoString()` 脱敏、`DevMode + AuthPrincipals` 不旁路、单 `APIToken` 兼容、`readonly` 拦截全部变更（含 `handlePresignBlob` 小写 `"put"` 返 `403` vs 空方法 `""` 放行）、`controller` 跨 NS 访问 `Tasks`（含空 `Owner.Namespace`、前置 oracle 顺序、`snap == nil` 返 `404` vs 通配兼容）/`Batch`/`Interact`/`Decisions`（含 `Ack`/`Create`/`Answer` 伪造跨 NS `TaskID`）全返 `403 FORBIDDEN_NAMESPACE` 且后端写 mock 调用次数为 0、`handleWebSocket` 在 `AuthPrincipals != nil && APIToken == ""` 时拒绝无 Token 返回 `401` 且对非通配主体临时返回 `403`，以及 `loadAuthPrincipalsFile` 拒绝 `[]`/`null`/尾随 token/超限文件且错误不含 Token 明文。
- **严禁触碰的禁区**：
  - 严禁修改既有 `ValidateListenSecurity(publicAddr, internalAddr, apiToken string, devMode bool) error` 函数签名；
  - 严禁在 `authRegistry` 内存、上下文 `*AuthPrincipal`、日志或 HTTP 错误响应中保留或输出任何明文 `Token`；
  - 严禁在本片修改 `WSHub` 内部结构/广播过滤逻辑、`handleListWorkers`/`handleUpdateWorkerTaints`、`TaskEvents`、`nib/worker/secrets` 或 `nib/server/blobs.go` 的 `ns/` 前缀/Grant 逻辑（依次由 `291b` 与 `292` 完成）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/server/auth_principal.go` | 定义 `AuthRole`/`AuthPrincipal`（值接收者脱敏 `String`/`GoString`）/`authRegistry`（SHA-256 常量时间全扫描、去重校验与上下文/角色/NS 助手） |
| Modify | `nib/server/auth.go` | 新增 `ValidateListenSecurityWithPrincipals`（保持 `ValidateListenSecurity` 不变）并将 `bearerAuthMiddleware` 接入 `*authRegistry` |
| Modify | `nib/server/server.go` | `Config` 新增 `AuthPrincipals`、`Server` 持有 `*authRegistry`、新增 `authenticateBearer` 供路由与 `/blobs/presign` 复用 |
| Modify | `nib/server/blobs.go` | `L113-145`：`handleBlobPath` 将 `/blobs/presign` 切换为 `s.authenticateBearer(r)` 并注入上下文；`handlePresignBlob` 于 `normalizePresignRequest` 后校验 `PUT` 写权限 |
| Modify | `nib/server/ws.go` | `L188-227`：仅改握手鉴权接入 `s.auth`（封堵无 `APIToken` 时免鉴权旁路，并对非通配主体临时 fail-closed 返回 `403` 至 `291b`） |
| Modify | `nib/server/handlers.go` | 为 Task 端点（`Submit`/`Get`/`Pause`/`Resume`/`Cancel`/`Ack`/`EnqueueDecision`）与 Decision 端点（`List`/`Create`/`Answer`）接入角色与变更前 Namespace 鉴权 |
| Modify | `nib/server/decisions.go` | 新增 `filterDecisionsForPrincipal` 按 `principal.AllowsNamespace(OwnerRef.Namespace)` 过滤决策列表 |
| Modify | `nib/server/batch.go` | `POST /api/v1/tasks:batch` 入口增加 `requireMutateRole` 与 `requireNamespace(batchNS)` 前置拦截 |
| Modify | `nib/server/interact.go` | `POST /api/v1/tasks/{task_id}/interact` 增加 `requireMutateRole` 与 `GetTask` 后 `requireNamespace` 前置拦截 |
| Modify | `cmd/nib/server_cmd.go` | 新增 `--auth-principals-file` / `NIB_AUTH_PRINCIPALS_FILE`（`1 MiB` 上限、严格 JSON、拒绝空/`null` 列表）并在 `BlobStore` 初始化前加载 |
| Create | `nib/server/auth_principal_test.go` | 覆盖多主体启动校验、脱敏、role/namespace 越权零旁路（含 `Ack`/`Create`/`Answer`/`Interact`/`Batch`/`Presign`/`WS`）与存量通配兼容 |
| Create | `cmd/nib/server_cmd_auth_test.go` | 覆盖 `--auth-principals-file` 正常加载、拒绝 `[]`/`null`/未知字段/尾随 token/重复 Token 且错误不含 Token 明文 |

---

## 3. 实施要点与验收门禁

1. **Fail-Closed 与质量纪律**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；任何非通配主体的变更与查询必须在观察到权威 `Owner.Namespace` 且命中 `principal.AllowsNamespace(...)` 后方可执行任何 oracle 检查、Worker 转发、Actor 写入或存储落盘；`authRegistry` 仅保存 Token 的 SHA-256 摘要并全量常量时间扫描无早退。
2. **验收命令**：
   - `go test -race ./nib/server/... ./cmd/nib/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
