# 分片 299a：通用外部 HostHelper 插件协议与 `sofa-executor` 子命令承接

> **上位规范**：执行本分片前必须通读 [nib-extraction-readiness-and-versioned-plugins-design.md](./nib-extraction-readiness-and-versioned-plugins-design.md)（§1、§2）。
> **所属阶段**：Stage 18 Track A（`cmd/nib` 归位与 Git 解耦第 1 片）
> **前置依赖**：无。
> **工作量预算**：`C=3 (HostHelperResolver 接口抽象 / 外部受信任 HostHelper 进程适配器与进程树清理 / sofa-executor host-helper 子命令), B=2 (nib/worker HostHelper SPI + 外部进程 stdin/stdout JSON 协议边界), L=1 (≈600 LOC 增量扩展), S=3 (stdin secret 传输与返参 Env 危险变量拦截 / 跨平台进程树回收防止孙进程泄漏 / 超时与 stderr 脱敏), G=0 => SWU=9`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **抽象 `HostHelperResolver` 接口（`nib/worker/host_helper.go`）**：
     - 将 `taskRuntime.PrepareHostHelper` 对 `Options.HostHelpers` 静态 map 的直接查表抽为 `HostHelperResolver` 接口：
       `Resolve(ctx context.Context, task executor.AssignedTask, name string) (HostHelperRegistration, bool, error)`
       （直接传入 `task`，为 `303c` 按任务 `HostHelperRefs` 动态解析提供无破坏签名）；
     - 提供默认 `StaticHostHelperResolver` 包装既有 `Options.HostHelpers` map（零破坏存量调用方）。
  2. **实现通用 `ExternalHostHelper` 适配器（新建 `nib/worker/external_host_helper.go`、`process_tree_unix.go`、`process_tree_windows.go`）**：
     - **固定调用约定**：启动外部受信任二进制时固定执行 `<binary> host-helper <helper-name>`（`<helper-name>` 严格校验 `^[a-z0-9][a-z0-9-]{0,63}$`，绝不拼接任意不可信参数）；
     - **精确 stdin/stdout JSON 协议**：
       - 请求（单行 JSON 写入 `stdin`，**绝不将 secret 放入 `argv` 或子进程环境变量**）：
         `{"helper":"...","secret_name":"...","secret_scope":"...","secret":"...","parameters":{...}}`
       - 响应（从 `stdout` 读取单行 JSON，上限 `64 KiB`；`stderr` 同样限 `64 KiB` 并在错误返回前脱敏 `secret`）：
         `{"env":["KEY=VALUE",...],"error":"..."}`
       - 默认超时：`PrepareTimeout = 10s`、`CleanupTimeout = 5s`；
     - **返参 `Env` 严格校验**：拒绝包含 `\x00`、不含 `=`、或覆盖危险宿主加载器/路径变量（`LD_PRELOAD`、`LD_LIBRARY_PATH`、`DYLD_*`、`PATH`、`IFS`、`BASH_ENV`）的条目；
     - **跨平台整棵进程树回收**：POSIX 启用 `Setpgid: true` 并在超时强杀时 `syscall.Kill(-pid, SIGKILL)`；Windows 绑定 Job Object（`JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`），确保关闭 `stdin` 优雅退出失败时连同孙进程（如 `git-credential-cache--daemon`）一并回收。
  3. **在 `cmd/sofa-executor` 增加 `host-helper git-credential` 子命令（修改 `cmd/sofa-executor/main.go`，新建 `cmd/sofa-executor/host_helper_cmd.go`）**：
     - 复用 `pkg/hosthelper/git`（`githosthelper.New()`），实现上述 stdin/stdout 协议；收到 `stdin` EOF 或信号时调用 `cleanup()` 清理 `cred.sock` / `ssh-agent` 并退出 `0`。
- **严禁触碰的禁区**：
  - 严禁在 `nib/` 中引入 `pkg/hosthelper/git` 或任何 Git 专属逻辑；
  - 严禁本片移动 `cmd/nib` 目录（留给 `299b`）；
  - 严禁修改 `nib.executor.v1` Proto 契约或 `TaskActor` 状态机。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/worker/host_helper.go` | 新增 `HostHelperResolver`（带 `task` 参数）与 `StaticHostHelperResolver` |
| Modify | `nib/worker/types.go` | 在 `Options` 中新增可选 `HostHelperResolver` 字段（为空时回退 `Options.HostHelpers`） |
| Create | `nib/worker/external_host_helper.go` | 实现 `ExternalHostHelper`（stdin/stdout JSON 协议、64 KiB 限流、`Env` 校验、脱敏与生命周期管理） |
| Create | `nib/worker/process_tree_unix.go` | POSIX `Setpgid` 与负 PID 进程组强杀封装 |
| Create | `nib/worker/process_tree_windows.go` | Windows Job Object (`KILL_ON_JOB_CLOSE`) 进程树回收封装 |
| Create | `nib/worker/external_host_helper_test.go` | 覆盖 Prepare/Cleanup、孙进程回收、危险 `Env` 拦截、超时、secret 脱敏单测 |
| Modify | `cmd/sofa-executor/main.go` | 识别 `host-helper` 子命令入口并路由至 `runHostHelperCommand` |
| Create | `cmd/sofa-executor/host_helper_cmd.go` | 实现 `sofa-executor host-helper git-credential`（委托 `pkg/hosthelper/git`） |
| Create | `cmd/sofa-executor/host_helper_cmd_test.go` | 端到端测试 `ExternalHostHelper` 驱动 `sofa-executor host-helper git-credential` |

---

## 3. 实施要点与验收门禁

1. **安全与泄漏红线**：单测必须断言 secret 原文绝不出现在 `cmd.Args`、`cmd.Env` 或报错文本中；必须测试模拟孙进程在超时强杀后被彻底回收。
2. **验收命令**：
   - `go test -race ./nib/worker/... ./cmd/sofa-executor/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
