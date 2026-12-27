# 分片 286c：`nib/worker` 宿主沙箱策略（`WorkerSandboxPolicy`）、跨平台 `scratch_dir` 路径牢笼与三级清理

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§3.2）与前置分片 [286a-sandbox-manager-spi-and-runtime-rpcs.md](./286a-sandbox-manager-spi-and-runtime-rpcs.md)、[286b-sandbox-runtime-generic-container-and-dind.md](./286b-sandbox-runtime-generic-container-and-dind.md)。
> **所属阶段**：Stage 17 Track B（宿主托管通用 Sandbox 能力第 3 片：纯 `nib/worker` 策略校验、路径牢笼与清理原语，零改动 `runTask`/`emergency_stop`/`cmd/nib`）
> **前置依赖**：`286a`、`286b`。
> **工作量预算**：`C=3, B=1 (仅 nib/worker 包内策略与路径牢笼), L=1 (types.go(341) + worker.go(540) = 881 LOC + 新增 sandbox_policy.go/sandbox_jail.go/sandbox_cleanup.go ≈ 480 LOC), S=2, G=0 => SWU=7`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **定义并启动期强校验/深拷贝宿主静态策略 `WorkerSandboxPolicy`（`nib/worker/types.go`、`nib/worker/sandbox_policy.go`、`nib/worker/worker.go`）**：
     - 在 `nib/worker/types.go` 新增策略配置结构及 **`Options.{SandboxEngine sandboxruntime.GenericSandboxEngine, SandboxPolicy WorkerSandboxPolicy}`**（直接对齐 `286b` 的 `GenericSandboxEngine`，无需对旧 `Engine` 做运行时断言）：
       ```go
       type NamedHostMountSpec struct {
           HostPath string
           ReadOnly bool // 强制 true；false 时 Validate 直接拒绝
       }
       type NamespaceSandboxPolicy struct {
           AllowDockerNesting     bool
           AllowedNamedHostMounts []string
           AllowedRuntimes        []string // 空则继承 worker 已探测支持集合
       }
       type ResolvedNamespacePolicy struct {
           AllowDockerNesting     bool
           AllowedNamedHostMounts []string // 排序后的白名单切片
           AllowedRuntimes        []string // 最终排序交集；空切片严格表示 0 个可用运行时
       }
       type WorkerSandboxPolicy struct {
           ScratchRoot     string
           NamedHostMounts map[string]NamedHostMountSpec
           Namespaces      map[string]NamespaceSandboxPolicy
       }
       ```
     - 新建 `nib/worker/sandbox_policy.go` 实现 `Validate()`、`Clone()`、`ExtractWorkerRuntimes(attrs map[string]string, allowHost bool) []string` 与 `(p WorkerSandboxPolicy) ResolveNamespacePolicy(ns string, workerRuntimes []string, allowHost bool) (ResolvedNamespacePolicy, error)`：
       - **零值合法性**：零值 `WorkerSandboxPolicy{}` 合法（保障既有全部 `NewTaskWorker` 测试 0 回归）；
       - **`ScratchRoot` 与 `NamedHostMounts[*].HostPath` 校验（防 `-v` 冒号与控制字符注入）**：非空路径拒绝纯空白、NUL、`\r`/`\n`、非绝对路径、文件系统根目录（`filepath.Dir(clean) == clean`）以及**除合法 Windows 盘符前缀（`^[A-Za-z]:[/\\]`）外的任意冒号 `:`**；`NamedHostMounts` 的 key 须匹配 `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$` 且 `ReadOnly == true`；
       - **`Namespaces` 校验**：拒绝空/纯空白或含前后空白的 namespace 键（`strings.TrimSpace(ns) != ns`）；`AllowedNamedHostMounts` 与 `AllowedRuntimes` 拒绝空项、前后空白与重复项，前者每项须已注册于 `NamedHostMounts`，后者仅允许 `podman`/`docker`/`nerdctl`/`katacontainer`/`host`（**显式拒绝遗留 `"kirk"`**）；
       - **`ExtractWorkerRuntimes(attrs, allowHost)`**：按 `,` 拆分 `attrs["runtime"]`（对齐 `nib/sysinfo/probe.go:206-210` 逗号分隔格式），trim/lowercase 后仅保留 `{podman, docker, nerdctl, katacontainer}`（过滤 `"kirk"` 及未知项），**仅当 `allowHost == true` 时纳入 `"host"`**，去重并升序返回；
       - **`ResolveNamespacePolicy(ns, workerRuntimes, allowHost)`（权限失败封闭 + 普通容器开放）**：
         - `ns == "" || strings.TrimSpace(ns) != ns` → 返回 `executor.ErrSandboxPermissionDenied`（永不匹配 `Namespaces[""]`）；
         - 无论 `workerRuntimes` 或 `Namespaces[ns].AllowedRuntimes` 是否含 `"host"`，当 `allowHost == false` 时一律剥离 `"host"`；
         - 合法 `ns` 未出现在 `p.Namespaces` 中时，返回特权失败封闭策略 `ResolvedNamespacePolicy{AllowDockerNesting: false, AllowedNamedHostMounts: nil, AllowedRuntimes: workerSupported}`（允许无特权常规容器，禁止 `docker_nesting` 与命名宿主挂载）；
         - 合法 `ns` 出现在 `p.Namespaces` 中时，若其 `AllowedRuntimes` 非空则与 `workerSupported` 取排序交集（交集为空则表示 0 个可用运行时），为空则继承 `workerSupported`；
     - 在 `nib/worker/worker.go` `normalizeWorkerOptions`（`L78-115`）调用 `opts.SandboxPolicy.Validate()` 并以 `opts.SandboxPolicy = opts.SandboxPolicy.Clone()` 深拷贝全部 map 与 slice，防止构造后外部修改绕过校验。
  2. **实现跨平台 `scratch_dir` 路径牢笼与容器挂载校验（`nib/worker/sandbox_jail.go`）**：
     - `AllocateScratchDir(scratchRoot, namespace, taskID string, generation, attempt uint64) (string, error)`：
       - 拒绝空/未去空白的 `namespace`/`taskID` 及非法 `scratchRoot`（`ErrSandboxInvalidArgument`），并以 `os.Lstat(absScratchRoot)` 校验其为非符号链接/非 junction 目录（符号链接/irregular → `ErrSandboxPermissionDenied`）；
       - 将 `namespace`/`taskID` 清洗为 `[A-Za-z0-9_-]`（**不含 `.`**，规避 Windows 保留设备名如 `CON.foo` 与尾部点）、剥离前导 `-`、空时回落 `"id"`、限长 `<= 32` 字符 + 原始输入 SHA-256 前 4 字节（8 位小写十六进制）；
       - 通过 `os.OpenRoot(absScratchRoot)` 逐级检查符号链接并创建 `<nsSlug>-<h8>/<taskSlug>-<h8>/g<gen>-a<att>`，最终对任务目录显式 `os.Chmod(dir, 0o700)`；
     - `ResolveScratchSubpath(scratchDir, rel string, createMissingDir bool) (string, error)`：
       - **严格跨平台（Windows/Linux 统一编译，禁止使用 Unix 专用 `syscall.O_NOFOLLOW`）**：
       - **每次调用均先校验 `scratchDir`**：非空、绝对、无 NUL/`\r`/`\n`，经 `os.Lstat(absScratchDir)` 拒绝符号链接/Windows junction（`info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0` → `ErrSandboxPermissionDenied`）与非目录/不存在（`ErrSandboxInvalidArgument`）；
       - 拒绝空/纯空白 `rel`、绝对路径、`:`（同时阻断 `-v` 冒号注入与 Windows 盘符）、反斜杠 `\`、NUL/`\r`/`\n`；**先按 `/` 切分原始 `rel` 拒绝任意 `..` 段，再 `path.Clean`**（防御 `symlink/../target` 折叠绕过）；若 `cleaned == "."`（覆盖 `"."` 与 `"./"`）直接返回 `absScratchDir`；
       - 打开 `root, err := os.OpenRoot(absScratchDir)`（`defer root.Close()`），逐段调用 `root.Lstat(prefix)`：
         - 任意已存在前缀满足 `info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0` → 立即返回 **`executor.ErrSandboxPermissionDenied`**（同时拦截逃逸符号链接、根内符号链接与 Windows NTFS 目录 junction）；
         - 任意已存在**中间段**非目录（`!info.IsDir()`）→ 返回 `executor.ErrSandboxInvalidArgument`；
         - 已存在**末段**允许常规文件、目录或 Unix socket（`info.IsDir() || info.Mode().IsRegular() || info.Mode()&os.ModeSocket != 0`，同时支持单文件挂载与 `286a` `ForwardEndpointRequest.scratch_uds_subpath`），拒绝其他特殊设备/FIFO（`ErrSandboxInvalidArgument`）；且 `createMissingDir == true` 时绝不对已存在的文件/socket 调用 `root.Mkdir`；
         - 缺失段在 `createMissingDir == true` 时于 `root` 内逐级 `root.Mkdir(prefix, 0o700)`；在 `createMissingDir == false` 时直接返回校验通过的拼接绝对路径；
     - `ValidateContainerMounts(mounts []executor.ContainerMount, scratchDir string, nsPolicy ResolvedNamespacePolicy, namedMounts map[string]NamedHostMountSpec, nestingActive bool) ([]sandboxruntime.BindMount, error)`：
       - 强制 `(m.HostSubpath != "") != (m.NamedMount != "")`（XOR，否则 `ErrSandboxInvalidArgument`）；
       - `NamedMount != ""` 时强制 `m.ReadOnly == true` 且命中 `nsPolicy.AllowedNamedHostMounts` 与 `namedMounts`（否则 `ErrSandboxPermissionDenied`）；
       - `HostSubpath != ""` 时调用 `ResolveScratchSubpath(scratchDir, m.HostSubpath, true)` 预先以 worker 用户创建缺失宿主目录；
       - `ContainerPath` 须先按 `/` 分段拒绝 `..`、拒绝 `:`/`\`/NUL/`\r`/`\n` 再 `path.Clean` 校验为干净 POSIX 绝对路径（以 `cleaned` 去重并写入 `BindMount.Target`），禁止 `"/"`、重复目标路径、`/.nib`、`/.nib/llm-proxy.sock`（含子路径 `/.nib/llm-proxy.sock/...`），且 `nestingActive == true` 时同时禁止 `/.nib/engine`、`/.nib/engine-tls` 及其全部子路径。
  3. **实现可注入测试的三级 `CleanupScratchDir`（`nib/worker/sandbox_cleanup.go`）与完整单测**：
     - 导出 `CleanupScratchDir(ctx context.Context, cliBin, fallbackImage, scratchDir string) error`（`ctx == nil` 归一为 `context.Background()`，内部使用本地轻量 `os/exec` `CommandRunner` 实现）与可注入测试钩子 `cleanupScratchDirWithRunner(ctx context.Context, goos string, runner sandboxruntime.CommandRunner, cliBin, fallbackImage, scratchDir string) error`：
       - **入口围栏与幂等性**：拒绝空串、相对路径、NUL/`\r`/`\n`、非盘符 `:` 与文件系统根目录；先 `os.Lstat(scratchDir)`——若 `os.IsNotExist(err)` 立即返回 `nil`；若 `info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !info.IsDir()` 仅执行 `os.Remove(scratchDir)` 绝不传入清理容器；
       - **Step 1**：`os.RemoveAll(scratchDir)`；若遇 `os.ErrPermission`，先跳过 `d == nil || d.Type()&(os.ModeSymlink|os.ModeIrregular) != 0` 做一次 `filepath.WalkDir` 权限修复（目录 `0o700`、常规文件 `0o600`）并重试 `os.RemoveAll`（根治 Windows 只读文件清理失败）；
       - **Step 2**：若仍报权限错且 `goos == "linux"` 且 `cliBin != ""` 且 `isPodmanBin(cliBin)`（`strings.TrimSuffix(strings.ToLower(filepath.Base(cliBin)), ".exe") == "podman"`），执行 `<cliBin> unshare rm -rf -- <scratchDir>`；若随后 `os.Lstat(scratchDir)` 返回 `os.ErrNotExist` 直接短路返回 `nil`；
       - **Step 3**：若仍存在且 `cliBin != ""` 且 `fallbackImage != ""`（仅复用沙箱已用镜像，绝不硬编码拉取外网镜像），运行一次性容器 `<cliBin> run --rm --user 0:0 --network none [--http-proxy=false] --entrypoint /bin/sh -v <scratchDir>:/cleanup-target:rw <fallbackImage> -c 'for f in /cleanup-target/* /cleanup-target/.[!.]* /cleanup-target/..?*; do [ -e "$f" ] || [ -L "$f" ] || continue; chmod -R u+rwx -- "$f" 2>/dev/null || true; rm -rf -- "$f"; done'`（其中 `--http-proxy=false` 匹配 `isPodmanBin(cliBin)`），随后 Step 4 `os.RemoveAll(scratchDir)`；
     - 新增 `nib/worker/sandbox_jail_test.go`：覆盖 `WorkerSandboxPolicy.Validate()`/`Clone()`/`ExtractWorkerRuntimes`/`ResolveNamespacePolicy`（零值合法、非只读拒绝、`:`/控制字符拒绝、空/未去空白 namespace、未配置 namespace 权限失败封闭、`"kirk"` 拒绝、外部篡改无效）、`AllocateScratchDir`（含非 `.` slug 与 `OpenRoot` 符号链接防护）、`ResolveScratchSubpath`（`"."`/`"./"`、根自身符号链接、逃逸/根内/祖先符号链接、`symlink/../target`、中间段非目录、单文件与 UDS socket、`:`/`\`/NUL）、`ValidateContainerMounts`（XOR、`read_only=false` 命名挂载、`:` 注入、清洗去重、保留路径及子路径拦截）及 `cleanupScratchDirWithRunner`（`ErrNotExist` 幂等、符号链接/非目录直删、`WalkDir` 只读修复、Step 2 短路与 Step 3 `--user 0:0`+`chmod` 容器命令验证）。
- **严禁触碰的禁区**：
  - 严禁在本片修改 `nib/worker/{execute.go, emergency_stop.go}` 或 `cmd/nib/worker_cmd.go`（全部留待紧邻分片 `286d`）；
  - 严禁修改 `nib/sandbox/runtime/`；严禁 `nib/...` 导入 `internal/...`。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/worker/types.go` | 新增 `WorkerSandboxPolicy`/`NamespaceSandboxPolicy`/`ResolvedNamespacePolicy`/`NamedHostMountSpec` 与 `Options.{SandboxEngine, SandboxPolicy}` |
