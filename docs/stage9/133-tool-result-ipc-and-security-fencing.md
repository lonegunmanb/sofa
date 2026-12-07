# 分片 133：自定义工具带外结果信道（`SOFA_TOOL_RESULT_PATH`）、`os.Root` 纵深安全围栏与全拓扑挂载打通

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [tool-out-of-band-ipc-and-stream-separation-design.md](./tool-out-of-band-ipc-and-stream-separation-design.md) §1–§3。
> **前置依赖**：无（与 Track A `122`–`129`、Track B `130`–`132` 完全正交，零 `internal/actor/*` 控制面改动）。

---

## 1. 目标与严格边界

本分片完成 `go_tool` 与 `external_tool` **结构化控制返回值与标准流（`stdout`/`stderr`）的物理分离**，并在跨信任域边界补齐八重安全围栏：

1. **沙箱挂载层与宿主机环境净化（`internal/sandbox/runtime`）**：
   - 新增常量 `ContainerToolIPCDir = "/.sofa/tool-ipc"`；
   - `SessionMountLayout` 新增 `ToolIPCDir`（非空时挂载 `/.sofa/tool-ipc:rw`，不受 `ReadOnlyWorkspace` 影响）；
   - `NodeContainerSpec` 新增角色物理分卷 `WorkToolIPCDir`（`/.sofa/tool-ipc/work:rw`）与 `QCToolIPCDir`（`/.sofa/tool-ipc/qc:rw`），确保共享节点容器内 `work` 与 `qc` 物理隔离且 `/workspace/.git:ro` 始终保持在挂载列表最末尾；
   - `SanitizeHostBaseEnv` 大小写不敏感剥离一切继承自宿主机父进程的 `SOFA_TOOL_*` 变量；
   - 将 `PodmanEngine`（`execCommandRunner`）与 `HostEngine.Exec` 中的无界 `bytes.Buffer` 替换为 `4 MiB` 有界 `cappedBuffer`，并统一补齐 `cmd.WaitDelay = 2 * time.Second` 防孤儿孙进程占管挂死。
2. **`os.OpenRoot` 内核囚禁与单次密码学随机结果信道（`internal/tool/runtime/ipc*.go`）**：
   - 基于 Go 1.27 `os.OpenRoot` + `128-bit` `crypto/rand` 单次子目录 `call-<32-hex>` + Unix `O_RDONLY | O_NOFOLLOW | O_NONBLOCK` + 双重 `Stat` 常规文件核验 + `4 MiB` `io.LimitReader` + `defer Close()` 零残留销毁，彻底阻断符号链接逃逸、FIFO 阻塞挂死、跨轮次篡改、半成品走私与巨型文件 OOM。
3. **`go_tool` 透明原子落盘与 `external_tool` Fail-Closed 双模提取（`internal/tool/runtime/{compiler,executor}.go`）**：
   - `GenerateGoToolWrapper` 优先向 `SOFA_TOOL_RESULT_PATH` 执行同目录临时文件 `0600` + `os.Rename` 原子写入（未设置时回退 `os.Stdout`），存量 `.sofa.hcl` 零改动自动免疫 `fmt.Println` / 子进程 `stdout` 杂音；
   - `Executor.Invoke` 强制拦截用户 `Env`/`EnvRefs` 中的 `(?i)^SOFA_TOOL_*` 保留键，统一收集 `go_tool` 与 `external_tool` 的全部 `secrets` 执行错误脱敏且绝不暴露宿主机 `hostRootDir` 路径，按 [上位设计 §3.3 决策矩阵](./tool-out-of-band-ipc-and-stream-separation-design.md) 执行 Fail-Closed 提取与存量无痕 `stdout` 回退。
