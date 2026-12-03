# 阶段五（Stage 5）开发总纲：`sandbox { container_nesting { ... } }` 隔离嵌套容器引擎

> **面向开发与 QC Agent 的强制阅读说明**：
> 阶段五包含 **3 个按序递进的单职责微切片（`042`–`044`）**，所有设计分支已通过 `/grill-me` 冻结。在为任一切片执行 `/speckit-specify`、`/speckit-plan`、`/speckit-tasks` 或编写代码之前，**必须完整阅读本总纲及对应编号的分片蓝图**，严格按文档给定的包路径、接口签名、安全不变量与 Red → Green TDD 用例落地，**严禁自行发明替代架构或合并多个分片**。

---

## 1. `/grill-me` 冻结的 7 条核心设计契约

1. **显式 `container_nesting {}` 嵌套块与智能默认值**：
   - 在 `sandbox "<name>"` 内支持至多 1 个可选 `container_nesting` 嵌套块（最简只需写 `container_nesting {}`）：
     - `runtime`（可选字符串）：`"podman"` 或 `"docker"`；省略时自动跟随外层 `sandbox.runtime`（外层 `"podman"` / `"nerdctl"` → `"podman"`，外层 `"docker"` → `"docker"`）；
     - `image`（可选字符串）：省略时按有效内层 `runtime` 取官方默认镜像（`"podman"` → `"quay.io/podman/stable:v5.4"`，`"docker"` → `"docker:27-dind-rootless"`）；
     - `privileged`（可选布尔值，默认 `true`）：仅作用于隔离 Sidecar 容器（`true` 传 `--privileged` 保证跨 WSL2/macOS/Linux 开箱可用；`false` 降级为 `--device /dev/fuse` + 必要 `--security-opt`，供加固 Linux rootful 节点避免暴露宿主机块设备）；**Worker / Gatekeeper / QC 主容器始终保持 100% 无特权**；
     - `startup_timeout`（可选时长字符串，默认 `"45s"`）：Sidecar 就绪探针最大等待时间；
     - `registry_mirror`（可选字符串，须为合法 `http://` 或 `https://` URL）：为 Sidecar 配置跨节点镜像拉取代理，不挂载任何宿主机缓存目录；
     - `resources`（至多 1 个嵌套块 `{ cpus, memory }`）：独立限制 Sidecar 资源。
2. **外层 `sandbox.runtime` 兼容矩阵与 Plan 期快速失败门禁**：
   - `container_nesting {}` 当前仅支持外层 `runtime` 为 `"podman"`、`"docker"`、`"nerdctl"`；
   - 当外层 `runtime == "host"` 或 `runtime == "kirk"` 时，必须在 **Plan 期（`SandboxConfig.Validate()`）直接拦截报错**（`host` 本机已直连宿主 CLI；`kirk` MicroVM 在专用适配器落地前提前暴露不兼容）。
3. **Kubernetes Pod 模型共享网络命名空间（`localhost:<port>` 零配置直通）**：
   - 先启动 Sidecar 容器承载外层 `sandbox.network`（以及 Agent 会话所需的 `-p 127.0.0.1::19500` 端口发布），就绪后再以 `--network=container:<sidecar>` 启动主容器（`Work` / `Gatekeeper` / `QC` / `external_tool`）；
   - 主容器与 Sidecar 共享 `127.0.0.1` 回环网卡（PID、IPC、Mount 命名空间与特权仍严格分离），使 `podman run -p 5432:5432` 与 `testcontainers` 在主容器内直连 `localhost:<port>` 原生跑通，且 `container_nesting` 无需重复声明 `network` 字段。
