# 阶段十三（Stage 13）开发总纲：`nib` 独立 Worker 调度器改造与解耦专项规划

> **面向下游开发与 QC Agent 的强制阅读说明（NON-NEGOTIABLE）**：
> - 阶段十三基于 `main` `4737adb`（全仓已启用 `.golangci.yml` 质量硬门禁 `funlen <= 80`、`gocognit <= 30`、`errorlint`/`nilerr`/`noctx`/`bodyclose`/`durationcheck`/`nolintlint`），按 **阶段 A → 阶段 H** 八个里程碑递进，将 `nib` 重构收敛为**零 DAG、零 HCL、零 Git 依赖的独立分布式工作面与 Worker 调度服务（`nib server` + `nib worker` + `nib/client`）**。
> - **仓库拓扑原则**：`nib/` 继续保留在 `sofa` 仓库内（`github.com/lonegunmanb/sofa/nib/...`），不做物理拆仓；`r42` 直接通过 Go Module 引用 `github.com/lonegunmanb/sofa/nib/...` 共享同一套 `nib` Worker 集群，依靠 `[NIB001]` 与 `[NIB002]` 静态门禁维持 100% 逻辑隔离。
> - **十二条 Coding Agent 实施铁律（违反任意一条即拒绝合入）**：
>   1. **严格遵守 `.golangci.yml` 新门禁**：在净空后的 `nib/` 新建模块时，所有生产函数必须满足 `funlen <= 80`、`gocognit <= 30`，严禁滥用无充分理由的 `//nolint` 绕过门禁。
>   2. **一题一微切片，纯搬迁与改行为严格物理分离**：阶段 C 包回迁切片只允许移动目录、修正 `import` 与放置 `type` 别名，严禁在搬迁切片里顺手修改调度算法或状态机逻辑。
>   3. **禁止在阶段 A 抢跑未实现功能**：阶段 A 混沌套件对尚待阶段 D / F 实现的新协议用例必须显式标记为 `Pending`（独立子测试登记），严禁在阶段 A 提前硬塞阶段 D 代码。
>   4. **零生产代码测试后门**：严禁在 `nib/` 或 `internal/` 生产代码中添加 `FAKE_GPU` 等测试分支；无卡 GPU 测试一律通过容器只读挂载 `/usr/local/bin/nvidia-smi` 桩脚本驱动真实探测代码。
>   5. **死守 `ClosedClaims` 三路径一致关闭与 `ClaimDeadline` 仅校验首次接纳**：正常释放、排队取消、未达关闭必须统一写 `ClosedClaims`；`ClaimDeadline` 严禁误杀已在 `PendingQueue` 合法排队的请求。
>   6. **死守 `AckTaskTerminal` 先挂自有 Pin、先落盘终态、最后发 ACK 时序**：严禁随 `SubmitDeadline` 到期删除未确认的 `TerminalReceipt`；7 天超期未确认通过上层原始 `IssuedAt` 判定 `RESULT_UNKNOWN`，严禁自动重跑。
>   7. **死守写前预挂持久 Reminder 与 Turn 锁内串行注销**：`RegisterReminder` 失败严禁提交新状态；`UnregisterReminder` 必须且只能在确认队列为空的同一个 Actor Turn 锁临界区内同步执行，严禁后台异步 goroutine 注销。
>   8. **死守 `DECISION_ANSWERED` 双键恢复栅栏**：人类回答后严禁自动入队；`ResumeTask` 必须同时核验 `ControlVersion` 严格递增且 `DecisionID` 精确匹配。
>   9. **死守 `SupportedExecutors` 真实握手与 `SecretRefs` 零明文落盘**：执行器列表必须源自真实注册或子进程握手成功；`TaskSpec` 严禁存明文密钥。
>   10. **死守 `sofa server --dev` 单命令零配置且不绕过 `nib/client`**：内嵌模式与外置模式必须 100% 走同一套 `nib/client` 协议栈。
>   11. **纯函数门禁与形式化锁强同步**：领域状态转移纯函数必过 `go run ./cmd/hookspurity ./nib/...`；每次修改 `contracts/actors/*.go` 必跑 `sofa-spec-gen` 与 `scripts/verify-tla.sh`，严禁手改 `gen/` 目录。
>   12. **纯资源调度解耦容量乘法**：阶段 F 落地 `DefaultSafetyMaxLeases = 256` 时，必须同步落地 `DefaultFallbackCapacityUnits = 10` 与 `50m / 64 MiB` 最小计费地板，严禁将上限粗暴设为 `math.MaxInt32`。
> - 在为任一切片执行 `/speckit-specify`、`/speckit-plan`、`/speckit-tasks` 或编写任何代码之前，必须逐字通读本总纲、设计真源 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md) 以及对应编号的保姆级分片蓝图（`193`–`218`）。
> - **单切片严格按序交付**：按拓扑依赖逐片实现，每完成一片立即运行 `go run scripts/check-go-quality.go` 及本片验收门禁，独立 `git commit` & `git push`。