4. **全执行拓扑打通（`WorkerRunner`、`action "tool"`、`trap "probe"`、`OneShotContainerRunner`）**：
   - `WorkerRunner` 为 `work` 与 `qc` 分别创建 `<execRoot>/tool-ipc/{work,qc}`（`0700`，每轮启动前清空残留）并注入 `ExecutorOptions`；
   - 修复 `internal/action/runtime/tool_handler.go` 中 `hostExec`/`containerExec` 原先丢弃 `Executor` 计算环境导致 `SOFA_TOOL_RESULT_PATH` 丢失的问题：在 **`req.WorkDir` 之外**分配独立 `0700` 临时 IPC 目录（防止污染容器 `/workspace` 视图），拦截 `action "tool"` `env_refs` 中的 `(?i)^SOFA_TOOL_*`，并经 `ContainerRunRequest.ToolIPCDir` → `OneShotContainerRunner.RunOnce`（同时有界化 `defaultActionContainerExec` 输出缓冲）完整打通 `action "tool"` 与 `trap "probe"`。

- **本分片禁止事项**：**严禁**在本分片混入实时流式 `EventToolShellOutput` 推送（属于分片 `134`）；**严禁**触碰 `internal/actor/*`、`internal/config/*`、`internal/planner/*` 或 `web/*`。

---

## 2. 精确修改与新增文件清单

| 操作 | 相对路径 | 职责说明 |
| :---: | :--- | :--- |
| Modify | `internal/sandbox/runtime/spec.go` | 新增 `ContainerToolIPCDir`、`DefaultMaxCapturedStdioBytes`、`SessionMountLayout.ToolIPCDir`、`NodeContainerSpec.{WorkToolIPCDir,QCToolIPCDir}`、`ExecResult.{StdoutTruncated,StderrTruncated}` 与 `BuildRunArgs` 挂载渲染 |
| Create | `internal/sandbox/runtime/capped_buffer.go` | 有界 `cappedBuffer`（上限 `4 MiB`，超出后静默丢弃后续字节并置 `Truncated() == true`，永不阻塞子进程管道写端） |
| Modify | `internal/sandbox/runtime/podman.go` | `execCommandRunner.Run` 改用 `cappedBuffer` + `cmd.WaitDelay = 2 * time.Second`；`PodmanEngine.Exec` 透传截断标志；`nodeContainerRoleMounts` 按非空条件追加 `/.sofa/tool-ipc/{work,qc}:rw` |
| Modify | `internal/sandbox/runtime/host.go` | `shouldStripHostEnvKey` 追加 `strings.HasPrefix(upper, "SOFA_TOOL_")`；`HostEngine.Exec` 改用 `cappedBuffer` 透传截断标志 |
| Modify | `internal/sandbox/runtime/podman_test.go`、`host_test.go` | 单测 `ToolIPCDir` / `WorkToolIPCDir` / `QCToolIPCDir` 挂载顺序（始终位于 `/workspace/.git:ro` 之前）、`SOFA_TOOL_*` 大小写剥离与 `4 MiB` `cappedBuffer` 截断防 OOM |
| Create | `internal/tool/runtime/ipc.go` | `ToolResultPathEnv`、`ReservedToolEnvPrefix`、`DefaultMaxToolResultBytes`、`IsReservedToolEnvKey`、`ScrubToolIPCDir` 与 `perCallResultChannel`（`os.OpenRoot`、`128-bit` `call-<32-hex>`、空目录/残留 `.tmp` 探测、`4 MiB` `LimitReader`、`Close`） |
| Create | `internal/tool/runtime/ipc_unix.go` | `//go:build !windows`：`openRegularNoFollow` 使用 `os.O_RDONLY \| syscall.O_NOFOLLOW \| syscall.O_NONBLOCK` |
| Create | `internal/tool/runtime/ipc_windows.go` | `//go:build windows`：`openRegularNoFollow` 使用 `root.OpenFile(relPath, os.O_RDONLY, 0)` |
| Create | `internal/tool/runtime/ipc_test.go`、`ipc_unix_test.go` | 单测随机目录唯一性、即时清理、符号链接拒绝、目录篡改拒绝、Unix `syscall.Mkfifo` `<100ms` 非阻塞拒绝、残留 `.tmp` 拒绝、`4 MiB` 超限拒绝与零宿主机路径暴露 |
| Modify | `internal/tool/runtime/compiler.go` | `GenerateGoToolWrapper` 实现 `SOFA_TOOL_RESULT_PATH` 同目录 `CreateTemp` + `Chmod(0600)` + `Rename` 原子落盘与未设置时 `Stdout` 回退 |
| Create | `internal/tool/runtime/compiler_test.go` | 编译真实 `go_tool` 二进制校验带 ANSI/多行 `fmt.Println` 杂音下的原子落盘、零 `.tmp` 残留及无环境变量时的 `Stdout` 回退 |
| Modify | `internal/tool/runtime/executor.go` | 扩展 `ContainerExecResult` / `ExecutorOptions.{HostToolIPCDir,ContainerToolIPCDir,MaxResultBytes}`；拦截 `(?i)^SOFA_TOOL_*`；统一 `go_tool`/`external_tool` 密钥脱敏与 Fail-Closed 双模读取 |
| Modify | `internal/tool/runtime/executor_test.go`、`host_mode_test.go` | 全矩阵功能与对抗安全单测（`go_tool` 接受/拒绝杂音免疫、`external_tool` 双模、`0` 字节/尾随垃圾/非零退出码/符号链接/超限文件/`SOFA_TOOL_*` 劫持/密钥脱敏/工作区零污染） |
| Modify | `internal/action/runtime/tool_handler.go`、`tool_handler_test.go` | `ContainerRunRequest.ToolIPCDir`；校验拒绝 `action` `env_refs` 中的 `(?i)^SOFA_TOOL_*`；在 `req.WorkDir` 外部创建 `0700` 临时 IPC 目录并在 `hostExec`/`containerExec` 中合并转发 `SOFA_TOOL_RESULT_PATH` |
| Modify | `internal/worker/daemon/daemon.go`、`daemon_test.go` | `OneShotContainerRunner.RunOnce` 透传 `ToolIPCDir: req.ToolIPCDir` 至 `SessionMountLayout`，并将 `defaultActionContainerExec` 升级为有界 `cappedBuffer` |
| Modify | `internal/worker/runner/node_container.go`、`worker_runner.go`、`node_container_test.go` | 创建 `<execRoot>/tool-ipc/{work,qc}`（`0700`），挂载至共享节点容器与单会话 `MountLayout`，每轮执行前调用 `toolruntime.ScrubToolIPCDir` 清空残留，并向 Work/QC `NewExecutor` 传入 `HostToolIPCDir` 与 `ContainerToolIPCDir` |
| Modify | `internal/tool/runtime/executor_integration_test.go`、`internal/action/runtime/action_integration_test.go` | `//go:build integration`：真实 Podman 容器下含 `stdout` 杂音的 `go_tool`/`external_tool`、容器内符号链接逃逸阻断与 `/workspace` Git 工作树零脏文件验证 |