4. **原生 Linux 命名卷承载 Socket 与共享 `/tmp`（跨 Windows/macOS/Linux 一致可用）**：
   - 通过 `<runtime> volume create` 创建两个一次性 Linux 原生命名卷并同时挂载进主容器与 Sidecar：
     - Socket 卷（挂载于 `/.sofa/engine`）：承载 `unix:///.sofa/engine/engine.sock`，彻底规避 Windows WSL2 `drvfs`/`9p` 与 macOS VirtioFS 宿主机目录无法 `bind()` `AF_UNIX` 套接字的限制，且零 TCP 端口暴露；
     - 共享临时卷（同路径挂载于 `/tmp`）：保证 `t.TempDir()` 等 `/tmp/...` 路径在主容器与 Sidecar 守护进程中指向同一原生 `ext4` 文件系统；
   - 当有效内层 `runtime == "podman"` 时，向主容器自动注入 `CONTAINER_HOST=unix:///.sofa/engine/engine.sock`、`DOCKER_HOST=unix:///.sofa/engine/engine.sock` 与 `TESTCONTAINERS_RYUK_DISABLED=true`；当有效内层 `runtime == "docker"` 时，注入 `DOCKER_HOST=unix:///.sofa/engine/engine.sock`。
5. **按需启用宿主私有 `trusted-repo` + `--no-hardlinks` 独立工作区副本（守住 `.git` 账本与 `-v $(pwd):/app` 全兼容）**：
   - **未开启 `container_nesting` 时**：保持现有单目录工作区，零额外拷贝开销；
   - **开启 `container_nesting` 时**：
     - 宿主维护永不挂入任何容器的私有可信仓 `<execRoot>/trusted-repo`；
     - 为 Work 与每轮 Gatekeeper/QC 分别使用本地 `--no-local --no-hardlinks` 克隆出带真实完整分支历史（保留 `BaseSHA..HEAD` 提交链，绝不使用截断历史的 `--depth=1`）的 `<execRoot>/work-workspace` 与 `<execRoot>/qc-workspace-r<n>`，并同路径挂载至主容器和 Sidecar 的 `/workspace`（主容器仍带 `.git:ro`）；
     - 这样主容器、Sidecar 及第 3 层内嵌子容器（`podman run -v $(pwd):/app ...`）均可正常读写 `/workspace` 并执行 `git log`、`git diff <base>..HEAD` 与 `go build`（含 `-buildvcs=auto`）；
     - 每次 `sofa_checkpoint` 与 `sofa_complete_work` 时，宿主仅将 `work-workspace` 中非 `.git/`、非 `.sofa/` 的工作树文件同步回 `trusted-repo`，在未被任何容器触碰过的 `trusted-repo` 上执行 `FindUnauthorizedPaths` 强校验（违规即回滚双侧目录）与检查点提交，随后将新提交快进同步回 `work-workspace` 以保持其 `git status` 干净。
6. **Work 跨返工轮次复用镜像存储卷 vs Gatekeeper / QC 每次全新干净 Sidecar**：
   - 同一节点单次 Epoch 执行期内，为 `Work` 阶段分配一个节点级镜像存储命名卷 `sofa-work-store-<id>`（挂载至 Sidecar 的 `/var/lib/containers` 或 `/home/rootless/.local/share/docker`），使第 2、3 轮返工无需重复 `pull`/`build` 基础镜像，节点执行结束时统一销毁；
   - 每个 `Gatekeeper` 与每轮 `QC` 均启动**不挂载 `sofa-work-store`** 的全新干净 Sidecar，彻底阻断 Work 通过预埋同名假镜像或残留容器欺骗门禁与独立 QC。
7. **自动追加运行时系统提示词（承接 `041`）**：
   - 当会话绑定的 `sandbox` 启用了 `container_nesting` 时，`prompt_contract.go` 自动在 Work 与 QC 的 `SystemPrompt` 中追加嵌套容器环境说明（预连接的 `CONTAINER_HOST`/`DOCKER_HOST`、共享 `/workspace` 与 `/tmp` 挂载语义，以及 `localhost:<port>` 端口直通说明）。

---

## 2. 阶段五微切片索引（含 P0 最高优先级 Bugfix 与 `042`–`055`）

> **P0 最高优先级阻塞修复（须在推进 `048b`–`055` 之前优先完成）**：

