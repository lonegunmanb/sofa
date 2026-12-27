# 阶段十七（Stage 17）开发总纲：`nib` 通用分布式长任务调度平台架构演进与独立拆仓就绪（`279a`–`298b`，共 49 片）

> **总体设计真源**：[nib-universal-platform-design.md](./nib-universal-platform-design.md)
> **面向下游开发与 QC Agent 的强制阅读说明（NON-NEGOTIABLE）**：
> - **核心目标**：将 `nib/` 彻底净化并升级为领域无关、可零代码修改独立拆仓（`github.com/lonegunmanb/nib`）的通用分布式长任务调度平台，同时支撑 **`sofa`**、**`r42`**、**`nerv`** 与 **Kubernetes 风格 `Job` / `Service` / `Deployment`** 四类异构工作负载：
>   - **Track A（`279a`–`285e`，16 片）**：`nib` 全面去领域化（剥离 `qc`/`arbitrator`/`gatekeeper`/`merge_actor`/`SofaTaskAdapter`/Sidecar），并引入通用流式旁路交互协议 `ExecutorPlugin.Interact`（v2 增量向下兼容 v1）。
>   - **Track B（`286a`–`288c`，8 片）**：Worker 宿主托管 Sandbox 原语 `RuntimeService`（7-RPC + UDS 桥接）、安全 `scratch_dir` 牢笼与 E-Stop 清理绑定、官方内置 `sandbox.container` 执行器（`oneshot` / `service`），以及 `sofa` 控制面/执行器全量切流。
>   - **Track C（`289a`–`293c`，13 片）**：通用任务编排原语（`RequeueOnWorkerLoss`、`ReportReadiness`、`StatusAnnotations`、`DependsOn`、`WAITING_DEPS`、`DependencyGateActor` + TLA+ 与 `POST /api/v1/tasks:batch`）、Namespace 多主体鉴权与全端点/WS/Workers 隔离、跨 Namespace 只读 HMAC Blob Grant，以及纯 Go 零 SQLite 可靠游标事件日志 `EventJournal`（JSON + SSE + `nib.v1`/`sofa.v1` 双 WS 协议头）。
>   - **Track D（`294a`–`298b`，12 片）**：轻量 `Run` 分组与混合拓扑 API（实线 `scheduling` 边 + 虚线 `logical` 边）、插件 `ExecutorSchema` 注册表（Handshake 自动发现 + `PUT /api/v1/schemas`）与 `nib.task.stage` 防幽灵只读聚合、完全独立于根仓库 `web/` 的领域无关 `nib` WebUI（`nib/web` + `nib/webui`），以及 7 组形式化规约迁入 `nib/contracts/*`、四类负载全栈 E2E、AST 领域残留零命中与独立 `module github.com/lonegunmanb/nib` 离线拆仓总门禁。
> - 在为任一切片执行 `/speckit-specify`、`/speckit-plan`、`/speckit-tasks` 或编写代码前，**必须逐字通读本总纲、[nib-universal-platform-design.md](./nib-universal-platform-design.md) 以及对应编号分片蓝图**。本目录全部 51 份文档（总体设计 + 总纲 + 49 片微蓝图）均经过独立审查并达成 `VERDICT: APPROVED`。

---

## 一、 十条 Coding Agent 实施铁律（违反任意一条立即拒绝合入）

