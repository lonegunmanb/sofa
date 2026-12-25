# 阶段十六 Track B 总体设计：`/.sofa` 双安全域挂载收敛（`/.sofa/ro` + `/.sofa/rw` + 去重 `/.sofa/harness/h<i>`）

> **关联 Issue**：[#177](https://github.com/lonegunmanb/sofa/issues/177)
> **切片范围**：`docs/stage16/273-*.md` 至 `docs/stage16/278-*.md`（共 6 个微切片）
> **状态**：权威设计真源（下游 `/speckit-specify`、`/speckit-plan` 与代码实现必须逐字遵守）

---

## 1. 背景与核心问题

containerd 对单个容器 label 强制施加 `4096` 字节硬上限（`ContainerdMountLabelByteLimit = 4096`）。`nerdctl`（以及默认经由 `nerdctl` 驱动的 `katacontainer`、`gvisor`）将全部 bind mount 与 named volume 序列化进单一 `nerdctl/mounts` label 中。

当前共享节点容器（`NodeContainerLayout`）的挂载模型存在两类结构性问题：

1. **固定系统挂载 `O(N)` 膨胀**：单个节点容器挂载 12–18 个独立 `/.sofa/*` 目录（`bundle`、`imports`、`artifacts`、`qc-repros`、`harness/{work,qc,expert1,expert2}`、`skills`、`tools`、`session-store/{work,qc,expert1,expert2}`、`tool-ipc`、`plugin`、`engine-tls`、`prev_epoch`），基础标签即消耗 `3,093 B`–`4,502 B`。
2. **Plan 期预算与 Runtime 期严重漂移**：现网 `ValidateNerdctlMountBudgetForDriver`（`nib/sandbox/spec/mount_budget.go`）只按静态 12–13 个挂载估算，遗漏了：
   - `arbitrator "duo_review"` 新增的 4 个非合并挂载（`expert1`/`expert2` 的 `harness` 与 `session-store`，+950–1,050 B）；
   - Epoch ≥ 2 返工时新增的 `/.sofa/prev_epoch`（+226 B）；
   - 非 Kata 的 `container_nesting` 命名卷及 `Driver:"local"` + 展开后的 `_data` 宿主机路径。
   导致 `katacontainer` + `duo_review` + `prev_epoch` + `nesting` 在运行期达到 **18 个系统挂载 = 4,502 B > 4,096 B**，即使 `writable_paths = nil` 也无法启动。

---

## 2. 架构选型：Hybrid `2 + K` 方案（拒绝将 `harness` 拷入 `sofa-ro`）

### 2.1 方案定义

将共享节点容器的 `/.sofa/*` 体系收敛为 **2 个常量安全域根挂载 + `K` 个按宿主机 `HostDir` 去重的只读插件挂载（`1 <= K <= 4`）**：

| 挂载目标 | 宿主机来源 | 权限模式 | 包含子目录 / 说明 |
| :--- | :--- | :---: | :--- |
| **`/.sofa/ro`** | `<execRoot>/sofa-ro`（宿主机 `0755`） | `:ro` | `bundle/`、`imports/`、`skills/{work,qc,expert1,expert2}/`、`tools/{work,qc,expert1,expert2}/`、`prev_epoch/`、`engine-tls/`（`0711`，仅 3 个客户端 PEM） |
| **`/.sofa/rw`** | `<execRoot>/sofa-rw`（宿主机 `0755`） | `:rw` | `artifacts/`、`qc-repros/`（`0777`）、`session-store/{work,qc,expert1,expert2}/`、`tool-ipc/{work,qc,expert1,expert2}/`（`0711`）、`plugin/`（仅 Linux UDS 模式） |
| **`/.sofa/harness/h<i>`** | 去重后的已验证插件缓存目录 `HostDir` | `:ro` | `i ∈ [0, K-1]`，`K` 为节点 `work`/`qc`/`expert1`/`expert2` 去重后的唯一 `HostDir` 数（常见 `1–2`，上限 `4`） |

> 其余非 `/.sofa/*` 可选挂载保持独立：`/.nib/llm-proxy.sock:ro`（存活宿主机 UDS，不可跨盘拷贝）、嵌套容器命名卷 `/tmp`（及非隔离内核 `/.sofa/engine` socket 卷）、用户 `sandbox.mount`、以及 `/workspace` + `writable_paths` 子挂载 + `/workspace/.git:ro`。

### 2.2 为何不将 `harness` 并入 `<execRoot>/sofa-ro`

1. **安全守卫兼容（防止已发布插件 Fail-Open）**：`plugins/sofa-harness-codex/internal/server/auth.go` 的 `detectContainer()` 依赖 `os.Stat("/.sofa/harness")`、`/.dockerenv`、`/run/.containerenv`。containerd 系运行时（`nerdctl`/`katacontainer`/`gvisor`）既无 `/.dockerenv` 也无 `/run/.containerenv`；若取消 `/.sofa/harness`，已锁定在 `plugins.lock.json` 中的历史插件二进制将误判为 `runtime = "host"` 而绕过容器凭据拦截。保留 `/.sofa/harness/h<i>` 可令 `claude`/`codex` 全部容器守卫零改动保持生效。
2. **避免 500 MiB–1 GiB/epoch 拷贝与 NTFS 小文件风暴**：实测 `linux_amd64` 插件体积为 `sofa-harness-claude`（4,875 文件 / 509.4 MiB）、`sofa-harness-codex`（354.6 MiB）、`sofa-harness-agy`（3,836 文件 / 188.0 MiB）、`sofa-harness-copilot`（147.5 MiB）。一旦 `TempRoot` 与 `~/.sofa/plugins` 跨文件系统（如 Linux `/tmp` `tmpfs` 或 Windows 跨盘），hardlink 触发 `EXDEV` 回退全量拷贝；即使同盘 hardlink 也会污染全局缓存 inode（`cache_trust.go`）并在 NTFS 上触发数千次元数据操作。
3. **字节收益已完全达标**：

| 场景（`hostPathBytes = 110`，含 `/workspace` + `.git`） | 挂载数 | 基础 `LabelBytes` | 可容纳 `writable_paths` 顶层目录数 |
| :--- | :---: | :---: | :---: |
| 现状 `nerdctl`（无 duo / 无 nesting） | 12 | 3,093 B | 4 |
| 现状 `katacontainer` + `duo_review` + `prev_epoch` + `nesting` | 18 | **4,502 B（溢出）** | **0（无法启动）** |
| **新方案 `K=1`（默认同插件）** | 3（Kata+nesting: 4） | **1,105 B**（1,312 B） | **12**（11） |
| **新方案 `K=2`（work/qc 异构）** | 4（Kata+nesting: 5） | **1,353 B**（1,560 B） | **11**（10） |
| **新方案 `K=3`（`duo_review` 典型）** | 5（Kata+nesting: 6） | **1,601 B**（1,808 B） | **10**（9） |
| **新方案 `K=4`（理论极限）** | 6（Kata+nesting: 7） | **1,849 B**（2,056 B） | **9**（8） |

未来在 `/.sofa/ro/<name>` 或 `/.sofa/rw/<name>` 下新增任意共享目录均为 **0 额外挂载、0 额外标签字节**。

---

## 3. 关键安全边界与组件交互设计

### 3.1 宿主机目录权限链（NON-NEGOTIABLE）

- `<execRoot>`：**`0700`**（宿主机多用户隔离）。
- `<execRoot>/sofa-ro` 与 `<execRoot>/sofa-rw`：**`0755`**（严禁 `0700`，否则非 root 容器 UID 无法 traverse 报 `EACCES`；严禁 `0777`，否则容器内非特权进程可在 `/.sofa/rw` 顶层重命名/替换子目录）。
- `<execRoot>/sofa-rw/tool-ipc` 及 `<execRoot>/sofa-rw/tool-ipc/{work,qc,expert1,expert2}`：**`0711`**（仅可穿透不可列举），单次调用目录 `call-<32hex>` 容器模式 `0777`、`HostMode` 下不走 `sofa-rw` 保持 `0700` + Windows `PROTECTED_DACL`。
- `<execRoot>/sofa-rw/qc-repros`：**`0777`**（供容器非 root QC 写入最小复现脚本）。
- `<execRoot>/sofa-ro/engine-tls`：**`0711`**，仅复制 `ca.pem`、`cert.pem`、`key.pem` 三个客户端文件（~8 KiB）；`OuterHostDir`（`0700`）与 `ServerHostDir`（含 `server-key.pem`、`probe-key.pem`）**严禁**放入 `<execRoot>/sofa-ro`。

### 3.2 `ExecRunner` 与去重 `/.sofa/harness/h<i>` 映射

- `ExecContainerRunner`（`nib/harness/runtime/exec_runner.go`）不从 `Entrypoint` 反推角色，角色仅由 `req.Phase -> NodeContainerTarget.Role(req.Phase)` 决定。
- `NodeContainerTarget` 新增 `HarnessMountByRole map[string]string`（如 `{"work": "/.sofa/harness/h0", "qc": "/.sofa/harness/h0", "expert1": "/.sofa/harness/h1"}`），`NodeRoleHarnessEntrypoint` 据此拼接入口路径。
- 宿主机 `HostDir` 去重按 `filepath.Clean(absHostDir)` 稳定排序/按角色首次出现顺序分配 `h0..h(K-1)`，保证确定性（便于测试断言与日志可读性）。

### 3.3 `previous_epoch`、`BundleDir` 与 `captureContainerQCGuard`

- **`prev_epoch`**：`preparePreviousEpochReference`（`internal/worker/runner/previous_epoch.go`）原本即在 `<execRoot>` 下 staging 后原子 `os.Rename`，改为直接 rename 到 `<execRoot>/sofa-ro/prev_epoch`（零拷贝）。
- **`BundleDir`**：外部 `.sofaplan` 解压目录（仅含 KiB 级配置/skills），通过安全 staging 工具（同盘 hardlink + 失败回退 copy，拒绝 symlink）落盘至 `<execRoot>/sofa-ro/bundle`。
- **`captureContainerQCGuard` & `qcReprosGuard`**：与现网一致，容器内 `artifacts`、`qc-repros`、`session-store` 同属 `:rw` 域，由宿主机前后快照与根目录元数据守卫（`withRootMetadata = true`）保证阶段不可篡改性；`imports`、`bundle`、`skills`、`tools`、`prev_epoch`、`engine-tls`、`harness` 由内核 `:ro` 挂载强制 `EROFS`。

### 3.4 `SidecarExecutor`（Stage 11）与独立一次性容器边界

- **`SidecarExecutor` 严禁整挂 `<execRoot>/sofa-rw`**：`SidecarExecutor` 是只读问答容器，必须继续通过 `SessionMountLayout` **单独挂载** `rec.HostSessionStoreDir -> /.sofa/rw/session-store:rw` 与 `rec.ArtifactsDir -> /.sofa/rw/artifacts:ro`，绝不允许将 `sofa-rw` 整体 `:rw` 暴露给只读 sidecar。
- **独立一次性容器（`Merge` gatekeeper、`action "tool"`、`trap "probe"`）**：继续使用 `SessionMountLayout` 按需单目录挂载（仅 3–7 个挂载，远离 4,096 B 限制），但其容器内目标路径统一对齐规范常量（`/.sofa/ro/bundle`、`/.sofa/ro/imports`、`/.sofa/rw/artifacts`、`/.sofa/ro/tools`、`/.sofa/rw/tool-ipc`），使共享的 `RelocateBundleCommandArgs` 与工具执行器路径 100% 一致。

### 3.5 向后兼容策略（存量 `.sofa.hcl` 与历史 `.sofaplan`）

1. **校验器双前缀放行**：`nib/session/path_scope.go`、`internal/tool/ctyvalidator/quote.go`、`internal/plan/skills.go`、`internal/worker/runner/skills.go` 同时接受规范路径（`/.sofa/ro/*`、`/.sofa/rw/*`）与历史路径（`/.sofa/artifacts`、`/.sofa/imports`、`/.sofa/bundle`）。
2. **容器内 Best-Effort 兼容软链**：`NodeContainerBlockingScript` 在启动时若检测到 `/.sofa` 可写（标准 root-USER 镜像如 `golang:1.27`），自动创建 `/.sofa/artifacts -> rw/artifacts`、`/.sofa/imports -> ro/imports`、`/.sofa/bundle -> ro/bundle`、`/.sofa/qc-repros -> rw/qc-repros`、`/.sofa/prev_epoch -> ro/prev_epoch` 软链；对 `USER nonroot` 镜像静默跳过（不阻塞启动），由规范路径环境变量与 prompt 契约兜底。
3. **Plan 期预算精确化**：`internal/planner/mount_budget.go` 根据 worker 配置的 `harness`、`qc.harness`、`arbitrator.expert1/2.harness` 统计去重后的 `K`（未配置 QC/arbitrator 时为 `1`），并计入 `sandbox.ContainerNesting != nil` 的命名卷展开长度，彻底消除 Plan 期与 Runtime 期预算漂移。

---

## 4. 切片规划（`273`–`278`）

| 切片 | 目标 | 依赖 |
| :---: | :--- | :---: |
| `273` | 双安全域路径常量、新旧前缀双兼容校验器与 `mount_budget` 精确建模 | 无 |
| `274` | `nib/sandbox/runtime` 双根挂载引擎、去重 `/.sofa/harness/h<i>` 与 `engine-tls` 客户端隔离落盘 | `273` |
| `275` | 宿主机 `<execRoot>/sofa-{ro,rw}` 目录编排、`stageBundleDir` 与角色宿主机路径收口 | `274` |
| `276` | `NodeContainer` 双根切换、`ExecRunnerSpec.ContainerPluginDir`、节点角色路径与 Plan/Executor 预算切流 | `275` |
| `277` | 规范容器路径全栈切换（`artifact`/`tool`/`SessionMountLayout`/`prompts`/`agy`）与单测对齐 | `276` |
| `278` | Stage 16 Track B 端到端集成验收、权限与安全边界审计及 `docs/hcl-contract.md` 同步 | `277` |
