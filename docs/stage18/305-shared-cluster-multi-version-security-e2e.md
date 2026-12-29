# 分片 305：共享 `nib` 集群多版本共存、安全拒止 E2E 与 Stage 18 总验收

> **上位规范**：执行本分片前必须通读 [nib-extraction-readiness-and-versioned-plugins-design.md](./nib-extraction-readiness-and-versioned-plugins-design.md)（§1–§3）。
> **所属阶段**：Stage 18 Track B（Stage 18 终验收片：共享集群多版本共存 + 负向安全测试 + 全量独立拆仓总门禁）
> **前置依赖**：`302`、`304`。
> **工作量预算**：`C=2 (共享 nib 集群多版本共存+跨租户进程隔离 E2E / 白名单+前缀伪造+篡改+越权+离线负向安全测试), B=2 (nib server+registry+worker 多插件多版本端到端边界 + 独立拆仓零跳过总门禁), L=0 (纯新建 E2E 测试，零生产代码修改), S=3 (多版本并发与缓存复验 / 5 类负向安全拒止 / 全量独立拆仓复验), G=2 (跨进程多版本 E2E + verify-nib-standalone.go 全量验收) => SWU=9`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：构建零外网、零 Docker 的确定性 `-race` Stage 18 终验收测试套件（新建 `tests/e2e/stage18_shared_cluster_plugins_e2e_test.go`），完整验证“**先起共享 `nib` 集群，`sofa`（多版本）与 `r42` 共享同一算力池**”的核心场景与安全底线：
  1. **场景 1：`TestStage18SharedCluster_MultiVersionAndTenantIsolation`（共享集群多版本共存、租户进程隔离与缓存复用）**：
     - 启动单个本地 `httptest.NewServer` 模拟离线插件发布仓库，托管带当前平台 `GOOS_GOARCH` 摘要的 3 份确定性可执行插件：`sofa-executor@0.1.0`（支持 `host-helper git-credential`）、`sofa-executor@0.2.0`、`r42-executor@0.1.0`；
     - 启动 1 套共享 `nib server` + `nib worker`（`brand = DefaultNib()`，**零静态 `--executor-plugin`**，仅配 `--allow-executor-source github.com/lonegunmanb/sofa-executor`、`--allow-executor-source github.com/lonegunmanb/r42-executor`、`--allow-host-helper-source git-credential=github.com/lonegunmanb/sofa-executor`）；
     - 并发提交 `ns=sofa`（`0.1.0` 含 `git-credential` HostHelper 调用）、`ns=sofa`（`0.2.0`）、`ns=sofa-b`（同 `0.1.0` 验证跨租户进程 PID 隔离）与 `ns=r42`（`r42-executor@0.1.0`，零 Git 依赖）四路任务；
     - 断言 `ProcessRegistryActor` 成功按 `AllowedExecutorSources` 调度全部动态任务；四路任务隔离完成；二次提交同版本任务命中本地缓存且 mock release server 下载计数不增。
  2. **场景 2：`TestStage18SharedCluster_SecurityFailClosed`（5 类安全底线拒止）**：
     - **未在白名单的 Source 与前缀伪造**：请求 `github.com/evil/fake-executor` 与 `github.com/lonegunmanb-evil/sofa-executor` → 均在调度/准入阶段立刻 Fail-Closed 拒绝，零 HTTP 下载；
     - **平台缺失**：`Assets` 仅包含非本机平台 → Worker 准入阶段立刻 Fail-Closed 拒绝；
     - **SHA-256 篡改（下载期 + 缓存命中期）**：mock server 返回篡改字节或修改已缓存文件 → 校验失败拒绝执行；
     - **越权 HostHelper**：`r42-executor`（仅在 executor 白名单、不在 host-helper 白名单）尝试以自身二进制申请 `HostHelper` → 被独立 `hostHelperPolicy` 拒绝；
     - **离线模式缺失缓存**：`--plugin-offline` 下请求未预热版本 → 返回确定性离线缺失错误，零网络请求。
  3. **Stage 18 终验收总检**：
     - 复验 `nib/` 依然留在当前仓库（未提前物理拆仓），但 `scripts/verify-nib-standalone.go` 全量零跳过通过、`TestStage17NibPurity` 零领域冻结项通过、`nibboundary` 覆盖 `nib/cmd/nib` 零违规。
- **严禁触碰的禁区**：
  - 严禁修改任何生产代码或执行物理拆仓；
  - 严禁单测访问外网或依赖宿主 Docker。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `tests/e2e/stage18_shared_cluster_plugins_e2e_test.go` | 共享 `nib` 集群多版本共存、跨租户 PID 隔离、缓存复用与 5 类安全拒止确定性 E2E |

---

## 3. 实施要点与验收门禁

1. **单测时长约束**：拆分为 2 个独立顶层 `TestStage18SharedCluster_*` 测试函数，确保每条远低于 `scripts/check-go-quality.go` 的 `12s` 单测预算。
2. **Stage 18 全量终验收命令**：
   - `go test -race ./tests/e2e -run TestStage18SharedCluster`
   - `go test -race ./tests/arch/... -v -run TestStage17NibPurity`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./cmd/hookspurity ./internal/... ./nib/...`
   - `go run ./scripts/verify-nib-standalone.go`
   - `go run ./scripts/check-go-quality.go`
