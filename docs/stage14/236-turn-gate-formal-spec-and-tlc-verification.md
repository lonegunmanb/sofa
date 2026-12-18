# 分片 236：编写 `nib/contracts/turngate/turn_gate_spec.go` 单规格双切点状态机并通过 TLC 穷举证明

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [stateless-plugin-and-verified-turn-gate-design.md](./stateless-plugin-and-verified-turn-gate-design.md)。
> **所属阶段**：阶段 B（`TurnGate` 纯函数域、单规格双切点 TLC 穷举证明与 `nib` 平滑双协议接线）
> **前置依赖**：`233`、`235`。
> **工作量预算**：`C=3, B=2, L=0 (全新规格与生成包), S=3, G=2 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在 `nib/contracts/turngate/turn_gate_spec.go` 编写零 `"sofa_*"` 耦合的单规格 `TurnGate`（`runtime=memory`），利用 `gen_tla.go` 原生开放环境存在量词穷举任意乱序/重复/缺 ID/静默断链 CLI 信号，编译生成 `nib/session/gen/turngate` 并通过 TLC 数学证明：
  1. **遵循单切点铁律建模完整回合生命周期**：
     - 观测入口：`OnObservePre`（支持 `HOOK`/`PERMISSION` 双通道合并与从严 `Deny` 翻转）、`OnObserveStreamStart`、`OnObserveStreamComplete`、`OnObservePost`、`OnObserveModelStep`（使用 `ctrl.ModelStepSeq = ctrl.ModelStepSeq + 1` 配合 `//tla:bound MaxModelStepSeq = 2`）、`OnTurnResult`；
     - 宿主工具队列与**双独立单切点 `SingleFlight` 管线**（彻底规避双切点折叠与并发 `InvokeHostTool` 合并丢单）：
       - `OnAdmitHostTool`：非阻塞入队 `ctrl.PendingHostTools` FIFO；若队首 `requires_drain == false` 直接 `s.WakeSelf("RunHostTool", ...)`，否则置 `HostPhase = "NEED_FLUSH"` 并 `s.WakeSelf("FlushHostBarrier", ...)`；
       - `OnFlushHostBarrier`（`s.SingleFlight()`，唯一切点 `eff.Flush()`）：冲刷返回后按四条件回收 `ABANDONED_PRE_EXEC` 孤儿槽位；若仍有真实同批在途非宿主工具则直接向队首请求返回 `"other tool calls are still in flight"` 拒止并继续调度队列下一项，否则推进至 `"READY_TO_EXEC"` 并 `s.WakeSelf("RunHostTool", ...)`；
       - `OnRunHostTool`（`s.SingleFlight()`，唯一切点 `eff.ExecuteHostTool(...)`）：执行宿主工具并在满足 `handoff_checkpoint_ready && active_non_host == 0` 时置位换脑抢占标志，弹出队首后按需唤醒下一项；
  2. **TLC 穷举验证五条核心性质并锁入 `proofs.lock.json`**：`Inv_NoReservationStealing`、`Inv_DualObserverMonotonicDeny`、`Inv_AtMostOnceQuotaCharge`、`Inv_HostToolCausalBarrier`、`Live_OrphanReclaimAndHandoffProgress`；
  3. 在 `nib/specgen/formal_turn_gate_test.go`（直接调用 `nib/tlcrunner`，零 `[NIB001]` 违规）编写 `//go:build formal` 负向变异测试。
- **严禁触碰的禁区**：
  - 严禁手改 `nib/session/gen/turngate/*.gen.go` 或 `verification/tla/generated/TurnGate.*`（铁律 4）；
  - 严禁在同一 `SingleFlight` 函数内放置两个 `Effects` 调用（铁律 5）；
  - 严禁在规格中使用 `++` 语句或在 `s.Require` 中引用 `//tla:bound` 上界标识符（遵守 `[SPEC007]`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/contracts/turngate/turn_gate_spec.go` | `TurnGate`（`runtime=memory`）状态机动作、双单切点宿主工具管线与五条 `Inv_*`/`Live_*` 规约 |
| Regenerate | `nib/session/gen/turngate/domain_iface.gen.go`、`turn_gate_machine.gen.go` | 由 `cmd/sofa-spec-gen` 自动生成生产内存状态机代码 |
| Create | `nib/session/gen/turngate/service.go` | 连接 `235` `domain` 纯函数实现生成的 `TurnGateDomainLogic` 接口 |
| Create | `nib/session/gen/turngate/machine_test.go` | 验证双并发 `InvokeHostTool` 排队不丢单、`Flush` 期间并发 `PreToolUse` 不死锁与四条件孤儿回收 |
| Regenerate | `verification/tla/generated/TurnGate.tla`、`TurnGate.cfg`、`proofs.lock.json` | 生成 TLA+ 模型并通过容器化 TLC 穷举锁入指纹账本 |
| Create | `nib/specgen/formal_turn_gate_test.go` | `//go:build formal` 负向控制测试：注入跨参偷占与跳过 `Flush` 变异断言 TLC 必抓出反例 |

---

## 3. 核心契约与验收标准

1. **并发 `InvokeHostTool` + 中途 `PreToolUse` 无死锁验证**：在 `machine_test.go` 中连续并发投递两条 `OnAdmitHostTool`（`call-par-a`、`call-par-b`），并在 `eff.Flush()` 阻塞期间并发调用 `OnObservePre` 与 `OnObservePost`，断言 `OnObservePre` 立即返回裁决、两条 Host Tool 均被顺序执行且无一被合并丢弃。
2. **增量时序签名缓存与重证双路径全绿**：
   - 首次或修改 `turn_gate_spec.go` 时序后：执行 `./scripts/verify-tla.ps1 -UpdateLock`（仅对新增/指纹变更的 `TurnGate` 运行容器化 TLC 证明，未改动的存量 Actor 模型自动命中缓存 `SKIP`）并写入 `proofs.lock.json`；
   - 未改动时序再次执行 `./scripts/verify-tla.ps1`（默认 `--check-lock`）：`TurnGate` 命中 `artifact_sha256` 缓存直接毫秒级 `SKIP`，不重复拉起 TLC；若故意手改规格或 `.gen.go` 导致时序签名漂移而不更新锁，`--check-lock` 必报错阻断；
   - 负向控制测试 `go test -tags formal ./nib/specgen/... -run TestFormalTurnGate -count=1`（仅在 `-tags formal` 下运行）全绿。
3. **质量门禁**：`go run ./cmd/hookspurity ./nib/...`、`go run ./cmd/nibboundary ./nib/...`、`go test -race ./nib/session/gen/turngate/...` 与 `go run ./scripts/check-go-quality.go` 全绿。
