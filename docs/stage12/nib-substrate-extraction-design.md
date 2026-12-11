# Stage 12 设计文档：`nib` 分布式 DAG 工作流基座抽离

> **文档状态**：Frozen Draft（Stage 12 设计真源）
> **适用范围**：切片 `175`–`192`（共 18 个保姆级微切片）
> **核心目标**：将 `sofa` 中领域无关的分布式 Dapr Actor 编排、多 Sandbox / 多 Harness 执行、零凭据计算平面、人机协同（`ask human` / 日记插话 / 协作暂停）与通用控制面抽离至顶层包 `github.com/lonegunmanb/sofa/nib/...`，使 `sofa` 与 `r42`（及未来其他基于 `golden` HCL 的 AI 工作流工具）共享同一分布式基座，同时各自保有 100% 独立的 DSL、Schema 与领域执行器。

---

## 1. 背景与架构目标

### 1.1 为什么抽离 `nib`

`r42`（AI 深度研究工作流）与 `sofa`（软件研发工厂流水线）共享同一套 `golden` HCL 声明式引擎与工具契约，但运行底座存在代差：

- `sofa` 经过 Stage 1–11 已沉淀出成熟的**原生分布式底座**：`daprhost` 单机/分布式同构、`actorrt` 模型驱动 Actor 与 Outbox 合并唤醒、`ProcessRegistryActor` 三态健康探测与 `wontonsched` 多维/GPU/污点调度、零凭据 `PresignedHTTPBlobStore`、多运行时 `sandbox`（`podman`/`docker`/`nerdctl`/`katacontainer`/`host` + 嵌套引擎）、`go-plugin` 多语言 `harness` 插件生态（`copilot`/`agy`/`codex`/`claude`）、会话四道门禁、以及完整的人机协同（`ask human` 决策卡、日记插话、协作暂停、Sidecar Ask）。
- `r42` 拥有高度特化且成熟的研究原语与流程（`research "static"|"dynamic"`、Collection → Collection QC → Closed Research → Final QC、Evidence/Quote 账本、`r42_starlark`、`markitdown`、`s3_folder`），但仍绑定本地单机 Copilot SDK，缺乏分布式调度、多 Sandbox/Harness 与 `ask human` 能力。

### 1.2 演进策略（先同仓 `nib/`，稳定后拆仓）

1. **顶层公开包**：在 `sofa` 仓库根目录下创建 `nib/`（模块路径 `github.com/lonegunmanb/sofa/nib/...`），**绝不**放在 `internal/nib/`，以便 `r42` 通过标准 Go module 直接依赖 `github.com/lonegunmanb/sofa/nib/...`。
2. **强制单向依赖红线（`[NIB001]`）**：由已落地的 `tools/linters/nibboundary` + `cmd/nibboundary`（已接入 `scripts/check-go-quality.go`）在每次质检强制执行：
   - 允许：`sofa/internal/... → nib/...`、`r42/... → nib/...`、`nib/... → nib/...`（含 `nib/internal/...`）、`nib/... → pkg/...`（如 `pkg/harnessplugin`）。
   - 严禁：`nib/...`（含 `nib/..._test`）导入任何 `sofa/internal/...`、`sofa/cmd/...`、`sofa/tools/...`。
3. **未来独立拆仓零成本**：只要 `[NIB001]` 全程绿灯，未来将 `nib/` 抽为独立仓库仅需移动目录并批量替换 import 路径。

---

## 2. 重构方法论与安全网（吸收 `golang-refactoring` 纪律）

Stage 12 是典型的**大规模跨包结构重构**（高风险），强制遵循以下 4 条纪律：

1. **结构与行为严格分离（Structural-before-Behavioral）**：
   - `175`–`191` 全部为**纯行为保持重构**，不得在迁移分片中夹带 `sofa` 新功能或语义修改；`sofa` 现有 CLI、REST/WS API、`.sofaplan` 格式、MCP 工具、Web UI 与 TLA+ 证明必须 100% 向后兼容。
2. **类型别名渐进修复（Type Aliases for Gradual Code Repair）**：
   - 迁移每个包到 `nib/<pkg>` 时，先在原 `internal/<pkg>` 保留 `type Foo = nibpkg.Foo` / 薄转发函数，避免单切片触发全仓几百个文件的大爆炸式改动；待整层稳定后在专门的清理分片（`191`）统一移除过渡别名。
   - **严禁**写成 `type Foo nibpkg.Foo`（新具名类型而非别名）。
3. **先破依赖环/耦合边，再搬包（Consumer-Side Interface Inversion）**：
   - 凡 `go list` 暴露出目标包仍依赖 `internal/git`、`internal/worker/spec`、`internal/worker/runner`、`internal/actor/merge`、`internal/diverge` 等软件工程专属包，**必须先在独立的前置解耦切片**用消费侧小接口或下沉共享 DTO 切断依赖，跑通全仓测试后，再在下一切片搬入 `nib/`。