1. **严格遵守 `.golangci.yml` 与 `hookspurity` 硬门禁**：所有新增或修改的生产 Go 函数必须满足 **`funlen <= 80`、`gocognit <= 30`**；`nib/actor/{task,registry}/domain` 等纯域包必须 100% 通过 `go run ./cmd/hookspurity ./internal/... ./nib/...`（禁止包级可变变量/包级 `regexp.MustCompile`/`time.Now()`/`sync`/`os`/`net`）。
2. **死守 `nib/` 物理拆仓依赖边界（`[NIB001]`–`[NIB003]`）与领域零残留**：`nib/...`（含 `_test.go`）严禁导入 `sofa/{internal,cmd,tools,pkg}` 或 HCL/cty/golden/go-git；禁止新增任何 `qc`/`arbitrator`/`duo_review`/`gatekeeper`/`merge_actor`/`trap_poll`/`SofaTaskAdapter` 标识符或未在 `298b` 冻结白名单内的 `sofa` 字面量；`nib/web/` 白名单严格为空（零 `sofa` 字面量、零根仓库 `web/` 依赖）。
3. **死守宿主托管 Sandbox 最小权限边界（Track B）**：插件容器生命周期由 Worker `TaskSandboxManager` 经 UDS `RuntimeService` 统一托管并与 `E-Stop` / `Cancel` 强绑定；严禁插件申请宿主根目录绑定挂载或绕过 `scratch_dir` 牢笼；受控 DinD Sidecar 仅在策略显式授权下由宿主托管启停。
4. **死守 `TaskActor` 形式化安全不变量与 `DepOnReady` 一次性锁存（Track C）**：`RequeueOnWorkerLoss == false` 仅在 `RUNNING`（`AttemptStarted == true`）后失联直落 `FAILED(WORKER_LOST)` 且保留 `ArtifactPinned = true`（`CLAIMING`/`LAUNCHING` 阶段仍允许换机重排）；`WAITING_DEPS` 保持零租约且在 E-Stop `Pause` 拒绝前绝不污染 `EstopGeneration`；下游经 `DepOnReady` 离开 `WAITING_DEPS` 后永不因上游变回 `NotReady` 回退。
5. **死守全端点 Fail-Closed Namespace 隔离与零存在性侧信道**：任何非通配主体在 `Tasks`/`Batch`/`Interact`/`Decisions`/`Runs`/`Events`/`Blobs`/`WSHub`/`Catalog` 均须于观察到权威归属后优先鉴权（跨 NS 冲突对非通配主体必返泛化 `403 FORBIDDEN_NAMESPACE` 绝不泄露外租户名称）；`GET /workers` 脱敏外租户租约/排队明细同时保持 `UsedMilliCPU`/`UsedMemoryBytes`/`PendingQueueDepth` 守恒；修改 Worker 污点与写入内置 `"nib"` Schema 仅限集群 `admin`（`IsAdmin() && IsWildcard()`）。
6. **死守零 SQLite 持久化与停机分层（`StopPublic` vs `Stop`）**：`EventJournalStore`、`RunStore` 与 `SchemaStore` 均仅提供纯 Go `Memory`/`File`/`Dapr` 三后端（零 CGo/SQLite）；`StopPublic(ctx)` 仅关闭 `sseDone` 退出公网 SSE 流，**绝不关闭持久化存储**；`Stop(ctx)` 在 `actorBus.Shutdown()` 之后（且置于 `if !notStarted` 之外）幂等关闭全部存储，杜绝 Windows 文件句柄泄漏。
7. **死守流式零默认超时、延迟发头与防幽灵聚合**：`Interact` 与 `GET /api/v1/events?follow=true` SSE 必须先完成鉴权、先 `Subscribe()`、先过首轮查询再写出 `200 OK` 头，发头后失败绝不调 `writeAPIError`；流式 HTTP 客户端强制 `Timeout: 0`；`TaskStageAggregator` 仅挂在只读 `EmitTaskEvent` 路径且于新 `(Generation, Attempt)` 到达时立刻清零旧阶段防幽灵残留（零 `TaskActor`/TLA+ 变动）。
8. **死守前端零 `v-html`、零明文 Secret/GrantToken 泄露与认证流安全**：`nib/web/` 严禁 `v-html`、严禁将 Bearer Token 存入 `localStorage` 或 URL 查询参数（仅 `sessionStorage['nib_api_token']`）；SSE 必须走 `fetch` + `ReadableStream`（附 `Authorization: Bearer`），WS 必须走 `nib.v1`/`nib.bearer.` 且每次重连动态读取最新 Token；`ArtifactRef.grant_token` 在 DOM 中严禁输出明文（仅显示布尔徽章），`StageDefinition.color` 仅允许 `#RGB`/`#RRGGBB`；`DECISION_ANSWERED` 态绝不受 `capabilities.pause === false` 隐藏 `Resume`。
9. **死守形式化产物零手改与状态空间红线**：严禁手改 `*.gen.go`、`*.pb.go`、`verification/tla/generated/*.{tla,cfg}` 与 `proofs.lock.json`；所有涉及 TLA+ 的切片（`282`、`289a`、`290a`、`290b`、`298a`）必须通过 `SOFA_TLC_MAX_HEAP=1536m SOFA_TLC_WORKERS=2 GOMEMLIMIT=3GiB bash scripts/verify-tla.sh --ci` 与配套 `//go:build formal` 负向反例测试。
10. **按片独立闭环交付（全部 `SWU <= 12`）**：每片精确落盘对应文件清单，严禁跨片夹带未评审重构；终验收 `298b` 必须跑通离线 `GOPROXY=off` 独立 `module github.com/lonegunmanb/nib` 拆仓烟测与全量门禁。