---

## 3. 保姆级实现细则

### 3.1 `internal/sandbox/runtime` 有界捕获与角色分卷挂载

1. **`cappedBuffer`（`internal/sandbox/runtime/capped_buffer.go`）**：
   - 常量 `DefaultMaxCapturedStdioBytes = 4 << 20`（定义在 `spec.go`）；
   - `type cappedBuffer struct { buf bytes.Buffer; limit int; truncated bool }`；
   - `Write(p []byte) (int, error)`：**必须始终返回 `len(p), nil`**（严禁向 `os/exec` 返回短写错误导致子进程 `SIGPIPE` 或提前终止 I/O 拷贝，从而影响带外结果正常落盘！）；当 `b.buf.Len() < b.limit` 时仅追加剩余配额字节，只要发生过丢弃即置 `b.truncated = true`；
   - `ExecResult`（`spec.go:145`）新增布尔字段 `StdoutTruncated bool` 与 `StderrTruncated bool`（零值 `false` 完全兼容既有字面量构造）；
   - `CommandRunner` 接口保持向后兼容，可新增内部可选接口 `boundedCommandRunner`（`RunBounded(...) (ExecResult, error)`）供 `execCommandRunner` 实现（同时加 `cmd.WaitDelay = 2 * time.Second`），使现有单测中手写的 `scriptedCmdRunner` 无需改签名即可继续工作。
