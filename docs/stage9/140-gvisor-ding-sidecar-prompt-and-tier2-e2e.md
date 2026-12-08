# 分片 140：`gvisor` Docker-in-gVisor（RSA-4096 mTLS）Sidecar 编排、系统提示词适配、Tier 2 真机联调与 HCL 契约文档同步

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [multi-runtime-sandbox-and-nested-virt-scheduling-design.md](./multi-runtime-sandbox-and-nested-virt-scheduling-design.md) §2–§5。
> **前置依赖**：`139`（`SidecarTLSBundle` RSA-4096 签发器与 `katacontainer` 原生嵌套）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：
  1. 基于分片 `139` 已就绪的 `SidecarTLSBundle`（**RSA-4096**），完成 `sandbox.runtime = "gvisor"` 开启 `container_nesting` 时的 **专属 CNI 网络（`sofa-net-<hash>`）+ 官方 Docker-in-gVisor（DinG）mTLS Sidecar** 启动、IP 探测、就绪检查、`Port()` 主容器路由与五步逆序无残留清理；
  2. 更新 `internal/worker/runner/prompt_contract.go`，使 `katacontainer`（单 MicroVM 原生嵌套）与 `gvisor`（RSA-4096 mTLS DinG Sidecar + `$SOFA_NESTING_HOST`）获得准确的系统提示词（同时保证 `podman`/`docker`/`nerdctl` 提示词一字不改）；
  3. 编写 `//go:build integration` Tier 2 真机集成测试（覆盖本机 `podman`/`docker`/`nerdctl`/`katacontainer`/`gvisor`）并同步 `docs/hcl-contract.md`。
- **严禁触碰的禁区**：
  - **严禁**对 `gvisor` Sidecar 传递 `--privileged`、`--device /dev/fuse`、`-p 2376` 或外层 GPU `deviceArgs`；
  - **严禁**改动 `podman`/`docker`/`nerdctl` 既有的 UDS Sidecar 路径；
  - **严禁**修改 `internal/actor/*`、`wontonsched` 或 `web/*`（Web UI 属于独立分片 `142`）。

---

## 2. 精确修改与新增文件清单（共 9 个文件）

| 操作 | 相对路径 | 职责说明 |
| :---: | :--- | :--- |
| Modify | `internal/sandbox/runtime/sidecar.go` | 新增 `nestingNetworkName`、`BuildGVisorSidecarRunArgs`、`gvisorNestingEnvEntries`、`gvisorSidecarProbeArgs` |
| Modify | `internal/sandbox/runtime/spec.go` | 新增 `isolatedBridgeLayoutOpts`：在 gVisor 隔离桥接模式下为主容器挂 `--network sofa-net-<suffix>`、保留主容器 `-p 127.0.0.1::19500`、挂载 `/.sofa/engine-tls:ro` 与 `sofa-tmp-<suffix>:/tmp:rw` |
| Modify | `internal/sandbox/runtime/podman.go` | `sidecarResources` 扩展 `{networkName, tlsOuterDir, isolatedBridge}`、`prepareGVisorNestingRunArgs`、`createNetwork`/`removeNetwork`/`inspectSidecarIP`、`Port()` 按 `!res.isolatedBridge` 路由、五步逆序清理 |
| Modify | `internal/sandbox/runtime/podman_test.go` | 单测 `gvisor` DinG Sidecar 完整 CLI 序列、`Port()` 查主容器、以及主容器启动失败时的五步逆序回滚 |
| Modify | `internal/worker/runner/prompt_contract.go`、`prompt_contract_test.go` | `renderContainerNestingSection` 新增 `sandboxRuntime` 参数，区分 `podman`/`docker`/`nerdctl`、`katacontainer`、`gvisor` 三套提示词并补齐黄金单测 |
| Create | `internal/sandbox/runtime/multi_runtime_integration_test.go` | `//go:build integration`：本机真实 `docker` / `nerdctl` / `katacontainer` / `gvisor` Tier 2 联调测试 |
| Modify | `docs/hcl-contract.md` | 更新 `sandbox.runtime` 枚举、`container_nesting` 矩阵与 `cpu.nested_virt` 调度属性契约说明 |

---

## 3. 手把手保姆级执行步骤（严格按 Step 1 → Step 6 顺序执行）

