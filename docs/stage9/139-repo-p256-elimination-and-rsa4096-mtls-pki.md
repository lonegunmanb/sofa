# 分片 139：全仓清零 `ECDSA P-256`（`go-plugin` 容器信道升级 `RSA-4096`）与两阶段零竞态预生成 `SidecarTLSBundle` PKI 底座

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [multi-runtime-sandbox-and-nested-virt-scheduling-design.md](./multi-runtime-sandbox-and-nested-virt-scheduling-design.md) §1–§4。
> **前置依赖**：`138`（跨内核 `go-plugin` 回环 TCP `:19500` 握手与多运行时启动器接线）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：本分片不包含任何容器/Sidecar 编排逻辑（统一隔离内核 Sidecar 全部在分片 `140` 交付），纯粹交付 **两项全仓密码学硬底座**：
  1. **全仓 `go-plugin` 握手与测试信道彻底驱逐 `ECDSA P-256` / `SECP256R1`**：
     - 升级 `pkg/harnessplugin/plugin.go` 的 `generateServerCert()` 为 **`4096-bit` RSA（`rsa.GenerateKey(rand.Reader, 4096)` + `x509.SHA256WithRSA` + `x509.MarshalPKCS8PrivateKey`）** 并将 `prepareContainerTCPConfig` 升级至 `tls.VersionTLS13`；
     - 升级 `plugins/sofa-harness-agy/src/sofa_harness_agy/handshake.py`（及 `tests/test_handshake.py` 默认客户端证书生成器）从 `_generate_p256_cert_pair` / `ec.SECP256R1()` 迁移至 **`_generate_rsa4096_cert_pair`**（`rsa.generate_private_key(public_exponent=65537, key_size=4096)`）；
     - 升级 `internal/harness/runtime/bridge_test.go` 的 `generateRogueClientCert` 为 `rsa.GenerateKey(rand.Reader, 4096)`。
  2. **两阶段预生成、零竞态、私钥 `0600` 分权的 `SidecarTLSBundle`（`internal/sandbox/runtime/sidecar_tls.go`）**：
     - **阶段一 `PrepareSidecarTLSBundle(tempRoot string)`（在 `nerdctl run -d` 启动 Sidecar 之前调用）**：预先生成全部 **3 把 `4096-bit` RSA 私钥**（CA、Server、Client），签发内存 CA、Client 与专用探针证书，将 `server/server-key.pem`（**强制 `0600`**）、`server/probe-key.pem`（**强制 `0600`**）与 `client/{ca,cert,key}.pem` 提前落盘，保留内存 CA 私钥与 Server 公钥；
     - **阶段二 `(b *SidecarTLSBundle) ActivateServerCert(sidecarIP string)`（`inspect` 拿到 `sidecarIP` 后调用，耗时 `< 2ms`）**：零 RSA 素数生成开销，直接签发含 `SAN [sidecarIP, 127.0.0.1]` 的 `server-cert.pem`（`0644`）并原子写入 `server/ready`，彻底根除 3 把 `RSA-4096` 串行生成拖垮 Sidecar 启动等待超时的竞态！
- **严禁踩入的上游陷阱与禁区（违反立即打回）**：
  - **[致命陷阱警告] 严禁在 `pkg/harnessplugin/plugin.go` 的非容器 `plugin.Serve(&plugin.ServeConfig{...})` 分支设置 `TLSProvider`！**
    - 原因：`hashicorp/go-plugin@v1.8.0/server.go:309` 源码明确规定 `if tlsConfig == nil && clientCert != ""` 才启用 `AutoMTLS`（上游 `mtls.go:21` 自带 `P-521`，原本就不是 `P-256`！）；一旦传入非空的 `TLSProvider`，上游 `go-plugin` 会跳过 `AutoMTLS` 导致握手串第 6 段 `serverCert` 为空，使所有 Host 模式与 Linux UDS 插件握手瞬间崩溃（`client.go:245` 亦明文禁止服务端在 `AutoMTLS` 下设置 `TLSProvider`）！因此**只修改 `generateServerCert()` 与 `prepareContainerTCPConfig()`，严禁给 `plugin.ServeConfig` 添加 `TLSProvider`**！
  - **保留 `test_handshake.py` 的 `P-521` 客户端兼容回归用例**：`plugins/sofa-harness-agy/tests/test_handshake.py` 第 `193` 行 `test_handshake_accepts_p521_client_cert_matching_go_plugin_mtls` 测试的是宿主机上游 `hashicorp/go-plugin` 发来的 `SECP521R1`（`P-521`）`PLUGIN_CLIENT_CERT` 兼容性，**必须保留该 `SECP521R1` 测试用例**（仅删除全部 `SECP256R1` / `P-256`！）。
  - **严禁**在本分片修改 `internal/actor/*`、`wontonsched` 或编写 `sidecar.go` 编排逻辑（留给分片 `140`）。

