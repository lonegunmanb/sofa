# 分片 139：`katacontainer` 单 MicroVM 原生 `container_nesting` + Worker 二次门禁与纯 Go **RSA-4096** mTLS 证书签发底座

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [multi-runtime-sandbox-and-nested-virt-scheduling-design.md](./multi-runtime-sandbox-and-nested-virt-scheduling-design.md) §1–§4。
> **前置依赖**：`136`（`cpu.nested_virt` 探测属性）、`137`–`138`（`nerdctl` 多运行时引擎核心与启动器接线）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：本分片交付两项高内聚、零耦合的安全与运行时能力：
  1. **`katacontainer` 的 `container_nesting` 完整闭环（无 Sidecar 单 MicroVM 直跑 + Worker `HostNestedVirt` 二次门禁）**：
     - Kata 容器本身已是拥有独立 Guest Linux 内核的 MicroVM，**绝不启动任何 Sidecar 容器**；
     - 未配置 `container_nesting`（`ContainerNesting == nil`）的 `katacontainer` 沙箱**不检查**嵌套虚拟化，直接放行；
     - 配置了 `container_nesting`（`ContainerNesting != nil`）的 `katacontainer` 沙箱：若 `PodmanEngineOptions.HostNestedVirt` 明确为 `false`，在 `prepareNestingRunArgs` 入口**立即 Fail-Closed 报错拒绝**；通过后直接调用 `BuildRunArgs(layout)` 在该单台 Kata MicroVM 上按 `ContainerNesting.Privileged` 注入 Guest `--privileged`（及原生 Linux `/dev/kvm` 透传）。
  2. **纯 Go 一次性 RSA-4096 双向 TLS（mTLS）签发器底座（`internal/sandbox/runtime/sidecar_tls.go`）**：
     - 为下一分片（`140`）的 gVisor Docker-in-gVisor 跨沙箱 TCP 通信提供独立测试完备的 PKI 模块；
     - **密码学最高红线（违反立即打回）：严禁使用 ECDSA 或 P-256（严禁 `import "crypto/ecdsa"` 或 `"crypto/elliptic"`）！Root CA、Server 证书与 Client 证书必须全部使用 `crypto/rsa` `rsa.GenerateKey(rand.Reader, 4096)`（4096 位 RSA）与 `x509.SHA256WithRSA`！**
- **严禁触碰的禁区**：
  - **严禁**在本分片编写 gVisor `sofa-net-*` Sidecar 网络编排（留给分片 `140`）；**严禁**触碰 `internal/actor/*`、`wontonsched` 或 `web/*`。

---

## 2. 精确修改与新增文件清单（共 7 个文件）

| 操作 | 相对路径 | 职责说明 |
| :---: | :--- | :--- |
| Create | `internal/sandbox/runtime/sidecar_tls.go` | **纯 RSA-4096** 内存 CA/Server/Client 签发、外层 `0700` + `server/`(`0711`) + `client/`(`0711`) 分层落盘（`client/` 零 `server-key.pem`）与原子 `ready` 标记 |
| Create | `internal/sandbox/runtime/sidecar_tls_test.go` | 单测断言三张证书均为 `*rsa.PublicKey` 且 `N.BitLen() == 4096`、真实 `tls.NewListener` + `tls.Dial` 双向认证握手、越权拒绝与私钥隔离 |
| Modify | `internal/sandbox/runtime/spec.go` | `buildRunArgs` 在 `Sandbox.Runtime == "katacontainer" && Sandbox.ContainerNesting != nil` 时向该 Kata MicroVM 注入 `--privileged`（或非特权 `/dev/fuse`） |
| Modify | `internal/sandbox/runtime/podman.go` | `PodmanEngineOptions.{HostNestedVirt,TLSTempRoot}`；`prepareNestingRunArgs` 对 `katacontainer` 执行 `HostNestedVirt` 门禁并走零 Sidecar 单 MicroVM 直跑 |
| Modify | `internal/sandbox/runtime/podman_test.go` | 单测 `katacontainer` 有无 `ContainerNesting` × `HostNestedVirt` `true`/`false`/`nil` 全矩阵与零 Sidecar 参数断言 |
| Modify | `internal/cli/worker_cmd.go`、`server_cmd.go` | 将 `resolvedHost.Attributes["cpu.nested_virt"] == "true"` 注入 `PodmanEngineOptions.HostNestedVirt`，`TLSTempRoot` 注入 `resolvedTempDir` |

---

## 3. 手把手保姆级执行步骤（严格按 Step 1 → Step 5 顺序执行）

### Step 1（Red）：先编写 `sidecar_tls_test.go` 与 `podman_test.go` 失败单测

