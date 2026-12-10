# 分片 166：REST / MCP / CLI 删除暂停 `mode`，新增 `grace_seconds` / `--grace` 与 `immediate` / `--immediate`（Pause / Pause Immediate），前台 Ctrl+C 改为协作式暂停

> **上位规范**：必须完整通读 [README.md](./README.md) Track B 章节与 [cooperative-pause-design.md](./cooperative-pause-design.md)（D1、D12、§7 遗留决策）。
> **前置依赖**：`163`–`165`（`run.PauseRunReq{Reason, GraceSeconds, Immediate}`、`ResumeRunResp.Queued` 已就绪）。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：把「暂停」对外接口的 `mode` 彻底删除，换成两个入口 **Pause**（可选 `grace_seconds`）与 **Pause Immediate**（`immediate`）：
  1. REST `POST /api/v1/runs/{run_id}/pause`；
  2. MCP 工具 `sofa_pause_run`（及 `MCPPauseRun` 端口、`RunLifecycleQuery`）；
  3. CLI `sofa pause <run_id> [--grace <duration> | --immediate]`；
  4. 前台 `sofa apply` 按 Ctrl+C 的行为；
  5. `ResumeRunResp.Queued` 在 REST / MCP / CLI 输出中可见；
  6. 契约文档 `docs/architecture-contract.md`、`readme-en.md`、`README.md` 的暂停描述。
- **严禁触碰的禁区**：
  - **不保留任何 `mode` 兼容**：不接受、不忽略、不转换；旧调用方必须得到明确 400 / invalid params 错误；
  - 严禁修改 `internal/actor/**` 生产代码、`web/**`（`167`）；
  - 严禁改 `CachingBackend` 的逻辑（它只是透传，保持不动）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/server/handlers.go` | `handlePauseRun`（约 L990–1016）；`handleResumeRun`（约 L1018 起）响应透传 `queued` |
| Modify | `internal/server/mcp_write_port.go` | `MCPPauseRun`（约 L185–210）、`MCPResumeRun` |
| Modify | `internal/mcpserver/types.go` | `RunLifecycleQuery`（约 L109）把 `Mode string` 换成 `GraceSeconds *int` 与 `Immediate bool`；`RunLifecycleResult` 新增 `Queued bool \`json:"queued,omitempty"\``（仅 resume 使用） |
| Modify | `internal/mcpserver/tools_write.go` | 删除 `pauseModePlanned`/`pauseModeImmediate` 常量与 `runLifecycleIn.Mode`；新增专用入参 `pauseRunIn`；`pauseRunTool`；工具描述 |
| Modify | `internal/cli/ops_cmd.go` | `newPauseCommand`（约 L173–210）；resume 命令输出 |
| Modify | `internal/cli/apply_cmd.go` | Ctrl+C 处理（约 L423–438） |
| Modify | `internal/uidemo/backend.go` | `DemoBackend.PauseRun`（约 L205–218）如有对 `Mode` 的假设则去掉；`ResumeRun` 如需 `Queued` 字段保持 `false` |
| Modify | `docs/architecture-contract.md` | 约 L136 暂停接口描述 |
| Modify | `readme-en.md`（约 L117–118）、`README.md`（同一节，先 `Select-String -Path README.md -Pattern '暂停|Pause'` 定位） | 暂停说明 |
| Modify | 既有测试 | `internal/server/server_test.go`、`internal/server/mcp_write_tools_test.go`、`internal/server/state_cache_test.go`、`internal/mcpserver/mcpserver_write_test.go`、`internal/cli/cli_apply_test.go`、`internal/uidemo/demo_test.go` |
| Create | `internal/cli/pause_cmd_test.go`、`internal/server/pause_api_test.go` | 新增单测 |

---

## 3. 核心契约与保姆级步骤

### 3.1 REST（逐字契约）

`POST /api/v1/runs/{run_id}/pause`

- 请求体（可选，`Content-Length == 0` 视为 `{}`）：`{"reason": "<string>", "grace_seconds": <int>, "immediate": <bool>}`，三字段均可选。
- 也接受查询参数 `?grace_seconds=<int>` 与 `?immediate=<bool>`；**先合并再校验**：同名参数 query 覆盖 body；合并后的 `immediate == true` 且 `grace_seconds` 存在 → 400 互斥错误；`immediate=false` 与 `grace_seconds` 同时给出**不冲突**。
- 校验与错误（HTTP 400，`writeJSONError`，文案逐字）：
  | 条件 | 文案 |
  | :--- | :--- |
  | 查询参数含 `mode`（无论值） | `pause mode is no longer supported; use grace_seconds or immediate` |
  | 请求体含未知字段（含 `mode`） | `invalid json body: <decoder error>`（对 `json.Decoder` 调用 `DisallowUnknownFields()`；未知字段为 `mode` 时，**把错误文案替换为** `pause mode is no longer supported; use grace_seconds or immediate`） |
  | `grace_seconds` 查询参数无法解析为整数 | `invalid grace_seconds %q` |
  | `grace_seconds <= 0` | `invalid grace_seconds %d (must be > 0)` |
  | `immediate` 与 `grace_seconds` 同时给出 | `immediate and grace_seconds are mutually exclusive` |
  | `immediate` 查询参数无法解析为布尔 | `invalid immediate %q` |