### Step 1（Red）：先在 `podman_test.go` 与 `prompt_contract_test.go` 写失败单测

1. 在 `internal/sandbox/runtime/podman_test.go` 新增 `TestGVisorContainerNestingLifecycleAndRollback`：
   - 使用 `fakeRunner` 模拟 `SandboxConfig{Runtime: "gvisor", Image: "golang:1.27", Network: "bridge", ContainerNesting: &ContainerNestingSpec{Runtime: "docker", Image: "docker:27-dind", Privileged: true, StartupTimeout: "5s"}}`：
     - 当 `fakeRunner` 对 `inspect` 返回 `"10.89.0.2\n"`、对 `exec ... docker info` 返回 `exitCode = 0`、对 `port <main> 19500` 返回 `"127.0.0.1:56789\n"` 时：
       1. 断言依次执行：`nerdctl network create sofa-net-<suffix>` → `nerdctl volume create sofa-tmp-<suffix>` → `nerdctl run -d --log-driver=none --runtime io.containerd.runsc.v1 --name sofa-sc-<suffix> --network sofa-net-<suffix> ... --cap-add all --security-opt seccomp=unconfined ... --tmpfs /var/lib/docker:exec ...`（断言**不含** `--privileged` 且**不含** `/dev/fuse`）→ `nerdctl inspect ... sofa-sc-<suffix>` → `nerdctl exec ... sofa-sc-<suffix> docker info` → `nerdctl run ... --name <main> --network sofa-net-<suffix> ... -e DOCKER_HOST=tcp://10.89.0.2:2376 -e DOCKER_TLS_VERIFY=1 -e DOCKER_CERT_PATH=/.sofa/engine-tls -e SOFA_NESTING_HOST=10.89.0.2 ...`；
       2. 断言 `Port(ctx, mainName, 19500)` 查询的是 **`mainName`**（绝不是 `sofa-sc-<suffix>`）！
       3. 断言 `StopNodeContainer(ctx, mainName)` 依次删除 `mainName`、`sofa-sc-<suffix>`、`sofa-tmp-<suffix>`、`nerdctl network rm sofa-net-<suffix>`，且宿主机 `sofa-etls-*` 目录已被彻底删除！
     - 注入 `run <main>` 失败，断言 `sofa-sc-<suffix>`、`sofa-tmp-<suffix>`、`sofa-net-<suffix>` 与 TLS 目录在错误返回前已被完整回滚清理。
2. 在 `internal/worker/runner/prompt_contract_test.go` 新增测试：
   - `SandboxRuntime: "katacontainer"` + `ContainerNesting != nil`：包含 `"hardware-isolated Kata MicroVM"`、**不包含** `"unix:///.sofa/engine/engine.sock"`；
   - `SandboxRuntime: "gvisor"` + `ContainerNesting != nil`：包含 `"DOCKER_TLS_VERIFY=1"`、`"DOCKER_CERT_PATH=/.sofa/engine-tls"`、`"$SOFA_NESTING_HOST:<port>"` 与 `"--network=host"`；
   - 既有 `podman` / `docker` / `nerdctl` 测试保持 100% 不变。

---

### Step 2（Green）：在 `sidecar.go` 与 `spec.go` 实现 gVisor DinG 参数构造

