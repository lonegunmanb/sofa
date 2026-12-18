# 阶段十四（Stage 14）开发总纲：面向独立拆仓的 `nib.harness.v2` 无状态传声筒协议、形式化 `TurnGate` 与三语 SDK 体系（`232`–`252`）

> **面向下游开发与 QC Agent 的强制阅读说明（NON-NEGOTIABLE）**：
> - 阶段十四（Stage 14）在根治 Harness 插件多通道时序故障（`#92`、`#93`、`#94`、`#97`）的同时，**一次性摆正 `nib` 独立拆仓与全部插件（`codex`、`claude`、`copilot`、`agy` 及社区插件）各自独立拆仓的物理模块边界**。
> - **核心演进策略**：
>   1. 协议（`nib/proto/nib/harness/v2`）、TLC 检验器（`nib/tlcrunner`）、内存运行时（`nib/turnrt`）、形式化规格（`nib/contracts/turngate`）、三语薄底座 SDK（`nib/sdk/{go,python,typescript}`，其中 `nib/sdk/go` 为独立极简 `go.mod`）与黑盒体检器（`nib/harness/verify`）**100% 落户 `nib/` 树内**；
>   2. `237`–`250` 期间通过临时 `v1_bridge.go` 保证每个微切片全仓编译与集成测试 100% 不断代；先拿 **`codex`（Go 代表，`245`–`246`）** 与 **`claude`（Python 代表，`247`–`248`）** 打样跑通，再迁完 **`copilot`（Go，`249`）** 与 **`agy`（Python，`250`）**，最后在 **`251` 彻底删除 `v1_bridge.go` 并启用 `[NIB003]` 锁死 `nib/` 与各插件的零 `sofa` 依赖边界**！
> - 在为任一切片执行 `/speckit-specify`、`/speckit-plan`、`/speckit-tasks` 或编写代码之前，必须逐字通读本总纲、设计真源 [stateless-plugin-and-verified-turn-gate-design.md](./stateless-plugin-and-verified-turn-gate-design.md) 以及对应编号分片蓝图（`232`–`252`）。

---

## 一、 十二条 Coding Agent 实施铁律（违反任意一条立即拒绝合入）