---

## 二、 Track A–D 宏观依赖拓扑图

```mermaid
flowchart TB
    subgraph TA["Track A: nib 去领域化与通用 Interact (279a–285e, 16片)"]
        A1["279a–280c\nnib/session 剥离\nArbitrator/Work/QC"]
        A2["281a–282\ncheckpoint/registry/brand\n& specgen 去 sofa"]
        A3["283a–284\nsandbox/runtime 通用化\n与 Gatekeeper 迁出"]
        A4["285a–285e\nnib/worker 去领域化\n& Interact v2 流式协议"]
        A2 --> A4
    end

    subgraph TB["Track B: 宿主托管 Sandbox 原语与内置执行器 (286a–288c, 8片)"]
        B1["286a–286d\nRuntimeService 7-RPC\nPolicy/Scratch 牢笼与托管"]
        B2["287\n官方内置 sandbox.container\noneshot/service 执行器"]
        B3["288a–288c\nsofa-executor/Runner/\nSessionLauncher 切流"]
        B1 --> B2
        B1 --> B3
    end

    subgraph TC["Track C: 通用编排、多租户隔离与可靠事件日志 (289a–293c, 13片)"]
        C1["289a–289b\nRequeueOnWorkerLoss\n& ReportReadiness"]
        C2["290a–290c\nWAITING_DEPS、DepGate\nTLA+ 与 :batch 批量提交"]
        C3["291a–291c\n多主体 Namespace 鉴权\nWorkers/WS/Events 隔离"]
        C4["292a–292b\n命名空间 Blob 键与\n跨 NS 只读 Grant"]
        C5["293a–293c\n零 SQLite EventJournal\nJSON/SSE/双 WS 与 Outbox"]
        C1 --> C2 --> C3 --> C4
        C3 --> C5
    end

    subgraph TD["Track D: Run 混合拓扑、Schema 目录、WebUI 与拆仓门禁 (294a–298b, 12片)"]
        D1["294a–294b\nRunStore 三后端与\n混合拓扑 /topology"]
        D2["295a–295d\nSchemaStore、/catalog、\nStageAggregator 与 Handshake"]
        D3["296a–296b\nnib/webui 挂载、nib/web 骨架\nRuns/Catalog/Workers 视图"]
        D4["297a–297b\nRunDetailView 混合 DAG\n& TaskInspectorDrawer"]
        D5["298a–298b\nnib/contracts 迁移、4类负载\nE2E 与独立拆仓总门禁"]
        D1 --> D2 --> D3 --> D4 --> D5
    end

    A3 --> B1
    A4 --> B1
    A4 --> B3
    A4 --> C1
    B2 --> C1
    C5 --> D1
    C4 --> D2
    A2 --> D5
    B3 --> D5
    C2 --> D5
```

