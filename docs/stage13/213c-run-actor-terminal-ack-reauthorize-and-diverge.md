# 分片 213c：`RunActor` 终态三步 `AckTaskTerminal`、7 天 `RESULT_UNKNOWN` 与 `Gen+1`/`Diverge`

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 G（`sofa` 双模式全面接入：内嵌 `--dev` 与外置 `--nib-endpoint`）
> **前置依赖**：`213b`。
> **工作量预算**：`C=3, B=2, L=1 (≈1.2k LOC), S=3, G=0 => SWU=9`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在 `RunActor` 的终态回收、长故障恢复、仲裁返工与 `Diverge` 路径上彻底落实 `nib` 终态确认与多代/多候选隔离协议：
  1. **死守 `AckTaskTerminal` 三步铁律时序（4.3 节，铁律 6）**：新建 `internal/actor/run/nib_terminal_ack.go`，确保收到终态结果后严格按序执行：① 若下游仍需消费输出制品，先创建 `sofa` 自有 `ArtifactPin` → ② 将终态采纳结果原子持久化写入上层 State Store → ③ 最后才调用 `nib/client.AckTaskTerminal(TaskID, Generation)`；
  2. **7 天超期 `RESULT_UNKNOWN` 裁决**：长故障恢复后调 `GetTask` 返回 `NOT_FOUND` 时，比对原始持久化 `cmd.IssuedAt` 与 `7d - 2*MaxClockSkew`：未超期安全执行 `ReauthorizeSubmit`；已超期确定性转入 `RESULT_UNKNOWN`，严禁自动二次执行；
  3. **仲裁返工 `Generation + 1` 与 `Diverge` 多候选并行**：仲裁/QC 打回返工递增 `Generation + 1` 提交新 `Task`；`Diverge` 为每个候选分支分配独立 `OwnerRef.SubID` 并发提交独立 `TaskSpec`。
- **严禁触碰的禁区**：
  - 严禁颠倒 `AckTaskTerminal` 三步顺序（先发 ACK 再写 State Store 或先发 ACK 再建自有 Pin 均属严重违例，铁律 6）；
  - 严禁超过 7 天窗口后自动重跑任务；
  - 严禁在本片修改 `after_chain` 占槽 Trap（留待 `213d`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `internal/actor/run/nib_terminal_ack.go` | 实现三步 `AckTaskTerminal` 时序编排与 `7d - 2*MaxClockSkew` `RESULT_UNKNOWN` / `ReauthorizeSubmit` 裁决 |
| Modify | `internal/actor/run/run_actor.go` | 接入终态三步确认、返工 `Generation + 1` 提交与长故障恢复裁决 |
| Modify | `internal/actor/run/work_promotion.go` | 适配 `Diverge` 多候选独立 `OwnerRef.SubID` 并发提交与择优晋升 |
| Create | `internal/actor/run/nib_terminal_ack_test.go` | 显式断言三步调用顺序、`7d` 超期进入 `RESULT_UNKNOWN`、返工 `Gen+1` 与 `Diverge` 多 `Task` 隔离 |

---

## 3. 核心契约与验收标准

1. 单元测试通过调用序号断言：`AckTaskTerminal` 严格晚于自有 `ArtifactPin` 创建与 State Store 终态落盘。
2. 超过 `7d - 2*MaxClockSkew` 且 `GetTask == NOT_FOUND` 时确定性进入 `RESULT_UNKNOWN` 且 0 次自动重跑；未超期时执行 `ReauthorizeSubmit`。
3. 门禁验收：`go test ./internal/actor/run/... -run 'TestNibTerminalAck|TestWorkPromotion'` 与 `go run scripts/check-go-quality.go` 全绿。
