# 分片 238：`nib/session/gates.go` 在途槽位与分级只读门禁切换至 `TurnGateMachine`

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [stateless-plugin-and-verified-turn-gate-design.md](./stateless-plugin-and-verified-turn-gate-design.md)。
> **所属阶段**：阶段 B（`TurnGate` 纯函数域、单规格双切点 TLC 穷举证明与 `nib` 平滑双协议接线）
> **前置依赖**：`237`。
> **工作量预算**：`C=3, B=2, L=3 (gates.go 2,097 LOC), S=2, G=0 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  将 `nib/session/gates.go` 的工具在途预留账本、多通道合并、分级只读拦截与宿主工具排空栅栏全面切换到 `236` 生成并经 TLC 验证的 `TurnGateMachine` 上：
  1. **新建 `nib/session/turn_gate_adapter.go`**：封装 `TurnGateMachine` 的生命周期与 `TurnGateEffects`（对接 `runtime.FlushFunc`、宿主工具实际 Handler 执行与 `WorkspaceProbe` 物理指纹采样），并根据宿主工具元数据映射 `HostToolBarrierPolicy`（终态/存档/暂停/裁决工具映射为 `BARRIER_DRAIN_NON_HOST`，纯只读查询如 `sofa_qc_list_issues` 与留言工具映射为 `BARRIER_NONE`）；
  2. **清理 `nib/session/gates.go` 手写并发账本**：删除 `inFlightNonHost`、`inFlightReadMeta`、`onlyCurrentToolActiveLocked` 等易漏易串台的手写 map，在 `GateControllerConfig` 新增 `BuiltinTools`、`ReadOnlyExecMode` 与 `FlushHook`，将 `PreToolUse`、`PostToolUse`、`STREAM` 事件与 `InvokeHostTool` 统一路由至 `turn_gate_adapter.go`；
  3. **平滑兼容未传 `BuiltinTools` 的存量 v1 测试桩**：当 `ProtocolVersion < 2 && len(BuiltinTools) == 0` 时启用隔离的过渡默认工具分类表（标注 `TODO(slice-251): delete`），而 v2 插件严格执行握手清单白名单 + 未注册陌生工具在 `read_only` 下默认拒绝。
- **严禁触碰的禁区**：
  - **严禁修改或放宽 `session.IsReadOnlyBuiltInTool` 的宿主机本地纯读集合**（Stage 11 `sidecar_executor.go` 宿主机安全边界零退化，铁律 9）；
  - 严禁在 `nib/session` 引入任何 `"git"` 字面量或 `os/exec`（必须继续通过 `git_free_guard_test.go`）；
  - 本片暂不改动 `runner.go` 五阶段装配与 `HANDOFF_DRAINING` 换脑循环细节（留待 `239`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/session/turn_gate_adapter.go` | 桥接 `TurnGateMachine`、`TurnGateEffects`、`ReadOnlyExecMode` 与 `HostToolBarrierPolicy` |
| Modify | `nib/session/gates.go` | 新增 `BuiltinTools`/`ReadOnlyExecMode`/`FlushHook` 配置，删除 `inFlightNonHost` 手写表并委托 `turn_gate_adapter.go` |
| Modify | `nib/session/protocol_tools.go` | 为注册的宿主工具标注通用 `RequiresNonHostDrain` 元属性（避免 `TurnGate` 硬编码工具名） |
| Modify | `nib/session/issues92_94_gates_test.go` | 新增 v2 工具表下陌生未注册工具 `read_only` 默认拒绝、双观察者 `HOOK->PERM(WRITE)` 翻转拦截与 `ReadOnlyExecMode` 单测 |
| Modify | `nib/session/issue82_orphaned_tool_output_test.go`、`issue74_reconcile_test.go` | 验证跨步预检断链经 `Flush` + `MODEL_STEP_STARTED` 自动回收孤儿槽位且同批真实并发工具仍被安全阻断 |

---

## 3. 核心契约与验收标准

1. **非屏障宿主工具零误拦**：当非宿主只读命令仍在途时，调用 `RequiresNonHostDrain == false` 的只读宿主工具（如 `sofa_qc_list_issues`）不被 `"other tool calls are still in flight"` 拒止（仍遵守 `pauseRequested`/`checkpointPending` 同步前门禁）；而调用 `RequiresNonHostDrain == true` 的 `sofa_complete_work` / `sofa_qc_submit_verdict` 严格走 `Flush` + `activeNonHost == 0` 栅栏。
2. **全仓反向依赖测试不断代**：`internal/worker/runner`、`internal/server`、`internal/actor/run` 全部存量测试在过渡默认表保护下 100% 通过。
3. **质量门禁**：所有新增/修改函数 `funlen <= 80`、`gocognit <= 30`；`go test -race ./nib/session/... ./internal/worker/runner/...`、`go run ./cmd/hookspurity ./nib/...`、`go run ./cmd/nibboundary ./nib/...` 与 `go run ./scripts/check-go-quality.go` 全绿。