---

## 三、 全量 49 切片 SWU 量化预算索引总表（`279a`–`298b`）

### Track A：`nib` 去领域化与通用 `Interact` 协议（`279a`–`285e`，16 片）

| 切片 | 蓝图文档 | C | B | L | S | G | SWU | 前置依赖 |
| :---: | :--- | :-: | :-: | :-: | :-: | :-: | :-: | :---: |
| **`279a`** | [279a-extract-arbitrator-and-generic-protocol-tools.md](./279a-extract-arbitrator-and-generic-protocol-tools.md) | 2 | 2 | 3 | 2 | 0 | **9** | 无 |
| **`279b`** | [279b-extract-work-runner-and-work-protocol-from-nib-session.md](./279b-extract-work-runner-and-work-protocol-from-nib-session.md) | 3 | 2 | 3 | 2 | 0 | **10** | `279a` |
| **`280a`** | [280a-extract-qc-negotiation-handoff-policies-from-nib-session.md](./280a-extract-qc-negotiation-handoff-policies-from-nib-session.md) | 3 | 2 | 3 | 2 | 0 | **10** | `279b` |
| **`280b`** | [280b-extract-path-scope-previous-epoch-and-read-budget.md](./280b-extract-path-scope-previous-epoch-and-read-budget.md) | 3 | 2 | 3 | 2 | 0 | **10** | `280a` |
| **`280c`** | [280c-extract-protocol-tool-names-and-zero-hit-nib-session.md](./280c-extract-protocol-tool-names-and-zero-hit-nib-session.md) | 2 | 2 | 3 | 2 | 0 | **9** | `280b` |
| **`281a`** | [281a-purge-git-and-qc-from-nib-checkpoint.md](./281a-purge-git-and-qc-from-nib-checkpoint.md) | 2 | 2 | 1 | 1 | 0 | **6** | 无 |
| **`281b`** | [281b-purge-sofa-from-registry-brand-client-and-blobs.md](./281b-purge-sofa-from-registry-brand-client-and-blobs.md) | 3 | 2 | 3 | 2 | 0 | **10** | 无 |
| **`282`** | [282-generalize-specgen-compose-off-merge-actor.md](./282-generalize-specgen-compose-off-merge-actor.md) | 3 | 1 | 3 | 2 | 2 | **11** | 无 |
| **`283a`** | [283a-neutralize-sandbox-container-root-and-sidecar-tls.md](./283a-neutralize-sandbox-container-root-and-sidecar-tls.md) | 3 | 2 | 3 | 2 | 0 | **10** | 无 |
| **`283b`** | [283b-generalize-managed-container-spec-and-roles.md](./283b-generalize-managed-container-spec-and-roles.md) | 2 | 2 | 3 | 2 | 0 | **9** | `283a` |
| **`284`** | [284-generalize-sandbox-exec-and-extract-gatekeeper.md](./284-generalize-sandbox-exec-and-extract-gatekeeper.md) | 3 | 3 | 3 | 2 | 0 | **11** | `283b` |
| **`285a`** | [285a-purge-sofa-adapter-and-gatekeeper-marker-from-nib-worker.md](./285a-purge-sofa-adapter-and-gatekeeper-marker-from-nib-worker.md) | 3 | 2 | 3 | 2 | 0 | **10** | `281a`, `281b` |
| **`285b`** | [285b-executor-interact-proto-and-worker-endpoint.md](./285b-executor-interact-proto-and-worker-endpoint.md) | 3 | 2 | 1 | 2 | 2 | **10** | `285a` |
| **`285c`** | [285c-nib-server-and-client-streaming-interact-api.md](./285c-nib-server-and-client-streaming-interact-api.md) | 3 | 2 | 1 | 2 | 0 | **8** | `285b` |
| **`285d`** | [285d-sofa-sidecar-migration-and-interact-bridge.md](./285d-sofa-sidecar-migration-and-interact-bridge.md) | 3 | 2 | 3 | 3 | 0 | **11** | `285c` |
| **`285e`** | [285e-purge-register-session-and-worker-sidecar.md](./285e-purge-register-session-and-worker-sidecar.md) | 2 | 3 | 3 | 1 | 2 | **11** | `285d` |

