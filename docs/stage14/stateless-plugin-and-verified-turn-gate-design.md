# 阶段十四（Stage 14）总体架构设计：面向独立拆仓的 `nib.harness.v2` 无状态传声筒协议、形式化 `TurnGate` 状态机与三语 SDK 体系

## 1. 背景与核心设计哲学（大白话总览）

在近期的大规模运行中，Harness 插件连续暴露出多起跨通道时序与竞态故障：
- **Issue `#93`（Copilot）**：钩子通道没有调用 ID，插件自造 `hook-tc-*` 假 ID 排盲队列，并发两个 `bash` 时先跑完的 `#1` 把仍在写文件的 `#2` 的在途预留偷占掉，导致工作树变更漏检、只读桶永不回血；
- **Issue `#94`（AGY）**：钩子（不含 `kind`）比权限弹窗（含 `kind="edit"`）先到，插件本地缓存误放行并投毒，击穿 QC 只读隔离且造成配额双扣；
- **Issue `#97`（Codex）**：`PreToolUse` 放行后工具在预检阶段直接失败，底层不发 `item/completed` 也不发 `PostToolUse`，在途预留永久泄漏，把 `80% HANDOFF_DRAINING` 换脑和 `sofa_complete_work` 全部卡死；同时跨管道的 `callHostTool` 抢跑在 `s.notes` 里的 `item/completed` 之前。

与此同时，架构演进明确要求：**未来 `nib/` 将物理拆分为完全独立的开源项目，所有官方插件（`codex`、`claude`、`copilot`、`agy`）及第三方社区插件也将各自拆分为独立仓库**，既服务 `sofa`，也服务 `r42` 等任意下游系统。

为此，Stage 14 确立两大顶层支柱：

### 支柱一：“插件只做无脑传声筒，`nib` 做唯一经 TLA+ 证明的大脑”
1. **复杂时序 100% 收归 `nib/session/gen/turngate`**：复用 `nib/specgen` 从同一份受限 Go 规格 `nib/contracts/turngate/turn_gate_spec.go` 同时生成纯内存 Go 状态机与 `TurnGate.tla`，由 TLC 模型检验器穷举所有乱序、重复、缺 ID、预检静默断链与并发交错。
2. **社区与官方插件只需守住“三条傻瓜铁律”**：
   - **铁律一（不记账、不缓存、不私自放行/拦截）**：不管底层 CLI 从哪张嘴（`HOOK` / `STREAM` / `PERMISSION`）冒出事件，贴上通道标签原样报给 `nib`；不在插件内写去重缓存或 `read_only` 黑名单。
   - **铁律二（不编造假 ID 硬凑配对）**：底层有原生 ID 就填 `tool_call_id`，没有就传空字符串 `""` 并带上统一脱敏后的原始 `arguments_json`，绝不编造 `hook-tc-*` 假 ID 排队列瞎猜。
   - **铁律三（单管道保序转发，诚实响应 `FlushRequest -> FlushAck`）**：同一读取源（如同一 stdout 管道）读到的消息严格按序发给 `nib`，不许每读一条就新开裸线程乱序抢跑；收到 `FlushRequest` 时，把各读取管道（含子进程 stdout 栅栏）当前积压的数据吐干净后再回 `FlushAck`。

### 支柱二：100% 面向独立拆仓的零反向依赖拓扑
1. **彻底斩断 `nib -> sofa` 反向引用（`[NIB003]`）**：
   - 协议真源迁入 `nib/proto/nib/harness/v2/harness.proto`（`package nib.harness.v2`），TLC 运行器上收至 `nib/tlcrunner`，形式化规格落户 `nib/contracts/turngate/`；
   - 三语官方传声筒薄底座 SDK 统一落户 `nib/sdk/{go,python,typescript}`，其中 **`nib/sdk/go` 拥有自己独立的极简 `go.mod`（仅依赖 `grpc`、`protobuf`、`go-plugin`，零 `sofa` 依赖、零 Dapr 依赖）**；
   - 收官切片启用 `[NIB003]` 门禁，禁止 `nib/...` 导入 `github.com/lonegunmanb/sofa/...` 下除 `nib/...` 外的任何路径（包括旧 `sofa/pkg/...`）。