---

## 2. 精确修改与新增文件清单（共 9 个文件）

| 操作 | 相对路径 | 职责说明 |
| :---: | :--- | :--- |
| Modify | `pkg/harnessplugin/plugin.go` | 移除 `"crypto/ecdsa"` / `"crypto/elliptic"`，`generateServerCert()` 改用 `rsa.GenerateKey(rand.Reader, 4096)` + `x509.MarshalPKCS8PrivateKey`，`prepareContainerTCPConfig` 设 `MinVersion: tls.VersionTLS13`（**不碰** `plugin.ServeConfig.TLSProvider`） |
| Modify | `pkg/harnessplugin/plugin_test.go` | 断言 `prepareContainerTCPConfig()` 输出的握手 DER 证书公钥为 `*rsa.PublicKey` 且 `N.BitLen() == 4096` |
| Modify | `plugins/sofa-harness-agy/src/sofa_harness_agy/handshake.py` | 移除 `ec` 导入与 `_generate_p256_cert_pair`，改为 `rsa.generate_private_key(65537, 4096)` 的 `_generate_rsa4096_cert_pair` |
| Modify | `plugins/sofa-harness-agy/tests/test_handshake.py` | 默认 `_generate_client_cert_pair` 改为 `RSA-4096` 并断言服务端握手证书为 `4096-bit` `RSAPublicKey`（保留第 `193` 行 `SECP521R1` 宿主兼容测试） |
| Modify | `internal/harness/runtime/bridge_test.go` | 第 `391` 行 `generateRogueClientCert` 改用 `rsa.GenerateKey(rand.Reader, 4096)`，移除 `"crypto/ecdsa"` / `"crypto/elliptic"` |
| Create | `internal/sandbox/runtime/sidecar_tls.go` | 两阶段 **纯 RSA-4096** `PrepareSidecarTLSBundle` + `ActivateServerCert`，`server-key.pem` 与 `probe-key.pem` 强制 `0600` |
| Create | `internal/sandbox/runtime/sidecar_tls_test.go` | 单测 4 张证书全 `RSA-4096`、`ActivateServerCert` `< 50ms` 快速激活、`0600` 私钥权限、`client/` 零服务端私钥、双向 TLS 正反例握手 |
| Modify | `internal/sandbox/runtime/podman.go`、`internal/cli/{worker_cmd,server_cmd}.go` | `PodmanEngineOptions.TLSTempRoot` 字段声明并从 CLI `resolvedTempDir` 注入（供分片 `140` 直接消费） |

---

## 3. 手把手保姆级执行步骤（严格按 Step 1 → Step 5 顺序执行）

### Step 1（Red）：先编写全套 RSA-4096 失败单测

1. 在 `pkg/harnessplugin/plugin_test.go` 新增 `TestPrepareContainerTCPConfigUsesRSA4096`：
   - 设置 `t.Setenv("PLUGIN_CLIENT_CERT", ...)`（用 `rsa.GenerateKey(rand.Reader, 4096)` 生成一张测试客户端 PEM），调用 `_, serverCertB64, _, err := prepareContainerTCPConfig()`；
   - Base64 解码 `serverCertB64` 并 `x509.ParseCertificate(der)`，断言：
     ```go
     rsaPub, ok := cert.PublicKey.(*rsa.PublicKey)
     require.True(t, ok, "go-plugin container TCP cert MUST use RSA, got %T", cert.PublicKey)
     require.Equal(t, 4096, rsaPub.N.BitLen())
     require.Equal(t, x509.SHA256WithRSA, cert.SignatureAlgorithm)
     require.Zero(t, cert.KeyUsage&x509.KeyUsageKeyAgreement, "RSA cert MUST NOT carry ECDH-only KeyUsageKeyAgreement")
     ```
