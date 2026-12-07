# 分片 133：自定义工具带外结果信道（`SOFA_TOOL_RESULT_PATH`）、`os.Root` 纵深安全围栏与全拓扑挂载打通

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [tool-out-of-band-ipc-and-stream-separation-design.md](./tool-out-of-band-ipc-and-stream-separation-design.md) §1–§3。
> **前置依赖**：无（与 Track A `122`–`129`、Track B `130`–`132` 完全正交，零 `internal/actor/*` 控制面改动）。

---

## 1. 目标与严格边界

本分片完成 `go_tool` 与 `external_tool` **结构化控制返回值与标准流（`stdout`/`stderr`）的物理分离**，并在跨信任域边界补齐八重安全围栏与跨运行时（非 root 镜像 / Linux Rootless Podman / Windows Host）权限兼容：

1. **沙箱挂载层、宿主机环境净化与 `4 MiB + 1` 有界捕获（`internal/sandbox/runtime`）**：
   - 新增常量 `ContainerToolIPCDir = "/.sofa/tool-ipc"` 与 `DefaultMaxCapturedStdioBytes = 4 << 20`；
   - `SessionMountLayout` 新增 `ToolIPCDir`（非空时挂载 `/.sofa/tool-ipc:rw`，不受 `ReadOnlyWorkspace` 影响）；
   - `NodeContainerSpec` 新增角色物理分卷 `WorkToolIPCDir`（`/.sofa/tool-ipc/work:rw`）与 `QCToolIPCDir`（`/.sofa/tool-ipc/qc:rw`），确保共享节点容器内 `work` 与 `qc` 物理隔离且 `/workspace/.git:ro` 始终保持在挂载列表最末尾；
   - `SanitizeHostBaseEnv` 大小写不敏感剥离一切继承自宿主机父进程的 `SOFA_TOOL_*` 变量；
   - 将 `PodmanEngine`（`execCommandRunner`）、`HostEngine.Exec` 与 `OneShotContainerRunner` 中的无界 `bytes.Buffer` 替换为上限 **`DefaultMaxCapturedStdioBytes + 1`（`4 MiB + 1` 字节）** 的 `cappedBuffer`，并统一补齐 `cmd.WaitDelay = 2 * time.Second`——**零修改 `ContainerExecFunc` / `ToolExecFactory` / `ContainerRunResult` 签名**，即可凭 `len(stdout) > DefaultMaxCapturedStdioBytes` 精确判定标准流截断。
2. **`os.OpenRoot` 内核囚禁与兼容 Rootless / 非 root 镜像的分层权限模型（`internal/tool/runtime/ipc*.go`）**：
   - 宿主机多租户隔离由未挂载的外层 `0700` 父目录（以及**仅限 `HostMode` 的** Windows 当前用户 `PROTECTED_DACL`）承担；
   - 容器可见挂载根显式 `Chmod(0o711)`（防枚举 + 允许非 root 穿越），容器模式下 `call-<32-hex>` 在 `Mkdir` 后**显式 `Chmod(0o777)`** 抵消 Unix `umask 0022`（`HostMode` 保持 `0700`）；
   - 宿主机读取全程走 Go 1.27 `os.OpenRoot` + Unix `O_RDONLY | O_NOFOLLOW | O_NONBLOCK` + 双重 `Stat` 常规文件核验 + Unix `uint64(st.Nlink) != 1` 防硬链接别名 + `Readdirnames` 错误严检（防 `chmod 0100` 绕过）+ `4 MiB` `io.LimitReader` + `defer Close()` 零残留销毁；
   - `ScrubToolIPCDir` 在删除前对非符号链接子目录递归 `Chmod(0o700)` 恢复权限（防共享容器 `work` 轮次 `chmod 0000` 跨轮次 DoS），完成后恢复挂载根权限，调用方 **Fail-Closed 校验返回错误**。
