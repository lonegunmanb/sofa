# sofa 多容器运行时扩展（`docker` / `nerdctl` / `katacontainer` / `gvisor`）、宿主机嵌套虚拟化自动标签与隔离内核 `container_nesting` 架构及安全规格书

## 1. 架构目标与设计边界

本规格书作为阶段九（Stage 9）**Track D（多容器沙箱运行时扩展、宿主机嵌套虚拟化探测打标、隔离内核 `container_nesting` 与 Worker 能力 API/Web UI 轨道，共 8 个保姆级微切片 `135`–`142`）** 的上位架构真源，在不侵入任何控制面 Dapr Actor（`internal/actor/*`）与 `wontonsched` 源码的前提下，完整交付：

1. **五大容器运行时统一支持（`podman` / `docker` / `nerdctl` / `katacontainer` / `gvisor`）**：
   - `podman`、`docker`、`nerdctl` 直接驱动各自原生 CLI；
   - **`katacontainer` 与 `gvisor` 统一以 `nerdctl` 作为控制面 CLI**，分别向 `containerd` 下发 `--runtime io.containerd.kata.v2` 与 `--log-driver=none --runtime io.containerd.runsc.v1`；
   - 同一台 `sofa-worker` 可同时安装并宣告多种运行时（如 `runtime = "docker,gvisor,katacontainer,nerdctl,podman"`），在单进程内按每次任务的 `sandbox.runtime` 动态分派底层 CLI 与运行时参数，不再被全局单一 `--runtime-bin = "podman"` 锁死。
2. **`sofa worker` 启动期嵌套虚拟化探测打标与 `katacontainer` + `container_nesting` 调度防误派**：
   - `sofa worker`（及 `sofa server --dev` 内置 worker）启动时通过纯 Go（Linux 零 CGo 读 `sysfs`/`/dev/kvm`；Windows/macOS Rancher Desktop 环境下支持经 `rdctl shell` 只读探测 containerd 宿主 VM 能力）自动探测本机容器宿主是否开启嵌套虚拟化，并为节点打上确定性标签 **`cpu.nested_virt = "true" | "false"`**（同时支持 `--nested-virt=auto|true|false` 与 `SOFA_WORKER_NESTED_VIRT` 显式覆盖）；
   - `internal/sandbox/spec.SchedulerDemandFor` 在将 `SandboxConfig` 映射为调度需求时：
     - 对 `docker` / `nerdctl` / `katacontainer` / `gvisor` 自动注入 `runtime set_contains <runtime>` 硬约束；
     - **仅当 `katacontainer` 配置了 `container_nesting`（`ContainerNesting != nil`）时**，额外自动注入 **`cpu.nested_virt = "true"`** 硬约束（未配置 `container_nesting` 的普通 `katacontainer` 沙箱**绝不要求** `cpu.nested_virt`）；同时在 Worker 执行侧保留 `HostNestedVirt` 二次 Fail-Closed 门禁，确保带 `container_nesting` 的 `katacontainer` 绝不会被调度或执行在不具备嵌套虚拟化的机器上。