---

## 保姆级微切片开发顺序与索引（`193`–`218`，含 `213a`–`216b` 细化拆分，共 33 个独立闭环切片）

### 阶段 A：现有系统测试、依赖图盘点与混沌脚手架基线（`193`–`195`）

| 切片编号 | 蓝图文档 | 核心交付范围（严格单领域闭环） | 前置依赖 |
| :---: | :--- | :--- | :---: |
| **`193`** | [193-dependency-graph-snapshot-and-fast-clock-env.md](./193-dependency-graph-snapshot-and-fast-clock-env.md) | 固化 `go list` 真实包依赖快照测试；在 `nib/actor/registry` 与 `nib/actorrt` 暴露有界快钟环境变量（不改生产默认常量） | 无 |
| **`194`** | [194-chaos-multi-subnet-dapr-toxiproxy-versitygw-harness.md](./194-chaos-multi-subnet-dapr-toxiproxy-versitygw-harness.md) | 新建 `tests/chaos/composeutil` 与多独立子网（`cp_net`/`w1_net`/`w2_net`）编排清单：外部 `daprd` + `toxiproxy` + `versitygw`（`toxi_vgw`）+ 只读 `nvidia-smi` 桩脚本，跑通断网五项自检 | `193` |
| **`195`** | [195-chaos-baseline-regression-and-pending-matrix.md](./195-chaos-baseline-regression-and-pending-matrix.md) | 落地全套混沌场景脚本，记录 `4737adb` 现状：已通过基线锁为防回归硬门禁，依赖新协议场景显式登记为 `Pending` 待转绿清单 | `194` |

### 阶段 B：纯类型提取与形式化工具链（`specgen`）改造（`196`–`198`）

| 切片编号 | 蓝图文档 | 核心交付范围（严格单领域闭环） | 前置依赖 |
| :---: | :--- | :--- | :---: |
| **`196`** | [196-extract-zero-dep-nib-model.md](./196-extract-zero-dep-nib-model.md) | 新建零依赖 `nib/model`（`OwnerRef`/`TaskSpec`/`SecretRef`/`ResourceRequest`/`AllocatedDevice`/`RetryPolicy`/`Taint` 校验与 `Issue`），原路径留 `type` 别名过渡 | `193` |
| **`197`** | [197-migrate-registry-and-sandbox-to-nib-model-allocated-device.md](./197-migrate-registry-and-sandbox-to-nib-model-allocated-device.md) | 切换 `nib/actor/registry`、`nib/actor/gen/registry`（更新 `contracts/actors/registry_spec.go` 并重新生成）与 `nib/sandbox/runtime` 改引 `nib/model.AllocatedDevice` | `196` |
| **`198`** | [198-specgen-generic-compose-generator.md](./198-specgen-generic-compose-generator.md) | 升级 `nib/specgen/gen_compose.go` 与模板引擎，解除 `MergeActor` 硬编码，支持生成 `TaskRegistryCluster` 与带逻辑时间的 `ControllerTask` 两类新组合模型 | `197` |