2. **插件 100% 去 `sofa` 硬编码**：
   - `plugins/sofa-harness-{codex,copilot}/go.mod` 移除 `require github.com/lonegunmanb/sofa`，仅依赖极简 `nib/sdk/go`；Python 插件仅依赖标准 `.whl` 包 `nib-harness-sdk`；
   - 通过 `OpenSessionRequest.host_tool_namespace`（默认 `"nib_host"`）动态注入宿主工具桥接命名空间，彻底消灭 4 个插件中写死的 `"mcp__sofa__"`、`[mcp_servers.sofa]`、`_is_sofa_mcp_tool`（顺带修复用户配置名为 `"sofa"` 的外部 MCP Server 被静默吞掉的缺陷）；
   - `TurnGate` 通过 `HostToolSpec` 上的通用属性 **`barrier_policy`（`BARRIER_NONE` vs `BARRIER_DRAIN_NON_HOST`）** 决定是否排空非宿主工具，内部**零 `"sofa_*"` 工具名硬编码**。

---

## 2. 总体架构与独立拆仓依赖方向图

```mermaid
flowchart TD
    subgraph Plugins["独立插件仓库群 (Go / Python / TypeScript / Rust ...)"]
        Codex["codex 插件 (Go)"]
        Copilot["copilot 插件 (Go)"]
        Claude["claude 插件 (Python)"]
        AGY["agy 插件 (Python)"]
        Community["第三方社区插件 (TS / Py / Go / ...)"]
    end

    subgraph NibSDK["nib/sdk 独立轻量传声筒 SDK (零 sofa / 零 Dapr 依赖)"]
        GoSDK["nib/sdk/go (独立 go.mod)"]
        PySDK["nib/sdk/python (nib-harness-sdk .whl)"]
        TSSDK["nib/sdk/typescript (@nib/harness-sdk .tgz)"]
    end

    subgraph NibCore["nib 独立工作面核心 (零 Git / 零 HCL / [NIB001]-[NIB003])"]
        RT["nib/harness/runtime (专用 Recv + 单序帧驱动)"]
        TG["nib/session/gen/turngate (specgen runtime=memory + TLC 证明)"]
        DOM["turngate/domain (hookspurity HP001-HP005 纯函数)"]
        Verify["nib/harness/verify (nib harness verify 黑盒混沌体检)"]
        RT --> TG --> DOM
        Verify --> RT
    end

    subgraph Upper["上层编排系统"]
        Sofa["sofa (DAG / HCL / Git)"]
        R42["r42 / 其他外部宿主"]
    end

    Codex --> GoSDK
    Copilot --> GoSDK
    Claude --> PySDK
    AGY --> PySDK
    Community --> TSSDK
    NibCore --> GoSDK
    Sofa --> NibCore
    R42 --> NibCore
```

---

## 3. `nib.harness.v2` 协议核心契约（`nib/proto/nib/harness/v2/harness.proto`）

### 3.1 启动握手工具清单与 `expects_stream_start` 契约

```protobuf
enum ToolCategory {
  TOOL_CATEGORY_UNSPECIFIED = 0;
  TOOL_CATEGORY_READ = 1;  // 纯读取内置工具
  TOOL_CATEGORY_WRITE = 2; // 写文件/改工作树工具
  TOOL_CATEGORY_EXEC = 3;  // 命令执行工具
  TOOL_CATEGORY_META = 4;  // 纯会话内待办/进度草稿工具（不改磁盘，有界免扣只读桶）
}

message BuiltinToolSpec {
  string name = 1;                   // 内置工具名
  ToolCategory category = 2;         // 必填，禁止为 UNSPECIFIED
  repeated string path_arg_keys = 3; // 参数 JSON 中承载路径的键名列表（供 FactLedger 与主语提取）
  // 仅当底层同一串行流既对该工具稳定发出 TOOL_EXECUTION_START 又发出 MODEL_STEP_STARTED 时置 true
  // （如 Codex 的 shell/apply_patch/web_search/mcp__* 及 Copilot 主工具；Codex write_stdin、Claude、AGY 置 false）
  bool expects_stream_start = 4;
}
```

- `GetCapabilitiesResponse` 携带 `uint32 protocol_version = 3`（固定为 `2`）与 `repeated BuiltinToolSpec builtin_tools = 12`。
- `OpenSessionRequest` 新增 `string host_tool_namespace = 23`（为空时 SDK 默认取 `"nib_host"`，生成 `mcp__<namespace>__<tool>` 桥接前缀）。
- `HostToolSpec` 新增 `bool requires_non_host_drain = 4`（标记终态/存档/暂停/裁决类宿主工具需要先排空在途普通工具；纯查询/留言类宿主工具为 `false`，无需阻塞等待）。

