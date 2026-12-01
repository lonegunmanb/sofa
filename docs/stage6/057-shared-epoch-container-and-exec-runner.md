# 分片 057：单节点单次 Epoch 共享唯一长驻容器、`exec` 串行驱动与容器 QC 快照防篡改

## 1. 目标与边界

1. 重构容器沙盒下的节点生命周期（`internal/sandbox/runtime`、`internal/harness/runtime`、`internal/worker/runner`）：单个 `worker` 节点在一次 `epoch` 执行期内**仅启动唯一一个长驻主容器**（若启用了 `container_nesting`，同样仅伴随一个共享网络命名空间的隔离 Sidecar），`Work` 轮次、`Gatekeeper` 命令与 `QC` 轮次全部通过 `<runtime> exec` 串行进入该同一容器执行，100% 跨轮次保留容器内工具链编译缓存（`GOCACHE`、`/go/pkg/mod`、Cargo/npm/pip 缓存等）。
2. 支持异构双 Harness 与分阶段目录共挂：启动长驻容器时一次性将 `worker.harness` 与 `qc.harness`、两侧技能目录、两侧 Session Store 及持久化插件握手目录挂载就位。
3. 补齐两道运行时硬防线：(a) 每轮 `exec`（Work / Gatekeeper / QC）结束时自动清理该轮派生的残留后台子进程；(b) 容器模式下的 `Gatekeeper` 与 `QC` 前后复用宿主机侧 SHA-256 快照比对（对齐 `host_qc.go`），杜绝共享容器可写挂载导致 QC 篡改代码。

**前置依赖**：`056`（`qc.sandbox` 已移除，单节点仅有一个 `sandbox`）。

---

## 2. 涉及包与文件清单

- `internal/sandbox/runtime/{spec.go,podman.go,podman_test.go}`
- `internal/harness/runtime/{container_runner.go,exec_runner.go,bridge_test.go}`（新增 `exec_runner.go`）
- `internal/worker/runner/{worker_runner.go,host_qc.go,runner_test.go,runner_integration_test.go}`

---

## 3. 实现细则与防坑约束

1. **长驻节点容器挂载布局与启动/销毁生命周期（`internal/sandbox/runtime`）**：
   - 在 `Engine`（及 `PodmanEngine`）新增 `StartNodeContainer(ctx, NodeContainerSpec) (NodeContainerHandle, error)`、`ReapProcesses(ctx, containerName)` 与 `StopNodeContainer(ctx, containerName)`（`WorkerRunner.RunNode` 通过 `defer` 确保无论成功、暂停或报错退出时 100% 销毁主容器与可选 Sidecar）；
   - 长驻容器以轻量阻塞入口（如 `sh -c "trap 'exit 0' TERM INT; while :; do sleep 3600 & wait $!; done"`）后台常驻（`Detached = true`），一次性挂载：
     - 工作区（按 `writable_paths` 计算的 `/workspace` 与 `.git:ro`）、`/.sofa/bundle:ro`、`/.sofa/imports:ro`、`/.sofa/artifacts:rw`；
     - 双角色隔离挂载：`/.sofa/harness/work:ro` 与 `/.sofa/harness/qc:ro`（相同 Harness 可指向同一宿主插件源目录）、`/.sofa/skills/work:ro` 与 `/.sofa/skills/qc:ro`、`/.sofa/tools/work:ro` 与 `/.sofa/tools/qc:ro`、`/.sofa/session-store/work:rw` 与 `/.sofa/session-store/qc:rw`；
     - **跨轮次 `go-plugin` 通道**：Linux 宿主机挂载 `<execRoot>/plugin-sock` 至 `/.sofa/plugin`；Windows/macOS 宿主机在长驻容器（开启 `container_nesting` 时在 Sidecar）一次性发布 `-p 127.0.0.1::19500` 并查询固定映射的宿主机端口 `HostPluginPort`。
2. **`ExecContainerRunner` 插件启动器与 `Gatekeeper` `exec` 复用（`internal/harness/runtime/exec_runner.go`）**：
   - 新增 `NewExecContainerOpener(ExecRunnerSpec, OpenerOptions)`：不再执行 `podman run`，而是通过 `<runtime> exec -i [-w /workspace] [-e PLUGIN_...]` 在已运行的长驻容器内拉起对应角色入口（`/.sofa/harness/work/...` 或 `/.sofa/harness/qc/...`），复用 `AutoMTLS: true` 握手，Linux 下映射 `/.sofa/plugin/<sock>` ↔ `<execRoot>/plugin-sock/<sock>`，非 Linux 下映射 `127.0.0.1:<HostPluginPort>`；
   - `RunGatekeepers` 支持传入已运行的 `ExistingContainerName`：非空时直接通过 `Engine.Exec` 在该长驻容器内串行执行各 `gatekeeper` 命令，不再每轮新建和销毁独立 Gatekeeper 容器。
3. **轮次间残留子进程清理与容器 QC 快照防篡改（`internal/worker/runner`）**：
   - 每次 `Work` 会话关闭、`Gatekeeper` 结束、`QC` 会话关闭后，立即调用 `ReapProcesses`（在容器内扫描 `/proc/[0-9]*/stat`，向除 PID `1` 及当前清理命令自身外的所有残留进程发送 `SIGKILL`），确保后台测试进程或孤儿进程不会占用 `19500` 端口或偷偷持续改写 `/workspace`；
   - 容器模式下进入 `Gatekeeper` 前与每轮 `QC` 会话前后，直接对宿主机侧挂载源目录（`<workWorkspaceDir>`、`<artifactsDir>`、`<importsDir>`）采集并核对与 `host_qc.go` 完全一致的 SHA-256 + 权限位 + 符号链接基线快照：任何新增/修改/删除文件立即判定 `qc workspace tampered during read-only QC round <n>` 失败（注：`runtime == "host"` 模式保持原有 `qc-workspace-r<n>` 浅克隆双重快照机制不变）。

---

## 4. 必测 TDD Red → Green 用例清单

- **`internal/harness/runtime/bridge_test.go` & `internal/sandbox/runtime/podman_test.go`**：
  - 验证长驻容器双 Harness 挂载参数生成、`ExecContainerRunner` 在 Linux Unix Socket 与 Windows/macOS TCP `19500` 下的参数与地址翻译、以及 `ReapProcesses` 仅清理非 PID `1` 子进程。
- **`internal/worker/runner/runner_test.go` & `runner_integration_test.go`**：
  - 验证单次 `RunNode`（含 2 轮 Gatekeeper/QC 打回返工）全过程仅调用 **1 次** `StartNodeContainer` 与 **1 次** `StopNodeContainer`，且第 1 轮写入容器私有缓存目录（如 `/tmp/build-cache`）的文件在第 2 轮 `Gatekeeper` 与返工 `Work` 中依然存在；
  - 验证容器内 `Gatekeeper` 或 `QC` 会话若违规写入 `/workspace` 或 `/.sofa/artifacts`，立即被宿主机快照校验拦截报错。
