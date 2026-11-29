# 分片 042：`sandbox { container_nesting { ... } }` HCL 契约、计划序列化与系统提示词自动注入

## 1. 目标与边界

1. 在 `internal/sandbox/spec` 中为 `sandbox` 块新增至多 1 个可选 `container_nesting` 嵌套块支持，实现智能默认 `runtime` / `image` / `privileged` / `startup_timeout` 推导，以及与外层 `runtime`（仅限 `"podman" | "docker" | "nerdctl"`，拒绝 `"host"` 与 `"kirk"`）、`registry_mirror` URL 格式和嵌套 `resources` 块的严格 Plan 期校验。
2. 确保 `SandboxConfig.ContainerNesting` 在 `.sofaplan` 编译导出与反序列化加载（`internal/planner`）中无损往返，并保持 `SandboxBlock.Value()` 的 `cty.ObjectVal` 结构稳定兼容。
3. 在 `internal/worker/runner/prompt_contract.go` 中扩展 Work 与 QC 运行时系统提示词渲染：当当前阶段选中的 `SandboxConfig.ContainerNesting != nil` 时，自动声明预连接的嵌套容器引擎（`podman` / `docker`、`CONTAINER_HOST` / `DOCKER_HOST`、`/workspace` 与 `/tmp` 挂载一致性及 `127.0.0.1:<port>` 回环直通）。
4. 同步更新 `docs/hcl-contract.md` 中 `sandbox` 块的语法规范。

**前置依赖**：`041`（已完成；若 `038` 已合入则同时覆盖 `runtime = "host"` 互斥断言）。

---

## 2. 涉及包与文件清单

- `internal/sandbox/spec/{schema.go,schema_test.go}`
- `internal/planner/{export.go,export_test.go}`（验证/补齐 `ContainerNesting` JSON 序列化往返）
- `internal/worker/runner/{prompt_contract.go,prompt_contract_test.go,worker_runner.go,runner_test.go}`
- `docs/hcl-contract.md`

---

## 3. 实现细则与防坑约束

1. **数据结构与默认值推导（`internal/sandbox/spec/schema.go`）**：
   - 定义常量：
     - `DefaultNestedPodmanImage = "quay.io/podman/stable:v5.4"`
     - `DefaultNestedDockerImage = "docker:27-dind-rootless"`
     - `DefaultNestingStartupTimeout = "45s"`
   - 新增领域结构 `ContainerNestingSpec`（附带明确 `json` tag 以支持 `.sofaplan` 持久化）：
     ```go
     type ContainerNestingSpec struct {
         Runtime        string         `json:"runtime"`
         Image          string         `json:"image"`
         Privileged     bool           `json:"privileged"`
         StartupTimeout string         `json:"startup_timeout"`
         RegistryMirror string         `json:"registry_mirror,omitempty"`
         Resources      *ResourcesSpec `json:"resources,omitempty"`
     }
     ```
   - 新增 HCL 解码块 `ContainerNestingBlock`（嵌入至 `SandboxBlock`：`NestingBlocks []ContainerNestingBlock \`hcl:"container_nesting,block"\``）：
     ```go
     type ContainerNestingBlock struct {
         Runtime        *string          `hcl:"runtime,optional"`
         Image          *string          `hcl:"image,optional"`
         Privileged     *bool            `hcl:"privileged,optional"`
         StartupTimeout *string          `hcl:"startup_timeout,optional"`
         RegistryMirror *string          `hcl:"registry_mirror,optional"`
         ResourceBlocks []ResourcesBlock `hcl:"resources,block"`
     }
     ```
   - 默认值填充规则（在 `SandboxBlock.ExecuteDuringPlan()` 与 `SandboxConfig()` 中复用同一纯函数转换）：
     - 若 `len(NestingBlocks) > 1`：报错 `sandbox must have at most one container_nesting block`；
     - 若 `len(NestingBlocks) == 1` 且 `len(ResourceBlocks) > 1`：报错 `sandbox container_nesting must have at most one resources block`；
     - `Runtime` 省略时：当外层 `SandboxBlock.Runtime == "docker"` 时默认 `"docker"`，其余情况默认 `"podman"`；
     - `Image` 省略时：有效内层 `Runtime == "docker"` 取 `DefaultNestedDockerImage`，否则取 `DefaultNestedPodmanImage`；
     - `Privileged` 省略时：默认 `true`；
     - `StartupTimeout` 省略时：默认 `DefaultNestingStartupTimeout`（`"45s"`）。
   - `cloneSandboxConfig` 必须深拷贝 `ContainerNesting`（含其内部 `*ResourcesSpec`），防止跨节点指针别名污染。
