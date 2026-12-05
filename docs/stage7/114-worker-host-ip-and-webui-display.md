# 分片 114：Worker 节点 IP 自动探测（含 `--advertise-ip`）与 UI/CLI 主机名及 IP 展示

## 1. 目标与边界

对齐 Nomad Clients UI 的基础运维可观测性，使多机分布式部署（裸机、GPU 机、容器化/K8s Worker）下运维人员在 Web UI 与 `sofa workers` CLI 中**一眼定位每个 Worker 所在机器的 `hostname` 与 `ip`**：

1. **后端 `sysinfo` 零依赖主 IP 探测与显式覆盖**：
   - 在 `internal/sysinfo/probe.go` 新增可选 `IPReader` 接口（不破坏既有 `HostReader` 签名与单测桩）及 `ProbeOptions.AdvertiseIP` 字段；
   - 默认通过“本地路由默认出口 UDP 拨号（不发包）→ 过滤虚拟网卡后的物理网卡扫描”探测主 IP 写入 `attributes["ip"]`；
   - 若指定 `AdvertiseIP`（来自 CLI `--advertise-ip` 或环境变量 `SOFA_WORKER_ADVERTISE_IP`），经 `netip.ParseAddr` 校验后直接覆盖自动探测结果（适配 Docker/Podman/K8s NAT 宿主机 IP 注入）。
2. **CLI 与控制面属性白名单放行**：
   - `sofa worker`（`internal/cli/worker_cmd.go`）与 `sofa server --dev`（`internal/cli/server_cmd.go`）新增 `--advertise-ip` 标志与 `SOFA_WORKER_ADVERTISE_IP` 环境变量（非法 IP 直接 `ExitUsage` 退出码 `2` 拒绝启动）；
   - `internal/server/workers_handlers.go` 的 `sanitizedAttributes` 白名单追加 `"ip"`（与已有 `"os"`, `"arch"`, `"hostname"`, `"runtime"` 并列，严格防止泄露其他环境键）；
   - `sofa workers` 表格输出（`internal/cli/workers_cmd.go`）在 `HOST/OS` 后新增 `IP` 列（缺失时输出 `-`）。
3. **前端 `WorkersView.vue` 卡片头部展示 `hostname` 与 `ip`**：
   - 在每张 Worker 卡片头部（`worker-head`）清晰展示 `hostname` 与 `ip`（等宽字体 + 一键复制 IP 按钮，缺失任一项时优雅省略而不渲染多余分隔符）；
   - 将 `attributes.ip` 并入顶部关键词搜索过滤（与现有 `hostname`、`process_id`、`app_id`、`runtime`、`meta.*` 一致），并同步更新搜索框占位提示；
   - 执行 `npm --prefix web run typecheck`、`npm --prefix web test -- --run`、`go test ./... -count=1` 与 `go run ./scripts/build-webui.go` 同步内嵌静态产物 `internal/webui/dist/`。

**非目标**：当前 `sofa` 二进制尚无独立版本变量，本切片不新增 `version` 字段。

**前置依赖**：无（基于 `main` 现网 `sysinfo`、`workers_handlers` 与 `WorkersView.vue` 可独立交付；无人工 UI `/grill-me` 门禁）。

---

## 2. 涉及包与文件清单（严格限定核心文件边界）