2. **`SessionMountLayout` 与 `NodeContainerSpec` 挂载顺序（`spec.go` & `podman.go`）**：
   - `spec.go:502` 的 `systemMounts` 表在 `{layout.ToolsDir, "/.sofa/tools", true}` 后紧接追加：
     `{layout.ToolIPCDir, ContainerToolIPCDir, false}`（注意：**绝不可受 `ReadOnlyWorkspace` 或 `ReadOnlyArtifacts` 影响**，因只读 QC 会话与 `writable_paths = []` 的 Worker 同样必须向自己的 IPC 目录写工具结果！）；
   - `podman.go:1182` 的 `nodeContainerRoleMounts(spec NodeContainerSpec)` 仅当 `strings.TrimSpace(spec.WorkToolIPCDir) != ""` / `strings.TrimSpace(spec.QCToolIPCDir) != ""` 时分别追加 `{Source: spec.WorkToolIPCDir, Target: ContainerToolIPCDir + "/" + NodeWorkRole, ReadOnly: false}` 与 `{Source: spec.QCToolIPCDir, Target: ContainerToolIPCDir + "/" + NodeQCRole, ReadOnly: false}`（判空保证所有存量最小化构造 `NodeContainerSpec` 的单元测试零回归，且 `RoleMounts` 天然位于 `/workspace/.git:ro` 之前）。
3. **`SanitizeHostBaseEnv`（`host.go:52`）**：
   ```go
   func shouldStripHostEnvKey(key string) bool {
       upper := strings.ToUpper(key)
       if _, found := hostEnvStripKeys[upper]; found {
           return true
       }
       return strings.HasPrefix(upper, "PLUGIN_") || strings.HasPrefix(upper, "SOFA_TOOL_")
   }
   ```

### 3.2 `internal/tool/runtime/ipc*.go` 内核囚禁信道精确实现

1. **导出符号与轮前清扫函数**：
   - `const ToolResultPathEnv = "SOFA_TOOL_RESULT_PATH"`
   - `const ReservedToolEnvPrefix = "SOFA_TOOL_"`
   - `const DefaultMaxToolResultBytes int64 = 4 << 20`
   - `func IsReservedToolEnvKey(key string) bool`：`strings.HasPrefix(strings.ToUpper(strings.TrimSpace(key)), ReservedToolEnvPrefix)`；
   - `func ScrubToolIPCDir(hostDir string) error`：当 `strings.TrimSpace(hostDir) == ""` 时返回 `nil`；否则确保 `os.MkdirAll(hostDir, 0o700)`，再通过 `root, err := os.OpenRoot(hostDir)` 读取顶层目录项并逐个 `root.RemoveAll(name)`（供 `WorkerRunner` 在每个 Work / QC 轮次启动前清扫上一轮异常崩溃可能遗留的条目，且全过程受 `os.Root` 保护不跟随越界符号链接）。
2. **`openPerCallResultChannel(hostToolIPCDir, containerToolIPCDir string, hostMode bool, maxResultBytes int64) (*perCallResultChannel, error)`**：
   - 若 `strings.TrimSpace(hostToolIPCDir) == ""`：
     - 当 `!hostMode` 时返回 `(nil, nil)`（兼容纯内存桩单测）；
     - 当 `hostMode` 时自动调用 `os.MkdirTemp("", "sofa-tool-ipc-*")` + `os.Chmod(tmpRoot, 0o700)` 创建单次私有根并标记 `ownsHostRoot = true`；
   - 使用 `crypto/rand.Read(token[:16])` 生成 `callDirName := "call-" + hex.EncodeToString(token[:])`；
   - 打开 `root, err := os.OpenRoot(hostRoot)` 并执行 `root.Mkdir(callDirName, 0o700)`（**不预创建 `result.json`**）；
   - `targetEnvPath`：`hostMode` 下为 `filepath.Join(hostRoot, callDirName, "result.json")`；容器模式下为 `path.Join(effectiveContainerIPCDir, callDirName, "result.json")`（`effectiveContainerIPCDir` 默认 `sandboxruntime.ContainerToolIPCDir`）。
