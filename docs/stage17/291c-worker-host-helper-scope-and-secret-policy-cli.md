# 分片 291c：Worker 通用 `SecretScopeHostHelper` 与 `NamespacePolicy` CLI 配置对齐

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§4.3、§7）与同 Track 分片 [291a-multi-principal-auth-and-endpoint-isolation.md](./291a-multi-principal-auth-and-endpoint-isolation.md)。
> **所属阶段**：Stage 17 Track C（多租户 Namespace 鉴权与跨命名空间隔离第 3 片：Worker 侧领域中性 `host_helper` 凭据作用域与 `NamespacePolicy` 启动标志接线）
> **前置依赖**：`281b`（可与 `291a`/`291b` 并行，合入后共同闭环 `291` 全部需求）。
> **工作量预算**：`C=2, B=2 (nib/model+worker/secrets 作用域 SPI + cmd/nib worker 启动政策接线), L=3 (实测存量非测试代码: nib/model/task.go(396) + nib/worker/executor/spi.go(199) + nib/worker/secrets/resolver.go(653) + cmd/nib/worker_cmd.go(539) = 1,787 LOC), S=1 (NamespacePolicy 白名单/共享源校验与 redact_only 隔离不变量), G=0 => SWU=8`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **引入领域中性 `SecretScopeHostHelper = "host_helper"` 并保持 `git_cred_helper` 100% 向后兼容**：
     - **`nib/model/task.go`（`L21-28`, `L151-160`）**：
       - 新增常量 `SecretScopeHostHelper = "host_helper"`（保留 `SecretScopeGitCredHelper = "git_cred_helper"` 兼容常量）；
       - 在 `validateSecretRefScope` 中放行 `SecretScopeHostHelper`；**严禁放宽 `validateSecretRefSource` 的 `[A-Z0-9_]` 字符集与 `looksLikeInlineSecret` 检查**（严格延续 `<NAMESPACE>_*` 宿主键格式，不引入 `/` 冲突）；
     - **`nib/worker/executor/spi.go`（`L24-30`）**：导出 `SecretScopeHostHelper = model.SecretScopeHostHelper`；
     - **`nib/worker/secrets/resolver.go`（`L25-30`, `L176-183`, `L319-336`）**：
       - 导出 `ScopeHostHelper = model.SecretScopeHostHelper`；
       - 在 `IsKnownScope(scope string) bool` 中放行 `ScopeHostHelper`；
       - 在 `(*ResolvedSecrets).ValuesForScope(scope string)` 中放行 `ScopeHostHelper`（同时保持 `ScopeRedactOnly` 与未知作用域返回 `nil` 的铁律，并确保 `ScopeHostHelper` 解析出的密文同步进入 `RedactionValues()` / `Scrub` / `ScrubStrict` 脱敏集合）。
  2. **在 `cmd/nib/worker_cmd.go` 暴露 `NamespacePolicy` 启动配置并兼容双作用域宿主助手**：
     - 在 `newWorkerCommand` 与 `workerConfig` 新增两个 CLI 标志（风格与 `--taint` / `SOFA_WORKER_TAINTS` 保持一致）：
       - `--secret-allowed-namespaces`（可重复或逗号分隔；env: `NIB_SECRET_ALLOWED_NAMESPACES`）：限定本 Worker 进程允许解析凭据的 `Owner.Namespace` 集合（未配置时为空，保持既有 `NewNamespacePolicy(PolicyConfig{})` 默认语义——任意 Namespace 仅能访问自身 `<NAMESPACE>_*` 前缀源）；
       - `--secret-shared-sources`（可重复或逗号分隔；env: `NIB_SECRET_SHARED_SOURCES`）：显式跨 Namespace 共享宿主环境变量名白名单（如 `SHARED_OPENAI_API_KEY`）；
     - 在 `prepareWorker` 中严格解析与校验（遵循 CLI flag 显式指定优先于环境变量的既有规则）：
       - 若显式传入 `--secret-allowed-namespaces` 但值为空、或任一项经 `TrimSpace` 后为空 → 快速失败返回错误；去重规范化后存入 `workerPrepared.secretAllowedNamespaces`；
       - 若显式传入 `--secret-shared-sources` 但值为空、或任一项经 `TrimSpace` 后为空 → 快速失败；对每一项调用 `model.SecretRef{Name: "shared", Source: token, Scope: model.SecretScopeRedactOnly}.Validate()` 复用既有 `[A-Z0-9_]` 与长度/非明文规则，非法源名以 `fmt.Errorf("%s: %w", source, err)` 拒绝启动（绝不回显原始 `token` 防止误传明文泄露至 stderr）；去重规范化后存入 `workerPrepared.secretSharedSources`；
     - 在 `newTaskWorker`（`L345-380`）中：
       - 将 `SecretResolver: secrets.NewHostResolver(secrets.HostResolverOptions{Authorizer: secrets.NewNamespacePolicy(secrets.PolicyConfig{AllowedNamespaces: prep.secretAllowedNamespaces, SharedSources: prep.secretSharedSources})})` 显式注入 `worker.Options`；
       - 将 `githosthelper.HelperName` 注册中的 `Scopes` 扩展为 `[]string{model.SecretScopeGitCredHelper, model.SecretScopeHostHelper}`，使新旧两种作用域的宿主助手请求均可平滑工作。
  3. **全量单测覆盖**：
     - 扩展 `nib/model/task_test.go`、`nib/worker/secrets/resolver_test.go`、`nib/worker/host_helper_test.go` 与 `cmd/nib/worker_cmd_test.go`：覆盖 `SecretScopeHostHelper` 校验通过、非法作用域拒绝、`ValuesForScope(ScopeHostHelper)` 返回密文且进入 `Scrub`/`RedactionValues`、`ValuesForScope(ScopeRedactOnly)` 仍返回 `nil`、`NamespacePolicy` 阻止跨 Namespace 源访问并放行显式 `SharedSources`、`PrepareHostHelper` 接受 `SecretScopeHostHelper`、以及 `cmd/nib` `--secret-allowed-namespaces` / `--secret-shared-sources`（含环境变量回落、flag 覆盖 env、空值/非法源名快速失败与错误不泄露无关凭据）。
