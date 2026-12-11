# 阶段十二（Stage 12）开发总纲：`nib` 分布式 DAG 工作流基座抽离

> **面向下游开发与 QC Agent 的强制阅读说明（NON-NEGOTIABLE）**：
> - 阶段十二将 `sofa` 的领域无关分布式工作流基座（Dapr 宿主、模型驱动 Actor、多维调度、零凭据 Blob、多 Sandbox / 多 Harness、通用会话门禁、人机协同与控制面外壳）逐步抽离至顶层公开包 `github.com/lonegunmanb/sofa/nib/...`，为 `r42` 及其他基于 `golden` HCL 的分布式 AI 工作流提供共享基座。
> - **重构纪律红线（违反任意一条立即阻断提交）**：
>   1. **单向依赖红线（`[NIB001]`）**：`nib/...`（含 `nib/internal/...` 与 `nib/..._test`）**严禁**导入任何 `sofa/internal/...`、`sofa/cmd/...`、`sofa/tools/...`；每次提交必须通过 `go run scripts/check-go-quality.go`（已内置 `nibboundary` 扫描）。
>   2. **结构与行为严格分离**：`175`–`191` 全程保持 `sofa` 100% 行为等价（CLI、REST/WS JSON 字段、`.sofaplan` 归档、MCP 工具、Web UI 零回归）；严禁在重构切片中夹带无关新需求。
>   3. **渐进式类型别名**：跨包搬迁一律使用 `type X = nibpkg.X` 真实类型别名（严禁 `type X nibpkg.X`）做平滑过渡，直到 `191` 统一清理。
>   4. **先解耦再搬迁**：凡 `go list` 存在对 `internal/git`、`internal/worker/spec`、`internal/worker/runner`、`internal/actor/merge`、`internal/diverge` 的依赖，必须按切片顺序先完成解耦切片，再执行搬迁切片。
>   5. **严禁修改 `web/**` 与 `MergeActor` 业务语义**；涉及 `ProcessRegistryActor` 迁入 `nib/actor/registry`（`183`）时必须保持 `formal-actor-specs` 与 `proofs.lock.json` 全绿。
>   6. 在为任一切片执行 `/speckit-specify`、`/speckit-plan`、`/speckit-tasks` 或编写任何代码之前，必须逐字通读本总纲、设计真源 [nib-substrate-extraction-design.md](./nib-substrate-extraction-design.md) 以及对应编号的保姆级分片蓝图（`175`–`192`）。
> - **单切片严格按序交付**：按拓扑依赖逐片实现，每完成一片立即运行 `go run scripts/check-go-quality.go` 并独立 `git commit` & `git push`。

---

## 保姆级微切片开发顺序与索引（`175`–`192`，共 18 个独立闭环切片）

### Phase 1：L0 零耦合基础设施与 Actor 运行时底座（`175`–`178`）

| 切片编号 | 蓝图文档 | 核心交付范围（严格单领域闭环） | 前置依赖 |
| :---: | :--- | :--- | :---: |
| **`175`** | [175-nib-brand-protocol-redact-blob.md](./175-nib-brand-protocol-redact-blob.md) | 新建 `nib/brand`（产品前缀配置），搬迁 `protocol`、`redact`、`blob`（含 `presigned`、`s3`）至 `nib/`，原 `internal/` 留 type alias | 无 |
| **`176`** | [176-nib-daprhost-relay-and-actorrt.md](./176-nib-daprhost-relay-and-actorrt.md) | 搬迁 `daprhost`、`actor/relay`、`actorspec`、`actorrt`、`specgen` 至 `nib/`，原 `internal/` 留 type alias | `175` |
| **`177`** | [177-nib-sched-sysinfo-devicehealth-and-core-spec.md](./177-nib-sched-sysinfo-devicehealth-and-core-spec.md) | 搬迁 `third_party/wontonsched`→`nib/sched`、`devicehealth`、`sysinfo` 及通用 `nib/spec`（`condition`/`cty`/`response`/`taints`；Git 分支引用留在 `internal/spec`） | `175` |
| **`178`** | [178-nib-hcl-core-config-module-provider-mcp-toolspec.md](./178-nib-hcl-core-config-module-provider-mcp-toolspec.md) | 搬迁与 `r42` 1:1 复用的 HCL 基础层：`config`、`module`、`variableschema`、`provider`、`mcp`（含 `mcp/spec`）、`tool/gotool`、`tool/spec` | `177` |

### Phase 2：L1 多 Sandbox、多 Harness、Plan 归档与 Tool 运行时（`179`–`182`）

| 切片编号 | 蓝图文档 | 核心交付范围（严格单领域闭环） | 前置依赖 |
| :---: | :--- | :--- | :---: |
| **`179`** | [179-nib-sandbox-spec-harness-installer-and-plan.md](./179-nib-sandbox-spec-harness-installer-and-plan.md) | 搬迁 `sandbox/spec`、`harness/spec`、`harness`、`harness/installer`、`plan` 至 `nib/`，支持 `brand.Config` 计划后缀与插件目录前缀 | `177`, `178` |
| **`180`** | [180-decouple-and-move-nib-sandbox-runtime.md](./180-decouple-and-move-nib-sandbox-runtime.md) | 切断 `internal/sandbox/runtime` 对 `internal/git` 与 `internal/worker/spec` 的直接依赖后迁入 `nib/sandbox/runtime` | `179` |
| **`181`** | [181-nib-harness-runtime-and-tool-runtime.md](./181-nib-harness-runtime-and-tool-runtime.md) | 搬迁 `harness/runtime`（gRPC 双向流客户端）与 `tool/runtime`（Out-of-Band Result IPC + 流式脱敏执行器）至 `nib/` | `178`, `180` |
| **`182`** | [182-decouple-and-move-nib-artifact-and-checkpoint.md](./182-decouple-and-move-nib-artifact-and-checkpoint.md) | 将 `ArtifactSpec`/`ImportSpec` 从 `worker/spec` 下沉至 `nib/artifact`；拆分通用 `nib/checkpoint`（`BlobStore` 快照）与 `internal/checkpoint`（Git 检查点） | `175`, `177` |

