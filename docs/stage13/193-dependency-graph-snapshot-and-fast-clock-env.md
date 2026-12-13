# 分片 193：包依赖快照固化与快钟混沌环境变量

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [nib-standalone-scheduler-decoupling-design.md](./nib-standalone-scheduler-decoupling-design.md)。
> **所属阶段**：阶段 A（现有系统测试、依赖图盘点与混沌脚手架基线）
> **前置依赖**：无。

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. 运行 `go list` 解析 `main`（`4737adb`）基线上 `nib/...` 与 `internal/...` 的真实导入图，编写自动化包依赖快照测试，清晰固化哪些 `nib/` 包当前依赖 `golden`/`hcl`/`go-cty`/`nib/plan`/`nib/actor/config` 等待回迁目标，作为阶段 C 无编译死锁剥离的客观基线；
  2. 在 `nib/actor/registry` 与 `nib/actorrt` 中暴露有界快钟环境变量，供阶段 A 混沌套件加速故障探测与重试验证，同时**严格保持所有生产默认常量不变**：
     - `NIB_REGISTRY_HEARTBEAT_INTERVAL`（快钟目标 `400ms`）
     - `NIB_REGISTRY_SUSPECT_TIMEOUT`（快钟目标 `1200ms`）
     - `NIB_REGISTRY_PROBE_INTERVAL`（快钟目标 `400ms`）
     - `NIB_REGISTRY_DEAD_THRESHOLD`（快钟目标 `2`）
     - `NIB_OUTBOX_RETRY_BASE`（快钟目标 `200ms`）
  3. 对上述快钟环境变量施加合理上下界校验与非法值回退（防止负值或零值引发忙等/panic）。
- **严禁触碰的禁区**：
  - 严禁修改任何生产默认超时/重试常量或改变未设置环境变量时的默认行为；
  - 严禁在本片提前搬迁任何包或修改任何 Actor 状态机、调度算法逻辑；
  - 严禁在生产代码中添加 `FAKE_GPU` 等测试后门；
  - 新增函数严格遵守 `.golangci.yml`（`funlen <= 80`、`gocognit <= 30`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `tests/arch/nib_deps_snapshot_test.go`（或仓库既定架构测试目录） | 基于 `go list -json ./nib/... ./internal/...` 固化真实包依赖快照测试 |
| Modify | `nib/actor/registry/*.go` | 暴露有界快钟环境变量 `NIB_REGISTRY_HEARTBEAT_INTERVAL`、`NIB_REGISTRY_SUSPECT_TIMEOUT`、`NIB_REGISTRY_PROBE_INTERVAL`、`NIB_REGISTRY_DEAD_THRESHOLD`（未设置时保持原生产默认值） |
| Modify | `nib/actorrt/*.go` | 暴露有界快钟环境变量 `NIB_OUTBOX_RETRY_BASE`（未设置时保持原生产默认值） |
| Create/Modify | `nib/actor/registry/*_test.go`、`nib/actorrt/*_test.go` | 覆盖环境变量正常覆盖、越界保护与未设置回退默认值的单元测试 |

---

## 3. 核心契约与验收标准

1. 未设置任何 `NIB_*` 快钟环境变量时，`nib/actor/registry` 与 `nib/actorrt` 的所有超时与重试参数与 `4737adb` 100% 一致。
2. 设置快钟环境变量后，参数按有界值生效，且可通过 `go test` 断言边界保护（非法字符串、非正值、超下限/上限值安全处理）。
3. 依赖图快照测试清晰产出并校验当前 `nib/` 对 `golden`/`hcl`/`go-cty` 及旧执行栈的依赖清单。
4. 门禁验收：`go test ./nib/actor/registry/... ./nib/actorrt/...` 与 `go run scripts/check-go-quality.go` 全绿。
