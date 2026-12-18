# 分片 244：`nib harness verify` 四大混沌压测剧本、双 CLI 挂载与 TypeScript 跨语言真进程验收

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [stateless-plugin-and-verified-turn-gate-design.md](./stateless-plugin-and-verified-turn-gate-design.md)。
> **所属阶段**：阶段 C（`nib/sdk/` 三语独立传声筒薄底座 SDK 与 `nib harness verify` 黑盒混沌体检）
> **前置依赖**：`242`、`243`。
> **工作量预算**：`C=3, B=3, L=1 (cmd/nib 1,074 LOC), S=1, G=2 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在 `243` 的静态审计器与假大模型服务之上补齐阶段二 **4 大混沌时序压测剧本**，挂载 `nib harness verify` 与 `sofa plugin verify` 双 CLI 入口，并用 Go 参考桩与 `242` 的 TypeScript `echo-harness` 完成跨语言真进程端到端验收：
  1. **四大混沌压测剧本（`scenarios.go`、`verifier.go`）**：驱动真实 `nib/session.Runner` + `TurnGateMachine` 对待测插件执行：
     - **剧本 1（同批双并发工具调用）**：假大模型在同一响应并发返回两个内置只读工具调用，验证插件不编造假 ID、不乱序丢帧、两侧配对完整结算；
     - **剧本 2（失败调用紧接屏障 HostTool `Flush` 对账）**：第 1 步触发内置工具失败/预检拒绝，第 2 步立即调用 `requires_non_host_drain = true` 的测试宿主完结工具（使用通用命名空间 `nib_verify`，零 `"sofa"` 硬编码），验证 `FlushRequest -> FlushAck` + `MODEL_STEP_STARTED` 零死锁通关；
     - **剧本 3（只读模式 `ReadOnlyExecDeny` 越权攻击拦截）**：在 `permission_mode = "read_only"` 下假大模型依次尝试调用已注册 `WRITE` 工具、`EXEC` 工具与未在握手清单注册的陌生工具 `unregistered_rogue_tool`，验证插件不私自放行且 `TurnGate` 100% 全部拦死；
     - **剧本 4（慢工具中途 `AbortTurn` 中断）**：工具运行中途宿主调用 `AbortTurn`，验证流快速终止且 `CloseSession` 无孤儿进程；
  2. **双 CLI 挂载**：在 `cmd/nib` 挂载 `nib harness verify <plugin-path> [--skip-llm-chaos] [--provider-type openai|anthropic] [--json]`，在 `internal/cli`（`cmd/sofa`）挂载薄转发命令 `sofa plugin verify`；
  3. **跨语言可移植测试护栏**：在 `verifier_test.go` 中实测 Go 合规插件、故意私自缓存/乱序的坏插件（断言必被剧本揪出），并在检测到宿主已安装 `node` 且已构建 `nib/sdk/typescript` 时自动跨进程实测 `bin/nib-harness-echo`（Windows 自动选 `.cmd`；纯 Go 无 `node` 容器自动 `t.Skip` 并打印提示，绝不破坏无 Node 容器质量门禁，铁律 11）。
- **严禁触碰的禁区**：
  - `nib/harness/verify` 内严禁硬编码 `"sofa_complete_work"`（统一注入通用测试屏障工具如 `verify_complete_task` 设 `RequiresNonHostDrain: true`，铁律 4）；
  - 严禁因容器内无 `node` 导致 `go run ./scripts/check-go-quality.go` 失败（铁律 11）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/harness/verify/scenarios.go`、`nib/harness/verify/verifier.go` | 编排阶段一静态审计 + 阶段二四大混沌剧本与退出码汇总 |
| Create | `nib/harness/verify/verifier_test.go` | Go 合规插件全通测试、私自放行/吞 `Flush` 坏插件检出测试及带环境护栏的 TS `nib-harness-echo` 真进程验收 |
| Modify | `cmd/nib/main.go` | 注册 `nib harness verify` 子命令与命令行标志 |
| Create | `internal/cli/plugin_verify_cmd.go` | 注册 `sofa plugin verify` 薄转发入口（零重复逻辑，100% 委托 `nib/harness/verify`） |

---

## 3. 核心契约与验收标准

1. **TypeScript 跨语言真进程实测通过**：在具备 Node.js 的开发机/CI 上先构建 `nib/sdk/typescript`，运行 `nib harness verify nib/sdk/typescript/bin/nib-harness-echo`（Windows 下 `.cmd`）阶段一 + 阶段二 4 大剧本 100% `PASS`（退出码 `0`）。
2. **坏插件 100% 捕获**：在 `verifier_test.go` 中构造一个在本地私自对陌生工具返回 `allow=true` 而不询问宿主的违规插件，剧本 3 必须准确判定 `FAIL`。
3. **质量门禁**：所有函数 `funlen <= 80`、`gocognit <= 30`；`go run ./cmd/nibboundary ./nib/...`、`go test -race ./nib/harness/verify/... ./cmd/nib/... ./internal/cli/...` 与 `go run ./scripts/check-go-quality.go` 全绿。
