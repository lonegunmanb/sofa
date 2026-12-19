# 分片 220：每轮 QC Verdict 摘要事件（`sofa.qc.verdict`）与 `NodeDetail` / WebUI 投影

> **关联 Issue**：[#126](https://github.com/lonegunmanb/sofa/issues/126)
> **所属阶段**：Stage 13 阶段 I（QC 可靠性与可观测性增强，编号避开 Stage 14 `232`–`252`）
> **前置依赖**：无（与分片 `219` 文件完全隔离，可 100% 并行执行；零 Actor / 零 TLA+ / 零 `wontonsched` 变更）
> **工作量预算**：`C=3, B=2, L=2, S=2, G=1 => SWU=10`（上限 `<=12`）

---

## 1. 背景与唯一目标

当前每轮 QC 提交 `pass` 或 `revise` 结论后，具体打回原因（open issues 列表与 verdict summary）只埋在原始 NDJSON 节点日志里，操作员或监控代理必须翻查数千行日志才能判断 QC 是在抓真 bug 还是在吹毛求疵。

**唯一目标**：
1. 在 `WorkerRunner` 每轮 QC 结束（`qcErr == nil`）时，向节点日志流发射一条紧凑的结构化 `qc_verdict_summary` 日志事件（携带 `round`、`decision`、`summary`、`blocker_count`、`nit_count` 及精简 `issues` 列表）；
2. 在 `internal/mcpserver` 注册一等 SEP-3415 事件 `EventQCVerdict = "sofa.qc.verdict"`（同时归入 `sofa.control.event` 聚合流，支持 `events/list`、`events/poll`、`events/stream` 与 `sofa events watch --event sofa.qc.verdict`），由 `WSHub` 在接收节点日志流时无侵入桥接；
3. 在 `GET /api/v1/runs/{run_id}/nodes/{node_id}` 的 `NodeDetailResponse` 中新增 `qc_verdicts` 切片（从持久化日志中的 `qc_verdict_summary` 事件投影，跨重启与跨 epoch 完整保留）；
4. 在 WebUI `NodeInspectorDrawer.vue` 顶部增加一个紧凑可折叠的 **QC Verdicts** 摘要条，一眼展示最新一轮的 `PASS`/`REVISE` 状态、`blocker`/`nit` 计数与每条 open issue 的单行摘要。

**严禁触碰的禁区**：
- 严禁修改任何 `internal/actor/*`、`nib/actor/*`、`nib/session/*`、`internal/session/*` 或 `wontonsched` 文件（保持与分片 `219` 100% 文件隔离，零 Actor/TLA+ 侵入）；
- 严禁改变既有 `LogEvent` 序列化兼容格式或破坏现有 `sofa.node.*` / `sofa.decision.*` / `sofa.worker.*` 事件契约；
- 严禁在 `WSHub` 回调中同步阻塞调用 `RunActor` RPC（严守 Issue #119 无死锁纪律）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 精确修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/worker/runner/run_phases.go` | 在 `runQCRound` 持久化 `qcLedger` 后、`qcErr == nil` 时，构造 `QCRoundVerdictSummary`（`round`, `decision`, `summary`, `blocker_count`, `nit_count`, `issues: [{id, criterion, code, severity, message, path}]`, `timestamp`）并通过节点 log sink 发射 `kind = "qc_verdict_summary"`（JSON 编码写入 `text`，遵循已有 redact 管线） |
| Add | `internal/worker/runner/qc_verdict_summary.go` | 定义 `QCRoundVerdictSummary` 与 `QCRoundVerdictIssueSummary` 结构体、纯构造函数 `BuildQCRoundVerdictSummary(round int, verdict, openIssues)` 及解析函数 `ParseQCRoundVerdictSummary(text string)`（供 `server` 与 `runner` 复用，避免重复手写 JSON 解析） |
| Modify | `internal/mcpserver/event_ingestor.go` | 新增常量 `EventQCVerdict = "sofa.qc.verdict"`，纳入事件目录（`events/list` / `events/poll` / `events/stream` / `sofa.control.event`）；新增 `RecordQCVerdict(ctx, ev QCVerdictEventInput)` 幂等写入 journal（确定性 `eventId = evt_qcverdict_<run_id>_<node_addr>_e<epoch>_r<round>`，防重放重复） |
| Modify | `internal/server/ws_hub.go` | 在节点日志广播路径中识别 `kind == "qc_verdict_summary"`，异步非阻塞解析并回调已注册的 `onQCVerdict` 钩子喂给 `EventIngestor.RecordQCVerdict`（不持锁、不调 `RunActor` RPC） |
| Modify | `internal/server/handlers.go` | 在 `NodeDetailResponse` 增加 `QCVerdicts []runnerpkg.QCRoundVerdictSummary` (`json:"qc_verdicts,omitempty"`)；在 `handleGetNode` 投影日志时解析所有 `qc_verdict_summary` 事件按 `(epoch, round)` 升序去重填充 `QCVerdicts` |
| Modify | `internal/cli/server_cmd.go` | 在 server 装配处将 `WSHub` 的 `qc_verdict_summary` 回调接线到 `EventIngestor.RecordQCVerdict`（生产真实接线，不可遗漏） |
| Modify | `web/src/types/api.ts` | 为 `NodeDetailResponse` 补充 `QCRoundVerdictIssueSummary`、`QCRoundVerdictSummary` 与可选字段 `qc_verdicts?: QCRoundVerdictSummary[]` |
| Modify | `web/src/components/NodeInspectorDrawer.vue` | 在节点详情抽屉顶部渲染紧凑可折叠的 QC Verdicts 摘要条（当 `qc_verdicts?.length` 非空时显示最新轮次 `PASS`/`REVISE` 徽章、`blocker`/`nit` 计数、summary 预览及可展开的 issue 单行列表） |
| Add/Modify | `internal/worker/runner/qc_verdict_summary_test.go`、`internal/mcpserver/qc_verdict_event_test.go`、`internal/server/qc_verdict_projection_test.go` | 覆盖 `Build/Parse` 序列化、SEP-3415 `sofa.qc.verdict` 发射与幂等去重、`WSHub -> EventIngestor` 真实接线、`GET /api/v1/runs/{id}/nodes/{node}` 跨重启投影与旧日志向后兼容 |

---

## 3. 核心契约与验收标准

1. **事件与结构契约**：
   - 事件名固定为 `sofa.qc.verdict`，同时镜像到 `sofa.control.event` 聚合通道；
   - `data` JSON 至少包含：`run_id`, `node_addr`, `epoch`, `round`, `decision` (`"pass"` / `"revise"`), `summary`, `blocker_count`, `nit_count`, `issues`（每项含 `id`, `criterion`, `code`, `severity`, `message`, `path`）；
   - `blocker_count` 统计 `severity == "blocker"`（或空）的 open issue 数量，`nit_count` 统计非 blocker（`"nit"` / `"suggestion"`）的 open issue 数量；
   - 幂等性：相同 `(run_id, node_addr, epoch, round)` 重复观测时，基于确定性 `eventId` 去重，不产生重复 journal 记录。
2. **REST 投影与兼容性**：
   - `GET /api/v1/runs/{run_id}/nodes/{node_id}` 返回 `qc_verdicts`（无 QC 轮次时 `omitempty` 省略，保持旧客户端完全兼容）；
   - 即使 `sofa server` 重启，只要持久化节点日志存在 `qc_verdict_summary` 记录，`NodeDetailResponse.QCVerdicts` 仍能完整还原。
3. **CLI & MCP 端到端可用性**：
   - `sofa events watch --event sofa.qc.verdict` 与 MCP `events/list` / `events/poll` / `events/stream` 均可正常发现与订阅 `sofa.qc.verdict`。
4. **前端验收**：
   - `cd web && npm run build`（或现有 typecheck/test 命令）通过；`NodeInspectorDrawer.vue` 在 `qc_verdicts` 为空时不渲染额外占位，在有数据时清晰展示最新轮次结论与 issue 摘要。
5. **质量门禁**：
   - `go test -race -count=1 ./internal/worker/runner/... ./internal/mcpserver/... ./internal/server/... ./internal/cli/...`、`golangci-lint`、`CGO_ENABLED=0 go build ./...` 及 `go run ./scripts/check-go-quality.go` 全绿。