### 阶段 C：业务与旧执行栈反向剥离，启用 `[NIB002]`（`199`–`201`）

| 切片编号 | 蓝图文档 | 核心交付范围（严格单领域闭环） | 前置依赖 |
| :---: | :--- | :--- | :---: |
| **`199`** | [199-strip-cty-hcl-golden-from-mixed-nib-runtime-packages.md](./199-strip-cty-hcl-golden-from-mixed-nib-runtime-packages.md) | 按 2.3 节逐行剥离 `nib/artifact`、`nib/harness/lock.go`、`nib/harness/runtime/client.go`、`nib/tool/runtime/executor.go` 与 `nib/spec/taints.go` 中的 `cty`/`hcl`/`golden` 至 `sofa/internal/` | `196` |
| **`200`** | [200-relocate-sofa-domain-and-legacy-execution-stack-to-internal.md](./200-relocate-sofa-domain-and-legacy-execution-stack-to-internal.md) | 按 2.2 节无死锁拓扑将旧 `NodeActor`/Daemon/Executor 迁回 `sofa/internal/legacy/...`，将 HCL/DAG/Git/MCP/旧路由整体迁回 `sofa/internal/` | `197`, `199` |
| **`201`** | [201-enable-nib002-hcl-dag-agnostic-linter-gate.md](./201-enable-nib002-hcl-dag-agnostic-linter-gate.md) | 升级 `tools/linters/nibboundary/analyzer.go` 启用 `[NIB002]`（拦截 `golden`/`hcl`/`go-cty`），达成 `nib/` 100% 零 HCL/零 DAG/零 Git | `200` |

### 阶段 D：`TaskActor` 与 `Registry` 协议加固及分层形式化验证（`202`–`204`）

| 切片编号 | 蓝图文档 | 核心交付范围（严格单领域闭环） | 前置依赖 |
| :---: | :--- | :--- | :---: |
| **`202`** | [202-registry-supported-executors-closed-claims-and-claim-gc.md](./202-registry-supported-executors-closed-claims-and-claim-gc.md) | 升级 `nib/actor/registry`：一等字段 `SupportedExecutors` + `UnsupportedExecutor` 计数、三路径一致 `ClosedClaims` + 首次接纳校验 `ClaimDeadline` 有界回收、`ClaimLifecycleGC` 验证 | `198`, `201` |
| **`203`** | [203-model-driven-nib-task-actor-and-ack-terminal-protocol.md](./203-model-driven-nib-task-actor-and-ack-terminal-protocol.md) | 新建符合 `funlen <= 80` 的 `nib/actor/task` 纯域与 `contracts/actors/task_spec.go`（四元组、`AckTaskTerminal`/`TerminalReceipt`/`ArtifactPin`、写前预挂 Reminder、双键 `DECISION_ANSWERED`），生成 `nib/actor/gen/task` | `202` |
| **`204`** | [204-formal-compose-verification-task-registry-and-controller-task.md](./204-formal-compose-verification-task-registry-and-controller-task.md) | 编写 `task_registry_compose.go`（无时钟四性质）与 `controller_task_compose.go`（16 动作），完成 TLC 穷举验证并锁入 `proofs.lock.json` | `203` |

### 阶段 E：独立 `nib` 最小工作面服务 — 首个核心里程碑（`205`–`206`）

