# 分片 140：`katacontainer` 双 MicroVM 与 `gvisor` DinG 统一 RSA-4096 mTLS Sidecar 编排、系统提示词适配、Tier 2 真机插件联调与 HCL 契约同步

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [multi-runtime-sandbox-and-nested-virt-scheduling-design.md](./multi-runtime-sandbox-and-nested-virt-scheduling-design.md) §1–§5。
> **前置依赖**：`139`（全仓清零 `ECDSA P-256` 与两阶段预生成 `PrepareSidecarTLSBundle` / `ActivateServerCert` PKI 底座）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：
  1. 基于分片 `139` 已就绪的两阶段 `SidecarTLSBundle`（**RSA-4096**），将 `katacontainer`（双平级 L1 MicroVM：非特权主 MicroVM + 独立 Docker Sidecar MicroVM）与 `gvisor`（非特权主 Sentry + 独立 DinG Sidecar Sentry）的 `container_nesting` **100% 统一收敛至同一套专属 CNI 网桥（`sofa-net-<hash>`）+ `RSA-4096` 双向 TLS Sidecar（`:2376`）编排引擎**，完成启动、IP 探测、`< 2ms` 服务端证书激活、`0600` 探针就绪检查、`Port()` 主容器路由、工作区 `UID 0` 权限归还与五步逆序无残留清理；
  2. 更新 `internal/worker/runner/prompt_contract.go`，对 `IsIsolatedKernelRuntime(sandboxRuntime)`（`katacontainer` 与 `gvisor`）统一输出隔离内核 mTLS Sidecar 系统提示词（`podman`/`docker`/`nerdctl` 既有提示词一字不改）；
  3. 编写 `//go:build integration` Tier 2 真机集成测试（覆盖本机 `nerdctl` 下的 `katacontainer` 与 `gvisor`，**含 `NewExecContainerOpener` 真实拉起测试 Harness 插件完成 `:19500` RSA-4096 TCP `GetCapabilities` 往返断言**）并同步 `docs/hcl-contract.md`。
- **实机验证过的两条死命令与禁区（违反必崩！）**：
  - **[死命令 1] 严禁对 `katacontainer` 或 `gvisor` 的主容器或 Sidecar 传 `--privileged`！**
    - 实测 Kata 4.4.0 下 `nerdctl run --privileged --runtime io.containerd.kata.v2` 会因 `nerdctl` 注入宿主机全部 `/dev/*` 触发 `containerd-shim-kata-v2` VFIO `get_host_path` 错误直接崩溃！
    - **`katacontainer` Sidecar 与 `gvisor` Sidecar 一律统一使用 `--cap-add all --security-opt seccomp=unconfined`**（且主沙箱零 `--cap-add`、零特权），实测在 Kata 4.4.0 独立 Guest 内核内已具备完整 `CAP_SYS_ADMIN`、`losetup` 与原生 `iptables` 能力！
  - **[死命令 2] 严禁直接将宿主卷 `-v <storeVol>:/var/lib/docker:rw` 挂到 `katacontainer` 或 `gvisor` 的 `/var/lib/docker`！**
    - `WorkerRunner` 在 Work 阶段始终传入 `NestingStorageVolume = "sofa-work-store-<hash>"`。实测 Kata 4.4.0 的 `/` 与 `-v` 挂载均为 `virtiofs`（直接跑 `overlay2` 必报 `EINVAL: Invalid argument`），而 gVisor 的 `-v` 挂载为 `gofer`（同样破坏 `overlay2`）！
    - **必须严格执行**：`gvisor` Sidecar 始终挂 `--tmpfs /var/lib/docker:exec`；`katacontainer` Sidecar 无 `NestingStorageVolume` 时挂 `--tmpfs /var/lib/docker:exec`，有 `NestingStorageVolume` 时挂到 `/.sofa/docker-backing:rw` 并在启动脚本内通过稀疏 `ext4` loop 镜像（失败自动回退 `tmpfs`）挂载 `/var/lib/docker`！
  - **严禁**改动 `podman`/`docker`/`nerdctl` 既有的 UDS Sidecar 路径；**严禁**修改 `internal/actor/*`、`wontonsched` 或 `web/*`。