- 成功：调用 `Backend.PauseRun(ctx, runID, &run.PauseRunReq{Reason: ..., GraceSeconds: ..., Immediate: ...})`，响应 200 + 既有 `PauseRunResp` JSON（接口形状不变）。
- `POST /api/v1/runs/{run_id}/resume` 响应 JSON 现在会带 `"queued": true`（仅排队时出现，`omitempty`）。核对 `handleResumeRun` 是否直接序列化 `run.ResumeRunResp`；若是则自动透传，无需改，仅补测试。

### 3.2 MCP

- 新增专用入参（不再复用与 resume/delete 共享的 `runLifecycleIn`）：
  ```go
  type pauseRunIn struct {
      RunID        string `json:"run_id"`
      GraceSeconds *int   `json:"grace_seconds,omitempty" jsonschema:"optional: force-terminate sessions that have not handed in their work after this many seconds (must be > 0); omit for no timeout"`
      Immediate    bool   `json:"immediate,omitempty" jsonschema:"force-terminate right away without waiting for sessions to hand in; mutually exclusive with grace_seconds"`
      // （此处没有 NoWait）
  }
  ```
  （注意：`NoWait` **不属于** `pauseRunIn`——它在 `tools_write.go` 里只被 `sofa_delete_run` 使用。`runLifecycleIn` 删掉 `Mode` 后继续供 resume/delete 使用，它们的 schema 也会随之不再暴露 `mode`。）
- 工具描述逐字：`Pause a run. Running sessions are asked to hand in their work (sofa_pause) before the run settles into PAUSED. Optional grace_seconds (positive) forces termination after the timeout; immediate=true terminates right away without waiting. The two options are mutually exclusive.`
- `pauseRunTool`：`GraceSeconds != nil && *GraceSeconds <= 0` → `invalidParams("invalid grace_seconds %d (must be > 0)", *GraceSeconds)`；`Immediate && GraceSeconds != nil` → `invalidParams("immediate and grace_seconds are mutually exclusive")`；否则 `h.svc.MCPPauseRun(ctx, RunLifecycleQuery{RunID, GraceSeconds, Immediate, Caller})`。**删除**对 `mode` 的所有解析。
- 旧客户端传入 `mode`：`github.com/google/jsonschema-go`（v0.4.3）对 struct 推断出的输入 schema 带 `additionalProperties:false`，MCP SDK（`modelcontextprotocol/go-sdk` v1.8.0，`mcp/server.go` 约 L402–407）会在调用前校验入参，未知属性 `mode` 自然被拒绝并**返回工具级错误结果 `CallToolResult{IsError: true}` 且 Go `err == nil`**（不再是旧代码 `invalidParams` 触发的 `*jsonrpc.Error`）。**不需要**自己检测 `mode`。注意：该库把 `jsonschema` tag 的全文当作 `description`，**没有** `jsonschema:"-"` 这种隐藏语法（写了会让字段以描述 `-` 暴露在 schema 里）；要隐藏字段只能用 `json:"-"`。因此**不要**给 `pauseRunIn` 加任何用于检测 `mode` 的字段。
- `server/mcp_write_port.go` 的 `MCPPauseRun`：去掉 mode 校验与默认值，直接 `Backend.PauseRun(ctx, runID, &run.PauseRunReq{GraceSeconds: q.GraceSeconds, Immediate: q.Immediate})`（`Reason` 留空）。`MCPResumeRun` 把 `resp.Queued` 带进 `RunLifecycleResult.Queued`。
- 删除 `163` §3.7 为编译而做的过渡适配（`mcp_write_port.go` 里的 `Immediate: mode == "immediate"` 以及 `handlers.go` 里解码 `mode` 的局部结构），按本节重写。

### 3.3 CLI

`sofa pause <run_id>`

