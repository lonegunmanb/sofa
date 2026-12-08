# sofa 多容器运行时扩展（`docker` / `nerdctl` / `katacontainer` / `gvisor`）、统一隔离内核 RSA-4096 mTLS Sidecar `container_nesting`、宿主机嵌套虚拟化打标与全仓清零 P-256 架构及安全规格书

## 1. 架构目标与冻结设计契约

本规格书作为阶段九（Stage 9）**Track D（多容器沙箱运行时扩展、全仓清零 `ECDSA P-256`、隔离内核 `katacontainer` / `gvisor` 统一独立 RSA-4096 mTLS Sidecar `container_nesting`、宿主机嵌套虚拟化探测打标与 Worker 能力 API/Web UI 轨道，共 8 个保姆级微切片 `135`–`142`）** 的上位架构真源，在不侵入任何控制面 Dapr Actor（`internal/actor/*`）与 `wontonsched` 源码的前提下，完整交付：

1. **五大容器运行时统一支持（`podman` / `docker` / `nerdctl` / `katacontainer` / `gvisor`）**：
   - `podman`、`docker`、`nerdctl` 直接驱动各自原生 CLI；
   - **`katacontainer` 与 `gvisor` 统一以 `nerdctl` 作为控制面 CLI**，分别向 `containerd` 下发 `--runtime io.containerd.kata.v2` 与 `--log-driver=none --runtime io.containerd.runsc.v1`；
   - 同一台 `sofa-worker` 可同时安装并宣告多种运行时（如 `runtime = "docker,gvisor,katacontainer,nerdctl,podman"`），且清空 CLI `--runtime-bin` 的 Cobra 硬编码默认值 `"podman"`，在单进程内按每次任务的 `sandbox.runtime` 动态分派底层 CLI 与运行时参数（跨 `PodmanEngine` 实例共享或遍历多 CLI 幂等回收，彻底杜绝 `isAbsentResource` 静默容器泄漏）。
2. **`katacontainer` 与 `gvisor` 统一收敛至「主沙箱非特权 + 专属网桥 `RSA-4096` mTLS 独立 Sidecar」**：
   - **主沙箱零特权铁律**：无论 `katacontainer`（双平级 L1 MicroVM：非特权主 MicroVM + 独立 Sidecar MicroVM）还是 `gvisor`（非特权主 Sentry + 独立 DinG Sidecar Sentry），运行不可信 Agent 代码的主沙箱**永远不授予 `--privileged` 或 `CAP_SYS_ADMIN`**；
   - **统一 `docker:27-dind` + `RSA-4096` mTLS Sidecar**：因为 `podman system service` 原生无 TCP TLS 服务端认证（无 `--tlsverify` / `--tlscacert`），在跨 VM/跨 Sentry 网桥上裸跑明文 TCP 违反零明文红线，故隔离内核运行时（`IsIsolatedKernelRuntime`：`katacontainer` 与 `gvisor`）在 Plan 期统一限定 **`network = "bridge"`** 与 **`container_nesting.runtime = "docker"`（默认镜像 `"docker:27-dind"`）**，通过专属 `sofa-net-<hash>` CNI 网桥与一次性 **`RSA-4096` 双向 TLS（`:2376`）** 向主沙箱提供嵌套容器引擎，100% 共享同一套证书体系、环境变量（`DOCKER_HOST`、`DOCKER_TLS_VERIFY=1`、`DOCKER_CERT_PATH=/.sofa/engine-tls`、`SOFA_NESTING_HOST`、`TESTCONTAINERS_HOST_OVERRIDE`）、五步逆序清理与系统提示词；
   - **`cpu.nested_virt` 解绑自动强加、回归真实硬件调度标签**：双平级 L1 Kata MicroVM 均直接运行在宿主机 Hypervisor 上（无 L2 VM-in-VM 嵌套），因此 `SchedulerDemandFor` 对 `katacontainer`（无论是否开启 `container_nesting`）仅自动注入 `runtime set_contains katacontainer`，**不再自动强加 `cpu.nested_virt = "true"`**；`sofa worker` 启动期探测到的 **`cpu.nested_virt = "true" | "false"`**（配 `--nested-virt=auto|true|false` 与 `SOFA_WORKER_NESTED_VIRT` 覆盖）作为真实硬件标签保留在 `nodeConstraintAttributes` 白名单中，供确需 L2 KVM 的工作流显式编写 `constraint { attribute = "cpu.nested_virt" value = "true" }` 精准调度。
