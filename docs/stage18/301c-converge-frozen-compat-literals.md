# 分片 301c：收敛 `stage17FrozenCompat` 兼容字面量与内部标识符

> **上位规范**：执行本分片前必须通读 [nib-extraction-readiness-and-versioned-plugins-design.md](./nib-extraction-readiness-and-versioned-plugins-design.md)（§2）。
> **所属阶段**：Stage 18 Track A（纯度终极清理第 3 片：非 wire 兼容字面量收敛）
> **前置依赖**：`301b`。
> **工作量预算**：`C=3 (artifact+tool 路径与环境变量收口 / sandbox 容器根标识符与前缀泛化 / harness installer+lock 文案中立化与白名单收紧), B=2 (nib/artifact+nib/sandbox 导出符号边界 + stage17_nib_purity_test 冻结边界), L=3 (跨 artifact/tool/sandbox/harness 与 internal/worker/runner 调用点替换), S=2 (SOFA_* 向后兼容回退 + sofa 容器挂载回归), G=0 => SWU=10`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：在不破坏任何历史 wire 协议的前提下，收敛 `stage17FrozenCompat` 中的非 wire 必需项，大幅缩小 `tests/arch/stage17_nib_purity_test.go` 白名单：
  1. **`nib/artifact/{service.go,types.go}`**：
     - 临时 zip 前缀切为 `nib-art-*.zip` / `nib-stage-*.zip`；
     - 在 `types.go` 新增 `ContainerPathFor(cfg brand.Config)` 与 `HostPathFor(cfg brand.Config)`（基于 `cfg.WithDefaults().ContainerRootDir`），保留既有零参 `ContainerPath()`/`HostPath()` 委托 `brand.DefaultNib()`（`sofa` 侧调用点按需传 `brand.DefaultSofa()`）。
  2. **`nib/tool/runtime/{ipc.go,executor.go,compiler.go}`**：
     - 主环境变量切为 `NIB_TOOL_RESULT_PATH`（兼容回退 `SOFA_TOOL_RESULT_PATH` 并加 `// compat:`），保留前缀校验同时覆盖 `NIB_TOOL_` 与 `SOFA_TOOL_`；
     - 临时目录/内联模块名/报错文案切为 `nib-tool-ipc-`、`nib.inline.tool`、`nib-tool-cache-*`。
  3. **`nib/sandbox/runtime/{spec.go,node_container_mounts.go,podman.go,sidecar.go}` 及 `sofa` 调用点**：
     - 将导出/内部标识符 `ContainerSofaRORoot` / `ContainerSofaRWRoot` / `SofaRORootDir` / `SofaRWRootDir` / `tlsClientInSofaRO` 泛化为 `ContainerNibRORoot` / `ContainerNibRWRoot` / `NibRORootDir` / `NibRWRootDir` / `tlsClientInNibRO`；
     - 同步更新 `internal/worker/runner/{node_container.go,node_container_spec.go}` 中的全部引用点；
     - 容器名/网络/日志前缀默认走 `nib-`（受 `brand.Config` 控制）。
  4. **`nib/harness/{installer/installer.go,lock.go}` 与纯度门禁收紧**：
     - 支持 `NIB_PLUGIN_DIR` 主环境变量（兼容回退 `SOFA_PLUGIN_DIR`），lockfile 错误文案去除 `sofa init` 硬编码；
     - 同步删去 `tests/arch/stage17_nib_purity_test.go` 中已收敛的 `stage17FrozenCompat` / `stage17CompatQuota` 条目，仅保留确有 wire 兼容义务的最小集合（`sofa.v1`、`X-Sofa-Sha256`、`sofa-pubsub`、`//sofa:*` 等）。
- **严禁触碰的禁区**：
  - 严禁破坏 `sofa` 既有 Dapr PubSub 主题、WS `sofa.v1` 协议头、S3 `X-Amz-Meta-Sofa-*` 元数据；
  - 严禁修改 TLA+ 规约或 `specgen` 生成的 TLA+ 产物。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/artifact/service.go` | 临时文件名切为 `nib-art-*.zip` / `nib-stage-*.zip` |
| Modify | `nib/artifact/types.go` | 新增 `ContainerPathFor(brand.Config)` / `HostPathFor(brand.Config)` |
| Modify | `nib/tool/runtime/ipc.go` | `NIB_TOOL_RESULT_PATH` 主名（兼容 `SOFA_TOOL_RESULT_PATH`）与 `nib-tool-ipc-` |
| Modify | `nib/tool/runtime/executor.go` | 保留前缀同时覆盖 `NIB_TOOL_` 与 `SOFA_TOOL_`，文案中立化 |
| Modify | `nib/tool/runtime/compiler.go` | 内联模块名与缓存前缀中立化，双读 `NIB_TOOL_RESULT_PATH`/`SOFA_TOOL_RESULT_PATH` |
| Modify | `nib/sandbox/runtime/node_container_mounts.go` | 泛化 `ContainerNibRORoot`/`NibRORootDir` 标识符 |
| Modify | `nib/sandbox/runtime/spec.go` | 同步泛化标识符并按 `brand.Config` 推导默认容器根 |
| Modify | `nib/sandbox/runtime/podman.go` | 泛化 `tlsClientInNibRO` 与默认容器前缀 |
| Modify | `nib/sandbox/runtime/sidecar.go` | 泛化 sidecar 容器/网络/日志前缀 |
| Modify | `internal/worker/runner/node_container.go` | 同步更新 `ContainerNibRORoot`/`NibRORootDir` 字段引用 |
| Modify | `internal/worker/runner/node_container_spec.go` | 同步更新 `ContainerNibRORoot`/`NibRORootDir` 字段引用 |
| Modify | `nib/harness/installer/installer.go` | 主环境变量 `NIB_PLUGIN_DIR`（兼容 `SOFA_PLUGIN_DIR`） |
| Modify | `nib/harness/lock.go` | lockfile 错误文案去除 `sofa init` 硬编码 |
| Modify | `tests/arch/stage17_nib_purity_test.go` | 删除已收敛的 `stage17FrozenCompat` 与 `stage17CompatQuota` 条目 |

---

## 3. 实施要点与验收门禁

1. **验收命令**：
   - `go test -race ./nib/artifact/... ./nib/tool/... ./nib/sandbox/... ./nib/harness/... ./internal/worker/runner/...`
   - `go test -race ./tests/arch/... -v -run TestStage17NibPurity`
   - `go run ./scripts/check-go-quality.go`