| 层级 | 文件路径 | 操作类型 | 核心职责 |
| :--- | :--- | :--- | :--- |
| 后端探测 | `internal/sysinfo/probe.go`、`internal/sysinfo/ip.go` | 修改 / 新增 | 可选 `IPReader`、`ProbeOptions.AdvertiseIP`、路由出口+网卡过滤主 IP 探测 |
| 后端探测单测 | `internal/sysinfo/probe_test.go` | 修改 | 覆盖 `AdvertiseIP` 覆盖、非法 IP 拒绝/告警、虚拟网卡过滤与空探测降级 |
| 后端 CLI | `internal/cli/worker_cmd.go`、`internal/cli/server_cmd.go`、`internal/cli/workers_cmd.go` | 修改 | 新增 `--advertise-ip` / `SOFA_WORKER_ADVERTISE_IP` 透传，及 `sofa workers` 新增 `IP` 列 |
| 后端 CLI 单测 | `internal/cli/worker_cmd_test.go`、`internal/cli/workers_cmd_test.go` | 修改 | 覆盖 flag/env 优先级、非法 IP `ExitUsage` 与表格 `IP` 列断言更新 |
| 后端 Server | `internal/server/workers_handlers.go`、`internal/server/workers_test.go` | 修改 | `sanitizedAttributes` 白名单追加 `"ip"` 及单测断言 |
| 前端视图 | `web/src/views/WorkersView.vue`、`web/src/views/WorkersView.spec.ts` | 修改 | 卡片头部展示 `hostname` + `ip`（含复制）、搜索纳入 `ip` 及 Vitest 单测 |
| 内嵌静态产物 | `internal/webui/dist/*` | 脚本生成 | 执行 `go run ./scripts/build-webui.go` 自动同步 |

---

## 3. 必须死守的防翻车红线（NON-NEGOTIABLE）

1. **严禁破坏 `sysinfo.HostReader` 接口签名**：
   - `HostReader` 已有大量测试桩实现（`probe_test.go`、`worker_cmd_test.go` 等）；主 IP 读取必须定义为独立可选接口 `type IPReader interface { IPAddress() (string, error) }`，仅当 `reader` 实现该接口或 `opts.Reader == nil` 时调用，确保既有全部测试零编译报错。
2. **严禁仅用 `net.Interfaces()` 取第一个非回环地址**：
   - 必须优先走本地路由出口探测（`net.DialTimeout("udp4", "1.1.1.1:80", ...)` 只查内核路由表、不发网络包，取 `LocalAddr().(*net.UDPAddr).IP`）；仅在离线/无默认路由时才回退扫描网卡，且必须跳过未启用、回环、链路本地（`IsLinkLocalUnicast`）及常见容器/虚拟桥接网卡前缀（`docker`、`podman`、`cni`、`flannel`、`br-`、`veth`、`virbr`、`cali`、`cilium`、`lo`）。
3. **严禁在 `sanitizedAttributes` 放开全量属性**：
   - 必须继续维持严格白名单机制，仅将 `"ip"` 加入 `case "os", "arch", "hostname", "ip", "runtime":`，绝不透传环境变量或凭据键。
4. **单机/离线探测失败必须非致命**：
   - 当未显式提供 `--advertise-ip` 且自动探测失败（或仅剩 loopback）时，`Probe` 仅向 `info.Warnings` 追加告警并省略 `attributes["ip"]`，绝不阻断 worker 启动。
   - 相反，若操作员显式传入了格式非法的 `--advertise-ip` / `SOFA_WORKER_ADVERTISE_IP`（如 `"not-an-ip"`），CLI 必须在启动前立即返回 `ExitUsage`（退出码 `2`）快速失败。

---

## 4. 保姆级实现细则

### 4.1 主 IP 探测与 `Probe` 接入（`internal/sysinfo/ip.go` & `probe.go`）

1. 新建 `internal/sysinfo/ip.go`：
   ```go
   package sysinfo

   import (
   	"errors"
   	"net"
   	"net/netip"
   	"strings"
   	"time"
   )

   // IPReader is optionally implemented by a HostReader to supply the host's primary IP address.
   type IPReader interface {
   	IPAddress() (string, error)
   }

   var virtualInterfacePrefixes = []string{
   	"lo", "docker", "podman", "cni", "flannel", "br-", "veth", "virbr", "cali", "cilium",
   }

   func (defaultHostReader) IPAddress() (string, error) {
   	if ip := detectDefaultRouteIPv4(); ip != "" {
   		return ip, nil
   	}
   	if ip := detectFirstPhysicalInterfaceIP(); ip != "" {
   		return ip, nil
   	}
   	return "", errors.New("no non-loopback host IP found")
   }
   ```
   - `detectDefaultRouteIPv4()`：调用 `net.DialTimeout("udp4", "1.1.1.1:80", 200*time.Millisecond)`（UDP dial 仅查询内核路由表，不发送任何数据包），取出 `LocalAddr().(*net.UDPAddr).IP`，校验 `!ip.IsLoopback() && !ip.IsUnspecified() && !ip.IsLinkLocalUnicast()` 后返回规范字符串；
   - `detectFirstPhysicalInterfaceIP()`：遍历 `net.Interfaces()`，跳过 `!iface.Flags&net.FlagUp`、`iface.Flags&net.FlagLoopback` 及 `isVirtualInterfaceName(iface.Name)`；优先收集全局/私网 IPv4（`To4() != nil`），无 IPv4 时再回退非链路本地 IPv6；
   - 导出辅助函数 `NormalizeAdvertiseIP(raw string) (string, error)`：去首尾空白，空串返回 `("", nil)`；非空则用 `netip.ParseAddr(trimmed)` 校验，非法返回带上下文的 error，合法返回 `addr.Unmap().String()`。