3. **全仓清零 `ECDSA P-256` 与两阶段预生成零竞态 `RSA-4096` PKI**：
   - **全仓零 P-256**：不仅 `2376` Sidecar mTLS（`sidecar_tls.go`）强制使用 `RSA-4096`，`:19500` 容器 `go-plugin` 控制信道（`pkg/harnessplugin/plugin.go` `generateServerCert` + `TLS 1.3`）、Python 插件握手底座（`plugins/sofa-harness-agy` `handshake.py` 及 `131` `sofa-harness-claude` 规范）与测试桩（`bridge_test.go`）也**全仓清零 `ECDSA P-256` / `SECP256R1`**，统一升级为 `4096-bit` RSA（注：非容器分支保持原生 `hashicorp/go-plugin` `AutoMTLS` `P-521` 流程，**严禁**向 `plugin.ServeConfig` 注入 `TLSProvider`，否则会触发上游 `go-plugin@v1.8.0/server.go:309` 跳过 `AutoMTLS` 握手证书输出）；
   - **两阶段预生成 + `0600` 私钥分权**：`PrepareSidecarTLSBundle` 在 `nerdctl run -d` 启动 Sidecar **之前**预先生成全部 3 把 `RSA-4096` 私钥并落盘 `server-key.pem`（强制 `0600`）、`probe-{cert,key}.pem`（强制 `0600`）与 `client/` 凭据；拿到 `sidecarIP` 后 `ActivateServerCert(sidecarIP)` 仅执行一次内存 CA 签名（耗时 `< 2ms`）即写入 `server-cert.pem` 与 `ready`，彻底消灭 3 把 RSA-4096 串行生成拖垮 Sidecar 等待超时的竞态。
4. **Worker 运行时与嵌套虚拟化能力全链路可观测性（REST API / CLI / MCP / Vue 3 Web UI）**：
   - `GET /api/v1/workers`（含透传它的 MCP 资源 `sofa://workers/capacity`）返回强类型 `supported_runtimes`（`[]string`）与 `nested_virt`（`bool`），并在 `sanitizedAttributes` 白名单放行 `cpu.nested_virt`；
   - `sofa workers list` 表格新增 `RUNTIMES` 与 `NESTED_VIRT` 列；
   - Vue 3 `WorkersView.vue` 精确消费 `Array.isArray(worker.supported_runtimes)` 渲染全部运行时胶囊、`Nested Virt: On | Off` 能力徽标以及 `Nested Virt Only` 一键筛选。

---

## 2. 本机实测物理约束与防坑红线（Kata 4.4.0 & gVisor `release-20261130.0`）

在本机 Rancher Desktop（WSL2 `6.18.33.2-microsoft-standard-WSL2`，Kata `4.4.0` Guest `6.18.62`，gVisor `release-20261130.0` `4.19.0-gvisor`）实测验证出以下 **5 条必须在代码中严格遵守的物理铁律**：