---

## 2. 精确修改与新增文件清单（共 9 个文件）

| 操作 | 相对路径 | 职责说明 |
| :---: | :--- | :--- |
| Modify | `internal/sandbox/runtime/sidecar.go` | 新增 `nestingNetworkName`、`BuildIsolatedSidecarRunArgs`（统一服务 `katacontainer` 与 `gvisor`）、`isolatedSidecarProbeArgs` |
| Modify | `internal/sandbox/runtime/spec.go` | 新增 `isolatedNestingAttach` 与 `buildRunArgsWithNesting`：主沙箱零特权、挂 `--network sofa-net-<suffix>`、保留 `-p 127.0.0.1::19500`、注入 `DOCKER_HOST` / `DOCKER_TLS_VERIFY=1` / `DOCKER_CERT_PATH` / `SOFA_NESTING_HOST` / `TESTCONTAINERS_*` |
| Modify | `internal/sandbox/runtime/podman.go` | `sidecarResources` 扩展 `{networkName, tlsOuterDir, isolatedBridge}`、`prepareIsolatedNestingRunArgs`（同时接管 `katacontainer` 与 `gvisor`）、`Port()` 按 `!res.isolatedBridge` 查主容器、清理前归还 `/workspace` 权限与五步逆序清理 |
| Modify | `internal/sandbox/runtime/podman_test.go` | 表驱动单测 `katacontainer` 与 `gvisor` 双运行时 Sidecar 完整 CLI 序列、无 `--privileged`、存储卷隔离、`Port()` 路由及失败五步逆序回滚 |
| Modify | `internal/worker/runner/prompt_contract.go`、`prompt_contract_test.go` | `renderContainerNestingSection` 对 `IsIsolatedKernelRuntime` 统一输出隔离 Sidecar mTLS 提示词并补齐黄金单测 |
| Create | `internal/sandbox/runtime/multi_runtime_integration_test.go` | `//go:build integration`：本机真实 `docker`/`nerdctl`/`katacontainer`/`gvisor` 容器生命周期 + `NewExecContainerOpener` `:19500` `GetCapabilities` 真机联调 |
| Modify | `docs/hcl-contract.md` | 更新 `sandbox.runtime` 枚举、隔离内核 `network = "bridge"` 与双沙箱 RSA-4096 mTLS `container_nesting` 契约、`cpu.nested_virt` 调度属性说明 |

---

## 3. 手把手保姆级执行步骤（严格按 Step 1 → Step 5 顺序执行）

### Step 1（Red）：先在 `podman_test.go` 与 `prompt_contract_test.go` 写失败单测