| 切片编号 | 蓝图文档 | 核心交付范围（严格单领域闭环） | 前置依赖 |
| :---: | :--- | :--- | :---: |
| **`205`** | [205-standalone-nib-worker-server-client-and-cli.md](./205-standalone-nib-worker-server-client-and-cli.md) | 在净空后的 `nib/worker/` 新建轻量通用 `TaskWorker` + `TaskExecutor` + `BuiltinExecutor`，补齐 `nib/server` 纯工作面路由、`nib/client` SDK 与独立 `cmd/nib`（`server`/`worker`） | `204` |
| **`206`** | [206-standalone-nib-three-process-checkpoint-failover-milestone.md](./206-standalone-nib-three-process-checkpoint-failover-milestone.md) | **首个核心里程碑**：编写零 HCL/零 Git/零 LLM 的 `nib/examples/checkpoint_failover` 客户端与自动化测试，不启动 `sofa server` 跑通三进程 9 步故障接管与重启查询全流程 | `205` |

### 阶段 F：异构插件（`ProcessExecutor`）、Outbox/决策、纯资源调度与 UDS 网关（`207`–`211`）

| 切片编号 | 蓝图文档 | 核心交付范围（严格单领域闭环） | 前置依赖 |
| :---: | :--- | :--- | :---: |
| **`207`** | [207-cluster-outbox-decision-center-artifact-pin-and-cli-wait.md](./207-cluster-outbox-decision-center-artifact-pin-and-cli-wait.md) | 集群态 Redis Streams `pubsub.redis` + 写前预挂 Reminder Outbox/幂等 Inbox、无空 Task 通用 Decision Center、`ArtifactPin` 完整生命周期与服务端确认式 CLI wait | `206` |
| **`208`** | [208-secret-refs-in-memory-resolution-and-sliding-window-redaction.md](./208-secret-refs-in-memory-resolution-and-sliding-window-redaction.md) | 落地 `SecretRefs` 内存解析（受 `OwnerRef` 与 `Scope` 限制）与 8 KiB 跨分片滑动窗口脱敏集成，零落盘/零入事件/零入容器环境 | `206` |
| **`209`** | [209-process-executor-uds-grpc-spi-and-sofa-executor-skeleton.md](./209-process-executor-uds-grpc-spi-and-sofa-executor-skeleton.md) | 定义本机 UDS + gRPC 执行器插件协议（`pkg/nibexecutor/v1`），实现最小 `ProcessExecutor`（真实启动握手生成 `SupportedExecutors` + 反向 Runtime 服务）与 `cmd/sofa-executor` 骨架 | `207`, `208` |
| **`210`** | [210-resource-driven-scheduling-floor-guard-and-property-tests.md](./210-resource-driven-scheduling-floor-guard-and-property-tests.md) | 纯资源驱动调度改革：`--max-concurrency=0`、`50m / 64 MiB` 最小计费地板、`DefaultSafetyMaxLeases = 256`、`DefaultFallbackCapacityUnits = 10` 与 `scheduler_prop_test.go` 10,000+ 随机序列属性测试 | `206` |
| **`211`** | [211-host-uds-llm-proxy-gateway-and-network-none-verification.md](./211-host-uds-llm-proxy-gateway-and-network-none-verification.md) | 新建 `nib/llmproxy` 宿主机 UDS 模型出口网关（`/.nib/llm-proxy.sock`、单次 Attempt 虚拟令牌、白名单出口），完成 `--network=none` 容器沙箱 Harness 适配验证 | `208` |

### 阶段 G：`sofa` 双模式全面接入（内嵌 `--dev` 与外置 `--nib-endpoint`）（`212`–`214b`）