2. 在 `plugins/sofa-harness-agy/tests/test_handshake.py`：
   - 将 `_generate_client_cert_pair` 默认分支（`curve is None` 时）改为 `rsa.generate_private_key(public_exponent=65537, key_size=4096)`；
   - 在 `test_prepare_handshake_scrubs_env_and_emits_unpadded_der` 中补充断言：
     ```python
     from cryptography.hazmat.primitives.asymmetric import rsa
     pub = parsed.public_key()
     assert isinstance(pub, rsa.RSAPublicKey)
     assert pub.key_size == 4096
     ```
3. 新建 `internal/sandbox/runtime/sidecar_tls_test.go`，编写以下 4 个测试：
   - `TestSidecarTLSBundleTwoPhaseUsesRSA4096Strictly`：
     - 调用 `bundle, err := PrepareSidecarTLSBundle(t.TempDir())`（断言此时 `server/server-key.pem`、`server/probe-cert.pem`、`server/probe-key.pem`、`client/{ca,cert,key}.pem` 已存在，而 `server/server-cert.pem` 与 `server/ready` **尚未存在**）；
     - 记录时间戳 `t0 := time.Now()`，调用 `require.NoError(t, bundle.ActivateServerCert("10.88.0.2"))`，断言阶段二激活耗时 `< 100*time.Millisecond`（因为私钥已在阶段一预生成！）；
     - 逐一解析 `server/ca.pem`、`server/server-cert.pem`、`server/probe-cert.pem`、`client/cert.pem` 的 `*x509.Certificate`，断言**全部 4 张证书**均为 `*rsa.PublicKey`、`rsaPub.N.BitLen() == 4096`、`SignatureAlgorithm == x509.SHA256WithRSA`，且 `cert.KeyUsage & x509.KeyUsageKeyAgreement == 0`！
   - `TestSidecarTLSPrivateKeyPermissionsAndDirectoryIsolation`：
     - 断言 `bundle.ClientHostDir` 下**仅存在** `ca.pem`、`cert.pem`、`key.pem`（**绝对不存在** `server-key.pem`、`probe-key.pem`、`server-cert.pem`、`ready` 或 `probe/` 子目录）；
     - 在非 Windows 平台上（`if runtime.GOOS != "windows"`），断言 `bundle.OuterHostDir` 权限为 `0o700`、`server-key.pem` 与 `probe-key.pem` 权限均为 **`0o600`**（非 root 不可读！）；
   - `TestSidecarTLSMutualHandshakeEnforced`：
     - 在 `127.0.0.1:0` 启动 `tls.Listen`（加载 `server-cert.pem`/`server-key.pem`，`ClientCAs` 加载 `ca.pem`，`ClientAuth: tls.RequireAndVerifyClientCert`，`MinVersion: tls.VersionTLS13`）：
       1. 用 `client/{cert,key}.pem` 拨号 `127.0.0.1:<port>` → **握手成功**；
       2. 用 `server/probe-{cert,key}.pem` 拨号 `127.0.0.1:<port>` → **握手成功**（供宿主机 `nerdctl exec` 以 Sidecar 默认 `UID 0` 探测 `docker info`）；
       3. 不带客户端证书拨号 → **握手失败**；
       4. 带另一套独立自签 RSA-4096 客户端证书拨号 → **握手失败**；
       5. 目标 IP `"192.0.2.99"`（不在 SAN `[10.88.0.2, 127.0.0.1]` 内）→ **服务端证书校验失败**。
   - `TestActivateServerCertRejectsInvalidIP`：`bundle.ActivateServerCert("")` 与 `bundle.ActivateServerCert("not-an-ip")` 均返回非 `nil` 错误，且 `server/ready` 不存在。

---

### Step 2（Green）：清零全仓 `go-plugin` 握手与测试中的 `ECDSA P-256`

1. 修改 `pkg/harnessplugin/plugin.go`：
   - 在 `import` 块删除 `"crypto/ecdsa"` 与 `"crypto/elliptic"`，替换为 `"crypto/rsa"`；
   - 在 `prepareContainerTCPConfig()`（第 `160` 行）：将 `MinVersion: tls.VersionTLS12` 升级为 `MinVersion: tls.VersionTLS13`；
   - 在 `generateServerCert()`（第 `229-271` 行）：
     - 将 `ecdsa.GenerateKey(elliptic.P256(), rand.Reader)` 替换为 `key, err := rsa.GenerateKey(rand.Reader, 4096)`；
     - `tmpl.SignatureAlgorithm = x509.SHA256WithRSA`，并将原第 `250` 行的 `KeyUsage` 清理掉仅适用于 ECDH 的非法位 `x509.KeyUsageKeyAgreement`，严格收敛为 `x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign`；
     - 将 `x509.MarshalECPrivateKey(key)` + `"EC PRIVATE KEY"` 替换为 `keyBytes, err := x509.MarshalPKCS8PrivateKey(key)` + `pem.Block{Type: "PRIVATE KEY", Bytes: keyBytes}`；
   - **再次核对**：确认 `Serve` 函数内的 `plugin.Serve(&plugin.ServeConfig{...})` **没有**设置 `TLSProvider`！