### Track B：宿主托管 Sandbox 原语与内置 `sandbox.container` 执行器（`286a`–`288c`，8 片）

| 切片 | 蓝图文档 | C | B | L | S | G | SWU | 前置依赖 |
| :---: | :--- | :-: | :-: | :-: | :-: | :-: | :-: | :---: |
| **`286a`** | [286a-sandbox-manager-spi-and-runtime-rpcs.md](./286a-sandbox-manager-spi-and-runtime-rpcs.md) | 2 | 2 | 1 | 2 | 2 | **9** | `285e` |
| **`286b`** | [286b-sandbox-runtime-generic-container-and-dind.md](./286b-sandbox-runtime-generic-container-and-dind.md) | 3 | 1 | 3 | 2 | 0 | **9** | `283a`, `283b`, `286a` |
| **`286c`** | [286c-worker-sandbox-policy-and-scratch-jail.md](./286c-worker-sandbox-policy-and-scratch-jail.md) | 3 | 1 | 1 | 2 | 0 | **7** | `286a`, `286b` |
| **`286d`** | [286d-task-sandbox-manager-and-worker-wiring.md](./286d-task-sandbox-manager-and-worker-wiring.md) | 3 | 2 | 3 | 3 | 0 | **11** | `286a`, `286b`, `286c` |
| **`287`** | [287-builtin-sandbox-container-executor.md](./287-builtin-sandbox-container-executor.md) | 3 | 2 | 1 | 3 | 0 | **9** | `286a`, `286c`, `286d` |
| **`288a`** | [288a-sofa-executor-v2-interact-and-canonical-proto.md](./288a-sofa-executor-v2-interact-and-canonical-proto.md) | 3 | 2 | 1 | 2 | 2 | **10** | `285e`, `286a` |
| **`288b`** | [288b-sofa-runner-host-sandbox-cutover.md](./288b-sofa-runner-host-sandbox-cutover.md) | 4 | 2 | 3 | 3 | 0 | **12** | `283b`, `284`, `286d`, `288a` |
| **`288c`** | [288c-sofa-session-launcher-host-sandbox-cutover.md](./288c-sofa-session-launcher-host-sandbox-cutover.md) | 3 | 2 | 3 | 3 | 0 | **11** | `285d`, `286d`, `288a`, `288b` |

### Track C：通用任务原语、多租户隔离与可靠事件日志（`289a`–`293c`，13 片）

