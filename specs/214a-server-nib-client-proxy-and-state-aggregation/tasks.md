# Tasks: 214a — `internal/server` `nib/client` 代理与状态聚合

## Phase 1 — Spec & Characterization
- [x] T001 写出 `internal/server/nib_proxy_test.go` 失败测试：Workers 列表/taints、Decisions 列表/回答、Task 状态均经 `nib/client` HTTP 转发。
- [x] T002 写出 REST 端点兼容测试：无本地 `ProcessRegistryActor` 时 Workers/Decisions/Task 查询仍工作且 JSON 契约不变。

## Phase 2 — Proxy Implementation
- [x] T003 新建 `internal/server/nib_proxy.go`：实现 Workers（List/Taints/Drain 投影）、Decisions（List/Answer/Create）、Task（Get）代理与错误映射。
- [x] T004 在 `internal/server/server.go` 注入 `nib/client` 依赖并初始化代理。
- [x] T005 更新 `internal/server/state_cache.go`，统一状态缓存读取/失效路径与 `nib/client` Task 状态聚合。

## Phase 3 — Handler Cutover
- [x] T006 将 `internal/server/workers_handlers.go` 的 Workers 列表与 Taints PUT/PATCH 切至 `nib_proxy.go`。
- [x] T007 将 `internal/server/handlers.go` 的 Decisions 列表/回答切至 `nib_proxy.go`，保留 blast-radius/priority 富化与响应形状。

## Phase 4 — Verification
- [x] T008 运行 `go test ./internal/server/...` 并通过。
- [x] T009 运行 `go run ./scripts/check-go-quality.go` 并通过（funlen/gocognit/nibboundary/go test）。
- [x] T010 更新所有任务为 `[x]` 并写入 `/.sofa/artifacts/summary.md`。

## Phase 5 — QC Rework (214a blockers)
- [x] T011 将 `TaskStateCache`/`nibProxy.getTask` 接入 `GET /api/v1/runs/{run_id}` 与 `GET /api/v1/runs/{run_id}/nodes/{node_id}` 状态投影：聚合任务 `Status`/`ControlVersion`/`Reason`，404 保留 RunActor 投影，非 404 nib 错误按 REST 映射透传，并在 nib Decision 回答后失效任务缓存。
- [x] T012 配置 `NibClient` 时彻底移除 Decisions 列表/回答/owner-lookup/card-lookup 的旧后端回退：列表与 run 枚举仅走 nib/client，回答 404 原样返回，后端读取仅限 `GetRunState`/`GetNodeState` 的拓扑与展示富化（后续 T023 仅追加 scoped RunActor trap 元数据读取）。
- [x] T013 为 Task 状态聚合/缓存失效/错误传播与 Decisions 无旧后端回退补充端点级回归测试，并重新通过 `go test ./internal/server/... -count=1`、`golangci-lint run ./internal/server/...` 与 `go run ./scripts/check-go-quality.go`。

## Phase 6 — QC Round 2 Rework
- [x] T014 QC-003：回答前按 `run_id`/`node_addr` 解析并校验 nib Decision 归属；缺失或归属不匹配返回 404 且绝不调用 nib answer 端点或创建记录。
- [x] T015 QC-004：Decision 列表、run 枚举、按 ID 查找、节点卡片与 Trap 投影统一限定 `OwnerNamespace=sofa` 与 `OwnerKind=sofa.node`，过滤其他应用卡片。
- [x] T016 QC-005：nib 回答写入前执行既有 REST 答案校验（简单卡片需 selection/text，结构化卡片逐题校验选项与必答），非法输入返回 400 且不消耗待决卡片。
- [x] T017 QC-006：任务关联 Decision 回答返回 `node.SubmitDecisionResp` 合同（`accepted`、`card`、`epoch`、`status`、`auto_resumed`），保留结构化 `answers` 并优先采用已知卡片 `kind`。
- [x] T018 QC-007：配置 `NibClient` 时节点详情 Decision 成员完全来自 nib/client（含 Task 卡片与 Run-bound Trap），旧 `GetNodeState.DecisionCards` 仅作展示元数据富化。
- [x] T019 QC-008：无 run 过滤的 nib Decision 列表应用既有可见性规则：隐藏 `DELETED` Run，并在 `PENDING` 查询中排除不能持有待决卡片的终态 Run。
- [x] T020 QC-009（人工授权范围）：最小扩展 `nib/client` 与 `nib/server` 只读 Workers wire projection（`active_leases`、`pending_claims`、`active_drain`、`reserved_for_drain`、`used_milli_cpu`、`used_memory_bytes`），并在 `internal/server` 映射中保留设备租约归属与 Drain 目标语义。
- [x] T021 使用真实 `nib/server.PublicHandler` 为 QC-003..QC-009 增加回归测试；运行 `go test ./nib/client/... ./nib/server/... ./internal/server/... -count=1`、`go run ./cmd/nibboundary ./nib/...` 与 `go run ./scripts/check-go-quality.go` 全部通过，并更新两份 `summary.md`。