1. **Kata 4.4.0 严禁传 `--privileged`（传 `--privileged` 必崩）！统一使用 `--cap-add all --security-opt seccomp=unconfined`**：
   - 实测在 Kata 4.4.0 下执行 `nerdctl run --privileged --runtime io.containerd.kata.v2` 会因 `nerdctl` 将宿主机 `/dev/*` 全量塞入 OCI `linux.devices`、触发 Rust `containerd-shim-kata-v2` VFIO 设备路径解析失败而直接崩溃（`hypervisor::device::util::get_host_path: No such file or directory (os error 2)`）；
   - 实测 **`--cap-add all --security-opt seccomp=unconfined`** 在 Kata 4.4.0 Sidecar MicroVM 与 gVisor Sidecar 中均 `0` 报错启动，且在独立 Kata Guest `6.18.62` 内核内具备完整 `CAP_SYS_ADMIN`（支持 `mount`、`mknod`、`losetup` 与原生 Linux Netfilter `iptables`，故 Kata Sidecar `dockerd` 保留完整桥接网络无需 `--iptables=false`，而 gVisor Sidecar 传 `--iptables=false --ip6tables=false`）；
   - **非 `--privileged` 模式下的 Cgroup v2 与 `/proc/sys` 预初始化铁律（实测确认）**：实测不带 `--privileged` 时，Kata 4.4.0 容器内 `/sys/fs/cgroup`（`cgroup2`）、`/sys` 与 `/proc/sys`（`ip_forward=0`）默认均被 OCI 挂为 **`ro`**，且 `--entrypoint /bin/sh` 跳过了 `docker:27-dind` 默认 `dind` 入口（上游 `moby/hack/dind` 假定 `--privileged` 已是 `rw`，不会自动 `remount,rw` `/sys/fs/cgroup` 或 `/proc/sys`）——若不预处理，`docker info` 虽绿灯，但 Agent 跑内层 `docker run` 时会因 Cgroup v2 根组“无内部进程约束”报 `cgroup.subtree_control: device or resource busy` 或因 `ip_forward=0` 断网！因此 Kata Sidecar 启动脚本必须先执行 `mount -o remount,rw /proc/sys /sys /sys/fs/cgroup`、将根组 PID 迁入 `/sys/fs/cgroup/init` 并开启 `+subtree_control`，最后通过 `dind dockerd ...` 拉起守护进程。
2. **Sidecar `/var/lib/docker` 文件系统铁律（防 `virtiofs` / `gofer` 下 `overlay2` `EINVAL` 与强杀脏日志）**：
   - `WorkerRunner` 在 Work 阶段始终传入 `NestingStorageVolume = "sofa-work-store-<hash>"`。实测在 Kata 4.4.0 中，根盘 `/` 与 `-v <vol>:/path` 均为 `virtiofs` 挂载，直接在 `virtiofs` 上运行 `mount -t overlay` 会因内核拒绝 `virtiofs` 作为 `upperdir`/`workdir` 返回 `EINVAL`（`Invalid argument`）；而在 gVisor 中，直接将宿主卷挂到 `/var/lib/docker` 会使其退化为不支持 `overlay2` 的 `gofer` 挂载！
   - **冻结挂载策略**：
     - **`gvisor` Sidecar**：**始终**对 `/var/lib/docker` 使用内存 `--tmpfs /var/lib/docker:exec`（绝不把宿主卷直接挂到 `/var/lib/docker`）；
     - **`katacontainer` Sidecar**：当 `NestingStorageVolume == ""` 时挂载 `--tmpfs /var/lib/docker:exec`；当 `NestingStorageVolume != ""` 时将宿主卷挂载至 `-v <storeVol>:/.sofa/docker-backing:rw`，在 Sidecar 启动脚本内：
       1. 补建非 `--privileged` 下缺失的 `/dev/loop-control`（`c 10 237`）与 `/dev/loop0`..`/dev/loop7`（`b 7 0..7`，实测无 `--privileged` 时 `/dev/loop*` 默认不存在，`mknod` 后 `losetup` 100% 可用）；
       2. 首次创建 **`64G` 稀疏文件** `/.sofa/docker-backing/docker.ext4`（`virtiofs` 零预占物理磁盘，防大型工具链镜像撑爆小容量上限）并 `mkfs.ext4 -F`；跨轮次复用已有 `docker.ext4` 时先执行 **`e2fsck -pf`** 自动重放前序 `rm -f`（`SIGKILL`）遗留的脏日志；
       3. `mount -o loop` 挂载至 `/var/lib/docker`；若异常失败，**必须向 `stderr` 输出显式退化告警**后再回退 `mount -t tmpfs -o exec tmpfs /var/lib/docker`，杜绝静默丢失持久化。