2. 修改 `internal/sysinfo/probe.go`：
   - 在 `ProbeOptions` 新增：
     ```go
     // AdvertiseIP overrides automatic host IP detection when non-empty.
     AdvertiseIP string
     ```
   - 在 `Probe` 中 `hostname` 探测之后接入：
     ```go
     if adv := strings.TrimSpace(opts.AdvertiseIP); adv != "" {
     	if normalized, err := NormalizeAdvertiseIP(adv); err != nil {
     		info.Warnings = append(info.Warnings, fmt.Sprintf("ip: %v", err))
     	} else if normalized != "" {
     		attrs["ip"] = normalized
     	}
     } else if ipReader, ok := reader.(IPReader); ok {
     	if ip, err := ipReader.IPAddress(); err != nil {
     		info.Warnings = append(info.Warnings, fmt.Sprintf("ip: %v", err))
     	} else if trimmed := strings.TrimSpace(ip); trimmed != "" {
     		attrs["ip"] = trimmed
     	}
     }
     ```
     （注意：`defaultHostReader` 已实现 `IPReader`，而测试注入未实现 `IPReader` 的自定义 `HostReader` 时不会误触真实宿主机网卡！）

### 4.2 CLI 标志、环境变量与 `sofa workers` 表格（`internal/cli/`）

1. **统一解析函数**（放在 `internal/cli/worker_cmd.go`）：
   - 新增 `const EnvWorkerAdvertiseIP = "SOFA_WORKER_ADVERTISE_IP"`；
   - 新增 `ResolveWorkerAdvertiseIP(flagValue string, lookup func(string) (string, bool)) (string, error)`：
     - `--advertise-ip` 非空优先于 `SOFA_WORKER_ADVERTISE_IP`；
     - 均为空返回 `("", nil)`（走自动探测）；
     - 非空则调用 `sysinfo.NormalizeAdvertiseIP`，非法返回错误，调用方映射为 `ExitUsage`。
2. **`sofa worker`（`internal/cli/worker_cmd.go`）**：
   - 新增 `--advertise-ip` 字符串标志：`"IP address advertised to the control plane and UI (overrides auto-detection; env SOFA_WORKER_ADVERTISE_IP)"`；
   - 在构造 `sysinfo.ProbeOptions` 前先调用 `ResolveWorkerAdvertiseIP`，将结果传入 `ProbeOptions.AdvertiseIP`。
3. **`sofa server --dev`（`internal/cli/server_cmd.go`）**：
   - 同名支持 `--advertise-ip`（或自动读取 `SOFA_WORKER_ADVERTISE_IP`）并透传至 co-located dev worker 的 `ProbeOptions.AdvertiseIP`。
4. **`sofa workers` 表格（`internal/cli/workers_cmd.go`）**：
   - 表头第 `166` 行更新为：
     `PROCESS_ID\tHOST/OS\tIP\tSTATUS\tCPU (USED/ALLOC)\tMEMORY (USED/ALLOC)\tGPUS (USED/HEALTHY/TOTAL)\tNOTES`
   - 新增 `workerIP(worker workerListEntry) string`：取 `strings.TrimSpace(worker.Attributes["ip"])`，空时返回 `"-"`。

### 4.3 服务端白名单放行（`internal/server/workers_handlers.go`）

- 将第 `327` 行：
  ```go
  case "os", "arch", "hostname", "runtime":
  ```
  修改为：
  ```go
  case "os", "arch", "hostname", "ip", "runtime":
  ```