1. 在 `internal/sandbox/runtime/podman_test.go` 新增 `TestIsolatedKernelContainerNestingLifecycleAndRollback`（表驱动覆盖 `runtime = "katacontainer"` 与 `runtime = "gvisor"`，并设置 `NestingStorageVolume: "sofa-work-store-abc"`）：
   - 当 `fakeRunner` 对 `inspect` 返回 `"10.89.0.2\n"`、对 `exec ... docker ... info` 返回 `exitCode = 0`、对 `port <main> 19500` 返回 `"19500/tcp -> 0.0.0.0:56789\n"` 时：
     1. **Sidecar 启动参数断言**：
        - 两者均依次执行 `nerdctl network create sofa-net-<suffix>` → `nerdctl volume create sofa-tmp-<suffix>` → `nerdctl run -d ... --name sofa-sc-<suffix> --network sofa-net-<suffix> ... --cap-add all --security-opt seccomp=unconfined ...`；
        - **安全红线断言**：主沙箱与 Sidecar 的参数中**均绝对不包含 `"--privileged"` 或 `"/dev/fuse"`**！
        - **`katacontainer` 特有断言**：含 `"--runtime", "io.containerd.kata.v2"`、挂载 `"sofa-work-store-abc:/.sofa/docker-backing:rw"`（绝不直接挂到 `/var/lib/docker`），启动脚本包含 Cgroup v2 / `/proc/sys` 重挂与 `/sys/fs/cgroup/init` 迁移、`/dev/loop-control` 与 `/dev/loop0` `mknod`、`truncate -s 64G`、`e2fsck -pf`、回退 `stderr` 告警以及 `dind dockerd` 包装（且 `dockerd` 参数**不含** `--iptables=false`）；
        - **`gvisor` 特有断言**：含 `"--log-driver=none", "--runtime", "io.containerd.runsc.v1"`、含 `"--tmpfs", "/var/lib/docker:exec"`（忽略 `sofa-work-store-abc` 直挂），且 `dockerd` 命令含 `--iptables=false --ip6tables=false`；
     2. **主沙箱参数与 `Port()` 路由断言**：
        - 主沙箱含 `--network sofa-net-<suffix>`、`-p 127.0.0.1::19500`、`-v <clientTLSDir>:/.sofa/engine-tls:ro`、`-e DOCKER_HOST=tcp://10.89.0.2:2376`、`-e DOCKER_TLS_VERIFY=1`、`-e DOCKER_CERT_PATH=/.sofa/engine-tls`、`-e SOFA_NESTING_HOST=10.89.0.2`、`-e TESTCONTAINERS_HOST_OVERRIDE=10.89.0.2`；
        - 调用 `Port(ctx, mainName, 19500)` 查询的目标容器名**必须是 `mainName`**（绝不是 `sofa-sc-<suffix>`），且返回 `"127.0.0.1:56789"`；
     3. **逆序清理与失败回滚断言**：
        - `StopNodeContainer(ctx, mainName)` 销毁 `mainName` → 归还 `/workspace` 权限并销毁 `sofa-sc-<suffix>` → 删除 `sofa-tmp-<suffix>` → `nerdctl network rm sofa-net-<suffix>` → `os.RemoveAll(sofa-etls-*)`；
        - 注入主容器 `run` 失败时，断言 Sidecar、`sofa-tmp-*`、`sofa-net-*` 与宿主机 `sofa-etls-*` 均被完整回滚，零泄漏！
2. 在 `internal/worker/runner/prompt_contract_test.go` 新增测试：
   - `SandboxRuntime: "katacontainer"` 与 `SandboxRuntime: "gvisor"` 开启 `ContainerNesting` 时：均输出统一的隔离 Sidecar mTLS 提示词，包含 `"DOCKER_TLS_VERIFY=1"`、`"DOCKER_CERT_PATH=/.sofa/engine-tls"`、`"$SOFA_NESTING_HOST:<port>"`、`"TESTCONTAINERS_HOST_OVERRIDE"`，且**不包含** `"unix:///.sofa/engine/engine.sock"`；
   - 既有 `podman` / `docker` / `nerdctl` 测试保持 100% 不变。

---

### Step 2（Green）：在 `sidecar.go` 与 `spec.go` 实现统一隔离内核 Sidecar 构造器