3. **`(c *perCallResultChannel) ReadResult() (data []byte, usedChannel bool, err error)` 严格顺序**：
   - **所有错误文案一律不拼接 `c.hostRootDir`**，仅使用逻辑标识 `SOFA_TOOL_RESULT_PATH`；
   - 第一步：`dirInfo, err := c.root.Lstat(c.callDirName)` → 报错或 `dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir()` 时立即返回 `(nil, true, errors.New("SOFA_TOOL_RESULT_PATH parent directory was missing or tampered with"))`；
   - 第二步：`callRoot, err := c.root.OpenRoot(c.callDirName)`（`defer callRoot.Close()`）；
   - 第三步：`info, err := callRoot.Lstat("result.json")`：
     - 若 `errors.Is(err, fs.ErrNotExist)`：打开当前目录 `dirFile, derr := callRoot.Open(".")` 读取 `names, _ := dirFile.Readdirnames(2)`（`dirFile.Close()`）——若 `len(names) > 0`（例如残留未完成重命名的 `.result-*.tmp` 或其他杂物），**立即返回 `(nil, true, errors.New("SOFA_TOOL_RESULT_PATH directory contains incomplete or unexpected artifacts"))`**；仅当目录完全为空时返回 `(nil, false, nil)` 允许回退 `stdout`！
     - 若 `err != nil`：返回 `(nil, true, errors.New("inspect SOFA_TOOL_RESULT_PATH failed"))`；
     - 若 `info.Mode()&os.ModeSymlink != 0`：返回 `(nil, true, errors.New("SOFA_TOOL_RESULT_PATH must not be a symbolic link"))`；
     - 若 `!info.Mode().IsRegular()`：返回 `(nil, true, errors.New("SOFA_TOOL_RESULT_PATH must be a regular file"))`（在此处即拦截 FIFO / Socket / 设备 / 目录，绝不进入 `Open`）；
     - 若 `info.Size() > c.maxBytes`：返回 `(nil, true, fmt.Errorf("SOFA_TOOL_RESULT_PATH exceeds maximum size of %d bytes", c.maxBytes))`；
   - 第四步：调用平台函数 `f, err := openRegularNoFollow(callRoot, "result.json")`（Unix 下 `os.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK`；Windows 下 `os.O_RDONLY`），`defer f.Close()`；
   - 第五步：对已打开句柄二次校验 `st, err := f.Stat()`（断言 `st.Mode()&os.ModeSymlink == 0 && st.Mode().IsRegular()` 且 `st.Size() <= c.maxBytes`）；
   - 第六步：`buf, err := io.ReadAll(io.LimitReader(f, c.maxBytes+1))`，若 `int64(len(buf)) > c.maxBytes` 返回超限错误；否则返回 `(buf, true, nil)`。
4. **`(c *perCallResultChannel) Close()`**：无条件执行 `c.root.RemoveAll(c.callDirName)`、`c.root.Close()`，若 `c.ownsHostRoot` 则额外执行 `os.RemoveAll(c.hostRootDir)`。

### 3.3 `GenerateGoToolWrapper` 原子写升级（`internal/tool/runtime/compiler.go`）

在生成代码的 `import` 块中补充 `_sofafilepath "path/filepath"`，并将原第 208–211 行直接写 `_sofaos.Stdout` 的代码替换为：
```go
	if _resultPath := _sofastrings.TrimSpace(_sofaos.Getenv("SOFA_TOOL_RESULT_PATH")); _resultPath != "" {
		_payload, _encErr := _sofajson.Marshal(resp)
		if _encErr != nil {
			_sofafmt.Fprintf(_sofaos.Stderr, "encode response: %v\n", _encErr)
			_sofaos.Exit(1)
		}
		_payload = append(_payload, '\n')
		_tmpFile, _tmpErr := _sofaos.CreateTemp(_sofafilepath.Dir(_resultPath), ".result-*.tmp")
		if _tmpErr != nil {
			_sofafmt.Fprintf(_sofaos.Stderr, "create result temp file: %v\n", _tmpErr)
			_sofaos.Exit(1)
		}
		_tmpName := _tmpFile.Name()
		if _chmodErr := _tmpFile.Chmod(0o600); _chmodErr != nil {
			_ = _tmpFile.Close()
			_ = _sofaos.Remove(_tmpName)
			_sofafmt.Fprintf(_sofaos.Stderr, "chmod result temp file: %v\n", _chmodErr)
			_sofaos.Exit(1)
		}
		if _, _wErr := _tmpFile.Write(_payload); _wErr != nil {
			_ = _tmpFile.Close()
			_ = _sofaos.Remove(_tmpName)
			_sofafmt.Fprintf(_sofaos.Stderr, "write result temp file: %v\n", _wErr)
			_sofaos.Exit(1)
		}
		if _cErr := _tmpFile.Close(); _cErr != nil {
			_ = _sofaos.Remove(_tmpName)
			_sofafmt.Fprintf(_sofaos.Stderr, "close result temp file: %v\n", _cErr)
			_sofaos.Exit(1)
		}
		if _renErr := _sofaos.Rename(_tmpName, _resultPath); _renErr != nil {
			_ = _sofaos.Remove(_tmpName)
			_sofafmt.Fprintf(_sofaos.Stderr, "commit result file: %v\n", _renErr)
			_sofaos.Exit(1)
		}
	} else {
		if err := _sofajson.NewEncoder(_sofaos.Stdout).Encode(resp); err != nil {
			_sofafmt.Fprintf(_sofaos.Stderr, "encode response: %v\n", err)
			_sofaos.Exit(1)
		}
	}
```

