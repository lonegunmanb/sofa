# 阶段十五（Stage 15）开发总纲：`TaskActor` 与任务分配核心并发协议形式化封锁（`253`–`263`）

> **面向下游开发与 QC Agent 的强制阅读说明（NON-NEGOTIABLE）**：
> - 阶段十五（Stage 15）的唯一目标，是**用形式化方法把 `TaskActor`、`ProcessRegistryActor` 与 `TaskWorker` 在任务分配场景下最容易出并发/时序/安全问题的核心路径彻底覆盖并锁住**（涵盖 GitHub Issue `#84` 全部目标与 Issue `#137`/`#138` 幽灵槽位/跨世代重放防线）。
> - 在为任一切片执行 `/speckit-specify`、`/speckit-plan`、`/speckit-tasks` 或编写代码之前，必须逐字通读本总纲、总体设计真源 [task-dispatch-formal-hardening-design.md](./task-dispatch-formal-hardening-design.md) 以及对应编号分片蓝图（`253`–`263`）。

---

## 一、 十一条 Coding Agent 实施铁律（违反任意一条立即拒绝合入）

1. **严格遵守 `.golangci.yml` 复杂度硬门禁**：所有新增或修改的生产 Go 函数必须满足 **`funlen <= 80`、`gocognit <= 30`**，严禁添加无充分理由的 `//nolint`。
2. **死守 `nib/` 依赖边界（`[NIB001]` / `[NIB002]`）**：`nib/...`（含 `_test.go`）严禁导入 `sofa/internal/...`、`sofa/cmd/...`、`sofa/tools/...` 或 HCL/DAG 工具链；`nib/worker/gen/workerstate/domain` 与 `nib/contracts/workerstate` 必须 100% 落户 `nib/` 内。
3. **死守 `hookspurity`（`HP001`–`HP005`）纯度铁律**：所有 `domain` 包严禁出现 `sync`、`go`、`chan`、`context`、`os`、`net`、`nib/turnrt`、`time.Now()`、`uuid.New()`、包级可变变量或可变 Service 字段；所有时间戳、新生成的 `process_id` 与能力校验结果均由调用方经请求参数传入；`WorkerStateDomain` 必须实现零反射手写 `Clone()`。
4. **死守生成产物零手改与增量指纹验证铁律**：严禁手改任何 `*.gen.go` 与 `verification/tla/generated/*.{tla,cfg}`；日常检查使用 `bash scripts/verify-tla.sh` / `./scripts/verify-tla.ps1`（默认 `--check-lock`），仅在修改规格后用 `--update-lock` 刷新 `proofs.lock.json`；**严禁日常门禁无脑加 `--force` 或 `SOFA_TLA_FORCE=1`**（避免重复重跑 1.16M 状态的 `Publication` 模型）。
5. **死守 `[SPEC001]`–`[SPEC008]` 规格语法与零生产硬编码铁律**：规格文件中严禁使用 `++`/`--`（统一写成 `x = x + 1`）、严禁在 `s.Require(...)` 中直接引用 `//tla:bound` 上界常量、`switch actorspec.Eval[T](...)` 必须穷举全部枚举值且无 `default`；**双端生成的 Action 体内严禁硬编码 `"c1"`/`"c2"` 符号键或 `< 1` 容量常量**（生产侧必须多态、动态且零内存泄漏）。
6. **死守防组合爆炸状态空间红线与防活性假阳性铁律**：`ProcessRegistry <= 500k`、`TaskRegistryCluster <= 800k`、`WorkerState <= 100k`、`TaskWorkerCluster <= 200k`；组合模型 `Spec` **严禁对外部取消/暂停/故障注入动作施加 `WF_vars`**，避免活性属性在缺陷模型上空洞通过。
7. **死守单一控制锁 `w.ctrlMu` 与零锁内 I/O 铁律**：`TaskWorker` 所有控制面端点（`start_task`、`pause_task`、`abort_task`、`enqueue_decision`、`ping`）与 `selfFence`/`removeActive` 必须在同一把 `w.ctrlMu` 内原子执行 `workerstate` 状态机转移并同步 `w.handles`，彻底消除锁外读 `w.ProcessID()` TOCTOU 与双锁窗口；`resolveSecrets`、`startLLMProxy`、`sidecar.CleanupAll`、Dapr RPC 与 `waitForActiveDone` 严禁在 `w.ctrlMu` 内执行。
8. **死守失败路径零密钥/代理/槽位/阻塞泄漏铁律**：`start_task` 在 `resolveSecrets` / `startLLMProxy` 失败或期间被 `selfFence`/`abort_task` 拦截时，必须执行 `RollbackReserve`/退场清理、删除 `w.handles[key]` 并 `close(handle.done)`（杜绝并发 `handlePauseTask` 死等 504）、`resolved.Clear()` 清零密钥、`attempt.Close()` 关闭代理，且绝不启动 `runTask` goroutine；`removeActive` 必须按 `(ProcessID, key)` 双键围栏。
9. **死守负向变异反例非空洞铁律**：每个新增或修改的 TLA+ 模型必须配套 `//go:build formal` 负向变异测试，逐条注入真实缺陷变异并断言 TLC 精确报出目标不变量/活性违背，绝不接受空洞通过的证明。
10. **死守依赖快照与 `deadcode` 零漂移铁律**：凡新增 `nib/` 包或调整 `nib/` 依赖图的切片（`256`–`259`），必须同步运行 `go test ./tests/arch -run TestNibDependencyGraphSnapshot -update` 更新 `tests/arch/testdata/nib_dependency_snapshot.json`，并最小化导出符号以确保 `scripts/check-go-quality.go` 中的 `deadcode` 门禁一次通过。
11. **按片独立闭环交付**：每片严格控制在 `SWU <= 10`，严禁跨片抢跑；每完成一片立即运行本片四维测试、`-race` 与 `go run ./scripts/check-go-quality.go`。