1. 新建 `internal/sandbox/runtime/sidecar_tls_test.go`，必须包含以下 4 个测试：
   - `TestPrepareSidecarTLSUsesRSA4096Strictly`：
     - 调用 `bundle, err := PrepareSidecarTLSDirs(t.TempDir())` 创建目录，再调用 `err = bundle.WriteIssuedCerts("10.88.0.2")`；
     - 逐一解析 `server/ca.pem`、`server/server-cert.pem`、`client/cert.pem` 的 `*x509.Certificate`：
       ```go
       rsaPub, ok := cert.PublicKey.(*rsa.PublicKey)
       require.True(t, ok, "certificate MUST use RSA public key, got %T", cert.PublicKey)
       require.Equal(t, 4096, rsaPub.N.BitLen(), "RSA modulus MUST be 4096 bits")
       require.Equal(t, x509.SHA256WithRSA, cert.SignatureAlgorithm)
       ```
   - `TestSidecarTLSClientDirNeverContainsServerPrivateKey`：
     - 遍历 `bundle.ClientHostDir` 下所有文件名，断言仅存在 `ca.pem`、`cert.pem`、`key.pem`，**绝对不存在** `server-key.pem`、`server-cert.pem` 或 `ready`；断言 `bundle.ServerHostDir` 下存在 `ready` 且非空；
   - `TestSidecarTLSMutualHandshakeEnforced`：
     - 在本机 `127.0.0.1:0` 启动 `tls.Listen`（加载 `server-cert.pem`/`server-key.pem`，`ClientCAs` 加载 `ca.pem`，`ClientAuth: tls.RequireAndVerifyClientCert`）：
       1. 使用 `client/` 证书拨号 `127.0.0.1:<port>` → **握手成功**；
       2. 不带客户端证书拨号 → **握手失败**；
       3. 带另一套独立自签 RSA-4096 客户端证书拨号 → **握手失败**；
       4. 客户端设置 `ServerName: "192.0.2.99"`（不在 SAN `[10.88.0.2, 127.0.0.1]` 内）→ **证书校验失败**。

2. 在 `internal/sandbox/runtime/podman_test.go` 新增 `TestKataContainerNestingNoSidecarAndNestedVirtGate`：
   - 子用例 1（未配 `ContainerNesting`，`HostNestedVirt = false`）：`StartNodeContainer` **成功**，仅 1 次 `nerdctl run`，无 `--privileged`；
   - 子用例 2（配置了 `ContainerNesting`，`HostNestedVirt = false`）：`StartNodeContainer` **立即返回错误**（包含 `"requires host nested virtualization"`），且 `fakeRunner` 录得 **`0` 次 CLI 调用**；
   - 子用例 3（配置了 `ContainerNesting{Privileged: true}`，`HostNestedVirt = true`）：`StartNodeContainer` **成功**，`fakeRunner` **仅录得 1 次 `nerdctl run`**（**0 次** `volume create`、**0 次** `sofa-sc-*` Sidecar），且主容器参数包含 `"--runtime", "io.containerd.kata.v2"` 与 `"--privileged"`，**不含** `DOCKER_HOST=unix:///.sofa/engine/engine.sock`！

---

### Step 2（Green）：实现 `internal/sandbox/runtime/sidecar_tls.go`（纯 RSA-4096）

严格按以下约束编写 `internal/sandbox/runtime/sidecar_tls.go`（**文件内禁止出现 `ecdsa` 或 `elliptic`**）：

1. 导出常量：
   ```go
   const (
   	ContainerNestingTLSClientDir = "/.sofa/engine-tls"
   	ContainerNestingTLSServerDir = "/.sofa/engine-tls-server"
   	ContainerNestingTCPPort      = 2376
   	NestingTLSKeyBits            = 4096
   )
   ```
2. 结构体 `SidecarTLSBundle`：
   ```go
   type SidecarTLSBundle struct {
   	OuterHostDir  string // 0700 host-private root; os.RemoveAll cleans everything
   	ServerHostDir string // 0711 mounted :ro at /.sofa/engine-tls-server in sidecar
   	ClientHostDir string // 0711 mounted :ro at /.sofa/engine-tls in main container
   }
   ```
3. `PrepareSidecarTLSDirs(tempRoot string) (*SidecarTLSBundle, error)`：
   - 调用 `os.MkdirTemp(tempRoot, "sofa-etls-*")`，立即 `os.Chmod(outerDir, 0o700)`；
   - 创建 `server`、`server/probe`、`client` 三个子目录并显式 `os.Chmod(..., 0o711)`（抵消 Unix `umask 0022`）。