### 3.2 多通道原始观测与主会话步骤开始信号

- `ObservationChannel`：`OBSERVATION_CHANNEL_HOOK = 1`、`OBSERVATION_CHANNEL_STREAM = 2`、`OBSERVATION_CHANNEL_PERMISSION = 3`。
- `PreToolUseRequest`：保留 `hook_call_id = 1`（仅用于 RPC 响应路由）、`tool_call_id = 2`（底层原生 ID，无则必须传 `""`）、`tool_name = 3`、`arguments_json = 4`（经插件会话脱敏器统一脱敏）、`tool_category = 5`（承载运行时现场提示，如 ACP `kind="edit" -> WRITE`）、`command_preview = 6`，新增 `ObservationChannel channel = 7`、`string subagent_id = 8`。
- `PostToolUseRequest`：在既有 `1..8` 字段（含 `succeeded`、`exit_code`、`has_exit_code`）后追加 `ObservationChannel channel = 9`、`string subagent_id = 10`、`bytes arguments_json = 11`（无原生 ID 的钩子回传脱敏参数供跨通道配对）。
- `SessionEventKind`：新增 **`SESSION_EVENT_KIND_MODEL_STEP_STARTED = 18`**，**严格仅在主会话（Root Thread/Agent，过滤一切子代理事件）开启新一轮模型生成步骤的起始时刻触发**（严禁在 `ASSISTANT_USAGE` 或步骤末尾的 `ASSISTANT_MESSAGE` 触发！）：
  - Codex：主线程 `item/started(type == "reasoning" | "agentMessage")`；
  - Copilot：非子代理 `*sdk.AssistantTurnStartData`；
  - Claude：主会话（`parent_tool_use_id is None`）新 `AssistantMessage` 起始。

### 3.3 跨管道因果冲刷原语（`FlushRequest -> FlushAck`）

- `HostTurnFrame.flush_request = 5` (`FlushRequest{flush_id}`) 与 `PluginTurnFrame.flush_ack = 6` (`FlushAck{flush_id}`)。
- **跨进程管道冲刷要求**：
  - 进程内多异步源：SDK `TurnForwarder` 自动向所有已注册 `PipeChannel` / `AsyncPipeQueue` 注入屏障令牌，排空已入队帧后返回；
  - 带常驻子进程 stdout 管道的插件（如 Codex `app-server`）：插件注册 `PreFlushHook` 执行一次轻量 JSON-RPC 往返栅栏（`app-server` 在同一 `stdout` 管道串行输出响应，物理冲刷内核管道中排在前面的所有 `item/completed` 行）-> 排空 `s.notes` -> 排空 `PipeChannel` -> 回复 `FlushAck`。

---

## 4. `nib` 纯内存形式化工具链与 `TurnGate` 核心设计

### 4.1 `nib/tlcrunner` + `nib/turnrt` + `specgen`（`runtime=memory`）自包含闭环

1. **`nib/tlcrunner` 上收与增量时序指纹缓存复用（与现行 Actor 验证 100% 同构）**：
   - 将纯标准库实现的 `tlcrunner` 迁入 `nib/tlcrunner`，使 `nib/specgen` 可直接运行 `//go:build formal` TLC 负向控制测试而不触碰 `sofa/internal/`（100% 遵守 `[NIB001]`）；
   - **完全沿用现行 `proofs.lock.json` 增量指纹缓存机制**：每次门禁先在内存极速重生成 `TurnGate.tla`/`.cfg` 与 `turn_gate_machine.gen.go` 并计算 LF 归一化 `artifact_sha256`（即状态机时序签名）。**若时序签名与 `proofs.lock.json` 缓存一致且关联规格/生成文件未变动（例如仅修改 `turngate/domain` 纯算法或迁移外围插件），直接 `SKIP (proofs.lock.json fingerprint matched)` 毫秒级跳过容器化 TLC，绝不重复核验；一旦时序签名或规格发生任何变化，`--check-lock` 立即阻断并仅对受影响模型重新执行 TLC 穷举证明（本地 `--update-lock` 更新缓存，CI `--base-ref` 差量重证）**。