### 3.4 `toolruntime.Executor` 环境锁死、统一脱敏与双模提取（`internal/tool/runtime/executor.go`）

1. **保留环境变量前置拦截**：
   - 在 `materializeExternalToolEnv(staticEnv, envRefs, lookupEnv)` 开头同时遍历 `staticEnv` 与 `envRefs` 的键名：凡 `IsReservedToolEnvKey(k)` 为真，立即返回 `fmt.Errorf("tool environment key %q is reserved by sofa runtime", k)`；
   - **不论 `HostMode` 真假、不论 `Kind == "go"` 还是 `"external"`**，只要 `len(binding.Env) > 0 || len(binding.EnvRefs) > 0`，一律先调用 `materializeExternalToolEnv` 校验保留键并提取 `secrets`（修补原代码在 `!e.hostMode && Kind == "go"` 时若 `ToolBinding` 携带 `Env`/`EnvRefs` 未校验也未收集 `secrets` 的盲区！）。
2. **有界截断感知与单次信道生命周期**：
   - 新增内部可选包装或辅助适配使 `NewPodmanContainerExec` 能感知 `ExecResult.StdoutTruncated`（例如通过 `ExecutorOptions.ExecBounded` 或在 `stdout` 达 `DefaultMaxCapturedStdioBytes` 时校验，优先提供 `type BoundedExecResult struct { Stdout, Stderr string; ExitCode int; StdoutTruncated, StderrTruncated bool }` 与可选 `ExecutorOptions.BoundedExec`，保持原 `ExecutorOptions.Exec` `ContainerExecFunc` 签名 100% 不变以兼容全部存量调用方，并将 `NewPodmanContainerExec` 同时适配两者或提供 `NewBoundedContainerExec`）；
   - 在 `Invoke` 进入子进程执行前调用 `ipcCh, ipcErr := openPerCallResultChannel(e.hostToolIPCDir, e.containerToolIPCDir, e.hostMode, e.maxResultBytes)`，成功则立即 `defer ipcCh.Close()`；若 `ipcCh != nil`，在传给 `execFn` 的 `env` 副本最后写入 `env[ToolResultPathEnv] = ipcCh.targetEnvPath`；
   - 子进程返回后：
     - 若 `execErr != nil` 或 `exitCode != 0`：不读 `ipcCh`（由 `defer ipcCh.Close()` 直接销毁），按既有脱敏错误逻辑返回；
     - 若 `exitCode == 0`：调用 `ipcBytes, usedIPC, ipcReadErr := ipcCh.ReadResult()`：
       - 若 `ipcReadErr != nil`：立即返回 `failureResult(redactSecrets(fmt.Sprintf("%s_tool %s invalid out-of-band result: %v", binding.Spec.Kind, binding.EffectiveName(), ipcReadErr), secrets)), nil`（Fail-Closed！）；
       - 若 `usedIPC` 为真：以 `string(ipcBytes)` 作为唯一响应源（对 `go` 调 `parseStrictGoToolResponse(string(ipcBytes))`，对 `external` 调 `parseSingleJSONValue(string(ipcBytes))`），**哪怕解析失败也绝不回退 `stdout`**；
       - 若 `usedIPC` 为假：若 `stdoutTruncated` 为真则立即 Fail-Closed 报 `"stdout exceeds maximum captured size without SOFA_TOOL_RESULT_PATH"`；否则走存量 `stdout` 解析。

