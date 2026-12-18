# 分片 240：完善 Go 独立传声筒薄底座 SDK（`nib/sdk/go`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [stateless-plugin-and-verified-turn-gate-design.md](./stateless-plugin-and-verified-turn-gate-design.md)。
> **所属阶段**：阶段 C（`nib/sdk/` 三语独立传声筒薄底座 SDK 与 `nib harness verify` 黑盒混沌体检）
> **前置依赖**：`234`。
> **工作量预算**：`C=3, B=1, L=0 (扩展 234 新建的独立模块 nib/sdk/go), S=3, G=0 => SWU=7`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在 `234` 新建的零 `sofa`/零 Dapr 独立 Go 模块 `nib/sdk/go` 中，补齐无状态传声筒所需的全部高层原语，使任何 Go 插件（官方 `codex`/`copilot` 或社区独立仓库）只需引入这一个极简模块即可天然遵守“三条传声筒铁律”：
  1. **握手清单与动态宿主命名空间辅助器（`manifest.go`）**：提供 `CapabilitiesBuilder`（锁定 `ProtocolVersion = 2`、启动期自检 `BuiltinToolSpec` 非空/无重名/无 `UNSPECIFIED`）以及 `HostToolNamespace`（解析 `OpenSessionRequest.host_tool_namespace`，默认 `"nib_host"`，统一生成/剥离 `mcp__<ns>__<tool>` 前缀并执行防双重拦截判定，零 `"sofa"` 硬编码）；
  2. **多源保序管道与可挂钩 `Flush` 屏障（`pipe_queue.go`）**：提供泛型 `PipeChannel[T]` 单源 FIFO 投递队列与 `PreFlushHook`（供带外部子进程 stdout 管道的插件如 Codex 注册内核级 stdout 往返栅栏），保证 `PreFlushHook -> 全量 PipeChannel 积压排空 -> FlushAck` 严格按因果顺序完成；
  3. **单流写锁传声筒路由器（`forwarder.go`）**：提供 `TurnForwarder` 封装 `RunTurn` 流单写锁发送、`ObservePreTool` / `ObservePostTool` / `InvokeHostTool` / `EmitEvent` / `EmitModelStepStarted` / `FinishTurn` 关联路由（仅生成 RPC 帧 `hook_call_id`，原样保留底层 `tool_call_id`，为空绝不造假 ID）。
- **严禁触碰的禁区**：
  - `nib/sdk/go` 严禁依赖 `github.com/lonegunmanb/sofa` 或任何 `nib` 服务端包（铁律 3）；
  - 严禁在 SDK 内缓存工具放行结果或编造合成 `tool_call_id`（铁律 6）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/sdk/go/manifest.go` | `CapabilitiesBuilder`、`BuiltinTool` 校验与动态 `HostToolNamespace` 前缀辅助器 |
| Create | `nib/sdk/go/pipe_queue.go` | 泛型单管道保序 `PipeChannel[T]`、`PreFlushHook` 与跨多管道 `DrainBarrier` |
| Create | `nib/sdk/go/forwarder.go` | `TurnForwarder` 单写锁发送、请求/响应路由与自动 `FlushRequest -> FlushAck` 编排 |
| Create | `nib/sdk/go/forwarder_test.go` | 验证 `PreFlushHook` + 双 `PipeChannel` 积压下 `FlushAck` 严格最后发出、空 `tool_call_id` 原样透传与命名空间解析 |

---

## 3. 核心契约与验收标准

1. **三段式因果冲刷顺序**：在 `forwarder_test.go` 中注入慢速 `PreFlushHook`（在此期间再往 `PipeChannel` 推入一条完成帧）并发起 `FlushRequest{f1}`，断言对端接收顺序 100% 为 `PreFlushHook 推入的帧 -> FlushAck{f1}`。
2. **零耦合模块边界**：在 `nib/sdk/go` 目录内独立运行 `go test -race ./...` 与 `go list -m all` 零 `sofa`/零 `dapr` 依赖全绿。
3. **质量门禁**：所有函数 `funlen <= 80`、`gocognit <= 30`；根目录 `go run ./scripts/check-go-quality.go` 全绿。
