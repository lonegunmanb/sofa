# 分片 237：`nib/harness/runtime` 接入 `nib.harness.v2` 单序驱动器、过渡期 `v1_bridge` 与可配二进制前缀

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [stateless-plugin-and-verified-turn-gate-design.md](./stateless-plugin-and-verified-turn-gate-design.md)。
> **所属阶段**：阶段 B（`TurnGate` 纯函数域、单规格双切点 TLC 穷举证明与 `nib` 平滑双协议接线）
> **前置依赖**：`236`。
> **工作量预算**：`C=3, B=2, L=3 (≈2.8k LOC), S=2, G=0 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在保证全仓现有测试桩与未迁移插件 100% 不断代的前提下，为 `nib/harness/runtime` 落地基于 `nib/sdk/go/harnessv2` 的单序回合驱动器与 `Flush` 对账能力，并解除安装器的 `"sofa-harness-"` 硬编码：
  1. **新建 v2 单序流驱动器（`turn_driver_v2.go`）**：对接 `nib/sdk/go`（`NIB_HARNESS_PLUGIN` v2 握手）与 `harnessv2.AgentHarnessClient`；将底层 `stream.Recv()` 独立为专用读取协程（即时匹配唤醒 `FlushAck{flush_id}`，其余帧按序送入有界缓冲通道），由单序分发协程按流到达顺序调用上层钩子，**彻底根除裸 `go func()` 乱序超车，且在 `Flush(ctx)` 或长耗时 Host Tool 执行期间绝不阻塞后续 `PreToolUse` / `PostToolUse` / 第二条 `InvokeHostTool` 的接收与响应**；
  2. **平滑过渡桥（`v1_bridge.go`，仅存活至 `251`）**：当插件二进制或内存测试桩仍返回 v1 握手时，自动走隔离的 `v1_bridge.go` 适配层，确保 `237`–`250` 期间全仓既有单测与未迁移插件的 `-tags integration` 测试 100% 全绿；
  3. **解除插件二进制前缀硬编码**：在 `nib/harness/lock.go` 与 `nib/harness/installer/installer.go` 支持可配置前缀列表（优先探测 `nib-harness-<name>`，自动兼容回退 `sofa-harness-<name>`）。
- **严禁触碰的禁区**：
  - 严禁在 `turn_driver_v2.go` 中对 `PreToolUse` / `PostToolUse` 开启无序并发 goroutine 打乱到达顺序；
  - 严禁在等待 `FlushAck` 时阻塞 `stream.Recv()` 读取协程（铁律 5）；
  - 严禁破坏 `bridge_test.go`、`client_fork_test.go`、`grpc_utf8_test.go` 等现有测试。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/harness/runtime/types.go` | 补充 v2 `BuiltinToolSpec`、`ObservationChannel`、`ModelStepStarted`、`HostToolNamespace` 与 `FlushFunc` 类型定义 |
| Create | `nib/harness/runtime/turn_driver_v2.go` | 实现基于 `nib/sdk/go/harnessv2` 的专用 `Recv` + 单序帧分发器、有界超时 `FlushRequest -> FlushAck` 与非阻塞 HostTool 响应写回 |
| Create | `nib/harness/runtime/v1_bridge.go` | 隔离封装过渡期 v1 `pkg/harnessplugin` 客户端兼容层（标注 `TODO(slice-251): delete`） |
| Modify | `nib/harness/runtime/client.go` | 按握手协议自动路由至 v2 驱动器或 `v1_bridge.go`，暴露 `Capabilities().BuiltinTools` |
| Modify | `nib/harness/lock.go`、`nib/harness/installer/installer.go` | 支持 `nib-harness-` 与 `sofa-harness-` 双前缀探测及可配置 `BinaryPrefix` |
| Create | `nib/harness/runtime/turn_driver_v2_test.go` | 验证 v2 流上 `PostToolUse -> InvokeHostTool` 严格保序、`Flush` 中途穿行 `PreToolUse` 无死锁、并发双 `InvokeHostTool` 正常回包及前缀探测 |

---

## 3. 核心契约与验收标准

1. **高并发混合帧零死锁验证**：`turn_driver_v2_test.go` 在真实 loopback gRPC 流上模拟：① 连续背靠背发送两条 `InvokeHostTool`（不先读响应）；② 在宿主发出 `FlushRequest` 后、插件回 `FlushAck` 前穿插发送 `PreToolUse` 与 `PostToolUse`；断言 `PreToolUseDecision` 即时送达插件、`FlushAck` 正常解除栅栏、两条 `InvokeHostToolResponse` 完整返回。
2. **存量全绿**：`nib/harness/runtime/{bridge_test.go,bridge_integration_test.go,client_fork_test.go,grpc_utf8_test.go}` 无需删改断言即可 100% 通过。
3. **质量门禁**：所有新增函数 `funlen <= 80`、`gocognit <= 30`；`go test -race ./nib/harness/...`、`go run ./cmd/nibboundary ./nib/...` 与 `go run ./scripts/check-go-quality.go` 全绿。