2. 修改 `plugins/sofa-harness-agy/src/sofa_harness_agy/handshake.py`：
   - 将 `from cryptography.hazmat.primitives.asymmetric import ec` 替换为 `from cryptography.hazmat.primitives.asymmetric import rsa`；
   - 将 `_generate_p256_cert_pair` 重命名为 `_generate_rsa4096_cert_pair`，内部 `key = rsa.generate_private_key(public_exponent=65537, key_size=4096)`，并将 `_generate_server_credentials` 内的两处调用同步更新为 `_generate_rsa4096_cert_pair(...)`。
3. 修改 `internal/harness/runtime/bridge_test.go`（第 `389-407` 行）：
   - 删除 `"crypto/ecdsa"` 与 `"crypto/elliptic"` 导入，引入 `"crypto/rsa"`，将 `generateRogueClientCert` 中的 `ecdsa.GenerateKey(elliptic.P256(), rand.Reader)` 替换为 `rsa.GenerateKey(rand.Reader, 4096)`。

---

### Step 3（Green）：实现两阶段零竞态 `internal/sandbox/runtime/sidecar_tls.go`

严格按以下规范编写 `internal/sandbox/runtime/sidecar_tls.go`（**严禁引入 `crypto/ecdsa` 或 `crypto/elliptic`**）：

1. 导出常量与结构体：
   ```go
   const (
   	ContainerNestingTLSClientDir = "/.sofa/engine-tls"
   	ContainerNestingTLSServerDir = "/.sofa/engine-tls-server"
   	ContainerNestingTCPPort      = 2376
   	NestingTLSKeyBits            = 4096
   )

   type SidecarTLSBundle struct {
   	OuterHostDir  string // 0700 host-private root; os.RemoveAll cleans everything
   	ServerHostDir string // 0711 mounted :ro at /.sofa/engine-tls-server in sidecar
   	ClientHostDir string // 0711 mounted :ro at /.sofa/engine-tls in main container

   	caCert    *x509.Certificate
   	caKey     *rsa.PrivateKey
   	serverPub *rsa.PublicKey
   }
   ```
2. **阶段一 `PrepareSidecarTLSBundle(tempRoot string) (*SidecarTLSBundle, error)`**：
   - 调用 `outerDir, err := os.MkdirTemp(tempRoot, "sofa-etls-*")`，立即 `os.Chmod(outerDir, 0o700)`（后续任一步失败自动 `os.RemoveAll(outerDir)`）；
   - 创建 `server` 与 `client` 两个子目录（**不创建 `server/probe` 子目录**）并显式 `os.Chmod(..., 0o711)`；
   - 预先生成全部 **3 把 `4096-bit` RSA 私钥**（`caKey`、`serverKey`、`clientKey`）及第 4 把（或复用独立 `probeKey` `4096-bit` RSA 私钥供 `127.0.0.1:2376` 探针专用）；
   - 有效期设为 `now.Add(-5 * time.Minute)` 至 `now.Add(24 * time.Hour)`，`SignatureAlgorithm: x509.SHA256WithRSA`：
     - 签发内存 Root CA（`IsCA: true`，`KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign | x509.KeyUsageCRLSign`）；
     - 签发主容器 Client 证书、Sidecar 本地 Probe 证书与阶段二 Server 证书（`KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment`，**严禁附加 `x509.KeyUsageKeyAgreement`**；Client/Probe 设 `ExtKeyUsageClientAuth`，Server 设 `ExtKeyUsageServerAuth`）；
   - 使用带显式权限参数的原子写盘辅助函数 `writeAtomicFile(dir, name string, mode os.FileMode, data []byte)`（`os.CreateTemp` + `Chmod(mode)` + `Write` + `Close` + `os.Rename`）：
     - `ServerHostDir`：
       - `ca.pem`（`0o644`）
       - `server-key.pem`（**强制 `0o600`**，仅 Sidecar `UID 0` `dockerd` 可读）
       - `probe-cert.pem`（**强制 `0o600`**）与 `probe-key.pem`（**强制 `0o600`**，仅宿主机发起的 `nerdctl exec` 默认 `UID 0` 探针可读，绝不暴露给非 root 进程）
     - `ClientHostDir`：**仅写入** `ca.pem`（`0o644`）、`cert.pem`（`0o644`）、`key.pem`（`0o644`，仅挂载进主容器且受宿主机外层 `0700` 保护）；
   - 将 `caCert`、`caKey` 与 `&serverKey.PublicKey` 保存在返回的 `*SidecarTLSBundle` 内存中。