4. **每片全绿门禁**：
   - 每完成一个切片必须通过：`go run scripts/check-go-quality.go`（内含 `gofmt`、`go vet ./...`、`nibboundary ./nib/...`、`go test ./... -count=1 -p 1`），涉及 `ProcessRegistryActor` 搬迁（`183`）时额外跑通 `formal-actor-specs` 验证。

---

## 3. `sofa` 现状依赖图审计与分层边界

基于 `go list ./internal/...` 的真实依赖图审计，全仓包按耦合度分为 5 层：

```mermaid
flowchart TB
    subgraph DomainSofa["sofa 专属领域层 (留在 sofa/internal/)"]
        S_DSL["source / preserve / merge/spec / arbitrator/spec / diverge"]
        S_EXEC["worker/runner (Work->Gatekeeper->QC/DuoReview) / git / gatequality"]
        S_ACT["actor/gen/merge / actor/gen/publication"]
    end

    subgraph DomainR42["r42 专属领域层 (位于 r42 仓库)"]
        R_DSL["research static|dynamic / collection_qc / s3_provider / s3_folder"]
        R_EXEC["R42NodeExecutor (Collection->Research->FinalQC / starlark / markitdown / evidence)"]
    end

    subgraph NIB["github.com/lonegunmanb/sofa/nib/... (共享分布式基座)"]
        L3["L3 编排与控制面: nib/actor/node, nib/actor/run, nib/actor/mcpjournal, nib/server, nib/mcpserver"]
        L2["L2 集群与会话: nib/actor/registry, nib/session, nib/worker/executor(SPI), nib/worker/daemon"]
        L1["L1 执行与工具: nib/sandbox/*, nib/harness/*, nib/provider, nib/mcp/*, nib/tool/*, nib/artifact, nib/checkpoint, nib/plan"]
        L0["L0 基础设施: nib/brand, nib/protocol, nib/redact, nib/blob/*, nib/daprhost, nib/actor/relay, nib/actorrt, nib/actorspec, nib/specgen, nib/sched, nib/sysinfo, nib/devicehealth, nib/spec, nib/config, nib/module, nib/variableschema"]
    end

    DomainSofa --> L3
    DomainSofa --> L2
    DomainSofa --> L1
    DomainR42 --> L3
    DomainR42 --> L2
    DomainR42 --> L1
    L3 --> L2 --> L1 --> L0
```

### 3.1 `go list` 暴露的关键耦合边（必须在搬迁前外科手术切断）

| 待迁入 `nib/` 的包 | 当前存在的 `sofa` 专属依赖 | 切断方案 | 所属切片 |
| :--- | :--- | :--- | :---: |
| `internal/spec` | 同包混放了 `branch_ref.go`、`upstream_ref.go` | 拆包：通用 `condition`/`cty`/`response`/`taints` 入 `nib/spec`；Git 分支引用留在 `internal/spec` | `177` |
| `internal/sandbox/runtime` | 导入 `internal/git`、`internal/worker/spec` | 抽出消费侧小接口/配置项，消除对 `git` 与 `worker/spec` 的直接依赖 | `180` |
| `internal/artifact` | 导入 `internal/worker/spec` | 将 `ArtifactSpec` / `ImportSpec` 等纯数据定义下沉至 `nib/artifact` | `182` |
| `internal/checkpoint` | 导入 `internal/git`、`internal/session` | 拆分为通用 `nib/checkpoint`（`CheckpointEnvelope` + `BlobStore` 快照）与 `internal/checkpoint`（Git 提交检查点扩展） | `182` |
| `internal/session` | 导入 `internal/git`、`internal/worker/spec` | 通用 `Runner`/`watchdog`/`quota`/`recovery`/`diary`/`gates` 入 `nib/session`；`git_chmod`/`gitignore`/`arbitration*`/`qc_ledger` 留在 `internal/session` | `184` |
| `internal/worker/daemon` | 导入 `internal/worker/runner`、`internal/action/runtime`、`internal/trap/runtime`、`internal/git` | 定义 `nib/worker/executor` SPI（`NodeExecutor`/`ActionExecutor`/`TrapPoller`/`SidecarHook`），由领域层在进程启动时注入 | `185`–`186` |
| `internal/actor/node` | 导入 `internal/git`、`internal/worker/runner`、`internal/worker/spec` | 抽象不透明 `CheckpointRef`、`DomainMeta` 与 `NodeHooks` 回调接口，将 Git 分支与 BaseSHA 校验移至 `sofa` 适配器 | `187`–`188` |
| `internal/actor/run` | 导入 `internal/actor/merge`、`internal/actor/gen/publication`、`internal/diverge`、`internal/git`、`internal/worker/runner` | 抽象 `RunHooks` / `DomainDispatcher` 与节点 `DomainMeta`，将 `MergeActor`、`publication`、`diverge` 与 Git 分支清理留在 `sofa` 侧注入 | `189`–`190` |

---

## 4. 核心 SPI 契约冻结

### 4.1 `nib/brand.Config`（产品前缀参数化）

避免 `r42` 运行时充斥硬编码的 `sofa-*` 命名，所有基础设施前缀统一通过 `brand.Config` 注入，零值/默认返回 `brand.DefaultSofa()` 以确保 `sofa` 100% 向后兼容：

