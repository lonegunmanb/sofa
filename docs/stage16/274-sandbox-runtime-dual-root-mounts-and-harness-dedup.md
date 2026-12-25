# 分片 274：`nib/sandbox/runtime` 双根挂载引擎、去重 `/.sofa/harness/h<i>` 与 `engine-tls` 客户端落盘

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [sandbox-dual-root-mount-consolidation-design.md](./sandbox-dual-root-mount-consolidation-design.md)（尤其是 §2.1、§3.1、§3.2、§3.5）。
> **所属阶段**：Track B（`/.sofa` 双安全域挂载收敛，Issue #177）
> **前置依赖**：`273`。
> **工作量预算**：`C=3, B=2, L=1 (nib/sandbox/runtime 核心挂载与 sidecar_tls 外科手术式扩展，约 400 LOC diff), S=2, G=0 => SWU=8`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **支持双安全域根挂载与去重 `/.sofa/harness/h<i>` 挂载渲染（fail-closed 且向后兼容旧字段）**：
     - 在 `nib/sandbox/runtime/spec.go` 为 `NodeContainerSpec` 与 `SessionMountLayout` 新增 `SofaRORootDir string`（挂载到 `/.sofa/ro:ro`）与 `SofaRWRootDir string`（挂载到 `/.sofa/rw:rw`），以及统一的 `(layout SessionMountLayout) isDualRoot() bool` 与 fail-closed 校验：当且仅当两者同时非空时启用双根模式；若仅设置其中之一（`SofaRORootDir` XOR `SofaRWRootDir`），`NodeContainerLayout`、`prepareRunArgsContext` 与 `appendSandboxAndSystemMountDescriptors` 必须直接返回错误（严禁静默降级）。
     - 在 `nib/sandbox/runtime/podman.go` 定义 `RoleHarnessInput{Role string; HostDir string}` 与 `DeduplicateHarnessMounts(roles []RoleHarnessInput) ([]BindMount, map[string]string, error)`：跳过空 `HostDir`，对其余路径做 `filepath.Abs` + `filepath.Clean` 归一化，按输入确定性顺序（`work`、`qc`、`expert1`、`expert2`）去重，生成 `/.sofa/harness/h0` .. `/.sofa/harness/h(K-1)` 只读 `BindMount` 列表及每个角色对应的容器内目录映射。
     - 双根模式下，`NodeContainerLayout`（`nib/sandbox/runtime/podman.go`）：
       - 绕过非隔离内核 Linux 下的 `!publishPort && PluginSocketDir == ""` 报错（双根下 Unix socket 位于 `<SofaRWRootDir>/plugin`），不填充旧的 `BundleDir`/`ImportsDir`/`ArtifactsDir`/`QCReprosDir`/`PreviousEpochDir`/`PluginSocketDir`；
       - 设置 `RoleMounts` 为去重后的 `/.sofa/harness/h0..h(K-1):ro`；
       - 设置 `Args: []string{"-c", NodeContainerDualRootBlockingScript}`；
     - `appendSystemMountArgs`（`spec.go`）与 `appendSandboxAndSystemMountDescriptors`（`node_container_mounts.go`）在 `layout.isDualRoot()` 为真时仅渲染 `/.sofa/ro:ro` 与 `/.sofa/rw:rw`；非双根模式保持既有旧挂载逻辑完全不变。
  2. **隔离内核 `container_nesting` 的 `engine-tls` 客户端文件安全落盘至 `<SofaRORootDir>/engine-tls`**：
     - 在 `nib/sandbox/runtime/sidecar_tls.go` 新增 `(b *SidecarTLSBundle) StageClientCerts(destDir string) error`：校验 `b != nil` 及非空 `b.ClientHostDir`/`destDir`，执行 `os.MkdirAll(destDir, 0o711)` 后显式 `os.Chmod(destDir, 0o711)` 覆盖 umask，使用 `os.OpenRoot(b.ClientHostDir)` 仅读取白名单 3 文件（`ca.pem`、`cert.pem`、`key.pem`）并通过既有 `writeAtomicFile(destDir, name, 0o644, data)` 原子写入；严禁触碰或复制 `server-key.pem`、`probe-key.pem` 或 `OuterHostDir`。
     - 在 `nib/sandbox/runtime/spec.go` 为 `isolatedNestingAttach` 增加显式字段 `tlsClientInSofaRO bool`：
       - `validateIsolatedAttachment` 在 `iso.tlsClientInSofaRO == true` 时允许 `iso.tlsClientHostDir == ""`（旧模式仍 fail-closed 拒绝空 `tlsClientHostDir`）；
       - `appendSidecarVolumeArgs` 在 `iso.tlsClientInSofaRO == true` 时省略 `/.sofa/engine-tls:ro` 独立 bind mount，仅保留 `/tmp` 命名卷；
       - `appendNestingEnvironmentArgs` 与 `isolatedNestingEnvEntries` 在 `iso.tlsClientInSofaRO == true` 时将 `DOCKER_CERT_PATH` 设为 `ContainerROEngineTLSDir`（`"/.sofa/ro/engine-tls"`）；
     - 在 `nib/sandbox/runtime/podman.go` 的 `prepareIsolatedNestingRunArgs` 与 `nib/sandbox/runtime/node_container_mounts.go` 的 `appendNestingMountDescriptors` 中：以 `layout.isDualRoot()` 且 `sandboxspec.IsIsolatedKernelRuntime(layout.Sandbox.Runtime)` 为门控，调用 `tlsBundle.StageClientCerts(filepath.Join(layout.SofaRORootDir, "engine-tls"))` 并设置 `tlsClientInSofaRO: true`（DinD sidecar 侧保持 `ServerHostDir -> /.sofa/engine-tls-server:ro` 不变）。
  3. **容器 PID 1 启动脚本 Best-Effort 兼容软链**：
     - 在 `nib/sandbox/runtime/spec.go` 新增 `NodeContainerDualRootBlockingScript`，先注册 `trap 'exit 0' TERM INT;`，再逐项独立创建兼容软链（无 `&&` 短路且跳过已存在的真实目录）：
       ```sh
       trap 'exit 0' TERM INT; if [ -w /.sofa ]; then for p in artifacts:rw/artifacts imports:ro/imports bundle:ro/bundle qc-repros:rw/qc-repros prev_epoch:ro/prev_epoch; do dst="/.sofa/${p%%:*}"; src="${p#*:}"; if [ ! -e "$dst" ] || [ -L "$dst" ]; then ln -sfn "$src" "$dst" 2>/dev/null || true; fi; done; fi; while :; do sleep 3600 & wait $!; done
       ```
