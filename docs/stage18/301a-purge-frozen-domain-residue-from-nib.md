# 分片 301a：清空 `nib/` 中剩余 4 处 `stage17DomainFrozen` 领域词残留

> **上位规范**：执行本分片前必须通读 [nib-extraction-readiness-and-versioned-plugins-design.md](./nib-extraction-readiness-and-versioned-plugins-design.md)（§2）。
> **所属阶段**：Stage 18 Track A（纯度终极清理第 1 片）
> **前置依赖**：无（可与 `299a`–`300` 并行）。
> **工作量预算**：`C=3 (EventGatekeeper* 泛化 / sandbox qc 挂载路径与 ContainerRWQCReprosDir 参数化 / tool_spec quoteCtx 重命名), B=2 (nib/harness/runtime 事件边界 + nib/sandbox 挂载路径边界), L=1 (≈400 LOC 精确局部替换与下游调用点更新), S=2 (sofa 既有日志事件兼容映射 + 容器挂载预算回归), G=0 => SWU=8`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：彻底清空 `tests/arch/stage17_nib_purity_test.go` 中 `stage17DomainFrozen` 的全部 4 个文件残留，使 `nib/` 生产源码达到 **零领域词冻结项**：
  1. **`nib/harness/runtime/types.go` 及 `sofa` 下游调用点**：
     - 将 `EventGatekeeperStart` / `EventGatekeeperResult` / `EventGatekeeperFailure` 泛化为 `EventVerifierStart` / `EventVerifierResult` / `EventVerifierFailure`（保留 `sofa` 侧日志事件类型字符串兼容或显式常量别名，不破坏 `sofa` 既有日志消费与 WebUI）；
     - 同步更新 `internal/worker/runner/{run_attempt_helpers.go,run_phases.go,run_state.go,sofa_worker_executor.go}` 中的全部引用点。
  2. **`nib/sandbox/runtime/spec.go` 与 `nib/sandbox/spec/mount_budget.go` 及 `sofa` 下游调用点**：
     - 移除容器启动脚本、常量 `ContainerRWQCReprosDir` 与挂载预算中硬编码的 `qc-repros`、`/.sofa/qc-repros`、`/.sofa/harness/qc`、`/.sofa/session-store/qc`、`/harness/qc`、`/qc-session-store`；
     - 在 `nib/sandbox` 中改为由通用的 `ExtraSymlinks` / `RoleNames` 驱动符号链接渲染与挂载配额计算；
     - 在 `internal/worker/runner/{node_container.go,node_container_spec.go,prompt_contract.go}` 显式定义 `sofa` 的 `qc` 角色与 `qc-repros` 目录，保持 `sofa` 容器内运行布局字节级不变。
  3. **`nib/tool/runtime/tool_spec.go`**：
     - 将 `VerifyOutput(spec ToolSpecDTO, qc QuoteContext, ...)`（`L54`）中的参数名 `qc` 重命名为语义准确的 `quoteCtx`。
  4. **锁死架构门禁**：
     - 清空 `tests/arch/stage17_nib_purity_test.go` 中的 `stage17DomainFrozen`（空 map），并更新对应单测断言任何新增或回流的领域词均直接失败。
- **严禁触碰的禁区**：
  - 严禁改变 `sofa` 既有容器运行时对 `/.sofa/qc-repros` 或 Gatekeeper 日志事件的外部可观测行为；
  - 严禁本片修改 `nib/brand.Config.WithDefaults()` 默认回退（留给 `301b`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/harness/runtime/types.go` | 将 `EventGatekeeper{Start,Result,Failure}` 泛化为 `EventVerifier{Start,Result,Failure}` |
| Modify | `nib/sandbox/runtime/spec.go` | 移除 `ContainerRWQCReprosDir` 与脚本中 `qc-repros` 硬编码，改由通用 `ExtraSymlinks` 渲染 |
| Modify | `nib/sandbox/spec/mount_budget.go` | 将 `qc` 角色挂载估算项改为按传入通用 `RoleNames` / `ExtraMounts` 动态计算 |
| Modify | `nib/tool/runtime/tool_spec.go` | `VerifyOutput` 参数 `qc QuoteContext` 重命名为 `quoteCtx QuoteContext` |
| Modify | `internal/worker/runner/node_container.go` | 显式注入 `sofa` 的 `qc-repros` 挂载与软链配置 |
| Modify | `internal/worker/runner/node_container_spec.go` | 显式传入 `sofa` `qc` 角色路径与挂载预算参数 |
| Modify | `internal/worker/runner/prompt_contract.go` | 更新原 `ContainerRWQCReprosDir` 引用为 `sofa` 侧常量 |
| Modify | `internal/worker/runner/run_attempt_helpers.go` | 更新原 `EventGatekeeper*` 引用 |
| Modify | `internal/worker/runner/run_phases.go` | 更新原 `EventGatekeeper*` 引用 |
| Modify | `internal/worker/runner/run_state.go` | 更新原 `EventGatekeeper*` 引用 |
| Modify | `internal/worker/runner/sofa_worker_executor.go` | 更新原 `EventGatekeeper*` 引用 |
| Modify | `tests/arch/stage17_nib_purity_test.go` | 清空 `stage17DomainFrozen` 冻结表并更新单元测试 |

---

## 3. 实施要点与验收门禁

1. **零领域冻结**：`TestStage17NibPurity/Go` 输出中不再有任何 `frozen production domain residue` 日志行。
2. **验收命令**：
   - `go test -race ./tests/arch/... -v -run TestStage17NibPurity`
   - `go test -race ./nib/harness/runtime/... ./nib/sandbox/... ./nib/tool/... ./internal/worker/runner/...`
   - `go run ./scripts/check-go-quality.go`
