# 分片 043：嵌套容器 Sidecar 运行时、Pod 共享网络命名空间与原生命名卷生命周期

## 1. 目标与边界

1. 在 `internal/sandbox/runtime` 中实现受管嵌套容器 Sidecar 引擎：当 `SessionMountLayout.Sandbox.ContainerNesting != nil`（或 `GatekeeperRunSpec.Sandbox.ContainerNesting != nil`）时，自动创建原生 Linux 命名卷（Socket 卷 `sofa-sock-<id>`、共享临时卷 `sofa-tmp-<id>`，以及可选外部传入的持久化镜像存储卷 `NestingStorageVolume`）。
2. 构建纯函数 `BuildSidecarRunArgs`，支持 `quay.io/podman/stable:v5.4` 与 `docker:27-dind-rootless` 两种守护进程启动命令、`privileged = true`（`--privileged`）与 `privileged = false`（`--device /dev/fuse` + `--security-opt`）切换、`registry_mirror` 注入、外层 `podman` 下的 `--http-proxy=false`，以及 Pod 网络命名空间承载（含 Agent 会话的 `-p 127.0.0.1::19500` 端口发布）。
3. 实现带 `startup_timeout` 限时的 Sidecar 就绪探针（`podman info` / `docker info` 轮询），并在主容器 `BuildRunArgs` 中支持 `--network=container:<sidecar>`、挂载共享 `sofa-sock-<id>`（`/.sofa/engine`）与 `sofa-tmp-<id>`（`/tmp`），自动向主容器注入 `CONTAINER_HOST` / `DOCKER_HOST` / `TESTCONTAINERS_RYUK_DISABLED`。
4. 在 `PodmanEngine`（`StartDetached`、`Port`、`RemoveContainer`、`RunGatekeepers`）中实现主容器与伴生 Sidecar + 临时命名卷的原子配对与 `defer` 级零泄漏销毁（同时提供 `CreateVolume` / `RemoveVolume` 供分片 `044` 管理跨轮次 Work 存储卷）。
5. 提供 Tier 1 参数矩阵/探针/清理单测与 Tier 2 真实 Podman-in-Podman 集成测试（覆盖嵌套 `podman run`、`/tmp` 与 `/workspace` 卷挂载，以及 `127.0.0.1:<port>` 端口直通）。

**前置依赖**：`042`。

---

## 2. 涉及包与文件清单

- `internal/sandbox/runtime/{spec.go,sidecar.go,podman.go,podman_test.go,podman_integration_test.go}`

---

## 3. 实现细则与防坑约束

1. **命名卷与容器内的固定挂载布局（`internal/sandbox/runtime/sidecar.go` & `spec.go`）**：
   - 定义常量：
     - `ContainerNestingSocketDir = "/.sofa/engine"`
     - `ContainerNestingSocketPath = "/.sofa/engine/engine.sock"`
     - `ContainerNestingSocketURI = "unix:///.sofa/engine/engine.sock"`
   - `SessionMountLayout` 与 `GatekeeperRunSpec` 新增可选字段 `NestingStorageVolume string`（非空时挂载至 Sidecar 的镜像存储目录：内层 `podman` 为 `/var/lib/containers`，内层 `docker` 为 `/home/rootless/.local/share/docker`；为空时使用一次性匿名存储随 Sidecar 销毁）；
   - 每个启用嵌套的会话在启动前通过 `<runtimeBin> volume create` 创建两个专属命名卷：`sofa-sock-<shortID>` 与 `sofa-tmp-<shortID>`；
   - 主容器与 Sidecar **均**挂载 `-v sofa-sock-<shortID>:/.sofa/engine:rw`（`AF_UNIX` `connect()` 需要套接字写权限）与 `-v sofa-tmp-<shortID>:/tmp:rw`，并挂载相同的 `/workspace`（含只读 `.git` 保护）。
2. **`BuildSidecarRunArgs` 与 `registry_mirror` / `privileged` 处理**：
   - Sidecar 始终承载外层网络与端口发布：`--network <sandbox.Network>`，且当主容器 `PublishPluginPort == true` 时，`-p 127.0.0.1::19500` 挂在 **Sidecar** 上（主容器改用 `--network=container:<sidecarName>` 共享同一网卡与端口映射，`PodmanEngine.Port(ctx, mainName, 19500)` 自动透明转发查询对应的 `sidecarName`！）；
   - Sidecar **严禁**开启 `--network=host`（除非外层 `sandbox.Network == "host"`）、**严禁** `--pid=host`、**严禁**传入任何业务密钥；外层 `runtime == "podman"` 时同样必带 `--http-proxy=false`；
   - `Privileged == true` 时附加 `--privileged`；`Privileged == false` 时附加 `--security-opt seccomp=unconfined`、`--security-opt apparmor=unconfined`、`--security-opt label=disable` 与 `--device /dev/fuse`；
   - 启动入口与 `registry_mirror`：
     - 内层 `runtime == "podman"`：入口运行 `sh -euc` 先 `chmod 0777 /.sofa/engine /tmp`，若配置了 `registry_mirror` 则在 `/etc/containers/registries.conf.d/99-sofa-mirror.conf`（或 `CONTAINERS_REGISTRIES_CONF` 指向的 `/.sofa/engine/registries.conf`）写入无拼接注入风险的 TOML mirror 配置，随后 `exec podman system service --time=0 unix:///.sofa/engine/engine.sock`；
     - 内层 `runtime == "docker"`：运行 `dockerd-rootless.sh --host=unix:///.sofa/engine/engine.sock`（若配置了 `registry_mirror` 则追加 `--registry-mirror=<url>`）。