3. **`go_tool` 原子落盘（`0644`）与 `external_tool` Fail-Closed 双模提取（`internal/tool/runtime/{compiler,executor}.go`）**：
   - `GenerateGoToolWrapper` 优先向 `SOFA_TOOL_RESULT_PATH` 执行同目录临时文件 **`Chmod(0o644)`** + `os.Rename` 原子写入（兼容 Linux Rootless Podman 非 root 容器 subuid 写盘、宿主机非特权进程读盘；未设置时回退 `os.Stdout`）；
   - `Executor.Invoke` 拦截用户 `Env`/`EnvRefs` 中的 `(?i)^SOFA_TOOL_*`，确保容器态 `go_tool` 初始化非 `nil` `env` Map（防 Panic），采用**先 `redactSecrets`（保留存量 `"[REDACTED]"` 契约）再叠 `Redactor.Scrub`（补编码态/PEM/节点级 `sensitive` 变量）**双层脱敏，且全链路报错（含 `openPerCallResultChannel`）严禁泄露宿主机 `hostRootDir` 路径。
4. **全执行拓扑打通与 `trap "probe"` 分类器对齐（`WorkerRunner`、`action "tool"`、`trap "probe"`、`OneShotContainerRunner`）**：
   - `WorkerRunner` 为 `work` 与 `qc` 在 `<execRoot>/tool-ipc`（`0700`）下分别创建 `work`/`qc` 挂载子目录（容器 `0711` / Host `0700`），轮前执行 `ScrubToolIPCDir`（Fail-Closed）并向 `NewExecutor` 传入 `HostToolIPCDir`、`ContainerToolIPCDir` 与 `Redactor: SecretRedactorFromContext(ctx)`；
   - `action "tool"` 在 `req.WorkDir` 外部创建 `outerDir`（`0700`）+ `filepath.Join(outerDir, "ipc")`（容器 `0711`），保留 `tool_handler.go:40` 既有 `SOFA_*` 对 `req.EnvVars` 的拦截（**严禁触碰 `req.EnvRefs`**），并在 `hostExec`/`containerExec` 中合并转发 `SOFA_TOOL_RESULT_PATH`；
   - `internal/trap/runtime/probe_handler.go` 同步补齐 `probeToolOutputViolationMarkers`（`"invalid out-of-band result: "` 与 `"stdout exceeds maximum captured size"`），并同步更新 `probe_handler_test.go`、`tool_handler_test.go` 与 `action_integration_test.go`。

- **本分片禁止事项**：**严禁**在本分片混入实时流式 `EventToolShellOutput` 推送（属于分片 `134`）；**严禁**触碰 `internal/actor/*`、`internal/config/*`、`internal/planner/*` 或 `web/*`。

---

## 2. 精确修改与新增文件清单