### 3.5 `action "tool"` / `trap "probe"` 与 `WorkerRunner` 全链路接线

1. **`internal/action/runtime/tool_handler.go` & `internal/worker/daemon/daemon.go`**：
   - 在 `toolActionHandler.Execute`（或物化 `req.EnvVars` 校验处）扫描 `req.EnvRefs` / `envVars` 的键名：凡 `toolruntime.IsReservedToolEnvKey(k)` 为真，立即返回 `Permanent(fmt.Errorf("action %s: env_refs key %q is reserved by sofa tool runtime", addr, k))`；
   - `ContainerRunRequest`（`tool_handler.go:108`）新增字段 `ToolIPCDir string`；`OneShotContainerRunner.RunOnce`（`daemon.go:2967`）将 `ToolIPCDir: req.ToolIPCDir` 赋给 `sandboxruntime.SessionMountLayout`，并将 `defaultActionContainerExec`（`daemon.go:3009`）中的 `stdoutBuf`/`stderrBuf` 替换为 `4 MiB` 上限有界缓冲；
   - 在 `invokeOnHost` 与 `invokeInContainer` 中：使用 `ipcDir, err := os.MkdirTemp("", "sofa-action-tool-ipc-*")`（显式 `os.Chmod(ipcDir, 0o700)` + `defer os.RemoveAll(ipcDir)`，**严格位于 `req.WorkDir` 之外**！）创建单次尝试的 IPC 目录，传入 `ExecutorOptions{..., HostToolIPCDir: ipcDir}`；
   - **关键修复**：修改 `hostExec(envVars)`（第 426 行）与 `containerExec(sandbox, hostWorkspaceDir, toolsDir, ipcDir, envVars)`（第 455 行）的闭包实现——从 `toolruntime.Executor` 传入的第 4 个参数 `execEnv map[string]string` 中**仅提取 `execEnv[toolruntime.ToolResultPathEnv]`**（若非空）合并到 `toolActionCloneEnv(envVars)` 副本上（同时把 `ToolIPCDir: ipcDir` 填入 `ContainerRunRequest`），既保持 `action "tool"` 严格拒绝未声明宿主环境变量的隔离契约，又将 `SOFA_TOOL_RESULT_PATH` 准确送达工具进程！
   - 由于 `trap "probe"` 的 `ProbeRunner` 直接复用 `action "tool"` 处理器，`trap "probe"` 自动获得完整的带外结果信道与安全围栏。
2. **`internal/worker/runner/{node_container,worker_runner}.go`**：
   - 在 `WorkerRunner.Run`（`worker_runner.go:293` 旁）新增：
     - `workToolIPCDir := filepath.Join(execRoot, "tool-ipc", sandboxruntime.NodeWorkRole)`
     - `qcToolIPCDir := filepath.Join(execRoot, "tool-ipc", sandboxruntime.NodeQCRole)`
     将两者加入 `execRootDirs`（自动以 `0700` 创建）；
   - `nodeContainerStartParams`（`node_container.go:48`）新增 `WorkToolIPCDir` 与 `QCToolIPCDir` 并透传给 `sandboxruntime.NodeContainerSpec`；
   - `workLayout` 与 `qcLayout`（单会话容器回退布局）分别填入 `ToolIPCDir: workToolIPCDir` 与 `ToolIPCDir: qcToolIPCDir`；
   - 当 `nodeContainer != nil` 时，`workContainerToolIPCDir = dirJoin(sandboxruntime.ContainerToolIPCDir, sandboxruntime.NodeWorkRole)`，`qcContainerToolIPCDir = dirJoin(sandboxruntime.ContainerToolIPCDir, sandboxruntime.NodeQCRole)`（否则为空，默认 `/.sofa/tool-ipc`）；
   - 在 `runWorkAttempt` 与 `runQCRound` 启动前分别调用 `_ = toolruntime.ScrubToolIPCDir(...)` 清空本角色目录残留，并将 `HostToolIPCDir` 与 `ContainerToolIPCDir` 传入 `toolruntime.NewExecutor`。