| 切片编号 | 蓝图文档 | 核心交付范围（严格单领域闭环） | 前置依赖 |
| :---: | :--- | :--- | :---: |
| **`212`** | [212-sofa-worker-and-merge-executors-on-task-executor-spi.md](./212-sofa-worker-and-merge-executors-on-task-executor-spi.md) | 在 `sofa/internal/worker/runner` 实现基于新 `TaskExecutor` + `Runtime` 的 `sofa.worker.v1`（双维分支 `g{Gen}-a{Attempt}`、内部 Gatekeeper 循环、留言排空、Sidecar Ask）与 `sofa.merge.v1` | `209`, `211` |
| **`213a`** | [213a-merge-actor-via-nib-client-and-tla-regen.md](./213a-merge-actor-via-nib-client-and-tla-regen.md) | `MergeActor` 移除直连 `ProcessRegistryActor`，改经 `nib/client` 驱动 `sofa.merge.v1` + `contracts/actors/merge_spec.go` 再生与 `verify-tla.sh` 锁校验（SWU=11） | `207`, `212` |
| **`213b`** | [213b-run-actor-nib-client-dispatch-and-control.md](./213b-run-actor-nib-client-dispatch-and-control.md) | `RunActor` 任务提交/暂停/双键恢复/取消经 `nib/client` 桥接（`nib_task_bridge.go`），移除 `OnWorkerDead` 自发重派（SWU=10） | `207`, `212` |
| **`213c`** | [213c-run-actor-terminal-ack-reauthorize-and-diverge.md](./213c-run-actor-terminal-ack-reauthorize-and-diverge.md) | `RunActor` 终态三步 `AckTaskTerminal` 铁律、7 天超期 `RESULT_UNKNOWN` / `ReauthorizeSubmit`、返工 `Gen+1` 与 `Diverge` 多候选并行（SWU=9） | `213b` |
| **`213d`** | [213d-run-actor-zero-slot-webhook-and-human-traps.md](./213d-run-actor-zero-slot-webhook-and-human-traps.md) | `RunActor` 0 槽位 Trap 收敛：移除旧占槽 `TrapPoller` / `after_slot_manager.go`，落地 Webhook Trap 与无空 Task Decision Center Human Trap（SWU=9） | `213a`, `213c` |
| **`214a`** | [214a-server-nib-client-proxy-and-state-aggregation.md](./214a-server-nib-client-proxy-and-state-aggregation.md) | `internal/server` 控制面 Workers/Decisions/Task 状态查询与写操作统一经 `nib/client` 代理聚合（`nib_proxy.go`）（SWU=8） | `213d` |
| **`214b`** | [214b-server-cmd-dual-mode-wiring-and-e2e.md](./214b-server-cmd-dual-mode-wiring-and-e2e.md) | `internal/cli/server_cmd.go` 切换双模式（`--dev` 内嵌共置 + `--nib-endpoint` 外置集群）及双模式真实 Run E2E 集成测试（SWU=11） | `210`, `214a` |

### 阶段 H：删除旧实现、全套混沌转绿与跨仓接入总验收（`215a`–`218`）

| 切片编号 | 蓝图文档 | 核心交付范围（严格单领域闭环） | 前置依赖 |
| :---: | :--- | :--- | :---: |
| **`215a`** | [215a-legacy-parity-audit-and-test-gap-closure.md](./215a-legacy-parity-audit-and-test-gap-closure.md) | 逐项核对 2.4 节全部 8 项存量职责迁移归属，补齐新路径缺口测试并固化核对证据表（不删代码）（SWU=7） | `214b` |
| **`215b`** | [215b-decouple-callers-from-internal-legacy-types.md](./215b-decouple-callers-from-internal-legacy-types.md) | 纯结构解耦：将共享 DTO 迁出 `internal/legacy`，清零 `server`/`mcpserver`/`cli`/`uidemo`/`examples`/`worker/runner`/`actor` 的 `internal/legacy` 引用（SWU=9） | `215a` |
| **`215c`** | [215c-delete-internal-legacy-stack-and-aliases.md](./215c-delete-internal-legacy-stack-and-aliases.md) | 彻底删除 `internal/legacy/{node,worker}` 旧栈及残留过渡 `alias_nib.go`，验证全仓零引用与全量门禁全绿（SWU=7） | `215b` |
| **`216a`** | [216a-chaos-new-topology-and-dataplane-lease-green.md](./216a-chaos-new-topology-and-dataplane-lease-green.md) | `tests/chaos/compose.yaml` 切换至新外置集群拓扑；断网五项自检、虚拟 GPU 掉卡与数据面/租约 3 项 `Pending` 混沌用例转绿（SWU=11） | `195`, `215c` |
| **`216b`** | [216b-chaos-controlplane-outbox-ack-green-and-latency-calibration.md](./216b-chaos-controlplane-outbox-ack-green-and-latency-calibration.md) | 控制面可靠性剩余 4 项 `Pending` 混沌用例全绿（0 `Pending`），完成快钟耗时标定（≤ 60s / ~2s 接管）并冻结 `tests/chaos/README.md`（SWU=11） | `216a` |
| **`217`** | [217-external-module-shared-cluster-heterogeneous-acceptance.md](./217-external-module-shared-cluster-heterogeneous-acceptance.md) | 外部模块跨仓共享集群验收（独立 Go Module 仅 import `sofa/nib/...` 与 `sofa/pkg/...` 编译外部 executor 挂载至同一套 `nib worker`，与 `sofa` 混合并发派单验证 `SupportedExecutors` 与 GPU 异构隔离）（SWU=10） | `216b` |
| **`218`** | [218-stage13-architecture-docs-and-final-quality-formal-chaos-gate.md](./218-stage13-architecture-docs-and-final-quality-formal-chaos-gate.md) | 更新 `AGENTS.md`、`nib/README.md` 与 `docs/stage13/README.md` 架构索引文档，执行全仓最终质量、形式化与混沌总门禁（SWU=5） | `217` |