1. 在 `internal/sandbox/runtime/sidecar.go` 新增：
   - `func nestingNetworkName(mainContainerName string) string { return "sofa-net-" + nestingSuffix(mainContainerName) }`
   - `func buildIsolatedSidecarScript(isGVisor, hasBackingVol, hasMirror bool, waitTicks int) string`：
     - `waitTicks` 由 `int(startupTimeout / (50 * time.Millisecond))` 动态计算（若 `< 300` 则取 `300`，不再硬编码 15s！）：
       ```go
       if waitTicks < 300 {
       	waitTicks = 300
       }
       waitTLS := fmt.Sprintf(
       	`chmod 0777 /tmp && i=0 && while [ ! -s /.sofa/engine-tls-server/ready ]; do i=$((i+1)); if [ "$i" -ge %d ]; then echo "sofa: timed out waiting for sidecar mTLS bundle" >&2; exit 1; fi; sleep 0.05; done`,
       	waitTicks,
       )
       ```
     - **Kata Guest 非 `--privileged` 内核预初始化与 `64G` 稀疏 `ext4` 自愈挂载（实机验证必填）**：
       - **① Cgroup v2 根组迁移与 `/proc/sys` 可写重挂（仅 `!isGVisor`，解决无 `--privileged` 下 `/sys/fs/cgroup` 与 `/proc/sys` 被挂为 `ro` 及 `moby#43093` `cgroup.subtree_control: device or resource busy`）**：
         ```go
         prepKataKernel := `mount -o remount,rw /proc/sys 2>/dev/null || true; ` +
         	`mount -o remount,rw /sys 2>/dev/null || true; ` +
         	`mount -o remount,rw /sys/fs/cgroup 2>/dev/null || true; ` +
         	`if [ -f /sys/fs/cgroup/cgroup.controllers ]; then ` +
         	`mkdir -p /sys/fs/cgroup/init && ` +
         	`xargs -rn1 < /sys/fs/cgroup/cgroup.procs > /sys/fs/cgroup/init/cgroup.procs 2>/dev/null || true; ` +
         	`sed -e 's/ / +/g' -e 's/^/+/' < /sys/fs/cgroup/cgroup.controllers > /sys/fs/cgroup/cgroup.subtree_control 2>/dev/null || true; ` +
         	`fi`
         ```
       - **② 稀疏 `64G` `ext4` loop 持久化存储（仅 `!isGVisor && hasBackingVol`）**：无 `--privileged` 时 Kata 容器 `/dev` 默认不含 `/dev/loop-control` 与 `/dev/loop0..7`，必须先 `mknod` 补建；首次创建 `64G` 稀疏镜像（`virtiofs` 不预占宿主机物理空间），跨轮次复用前序 `rm -f`（`SIGKILL`）遗留镜像时先跑 `e2fsck -pf` 自动修复脏日志（注：`e2fsck` 正常修复返回码为 `1` 或 `2`）；若 `mount -o loop` 仍失败，**必须向 `stderr` 打印明确告警**后再回退 `tmpfs`：
         ```go
         prepStorage := `mkdir -p /var/lib/docker && (` +
         	`[ -e /dev/loop-control ] || mknod -m 0660 /dev/loop-control c 10 237 2>/dev/null || true; ` +
         	`for n in 0 1 2 3 4 5 6 7; do [ -b "/dev/loop$n" ] || mknod -m 0660 "/dev/loop$n" b 7 "$n" 2>/dev/null || true; done; ` +
         	`img=/.sofa/docker-backing/docker.ext4; ` +
         	`if [ ! -f "$img" ]; then truncate -s 64G "$img" && mkfs.ext4 -F -q "$img"; ` +
         	`else e2fsck -pf "$img" >/dev/null 2>&1 || [ "$?" -le 2 ]; fi && ` +
         	`mount -o loop "$img" /var/lib/docker` +
         	`) || { echo "sofa: warning: failed to loop-mount /.sofa/docker-backing/docker.ext4; falling back to volatile tmpfs for /var/lib/docker" >&2; mount -t tmpfs -o exec tmpfs /var/lib/docker; }`
         ```
     - **`dockerd` 启动命令**：
       - `gvisor`：`exec dockerd --iptables=false --ip6tables=false --host=tcp://0.0.0.0:2376 --tlsverify --tlscacert=/.sofa/engine-tls-server/ca.pem --tlscert=/.sofa/engine-tls-server/server-cert.pem --tlskey=/.sofa/engine-tls-server/server-key.pem`（可选 `--registry-mirror="$1"`）；
       - `katacontainer`：复用 `docker:27-dind` 官方 `dind` 包装器（带 `command -v dind` 安全兜底，完成 `securityfs`/AppArmor/FD 收尾），且**不传 `--iptables=false --ip6tables=false`**（保留 Kata Guest Linux 6.18 完整桥接网络与容器间 DNS/端口映射能力）：
         `if command -v dind >/dev/null 2>&1; then exec dind dockerd --host=tcp://0.0.0.0:2376 ...; else exec dockerd --host=tcp://0.0.0.0:2376 ...; fi`。
   - `func BuildIsolatedSidecarRunArgs(layout SessionMountLayout, sidecarName, networkName, tmpVol, tlsServerHostDir string) ([]string, error)`：
     - 校验 `sandboxspec.IsIsolatedKernelRuntime(layout.Sandbox.Runtime)` 为 `true`，通过 `ResolveContainerBackend(layout.Sandbox.Runtime, "")` 取 `ExtraRunFlags` 与 `OCIRuntime`；
     - 构造头部：`["run", "-d"]` + `backend.ExtraRunFlags...` + `["--runtime", backend.OCIRuntime, "--name", name, "--network", netName, "-e", "HOME=/tmp/sofa-home", "-e", "TMPDIR=/tmp", "--cap-add", "all", "--security-opt", "seccomp=unconfined"]`（**严禁传 `--privileged`**！）；
     - 附加 `nesting.Resources`（`--cpus` / `--memory`）；
     - 挂载 `-v <absTLSServerDir>:/.sofa/engine-tls-server:ro` 与 `-v <tmpVol>:/tmp:rw`；
     - 存储卷挂载：
       - 若 `isGVisor` 或 `strings.TrimSpace(layout.NestingStorageVolume) == ""`：追加 `"--tmpfs", "/var/lib/docker:exec"`；
       - 否则（`katacontainer` 且 `NestingStorageVolume != ""`）：追加 `"-v", storeVol + ":/.sofa/docker-backing:rw"`；
     - 追加 `workspaceMounts`（不追加外层 `AllocatedDevices`），最后追加 `"--entrypoint", "/bin/sh", image, "-euc", script, "sh", mirror`。
   - `func isolatedSidecarProbeArgs(sidecarName string) []string`（以 Sidecar 默认 `UID 0` 直接读取 `139` 生成的 `0600` 专用探针凭据）：
     ```go
     return []string{
     	"exec",
     	sidecarName,
     	"docker",
     	"--host=tcp://127.0.0.1:2376",
     	"--tlsverify",
     	"--tlscacert=/.sofa/engine-tls-server/ca.pem",
     	"--tlscert=/.sofa/engine-tls-server/probe-cert.pem",
     	"--tlskey=/.sofa/engine-tls-server/probe-key.pem",
     	"info",
     }
     ```