4. `(b *SidecarTLSBundle) WriteIssuedCerts(sidecarIP string) error`：
   - 校验 `parsedIP := net.ParseIP(strings.TrimSpace(sidecarIP))` 非 `nil`；
   - 调用 `rsa.GenerateKey(rand.Reader, NestingTLSKeyBits)` 三次分别生成 CA、Server、Client 的 **4096 位 RSA 私钥**；
   - 有效期设为 `time.Now().Add(-5 * time.Minute)` 至 `time.Now().Add(72 * time.Hour)`，128-bit 随机正序列号，`SignatureAlgorithm: x509.SHA256WithRSA`：
     - Server 模板设置 `IPAddresses: []net.IP{parsedIP, net.IPv4(127, 0, 0, 1)}`，`ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}`；
     - Client 模板设置 `ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}`；
   - 所有 PEM 文件用辅助函数 `writeAtomicFile0644(dir, name string, data []byte)`（`os.CreateTemp` + `Chmod(0o644)` + `Write` + `Close` + `os.Rename`）写入：
     - `ServerHostDir`：`ca.pem`、`server-cert.pem`、`server-key.pem`；
     - `ServerHostDir/probe`：`ca.pem`、`cert.pem`、`key.pem`（供 Sidecar 内 `127.0.0.1:2376` 探针使用）；
     - `ClientHostDir`：**仅写入** `ca.pem`、`cert.pem`、`key.pem`；
     - **最后一步**：在 `ServerHostDir` 原子写入 `ready`（内容 `"ok\n"`，`0644`）。

---

### Step 3（Green）：实现 `katacontainer` 零 Sidecar `container_nesting` 与 `HostNestedVirt` 门禁

1. 在 `internal/sandbox/runtime/podman.go`：
   - `PodmanEngineOptions` 新增：
     ```go
     HostNestedVirt *bool
     TLSTempRoot    string
     ```
   - `PodmanEngine` 保存 `hostNestedVirt *bool`（深拷贝一个 `bool` 值避免外部指针篡改）与 `tlsTempRoot string`；
   - 在 `prepareNestingRunArgs`（原第 `379` 行 `if layout.Sandbox.ContainerNesting == nil` 紧后方）插入：
     ```go
     if strings.EqualFold(strings.TrimSpace(layout.Sandbox.Runtime), sandboxspec.KataRuntime) {
     	if e.hostNestedVirt != nil && !*e.hostNestedVirt {
     		return nil, noop, errors.New("katacontainer sandbox with container_nesting requires host nested virtualization (cpu.nested_virt=true)")
     	}
     	args, err := BuildRunArgs(layout)
     	return args, noop, err
     }
     ```
2. 在 `internal/sandbox/runtime/spec.go` 的 `buildRunArgs` 中（`sidecarName == ""` 且 `strings.EqualFold(strings.TrimSpace(layout.Sandbox.Runtime), sandboxspec.KataRuntime) && layout.Sandbox.ContainerNesting != nil` 时）：
   - 先调用 `if _, err := validateNestingSpec(layout.Sandbox.ContainerNesting); err != nil { return nil, err }`；
   - 若 `layout.Sandbox.ContainerNesting.Privileged` 为 `true`：追加 `args = append(args, "--privileged")`（并在 `runtime.GOOS == "linux"` 且 `/dev/kvm` 为字符设备时追加 `"--device", "/dev/kvm"`）；
   - 若 `layout.Sandbox.ContainerNesting.Privileged` 为 `false`：追加 `args = append(args, "--security-opt", "seccomp=unconfined", "--device", "/dev/fuse")`。
3. 在 `internal/cli/worker_cmd.go` 与 `internal/cli/server_cmd.go`（`--dev` 分支）：
   - 根据 `nv := strings.EqualFold(strings.TrimSpace(resolvedHost.Attributes["cpu.nested_virt"]), "true")` 构造 `&nv`，传入所有 `PodmanEngineOptions{..., HostNestedVirt: &nv, TLSTempRoot: resolvedTempDir}`。

---

### Step 4（Verify & Commit Gate）：密码学红线扫描、全仓回归测试与提交

```powershell
gofmt -s -w ./internal/sandbox/runtime ./internal/cli
# 强制密码学静态门禁：出现任何 ecdsa / elliptic / P256 立即失败
Select-String -Path internal/sandbox/runtime/sidecar_tls*.go -Pattern "crypto/ecdsa|crypto/elliptic|P256" | ForEach-Object { throw "FORBIDDEN P-256/ECDSA FOUND: $_" }
git diff --exit-code internal/actor/ internal/third_party/wontonsched/
go vet ./...
go test -v -race ./internal/sandbox/runtime/... ./internal/cli/... -count=1
go test ./... -count=1
```