3. **主容器网络与环境变量注入（`BuildRunArgs`）**：
   - 当附带 Sidecar 时，主容器使用 `--network=container:<sidecarName>`（且不再重复传 `-p`）；
   - 自动注入环境变量（置于用户显式 `layout.Env` 之前，使显式配置仍可按需覆盖）：
     - 内层 `"podman"`：`CONTAINER_HOST=unix:///.sofa/engine/engine.sock`、`DOCKER_HOST=unix:///.sofa/engine/engine.sock`、`TESTCONTAINERS_RYUK_DISABLED=true`；
     - 内层 `"docker"`：`DOCKER_HOST=unix:///.sofa/engine/engine.sock`；
     - 注意：当挂载共享卷 `/tmp` 时，主容器固定 `HOME=/tmp/sofa-home` 需在启动或卷初始化时确保目录存在或由 `Podman` 卷自动可用。
4. **就绪探针与原子清理（`PodmanEngine`）**：
   - Sidecar 启动后，在 `startup_timeout` 时限内每 `250ms` 执行 `<runtimeBin> exec -e CONTAINER_HOST=unix:///.sofa/engine/engine.sock -e DOCKER_HOST=unix:///.sofa/engine/engine.sock <sidecarName> <podman|docker> info`，首次返回退出码 `0` 即视为就绪；
   - 若探针超时或后续主容器启动失败，立即逆序执行 `rm -f <main>` → `rm -f <sidecar>` → `volume rm -f <sockVol> <tmpVol>`（绝不误删外部传入的 `NestingStorageVolume`！）；
   - `PodmanEngine` 内部维护线程安全的 `mainContainer -> sidecarResources{sidecarName, sockVol, tmpVol}` 映射，`Port()` 自动重定向至 `sidecarName`，`RemoveContainer(mainName)` 自动连带移除 `sidecarName`、`sockVol` 与 `tmpVol`；`RunGatekeepers` 在单次门禁命令外层包裹相同的启动、探针与 `defer` 清理。

---

## 4. 必测 TDD Red → Green 用例清单

- **Tier 1 单测（`podman_test.go`）**：
  - `BuildSidecarRunArgs` 覆盖 `podman` / `docker` 两种内层引擎、`privileged = true` vs `false` 参数差异、`registry_mirror` 配置生成、外层 `podman` 的 `--http-proxy=false`、`-p 127.0.0.1::19500` 归属转移以及 Sidecar `resources` 限制；
  - 主容器 `BuildRunArgs` 在配对 Sidecar 时输出 `--network=container:<sidecar>`、挂载 `sofa-sock-*` 与 `sofa-tmp-*`，并准确注入 `CONTAINER_HOST` / `DOCKER_HOST` / `TESTCONTAINERS_RYUK_DISABLED`；
  - 基于录制式 fake `CommandRunner` 的生命周期测试：验证就绪探针重试成功、探针超时自动清理 Sidecar 与两个临时卷、`Port()` 转发至 Sidecar、`RemoveContainer()` 连带清理 Sidecar 与临时卷但保留外部 `NestingStorageVolume`，以及 `RunGatekeepers` 前后 Sidecar 启停顺序。
- **Tier 2 真实 Podman 集成测试（`podman_integration_test.go`，`//go:build integration`）**：
  - 在配置了 `container_nesting {}` 的真实 Podman 沙箱中：
    1. 主容器执行 `podman run --rm alpine:latest echo nested-ok` 成功输出 `nested-ok`；
    2. 主容器在 `/tmp` 下创建临时目录并通过 `podman run --rm -v /tmp/...:/data:ro alpine:latest cat /data/hello.txt` 读取成功；
    3. 主容器通过内层 `podman run -d -p 18080:18080` 启动回显/HTTP 服务，在主容器内直连 `127.0.0.1:18080` 通信成功；
    4. 调用 `RemoveContainer` 后验证 `podman ps -a` 与 `podman volume ls` 中无残留的 `sofa-` Sidecar 容器或 `sofa-sock-*` / `sofa-tmp-*` 卷。