2. 在 `internal/sandbox/runtime/spec.go`：
   - 新增内部结构 `type isolatedNestingAttach struct { networkName, tmpVol, tlsClientHostDir, sidecarIP string }`，将 `buildRunArgs(layout, sidecarName)` 重构为 `buildRunArgsWithNesting(layout, sidecarName, iso *isolatedNestingAttach)`：
     - 当 `iso != nil` 时：
       - 主沙箱**零特权**，挂载 `--network <iso.networkName>`；
       - 当 `layout.PublishPluginPort` 为 `true` 时**照常为主沙箱注入 `"-p", "127.0.0.1::19500"`**；
       - 在 `HandshakeEnv` 之前注入 `DOCKER_HOST=tcp://<sidecarIP>:2376`、`DOCKER_TLS_VERIFY=1`、`DOCKER_CERT_PATH=/.sofa/engine-tls`、`SOFA_NESTING_HOST=<sidecarIP>`、`TESTCONTAINERS_HOST_OVERRIDE=<sidecarIP>`、`TESTCONTAINERS_RYUK_DISABLED=true`；
       - 在 `workspaceMounts` 之前挂载 `-v <absTLSClientHostDir>:/.sofa/engine-tls:ro` 与 `-v <iso.tmpVol>:/tmp:rw`（确保 `/workspace/.git:ro` 掩码仍在最末尾！）。