2. **修复 `gen_tla.go` `discoverProbeChannel()` 历史陷阱**：删除 `nib/specgen/gen_tla.go:622-629` 中“无 `*Nonce` 字段时盲抓第一个数值型 `map` 当探针通道”的回退分支（仅匹配显式 `*Nonce` 后缀，现有全部 Actor 规格零影响）。
3. **`nib/turnrt` 异步单工作协程 `WakeSelf`（防同步调用栈自死锁）**：
   - 在 Dapr Actor 独立回环模式下，`gen_go.go` 的 `defer a.drainWakeLoop(ctx)` 会在调用方当前栈帧同步跑完 `SingleFlight`；若在 `RunTurn` 流读取/分发路径同步执行 `Flush()`，会阻塞后续帧进入状态机造成死锁。
   - 因此 `nib/turnrt.Machine` 内置轻量**单工作协程异步唤醒队列**：`OnAdmitHostTool` 微秒级入队并触发异步 `WakeSelf` 后立即返回，底层专用 `stream.Recv()` 读取协程与单序事件分发协程继续畅通无阻地处理后续 `PreToolUse`、`PostToolUse`、并发第二条 `InvokeHostTool` 及 `FlushAck`！
4. **单规格双独立单切点 `SingleFlight`（免改 `gen_compose.go`）**：
   - `nib/specgen/gen_tla.go` 对单规格的所有 `//sofa:rpc` 入口动作天然在 `Next` 中对有限请求域做存在量词非确定性析取（`\E req \in ReqDom : Action(req)`），本身就等价于一个可任意乱序、重复、缺 ID、静默吞掉 `PostToolUse` 的最坏对抗性 CLI 环境，**无需触碰 `gen_compose.go` 的硬编码双 Actor 模板**。
   - 遵循 `gen_tla.go`“单个 `SingleFlight` 仅含一个 `Effects` 切点”的铁律，将需要排空的宿主工具拆分为 **`OnAdmitHostTool`（非阻塞入 `PendingHostTools` 队列） -> `OnFlushHostBarrier`（单切点 `eff.Flush()`） -> `OnRunHostTool`（单切点 `eff.ExecuteHostTool()`）**，让 TLC 完整穷举 `FlushAck` 与 `ExecuteHostTool` 之间的所有并发帧交错！

### 4.2 三级无偷占跨通道配对（全面覆盖 Codex / Copilot / Claude / AGY 真实载荷差异）

1. **第一级（Tier-1：原生 `tool_call_id` 短路优先，先于一切参数计算）**：
   - 只要输入 `tool_call_id != ""` 且命中某个在途槽位的 `bound_ids`，**立即命中返回，绝不计算或比对参数**（天然兼容全部 4 个插件 `TOOL_EXECUTION_COMPLETE` 不带 `arguments_json`、以及 Claude 对超大 `TOOL_EXECUTION_START.arguments_json` 做长度截断的真实行为）。
2. **第二级（Tier-2：跨通道异构 ID / 缺省 ID 的 `(EffectiveCategory, CanonicalToolFamily, PrimarySubjectKey)` 匹配）**：
   - **`EXEC` 主语提取**：同时支持字符串与 `[]string` 数组格式的 `command`/`cmd` 字段，并在 `nib` 侧统一执行 `sh` / `bash` / `powershell` / `pwsh` `-c` / `-lc` / `-Command` 剥壳归一（消除 Codex `hook.go` 已剥壳字符串 vs `item/started` 未剥壳数组的不对称）；
   - **`READ` / `WRITE` 主语提取**：从握手注册的 `path_arg_keys`、`apply_patch` 补丁头（`*** Update/Add/Delete File:`）及 `changes[].path` 提取目标路径集合，并统一相对 `session_working_dir` 规范化（消除 `/workspace/a.go` vs `a.go` 差异）；
   - **`META` / `MCP` / `web_search` 主语提取**：结合规范化工具族名（如 `mcp__<server>__<tool>`、`web_search` 提取 `query`）与经同一会话脱敏器脱敏后的规范化 JSON SHA-256；
   - **`ModifiedArgumentsJson` 双指纹绑定**：当 `TurnGate` 在 `PreToolUseDecision` 返回改写后的参数 `A'` 时，当场把 `SubjectKey(A)` 与 `SubjectKey(A')` 同时绑入该槽位（彻底解决 Copilot 改写参数后 `OnPostToolUse(id="", args=A')` 失配问题）；
   - **空主语 `STREAM_START` 唯一同族回退**：当 `STREAM_START` 暂未携带主语（如部分 Codex `fileChange` 在 `item/completed` 才填 `Changes`），仅当同 `(EffectiveCategory, CanonicalToolFamily)` 下恰好只存在唯一 1 个未绑定 `STREAM` 的在途槽位时才合并；**凡主语非空且不相等，绝对禁止跨槽偷占！**