| 切片 | 蓝图文档 | C | B | L | S | G | SWU | 前置依赖 |
| :---: | :--- | :-: | :-: | :-: | :-: | :-: | :-: | :---: |
| **`289a`** | [289a-task-actor-readiness-and-worker-loss-tla.md](./289a-task-actor-readiness-and-worker-loss-tla.md) | 3 | 2 | 3 | 2 | 2 | **12** | `285e` |
| **`289b`** | [289b-worker-status-report-and-last-attempt-reason.md](./289b-worker-status-report-and-last-attempt-reason.md) | 2 | 2 | 3 | 2 | 2 | **11** | `287`, `288a`, `289a` |
| **`290a`** | [290a-task-actor-waiting-deps-tla.md](./290a-task-actor-waiting-deps-tla.md) | 2 | 2 | 3 | 2 | 2 | **11** | `289a` |
| **`290b`** | [290b-dependency-gate-actor-and-tla.md](./290b-dependency-gate-actor-and-tla.md) | 3 | 1 | 1 | 3 | 2 | **10** | `290a` |
| **`290c`** | [290c-batch-submit-api-and-depgate-wiring.md](./290c-batch-submit-api-and-depgate-wiring.md) | 3 | 2 | 3 | 2 | 0 | **10** | `290a`, `290b` |
| **`291a`** | [291a-multi-principal-auth-and-endpoint-isolation.md](./291a-multi-principal-auth-and-endpoint-isolation.md) | 3 | 2 | 3 | 2 | 0 | **10** | `281b`, `285c`, `290c` |
| **`291b`** | [291b-workers-ws-and-task-events-isolation.md](./291b-workers-ws-and-task-events-isolation.md) | 3 | 2 | 3 | 2 | 0 | **10** | `290c`, `291a` |
| **`291c`** | [291c-worker-host-helper-scope-and-secret-policy-cli.md](./291c-worker-host-helper-scope-and-secret-policy-cli.md) | 2 | 2 | 3 | 1 | 0 | **8** | `281b` |
| **`292a`** | [292a-namespace-blob-keys-and-grant-api.md](./292a-namespace-blob-keys-and-grant-api.md) | 3 | 2 | 3 | 2 | 0 | **10** | `291a` |
| **`292b`** | [292b-worker-cross-ns-artifact-fetch.md](./292b-worker-cross-ns-artifact-fetch.md) | 2 | 2 | 3 | 2 | 0 | **9** | `292a` |
| **`293a`** | [293a-event-journal-store-backends.md](./293a-event-journal-store-backends.md) | 3 | 1 | 0 | 3 | 0 | **7** | `291a`, `291b` |
| **`293b`** | [293b-events-http-sse-dual-ws-and-client.md](./293b-events-http-sse-dual-ws-and-client.md) | 3 | 2 | 3 | 2 | 0 | **10** | `285c`, `291a`, `291b`, `293a` |
| **`293c`** | [293c-task-and-registry-event-journal-ingestion.md](./293c-task-and-registry-event-journal-ingestion.md) | 2 | 2 | 3 | 2 | 0 | **9** | `281b`, `289a`, `290c`, `291b`, `293a`, `293b` |

### Track D：轻量 `Run` 分组、插件 Schema 注册表、通用 WebUI 与拆仓门禁（`294a`–`298b`，12 片）

| 切片 | 蓝图文档 | C | B | L | S | G | SWU | 前置依赖 |
| :---: | :--- | :-: | :-: | :-: | :-: | :-: | :-: | :---: |
| **`294a`** | [294a-task-run-ref-and-run-store.md](./294a-task-run-ref-and-run-store.md) | 3 | 1 | 1 | 2 | 0 | **7** | `290a`, `293a` |
| **`294b`** | [294b-runs-api-hybrid-topology-and-client.md](./294b-runs-api-hybrid-topology-and-client.md) | 3 | 2 | 3 | 2 | 0 | **10** | `290c`, `291a`, `293b`, `294a` |
| **`295a`** | [295a-schema-dtos-and-schema-store.md](./295a-schema-dtos-and-schema-store.md) | 3 | 1 | 0 | 2 | 0 | **6** | `293a`, `294a` |
| **`295b`** | [295b-schema-catalog-rest-client-and-cli.md](./295b-schema-catalog-rest-client-and-cli.md) | 3 | 2 | 1 | 2 | 0 | **8** | `291a`, `291b`, `294b`, `295a` |
| **`295c`** | [295c-task-stage-read-aggregator.md](./295c-task-stage-read-aggregator.md) | 2 | 1 | 1 | 2 | 0 | **6** | `294b`, `295a` |
| **`295d`** | [295d-handshake-schema-discovery-and-worker-sync.md](./295d-handshake-schema-discovery-and-worker-sync.md) | 3 | 2 | 3 | 1 | 2 | **11** | `287`, `289b`, `292b`, `295b` |
| **`296a`** | [296a-nib-webui-embed-mount-and-spa-scaffold.md](./296a-nib-webui-embed-mount-and-spa-scaffold.md) | 4 | 2 | 1 | 3 | 0 | **10** | `285c`, `289a`, `290a`, `291a`, `291b`, `293b`, `294b`, `295b`, `295c` |
| **`296b`** | [296b-nib-webui-runs-catalog-and-workers-views.md](./296b-nib-webui-runs-catalog-and-workers-views.md) | 4 | 1 | 0 | 3 | 0 | **8** | `281b`, `291b`, `294b`, `295a`, `295b`, `296a` |
| **`297a`** | [297a-nib-webui-run-detail-and-dag-canvas.md](./297a-nib-webui-run-detail-and-dag-canvas.md) | 3 | 1 | 0 | 3 | 0 | **7** | `294a`, `294b`, `295a`, `295b`, `295c`, `296a`, `296b` |
| **`297b`** | [297b-nib-webui-task-inspector-drawer.md](./297b-nib-webui-task-inspector-drawer.md) | 5 | 1 | 0 | 3 | 0 | **9** | `285c`, `289a`, `291b`, `294b`, `295a`, `295c`, `296a`, `296b`, `297a` |
| **`298a`** | [298a-migrate-nib-formal-contracts-to-nib-dir.md](./298a-migrate-nib-formal-contracts-to-nib-dir.md) | 2 | 1 | 3 | 1 | 2 | **9** | `282`, `289a`, `290a`, `290b` |
| **`298b`** | [298b-stage17-four-workload-e2e-and-standalone-extraction-gate.md](./298b-stage17-four-workload-e2e-and-standalone-extraction-gate.md) | 3 | 2 | 0 | 3 | 2 | **10** | `280c`, `287`, `288c`, `290c`, `291b`, `291c`, `292b`, `293c`, `294b`, `295d`, `296a`, `296b`, `297a`, `297b`, `298a` |