1. **严格遵守 `.golangci.yml` 复杂度硬门禁**：所有新增或修改的生产 Go 函数必须满足 **`funlen <= 80`、`gocognit <= 30`**，严禁添加无充分理由的 `//nolint`。
2. **死守 `nib/` 独立拆仓三道边界（`[NIB001]` / `[NIB002]` / `[NIB003]`）**：`nib/...` 严禁导入 `sofa/internal/...`、`sofa/cmd/...`、`sofa/tools/...`、HCL/DAG 库或执行 `"git"`；自 `251` 起启用 `[NIB003]` 严禁 `nib/...` 导入 `github.com/lonegunmanb/sofa/...` 下除 `nib/...` 外的任何包（含 `sofa/pkg/...`）。
3. **死守插件独立拆仓零 `sofa` 耦合**：Go 插件（`codex`、`copilot`）的 `go.mod` 只能依赖极简独立模块 `nib/sdk/go`（严禁 `require github.com/lonegunmanb/sofa`）；Python 插件只依赖标准 `.whl` 包 `nib-harness-sdk`；4 个插件严禁再硬编码 `"mcp__sofa__"`、`[mcp_servers.sofa]` 或 `_is_sofa_mcp_tool`（统一读取 `OpenSessionRequest.host_tool_namespace`）。
4. **死守 `TurnGate` 零业务工具名硬编码、零手改、纯度门禁与时序指纹增量验证**：`nib/contracts/turngate/turn_gate_spec.go` 与 `nib/session/gen/turngate/domain` 严禁硬编码 `"sofa_*"` 工具名（一律通过 `HostToolSpec.requires_non_host_drain` 与 `ReadOnlyExecMode` 驱动）；生成文件严禁手改；`domain` 包必过 `cmd/hookspurity`（`HP001`–`HP005`）；**形式化证明验证严格沿用现行 `proofs.lock.json` 增量指纹机制——内存重生成的 `.tla`/`.cfg` 时序签名（`artifact_sha256`）与缓存一致时直接毫秒级 `SKIP`，不重复跑重型 TLC；仅当时序签名或关联规格发生变更时才触发 TLC 重新证明（本地 `--update-lock` 更新锁文件，CI `--check-lock --base-ref` 差量核验，严禁日常门禁无脑加 `--force` 全量重跑）**。
5. **死守 `nib/turnrt` 异步唤醒与双独立单切点 `SingleFlight`**：`runtime=memory` 的跨方法 `WakeSelf` 必须投递至异步单工作协程（严禁在 `OnAdmitHostTool` 调用栈同步执行 `drainWakeLoop` 阻塞 `Recv`）；`OnFlushHostBarrier` 与 `OnRunHostTool` 必须保持为两个独立的单切点 `SingleFlight` 动作。
6. **死守插件“三条传声筒铁律”**：改造后的 4 个插件内部①严禁维护工具在途账本、双观察者缓存或本地 `read_only` 黑名单；②底层无 ID 时 `tool_call_id` 必须传 `""`（严禁造 `hook-tc-*` 假 ID），且钩子与事件流 `arguments_json` 必须经同一会话脱敏器脱敏；③单管道经 `PipeChannel` / `AsyncPipeQueue` 保序转发（Codex `Flush` 必须先跑 `app-server` JSON-RPC stdout 栅栏往返再排空 `s.notes`）。
7. **死守三级配对 Tier-1 短路优先与零跨参偷占**：`tool_call_id` 精确命中 `bound_ids` 必须在任何参数解析前直接短路返回；跨通道无 ID 配对必须同时支持 `string`/`[]string` 命令剥壳归一、相对路径归一与 `ModifiedArgumentsJson` 改写前后双指纹绑定；主语非空且不等时严禁跨槽偷占。
8. **死守四条件精准孤儿回收与零物理 `Sleep` 盲猜**：仅当 `FlushAck` 返回且槽位同时满足 `Approved && ExpectsStreamStart && !StreamStarted && ApprovedStep < ModelStepSeq` 时方可自动回收为预检断链孤儿；`MODEL_STEP_STARTED` 严禁对子代理事件或 `ASSISTANT_USAGE` 触发。
9. **死守分级 `ReadOnlyExecMode` 与 Stage 11 宿主机 Sidecar 白名单**：`WorkerRunner` 的 QC / Arbitrator 及只读容器 Sidecar 传 `ReadOnlyExecAllow`（保障容器与 `hostQC` 浅克隆内正常跑 `go test`/`git diff`，同时硬拦一切 `WRITE` 与未注册 `UNSPECIFIED` 工具）；Stage 11 `sidecarHostPreToolUseHook` 宿主机只读硬白名单零放宽。
10. **死守 `go-plugin` 跨语言 AutoMTLS 五项硬指标**：三语 SDK 统一强制 **RSA-4096** 服务端证书、兼容 ECDSA P-521 客户端证书、注册 `grpc.health.v1` 服务名 **`"plugin"`**（严禁写成 `"agent_harness"`）、实现 `GRPCController/Shutdown`、握手证书 DER Base64 **剥离末尾 `=` 填充**，并在握手后将 `stdout` 重定向至 `stderr` 且擦除 `PLUGIN_*` / Cookie 环境变量。
11. **死守跨平台与无 Node 容器测试可移植性**：TypeScript 参考插件必须同时生成 POSIX 包装脚本与 Windows `.cmd` 启动器；Go 单测在检测到容器环境未安装 `node` 时优雅 `t.Skip` TS 跨进程子测试，绝不弄挂纯 Go 质量容器。
12. **按片独立闭环交付**：每片严格控制在 `SWU <= 11`，严禁跨片抢跑，每完成一片立即运行本片门禁与 `go run ./scripts/check-go-quality.go`。

---

## 二、 拓扑依赖图与 SWU 量化工作量预算总表（`232`–`252`，共 21 个微切片）