### 4.3 孤儿死账精准回收条件与分级 `ReadOnlyExecMode`

1. **防误杀孤儿回收条件**：
   在 `OnFlushHostBarrier` 收到 `FlushAck` 后，**仅当槽位同时满足以下 4 个条件**时，才自动判定为预检静默失败（`ABANDONED_PRE_EXEC`）并回滚配额销账：
   $$\text{Approved} \land \text{ExpectsStreamStart} \land \neg\text{StreamStarted} \land (\text{ApprovedStep} < \text{ModelStepSeq})$$
   - 任何已发出 `TOOL_EXECUTION_START`（`StreamStarted == true`）的真实运行中工具、任何不发流启动事件的工具（如 Codex `write_stdin`、Claude、AGY，`ExpectsStreamStart == false`）、以及当前同一步骤（`ApprovedStep == ModelStepSeq`）的并发工具，**绝不会被误回收**！
2. **分级 `ReadOnlyExecMode`（兼容容器/宿主机 QC `go test` 与独立只读安全防线）**：
   - 在生产架构中，容器模式 QC 共享读写 `/workspace` 并由宿主 `captureContainerQCGuard` 做前后快照篡改校验；宿主机模式 QC 运行在一次性浅克隆 `hostQC` 中并由 `hostQC.verifyIsolation()` 校验；两者均需运行 `git diff` 与 `go test ./...`（`TOOL_CATEGORY_EXEC`）。
   - 因此 `GateControllerConfig` 提供显式 `ReadOnlyExecMode`：
     - `ReadOnlyExecAllow`：供具备外层文件系统防篡改护栏的 `WorkerRunner` QC、仲裁 `expert1`/`expert2` 及只读挂载容器 Sidecar 使用——放行 `EXEC`，同时**硬拦截一切 `WRITE` 工具、未在 `GetCapabilities.builtin_tools` 注册的 `UNSPECIFIED` 陌生工具及非白名单外部 MCP 工具**；
     - `ReadOnlyExecDeny`（默认）与 `ReadOnlyExecPureReadOnly`：供无外层快照护栏的独立 `nib` 只读会话及 `nib harness verify` 越权攻击剧本使用。

---

## 5. 三语独立 SDK（`nib/sdk/`）线协议硬规范与平滑切换策略

1. **`hashicorp/go-plugin` AutoMTLS 跨语言五项硬指标（`nib/sdk/{go,python,typescript}` 统一内置）**：
   - 服务端动态证书强制 **RSA-4096**，客户端校验兼容 `go-plugin` 生成的 **ECDSA P-521** 客户端证书；
   - `grpc.health.v1.Health` 必须注册服务名 **`"plugin"`**（及 `""`）为 `SERVING`（`go-plugin` `Ping()` 硬编码查询 `"plugin"`，严禁错填 `"agent_harness"`）；
   - 实现 `/plugin.GRPCController/Shutdown` 以支持无残留优雅停机；
   - 握手单行 `<core>|<app>|<unix/tcp>|<addr>|grpc|<server_cert_der_b64>` 中的 `<server_cert_der_b64>` **必须剥离末尾 `=` 填充（Unpadded RawStd Base64）**；写出握手行后立即执行 `ScrubPluginEnv()` 并将 `stdout` 重定向至 `stderr`；
   - 同时支持 `PLUGIN_UNIX_SOCKET_DIR` 与容器端口转发模式（无 Unix Socket 目录且 `PLUGIN_MIN_PORT == PLUGIN_MAX_PORT` 时绑定 `0.0.0.0:<port>`）。
2. **零断代平滑演进 -> 收官彻底清零 v1**：
   - 在 `237`–`250` 迁移期间，`nib/harness/runtime` 保留薄过渡桥 `v1_bridge.go` 兼容存量测试桩与尚未轮到迁移的插件，确保**每一个微切片合入时全仓单测与 `-tags integration` 100% 全绿**；
   - 在 `251` 全部 4 个官方插件与测试桩升级至 `nib/sdk/*` v2 后，**彻底删除 `v1_bridge.go`、开启强制 `ProtocolVersion == 2` 并锁死 `[NIB003]` 独立拆仓门禁**，不留任何历史包袱。