### 4.4 前端 `WorkersView.vue` 展示与搜索

1. **辅助函数与搜索扩展**（`web/src/views/WorkersView.vue`）：
   - 在 `matchesKeyword` 的 haystack 数组（第 `155`–`164` 行）追加 `stringAttr(worker, 'ip')`；
   - 将顶部搜索框 `placeholder` 更新为 `"hostname, ip, runtime, pool…"`；
   - 新增 `workerHostname(worker)`、`workerIP(worker)` 与轻量剪贴板复制状态 `copiedIPWorkerId`（`1500ms` 自动复位，复用 `navigator.clipboard?.writeText`）。
2. **卡片头部渲染**（`web/src/views/WorkersView.vue` 第 `466`–`472` 行）：
   - 在 `worker-id` 与 `worker-app` 下方新增紧凑的主机标识行（仅当 `hostname` 或 `ip` 至少存在一项时渲染）：
     ```html
     <div
       v-if="workerHostname(worker) || workerIP(worker)"
       class="worker-host-meta"
       data-testid="worker-host-meta"
     >
       <span v-if="workerHostname(worker)" class="mono worker-hostname" data-testid="worker-hostname">
         {{ workerHostname(worker) }}
       </span>
       <span v-if="workerHostname(worker) && workerIP(worker)" class="muted">·</span>
       <button
         v-if="workerIP(worker)"
         type="button"
         class="mono worker-ip-copy"
         data-testid="worker-ip"
         :title="`Copy IP ${workerIP(worker)}`"
         @click="copyWorkerIP(worker)"
       >
         {{ copiedIPWorkerId === worker.process_id ? 'Copied' : workerIP(worker) }}
       </button>
     </div>
     ```
   - 样式保持紧凑单行、支持超长 `hostname` 省略号截断且不挤占右上角状态徽标。

---

## 5. 必测 TDD Red → Green 用例清单

1. **`internal/sysinfo/probe_test.go`**：
   - `TestProbe_AdvertiseIPOverridesAutoDetection`：显式传入 `AdvertiseIP: "10.20.30.40"`（含 IPv6 如 `"fd00::1"`）时直接写入 `Attributes["ip"]`，不调用 `IPReader`；
   - `TestProbe_UsesIPReaderWhenAdvertiseIPUnset`：自定义同时实现 `HostReader` + `IPReader` 的桩，验证正常写入 `Attributes["ip"]`，以及 `IPReader` 报错时仅记入 `Warnings` 且省略 `Attributes["ip"]`；
   - `TestNormalizeAdvertiseIP`：校验合法 IPv4/IPv6 与非法输入拒绝。
2. **`internal/cli/worker_cmd_test.go` & `internal/cli/workers_cmd_test.go`**：
   - 验证 `--advertise-ip` 优先于 `SOFA_WORKER_ADVERTISE_IP`、环境变量单独生效、非法 IP 返回 `ExitUsage`；
   - 更新 `workers_cmd_test.go` 表格头与行断言，验证有 IP 显示具体地址、无 IP 显示 `-`。
3. **`internal/server/workers_test.go`**：
   - 验证 `GET /api/v1/workers` 响应中 `attributes["ip"]` 被白名单放行，同时非白名单键（如 `secret_token`）仍被过滤。
4. **`web/src/views/WorkersView.spec.ts`**：
   - 渲染带 `hostname` + `ip` 的 worker 卡片，断言 `data-testid="worker-hostname"` 与 `data-testid="worker-ip"` 文本正确；
   - 仅含 `hostname` 或仅含 `ip` 时不出现多余分隔点 `·`，两者均缺失时不渲染 `worker-host-meta`；
   - 在搜索框输入 IP 片段（如 `"10.0.1"`）能精确筛出对应 worker；
   - 点击 `worker-ip` 调用剪贴板复制并短暂显示 `Copied`。
5. **最终验收命令**：
   - `gofmt -l .`、`go vet ./...`、`go test ./... -count=1`
   - `npm --prefix web run typecheck`、`npm --prefix web test -- --run`
   - `go run ./scripts/build-webui.go`