3. **gVisor `--log-driver=none` 标准流保真与 Gatekeeper 零 TOCTOU 竞态**：
   - `containerd-shim-runsc-v1` 不支持 `nerdctl` 默认 `binary://` logger URI（必须加 `--log-driver=none`），而加 `--log-driver=none` 后前台 `nerdctl run --rm` 丢弃 `stdout`；故所有 `gvisor` 单次执行（`runGatekeeper`、`OneShotContainerRunner`、`ContainerRunner`）一律采用 **`run -d --log-driver=none` + `exec -i` + 强删回收**，且 `runGatekeeper` **必须在 `snap.reconcileAndRestore` 恢复宿主机工作树之前同步 `RemoveContainer`**，彻底消灭超时子进程并发脏写竞态。
4. **跨内核 `:19500` 地址转换必须接纳 `"0.0.0.0:19500"`**：
   - 容器内 `pkg/harnessplugin/plugin.go:180` 与 Python `handshake.py:450` 在 TCP 模式下输出握手地址 `"0.0.0.0:19500"`，`ExecContainerRunner.PluginToHost` 必须将 `"0.0.0.0"` 与 `"::1"` 一并翻译为宿主机 `"127.0.0.1:<HostPluginPort>"`。
5. **Windows WSL2 `stderr` 噪声免疫**：
   - 所有元数据读取命令（`rdctl shell`、`DetectPlatform`、`Port`、`ContainerRunner.PluginToHost`、`inspect`）必须只解析 `stdout`（如 `.Output()`），严禁使用 `.CombinedOutput()` 混入 `wsl.exe` 本地化代理警告。

---

## 3. 五大容器运行时全矩阵对照表

| 维度 | `podman` | `docker` | `nerdctl` | `katacontainer` | `gvisor` |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **控制面 CLI 二进制** | `podman` | `docker` | `nerdctl` | **`nerdctl`** | **`nerdctl`** |
| **`run` 附加运行时参数** | `--http-proxy=false` | 无 | 无 | `--runtime io.containerd.kata.v2` | **`--log-driver=none --runtime io.containerd.runsc.v1`** |
| **单次命令执行模式** | 前台 `run --rm` | 前台 `run --rm` | 前台 `run --rm` | 前台 `run --rm` | **`run -d` 守护 + `exec -i` + 同步 `rm -f -v`** |
| **容器强删参数** | `rm -f -v -t 2` | `rm -f -v`（禁 `-t`） | `rm -f -v`（禁 `-t`） | `rm -f -v`（禁 `-t`） | `rm -f -v`（禁 `-t`） |
| **`sandbox.network` 允许值** | `bridge` \| `none` \| `host` | `bridge` \| `none` \| `host` | `bridge` \| `none` \| `host` | **仅 `bridge`（Plan 期拦截 `host`/`none`）** | **仅 `bridge`（Plan 期拦截 `host`/`none`）** |
| **`resources.device` (CDI)** | 支持 | 支持（Docker 25+ CDI） | 支持 | 支持（VFIO CDI） | 支持（`runsc --nvproxy` CDI） |
| **Linux `go-plugin` 传输** | UDS（`/.sofa/plugin`） | UDS（`/.sofa/plugin`） | UDS（`/.sofa/plugin`） | **Loopback TCP `127.0.0.1::19500` + RSA-4096 `AutoMTLS`** | **Loopback TCP `127.0.0.1::19500` + RSA-4096 `AutoMTLS`** |
| **`container_nesting` 机制** | UDS Sidecar（`--network=container:<sc>`） | UDS Sidecar（`--network=container:<sc>`） | UDS Sidecar（`--network=container:<sc>`） | **双 MicroVM 隔离：主 VM 零特权 + 专属 `sofa-net-<hash>` + RSA-4096 mTLS `:2376` `docker:27-dind` Sidecar VM（`--cap-add all` + loop-ext4/`tmpfs`）** | **双 Sentry 隔离：主容器零特权 + 专属 `sofa-net-<hash>` + RSA-4096 mTLS `:2376` `docker:27-dind` Sidecar（`--cap-add all` + `--tmpfs /var/lib/docker:exec` + `--iptables=false`）** |
| **Worker 自动探测条件** | `LookPath("podman")` | `LookPath("docker")` | `LookPath("nerdctl")` | `nerdctl` + 宿主/VM 内 (`containerd-shim-kata-v2` 含 `/opt/kata/bin` \| `kata-runtime`) + `/dev/kvm` | `nerdctl` + 宿主/VM 内 (`containerd-shim-runsc-v1` \| `runsc`) |
| **自动注入调度硬约束** | 无（兼容存量无属性桩测试） | `runtime set_contains docker` | `runtime set_contains nerdctl` | `runtime set_contains katacontainer`（`cpu.nested_virt` 供显式 `constraint` 按需使用） | `runtime set_contains gvisor` |