| 操作 | 相对路径 | 职责说明 |
| :---: | :--- | :--- |
| Modify | `internal/sandbox/runtime/spec.go` | 新增 `ContainerToolIPCDir`、`DefaultMaxCapturedStdioBytes`、`SessionMountLayout.ToolIPCDir`、`NodeContainerSpec.{WorkToolIPCDir,QCToolIPCDir}` 与 `BuildRunArgs` 挂载渲染 |
| Create | `internal/sandbox/runtime/capped_buffer.go` | 导出 `NewCappedBuffer(limit int)`（上限 `DefaultMaxCapturedStdioBytes + 1`；`Write` 恒返 `len(p), nil` 永不触发子进程 `SIGPIPE`） |
| Modify | `internal/sandbox/runtime/podman.go` | `execCommandRunner.Run` 改用 `NewCappedBuffer(DefaultMaxCapturedStdioBytes + 1)` + `cmd.WaitDelay = 2 * time.Second`；`nodeContainerRoleMounts` 按非空条件追加 `/.sofa/tool-ipc/{work,qc}:rw` |
| Modify | `internal/sandbox/runtime/host.go` | `shouldStripHostEnvKey` 追加 `strings.HasPrefix(upper, "SOFA_TOOL_")`；`HostEngine.Exec` 改用 `NewCappedBuffer(DefaultMaxCapturedStdioBytes + 1)` |
| Modify | `internal/sandbox/runtime/podman_test.go`、`host_test.go` | 单测 `ToolIPCDir` / `WorkToolIPCDir` / `QCToolIPCDir` 挂载顺序（始终位于 `/workspace/.git:ro` 之前）、`SOFA_TOOL_*` 大小写剥离与 `4 MiB + 1` `cappedBuffer` 截断防 OOM |
| Create | `internal/tool/runtime/ipc.go` | `ToolResultPathEnv`、`ReservedToolEnvPrefix`、`DefaultMaxToolResultBytes`、`IsReservedToolEnvKey`、`ScrubToolIPCDir`（递归 `Chmod(0o700)` 恢复后清理）与 `perCallResultChannel`（`os.OpenRoot`、`128-bit` `call-<32-hex>`、显式 `Chmod`、`Readdirnames` 严检、`4 MiB` `LimitReader`、`Close`） |
| Create | `internal/tool/runtime/ipc_unix.go` | `//go:build !windows`：`openRegularNoFollow`（`os.O_RDONLY \| syscall.O_NOFOLLOW \| syscall.O_NONBLOCK`）、`checkRegularSingleLink`（`uint64(st.Nlink) != 1`）、`restrictHostIPCRoot`（`os.Chmod(dir, 0o700)`） |
| Create | `internal/tool/runtime/ipc_windows.go` | `//go:build windows`：`openRegularNoFollow`（`os.O_RDONLY`）、`checkRegularSingleLink`（空操作）、`restrictHostIPCRoot`（**仅限 `HostMode`** 调用当前用户 `D:P(A;;FA;;;<CurrentUserSID>)` `PROTECTED_DACL`，与 `daemon/permissions_windows.go` 一致） |
| Create | `internal/tool/runtime/ipc_test.go`、`ipc_unix_test.go` | 单测随机目录唯一性、即时清理、显式 `0711`/`0777` 权限（不受 `umask` 掩码）、符号链接拒绝、目录篡改与 `chmod 0100` 拒绝、Unix `syscall.Mkfifo` 非阻塞拒绝、Unix 硬链接（`Nlink > 1`）拒绝、`ScrubToolIPCDir` 清理 `chmod 0000` 子树、残留 `.tmp` 拒绝、`4 MiB` 超限拒绝与全路径零宿主机路径暴露 |
| Modify | `internal/tool/runtime/compiler.go` | `GenerateGoToolWrapper` 实现 `SOFA_TOOL_RESULT_PATH` 同目录 `CreateTemp` + **`Chmod(0o644)`** + `Rename` 原子落盘与未设置时 `Stdout` 回退 |
| Create | `internal/tool/runtime/compiler_test.go` | 编译真实 `go_tool` 二进制校验带 ANSI/多行 `fmt.Println` 杂音下的原子落盘、`0644` 权限（Unix）、零 `.tmp` 残留及无环境变量时的 `Stdout` 回退 |
| Modify | `internal/tool/runtime/executor.go` | `ExecutorOptions` 新增 `HostToolIPCDir`、`ContainerToolIPCDir`、`MaxResultBytes`、`Redactor *redact.Redactor`；拦截 `(?i)^SOFA_TOOL_*`；初始化容器 `go_tool` 非 `nil` `env` Map；双层脱敏（`redactSecrets` → `Redactor.Scrub`）；`len(stdout) > DefaultMaxCapturedStdioBytes` 截断拦截与 Fail-Closed 双模读取 |
| Modify | `internal/tool/runtime/executor_test.go`、`host_mode_test.go` | 全矩阵功能与对抗安全单测（`go_tool` 接受/拒绝杂音免疫、`external_tool` 双模、`0` 字节/尾随垃圾/非零退出码/符号链接/超限文件/`SOFA_TOOL_*` 劫持/双层脱敏/工作区零污染） |
| Modify | `internal/action/runtime/tool_handler.go`、`tool_handler_test.go` | `ContainerRunRequest.ToolIPCDir`；在 `req.WorkDir` 外部创建 `outerDir`（`0700`）+ `ipc` 子目录（容器 `0711` / Host `0700` + Windows `PROTECTED_DACL`）并在 `hostExec`/`containerExec` 仅合并转发 `SOFA_TOOL_RESULT_PATH`；同步更新 `tool_handler_test.go:480,504,898` 精确 `env` 断言（验证存在合法 `SOFA_TOOL_RESULT_PATH` 且剥离后其余用户 `env` 完全一致） |
| Modify | `internal/trap/runtime/probe_handler.go`、`probe_handler_test.go` | `probeToolOutputViolationMarkers` 追加 `"invalid out-of-band result: "` 与 `"stdout exceeds maximum captured size"`；同步更新 `probe_handler_test.go:1449` 断言并补测探针带外畸形输出归类为 `ErrProbeOutput` |
| Modify | `internal/worker/daemon/daemon.go`、`daemon_test.go` | `OneShotContainerRunner.RunOnce` 透传 `ToolIPCDir: req.ToolIPCDir` 至 `SessionMountLayout`，并将 `defaultActionContainerExec` 升级为 `sandboxruntime.NewCappedBuffer(DefaultMaxCapturedStdioBytes + 1)` |
| Modify | `internal/worker/runner/node_container.go`、`worker_runner.go`、`node_container_test.go` | 创建 `<execRoot>/tool-ipc`（`0700`）及 `{work,qc}` 子目录（容器 `0711` / Host `0700`），挂载至共享节点容器与单会话 `MountLayout`，每轮执行前调用 `toolruntime.ScrubToolIPCDir`（Fail-Closed 校验错误），并向 Work/QC `NewExecutor` 传入 `HostToolIPCDir`、`ContainerToolIPCDir` 与 `Redactor: SecretRedactorFromContext(ctx)` |
| Modify | `internal/tool/runtime/executor_integration_test.go`、`internal/action/runtime/action_integration_test.go` | `//go:build integration`：`action_integration_test.go:236` 补齐 `ToolIPCDir: req.ToolIPCDir`；新增真实 Podman 容器下含 `stdout` 杂音的 `go_tool`/`external_tool`、非 root 镜像兼容、容器内符号链接逃逸阻断与 `/workspace` Git 工作树零脏文件验证 |