---

## 二、 拓扑依赖图与 SWU 量化工作量预算总表（`253`–`263`，共 11 个微切片）

```mermaid
flowchart LR
    S253["253 ProcessRegistry\n多态世代覆盖不变量与 Ctrl 同步\n(SWU=9)"]
    S254["254 TaskRegistryCluster\n旧世代重放与无幽灵饿死\n(SWU=10)"]
    S255["255 工具链与 CI 扩展\nhookspurity/spec-gen/verify-tla\n(SWU=8)"]
    S256["256 workerstate/domain\n纯域状态机与双账本\n(SWU=9)"]
    S257["257 WorkerState 规格\nturnrt 代码生成与 TLC 证明\n(SWU=10)"]
    S258["258 TaskWorker 切流一\n接单/Fencing/控制去 TOCTOU\n(SWU=10)"]
    S259["259 TaskWorker 切流二\n暂停握手与收口清理\n(SWU=9)"]
    S260["260 specgen task_worker\n组合模式模板与拓扑校验\n(SWU=8)"]
    S261["261 TaskWorkerCluster\n规格、TLC 证明与负向反例\n(SWU=9)"]
    S262["262 跨边界防漂移审计\nTaskActor/Dispatcher/Worker\n(SWU=10)"]
    S263["263 三方真实混沌验收\n安全对抗与 Stage 15 总门禁\n(SWU=9)"]

    S253 --> S254 --> S262
    S255 --> S256 --> S257 --> S258 --> S259 --> S262
    S257 --> S261
    S260 --> S261 --> S262 --> S263
```

### SWU 量化评估总表（全部 `SWU <= 10`，实测存量 LOC 校准，零 `*.go` 通配）

