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

## 保姆级微切片开发顺序与索引（`193`–`218`，共 26 个独立闭环切片）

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

### 阶段 G：`sofa` 双模式全面接入（内嵌 `--dev` 与外置 `--nib-endpoint`）（`212`–`214`）

| 切片编号 | 蓝图文档 | 核心交付范围（严格单领域闭环） | 前置依赖 |
| :---: | :--- | :--- | :---: |
| **`212`** | [212-sofa-worker-and-merge-executors-on-task-executor-spi.md](./212-sofa-worker-and-merge-executors-on-task-executor-spi.md) | 在 `sofa/internal/worker/runner` 实现基于新 `TaskExecutor` + `Runtime` 的 `sofa.worker.v1`（双维分支 `g{Gen}-a{Attempt}`、内部 Gatekeeper 循环、留言排空、Sidecar Ask）与 `sofa.merge.v1` | `209`, `211` |
| **`213`** | [213-sofa-run-and-merge-actors-via-nib-client-and-zero-slot-traps.md](./213-sofa-run-and-merge-actors-via-nib-client-and-zero-slot-traps.md) | 改造 `sofa.RunActor` 与 `MergeActor` 全面经 `nib/client` 驱动（先挂自有 Pin → 落盘终态 → 发 `AckTaskTerminal`，移除 `OnWorkerDead` 自发重派、`MergeActor` 直连 Registry 及旧占槽 `TrapPoller`） | `207`, `212` |
| **`214`** | [214-sofa-server-dual-mode-embedded-dev-and-external-nib-endpoint.md](./214-sofa-server-dual-mode-embedded-dev-and-external-nib-endpoint.md) | 改造 `sofa/internal/cli/server_cmd.go` 切换双模式：`--dev` 内嵌共置新 `nib` + `BuiltinExecutor`（走 `nib/client`）；`--nib-endpoint` 外置连接独立 `nib server` + `nib worker`（`ProcessExecutor` + `sofa-executor`） | `210`, `213` |

### 阶段 H：删除旧实现、全套混沌转绿与跨仓接入总验收（`215`–`218`）

| 切片编号 | 蓝图文档 | 核心交付范围（严格单领域闭环） | 前置依赖 |
| :---: | :--- | :--- | :---: |
| **`215`** | [215-delete-legacy-node-and-worker-stack-after-parity-audit.md](./215-delete-legacy-node-and-worker-stack-after-parity-audit.md) | 对照 2.4 节存量职责核对表逐项确认无遗漏后，彻底删除 `sofa/internal/legacy/{node,worker}` 旧栈及全部过渡兼容代码 | `214` |
| **`216`** | [216-chaos-suite-full-green-and-latency-calibration.md](./216-chaos-suite-full-green-and-latency-calibration.md) | 取消阶段 A 混沌套件中所有 `Pending` 标记，在双维围栏、`ClosedClaims`、`AckTaskTerminal` 与写前预挂 Outbox 全量生效下执行完整混沌故障注入验收并标定快测耗时 | `195`, `215` |
| **`217`** | [217-external-module-shared-cluster-heterogeneous-acceptance.md](./217-external-module-shared-cluster-heterogeneous-acceptance.md) | 外部模块跨仓共享集群验收（独立 Go Module 仅 import `sofa/nib/...` 与 `sofa/pkg/...` 编译外部 executor 挂载至同一套 `nib worker`，与 `sofa` 混合并发派单验证 `SupportedExecutors` 与 GPU 异构隔离） | `216` |
| **`218`** | [218-stage13-architecture-docs-and-final-quality-formal-chaos-gate.md](./218-stage13-architecture-docs-and-final-quality-formal-chaos-gate.md) | 更新 `AGENTS.md`、`nib/README.md` 与 `docs/stage13/README.md` 架构索引文档，执行全仓最终质量、形式化与混沌总门禁 | `217` |