- **严禁触碰的禁区**：
  - 严禁放宽 `validateSecretRefSource` 的 `[A-Z0-9_]` 规则或修改 `NamespaceSourcePrefix` 的 `<NAMESPACE>_` 映射语义；
  - 严禁让 `ValuesForScope` 暴露 `ScopeRedactOnly` 或未授权作用域；
  - 严禁修改 `nib/server/*` 或 `nib/blob/*`（分别由 `291a`/`291b` 与 `292` 完成）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/model/task.go` | `L21-28`/`L151-160` 新增 `SecretScopeHostHelper = "host_helper"` 并在 `validateSecretRefScope` 放行 |
| Modify | `nib/worker/executor/spi.go` | `L24-30` 导出 `SecretScopeHostHelper = model.SecretScopeHostHelper` |
| Modify | `nib/worker/secrets/resolver.go` | `L25-30`/`L176-183`/`L319-336` 导出 `ScopeHostHelper` 并在 `IsKnownScope` 与 `ValuesForScope` 中放行 |
| Modify | `cmd/nib/worker_cmd.go` | 新增 `--secret-allowed-namespaces`/`--secret-shared-sources`（含 env 回落与合法性校验），注入 `NewHostResolver(NewNamespacePolicy(...))` 并为 `githosthelper` 兼容 `SecretScopeHostHelper` |
| Modify | `nib/model/task_test.go` | 补充 `SecretScopeHostHelper` 通过与非法作用域拒绝单测 |
| Modify | `nib/worker/secrets/resolver_test.go` | 补充 `ScopeHostHelper` 解析/`ValuesForScope`/脱敏以及 `NamespacePolicy` 跨 NS 阻断与 `SharedSources` 放行单测 |
| Modify | `nib/worker/host_helper_test.go` | 补充 `PrepareHostHelper` 使用 `SecretScopeHostHelper` 的正向与作用域不匹配负向单测 |
| Modify | `cmd/nib/worker_cmd_test.go` | 补充 `--secret-allowed-namespaces`/`--secret-shared-sources` CLI/env 解析、校验失败与注入 `NewTaskWorker` 行为单测 |

---

## 3. 实施要点与验收门禁

1. **最小权限与向后兼容铁律**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`SecretScopeGitCredHelper` 保持原样不删除；`ValuesForScope` 绝不暴露 `ScopeRedactOnly`；`--secret-shared-sources` 严格复用 `model.SecretRef.Validate()` 校验宿主源名格式。
2. **验收命令**：
   - `go test -race ./nib/model/... ./nib/worker/... ./cmd/nib/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