---

### Step 3（Green）：在 `podman.go` 串联统一隔离内核 Sidecar 生命周期与五步逆序清理

1. 扩展 `sidecarResources`：`{sidecarName, sockVol, tmpVol, networkName, tlsOuterDir string; isolatedBridge bool}`。
2. 在 `Port()`（第 `609` 行）：`if res, ok := e.lookupSidecar(containerName); ok && !res.isolatedBridge && strings.TrimSpace(res.sidecarName) != "" { target = res.sidecarName }`。
3. 在 `prepareNestingRunArgs` 入口：当 `sandboxspec.IsIsolatedKernelRuntime(layout.Sandbox.Runtime)` 为 `true` 时统一进入 `e.prepareIsolatedNestingRunArgs(ctx, layout, backend)`：
   - ① 调用 `tlsBundle, err := PrepareSidecarTLSBundle(e.tlsTempRoot)`（预先完成全部 RSA-4096 私钥落盘）；
   - ② 预登记 `e.storeSidecar(mainName, res)` 与 `e.rememberContainer(res.sidecarName, backend)`（任何后续步骤报错均直接调 `e.releaseSidecarResources` 一键完整回滚）；
   - ③ `nerdctl network create sofa-net-<suffix>` + `e.CreateVolume(ctx, layout.Sandbox, tmpVol)`；
   - ④ `BuildIsolatedSidecarRunArgs` 并调用 `nerdctl run -d ...` 启动独立 Sidecar；
   - ⑤ 在 `startupTimeout` 内轮询 `nerdctl inspect --format "{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}{{.NetworkSettings.IPAddress}}" <sidecar>`（**只读 `stdout`**）解析首个合法非回环 IP `sidecarIP`；
   - ⑥ 调用 `tlsBundle.ActivateServerCert(sidecarIP)`（`< 2ms` 落盘 `server-cert.pem` 与 `ready`）；
   - ⑦ 用 `isolatedSidecarProbeArgs(res.sidecarName)` 在剩余 `startupTimeout` 内轮询 `docker ... info` 直至退出码 `0`；
   - ⑧ 返回 `buildRunArgsWithNesting(layout, "", &isolatedNestingAttach{...})`。
4. 在 `releaseSidecarResources`（五步逆序清理 + `/workspace` `UID 0` 权限归还）：
   - ① `removeContainerWithVolumes(ctx, mainContainerName)`；
   - ② 若 `res.sidecarName != ""`：若 `res.isolatedBridge` 为 `true`，先用 `2s` 独立超时尽力执行一次 `<cliBin> exec <res.sidecarName> chmod -R u+rwX,go+rX /workspace`（忽略错误，防止 rootful Sidecar 内层容器在共享 `work-workspace` 下遗留 `0000` 子目录阻塞非 root Worker 清理宿主机工作区），再调用 `removeContainerWithVolumes(ctx, res.sidecarName)`；
   - ③ 删除非空临时卷（过滤空 `res.sockVol`）；
   - ④ 若 `res.networkName != ""` 调用 `<cliBin> network rm <res.networkName>`（`isAbsentResource` 增补 `"network"` `"not found"` 幂等匹配）；
   - ⑤ 若 `res.tlsOuterDir != ""` 调用 `os.RemoveAll(res.tlsOuterDir)`；全部成功后 `e.forgetSidecar(mainContainerName)`。

---

### Step 4（Green）：更新 `prompt_contract.go`、Tier 2 真机插件联调与 `docs/hcl-contract.md`