---

## 4. 严格边界与零侵入红线（NON-NEGOTIABLE）

1. **零控制面 Actor 侵入 & 零 `wontonsched` 改动**：
   - 本轨道**严禁修改 `internal/actor/*` 下任何文件及 `internal/third_party/wontonsched/*`**，与 Track A（`122`–`129`）、Track B（`130`–`132`）、Track C（`133`–`134`）100% 正交。
2. **全仓零 `ECDSA P-256` 密码学硬红线**：
   - 全仓自签证书代码（`pkg/harnessplugin`、`plugins/sofa-harness-*` `handshake.py`、`internal/sandbox/runtime/sidecar_tls.go`）**一律强制使用 `RSA 4096`（`4096-bit` RSA + `SHA-256`），严禁出现 `ECDSA P-256` / `SECP256R1`**。
3. **100% 存量测试向后兼容**：
   - `sandbox.runtime = "podman"`（或空）在 `SchedulerDemandFor` 中不自动追加 `runtime` 约束，保留 `"kirk"` 既有校验分支；`podman` / `docker` / `nerdctl` 既有 UDS Sidecar 与系统提示词保持一字不改。

---

## 5. 全量保姆级微切片拆分总表（`135`–`142`，共 8 个单领域微切片）

| 切片编号 | 蓝图文档 | 核心目录 / 文件范围 | 前置依赖 | 核心交付物 |
| :---: | :--- | :--- | :---: | :--- |
| **`135`** | [135-sandbox-schema-and-nested-virt-demand.md](./135-sandbox-schema-and-nested-virt-demand.md) | `internal/sandbox/spec/{schema,demand}*.go`（仅 4 个文件） | 无 | `katacontainer` & `gvisor` HCL Schema（Plan 期强制 `network = "bridge"` 与 `container_nesting.runtime = "docker"`/`"docker:27-dind"`、放行 CDI `resources.device`、`cpu.nested_virt` 约束白名单）+ `SchedulerDemandFor` 仅注入 `runtime` 隐式约束（解绑 `cpu.nested_virt` 自动强加） |
| **`136`** | [136-worker-nested-virt-and-shim-probing.md](./136-worker-nested-virt-and-shim-probing.md) | `internal/sysinfo/{nested_virt,probe,cdi}*.go`<br/>`internal/cli/{worker_cmd,server_cmd}*.go` | `135` | Linux 原生 `sysfs`/`/dev/kvm` 与 Rancher Desktop `rdctl`（含 Apple Silicon ARM64 `nv`/`nv2` 回退与 `/opt/kata/bin` 发现）`VirtReader` 探测、输出 `Attributes["cpu.nested_virt"]`、发现 `katacontainer`/`gvisor`、暴露 `--nested-virt` / `SOFA_WORKER_NESTED_VIRT` |
| **`137`** | [137-sandbox-multi-runtime-engine-core.md](./137-sandbox-multi-runtime-engine-core.md) | `internal/sandbox/runtime/{backend,spec,podman}*.go`（仅单包 5 个文件） | `135` | `ResolveContainerBackend`、跨实例零泄漏多运行时容器账本、剔除 `docker`/`nerdctl` `rm -t 2`、隔离内核 `-p 127.0.0.1::19500`、以及 `gvisor` `runGatekeeper`（含嵌套场景）`run -d`+`exec -i` 并在 `reconcileAndRestore` 前同步删容器消除 TOCTOU |
| **`138`** | [138-harness-tcp-bridge-and-launcher-wiring.md](./138-harness-tcp-bridge-and-launcher-wiring.md) | `internal/harness/runtime/{container_runner,exec_runner,bridge_test}.go`<br/>`internal/worker/{runner,daemon}/*.go`<br/>`internal/cli/{worker_cmd,server_cmd}.go` | `137` | 清空 Cobra `--runtime-bin` 默认值 `"podman"`、`ExecContainerRunner.PluginToHost` 接纳 `"0.0.0.0:19500"`/`.Output()` 防 `stderr` 污染/`gvisor` 守护容器超时回收、`OneShotContainerRunner` 透传 `ToolIPCDir` 与全 4 处外部启动器 `nerdctl` 路由 |
| **`139`** | [139-repo-p256-elimination-and-rsa4096-mtls-pki.md](./139-repo-p256-elimination-and-rsa4096-mtls-pki.md) | `pkg/harnessplugin/plugin*.go`<br/>`plugins/sofa-harness-agy/.../handshake.py`<br/>`internal/harness/runtime/bridge_test.go`<br/>`internal/sandbox/runtime/sidecar_tls*.go`<br/>`internal/cli/{worker_cmd,server_cmd}.go` | `138` | 全仓驱逐 `ECDSA P-256`（`pkg/harnessplugin` 容器 TCP `RSA-4096` + `TLS 1.3`、Python `handshake.py` `RSA-4096`、`bridge_test.go`）+ 两阶段预生成零竞态、`server-key.pem` `0600` 分权的 `SidecarTLSBundle`（`PrepareSidecarTLSBundle` + `<2ms` `ActivateServerCert`）与全仓反 P-256 门禁 |
| **`140`** | [140-isolated-kernel-mtls-sidecar-prompt-and-tier2-e2e.md](./140-isolated-kernel-mtls-sidecar-prompt-and-tier2-e2e.md) | `internal/sandbox/runtime/{sidecar,spec,podman}*.go`<br/>`internal/worker/runner/prompt_contract*.go`<br/>`internal/sandbox/runtime/multi_runtime_integration_test.go`<br/>`docs/hcl-contract.md` | `139` | `katacontainer` 双 MicroVM 与 `gvisor` DinG 统一 `BuildIsolatedSidecarRunArgs`（`--cap-add all`、动态 `startup_timeout`、loop-ext4/`tmpfs` `/var/lib/docker`、五步逆序与 `UID 0` 目录无残留清理）、统一隔离内核 mTLS 提示词、含 `:19500` `GetCapabilities` 真机 Tier 2 E2E 与 `docs/hcl-contract.md` 同步 |
| **`141`** | [141-workers-api-and-cli-runtime-nested-virt.md](./141-workers-api-and-cli-runtime-nested-virt.md) | `internal/server/workers_handlers.go`<br/>`internal/cli/workers_cmd.go`<br/>`internal/uidemo/workers.go`（纯 Go 5 个文件） | `136` | `GET /api/v1/workers`（及 MCP `sofa://workers/capacity`）新增 `supported_runtimes` 与 `nested_virt` 并白名单放行 `cpu.nested_virt`、`sofa workers list` 新增 `RUNTIMES`/`NESTED_VIRT` 列、`--ui-demo` 多运行时演示数据更新 |
| **`142`** | [142-web-ui-workers-runtime-and-nested-virt.md](./142-web-ui-workers-runtime-and-nested-virt.md) | `web/src/api/types.ts`<br/>`web/src/views/WorkersView.{vue,spec.ts}`（纯前端 3 个文件） | `141` | Vue 3 `WorkersView` 精确消费 `Array.isArray(worker.supported_runtimes)`（保留空数组语义不误回退）、新增 `Nested Virt: On/Off` 徽标与 `Nested Virt Only` 筛选开关及 Vitest 单测 |