---

## 3. 保姆级实现细则

### 3.1 `internal/sandbox/runtime` 有界捕获（`4 MiB + 1`）与角色分卷挂载

1. **`cappedBuffer`（`internal/sandbox/runtime/capped_buffer.go`）**：
   - `const DefaultMaxCapturedStdioBytes = 4 << 20`（定义在 `spec.go`）；
   - `NewCappedBuffer(limit int) *CappedBuffer`：所有执行器传入 `DefaultMaxCapturedStdioBytes + 1`（`4,194,305` 字节）；
   - `Write(p []byte) (int, error)`：**必须恒返 `len(p), nil`**（丢弃超出配额的字节而不报错，绝不向子进程发 `SIGPIPE` 干扰带外结果落盘）；
   - `execCommandRunner.Run`（`podman.go:44`）补齐 `cmd.WaitDelay = 2 * time.Second` 并使用 `NewCappedBuffer(DefaultMaxCapturedStdioBytes + 1)`；`HostEngine.Exec`（`host.go:216`）与 `defaultActionContainerExec`（`daemon.go:3018`）同步替换。
2. **`SessionMountLayout` 与 `NodeContainerSpec` 挂载顺序（`spec.go` & `podman.go`）**：
   - `spec.go:502` 的 `systemMounts` 在 `{layout.ToolsDir, "/.sofa/tools", true}` 后紧接追加 `{layout.ToolIPCDir, ContainerToolIPCDir, false}`（**不受 `ReadOnlyWorkspace` / `ReadOnlyArtifacts` 影响**）；
   - `podman.go:1182` 的 `nodeContainerRoleMounts` 仅当 `strings.TrimSpace(spec.WorkToolIPCDir) != ""` / `strings.TrimSpace(spec.QCToolIPCDir) != ""` 时分别追加 `/.sofa/tool-ipc/work:rw` 与 `/.sofa/tool-ipc/qc:rw`（均在 `/workspace/.git:ro` 之前）。
3. **`SanitizeHostBaseEnv`（`host.go:52`）**：`shouldStripHostEnvKey` 追加 `|| strings.HasPrefix(upper, "SOFA_TOOL_")`。

### 3.2 `internal/tool/runtime/ipc*.go` 内核囚禁与跨运行时权限实现