2. **`SandboxConfig.Validate()` 严格校验规则**：
   - 当 `c.ContainerNesting != nil` 时：
     - 外层 `c.Runtime` 仅允许 `"podman"`、`"docker"`、`"nerdctl"`；若为 `"kirk"` 或 `"host"`，报错：`sandbox container_nesting is only supported with runtime podman, docker, or nerdctl (got %q)`；
     - 内层 `ContainerNesting.Runtime` 仅允许 `"podman"` 或 `"docker"`；
     - `ContainerNesting.Image` 必填非空且不得包含空白字符；
     - `ContainerNesting.StartupTimeout` 必须可被 `time.ParseDuration` 解析且 `> 0`；
     - `ContainerNesting.RegistryMirror` 非空时，使用 `net/url.Parse` 校验：`Scheme` 必须为 `"http"` 或 `"https"`，`Host` 非空，且不得包含空白字符或用户信息凭证（`u.User != nil` 立即报错，严禁在配置中明文硬编码镜像仓密码！）；
     - `ContainerNesting.Resources` 非 `nil` 时复用与外层 `Resources` 完全一致的 `CPUs` / `Memory` 校验逻辑。
3. **系统提示词自动注入（`internal/worker/runner/prompt_contract.go` & `worker_runner.go`）**：
   - 在 `workRuntimeContractInput` 与 `qcRuntimeContractInput` 中传入 `ContainerNesting *sandboxspec.ContainerNestingSpec`（分别取自 `workSandbox.ContainerNesting` 与 `qcSandbox.ContainerNesting`）；
   - 当 `ContainerNesting != nil` 时，在 Work 的 `## Runtime Environment` 与 QC 的 `## Read-Only Audit Environment` 下追加确定性说明：
     - `podman` 模式说明已预连接隔离的嵌套容器守护进程（`CONTAINER_HOST` 与 `DOCKER_HOST` 均指向 `unix:///.sofa/engine/engine.sock`），支持 `podman` / `docker` CLI、`/workspace` 与 `/tmp` 卷挂载以及 `127.0.0.1:<port>` 本地端口访问，且禁止自行启动常驻后台容器引擎守护进程；
     - `docker` 模式对应说明 `DOCKER_HOST=unix:///.sofa/engine/engine.sock`。

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/sandbox/spec/schema_test.go`**：
  - 空块 `container_nesting {}` 在 `podman` / `nerdctl` 下推导为 `runtime="podman", image="quay.io/podman/stable:v5.4", privileged=true, startup_timeout="45s"`，在 `docker` 下推导为 `runtime="docker", image="docker:27-dind-rootless"`；
  - 显式覆盖 `runtime = "docker"`、`image`、`privileged = false`、`startup_timeout = "1m"`、`registry_mirror = "https://mirror.example.com"`、`resources { cpus = "2", memory = "4g" }` 全部生效且 `cloneSandboxConfig` 深拷贝独立；
  - 异常拦截：重复声明 2 个 `container_nesting` 块、外层 `runtime = "kirk"`（及 `"host"`）、非法内层 `runtime = "nerdctl"`、空白/空 `image`、非法/非正数 `startup_timeout`、非 `http(s)` 或含 `user:pass@` 的 `registry_mirror`、非法 `resources` 均精确报错。
- **`internal/planner/export_test.go`**：
  - 含 `container_nesting` 的 `sandbox` 编译导出为 `.sofaplan` JSON 再加载后，`ContainerNesting` 所有字段 1:1 完整保留。
- **`internal/worker/runner/prompt_contract_test.go` & `runner_test.go`**：
  - `ContainerNesting == nil` 时提示词与现有输出逐字节一致；
  - `ContainerNesting != nil`（`podman` 与 `docker` 两种内层运行时）时，Work 与 QC 的 `SystemPrompt` 均准确包含对应 Socket 环境变量、挂载与 `127.0.0.1` 回环说明。