| Create | `nib/worker/sandbox_policy.go` | 实现 `WorkerSandboxPolicy.Validate()`、`Clone()`、`ExtractWorkerRuntimes()` 与 `ResolveNamespacePolicy()` |
| Modify | `nib/worker/worker.go` | `L78-115` `normalizeWorkerOptions` 调用 `SandboxPolicy.Validate()` 并深拷贝保存 |
| Create | `nib/worker/sandbox_jail.go` | 实现 `AllocateScratchDir`、跨平台 `os.OpenRoot`+`root.Lstat` `ResolveScratchSubpath` 与 `ValidateContainerMounts` |
| Create | `nib/worker/sandbox_cleanup.go` | 实现带入口围栏、幂等短路与可注入 `CommandRunner` 的三级 `CleanupScratchDir` |
| Create | `nib/worker/sandbox_jail_test.go` | 覆盖策略校验/克隆/解析、路径牢笼全边界用例、`-v` 冒号注入拦截与三级清理回退测试 |

---

## 3. 实施要点与验收门禁

1. **跨平台安全与防绕过铁律**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；`ResolveScratchSubpath` 每次调用均须 `os.Lstat(absScratchDir)`、先分段拒绝 `..` 与 `:` 再 `path.Clean`，并以 `os.ModeSymlink|os.ModeIrregular` 统一拦截 Unix 符号链接与 Windows NTFS junction；`normalizeWorkerOptions` 必须深拷贝 `SandboxPolicy`；`CleanupScratchDir` 严禁将符号链接传入清理容器，Step 3 必须带 `--user 0:0` 且仅复用沙箱已用镜像。
2. **验收命令**：
   - `go test -race ./nib/worker/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