| 编号 | 状态 | 设计文档 | 核心交付物 | 前置依赖 |
| :--- | :--- | :--- | :--- | :--- |
| **bugfix-merge-conflict-retry-ref-alignment** | ✅ 已完成 (`84e9109`) | [bugfix-merge-conflict-retry-ref-alignment.md](./bugfix-merge-conflict-retry-ref-alignment.md) | **P0**：修复增量合并冲突打回重跑（`MergeStatusReworkSource`）时 `prepareWorkerDispatchLocked` 覆写 `BasedSource` 导致 `pinned sha` 与 fetched 分支不匹配的 bug，并建立 `RunActor`/`NodeActor` `(BasedSource, BaseSHA)` 原子对齐与级联清空不变量 | `045`–`048a` |
| **bugfix-harness-observability-and-hang-prevention** | ✅ 已完成 (`b61038b`) | [bugfix-harness-observability-and-hang-prevention.md](./bugfix-harness-observability-and-hang-prevention.md) | **P0**：(A) 插件 `stderr`/`hclog` 持久落盘与警告透传；(B) `sofa server` 启用默认 `10m` `StallTimeout`；(C) 宿主 `sess.Close` 硬超时与 `copilot` 插件 `Stop()` 兜底；(D) `StallWatchdog` 在 `Abort` 超时后强制取消单轮 `turnCtx` | `038`–`048a` |
| **bugfix-post-qc-squash-work-branch** | ✅ 已完成 (`ead5908`) | [bugfix-post-qc-squash-work-branch.md](./bugfix-post-qc-squash-work-branch.md) | **P0**：QC 通过后、推送 `work_branch`（及后续 `merge`）前，使用纯 plumbing `git commit-tree` 将 `baseSHA..HEAD` 的多笔 `sofa(ckpt)` 提交确定性 squash 为单一提交（保留原 checkpoint 分支不可变、零改动透传 `baseSHA`） | `044`–`048a` |
| **bugfix-checkpoint-threshold-50-calls-or-20m** | ✅ 已完成 (`b551306`) | [bugfix-checkpoint-threshold-50-calls-or-20m.md](./bugfix-checkpoint-threshold-50-calls-or-20m.md) | **P0**：强制 `sofa_checkpoint` 触发改为累计 **50 次业务工具调用** 或 **20 分钟** 先到先得，每次写日记后双重置，并支持 `checkpoint_every_tool_calls` / `checkpoint_interval` HCL 配置 | `047` |
| **feature-qc-severity-and-review-ledger** | ✅ 已完成 (`c12a5be`) | [feature-qc-severity-and-review-ledger.md](./feature-qc-severity-and-review-ledger.md) | **P0（含关闭 Issue #5）**：`QCLedger` 引入 `blocker` / `suggestion` 分级（仅 `blocker` 阻止 `pass`）、跨轮/跨 epoch 持久化评审历史与 `FormatHistoryForPrompt()`、恢复 epoch 时自动将未关闭 `blocker` 注入首轮 Work 提示词（Issue #5）、以及 `qc.max_qc_negotiation_rounds`（默认 `10`）HCL & `.sofaplan` Schema | `047` |
| **feature-qc-negotiation-phase-and-gates** | ✅ 已完成 (`ba984b1`) | [feature-qc-negotiation-phase-and-gates.md](./feature-qc-negotiation-phase-and-gates.md) | **P0**：Worker ↔ QC 逐条协商阶段（`sofa_qc_respond_review` / `sofa_qc_resolve_disputes`）、宿主 `GateController` 商议期严格工具锁（禁一切非协商工具）、Worker 批判性防盲从系统提示词、全撤回零返工直通 `PASS`、超 `max_qc_negotiation_rounds` 直接 `FAILED` | `feature-qc-severity-and-review-ledger` |
| **bugfix-handoff-protocol（总纲）** | ✅ 已完成 (`906e23d`–`2537073`) | [bugfix-handoff-protocol-overview.md](./bugfix-handoff-protocol-overview.md) | **P0（4 个有序单职责微切片 `01`–`04`）**：建立基于 `internal/protocol` 唯一事实来源的全系统三层统一签收制交接状态机（“未签收绝不下班”+ 作废免签章 + 重复敲门补盖章防双扣 + 记账即挂断与 30s 单步秒表），根治 `merge` / `worker` 丢回执假 `RUNNING` 死锁 | `045`–`048a` |
| ↳ **bugfix-handoff-01-protocol-table** | ✅ 已完成 (`906e23d`) | [bugfix-handoff-01-protocol-table.md](./bugfix-handoff-01-protocol-table.md) | **微切片 1/4**：纯内存 `internal/protocol` 唯一事实交接状态表、`AckVerdict`、单步独立超时原语与 `ValidateAllTables()` 静态自检器 | 无 |
| ↳ **bugfix-handoff-02-merge-and-rework** | ✅ 已完成 (`c467c26`) | [bugfix-handoff-02-merge-and-rework.md](./bugfix-handoff-02-merge-and-rework.md) | **微切片 2/4**：`MergeActor` 待签收箱与 `FAILED` 去重、`RunActor` 合并状态机查表驱动、`REWORK_ADVANCING` + `NodeActor.AdvanceForRework` 幂等升版、尖端 SHA 保护与 `PAUSING` 收尾 | `bugfix-handoff-01` |
| ↳ **bugfix-handoff-03-node-outbox-and-relay** | ✅ 已完成 (`2f52cd0`) | [bugfix-handoff-03-node-outbox-and-relay.md](./bugfix-handoff-03-node-outbox-and-relay.md) | **微切片 3/4**：`NodeActor` `PendingEventAcks` 催收闭环、`RunActor.OnNodeEvent` 幂等水位线防双扣 `FallbackCounts` 与 Dapr `10ms` 记账即挂断接力 | `bugfix-handoff-01`, `02` |
| ↳ **bugfix-handoff-04-worker-delivery-ack** | ✅ 已完成 (`2537073`) | [bugfix-handoff-04-worker-delivery-ack.md](./bugfix-handoff-04-worker-delivery-ack.md) | **微切片 4/4**：`WorkerDaemon` 交作业 30s 单步超时 + 指数退避重试直至签收/世代围栏失效，签收后再释放槽位租约 | `bugfix-handoff-01` |