3. **实测物理约束对齐（`gvisor --log-driver=none` 后台+`exec` 标准流保真、跨内核 TCP `go-plugin`、Kata 单 VM 原生嵌套与 gVisor **RSA-4096** mTLS Sidecar）**：
   - **gVisor 标准流保真**：实测 `nerdctl` 默认 `json-file` 日志驱动会向 `containerd-shim-runsc-v1` 传递其不支持的 `binary://` URI（导致 `run -d` 失败），而附加 `--log-driver=none` 后前台 `nerdctl run --rm` 无标准流输出，**唯有 `nerdctl run -d --log-driver=none` + `nerdctl exec -i` 能 100% 完整保留 `stdin`/`stdout`/`stderr` 与退出码**。因此 `gvisor` 的所有单次短生命周期执行（`merge` 独立 `runGatekeeper`、`action "tool"`、`trap "probe"` 与单会话 `ContainerRunner`）统一收敛至 `run -d --log-driver=none` + `exec -i` + `defer rm -f -v` 模式；
   - **跨内核 `go-plugin` 回环 TCP 握手**：Linux（及 Windows/macOS Rancher Desktop WSL2）上的 `katacontainer`（独立 MicroVM `6.18.x` 内核）与 `gvisor`（独立 Sentry `4.19.0-gvisor` 用户态内核）无法与宿主机跨内核直连 bind-mount Unix Domain Socket，统一复用 `-p 127.0.0.1::19500` + `pkg/harnessplugin` 原生 `0.0.0.0:19500` `AutoMTLS` TCP 通道；
   - **按运行时本质差异化实现 `container_nesting`**：
     - **`katacontainer`（无需 Sidecar，单 MicroVM 原生虚拟化隔离）**：Kata 容器本身即运行在独立硬件虚拟化的 Guest MicroVM 内核中，跨两个独立 MicroVM 无法也不必拼装 Sidecar；当 `ContainerNesting != nil` 时，只需确保调度到 `cpu.nested_virt = "true"` 的 Kata 节点，并直接在单台 Kata MicroVM 容器上按 `ContainerNesting.Privileged` 授予 Guest VM 内权限（配宿主机侧 `nesting_workspace.go` 的 `trusted-repo` / `work-workspace` 双目录 Git 账本隔离）；
     - **`gvisor`（专属 CNI 桥接 + **RSA-4096** mTLS Docker-in-gVisor Sidecar）**：遵循官方 [Docker-in-gVisor](https://gvisor.dev/docs/tutorials/docker-in-gvisor/) 方案，启动独立 `--cap-add all --security-opt seccomp=unconfined --tmpfs /var/lib/docker:exec`（零宿主机 `--privileged`）的 `dockerd --iptables=false --ip6tables=false` Sidecar，经专属 `sofa-net-<hash>` 网络与 **强制 RSA-4096（严禁 ECDSA P-256）** 一次性双向 TLS（`tcp://<sidecar-ip>:2376`）向非特权主容器提供嵌套引擎。
4. **Worker 运行时与嵌套虚拟化能力全链路可观测性（REST API / CLI / MCP / Vue 3 Web UI）**：
   - `GET /api/v1/workers`（含透传它的 MCP 资源 `sofa://workers/capacity`）为每台 Worker 返回强类型字段 `supported_runtimes`（`[]string`）与 `nested_virt`（`bool`），并在 `sanitizedAttributes` 白名单放行 `cpu.nested_virt`；
   - `sofa workers list` 表格新增 `RUNTIMES` 与 `NESTED_VIRT` 列；
   - Vue 3 `WorkersView.vue` 支持渲染每台机器的全部运行时胶囊（`podman`/`docker`/`nerdctl`/`katacontainer`/`gvisor`/`host-sandbox`）、`Nested Virt: On | Off` 能力徽标以及 `Nested Virt Only` 一键过滤。

---

## 2. 核心实测约束与关键架构决策

### 2.1 本机实测验证基线（Kata 4.4.0 & gVisor `release-20261130.0` via `nerdctl`）

在本机 Rancher Desktop（WSL2 `6.18.33.2-microsoft-standard-WSL2`，`/dev/kvm` 字符设备就绪且 `/sys/module/kvm_*/parameters/nested = Y`）实测确认：
1. **Kata 4.4.0 已移除旧 Go 版 `kata-runtime` CLI**：全部由 Rust 版 `/usr/local/bin/containerd-shim-kata-v2` 接管，`nerdctl run --rm --runtime io.containerd.kata.v2 alpine uname -a` 直接启动独立 MicroVM 内核（`Linux 6.18.62`），`nerdctl run -d -p 127.0.0.1::19500` + `nerdctl exec -i` + `nerdctl port`（返回 `127.0.0.1:<ephemeral>`）全链路退出码 `0`；
2. **gVisor `containerd-shim-runsc-v1` 日志驱动与标准流行为**：
   - 不带 `--log-driver=none` 时，`nerdctl run -d` 因 `binary://` logger URI 被 `containerd-shim-runsc-v1` 拒绝而失败；
   - 带 `--log-driver=none` 时，前台 `nerdctl run --rm` 退出码正常但无 `stdout` 回传；而 **`nerdctl run -d --log-driver=none -p 127.0.0.1::19500 --runtime io.containerd.runsc.v1` + `nerdctl exec -i`** 完整输出 `Linux ... 4.19.0-gvisor` 且 `nerdctl port` 正常映射 `127.0.0.1:<ephemeral>`；
3. **Windows WSL2 代理警告噪声免疫**：Windows 下 `nerdctl.exe` 经 `wsl.exe` 转发时可能向 `stderr` 打印 UTF-16LE/本地化代理提示，而 `stdout`（容器 ID、`nerdctl info --format "{{json .}}"`、`nerdctl port`、`exec` 标准输出）保持纯净；所有元数据解析（`DetectPlatform`、`Port`、`inspect`）必须严格只读 `stdout`，绝不混入 `stderr`。

### 2.2 密码学强制红线：mTLS 一律采用 RSA-4096（严禁 P-256 / ECDSA）

- 针对 `gvisor` `container_nesting` Sidecar 的跨沙箱 TCP 控制信道（`sidecar_tls.go`）：
  - **严禁使用 ECDSA P-256（禁止引入 `crypto/ecdsa` 或 `crypto/elliptic`）**！
  - 一次性内存根 CA、Sidecar 服务端证书与主容器客户端证书 **必须全部使用 `crypto/rsa` 生成 `4096-bit` RSA 密钥对（`rsa.GenerateKey(rand.Reader, 4096)`）并采用 `x509.SHA256WithRSA` 签名**；
  - 单测必须显式断言三张证书公钥均为 `*rsa.PublicKey` 且 `pub.N.BitLen() == 4096`。

---

## 3. 五大容器运行时全矩阵对照表

| 维度 | `podman` | `docker` | `nerdctl` | `katacontainer` | `gvisor` |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **控制面 CLI 二进制** | `podman` | `docker` | `nerdctl` | **`nerdctl`** | **`nerdctl`** |
| **`run` 附加运行时参数** | `--http-proxy=false` | 无 | 无 | `--runtime io.containerd.kata.v2` | **`--log-driver=none --runtime io.containerd.runsc.v1`** |
| **单次命令执行模式** | 前台 `run --rm` | 前台 `run --rm` | 前台 `run --rm` | 前台 `run --rm` | **`run -d` 守护 + `exec -i` + `defer rm -f -v`**（防 `--log-driver=none` 前台丢输出） |
| **容器强删参数** | `rm -f -v -t 2` | `rm -f -v`（禁 `-t`） | `rm -f -v`（禁 `-t`） | `rm -f -v`（禁 `-t`） | `rm -f -v`（禁 `-t`） |
| **`sandbox.network` 允许值** | `bridge` \| `none` \| `host` | `bridge` \| `none` \| `host` | `bridge` \| `none` \| `host` | `bridge` \| `none`（**禁 `host`**；Agent 会话须 `bridge`） | `bridge` \| `none`（**禁 `host`**；Agent 会话须 `bridge`） |
| **`resources.device` (CDI)** | 支持 | 支持（Docker 25+ CDI） | 支持 | 支持（VFIO CDI） | 支持（`runsc --nvproxy` CDI） |
| **Linux `go-plugin` 传输** | UDS（`/.sofa/plugin`） | UDS（`/.sofa/plugin`） | UDS（`/.sofa/plugin`） | **Loopback TCP `127.0.0.1::19500` + `AutoMTLS`** | **Loopback TCP `127.0.0.1::19500` + `AutoMTLS`** |
| **`container_nesting` 机制** | UDS Sidecar（`--network=container:<sc>`） | UDS Sidecar（`--network=container:<sc>`） | UDS Sidecar（`--network=container:<sc>`） | **无 Sidecar（单 Kata MicroVM 自身即虚拟机隔离 + Guest `--privileged` + 宿主 `trusted-repo` 双目录）** | **专属 `sofa-net-<hash>` + RSA-4096 mTLS `tcp://<ip>:2376` DinG Sidecar（`--cap-add all` + `--tmpfs /var/lib/docker:exec` + `--iptables=false`）** |
| **Worker 自动探测条件** | `LookPath("podman")` | `LookPath("docker")` | `LookPath("nerdctl")` | `nerdctl` + 宿主/VM 内 (`containerd-shim-kata-v2` \| `kata-runtime`) + `/dev/kvm` | `nerdctl` + 宿主/VM 内 (`containerd-shim-runsc-v1` \| `runsc`) |
| **自动注入调度硬约束** | 无（兼容存量无属性桩测试） | `runtime set_contains docker` | `runtime set_contains nerdctl` | `runtime set_contains katacontainer` **+（仅当配置 `container_nesting` 时）`cpu.nested_virt = true`** | `runtime set_contains gvisor` |

---

## 4. 严格边界与零侵入红线（NON-NEGOTIABLE）

1. **零控制面 Actor 侵入 & 零 `wontonsched` 改动**：
   - `NodeActor`（`internal/actor/node/actor.go:3001`）与 `MergeActor`（`internal/actor/merge/actor.go:2066`）均已统一通过 `sandboxspec.SchedulerDemandFor(cfg)` 派生 `Constraints`；本轨道**严禁修改 `internal/actor/*` 下任何文件及 `internal/third_party/wontonsched/*`**，与 Track A（`122`–`129`）、Track B（`130`–`132`）、Track C（`133`–`134`）100% 正交。
2. **密码学算法硬红线**：
   - 任何新增 mTLS 证书签发代码 **一律强制使用 `RSA 4096`（`rsa.GenerateKey(rand.Reader, 4096)` + `x509.SHA256WithRSA`），严禁使用 `P-256` / `ECDSA`**。
3. **100% 存量测试向后兼容**：
   - `sandbox.runtime = "podman"`（或空）在 `SchedulerDemandFor` 中不自动追加 `runtime` 约束，保留 `"kirk"` 既有校验分支；`podman` / `docker` / `nerdctl` 既有 UDS Sidecar 与系统提示词保持 100% 向后兼容。

---

## 5. 全量保姆级微切片拆分总表（`135`–`142`，共 8 个单领域微切片）

> **防巨石铁律**：针对下游开发 Agent 认知负荷约束，本轨道严格按「单切片聚焦 1–2 个紧密关联包、绝不单切片跨 Go 后端与 Vue 前端混改」拆分为 8 个保姆级微切片：

| 切片编号 | 蓝图文档 | 核心目录 / 文件范围 | 前置依赖 | 核心交付物 |
| :---: | :--- | :--- | :---: | :--- |
| **`135`** | [135-sandbox-schema-and-nested-virt-demand.md](./135-sandbox-schema-and-nested-virt-demand.md) | `internal/sandbox/spec/{schema,demand}*.go`（仅 4 个文件） | 无 | `katacontainer` & `gvisor` HCL Schema（放行 CDI `resources.device`、DinG 默认推导、禁 `network="host"`、`cpu.nested_virt` 约束白名单）+ `SchedulerDemandFor` 仅对带 `container_nesting` 的 `katacontainer` 自动注入 `cpu.nested_virt = "true"` 硬约束 |
| **`136`** | [136-worker-nested-virt-and-shim-probing.md](./136-worker-nested-virt-and-shim-probing.md) | `internal/sysinfo/{nested_virt,probe,cdi}*.go`<br/>`internal/cli/{worker_cmd,server_cmd}*.go` | `135` | Linux 原生 `sysfs`/`/dev/kvm` 与 Rancher Desktop `rdctl` VM `VirtReader` 探测、输出 `Attributes["cpu.nested_virt"]`、发现 `nerdctl` 下 `katacontainer`/`gvisor` shim、暴露 `--nested-virt` / `SOFA_WORKER_NESTED_VIRT` |
| **`137`** | [137-sandbox-multi-runtime-engine-core.md](./137-sandbox-multi-runtime-engine-core.md) | `internal/sandbox/runtime/{backend,spec,podman}*.go`（仅单包 5 个文件） | `135` | `ResolveContainerBackend`、`PodmanEngine` 单进程多运行时容器账本、剔除 `docker`/`nerdctl` `rm -t 2`、`NodeContainerLayout` 隔离内核 TCP `19500` 端口映射、以及 `gvisor` 独立 `runGatekeeper` `run -d --log-driver=none` + `exec -i` 标准流保真 |
| **`138`** | [138-harness-tcp-bridge-and-launcher-wiring.md](./138-harness-tcp-bridge-and-launcher-wiring.md) | `internal/harness/runtime/{container_runner,exec_runner}*.go`<br/>`internal/worker/{runner,daemon}/*.go`<br/>`internal/cli/{worker_cmd,server_cmd}.go` | `137` | 跨内核 `ExecRunnerSpec.UseTCPPlugin` + `NormalizePublishedLoopbackAddr`、其余 4 处容器启动入口统一经 `ResolveContainerBackend` 路由至 `nerdctl`（含 `OneShotContainerRunner` `gvisor` `run -d`+`exec -i` 保真捕获）、取消 CLI 默认 `rtBin="podman"` 硬编码 |
| **`139`** | [139-kata-native-nesting-and-rsa4096-mtls-pki.md](./139-kata-native-nesting-and-rsa4096-mtls-pki.md) | `internal/sandbox/runtime/{sidecar_tls,spec,podman}*.go`<br/>`internal/cli/{worker_cmd,server_cmd}.go` | `136`, `138` | `katacontainer` + `container_nesting` 无 Sidecar 单 MicroVM 直跑 + Worker `HostNestedVirt` 二次 Fail-Closed 门禁；独立交付纯 Go **强制 RSA-4096（严禁 ECDSA/P-256）** `SidecarTLSBundle` 双向 TLS 签发器与握手单测 |
| **`140`** | [140-gvisor-ding-sidecar-prompt-and-tier2-e2e.md](./140-gvisor-ding-sidecar-prompt-and-tier2-e2e.md) | `internal/sandbox/runtime/{sidecar,spec,podman}*.go`<br/>`internal/worker/runner/prompt_contract*.go`<br/>`internal/sandbox/runtime/multi_runtime_integration_test.go`<br/>`docs/hcl-contract.md` | `139` | `gvisor` 专属 `sofa-net-<hash>` + RSA-4096 mTLS DinG Sidecar 编排与五步逆序无残留回收、Kata/gVisor 系统提示词差异化适配、本机 `nerdctl` Kata/gVisor Tier 2 真机集成测试与 `docs/hcl-contract.md` 同步 |
| **`141`** | [141-workers-api-and-cli-runtime-nested-virt.md](./141-workers-api-and-cli-runtime-nested-virt.md) | `internal/server/workers_handlers.go`<br/>`internal/cli/workers_cmd.go`<br/>`internal/uidemo/workers.go`（纯 Go 5 个文件） | `136` | `GET /api/v1/workers`（及 MCP `sofa://workers/capacity`）新增 `supported_runtimes` 与 `nested_virt` 并白名单放行 `cpu.nested_virt`、`sofa workers list` 新增 `RUNTIMES`/`NESTED_VIRT` 列、`--ui-demo` 多运行时演示数据更新 |
| **`142`** | [142-web-ui-workers-runtime-and-nested-virt.md](./142-web-ui-workers-runtime-and-nested-virt.md) | `web/src/api/types.ts`<br/>`web/src/views/WorkersView.{vue,spec.ts}`（纯前端 3 个文件） | `141` | Vue 3 `WorkersView` 消费 `supported_runtimes` 渲染全运行时胶囊、新增 `Nested Virt: On/Off` 徽标与 `Nested Virt Only` 筛选开关及 Vitest 单测 |