1. **权限常量与轮前递归清扫**：
   - `const ContainerToolIPCMountPerm fs.FileMode = 0o711`
   - `const HostToolIPCRootPerm fs.FileMode = 0o700`
   - `func ScrubToolIPCDir(hostDir string, hostMode bool) error`：
     - `strings.TrimSpace(hostDir) == ""` 时返回 `nil`；
     - 目标根权限：`targetPerm := ContainerToolIPCMountPerm`（若 `hostMode` 则为 `HostToolIPCRootPerm`）；
     - 若目录不存在则 `os.MkdirAll(hostDir, 0o700)`；若已存在先 `os.Chmod(hostDir, 0o700)`（确保能打开被 `chmod 0000` 破坏的根）；
     - 打开 `root, err := os.OpenRoot(hostDir)`（`defer root.Close()`），遍历顶层目录项，对每个条目先调用内部辅助函数 `restoreDirPermsInRoot(root, name)`（仅对 `Lstat` 确认非符号链接的目录递归 `Chmod(0o700)`，绝不跟随符号链接），随后执行 `root.RemoveAll(name)`；
     - 清理完毕后显式执行 `os.Chmod(hostDir, targetPerm)`（若 `hostMode` 再调用 `restrictHostIPCRoot(hostDir)` 施加 Windows `PROTECTED_DACL`；容器模式**严禁**调用 `restrictHostIPCRoot`！）；
     - 若任一步骤出错，返回不含 `hostDir` 绝对路径的错误，调用方（`WorkerRunner`）**必须 Fail-Closed 中止本轮**，严禁 `_ = ScrubToolIPCDir(...)` 忽略错误。
2. **`openPerCallResultChannel(hostToolIPCDir, containerToolIPCDir string, hostMode bool, maxResultBytes int64) (*perCallResultChannel, error)`**：
   - **所有错误路径一律返回固定逻辑文案**（严禁包装携带 `hostRoot` 的 `*os.PathError`！）；
   - 当 `strings.TrimSpace(hostToolIPCDir) == ""`：
     - `!hostMode` → 返回 `(nil, nil)`；
     - `hostMode` → `os.MkdirTemp("", "sofa-tool-ipc-*")` + `restrictHostIPCRoot(tmpRoot)`，置 `ownsHostRoot = true`；
   - 当 `hostToolIPCDir != ""`：确保 `os.MkdirAll(hostRoot, 0o700)`，并按模式显式 `os.Chmod(hostRoot, 0o711)`（容器）或 `restrictHostIPCRoot(hostRoot)`（`HostMode`）；
   - `crypto/rand.Read(token[:16])` 生成 `callDirName := "call-" + hex.EncodeToString(token[:])`；
   - 打开 `root, err := os.OpenRoot(hostRoot)` → `root.Mkdir(callDirName, 0o700)` → 若 `!hostMode`，**立即显式调用 `root.Chmod(callDirName, 0o777)`**（抵消 Unix `umask 0022`，确保非 root 容器 `UID 1000` 可在目录内 `CreateTemp` 与 `Rename`！）。
