# Stage 18 总体设计：`nib` 独立拆仓零阻塞就绪与共享集群版本化插件体系

> **范围与非目标（CRITICAL）**：
> - **本阶段不执行物理拆仓**：`nib/` 继续保留在当前 `sofa` 仓库中演进一段时期，不改动根 `go.mod` 的 `module github.com/lonegunmanb/sofa`。
> - **核心目标**：
>   1. **Track A（`299a`–`302`，7 片）**：消除所有阻断未来一键拆仓的残余耦合——将 `cmd/nib` 迁入 `nib/cmd/nib`、通过通用 `--host-helper-plugin` 把 Git 彻底交还给 `sofa` 插件侧、清零 `verify-nib-standalone.go` 中的 16 个 `monorepoOnlyTests`、清空 4 处 `stage17DomainFrozen` 领域词残留、将 `nib/brand` 默认回退切向 `DefaultNib()` 并收敛兼容字面量，达成“一声令下即可把 `nib/` 整体切出，`sofa` 仅需改 `go.mod` 与 import 路径”的终态。
>   2. **Track B（`303a`–`305`，5 片）**：面向“**先启动共享 `nib` 集群，`sofa` / `r42` 等控制面注册上来共享算力池**”的长期愿景，在 `nib` 中引入跨平台摘要锁定的声明式版本化 Executor / HostHelper 插件调度、验签缓存与租户隔离进程池机制。

---

## 1. 共享 `nib` 集群架构与信任边界

```mermaid
flowchart LR
    subgraph ControlPlanes["上层业务控制面（独立演进）"]
        SOFA["sofa 控制面\n(HCL / required_executors / executors.lock.json)"]
        R42["r42 控制面\n(研究编排 / r42-executor)"]
    end

    subgraph NibCluster["共享 nib 集群 (brand = DefaultNib)"]
        NS["nib server\n(Task/Registry/DepGate/Blob/Events/WebUI)"]
        NW["nib worker\n(通用调度节点，零 Git / 零业务代码)"]
        CACHE["内容寻址插件缓存\n~/.nib/plugins/<src>/<ver>/<os_arch>/<sha256>/"]
    end

    subgraph Plugins["租户隔离宿主机插件进程（按白名单 + 平台 SHA256 拉起）"]
        SE1["ns=sofa: sofa-executor@0.1.0\n(+ subcmd: host-helper git-credential)"]
        SE2["ns=sofa: sofa-executor@0.2.0"]
        RE1["ns=r42: r42-executor@0.1.0"]
    end

    SOFA -->|TaskSpec + 多平台锁定 ExecutorRef| NS
    R42 -->|TaskSpec + 多平台锁定 ExecutorRef| NS
    NS -->|按 AllowedExecutorSources 匹配调度| NW
    NW -->|白名单 + 平台 SHA256 校验/缓存| CACHE
    NW -->|gRPC ExecutorPlugin| SE1
    NW -->|gRPC ExecutorPlugin| SE2
    NW -->|gRPC ExecutorPlugin| RE1
    NW -->|受信任 HostHelper 协议\nstdin 传 Secret -> 短期 Socket/Env| SE1
```

### 五条不可逾越的安全与架构铁律

1. **版本解析归上层，运行时只认跨平台不可变摘要**：
   - `sofa init` 负责把 `version = "~> 0.1.0"` 解析为包含多平台 `(os_arch -> {sha256, url, binary_name})` 的不可变 `model.PluginRef` 并写入独立的 `executors.lock.json`（避免与 `nib/harness` 的 `plugins.lock.json` 双写冲突）。
   - `nib worker` **绝不在运行时解析浮动 semver 约束**，也绝不接受未命中运维白名单的任意 `Source` URL；收到任务后按自身 `runtime.GOOS+"_"+runtime.GOARCH` 提取对应 `PluginAsset`，缺失即 Fail-Closed。
   - 密码学签名（OpenPGP/Ed25519/OIDC）**明确延后至后续阶段**（YAGNI，避免未接线死代码），本阶段以 **规范化 Source 路径段白名单 + 强制全平台 SHA-256（含缓存命中复验）** 作为硬安全底线。
2. **`AllowedSources` 严格路径段边界匹配**：
   - `Source` 必须经规范化校验（小写 host、禁止 scheme/userinfo/query/fragment/`..`/`//`）；白名单匹配必须满足 `source == allowed || strings.HasPrefix(source, allowed+"/")`，杜绝 `github.com/lonegunmanb-evil/...` 前缀绕过。
3. **Executor 与 HostHelper 分级白名单 + 固定子命令防注入**：
   - `TaskSpec.HostHelperRefs` **绝不接受任意 `Args`**。版本化 HostHelper 固定采用不可覆盖调用约定：`<binary> host-helper <helper-name>`（`<helper-name>` 来自 map key 且严格匹配 `^[a-z0-9][a-z0-9-]{0,63}$`）。
   - `HostHelper` 信任策略按 `(helper_name, source)` 独立白名单授权（如 `--allow-host-helper-source git-credential=github.com/lonegunmanb/sofa-executor`），与 Executor 白名单彻底隔离。