```mermaid
flowchart LR
    S232["232 tlcrunner 上收\n& turnrt/hookspurity (SWU=8)"]
    S233["233 specgen 内存后端\n& probe 修复/CI (SWU=10)"]
    S234["234 nib.harness.v2 proto\n& nib/sdk/go 独立模块 (SWU=9)"]
    S235["235 turngate/domain\n纯函数域 (SWU=10)"]
    S236["236 TurnGate 单规格\n双切点 TLC 证明 (SWU=10)"]
    S237["237 runtime v2 驱动\n& v1 过渡桥 (SWU=10)"]
    S238["238 gates.go 槽位与\n只读门禁切 TurnGate (SWU=10)"]
    S239["239 换脑/预算与 runner\n五阶段接线 (SWU=10)"]
    S240["240 Go 传声筒 SDK\nnib/sdk/go (SWU=7)"]
    S241["241 Python 传声筒 SDK\nnib/sdk/python (SWU=7)"]
    S242["242 TS 传声筒 SDK\nnib/sdk/typescript (SWU=8)"]
    S243["243 verify 静态审计\n& 双协议假 LLM (SWU=8)"]
    S244["244 verify 四混沌剧本\n& nib/sofa 双 CLI (SWU=10)"]
    S245["245 打样一: Codex 去 sofa\n& 无状态传声筒 (SWU=11)"]
    S246["246 Codex fakecodex\n& verify 混沌验收 (SWU=8)"]
    S247["247 Python SDK 离线\nwheel 独立打包支持 (SWU=8)"]
    S248["248 打样二: Claude\n无状态化 & verify (SWU=11)"]
    S249["249 全量一: Copilot 去 sofa\n& 根除假 ID (SWU=10)"]
    S250["250 全量二: AGY 无状态化\n& 根除双观察缓存 (SWU=10)"]
    S251["251 删除 v1 过渡桥\n& 启用 [NIB003] (SWU=10)"]
    S252["252 社区插件开发指南\n& 五插件总验收 (SWU=9)"]

    S232 --> S233 --> S236
    S232 --> S235
    S234 --> S235 --> S236 --> S237 --> S238 --> S239
    S234 --> S240
    S234 --> S241
    S234 --> S242
    S239 --> S243
    S240 --> S243 --> S244
    S242 --> S244
    S240 --> S245
    S244 --> S245 --> S246 --> S249
    S241 --> S247 --> S248 --> S250
    S244 --> S248
    S249 --> S251
    S250 --> S251 --> S252
```

### SWU 量化评估总表（全部 `SWU <= 11`，实测存量 LOC 校准，零 `*.go` 通配）