1. 在 `internal/worker/runner/prompt_contract.go`：
   - 将 `renderContainerNestingSection(layout, in.ContainerNesting)` 扩展为 `renderContainerNestingSection(in.SandboxRuntime, layout, in.ContainerNesting)`：
     - 当 `sandboxspec.IsIsolatedKernelRuntime(sandboxRuntime)` 为 `true` 时（`katacontainer` 与 `gvisor` 100% 统一）：说明嵌套 Docker 引擎运行在独立的硬件/内核隔离 Sidecar 中，已通过双向 TLS 预配置 `DOCKER_HOST`、`DOCKER_TLS_VERIFY=1`、`DOCKER_CERT_PATH=/.sofa/engine-tls`、`SOFA_NESTING_HOST` 与 `TESTCONTAINERS_HOST_OVERRIDE`（主沙箱严禁也无需自行启动守护进程；若需从主沙箱直连内层容器端口，可通过 `$SOFA_NESTING_HOST:<published_port>` 或在内层容器使用 `--network=host` 访问 `$SOFA_NESTING_HOST:<port>`）；
     - 其余运行时（`podman`/`docker`/`nerdctl`）：**保持原第 `440-455` 行代码一字不改**！
2. 新建 `internal/sandbox/runtime/multi_runtime_integration_test.go`（顶部 `//go:build integration`）：
   - 对本机就绪的 `docker`、`nerdctl`、`katacontainer`、`gvisor`（未安装时 `t.Skipf`）：
     1. 真实执行 `StartNodeContainer`、`Exec` `uname -a`（断言 `katacontainer` 内核与宿主机不同、`gvisor` 输出含 `gvisor`）、`Port`、`RunGatekeepers` 与 `StopNodeContainer`；
     2. **真实 Harness 插件 `:19500` mTLS 往返联调**：交叉编译一个 `GOOS=linux` 最小 `pkg/harnessplugin.Serve(...)` 测试插件挂载进 `katacontainer` 与 `gvisor` 共享节点容器，通过 `harnessruntime.NewExecContainerOpener`（设置 `UseTCPPlugin: true` 与 `HostPluginPort`）真实完成一次 **RSA-4096 TCP `:19500`（含 `"0.0.0.0:19500"` → `"127.0.0.1:<HostPluginPort>"` 转换）** 的 `GetCapabilities` RPC 往返断言；
     3. **真实内层孙子容器 `docker run --rm` 端到端联调（禁止只测到 `docker info` 为止！）**：在开启 `ContainerNesting`（`docker:27-dind` 本地镜像就绪时执行，未缓存镜像则 `t.Skipf`）的 `katacontainer`（同时传入 `NestingStorageVolume` 验证 `64G` `docker.ext4` loop `overlay2`）与 `gvisor` 主沙箱内，直接通过注入的 `DOCKER_HOST` / `DOCKER_TLS_VERIFY=1` / `DOCKER_CERT_PATH=/.sofa/engine-tls` 执行 **`docker info --format '{{.Driver}}'`（断言为 `overlay2`）与一次真实的内层 `docker run --rm ... echo nested-ok`**（若外层已缓存 `alpine` 可先 `docker load` 导入 Sidecar 离线零网络执行），断言退出码 `0` 且输出 `"nested-ok"`，彻底验证 Cgroup v2 `subtree_control`、`overlay2` 与跨沙箱 `:2376` RSA-4096 mTLS 全链路畅通！
3. 更新 `docs/hcl-contract.md` 中 `sandbox` 章节的 `runtime` 枚举（`"katacontainer" | "gvisor"`）、隔离内核 `network = "bridge"` 与双沙箱 RSA-4096 mTLS `container_nesting`（`runtime = "docker"`, `"docker:27-dind"`）规则，以及 `cpu.nested_virt` 节点属性白名单说明。

---

### Step 5（Verify & Commit Gate）：格式化、全仓回归与真机 Tier 2 验证

```powershell
gofmt -s -w ./internal/sandbox/runtime ./internal/worker/runner
git diff --exit-code internal/actor/ internal/third_party/wontonsched/
go vet ./...
go test -v -race ./internal/sandbox/runtime/... ./internal/worker/runner/... -count=1
go test ./... -count=1

# 本机具备 nerdctl + Kata + gVisor 时执行 Tier 2 真机联调：
# go test -v -tags integration -run TestMultiRuntime ./internal/sandbox/runtime/... -count=1
```