| 切片编号 | 蓝图文档 | 阶段 | C | B | L | S | G | SWU | 等级 | 前置依赖 |
| :---: | :--- | :-: | :-: | :-: | :-: | :-: | :-: | :-: | :-: | :---: |
| **`253`** | [253-registry-superseded-pending-invariant-and-ctrl-sync.md](./253-registry-superseded-pending-invariant-and-ctrl-sync.md) | A | 3 | 1 | 1 | 2 | 2 | **9** | M | 无 |
| **`254`** | [254-task-registry-cluster-stale-gen-replay-and-ghost-drain.md](./254-task-registry-cluster-stale-gen-replay-and-ghost-drain.md) | A | 3 | 1 | 1 | 3 | 2 | **10** | M | `253` |
| **`255`** | [255-tooling-scope-for-nib-worker-domain-and-contracts.md](./255-tooling-scope-for-nib-worker-domain-and-contracts.md) | B | 3 | 3 | 1 | 1 | 0 | **8** | S | 无 |
| **`256`** | [256-worker-state-pure-domain-admission-fencing-and-ledgers.md](./256-worker-state-pure-domain-admission-fencing-and-ledgers.md) | B | 3 | 1 | 1 | 4 | 0 | **9** | M | `255` |
| **`257`** | [257-worker-state-formal-spec-turnrt-codegen-and-tlc-proof.md](./257-worker-state-formal-spec-turnrt-codegen-and-tlc-proof.md) | B | 3 | 2 | 0 | 3 | 2 | **10** | M | `256` |
| **`258`** | [258-task-worker-admission-fencing-and-control-cutover.md](./258-task-worker-admission-fencing-and-control-cutover.md) | B | 3 | 2 | 2 | 3 | 0 | **10** | M | `257` |
| **`259`** | [259-task-worker-pause-handoff-and-settlement-cutover.md](./259-task-worker-pause-handoff-and-settlement-cutover.md) | B | 2 | 2 | 2 | 3 | 0 | **9** | M | `258` |
| **`260`** | [260-specgen-task-worker-compose-pattern-and-topology.md](./260-specgen-task-worker-compose-pattern-and-topology.md) | C | 3 | 2 | 1 | 2 | 0 | **8** | S | 无 |
| **`261`** | [261-task-worker-cluster-spec-tlc-proof-and-negative-controls.md](./261-task-worker-cluster-spec-tlc-proof-and-negative-controls.md) | C | 2 | 2 | 0 | 3 | 2 | **9** | M | `257`, `260` |
| **`262`** | [262-task-actor-dispatcher-boundary-fencing-audit-and-hardening.md](./262-task-actor-dispatcher-boundary-fencing-audit-and-hardening.md) | D | 3 | 2 | 3 | 2 | 0 | **10** | M | `254`, `259`, `261` |
| **`263`** | [263-end-to-end-three-party-chaos-and-formal-final-gate.md](./263-end-to-end-three-party-chaos-and-formal-final-gate.md) | D | 2 | 3 | 0 | 2 | 2 | **9** | M | `262` |

---

## 三、 阶段验收总览（全部 11 片完成后必须满足）

1. **四座形式化堡垒全绿入账**：`ProcessRegistry`、`TaskRegistryCluster`、`TaskWorker`（`WorkerState`）、`TaskWorkerCluster` 全部生成并入账 `verification/tla/generated/proofs.lock.json`，状态数全部落在防爆炸红线以内，且每座堡垒均配有至少 2–4 条可复现真实 bug 的 `//go:build formal` 负向变异反例测试；
2. **零 Model–Implementation Gap**：`ProcessRegistryActor`、`TaskActor` 与 `TaskWorker` 生产代码全部同源绑定或逐边对齐已验证状态机，无锁外读 `ProcessID()` TOCTOU，无双锁竞态，无完成态重试二次执行，无幽灵 `ActiveDrain` 饿死；
3. **质量与架构门禁全绿**：`go run ./cmd/hookspurity ./internal/actor/... ./nib/...`、`go run ./cmd/nibboundary ./nib/...`、`bash scripts/verify-tla.sh`（增量 `--check-lock`）、`go test -race ./nib/worker/... ./nib/actor/task/... ./nib/actor/registry/... ./nib/actor/gen/... ./nib/server/...`、`go test ./tests/arch/...` 与 `go run ./scripts/check-go-quality.go` 全部通过。