3. **`(c *perCallResultChannel) ReadResult() (data []byte, usedChannel bool, err error)` 严格顺序**：
   - 若 `c == nil || c.root == nil`：返回 `(nil, false, nil)`；
   - 第一步：`dirInfo, err := c.root.Lstat(c.callDirName)` → 出错或符号链接或非目录即返回 `(nil, true, errors.New("SOFA_TOOL_RESULT_PATH parent directory is missing or tampered with"))`；
   - 第二步：`callRoot, err := c.root.OpenRoot(c.callDirName)`（`defer callRoot.Close()`）；
   - 第三步：`info, err := callRoot.Lstat("result.json")`：
     - 若 `errors.Is(err, fs.ErrNotExist)`：
       ```go
       dirFile, derr := callRoot.Open(".")
       if derr != nil {
           return nil, true, errors.New("SOFA_TOOL_RESULT_PATH parent directory is not readable")
       }
       names, rerr := dirFile.Readdirnames(2)
       _ = dirFile.Close()
       if rerr != nil && !errors.Is(rerr, io.EOF) {
           return nil, true, errors.New("inspect SOFA_TOOL_RESULT_PATH parent directory failed")
       }
       if len(names) > 0 {
           return nil, true, errors.New("SOFA_TOOL_RESULT_PATH directory contains incomplete or unexpected artifacts")
       }
       return nil, false, nil
       ```
       （彻底堵死 `chmod 0100` 绕过与 `.tmp` 半成品残留！）
     - 若 `err != nil`：返回 `(nil, true, errors.New("inspect SOFA_TOOL_RESULT_PATH failed"))`；
     - 若 `info.Mode()&os.ModeSymlink != 0`：返回 `(nil, true, errors.New("SOFA_TOOL_RESULT_PATH must not be a symbolic link"))`；
     - 若 `!info.Mode().IsRegular()`：返回 `(nil, true, errors.New("SOFA_TOOL_RESULT_PATH must be a regular file"))`；
     - 若 `info.Size() > c.maxBytes`：返回 `(nil, true, fmt.Errorf("SOFA_TOOL_RESULT_PATH exceeds maximum size of %d bytes", c.maxBytes))`；
   - 第四步：`f, err := openRegularNoFollow(callRoot, "result.json")`（Unix：`os.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK`；Windows：`os.O_RDONLY`），`defer f.Close()`；
   - 第五步：`openedInfo, err := f.Stat()` → 校验非符号链接、常规文件、`openedInfo.Size() <= c.maxBytes`，并在 Unix 平台调用 `checkRegularSingleLink(openedInfo)` 校验 **`uint64(st.Nlink) != 1`**（拒绝硬链接别名与并发 `unlink`）；
   - 第六步：`buf, err := io.ReadAll(io.LimitReader(f, c.maxBytes+1))` → 超 `c.maxBytes` 报超限，否则返回 `(buf, true, nil)`。
4. **`(c *perCallResultChannel) Close()`**：安全处理 `c == nil`；先 `restoreDirPermsInRoot(c.root, c.callDirName)` 再 `c.root.RemoveAll(c.callDirName)`、`c.root.Close()`，若 `c.ownsHostRoot` 则 `os.RemoveAll(c.hostRootDir)`。

### 3.3 `GenerateGoToolWrapper` 原子写升级（`internal/tool/runtime/compiler.go`）

