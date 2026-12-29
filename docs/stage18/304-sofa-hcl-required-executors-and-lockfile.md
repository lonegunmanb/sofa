# 分片 304：`sofa` HCL 声明式版本配置与 `executors.lock.json` 锁定透传

> **上位规范**：执行本分片前必须通读 [nib-extraction-readiness-and-versioned-plugins-design.md](./nib-extraction-readiness-and-versioned-plugins-design.md)（§1、§3.3）。
> **所属阶段**：Stage 18 Track B（共享集群版本化插件体系第 4 片：`sofa` 控制面接线）
> **前置依赖**：`303c`。
> **工作量预算**：`C=3 (internal/planner 解析 sofa { required_executors } HCL 块 / internal/project 锁定多平台 executors.lock.json / internal/plan/archive.go 打包与 nib_task_bridge.go 透传), B=2 (sofa HCL+plan 归档边界 + nib/model.TaskSpec 提交边界), L=1 (增量扩展 internal/planner、internal/project、internal/plan), S=2 (独立 executors.lock.json 零冲突 + lockfile 缺失/版本不匹配 fail-closed 与缺省零配置兼容), G=0 => SWU=8`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：在 `sofa` 真实控制面包中落地类似 Terraform / `nerv` 的声明式执行器版本配置，使用独立的 **`executors.lock.json`**（彻底规避与 `nib/harness/lock.go` 所拥有的 `plugins.lock.json` 双写覆盖冲突），由 `sofa init` 解析浮动 semver 并锁定多平台摘要，在 `plan` / `apply` 时将不可变 `model.PluginRef` 透传给共享 `nib` 集群：
  1. **支持 `sofa` HCL 声明式配置（新建 `internal/planner/sofa_executors.go`，修改 `internal/planner/config.go`）**：
     - 支持顶层 `sofa { required_executors { sofa = { source = "github.com/lonegunmanb/sofa-executor", version = "~> 0.1.0" } } }` 块；
     - 未声明该块时 100% 保持既有行为（静态默认执行器，零破坏存量 `.sofa.hcl` 项目）。
  2. **`sofa init` 解析与独立 `executors.lock.json` 锁定（新建 `internal/project/executor_lock.go`，修改 `internal/project/project.go`）**：
     - 在 `internal/project/project.go`（与既有 `lockProjectPlugins` 并列）调用 `lockProjectExecutors`，使用 `hashicorp/go-version` 将 semver 约束解析为精确版本，并写入独立的 `executors.lock.json`（含多平台 `linux_amd64`、`linux_arm64`、`darwin_arm64`、`windows_amd64` 的 `SHA256`、`URL` 与 `BinaryName`）；
     - `sofa plan` 校验 `executors.lock.json` 存在且满足 HCL 约束（缺失或约束不匹配时 Fail-Closed 提示运行 `sofa init`）。
  3. **`.sofaplan` 归档与 `RunActor` 透传（`internal/plan/archive.go`、`internal/actor/run/nib_task_bridge.go`）**：
     - 在 `internal/plan/archive.go`（`Manifest` / `ArchiveSource` / `LoadedArchive`）打包锁定的 `executors.lock.json`；
     - 在 `internal/actor/run/nib_task_bridge.go` 构造 `model.TaskSpec` 提交给 `SubmitTask(ctx, spec, opts)` 时，填充 `spec.ExecutorRef` 以及 `spec.HostHelperRefs["git-credential"]`（指向同一锁定的多平台 `sofa-executor` `model.PluginRef`）。
- **严禁触碰的禁区**：
  - 严禁修改 `nib/` 下任何包（本片 100% 位于 `sofa` 侧 `internal/`）；
  - 严禁写入或破坏 `nib/harness/lock.go` 拥有的 `plugins.lock.json` schema；
  - 严禁把浮动 semver 透传给 `nib`，严禁单测访问外网（通过注入 mock release resolver 测完所有分支）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `internal/planner/sofa_executors.go` | 解析与校验顶层 `sofa { required_executors { ... } }` HCL 块 |
| Modify | `internal/planner/config.go` | 在计划配置装配中接入 `sofa` 顶层块声明 |
| Create | `internal/project/executor_lock.go` | 独立 `executors.lock.json` 读写、多平台资产锁定、semver 校验与 `model.PluginRef` 转换 |
| Create | `internal/project/executor_lock_test.go` | 覆盖多平台锁定、浮动约束拒止、lockfile 缺失/不匹配与零配置兼容单测 |
| Modify | `internal/project/project.go` | 在初始化/校验流中并列调用 `lockProjectExecutors`（不触碰 `plugins.lock.json`） |
| Modify | `internal/plan/archive.go` | 在 `.sofaplan` `Manifest`/`ArchiveSource`/`LoadedArchive` 中随包携带 `executors.lock.json` |
| Modify | `internal/actor/run/nib_task_bridge.go` | 构造 `model.TaskSpec` 时填充不可变 `ExecutorRef` 与 `HostHelperRefs["git-credential"]` |

---

## 3. 实施要点与验收门禁

1. **零双写冲突**：单测必须验证同时存在 `plugins.lock.json` 与 `executors.lock.json` 时，重写 `plugins.lock.json` 绝不影响 `executors.lock.json`。
2. **验收命令**：
   - `go test -race ./internal/planner/... ./internal/project/... ./internal/plan/... ./internal/actor/run/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
