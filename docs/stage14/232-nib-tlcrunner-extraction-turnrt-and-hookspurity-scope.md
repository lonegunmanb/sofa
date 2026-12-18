# 分片 232：`tlcrunner` 上收 `nib/`、新建 `nib/turnrt` 异步唤醒内存底座与 `hookspurity` 作用域扩展

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [stateless-plugin-and-verified-turn-gate-design.md](./stateless-plugin-and-verified-turn-gate-design.md)。
> **所属阶段**：阶段 A（`nib` 独立形式化工具链与独立 `nib.harness.v2` 协议基石）
> **前置依赖**：无。
> **工作量预算**：`C=3, B=2, L=1 (≈1.3k LOC: tlcrunner 807 + hookspurity 541), S=2, G=0 => SWU=8`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  让 `nib/` 自身拥有 100% 零外部耦合的形式化检验运行器与纯内存状态机底座：
  1. **上收 `tlcrunner` 至 `nib/tlcrunner`**：将纯标准库实现的 `internal/tlcrunner/{runner.go,smart.go}` 迁入 `nib/tlcrunner/`，在 `internal/tlcrunner/alias_nib.go` 保留薄类型与函数转发别名，使 `nib/` 内部测试可直接调用 `nib/tlcrunner` 而零触碰 `[NIB001]`；
  2. **新建 `nib/turnrt` 纯内存受控运行时底座**：提供零 Dapr / 零 `StateManager` 依赖的 `Machine[TCtrl, TDom]`，持有单锁 `turnMu`、`Effects` 切点解锁/重锁快照刷新、**内置异步单工作协程 `WakeSelf` 队列（彻底消除调用栈同步 `defer drainWakeLoop` 阻塞流读取协程的死锁陷阱）** 以及 `-tags with_tla` NDJSON 状态轨迹输出；
  3. **扩展 `hookspurity` 扫描范围**：更新 `tools/linters/hookspurity/analyzer.go` 的 `isTargetDomainPkg`，纳入 `/nib/session/*/domain` 与 `/nib/harness/*/domain`（`HP001`–`HP005` 零放宽）。
- **严禁触碰的禁区**：
  - `nib/tlcrunner` 与 `nib/turnrt` 严禁导入 `sofa/internal/...`、`dapr/go-sdk` 或 HCL/DAG 库（铁律 2）；
  - 严禁在 `nib/turnrt` 中使用同步阻塞调用方栈帧的 `WakeSelf` 回环（铁律 5）；
  - 严禁破坏 `internal/specgen` 现有 `//go:build formal` 测试套件。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/tlcrunner/runner.go`、`nib/tlcrunner/smart.go` | 自 `internal/tlcrunner` 迁入纯标准库 TLC 容器/宿主机执行器与 `proofs.lock.json` 增量指纹引擎 |
| Create | `nib/tlcrunner/fallback_test.go`、`nib/tlcrunner/smart_test.go` | 同步迁入 `tlcrunner` 单测 |
| Modify | `internal/tlcrunner/runner.go`、`internal/tlcrunner/smart.go` | 替换为指向 `nib/tlcrunner` 的薄类型别名与函数转发（零行为漂移） |
| Modify | `cmd/sofa-spec-gen/main.go` | 切换导入路径至 `github.com/lonegunmanb/sofa/nib/tlcrunner` |
| Create | `nib/turnrt/runtime.go` | 实现 `Machine[TCtrl, TDom]`、切点锁管理、异步单工作协程 `WakeSelf` 调度与优雅 `Close` |
| Create | `nib/turnrt/trace_nop.go`、`nib/turnrt/trace_tla.go` | 默认零开销空追踪与 `-tags with_tla` NDJSON 轨迹输出器 |
| Create | `nib/turnrt/runtime_test.go` | 验证 `WakeSelf` 立即异步返回不阻塞调用方栈帧、`Effects` 切点外部动作交错可见性与并发无竞态 |
| Modify | `tools/linters/hookspurity/analyzer.go`、`analyzer_test.go` | `isTargetDomainPkg` 纳入 `/nib/session/` 与 `/nib/harness/` 下的 `/domain` 包并补正反例测试 |

---

## 3. 核心契约与验收标准

1. **异步 `WakeSelf` 零调用栈阻塞**：在 `nib/turnrt/runtime_test.go` 中构造动作 `A` 调用 `PublishWake("B")`，其中 `B` 的 `Effects` 阻塞等待通道 `ch`；断言 `A` 在 `ch` 未关闭前已在 `<10ms` 内返回，且关闭 `ch` 后 `B` 完整执行完毕，`Machine.Close()` 干净回收后台唤醒协程无泄漏。
2. **形式化工具链零回归**：`./scripts/verify-tla.ps1`（或 `bash scripts/verify-tla.sh`）与 `go run ./cmd/hookspurity ./internal/... ./nib/...` 全绿。
3. **质量门禁**：所有新增函数 `funlen <= 80`、`gocognit <= 30`；`go run ./cmd/nibboundary ./nib/...` 与 `go run ./scripts/check-go-quality.go` 全绿。
