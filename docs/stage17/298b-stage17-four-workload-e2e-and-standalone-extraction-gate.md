# 分片 298b：Stage 17 四类负载全栈 E2E、领域残留零命中门禁与独立 `github.com/lonegunmanb/nib` 拆仓烟测

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§1–§7）与全部 Track A–D 前置蓝图（核心收口依赖：`280c`、`287`、`288c`、`290c`、`291b`、`291c`、`292b`、`293c`、`294b`、`295d`、`296a`、`296b`、`297a`、`297b`、`298a`）。
> **所属阶段**：Stage 17 Track D（独立拆仓总门禁第 2 片 / Stage 17 终验收片：四类工作负载全栈闭环集成验收、AST 级领域残留零命中审计，以及独立 `module github.com/lonegunmanb/nib` 离线临时目录拆仓编译、全包 `-race` 与前端构建烟测总门禁）
> **前置依赖**：`280c`、`287`、`288c`、`290c`、`291b`、`291c`、`292b`、`293c`、`294b`、`295d`、`296a`、`296b`、`297a`、`297b`、`298a`。
> **工作量预算**：`C=3 (四类负载全栈进程内实验台与分场景 E2E / AST 级领域残留零命中与规约归位架构测试 / 独立 module github.com/lonegunmanb/nib 离线拆仓烟测脚本与 3 处单测拆仓便携适配), B=2 (多租户全栈控制面+Worker+Blob+DepGate+Journal+WebUI 端到端边界 + 独立 Go Module/WebUI 物理拆仓边界), L=0 (零存量生产文件修改；仅修改 3 份存量单测文件使其在独立 nib 仓布局下可洁净运行或跳过 monorepo 专属断言，其余全为新建测试与验证脚本), S=3 (确定性零 Docker -race 分场景测试、AST 级冻结白名单防回归扫描、跨平台 Windows Junction 安全清理与 GOPROXY=off 独立拆仓验证), G=2 (跨层全栈 E2E + 独立拆仓多进程门禁 + 全量 verify-tla.sh --ci 终验收) => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **构建零 Docker、确定性 `-race` 分场景 Stage 17 四类工作负载全栈 E2E 验收套件（新建 `tests/e2e/stage17_e2e_rig_test.go` + `tests/e2e/stage17_universal_platform_e2e_test.go`）**：
     - **`tests/e2e/stage17_e2e_rig_test.go`**（共享进程内全栈实验台与确定性替身）：
       - 装配完整 `nib/server.Server`：多主体鉴权（集群 `admin`、`ns=sofa` `controller`、`ns=batch` `controller`、`ns=nerv` `controller`、`ns=batch` `readonly`）、`FileEventJournalStore`（配小容量如 `MaxEvents: 8` 使有界淘汰与 `gap: true` 确定快速触发）、`FileRunStore`、`FileSchemaStore`、`MemoryDecisionStore`、**`blob.NewLocalStore(t.TempDir())`**（命名空间键前缀与 `POST /api/v1/blobs/grant`）、**`webui.NewHandlerFromFS(fstest.MapFS{"index.html": ...})`**（使纯 Go CI 无需先跑 `build-webui.go` 即可确定性校验 SPA HTML 与 CSP 安全头）、`DependencyGate` + `TaskActor` + `ProcessRegistryActor` + `Dispatcher`，以及内置 `CompositeExecutor`（挂载由进程内确定性 fake `RuntimeEngine` 驱动的官方 `sandbox.container` 执行器 + 模拟外部 `ExecutorPlugin` 支持 `Interact` SSE 与 Schema 上报）；
     - **`tests/e2e/stage17_universal_platform_e2e_test.go`**（拆分为 4 个独立顶层 `TestStage17UniversalPlatformE2E_*` 测试函数，每条远低于 `scripts/check-go-quality.go` 的 `12s` 单测预算）：
       - **`TestStage17UniversalPlatformE2E_SofaAgentLifecycle`（场景 1，`ns=sofa`）**：
         - 调用 `PUT /api/v1/schemas/sofa/agent.session` 注册 Schema（`capabilities: {checkpoint: true, pause: true, decision: true, live_query: true}`）；
         - `POST /api/v1/runs` 创建含 `planned_nodes` 的 Run 并提交任务，发送 `nib.task.stage`（`plan` → `work` → `verify`）；
         - 校验流式 `POST /api/v1/tasks/{id}/interact` SSE、Checkpoint + 协作 Pause/Resume、`WAITING_HUMAN` → `POST /api/v1/decisions/{id}/answer` → `ResumeTask(decision_id)` → `SUCCEEDED`、产出上传至 `ns/sofa/...`、`GET /api/v1/runs/{id}/topology` 合并规划/实态与 `TaskStageSnapshot` 及 `EventJournal` 终态记录；
       - **`TestStage17UniversalPlatformE2E_BatchJobAndCrossNSGrant`（场景 2，`ns=batch`）**：
         - `ns=sofa` 调用 `POST /api/v1/blobs/grant` 签发 `target_ns="batch"` 只读 `grant_token`；
         - `ns=batch` 提交 `sandbox.container` `oneshot` 任务携带 `Inputs[0].GrantToken` 成功拉取并校验 `SHA-256`，同时断言未持 Grant 直接访问 `ns/sofa/...` 返 `403 FORBIDDEN_NAMESPACE`；
         - 断言 `ns=batch` 调用 `GET /api/v1/catalog` 可见内置 `nib/sandbox.container` 且**不可见 `sofa/agent.session`**；
       - **`TestStage17UniversalPlatformE2E_ServiceReadinessAndHybridTopology`（场景 3，`ns=batch`）**：
         - 调用 `POST /api/v1/tasks:batch`（携带 `Run`）一次性提交 3 任务：`svc-db`（`service` 含 Readiness 探针）→ `job-migrate`（`DependsOn: [{svc-db, DepOnReady, UpstreamFailCancel}]`）→ `job-report`（`DependsOn: [{job-migrate, DepOnSucceeded, UpstreamFailFail}]`，且显式声明 **`ParentTaskIDs: ["svc-db"]`** 以建立独立逻辑血缘边）；
         - 断言下游初始均为 `WAITING_DEPS`（零租约）；`svc-db` 上报 `Ready == true` 后 `job-migrate` 放行至 `QUEUED` → `RUNNING`；`svc-db` 翻转回 `Ready == false` 绝不回退或取消已放行的 `job-migrate`（验证一次性锁存）；`job-migrate` 失败后 `job-report` 确定性转 `FAILED(DEPENDENCY_FAILED)`；
         - 断言 `GET /api/v1/runs/{id}/topology` 同时包含实线 `scheduling` 边（`svc-db -> job-migrate`、`job-migrate -> job-report`）与虚线 `logical` 边（`svc-db -> job-report`）；
       - **`TestStage17UniversalPlatformE2E_NervNonReplayableIsolationAndWebUI`（场景 4，`ns=nerv`）**：
         - `ns=nerv` 提交 `RequeueOnWorkerLoss=false` 任务，进入 `RUNNING` 后触发 `OnWorkerDead`，断言任务转 `FAILED(WORKER_LOST)` 且零自动重放；
         - 校验跨 Namespace 隔离：`Runs`/`Tasks`/`Decisions`/`WSHub`（`nib.v1`）/`EventJournal`（`GET /api/v1/events?follow=true` SSE + `Last-Event-ID` + 超 `MaxEvents=8` 淘汰后 `gap: true`）；`GET /api/v1/workers` 对非通配主体脱敏外租户 `ActiveLeases`/`PendingClaims` 且守恒 `UsedMilliCPU`/`PendingQueueDepth`；`readonly` 主体调用精确变更路由 **`POST /api/v1/tasks`、`PUT /api/v1/workers/{id}/taints`、`PUT /api/v1/schemas/{service}/{executor}`、`POST /api/v1/tasks/{id}/interact`** 均返 `403 FORBIDDEN_ROLE`；
         - 校验 `/` 与 `/runs/r1` 返回 `nib/webui` HTML + CSP/安全头，`/api/v1/unknown` 返 JSON `404`，`/actors/*` 与 `/dapr/*` 返 `404`。
  2. **实现 AST 级自动化领域残留零命中与规约归位架构测试（新建 `tests/arch/stage17_nib_purity_test.go`）**：
     - **Go 源码 AST 级扫描（`go/parser` + `go/ast`，精准扫描标识符与字符串字面量，避免自然语言文档注释与 `*.pb.go` 生成注释误报）**：遍历 `nib/` 下全部非测试 `.go` 文件（显式跳过 `testdata/`、`nib/web/node_modules`、`nib/web/dist` 与 `*_test.go`）：
       - 禁止出现任何 `sofa` 业务领域标识符/字面量（按词/驼峰边界匹配）：`qc` 独立词元、`qc_*`、`QCLedger`、`QCRepros`、`IsQC`、`QCHandoff`、`qc_verdict`、`arbitrator`、`duo_review`、`gatekeeper`、`merge_actor`、`trap_poll`、`SofaTaskAdapter`（命中即报错并输出 `file:line`）；
       - **锁定严格冻结的既有 `sofa` 兼容白名单（按精确文件/字面量表管控，防止任何新增 `sofa` 残留进入 `nib/`）**：仅允许以下既有过渡兼容项以及带显式 `// compat:` 注释的行：
         1. 模块路径前缀 `github.com/lonegunmanb/sofa/nib`；
         2. `nib/brand`（`DefaultSofa`）；
         3. `SecretScopeGitCredHelper`、`X-Sofa-Sha256`、`sofa.v1`、`sofa.bearer.`、`sofa.worker.events`、`sofa.actor.bus`、`sofa.actor.wake`、`/pubsub/sofa-worker-events`、`/pubsub/sofa-actor-bus`、`/pubsub/sofa-actor-wake`；
         4. `nib/daprhost/components.go` 既有组件名（`sofa-secrets`、`sofa-statestore`、`sofa-pubsub`、`sofa-dapr-config`、`.sofa-*.tmp`）；
         5. `nib/tlcrunner/runner.go` 既有环境变量前缀（`SOFA_TLC_RUNNER`、`SOFA_TLC_MAX_HEAP`、`SOFA_TLC_WORKERS`、`sofa-tlc-meta-`）；
         6. `nib/harness/{lock.go,installer/installer.go}` 既有兼容常量（`sofa-harness-`、`SOFA_PLUGIN_DIR`、`.sofa`、`/.sofa/harness/`、`.sofa-lock-`、`run sofa init --upgrade`）；
         7. `nib/specgen` / `nib/contracts` / `*.gen.go` 既有生成器指令（`//sofa:*` 与 `sofa-spec-gen` 生成头）；
     - **前端纯源码扫描**：扫描 `nib/web/src/` 下全部非测试文件（跳过 `*.spec.ts`），**`sofa` 白名单严格为空（零容忍任何 `sofa` 字面量与上述全部禁止领域词元）**；
     - **形式化规约归位断言**：断言 `contracts/actors/` 中不再存在已迁出的 8 份 `nib` 规约文件，且 `nib/contracts/{task,registry,claimgc,dispatcherregistry,taskregistry,taskworker,controllertask,depgate,turngate,workerstate}` 全部就位。
  3. **实现离线可复用的独立 `module github.com/lonegunmanb/nib` 拆仓烟测脚本，并补齐 3 份单测的独立仓便携性（新建 `scripts/verify-nib-standalone.go` + 修改 3 份单测文件）**：
     - **修复 3 份阻断独立 `nib` 仓 `go test -race ./...` 的 monorepo 路径假设单测**：
       1. `nib/specgen/gen_memory_machine_test.go`（`L421-450`）：将 `fixtureRepoRoot(t)` 改为向上查找包含 `go.mod` 的最近目录（不再硬编码 3 级 `filepath.Dir`）；将 `writeStandaloneFixtureModule(t, dir)` 改为从 `root/go.mod` 解析真实模块名 `modPath`，替换 `module <modPath>` 为 `module memoryvalid`，自动将 `./nib/sdk/go` 或 `./sdk/go` 的 `replace` 指向 `root` 下实际存在的 SDK 绝对路径，并写入 `require <modPath> v0.0.0` + `replace <modPath> => <root>`；
       2. `nib/worker/executor/process/process_test.go`（`L368-383, L522-535` `TestSofaExecutorBinaryHandshakeAndRealDispatch`）：当所在模块根不存在 `./cmd/sofa-executor`（独立拆仓布局）时洁净 `t.Skip("monorepo-only: ./cmd/sofa-executor absent in standalone nib module")`（在 monorepo 中继续全量执行）；
       3. `nib/server/stage15_three_party_chaos_test.go`（`L647-676` `TestStage15E2E_FourFormalFortressesPresentAndWithinStateBudgets`）：当 `../../verification/tla/generated/proofs.lock.json` 不存在（独立拆仓布局）时洁净 `t.Skip("monorepo-only: proofs.lock.json absent in standalone nib module")`（在 monorepo 中继续全量执行）；
     - **新建 `scripts/verify-nib-standalone.go`**（`//go:build ignore`，支持 `-keep-temp` 与 `-skip-web`）：
       1. 前置检查：若 `CGO_ENABLED=0` 导致无法运行 `-race`，立即以清晰错误快失败而非静默报错；
       2. 将 `nib/` 目录树（跳过 `web/node_modules`、`web/dist`、`.git`）拷贝至临时目录 `tmpDir`；
       3. 对 `tmpDir` 内全部 `.go` 文件将导入前缀 `"github.com/lonegunmanb/sofa/nib` 重写为 `"github.com/lonegunmanb/nib`；
       4. 基于根 `go.mod` 生成 `tmpDir/go.mod`：`module github.com/lonegunmanb/nib`，**将 `replace github.com/lonegunmanb/nib/sdk/go => ./nib/sdk/go` 重写为 `=> ./sdk/go`**（保留 `require github.com/lonegunmanb/nib/sdk/go v0.0.0`），并显式剔除 `sofa` 专属直接/间接依赖（`github.com/hashicorp/hcl`、`github.com/hashicorp/hcl/v2`、`github.com/hashicorp/go-cty-funcs`、`github.com/zclconf/go-cty`、`github.com/zclconf/go-cty-yaml`、`github.com/lonegunmanb/golden`、`github.com/lonegunmanb/hclfuncs`、`github.com/heimdalr/dag`、`github.com/go-git/go-git`、`github.com/modelcontextprotocol/go-sdk`）；拷贝根 `go.sum` 并以 **`GOPROXY=off`** 执行 Go 命令确保离线命中本机模块缓存；
       5. 在 `cmd.Dir = tmpDir` 执行 `go list -deps ./...` 断言传递依赖零包含 `sofa`/`hcl`/`go-cty`/`golden`/`go-git`，随后在 `cmd.Dir = tmpDir` 与 `cmd.Dir = filepath.Join(tmpDir, "sdk", "go")` 分别执行 `go test -race ./...`；
       6. 未传 `-skip-web` 时：若 `<repo>/nib/web/node_modules` 存在，在 POSIX 用 `os.Symlink`、在 Windows 用无需管理员权限的目录联接 `cmd /c mklink /J <dst> <src>` 挂载至 `tmpDir/web/node_modules`（否则回退 `npm ci`）；**并在 `defer` 清理时严格先 `os.Remove(filepath.Join(tmpDir, "web", "node_modules"))` 卸载联接/符号链接，再执行 `os.RemoveAll(tmpDir)`（绝不误删仓库真实 `node_modules`）**；在 `cmd.Dir = filepath.Join(tmpDir, "web")` 执行 `npm`/`npm.cmd run typecheck` 与 `npm`/`npm.cmd test`，随后在 **`cmd.Dir = tmpDir`** 执行 `go run ./scripts/build-webui.go` 与 `go test -race ./webui/... ./server/...`。
- **严禁触碰的禁区**：
  - 严禁修改任何生产业务逻辑、Actor 状态机、TLA+ 规约或公共 REST/Proto 契约；
  - 严禁让 `tests/e2e/stage17_*_test.go` 依赖宿主 Docker/Podman 或外部网络；
  - 严禁在 `scripts/verify-nib-standalone.go` 中未经卸载链接直接 `RemoveAll` 包含 Windows Junction 的临时目录，严禁污染原工作树。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `tests/e2e/stage17_e2e_rig_test.go` | 共享进程内全栈实验台（多主体、`blob.NewLocalStore`、小容量 `EventJournal`、`webui.NewHandlerFromFS` 与 fake `RuntimeEngine`/`ExecutorPlugin`） |
| Create | `tests/e2e/stage17_universal_platform_e2e_test.go` | 4 个独立顶层 `TestStage17UniversalPlatformE2E_*`（`sofa` Agent、`Job`+Grant、`Service`+`DepOnReady`+混合边、`nerv` 不可重放+多租户/WebUI） |
| Create | `tests/arch/stage17_nib_purity_test.go` | AST 级领域词元零命中扫描、锁定版 `sofa` 兼容白名单（`nib/web/src` 零豁免）与 `nib/contracts/*` 归位校验 |
| Modify | `nib/specgen/gen_memory_machine_test.go` | `L421-450` `fixtureRepoRoot` 向上查 `go.mod` 与 `writeStandaloneFixtureModule` 动态解析模块名及 `sdk/go` 路径 |
| Modify | `nib/worker/executor/process/process_test.go` | `L368-383, L522-535` 独立 `nib` 仓缺失 `./cmd/sofa-executor` 时洁净 `t.Skip` |
| Modify | `nib/server/stage15_three_party_chaos_test.go` | `L647-676` 独立 `nib` 仓缺失 `proofs.lock.json` 时洁净 `t.Skip` |
| Create | `scripts/verify-nib-standalone.go` | `//go:build ignore` 独立 `module github.com/lonegunmanb/nib` 离线拆仓烟测（`sdk/go` replace、`GOPROXY=off`、安全 Junction 清理与双 `cmd.Dir` 校验） |

---

## 3. 实施要点与验收门禁

1. **零外网、零 Docker 与跨平台安全清理铁律**：4 个 E2E 测试函数均须确定性通过且单条 `< 12s`；`stage17_nib_purity_test.go` 必须使用 AST 扫描并锁死 `sofa` 兼容白名单，杜绝新泄漏与误报；`scripts/verify-nib-standalone.go` 必须在 `GOPROXY=off` 下跑通独立 `nib` 仓与 `sdk/go` 全量 `-race` 测试，且在 `RemoveAll(tmpDir)` 前必定先 `os.Remove` 卸载 `web/node_modules` 符号链接/Windows Junction；所有新增 Go 函数满足 `funlen <= 80`、`gocognit <= 30`。
2. **Stage 17 全量总验收命令（全绿即代表 `nib` 达到零代码修改独立拆仓就绪态）**：
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./cmd/hookspurity ./internal/... ./nib/...`
   - `go test -race ./tests/e2e -run TestStage17UniversalPlatformE2E`
   - `go test -race ./tests/arch/...`
   - `go run ./scripts/verify-nib-standalone.go`
   - `npm --prefix nib/web run typecheck && npm --prefix nib/web test && npm --prefix nib/web run build`
   - `SOFA_TLC_MAX_HEAP=1536m SOFA_TLC_WORKERS=2 GOMEMLIMIT=3GiB bash scripts/verify-tla.sh --ci`（Windows PowerShell 等价：`./scripts/verify-tla.ps1`）
   - `go run ./scripts/check-go-quality.go`