---

## 4. 必测用例矩阵与验收命令

### 4.1 Tier 1 必测功能与安全对抗用例

1. **`go_tool` 标准流杂音免疫**：真实编译一个在 `Invoke` 内向 `os.Stdout` 打印 ANSI 进度条与多行非 JSON 文本的 `go_tool`，分别测试 `Accepted: true` 与 `Accepted: false`（携带 `Issues`），断言 100% 提取成功且目录零 `.tmp` 残留；测试未注入 `SOFA_TOOL_RESULT_PATH` 时回退 `os.Stdout`。
2. **`external_tool` 双模与 Fail-Closed 边界**：
   - 写 `$SOFA_TOOL_RESULT_PATH` + `stdout` 狂打进度条 → 成功提取；
   - 不碰 `$SOFA_TOOL_RESULT_PATH` + `stdout` 打纯净 JSON → 存量回退成功；
   - `touch "$SOFA_TOOL_RESULT_PATH"`（0 字节）或写坏 JSON + `stdout` 打合法 JSON → **必须 Fail-Closed 失败**（严禁走私 `stdout`）；
   - 在 `call-<hex>` 目录遗留 `.result-leak.tmp` 且未写 `result.json` + `stdout` 打合法 JSON → **必须 Fail-Closed 失败**；
   - 写合法 `$SOFA_TOOL_RESULT_PATH` 但 `exit 2` → **必须判定失败并销毁结果文件**。
3. **八重安全围栏对抗测试**：
   - `result.json` 为指向宿主机外部秘密文件的符号链接（及目录内相对符号链接）→ 拒绝、错误文案不含秘密内容且不含宿主机 `hostRootDir` 路径；
   - `call-<hex>` 目录被删除并替换为普通文件或符号链接 → 拒绝；
   - `result.json` 为子目录及（Unix 下）`syscall.Mkfifo` 命名管道 → `<100ms` 非阻塞立即拒绝；
   - `result.json` 超过 `MaxResultBytes`（如单测设 `1024` 字节写 `1025` 字节，以及默认 `4 MiB` 常量断言）→ `LimitReader` 截停拒绝；
   - `ToolBinding.Env`、`ToolBinding.EnvRefs`、`action "tool"` `env_refs` 含 `SOFA_TOOL_RESULT_PATH` 或小写 `sofa_tool_custom` → 启动前立即拒绝；`SanitizeHostBaseEnv` 剥离父进程 `sofa_tool_*`；
   - `go_tool` 与 `external_tool` 携带 `EnvRefs` 密钥时触发 IPC 报错 → 错误文本中密钥字面量 100% 被替换为 `[REDACTED]`；
   - `NodeContainerLayout` 下 `work` 与 `qc` 的 `/.sofa/tool-ipc/{work,qc}` 绑定不同宿主机目录且位于 `/workspace/.git:ro` 之前；`action "tool"` 的 `ToolIPCDir` 位于 `req.WorkDir` 之外。

### 4.2 必测验收命令清单

```powershell
# 1. 格式与静态检查（含 Linux 交叉编译条件文件校验）
gofmt -s -w .
go vet ./...
$env:GOOS='linux'; $env:GOARCH='amd64'; go vet ./internal/tool/runtime/... ./internal/sandbox/runtime/...; Remove-Item Env:\GOOS,Env:\GOARCH

# 2. 目标包与全仓 Tier 1 单元测试
go test ./internal/sandbox/runtime/... ./internal/tool/runtime/... ./internal/action/runtime/... ./internal/trap/runtime/... ./internal/worker/runner/... ./internal/worker/daemon/... -count=1 -v
go test ./... -count=1

# 3. Tier 2 真实 Podman 容器联调（验证容器内杂音工具执行、符号链接逃逸阻断与 /workspace 零脏文件）
go test -tags=integration ./internal/tool/runtime/... ./internal/action/runtime/... -run "Test.*(OutOfBand|NoisyStdout|ToolResultIPC)" -count=1 -v
```