4. **租户隔离进程池与整棵进程树清理**：
   - 动态插件进程池按 `(Namespace, Source, Version, SHA256)` 分隔，绝不跨租户共享同一 OS 进程，并设置 `MaxPooledExecutors` 上限、空闲 LRU 回收，并接入 `TaskWorker.closeExecutors()` 与 `EmergencyStop`。
   - `ExternalHostHelper` 通过 POSIX 进程组（`Setpgid` + `Kill(-pid, SIGKILL)`）与 Windows Job Object（`JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`）回收整棵进程树，防止 `git-credential-cache--daemon` 等孙进程泄漏。
5. **调度与准入闭环（零死锁）**：
   - `ProcessRecord` 与 `RegisterProcessReq` 增加可选 `AllowedExecutorSources []string`；`ClaimSlotReq` 增加可选 `ExecutorSource string`；`nib/actor/registry/domain/scheduler.go` 纯域调度逻辑支持按 `ExecutorSource` 匹配 `AllowedExecutorSources`（零 TLA+ 状态机改动）。
   - `nib/worker/handlers.go:beginStartReserve` 在 `w.mu` 锁内仅做纯内存策略检查 `CanAdmit(ExecutorRef)`（零 I/O），随后在 `w.mu` 锁外完成 `CacheStore.Ensure` 与进程拉起，失败时洁净回滚预留。

---

## 2. Track A 关键设计决策（拆仓零阻塞）

- **`299a`–`299b`**：抽象 `HostHelperResolver.Resolve(ctx, task, name)` 与 `ExternalHostHelper`（stdin JSON 传 secret、64 KiB 限流、返回 `Env` 危险变量拦截、进程树清理）；`cmd/sofa-executor` 增 `host-helper git-credential` 子命令；将 `cmd/nib` 迁入 `nib/cmd/nib`，同步切换 `NIB_WORKER_TAINTS` / `NIB_WORKER_EXECUTOR_PLUGINS`、更新 `nib/server/blob_grant_test.go` 与 `verify-nib-standalone.go` 自测。
- **`300`**：清零 `verify-nib-standalone.go` 中 16 个 `monorepoOnlyTests` 并删除对应旧自测。
- **`301a`–`301c`**：分 3 片渐进完成纯度收敛——先清空 `stage17DomainFrozen`（4 处，修正 `tool_spec.go` `qc -> quoteCtx` 并更新 `internal/worker/runner/*` 全部下游调用点）；再将 `brand.Config.WithDefaults()` 切向 `DefaultNib()`、审计全部 `sofa` 入口显式注入 `DefaultSofa()` 并同步 `scripts/deadcode-allowlist.txt`；最后收敛 `stage17FrozenCompat`（`artifact`/`tool`/`sandbox`/`harness`）。
- **`302`**：对齐 `.proto` `go_package`、更新 `nib/README.md` 并把 `nib/cmd/nib` 纳入 `verify-nib-standalone.go` 零跳过总验收。

---

## 3. Track B 关键设计决策（版本化插件体系）

- **`303a`**：在 `nib/model/plugin_ref.go`（零外部依赖 stdlib-only）定义 `PluginRef` / `PluginAsset`；在 `nib/plugin/installer` 实现通用 `TrustPolicy`、`PluginFetcher`、`CacheStore`（复用 `nib/harness/installer` 的 `os.OpenRoot` 防 Zip-Slip 解压、`singleflight.DoChan` 独立下载超时 ctx 与缓存命中 SHA-256 复验）。
- **`303b`**：`nib/model/task.go` 接入 `ExecutorRef`/`HostHelperRefs`，`nib/server/handlers.go` 校验透传，`nib/actor/registry` 与 `nib/server/dispatcher.go` 打通 `AllowedExecutorSources` / `ExecutorSource` 动态调度。
- **`303c`**：`nib/worker` 实现租户隔离 `VersionedExecutorResolver` 与分级白名单 `VersionedHostHelperResolver`，接入 `handlers.go:beginStartReserve` 锁外解析、`closeExecutors()`、`EmergencyStop` 与 `nib/cmd/nib/worker_cmd.go` 策略标志。
- **`304`**：在 `sofa` 真实包（`internal/planner/`、`internal/project/project.go`、`internal/plan/archive.go`、`internal/actor/run/nib_task_bridge.go`）落地 `sofa { required_executors { ... } }`、`executors.lock.json` 与不可变 `PluginRef` 透传。
- **`305`**：共享 `nib` 集群多版本共存、缓存复用与 4 类负向安全拒止全栈 E2E。