1. 在 `internal/sandbox/runtime/sidecar.go` 新增：
   - `func nestingNetworkName(mainContainerName string) string { return "sofa-net-" + nestingSuffix(mainContainerName) }`
   - `func buildGVisorDingScript(hasMirror bool) string`：
     ```go
     waitTLS := `chmod 0777 /tmp && i=0 && while [ ! -s /.sofa/engine-tls-server/ready ]; do i=$((i+1)); if [ "$i" -ge 300 ]; then echo "sofa: timed out waiting for sidecar mTLS bundle" >&2; exit 1; fi; sleep 0.05; done`
     mirrorFlag := ""
     if hasMirror {
     	mirrorFlag = ` --registry-mirror="$1"`
     }
     daemonCmd := `exec dockerd --iptables=false --ip6tables=false` +
     	` --host=tcp://0.0.0.0:2376 --tlsverify` +
     	` --tlscacert=/.sofa/engine-tls-server/ca.pem` +
     	` --tlscert=/.sofa/engine-tls-server/server-cert.pem` +
     	` --tlskey=/.sofa/engine-tls-server/server-key.pem` + mirrorFlag
     return waitTLS + " && " + daemonCmd
     ```
   - `func BuildGVisorSidecarRunArgs(layout SessionMountLayout, sidecarName, networkName, tmpVol, tlsServerHostDir string) ([]string, error)`：
     - 固定头部：`[]string{"run", "-d", "--log-driver=none", "--runtime", GVisorOCIRuntime, "--name", name, "--network", netName, "-e", "HOME=/tmp/sofa-home", "-e", "TMPDIR=/tmp", "--cap-add", "all", "--security-opt", "seccomp=unconfined"}`；
     - 附加 `nesting.Resources`（`--cpus` / `--memory`）；
     - 挂载 `-v <absTLSServerDir>:/.sofa/engine-tls-server:ro` 与 `-v <tmpVol>:/tmp:rw`；
     - 若 `strings.TrimSpace(layout.NestingStorageVolume) != ""` 则挂载 `-v <storeVol>:/var/lib/docker:rw`，否则追加 `"--tmpfs", "/var/lib/docker:exec"`；
     - 追加 `workspaceMounts`（**不**追加外层 `AllocatedDevices`），最后追加 `"--entrypoint", "/bin/sh", image, "-euc", buildGVisorDingScript(mirror != ""), "sh", mirror`。
   - `func gvisorSidecarProbeArgs(sidecarName string) []string`：
     ```go
     return []string{
     	"exec",
     	"-e", "DOCKER_HOST=tcp://127.0.0.1:2376",
     	"-e", "DOCKER_TLS_VERIFY=1",
     	"-e", "DOCKER_CERT_PATH=/.sofa/engine-tls-server/probe",
     	sidecarName, "docker", "info",
     }
     ```
2. 在 `internal/sandbox/runtime/spec.go`：
   - 新增内部结构 `type isolatedNestingAttach struct { networkName, tmpVol, tlsClientHostDir, sidecarIP string }`，将 `buildRunArgs(layout, sidecarName)` 重构为 `buildRunArgsWithNesting(layout, sidecarName, iso *isolatedNestingAttach)`（原 `buildRunArgs(layout, sidecarName)` 直接传 `nil`）：
     - 当 `iso != nil` 时：
       - `--network` 使用 `iso.networkName`；
       - 主容器自身在 `layout.PublishPluginPort` 为 `true` 时**照常注入** `"-p", "127.0.0.1::19500"`；
       - 在 `HandshakeEnv` 之前注入：
         - `DOCKER_HOST=tcp://` + `net.JoinHostPort(iso.sidecarIP, "2376")`
         - `DOCKER_TLS_VERIFY=1`
         - `DOCKER_CERT_PATH=/.sofa/engine-tls`
         - `SOFA_NESTING_HOST=` + `iso.sidecarIP`
         - `TESTCONTAINERS_HOST_OVERRIDE=` + `iso.sidecarIP`
         - `TESTCONTAINERS_RYUK_DISABLED=true`
       - 在 `workspaceMounts` 之前挂载 `-v <absTLSClientHostDir>:/.sofa/engine-tls:ro` 与 `-v <iso.tmpVol>:/tmp:rw`（确保 `/workspace/.git:ro` 仍在最末尾！）。

---

### Step 3（Green）：在 `podman.go` 串联 gVisor DinG 生命周期与五步逆序清理

1. 扩展 `sidecarResources`：
   ```go
   type sidecarResources struct {
   	sidecarName    string
   	sockVol        string
   	tmpVol         string
   	networkName    string
   	tlsOuterDir    string
   	isolatedBridge bool
   }
   ```
2. 在 `Port()`（第 `609` 行）：改为 `if res, ok := e.lookupSidecar(containerName); ok && !res.isolatedBridge && strings.TrimSpace(res.sidecarName) != "" { target = res.sidecarName }`。
3. 在 `releaseSidecarResources`：
   - ① `removeContainerWithVolumes(ctx, mainContainerName)`；
   - ② 若 `res.sidecarName != ""` 调用 `removeContainerWithVolumes(ctx, res.sidecarName)`；
   - ③ 收集非空卷名（过滤空 `res.sockVol`）删除临时卷；
   - ④ 若 `res.networkName != ""` 调用 `<cliBin> network rm <res.networkName>`（`isAbsentResource(stderr)` 视为成功，补充 `"network"` `"not found"` 匹配）；
   - ⑤ 若 `res.tlsOuterDir != ""` 调用 `os.RemoveAll(res.tlsOuterDir)`；
   - 全部无错后 `e.forgetSidecar(mainContainerName)`。