在生成代码 `import` 块补充 `_sofafilepath "path/filepath"`，将第 208–211 行替换为：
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
		// 0644 受外层 0700 宿主机父目录保护，并确保 Linux Rootless Podman 下非 root 容器 subuid 写出的文件可被宿主机非特权 sofa-worker 正常读取。
		if _chmodErr := _tmpFile.Chmod(0o644); _chmodErr != nil {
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

### 3.4 `toolruntime.Executor` 环境锁死、双层脱敏与 `4 MiB + 1` 截断检测（`internal/tool/runtime/executor.go`）

1. **保留键校验与 `secrets` 全覆盖**：
   - `materializeExternalToolEnv(staticEnv, envRefs, lookupEnv)` 开头遍历 `staticEnv` 与 `envRefs` 键名：凡 `IsReservedToolEnvKey(k)` 为真，立返 `fmt.Errorf("tool environment key %q is reserved by sofa runtime", k)`；
   - 无论 `e.hostMode` 真假、无论 `go` 还是 `external`，只要 `len(binding.Env) > 0 || len(binding.EnvRefs) > 0` 一律先执行 `materializeExternalToolEnv` 校验保留键并提取 `secrets`；
   - 新增辅助函数 `e.scrubErrorText(text string, secrets []string) string`：先调用 `redactSecrets(text, secrets)`（保留存量 `"[REDACTED]"` 与 3 字节短值契约），再经 `e.redactor.Scrub(...)`（及针对 `secrets` 派生的 `redact.New(secrets).Scrub(...)`）清除编码态、多行 PEM 与节点级 `sensitive` 变量！
2. **容器态 `go_tool` 非 `nil` Map 防 Panic**：
   - 在 `case "go":` 中，当 `ipcCh != nil` 时，若 `env == nil` 必须先 `env = make(map[string]string, 1)`（若 `e.hostMode` 则克隆 `hostToolEnvMap`）再写入 `env[ToolResultPathEnv] = ipcCh.targetEnvPath`；`case "external":` 同理。
3. **双模提取与精确 `probe` 错误前缀**：
   - `exitCode != 0` / `execErr != nil`：直接丢弃 `ipcCh`，返回脱敏错误；
   - `exitCode == 0`：调用 `ipcBytes, usedIPC, ipcReadErr := ipcCh.ReadResult()`：
     - `ipcReadErr != nil`：返回 `failureResult(e.scrubErrorText(fmt.Sprintf("%s_tool %s invalid out-of-band result: %v", binding.Spec.Kind, binding.EffectiveName(), ipcReadErr), secrets)), nil`；
     - `usedIPC == true`：以 `string(ipcBytes)` 走 `parseStrictGoToolResponse` / `parseSingleJSONValue`（失败亦绝不回退 `stdout`）；
     - `usedIPC == false`：若 `len(stdout) > sandboxruntime.DefaultMaxCapturedStdioBytes`，返回 `failureResult(e.scrubErrorText(fmt.Sprintf("%s_tool %s stdout exceeds maximum captured size of %d bytes without SOFA_TOOL_RESULT_PATH", binding.Spec.Kind, binding.EffectiveName(), sandboxruntime.DefaultMaxCapturedStdioBytes), secrets)), nil`；否则走存量 `stdout` 解析。

### 3.5 `action "tool"`、`trap "probe"` 与 `WorkerRunner` 全链路接线

1. **`internal/action/runtime/tool_handler.go`**：
   - **不修改既有 `req.EnvVars` 保留前缀检查**（`tool_handler.go:40` 的 `toolActionReservedEnvPrefixes` 已包含 `"SOFA_"`，天然覆盖 `SOFA_TOOL_*`），且**严禁扫描或解析 `req.EnvRefs`**（守护 `tool_handler_test.go:883` 契约）；
   - `ContainerRunRequest`（`tool_handler.go:108`）新增 `ToolIPCDir string`；
   - 在 `invokeOnHost` 与 `invokeInContainer` 中，在 `req.WorkDir` **之外**创建外层 `0700` 临时目录 `outerDir, err := os.MkdirTemp("", "sofa-action-tool-ipc-*")`（`defer os.RemoveAll(outerDir)`），内层 `ipcDir := filepath.Join(outerDir, "ipc")`：
     - `invokeOnHost`：创建 `ipcDir`（`0700` + Windows `PROTECTED_DACL`）；
     - `invokeInContainer`：创建 `ipcDir` 并显式 `os.Chmod(ipcDir, 0o711)`（**不施加 Windows `PROTECTED_DACL`**）；
   - 修改 `hostExec(envVars)`（第 426 行）与 `containerExec(sandbox, hostWorkspaceDir, toolsDir, ipcDir, envVars)`（第 455 行）：克隆 `envVars` 后，仅当 `execEnv[toolruntime.ToolResultPathEnv] != ""` 时合入该唯一键，并将 `ToolIPCDir: ipcDir` 传入 `ContainerRunRequest`。
2. **`internal/trap/runtime/probe_handler.go`**：
   - 在 `probeToolOutputViolationMarkers`（第 416–421 行）追加 `"invalid out-of-band result: "` 与 `"stdout exceeds maximum captured size"`。
3. **`internal/worker/runner/{node_container,worker_runner}.go`**：
   - 在 `<execRoot>/tool-ipc`（`0700`）下创建 `workToolIPCDir` 与 `qcToolIPCDir`，加入 `execRootDirs` 并在非 Host 模式下显式 `os.Chmod(..., 0o711)`；
   - 接入 `NodeContainerSpec.{WorkToolIPCDir,QCToolIPCDir}` 与单会话 `MountLayout.ToolIPCDir`；
   - 在 `runWorkAttempt` 与 `runQCRound` 启动前调用 `if err := toolruntime.ScrubToolIPCDir(ipcDir, isHost); err != nil { return ..., err }`（Fail-Closed！），并向 `toolruntime.NewExecutor` 传入 `HostToolIPCDir`、`ContainerToolIPCDir` 与 `Redactor: SecretRedactorFromContext(ctx)`。
4. **`internal/action/runtime/action_integration_test.go:236`**：在 `toolActionIntegrationRunner.RunOnce` 构造的 `SessionMountLayout` 中补齐 `ToolIPCDir: req.ToolIPCDir`。

---

## 4. 必测用例矩阵与验收命令

### 4.1 Tier 1 必测功能与安全对抗用例

1. **`go_tool` 标准流杂音免疫**：真实编译含 ANSI 进度条与多行 `fmt.Println` 杂音的 `go_tool`，测试 `Accepted: true`/`false` 提取成功、`0644` 权限（Unix）、零 `.tmp` 残留及未设 `SOFA_TOOL_RESULT_PATH` 时的 `Stdout` 回退；补充容器态 `go_tool` 初始 `env == nil` 注入不 Panic 回归测试。
2. **`external_tool` 双模与 Fail-Closed 边界**：带外成功忽略 `stdout` 杂音、未碰目录回退 `stdout`、`0` 字节/坏 JSON/残留 `.tmp` 拒绝、`chmod 0100` 拒绝（绝不回退 `stdout`）、`> 4 MiB` 回退 `stdout` 被 `4 MiB + 1` `cappedBuffer` 精准截断报错、非零退出码丢弃结果文件。
3. **八重安全围栏与跨运行时权限对抗测试**：
   - 符号链接、目录篡改、Unix `syscall.Mkfifo`（`<100ms` 非阻塞）、Unix 同卷硬链接（`uint64(Nlink) != 1`）、`> 4 MiB` `LimitReader`、全路径错误零宿主机 `hostRootDir` 泄露；
   - `ScrubToolIPCDir` 清理被 `chmod 0000` 破坏的非空子树并恢复根为 `0711`/`0700`；`call-<32-hex>` 在 `umask 0022` 下仍保持 `0777`（容器模式）；
   - `SOFA_TOOL_*` 大小写拦截（`ToolBinding.Env`/`EnvRefs`、`SanitizeHostBaseEnv`）；
   - 双层脱敏验证：既有 `"[REDACTED]"`（含 `probe_handler_test.go` `QC-010` `secretValue="mismatch"`）100% 绿灯，且 Base64/URL/PEM 与节点级 `Redactor` 敏感变量同步被脱敏；
   - `probe_handler_test.go:1449` 与 `tool_handler_test.go:480,504,898` 更新校验 `SOFA_TOOL_RESULT_PATH` 合法注入且零多余环境变量泄露；`trap "probe"` 畸形带外结果精确归类为 `ErrProbeOutput`。

### 4.2 必测验收命令清单

```powershell
# 1. 格式与全平台静态检查（含 linux/amd64、linux/arm64、darwin/arm64 交叉编译校验 uint64(Nlink)）
gofmt -s -w .
go vet ./...
$env:GOOS='linux'; $env:GOARCH='amd64'; go vet ./internal/tool/runtime/... ./internal/sandbox/runtime/...; Remove-Item Env:\GOOS,Env:\GOARCH
$env:GOOS='linux'; $env:GOARCH='arm64'; go vet ./internal/tool/runtime/...; Remove-Item Env:\GOOS,Env:\GOARCH
$env:GOOS='darwin'; $env:GOARCH='arm64'; go vet ./internal/tool/runtime/...; Remove-Item Env:\GOOS,Env:\GOARCH

# 2. 目标包与全仓 Tier 1 单元测试
go test ./internal/sandbox/runtime/... ./internal/tool/runtime/... ./internal/action/runtime/... ./internal/trap/runtime/... ./internal/worker/runner/... ./internal/worker/daemon/... -count=1 -v
go test ./... -count=1

# 3. Tier 2 真实 Podman 容器联调（含 action_integration_test 回归、非 root 镜像兼容与符号链接阻断）
go test -tags=integration ./internal/tool/runtime/... ./internal/action/runtime/... -run "Test.*(OutOfBand|NoisyStdout|ToolResultIPC|ToolAction)" -count=1 -v
```