- **严禁触碰的禁区**：
  - 严禁修改 `internal/worker/runner/`（留待 `275`）；
  - 严禁在 `SessionMountLayout` 非双根分支（`SidecarExecutor`、独立 `Merge` gatekeeper、`action "tool"`、`trap "probe"`）强行整挂 `sofa-rw`；
  - 严禁将 `OuterHostDir`/`ServerHostDir` 或任何服务端私钥写入 `SofaRORootDir`；
  - 严禁让 `nib/...` 导入 `internal/...`（死守 `[NIB001]`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/sandbox/runtime/spec.go` | 双根字段与 fail-closed `isDualRoot()` 校验、`NodeContainerDualRootBlockingScript`；`isolatedNestingAttach.tlsClientInSofaRO` 与 `DOCKER_CERT_PATH` 适配 |
| Modify | `nib/sandbox/runtime/podman.go` | `RoleHarnessInput` 与 `DeduplicateHarnessMounts`、`NodeContainerLayout` 双根分支；`prepareIsolatedNestingRunArgs` 双根 TLS 客户端落盘 |
| Modify | `nib/sandbox/runtime/node_container_mounts.go` | `appendSandboxAndSystemMountDescriptors` 双根 fail-closed 渲染与 `appendNestingMountDescriptors` 隔离内核 TLS 挂载省略 |
| Modify | `nib/sandbox/runtime/sidecar_tls.go` | 新增 `(b *SidecarTLSBundle) StageClientCerts(destDir string) error`（`0711` 目录 + `os.OpenRoot` 白名单 3 文件原子写入） |
| Create | `nib/sandbox/runtime/dual_root_mounts_test.go` | 覆盖 `DeduplicateHarnessMounts`（`K=1..4` 确定性去重）、半配置 fail-closed、`BuildRunArgs` 与 `NodeContainerMountDescriptors` 精确一致、`StageClientCerts` 权限与私钥零泄露、隔离内核 `DOCKER_CERT_PATH=/.sofa/ro/engine-tls` 且无独立 TLS mount |

---

## 3. 实施要点与验收门禁

1. **挂载顺序与描述一致性铁律**：双根模式下 `BuildRunArgs` 渲染的 `-v` 顺序必须与 `NodeContainerMountDescriptors` 逐项一致，且 `/workspace/.git:ro` 保持最后一条（维持既有只读 `.git` 防护）。
2. **复杂度门禁**：每个新增/修改函数严格满足 `funlen <= 80`、`gocognit <= 30`。
3. **验收命令**：
   - `go test -race ./nib/sandbox/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