4. 在 `prepareNestingRunArgs` 中增加 `strings.EqualFold(strings.TrimSpace(layout.Sandbox.Runtime), sandboxspec.GVisorRuntime)` 分支 `prepareGVisorNestingRunArgs`：
   - 调用 `PrepareSidecarTLSDirs(e.tlsTempRoot)` → 预注册 `e.storeSidecar(mainName, res)` 与 `e.rememberContainer(res.sidecarName, backend)` → `nerdctl network create [--internal（当 layout.Sandbox.Network == "none"）] <networkName>` → `CreateVolume(tmpVol)` → `BuildGVisorSidecarRunArgs` 并启动 Sidecar → 轮询 `nerdctl inspect --format "{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}{{.NetworkSettings.IPAddress}}" <sidecar>` 提取首个非回环合法 IP（只读 `stdout`！）→ `tlsBundle.WriteIssuedCerts(sidecarIP)` → 用 `gvisorSidecarProbeArgs` 在 `startup_timeout` 内轮询 `docker info` 就绪 → 返回 `buildRunArgsWithNesting(layout, "", &isolatedNestingAttach{...})`！

---

### Step 4（Green）：更新 `prompt_contract.go`、Tier 2 真机联调测试与 `docs/hcl-contract.md`

1. 在 `internal/worker/runner/prompt_contract.go`：
   - 将 `renderContainerNestingSection(layout, in.ContainerNesting)` 签名改为 `renderContainerNestingSection(in.SandboxRuntime, layout, in.ContainerNesting)`（第 `166` 行与第 `406` 行两处调用同步传 `in.SandboxRuntime`）：
     - `strings.EqualFold(strings.TrimSpace(sandboxRuntime), sandboxspec.KataRuntime)`：输出 Kata 单 MicroVM 提示（说明当前会话运行在已开启嵌套虚拟化的硬件隔离 Kata MicroVM 中，`/workspace` 受宿主机独立 Git 账本保护，可直接使用镜像内容器工具）；
     - `strings.EqualFold(strings.TrimSpace(sandboxRuntime), sandboxspec.GVisorRuntime)`：输出 gVisor DinG mTLS 提示（说明 `DOCKER_HOST`、`DOCKER_TLS_VERIFY=1`、`DOCKER_CERT_PATH=/.sofa/engine-tls`、`SOFA_NESTING_HOST` 与 `TESTCONTAINERS_HOST_OVERRIDE` 已预配置，内层需暴露端口的容器应使用 `--network=host` 并通过 `$SOFA_NESTING_HOST:<port>` 访问）；
     - 其余运行时：**保持原有第 `440-455` 行代码一字不改**！
2. 新建 `internal/sandbox/runtime/multi_runtime_integration_test.go`（顶部 `//go:build integration`）：
   - 分别编写 `docker`、`nerdctl`、`katacontainer`、`gvisor` 子测试（测试前先自动刷新/探测 PATH；若某运行时本机未就绪则 `t.Skipf`，就绪则真实执行 `StartNodeContainer`、`Exec` `uname -a`、`Port`、`ReapProcesses`、`RunGatekeepers` 与 `StopNodeContainer` 断言退出码 `0` 且输出非空！）。
3. 更新 `docs/hcl-contract.md` 中 `sandbox` 章节的 `runtime` 枚举（补充 `"katacontainer" | "gvisor"`）、`container_nesting` 兼容表与 `cpu.nested_virt` 节点属性白名单说明。

---

### Step 5（Verify & Commit Gate）：格式化、全仓回归测试与提交

```powershell
gofmt -s -w ./internal/sandbox/runtime ./internal/worker/runner
git diff --exit-code internal/actor/ internal/third_party/wontonsched/
go vet ./...
go test -v -race ./internal/sandbox/runtime/... ./internal/worker/runner/... -count=1
go test ./... -count=1

# 本机具备 nerdctl + Kata + gVisor 时额外执行 Tier 2 真机验证：
# go test -v -tags integration -run TestMultiRuntime ./internal/sandbox/runtime/... -count=1
```