- `Short`：`Pause an active run (sessions hand in their work, then the run settles into PAUSED)`。
- 新增 flag：`cmd.Flags().DurationVar(&grace, "grace", 0, "force-terminate sessions that have not handed in after this duration (must be > 0); omit for no timeout")`。
   - 实现细节：用 `cmd.Flags().Changed("grace")` 判断是否给出，**不要**依赖 `-1` 哨兵；给出且 `<= 0` → `usageError("invalid --grace %s (must be > 0)", grace)`。
   - 同时新增 `cmd.Flags().BoolVar(&immediate, "immediate", false, "do not wait for sessions to hand in; force-terminate right away")`；`--immediate` 与 `--grace` 同时给出 → `usageError("--immediate and --grace are mutually exclusive")`。
   - 请求体：`--grace` → `{"grace_seconds": int(grace.Seconds())}`；`--immediate` → `{"immediate": true}`；都未给出时发送 `{}`；**删除** `--mode` flag 与查询串 `?mode=`。`grace` 不是整秒（如 `1500ms`）时向下取整到秒；向下取整后为 `0`（如 `500ms`）同样按 `invalid --grace` 报错。
- 输出沿用 `Run %s status=%s (paused=%v)`。
- `sofa resume` 输出：当响应 `queued == true` 时额外打印一行 `Resume queued: run %s is still pausing and will resume automatically once paused`（紧随原输出之后）。

### 3.4 前台 `sofa apply` 的 Ctrl+C（`apply_cmd.go` 约 L423–438）

- 请求 URL 改为 `"/api/v1/runs/"+url.PathEscape(runID)+"/pause"`（无查询串）、请求体 `{}`；仍用 10 秒超时 context、仍以退出码 `130` 返回，**不等待 run 静止**。
- 告警文案保持：`warning: failed to pause run %s on interrupt: %v`。
- 成功提示逐字改为：`\nInterrupted: pause requested for run %s (status=%s); it settles once active sessions hand in their work\n`。

### 3.5 文档

- `docs/architecture-contract.md` 约 L136 替换为：`POST /api/v1/runs/{run_id}/pause`：协作式暂停（**Pause**）。run 进入 `PAUSING` 且不再派发新节点；运行中的 session 被要求调用 `sofa_pause` 交卷，交卷后节点进入 `PAUSED` 并释放槽位租约；全部静止后 run 进入 `PAUSED`。可选 `grace_seconds`（正整数）：省略表示不强制终止，给出则超时后强制终止并回退到上一个检查点。`immediate: true`（**Pause Immediate**）：不等交卷，立即强制终止，与 `grace_seconds` 互斥。`PAUSING` 期间的 `POST …/resume` 会排队，并在 run 进入 `PAUSED` 后自动执行。
- `readme-en.md` 两行 Plan/Immediate pause 替换为两行英文：`**Pause:** No new node is started. Running sessions are asked to hand in their work (checkpoint) and release their execution slot; pass a grace period to force-terminate sessions that do not.` 与 `**Pause Immediate:** Do not wait for sessions to hand in; force-terminate running work right away (progress since the last checkpoint is discarded).`；`README.md` 中文对应段落同义改写。

### 3.6 既有测试迁移（逐个）

| 文件 / 测试 | 迁移 |
| :--- | :--- |
| `internal/server/server_test.go` `memBackend.PauseRun`（约 L215–237）与 `pauseCalls`（L63） | 记录格式改为 `runID + ":" + label`，其中 `Immediate` 为 `"immediate"`，无 grace 为 `"none"`，否则十进制秒数；返回状态：`Immediate` → `PAUSED`，其余 → `PAUSING` |
| `server_test.go` 约 L1112–1127 | 原用 `?mode=immediate` 与 `{"mode":"planned"}`，改为 `?immediate=true` 与 `{"reason":"maintenance"}`，期望 `pauseCalls == []string{"run-sens:immediate","run-sens:none"}` |
| `internal/server/mcp_write_tools_test.go` 约 L415–437 | `sofa_pause_run` 入参去掉 `mode`；断言 `backend.pauseCalls` 长度仍为 1 |
| `internal/server/state_cache_test.go` 约 L107–112、L309 | `&run.PauseRunReq{}` 保持，无需改动；若有 `Mode` 引用则删除 |
| `internal/mcpserver/mcpserver_write_test.go` 约 L117、L445、L647 | L445 `"mode":"immediate"` → `"immediate":true`；L647–655 原用 `session.CallTool` + `require.Error(t, err)` 断言 `*jsonrpc.Error`，必须改为使用同文件约 L640 现成的 `callToolExpectIsError(t, session, "sofa_pause_run", map[string]any{"run_id": "run-1", "mode": "sometime"})`（SDK schema 拦截返回 `IsError: true, err == nil`） |
| `internal/cli/cli_apply_test.go` 约 L254–369、L486–527、L610–611 | `TestApplyForegroundCancelSendsImmediatePauseAndReturns130` 改名 `TestApplyForegroundCancelSendsPauseAndReturns130`：不再断言 `pauseMode == "immediate"`，改为断言收到 `/pause` 请求、**没有** `mode` 查询参数、请求体不含 `immediate`、退出码 130；L610 `cli.Run(... "pause","--mode","immediate" ...)` 改为 `"pause","--immediate"`，并断言请求体 `immediate == true` |
| `internal/uidemo/demo_test.go` 约 L362 | `POST /pause` 空体保持有效 |