```go
package brand

type Config struct {
    AppName          string // "sofa" | "r42"
    PubSubName       string // "sofa-pubsub" | "r42-pubsub"
    EventTopicPrefix string // "sofa" | "r42" (派生 <prefix>.run.events, <prefix>.worker.events 等)
    EnvVarPrefix     string // "SOFA_VAR_" | "R42_VAR_"
    PlanExtension    string // ".sofaplan" | ".r42plan"
    ToolPrefix       string // "sofa_" | "r42_"
    ContainerRootDir string // "/.sofa" | "/.r42"
}
```

### 4.2 `nib/worker/executor`（Worker 守护进程执行器 SPI）

`nib/worker/daemon` 负责 Dapr RPC 接入、槽位租约、心跳、`selfFenceAndRotate`、零凭据 `PresignedHTTPBlobStore` 构造与 `SidecarManager`；具体任务执行完全委托给领域注册的接口：

```go
package executor

type NodeExecutor interface {
    ExecuteNode(ctx context.Context, req ExecuteNodeRequest, env ExecutionEnv) (ExecuteNodeResult, error)
}

type ActionExecutor interface {
    ExecuteAction(ctx context.Context, req ExecuteActionRequest, env ExecutionEnv) (ExecuteActionResult, error)
}

type TrapPoller interface {
    PollTrap(ctx context.Context, req PollTrapRequest, env ExecutionEnv) (PollTrapResult, error)
}
```

`ExecutionEnv` 向领域执行器提供已就绪的 `SandboxRuntime`、`HarnessClientOpener`、零凭据 `BlobStore`、脱敏器 `Redactor`、日记/检查点/决策卡/暂停回调通道，以及 `SidecarSessionRegistrar`——从而使 `r42` 实现 `R42NodeExecutor` 时无需触碰任何 Dapr 或调度细节即可自动获得全部分布式与人机协同能力。

### 4.3 `nib/actor/node.NodeHooks` 与不透明 `CheckpointRef`

```go
type CheckpointRef struct {
    Revision      string          `json:"revision,omitempty"`       // sofa: commit SHA; r42: snapshot digest
    WorkspaceRef  string          `json:"workspace_ref,omitempty"`  // sofa: ckpt branch; r42: blob prefix
    BlobKeys      []string        `json:"blob_keys,omitempty"`
    DomainPayload json.RawMessage `json:"domain_payload,omitempty"`
}

type NodeHooks interface {
    ValidateStart(ctx context.Context, req StartNodeRequest) error
    ValidateCheckpoint(ctx context.Context, epoch uint64, ref CheckpointRef) error
    ValidatePublish(ctx context.Context, epoch uint64, pub PublishPayload) error
    BuildStartDomainPayload(ctx context.Context, state NodeState) (json.RawMessage, error)
}
```

- `sofa` 通过 `SofaNodeHooks` 实现 `BaseSHA` 校验、保护分支检查、Epoch 分支归属校验与 `work_branch` 发布校验；
- `r42` 通过 `R42NodeHooks`（或 `NoopNodeHooks`）实现 `BlobStore` 快照与 Evidence 状态校验。

### 4.4 `nib/actor/run.RunHooks`

```go
type RunHooks interface {
    // 派发领域专属节点（如 sofa 的 merge 节点）；非专属节点返回 handled=false 走通用 NodeActor 派发
    DispatchDomainNode(ctx context.Context, runID string, node PlanNode, evalCtx EvalInputs) (handled bool, err error)
    // Run 删除时清理领域专属外部资源（如 sofa 的受管 Git 分支）
    CleanupRunResources(ctx context.Context, runID string, domainState json.RawMessage) error
    // 将已完成节点的产出转换为 golden/hcl 延迟求值上下文中的 cty.Value
    BuildNodeOutputValue(node NodeRunSummary) (cty.Value, error)
}
```

---

## 5. 存量保护与回归验证红线

1. **TLA+ 形式化证明不破坏**：`ProcessRegistryActor` 迁入 `nib/actor/registry`（`183`）时，同步更新 `contracts/actors`、`cmd/sofa-spec-gen` 与 `.github/workflows/formal-actor-specs.yml`，`verification/tla/generated/proofs.lock.json` 必须全绿；`MergeActor` 留在 `sofa/internal/actor/gen/merge`，不纳入 `nib/`。
2. **`web/` 前端不纳入 Stage 12**：Stage 12 严格聚焦 Go 后端基座抽离，不修改 `web/**`（保证现有 REST/WS JSON 响应字段 100% 字节级兼容，前端无感知）。
3. **非目标（显式排除）**：
   - 不在本阶段修改 `r42` 仓库本身的生产代码（`192` 仅在 `nib/examples/minimal_domain` 中完成端到端第三方消费验证，确保 `nib` API 完整自洽，随后可在 `r42` 仓库独立启动适配）。
   - 不做跨进程 gRPC 领域插件平台（坚持 Go Framework / Library 形态）。