### 常规功能微切片（`042`–`055`）

| 编号 | 状态 | 设计文档 | 核心交付物 | 前置依赖 |
| :--- | :--- | :--- | :--- | :--- |
| **042** | ✅ 已完成 | [042-container-nesting-schema-and-prompt.md](./042-container-nesting-schema-and-prompt.md) | `sandbox { container_nesting { ... } }` HCL 解码与校验、`.sofaplan` 序列化、`docs/hcl-contract.md` 更新及 `041` `prompt_contract.go` 自动提示词注入 | `041`（已完成；兼容 `038` `host` 互斥） |
| **043** | ✅ 已完成 | [043-container-nesting-sidecar-engine.md](./043-container-nesting-sidecar-engine.md) | `internal/sandbox/runtime` 命名卷管理、Sidecar 容器参数与 `registry_mirror`/`privileged` 注入、就绪探针、Pod 共享网络 `--network=container:<sidecar>`、无泄漏回收与 Tier 2 真嵌套集成测试 | `042` |
| **044** | ✅ 已完成 | [044-container-nesting-trusted-repo-and-runner.md](./044-container-nesting-trusted-repo-and-runner.md) | `WorkerRunner` 按需 `trusted-repo` + `--no-hardlinks` 副本双目录同步、Work 跨轮镜像存储卷复用 vs Gatekeeper/QC 干净 Sidecar 隔离与端到端集成测试 | `042`, `043` |
| **045** | ✅ 已完成 | [045-upstream-replaces-based-source.md](./045-upstream-replaces-based-source.md) | 统一 `UpstreamRef` 解析、`worker` 与 `merge` 切换 `upstream` 并彻底删除 `based_source`、全仓测试与文档迁移 | `044` |
| **046** | ✅ 已完成 | [046-merge-sources-and-preserve-block-refs.md](./046-merge-sources-and-preserve-block-refs.md) | `merge.sources` 改为直接接收 `worker` / `merge` / `dynamic_worker` 块引用、`preserve` 新增 `upstream` 块简写 | `045` |
| **047** | ✅ 已完成 (`bc2469d`) | [047-dynamic-worker-list-schema-and-runtime.md](./047-dynamic-worker-list-schema-and-runtime.md) | `dynamic_worker` 切换为 `workers = list(object)`、移除 `dynamic "worker"` 与 `serial`、升级 `AGENTS.md` 与自举示例 | `045`, `046` |
| **048** | ✅ 已完成 (`048a`–`048f`) | [048-two-label-addressing-and-action-schema.md](./048-two-label-addressing-and-action-schema.md) | 全链路三段式地址（`<kind>.<type>.<name>`）打通、`action` 注册表与 `config {}` / `caller` Plan 校验、`worker` 与 `merge` 的 `after = [...]` 语法与前序依赖校验 | `045`–`047` |
| **049** | ✅ 已完成 (`049a`–`049d`) | [049-action-runtime-tool-and-git-github-builtins.md](./049-action-runtime-tool-and-git-github-builtins.md) | `sofa-worker` 侧 `ActionExecutor`、`action "tool"` 一次性沙箱/宿主执行器、内置 `git_push` 与幂等 `github_pr` 实现 | `048` |
| **050** | ✅ 已完成 (`050a`–`050c`) | [050-after-action-chain-in-worker-and-merge.md](./050-after-action-chain-in-worker-and-merge.md) | `RunActor` / `NodeActor` / `WorkerDaemon` 执行 `worker` 与 `merge` 的 `after = [...]` 顺序动作链、同链输出注入、Epoch 隔离与状态可观测 | `048`, `049` |
| **051** | ✅ 已完成 (`051a`–`051d`) | [051-trap-schema-and-human-timer-traps.md](./051-trap-schema-and-human-timer-traps.md) | `trap` 平铺语法与 `rework` Plan 校验、`AfterChain` 零容器挂起与 `rework` 回跳闭环、`trap "human"` 与 `trap "timer"` 实现 | `048`–`050` |
| **052** | ✅ 已完成（`052a` — `052c`） | [052-trap-polling-probe-and-github-pr.md](./052-trap-polling-probe-and-github-pr.md) | 默认 `1m` 持久化轮询调度、`trap "probe"` 沙箱探针、`trap "github_pr"`（含 `checks_fail_fast` 全量结算、未合并关闭人工干预卡片、合并后自动推进 `upstream`） | `051` |
| **053** | ✅ 已完成 (`053a`–`053b`) | [053-remove-legacy-human-approval-and-webui-trap-cards.md](./053-remove-legacy-human-approval-and-webui-trap-cards.md) | 彻底移除 `worker` / `merge` 的 `human_approval` 字段、CLI 与 Vue 3 看板适配自定义多选项 `trap` 卡片与 PR 关闭干预卡片 | `051`, `052` |
| **054** | ✅ 已完成 (`054a`–`054b`) | [054-serialized-worker-schema-and-rolling-runtime.md](./054-serialized-worker-schema-and-rolling-runtime.md) | `serialized_worker` HCL 解码与 `.sofaplan` 导出、`RunActor` 逐项递进基线调度、空列表透传、跨节点返工级联与一等 `UpstreamRef` 支持 | `045`–`053` |
| **055** | ✅ 已完成 | [055-self-host-pr-pipeline-and-contract-closure.md](./055-self-host-pr-pipeline-and-contract-closure.md) | 升级 `examples/copilot-agy-self-host` 为 `serialized_worker` + `action` + `trap` 逐片 PR 交付流，完成全套契约文档闭环校验 | `054` |