### 3.7 新增 TDD 测试清单

**`internal/server/pause_api_test.go`**（复用 `server_test.go` 的 `memBackend` 与 httptest 辅助）：

| 测试名 | 断言 |
| :--- | :--- |
| `TestPauseRun_NoBodyNoGrace` | 空体 → `pauseCalls == ["run:none"]` |
| `TestPauseRun_GraceSecondsFromBody` | `{"grace_seconds":30}` → `"run:30"` |
| `TestPauseRun_GraceSecondsFromQueryWinsOverBody` | body 30、query 5 → `"run:5"` |
| `TestPauseRun_ModeQueryRejected` | `?mode=planned` → 400，文案逐字等于 `pause mode is no longer supported; use grace_seconds or immediate` |
| `TestPauseRun_ModeBodyRejected` | `{"mode":"immediate"}` → 400，同上文案 |
| `TestPauseRun_InvalidGraceRejected` | `?grace_seconds=abc` → 400 `invalid grace_seconds "abc"`；`0` → 400 `invalid grace_seconds 0 (must be > 0)`；`-1` → 400 `invalid grace_seconds -1 (must be > 0)` |
| `TestPauseRun_ImmediateFromBodyAndQuery` | `{"immediate":true}` 与 `?immediate=true` 均 → `pauseCalls == ["run:immediate"]` |
| `TestPauseRun_ImmediateAndGraceRejected` | 同时给 `immediate` 与 `grace_seconds` → 400 `immediate and grace_seconds are mutually exclusive`；`?immediate=maybe` → 400 `invalid immediate "maybe"` |
| `TestResumeRun_QueuedFlagPassedThrough` | `memBackend.ResumeRun` 返回 `Queued:true` → 响应 JSON 含 `"queued":true` |

**`internal/cli/pause_cmd_test.go`**（风格对齐 `cli_apply_test.go` 的 httptest 服务器与 `cli.Run`）：

| 测试名 | 断言 |
| :--- | :--- |
| `TestPauseCommand_NoGraceSendsEmptyBody` | `sofa pause run-1` → 请求体 `{}` 且无 `mode` |
| `TestPauseCommand_GraceFlagConvertedToSeconds` | `--grace 90s` → `grace_seconds == 90`；`--grace 1500ms` → `1` |
| `TestPauseCommand_NonPositiveGraceIsUsageError` | `--grace -5s` 与 `--grace 0s` → usage 错误，**不**发请求 |
| `TestPauseCommand_ImmediateFlagSendsImmediate` | `sofa pause run-1 --immediate` → 请求体 `{"immediate":true}` |
| `TestPauseCommand_ImmediateAndGraceMutuallyExclusive` | `--immediate --grace 10s` → usage 错误 `--immediate and --grace are mutually exclusive`，**不**发请求 |
| `TestPauseCommand_ModeFlagRemoved` | `--mode planned` → cobra 报 `unknown flag: --mode` |
| `TestResumeCommand_PrintsQueuedNotice` | 服务器返回 `queued:true` → 输出含 `Resume queued:` |

**`mcpserver`**：`TestPauseRunTool_GraceAndImmediatePassedThrough`（缺省、`grace_seconds=30`、`immediate=true` 三种）、`TestPauseRunTool_InvalidGraceRejected`（`0`、`-1`）、`TestPauseRunTool_ImmediateAndGraceMutuallyExclusive`、`TestPauseRunTool_LegacyModeRejected`（传 `mode` 必须经 `callToolExpectIsError` 断言返回 `IsError: true, err == nil`，**不断言具体文案**）。

### 3.8 验证与提交

```powershell
gofmt -w internal
go vet ./...
go test ./internal/server/... ./internal/mcpserver/... ./internal/cli/... ./internal/uidemo/... -count=1
go test ./... -count=1
Select-String -Path internal,web\src,docs\architecture-contract.md,README.md,readme-en.md -Recurse -CaseSensitive -Pattern 'Pause \((Planned|Immediate)\)|pauseModePlanned|pauseModeImmediate|\?mode=|pause\s+--mode|PauseRunReq\{[^}]*Mode:|"mode":\s*"(planned|immediate)"' -Include *.go,*.md,*.ts,*.vue | Where-Object { $_.Path -notmatch 'stage[0-9]+|specs' }
git diff --name-only HEAD | Select-String -Pattern 'contracts/actors|internal/actor/gen/(merge|registry)|verification/tla|wontonsched'
```

倒数第二条（残留 `mode` 检查）除历史阶段文档外必须无输出；最后一条默认预期无输出；若有输出，按 [设计文档 §6.1](./cooperative-pause-design.md) 评估处理（允许修改，但须重跑 TLC 并单独成片）。全绿后原子 `git commit` & `git push`，再进入 `167`。
