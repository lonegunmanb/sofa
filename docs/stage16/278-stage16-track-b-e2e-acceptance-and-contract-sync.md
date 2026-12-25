# 分片 278：Stage 16 Track B 端到端集成验收、权限与安全边界审计及契约文档同步

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [sandbox-dual-root-mount-consolidation-design.md](./sandbox-dual-root-mount-consolidation-design.md)（全文）。
> **所属阶段**：Track B（`/.sofa` 双安全域挂载收敛，Issue #177）
> **前置依赖**：`277`。
> **工作量预算**：`C=3, B=2, L=0 (纯验收测试与文档同步), S=2, G=2 (跨包安全/权限集成验收与契约文档同步) => SWU=9`（上限 `<=10`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **补齐 Stage 16 Track B 端到端集成验收与安全边界回归测试**（覆盖以下 5 条不可妥协的红线，均可在 Tier-1 `go test -race` 无容器守护进程环境下通过既有 seam 验证）：
     1. **预算与扩容闭环**：验证 `katacontainer` / `nerdctl` + `duo_review`（`K=3`）+ `prev_epoch` + `container_nesting` + **8 个** distinct `writable_paths` 顶层目录在 Plan 期（`ValidateDualRootNerdctlMountBudgetForDriver`）与 Runtime 渲染期（`NodeContainerMountDescriptors` + `ValidateRenderedNerdctlMountBudgetForDriver`）均严格通过且 `LabelBytes <= 4096`，Plan 期不漏算任何运行时必挂项；
     2. **宿主机权限链与 TLS 私钥零泄露**：验证 `<execRoot>` `0700`、`<execRoot>/sofa-ro` `0755`、`<execRoot>/sofa-rw` `0755`、`tool-ipc` 及各角色子目录 `0711`、`qc-repros` `0777`、`engine-tls` `0711`（POSIX 权限位断言须加 `runtime.GOOS != "windows"` 守卫以保证 Windows 兼容；目录结构与 TLS 仅含 `ca.pem`/`cert.pem`/`key.pem`、绝无 `server-key.pem`/`probe-key.pem` 在全平台无条件断言）；
     3. **去重 `/.sofa/harness/h<i>` 与插件容器守卫**：验证去重挂载列表仅含已声明的插件目录且全为 `:ro`，并保留 `/.sofa/harness` 前缀以维持 `sofa-harness-codex` / `sofa-harness-claude` 在无 `/.dockerenv` 的 containerd 运行时下的容器检测守卫；
     4. **`SidecarExecutor` 只读隔离回归**：验证 `SidecarExecutor`（Stage 11 `sidecar-ask`）构造的 `SessionMountLayout` 绝不设置 `SofaRWRootDir`、不整挂 `<execRoot>/sofa-rw`，仅挂载目标角色的 `session-store/<role>:rw` 与 `artifacts:ro`；
     5. **存量 `.sofa.hcl` 兼容与 `captureContainerQCGuard` 回归**：验证 `ResolveQCPathScope`、`ctyvalidator/quote`、`plan/skills` 同时放行新旧前缀且拒绝前缀边界逃逸（如 `/.sofa/rw/artifacts-evil`），`NodeContainerDualRootBlockingScript` 先注册 `trap` 再逐项独立创建软链，`captureContainerQCGuard` 对 `<execRoot>/sofa-rw/artifacts` 与 `<execRoot>/sofa-rw/qc-repros` 的篡改检测完全有效。
  2. **补充可选 Tier-2 容器实测用例（`//go:build integration`）**：
     - 在 `internal/sandbox/runtime/dual_root_integration_test.go` 新增 `//go:build integration` 用例，在具备 `podman`/`nerdctl`/`katacontainer` 的环境实测容器内非 root UID 访问 `/.sofa/ro` 与 `/.sofa/rw`、`:ro` 写入返回 `EROFS`、以及实际 `nerdctl/mounts` 标签字节数。
  3. **同步冻结契约与工作区文档**：
     - 更新 `docs/hcl-contract.md` 全部受 Track B 影响的条目：容器 artifact/import 规范路径与示例（L161、L432、L437、L527、L529，`/.sofa/rw/artifacts` 与 `/.sofa/ro/imports` 及向后兼容说明）、`QC 隔离（宿主）` `<execRoot>/sofa-{ro,rw}` 布局（L169）、宿主 skill/引用路径校验（L172–L173，`/.sofa/ro/{imports,bundle}`）、共享节点容器插件入口 `/.sofa/harness/h<i>`（L175）、隔离内核 `DOCKER_CERT_PATH=/.sofa/ro/engine-tls`（L313、L319）；
     - 在 `AGENTS.md` 第 4 节 Stage 15（L25）之后新增 **Stage 16** 索引条目（涵盖 Track A `264`–`272` 与 Track B `273`–`278`）。
- **严禁触碰的禁区**：
  - 严禁在本片修改 `nib/` 或 `internal/` 的生产业务逻辑（若验收测试暴露缺陷，必须先修缺陷并补齐对应单测，禁止绕过或弱化断言）；
  - 严禁修改 TLA+ 模型或 `wontonsched`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `internal/worker/runner/stage16_dual_root_budget_security_test.go` | Tier-1 验收测试：Plan/Runtime 预算一致（`katacontainer` + `duo_review` + `prev_epoch` + `nesting` + 8 `writable_paths`）、权限链（含 Windows 守卫）、TLS 私钥零泄露与 `/.sofa/harness` 前缀守卫 |
| Create | `internal/worker/runner/stage16_dual_root_isolation_compat_test.go` | Tier-1 验收测试：`SidecarExecutor` 不整挂 `sofa-rw` 隔离、新旧前缀兼容与越界拒绝、`NodeContainerDualRootBlockingScript` 结构及 `captureContainerQCGuard` 篡改检测 |
| Create | `internal/sandbox/runtime/dual_root_integration_test.go` | `//go:build integration` Tier-2 容器实测：非 root UID 穿透、`:ro` `EROFS` 写入拦截与真实 `nerdctl/mounts` 标签字节数验证 |
| Modify | `docs/hcl-contract.md` | 同步 L161、L169、L172–L173、L175、L313、L319、L432、L437、L527、L529 至双安全域规范路径及兼容说明 |
| Modify | `AGENTS.md` | 在 Stage 15（L25）后新增 Stage 16（Track A `264`–`272` 与 Track B `273`–`278`）蓝图索引 |

---

## 3. 实施要点与验收门禁

1. **全量质量与边界门禁（Tier-1 必过）**：
   - `go test -race ./...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./cmd/hookspurity ./internal/actor/... ./nib/actor/...`
   - `go run ./scripts/check-go-quality.go`
2. **Tier-2 容器实测（具备容器运行时环境时执行）**：
   - `go test -tags=integration ./internal/sandbox/runtime/... ./internal/worker/runner/...`