3. **阶段二 `(b *SidecarTLSBundle) ActivateServerCert(sidecarIP string) error`**：
   - 校验 `b != nil && b.caCert != nil && b.caKey != nil && b.serverPub != nil` 且 `parsedIP := net.ParseIP(strings.TrimSpace(sidecarIP))` 非 `nil`；
   - 直接用内存 `b.caKey` 与 `b.serverPub` 签发 `IPAddresses: []net.IP{parsedIP, net.IPv4(127, 0, 0, 1)}`、`DNSNames: []string{"localhost"}`、`ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}` 的服务端证书；
   - 原子写入 `ServerHostDir/server-cert.pem`（`0o644`），**最后一步**原子写入 `ServerHostDir/ready`（内容 `"ok\n"`，`0o644`）。

---

### Step 4（Green）：在 `PodmanEngineOptions` 注入 `TLSTempRoot`

1. 在 `internal/sandbox/runtime/podman.go`：
   - `PodmanEngineOptions` 新增字段 `TLSTempRoot string`，`PodmanEngine` 保存 `tlsTempRoot: strings.TrimSpace(opts.TLSTempRoot)`。
2. 在 `internal/cli/worker_cmd.go` 与 `internal/cli/server_cmd.go`：
   - 向构造 `PodmanEngineOptions` 的位置传入 `TLSTempRoot: resolvedTempDir`。

---

### Step 5（Verify & Commit Gate）：全仓反 P-256 静态门禁、Python + Go 双栈回归与提交

```powershell
gofmt -s -w ./pkg/harnessplugin ./internal/harness/runtime ./internal/sandbox/runtime ./internal/cli

# 强制密码学静态门禁 1：全仓 Go 源码严禁出现任何 crypto/ecdsa、crypto/elliptic 或 P-256
$goFiles = Get-ChildItem -Path pkg,internal,plugins -Recurse -Include *.go
$goHits = $goFiles | Select-String -Pattern 'crypto/ecdsa|crypto/elliptic|P256|P-256'
if ($goHits) { throw "FORBIDDEN GO ECDSA / P-256 FOUND:`n$($goHits | Out-String)" }

# 强制密码学静态门禁 2：全仓 Python 源码（含 tests/，排除 .venv）严禁出现 SECP256R1 / P256 / P-256（合法保留 test_handshake.py 的 SECP521R1 互操作单测）
$pyFiles = Get-ChildItem -Path plugins -Recurse -Include *.py | Where-Object { $_.FullName -notmatch '[\\/]\.venv[\\/]' }
$pyP256Hits = $pyFiles | Select-String -Pattern 'SECP256R1|P256|P-256|_generate_p256'
if ($pyP256Hits) { throw "FORBIDDEN PYTHON P-256 / SECP256R1 FOUND:`n$($pyP256Hits | Out-String)" }

# 强制密码学静态门禁 3：Python 生产代码目录（plugins/*/src）严禁导入 asymmetric.ec
$pyProdHits = Get-ChildItem -Path plugins/*/src -Recurse -Include *.py | Select-String -Pattern 'asymmetric\s+import\s+.*\bec\b'
if ($pyProdHits) { throw "FORBIDDEN EC IMPORT IN PYTHON PRODUCTION HANDSHAKE:`n$($pyProdHits | Out-String)" }

git diff --exit-code internal/actor/ internal/third_party/wontonsched/
go vet ./...
go test -v -race ./pkg/harnessplugin/... ./internal/harness/runtime/... ./internal/sandbox/runtime/... ./internal/cli/... -count=1
go test ./... -count=1
uv --directory plugins/sofa-harness-agy run pytest tests/test_handshake.py
```