### 阶段 I：QC 可靠性与可观测性增强（`219`–`220`，编号避开 Stage 14 `232`+）

| 切片编号 | 蓝图文档 | 核心交付范围（严格单领域闭环） | 前置依赖 |
| :---: | :--- | :--- | :---: |
| **`219`** | [219-qc-structured-nit-severity-and-realistic-trigger.md](./219-qc-structured-nit-severity-and-realistic-trigger.md) | `nib/session` + `internal/session` 引入一等非阻塞 `nit` 严重度与 `blocker` 必填 `realistic_trigger` 原子校验，并透传至 `sofa_qc_list_issues` 与 `duo_review` 仲裁提示词（#125，SWU=8） | 无（与 `220` 并行） |
| **`220`** | [220-qc-verdict-summary-events-and-node-inspector-projection.md](./220-qc-verdict-summary-events-and-node-inspector-projection.md) | 每轮 QC 发射结构化 `qc_verdict_summary` 日志，桥接为 SEP-3415 `sofa.qc.verdict` 事件，并投影至 `NodeDetailResponse.qc_verdicts` 与 WebUI `NodeInspectorDrawer`（#126，SWU=10） | 无（与 `219` 并行） |
| **`221`** | [221-qc-revise-triage-hcl-schema-and-plan-parity.md](./221-qc-revise-triage-hcl-schema-and-plan-parity.md) | `qc.revise_triage {}` HCL schema、继承与 `qc { model_provider = null }` / deferred 校验、`plan`/`applyeval`/`diverge`/`object_source` 全链路与 `nib_task_bridge.go` 凭据采集（#127，SWU=10） | `219`, `220` |
| **`222`** | [222-qc-revise-triage-llmclient-and-prompt-parser.md](./222-qc-revise-triage-llmclient-and-prompt-parser.md) | 零容器轻量 `internal/llmclient`（OpenAI/Azure/Anthropic + `llmproxy` UDS 多 Host 路由 + 脱敏）与 5 段围栏纯文本提示词/保守 JSON 解析器（#127，SWU=11） | `221` |
| **`223`** | [223-qc-revise-triage-runner-hook-and-verdict-projection.md](./223-qc-revise-triage-runner-hook-and-verdict-projection.md) | `QCLedger.DowngradeIssueToNit`、`WorkerRunner` `runQCRoundPhase` 钩子、`arbitration`/`worker_runner` `OpenBlockerIssuesSnapshot` 隔离、`sofa.qc.verdict` & WebUI 徽章投影与 7 轴对抗测试（#127，SWU=10） | `222` |