### Phase 3：L2 集群注册表、通用会话门禁与 Worker Daemon SPI（`183`–`186`）

| 切片编号 | 蓝图文档 | 核心交付范围（严格单领域闭环） | 前置依赖 |
| :---: | :--- | :--- | :---: |
| **`183`** | [183-nib-actor-registry-and-formal-alignment.md](./183-nib-actor-registry-and-formal-alignment.md) | 搬迁 `ProcessRegistryActor`（`internal/actor/registry` + `internal/actor/gen/registry`）至 `nib/actor/registry`，同步对齐 `specgen` 与 `formal-actor-specs.yml` | `176`, `177`, `179` |
| **`184`** | [184-split-generic-nib-session-from-sofa-hooks.md](./184-split-generic-nib-session-from-sofa-hooks.md) | 拆分通用 `nib/session`（`Runner`/`watchdog`/`quota`/`recovery`/`diary`/`gates`/`protocol_tools`/`pseudo_tool`）；将 `git_chmod`/`gitignore`/`arbitration*`/`qc_ledger` 留在 `internal/session` | `178`, `181` |
| **`185`** | [185-extract-nib-worker-executor-spi.md](./185-extract-nib-worker-executor-spi.md) | 定义 `nib/worker/executor` SPI（`NodeExecutor`/`ActionExecutor`/`TrapPoller`/`SidecarHook`），在 `internal/worker/daemon` 中切断对 `worker/runner`/`action/runtime`/`trap/runtime`/`git` 的硬耦合 | `181`, `182`, `184` |
| **`186`** | [186-move-nib-worker-daemon.md](./186-move-nib-worker-daemon.md) | 将已解耦的 `worker/daemon`（心跳、租约、self-fence、零凭据 Blob 装配、`SidecarManager`、Dapr RPC）迁入 `nib/worker/daemon`，`sofa` 注入 `SofaNodeExecutor` | `183`, `185` |

### Phase 4：L3 控制面 Actor 解耦与下沉（`187`–`190`）

| 切片编号 | 蓝图文档 | 核心交付范围（严格单领域闭环） | 前置依赖 |
| :---: | :--- | :--- | :---: |
| **`187`** | [187-decouple-node-actor-git-and-runner-hooks.md](./187-decouple-node-actor-git-and-runner-hooks.md) | 搬迁 `mcpjournal` 与 `actor/config` 至 `nib/actor/`；在 `internal/actor/node` 引入不透明 `CheckpointRef`、`DomainMeta` 与 `NodeHooks`，切断对 `git`/`worker/runner`/`worker/spec` 的直接依赖 | `182`, `186` |
| **`188`** | [188-move-nib-actor-node.md](./188-move-nib-actor-node.md) | 将已解耦的通用 `NodeActor`（`epoch` 栅栏、日记/插话队列、检查点序列、人工决策卡 `Decision`、`WAITING_HUMAN`、协作暂停）迁入 `nib/actor/node` | `187` |
| **`189`** | [189-decouple-run-actor-merge-diverge-and-git-hooks.md](./189-decouple-run-actor-merge-diverge-and-git-hooks.md) | 在 `internal/actor/run` 引入 `RunHooks` / `DomainDispatcher` 与节点 `DomainMeta`，将 `MergeActor`、`publication`、`diverge`、`PendingGitOp` 与 Git 分支清理抽离为 `sofa` 注入钩子 | `188` |
| **`190`** | [190-move-nib-actor-run-and-operator.md](./190-move-nib-actor-run-and-operator.md) | 将已解耦的通用 `OperatorActor` 与 `RunActor`（DAG 推进、动态展开、`after` 链、Reminder 对账）迁入 `nib/actor/run` | `189` |

### Phase 5：控制面外壳、别名清理与异构领域验证（`191`–`192`）

| 切片编号 | 蓝图文档 | 核心交付范围（严格单领域闭环） | 前置依赖 |
| :---: | :--- | :--- | :---: |
| **`191`** | [191-nib-server-mcpserver-shell-and-alias-cleanup.md](./191-nib-server-mcpserver-shell-and-alias-cleanup.md) | 抽离通用 `nib/server`（REST/WS/Decision Command Center/`CachingBackend` 路由壳子）与 `nib/mcpserver`，`sofa` 挂载专属路由；批量清理 `internal/` 过渡 type alias | `190` |
| **`192`** | [192-nib-minimal-domain-e2e-verification.md](./192-nib-minimal-domain-e2e-verification.md) | 在 `nib/examples/minimal_domain` 编写零 `sofa/internal` 依赖的最小非 Git 领域应用（模拟 `r42`），端到端验证 `daprhost` + `ProcessRegistryActor` + `RunActor`/`NodeActor` + 自定义 `NodeExecutor` + `ask human` + 协作暂停闭环 | `191` |