## Phase 7 — QC Round 3 Rework
- [x] T022 QC-010：`GET /api/v1/runs/{run_id}` 与 `GET /api/v1/runs/{run_id}/nodes/{node_id}` 在 `fresh=true` 或 `Cache-Control: no-cache` 时同时失效关联的 `TaskStateCache` 条目后再做任务状态聚合，并用真实 nib HTTP 回归测试覆盖两种 freshness 指令与节点读取。
- [x] T023 QC-011：当 `GetRunState.TrapDecisions` 与 `GetNodeState.DecisionCards` 均不包含 taskless human trap 卡片时，从既有 scoped RunActor `ListDecisions` 元数据投影补全选项、feedback 要求、commit 与 review 上下文；nib/client 仍是卡片存在性、状态与写入的唯一权威。
- [x] T024 QC-012：在调用 nib `AnswerDecision` 前强制执行既有顶层 `answer_text` 字节上限、trap `require_feedback` 与已声明选项校验、arbitration 选项/上下文及 `clarify_and_rework` 反馈校验；非法输入返回 400 且待决卡片保持 `PENDING`。
- [x] T025 QC-013：run-owned trap 成功回答返回既有 `run.SubmitTrapDecisionResp` 字段（`trap_answer`、`run_status`、`accepted`、`card`），保留两步恢复语义并通过真实 nib HTTP 验证 JSON 响应。
- [x] T026 QC-014：Decision 详情与共享 widget lookup 透传 `node` 作用域、解析节点别名，并对缺失 run 或缺失/不匹配节点返回 404，不回退旧 Decision 成员来源。
- [x] T027 QC-015：对 `DELETING`/`DELETED` run 的 run-owned trap 回答在 nib 写入前返回 409 conflict，`NotFound` run 返回 404，且回归测试确认卡片保持 `PENDING`、未调用 nib answer 端点。
- [x] T028 为 QC-010..QC-015 增加真实 nib HTTP 回归测试；运行 `go test ./internal/server/... ./nib/... -count=1`、`go run ./cmd/nibboundary ./nib/...` 与 `go run ./scripts/check-go-quality.go` 全部通过，并更新两份 `summary.md`。

## Phase 8 — QC Round 4 Rework
- [x] T029 QC-016：arbitration 回答在调用 nib 写入前校验 `adopt_expert1`/`adopt_expert2` 对应 expert opinion 存在，并通过既有 `ValidateApproveE2Fingerprint` 校验 `approve_e2` 的 `checkpoint_seq`、`final_sha` 与 artifacts 指纹；非法回答返回 400 且卡片保持 `PENDING`。
- [x] T030 QC-017：决策写入路径严格读取 scoped RunActor trap 元数据；`ListDecisions` 读取失败时在写入前返回错误（500）且卡片保持 `PENDING`，只读展示路径继续容忍富化失败。
- [x] T031 QC-018：配置后端且 `GetRunState` 明确返回 `run.ErrRunNotFound` 时，task-linked 与 trap 决策回答均在 nib 写入前返回 404，不消耗待决卡片。
- [x] T032 QC-019：nib 卡片状态非 `PENDING` 时沿用 sofa REST conflict 语义返回 409，不把重复回答再次转发给 nib `AnswerDecision`，同时不改变 nib 自身幂等行为。
- [x] T033 QC-020：HTTP 回答省略 `run_id` 但提供节点别名时，不再按原始字符串提前拒绝；在解析 run 后通过同一 canonical run-state 校验节点作用域，匹配别名成功，不匹配节点仍返回 404 且卡片保持 `PENDING`。
- [x] T034 QC-021：修正两份 `summary.md` 对后端读取范围的描述（补充 scoped `ListDecisions` trap 元数据读取），并区分使用 `startNibTestHTTP` stub 的 freshness 测试与使用真实 `nib/server.PublicHandler` 的回归测试。
- [x] T035 为 QC-016..QC-020 增加真实 nib HTTP 回归测试；运行 `go test ./internal/server/... ./nib/... -count=1`、`go run ./cmd/nibboundary ./nib/...` 与 `go run ./scripts/check-go-quality.go` 全部通过，并更新两份 `summary.md`。