| 切片编号 | 蓝图文档 | 阶段 | C | B | L | S | G | SWU | 等级 | 前置依赖 |
| :---: | :--- | :-: | :-: | :-: | :-: | :-: | :-: | :-: | :-: | :---: |
| **`232`** | [232-nib-tlcrunner-extraction-turnrt-and-hookspurity-scope.md](./232-nib-tlcrunner-extraction-turnrt-and-hookspurity-scope.md) | A | 3 | 2 | 1 | 2 | 0 | **8** | S | 无 |
| **`233`** | [233-specgen-memory-backend-probe-fix-and-ci-discovery.md](./233-specgen-memory-backend-probe-fix-and-ci-discovery.md) | A | 3 | 2 | 2 | 1 | 2 | **10** | M | `232` |
| **`234`** | [234-nib-harness-v2-proto-and-standalone-go-sdk-module.md](./234-nib-harness-v2-proto-and-standalone-go-sdk-module.md) | A | 3 | 2 | 1 | 1 | 2 | **9** | M | 无 |
| **`235`** | [235-turn-gate-pure-domain-classification-and-subject-matching.md](./235-turn-gate-pure-domain-classification-and-subject-matching.md) | B | 3 | 1 | 1 | 5 | 0 | **10** | M | `232`, `234` |
| **`236`** | [236-turn-gate-formal-spec-and-tlc-verification.md](./236-turn-gate-formal-spec-and-tlc-verification.md) | B | 3 | 2 | 0 | 3 | 2 | **10** | M | `233`, `235` |
| **`237`** | [237-nib-harness-runtime-v2-driver-and-transitional-v1-bridge.md](./237-nib-harness-runtime-v2-driver-and-transitional-v1-bridge.md) | B | 3 | 2 | 3 | 2 | 0 | **10** | M | `236` |
| **`238`** | [238-nib-session-gates-slot-and-readonly-cutover-to-turn-gate.md](./238-nib-session-gates-slot-and-readonly-cutover-to-turn-gate.md) | B | 3 | 2 | 3 | 2 | 0 | **10** | M | `237` |
| **`239`** | [239-nib-session-handoff-budget-and-runner-five-phase-wiring.md](./239-nib-session-handoff-budget-and-runner-five-phase-wiring.md) | B | 3 | 2 | 3 | 2 | 0 | **10** | M | `238` |
| **`240`** | [240-go-thin-forwarder-sdk-in-nib-sdk-go.md](./240-go-thin-forwarder-sdk-in-nib-sdk-go.md) | C | 3 | 1 | 0 | 3 | 0 | **7** | S | `234` |
| **`241`** | [241-python-thin-forwarder-sdk-in-nib-sdk-python.md](./241-python-thin-forwarder-sdk-in-nib-sdk-python.md) | C | 3 | 2 | 0 | 2 | 0 | **7** | S | `234` |
| **`242`** | [242-typescript-thin-forwarder-sdk-in-nib-sdk-typescript.md](./242-typescript-thin-forwarder-sdk-in-nib-sdk-typescript.md) | C | 3 | 2 | 0 | 3 | 0 | **8** | S | `234` |
| **`243`** | [243-nib-harness-verify-static-audit-and-mock-llm-server.md](./243-nib-harness-verify-static-audit-and-mock-llm-server.md) | C | 3 | 2 | 0 | 3 | 0 | **8** | S | `239`, `240` |
| **`244`** | [244-nib-harness-verify-chaos-scenarios-and-dual-cli.md](./244-nib-harness-verify-chaos-scenarios-and-dual-cli.md) | C | 3 | 3 | 1 | 1 | 2 | **10** | M | `242`, `243` |
| **`245`** | [245-pilot-codex-decouple-from-sofa-and-stateless-forwarder.md](./245-pilot-codex-decouple-from-sofa-and-stateless-forwarder.md) | D | 3 | 2 | 3 | 3 | 0 | **11** | M | `240`, `244` |
| **`246`** | [246-pilot-codex-chaos-fakecodex-and-verify-acceptance.md](./246-pilot-codex-chaos-fakecodex-and-verify-acceptance.md) | D | 2 | 2 | 1 | 1 | 2 | **8** | S | `245` |
| **`247`** | [247-python-sdk-wheel-bundler-for-standalone-plugins.md](./247-python-sdk-wheel-bundler-for-standalone-plugins.md) | D | 2 | 2 | 2 | 2 | 0 | **8** | S | `241` |
| **`248`** | [248-pilot-claude-stateless-forwarder-and-verify-acceptance.md](./248-pilot-claude-stateless-forwarder-and-verify-acceptance.md) | D | 3 | 2 | 3 | 1 | 2 | **11** | M | `244`, `247` |
| **`249`** | [249-migrate-copilot-decouple-from-sofa-and-stateless-forwarder.md](./249-migrate-copilot-decouple-from-sofa-and-stateless-forwarder.md) | E | 3 | 2 | 3 | 2 | 0 | **10** | M | `246` |
| **`250`** | [250-migrate-agy-stateless-forwarder-and-dual-observer-closure.md](./250-migrate-agy-stateless-forwarder-and-dual-observer-closure.md) | E | 3 | 2 | 3 | 2 | 0 | **10** | M | `248` |
| **`251`** | [251-remove-v1-compat-bridge-and-lock-nib003-standalone-boundary.md](./251-remove-v1-compat-bridge-and-lock-nib003-standalone-boundary.md) | E | 3 | 2 | 3 | 2 | 0 | **10** | M | `249`, `250` |
| **`252`** | [252-community-plugin-guide-tla-trace-regression-and-final-gate.md](./252-community-plugin-guide-tla-trace-regression-and-final-gate.md) | E | 3 | 2 | 1 | 1 | 2 | **9** | M | `251` |