---

## 四、 Stage 17 阶段总验收清单（全部通过即达独立拆仓就绪态）

1. **四类负载全栈闭环（`298b`）**：`sofa` 风格长周期 Agent（含流式 `Interact`、Checkpoint/Pause/Resume、Decision 与 `nib.task.stage`）、Kubernetes 风格 `Job`（`sandbox.container` `oneshot` + 跨 NS 只读 Blob Grant）、Kubernetes 风格 `Service`（`sandbox.container` `service` + `:batch` `DependsOn` + `DepOnReady` 一次性锁存 + 下游失败传播 + 混合实/虚边拓扑），以及 `nerv` 风格不可重放反射任务（`RequeueOnWorkerLoss=false` → `FAILED(WORKER_LOST)` 零重放）在零 Docker 进程内 `-race` E2E 下全部通过；
2. **多租户与事件日志零旁路**：全端点、`WSHub`（`nib.v1`/`sofa.v1`）、`Workers` 脱敏守恒、`Catalog`（租户 + 内置 `"nib"`）、`EventJournal`（JSON + SSE + `Last-Event-ID` + `gap: true`）均验证零跨 Namespace 信息泄露与零 `readonly` 越权；
3. **领域无关 WebUI 独立自包含**：`nib/web`（`typecheck` + `vitest` + `build`）与 `nib/webui`（嵌入 + CSP/安全头 + raw/clean 保留路径 404）均零依赖根仓库 `web/` 且零 `sofa` 字面量；
4. **形式化与边界门禁全绿**：7 组 `nib` 形式化规约全部归位 `nib/contracts/*`；`nibboundary`、`hookspurity`、`tests/arch`（含 AST 领域残留扫描与依赖快照）、`scripts/verify-tla.sh --ci`（或 `./scripts/verify-tla.ps1`）与 `scripts/check-go-quality.go` 全绿；
5. **独立拆仓离线验证全绿**：`go run ./scripts/verify-nib-standalone.go` 在临时目录以 `module github.com/lonegunmanb/nib`（`GOPROXY=off`）零代码修改通过 `go list -deps` 零 HCL/Git/sofa 校验、全包 `go test -race ./...`（含 `sdk/go`）与独立前端构建嵌入校验。
