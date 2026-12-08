# 分片 141：Worker 运行时列表与嵌套虚拟化能力 API / CLI / Demo 透出（`supported_runtimes` & `nested_virt`）

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [multi-runtime-sandbox-and-nested-virt-scheduling-design.md](./multi-runtime-sandbox-and-nested-virt-scheduling-design.md) §1、§3、§5。
> **前置依赖**：`136`（`sysinfo.Probe` 输出 `Attributes["runtime"]` 与 `Attributes["cpu.nested_virt"]`）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：在纯 Go 后端控制面只读视图、CLI `sofa workers list` 与 `--ui-demo` 演示数据源中，结构化返回每台 Worker 支持哪些沙箱 `runtime` 以及是否支持嵌套虚拟化：
  1. **`GET /api/v1/workers`（`internal/server/workers_handlers.go`，同时自动惠及透传该接口的 MCP 资源 `sofa://workers/capacity`）**：
     - `WorkerView` 新增强类型字段 `SupportedRuntimes []string`（`json:"supported_runtimes"`，始终非 `nil`、升序去重，空时序列化为 `[]`）与 `NestedVirt bool`（`json:"nested_virt"`）；
     - `sanitizedAttributes` 白名单放行 `"cpu.nested_virt"`（原白名单仅放行 `os`/`arch`/`hostname`/`ip`/`runtime`/`meta.*`，会把 `cpu.nested_virt` 剥离掉！）；
  2. **`sofa workers list` CLI（`internal/cli/workers_cmd.go`）**：
     - 表格新增 `RUNTIMES` 与 `NESTED_VIRT`（`yes` / `no`）两列，`--json` 原样透传新字段；
  3. **`--ui-demo` 演示集群夹具（`internal/uidemo/workers.go`）**：
     - 为演示节点补齐真实的 `runtime`（含 `katacontainer`、`gvisor`、`nerdctl`、`docker`、`podman`）与 `cpu.nested_virt`（`"true"` / `"false"`）属性。
- **严禁触碰的禁区**：
  - **严禁**在本分片修改 `web/*` 前端代码（前端单独在分片 `142` 完成，单分片绝不混改 Go 与 Vue）！
  - **严禁**修改 `internal/actor/*` 或 `wontonsched`。

---

## 2. 精确修改文件清单（共 5 个 Go 文件）

| 操作 | 相对路径 | 修改要点 |
| :---: | :--- | :--- |
| Modify | `internal/server/workers_handlers.go` | `WorkerView.{SupportedRuntimes,NestedVirt}`、`resolveSupportedRuntimes`、`sanitizedAttributes` 放行 `"cpu.nested_virt"` |
| Modify | `internal/server/workers_test.go` | 断言 `supported_runtimes`、`nested_virt` 与 `attributes["cpu.nested_virt"]` 序列化契约及空值 `[]` 非 `null` 保证 |
| Modify | `internal/cli/workers_cmd.go` | `workerListEntry.{SupportedRuntimes,NestedVirt}`、`RUNTIMES` 与 `NESTED_VIRT` 表格列渲染 |
| Modify | `internal/cli/workers_cmd_test.go` | 更新第 `156` 行表头断言并新增多运行时 + 嵌套虚拟化表格与 `--json` 单测 |
| Modify | `internal/uidemo/workers.go` | 更新演示节点 `Attributes` 使用真实白名单键（`ip`/`hostname`/`os`/`runtime`/`cpu.nested_virt`/`meta.*`） |

---

## 3. 手把手保姆级执行步骤（严格按 Step 1 → Step 5 顺序执行）

### Step 1（Red）：先在 `internal/server/workers_test.go` 与 `internal/cli/workers_cmd_test.go` 写失败单测

1. 打开 `internal/server/workers_test.go`：
   - 在 `workersFixture()` 第 `65` 行 `gpu-1` 的 `Attributes` 中增加 `"cpu.nested_virt": "true"`（`cpu-1` 不加或设为 `"false"`）；
   - 在 `TestListWorkersSnapshot` 中追加断言：
     ```go
     require.Equal(t, []string{"docker", "host", "podman"}, gpu.SupportedRuntimes)
     require.True(t, gpu.NestedVirt)
     require.Equal(t, "true", gpu.Attributes["cpu.nested_virt"])

     require.Equal(t, []string{"docker"}, cpu.SupportedRuntimes)
     require.False(t, cpu.NestedVirt)
     ```
   - 在 `TestListWorkersDeadFiltering`（含 `--include_dead=true` 时的 `dead-1`，其无 `runtime` 属性）断言 `dead.SupportedRuntimes` 非 `nil` 且长度为 `0`（原始 JSON 包含 `"supported_runtimes":[]` 而非 `null`）。
2. 打开 `internal/cli/workers_cmd_test.go`：
   - 将第 `156` 行表头断言更新为：
     ```go
     assert.Equal(t, "PROCESS_ID HOST/OS IP STATUS RUNTIMES NESTED_VIRT CPU (USED/ALLOC) MEMORY (USED/ALLOC) GPUS (USED/HEALTHY/TOTAL) NOTES", compactFields(lines[0]))
     ```
   - 新增 `TestWorkersListRuntimesAndNestedVirt`：构造含 `"supported_runtimes": ["gvisor", "katacontainer", "nerdctl"]`、`"nested_virt": true` 的 JSON 夹具，断言 `sofa workers list` 输出包含 `gvisor,katacontainer,nerdctl` 与 `yes`，另一台 `"nested_virt": false` 的节点输出 `no`。

---

### Step 2（Green）：修改 `internal/server/workers_handlers.go`

1. 在 `WorkerView`（第 `30-40` 行）新增两个字段：
   ```go
   type WorkerView struct {
   	ProcessID         string                `json:"process_id"`
   	AppID             string                `json:"app_id"`
   	Status            string                `json:"status"`
   	AllowHostSandbox  bool                  `json:"allow_host_sandbox"`
   	SupportedRuntimes []string              `json:"supported_runtimes"`
   	NestedVirt        bool                  `json:"nested_virt"`
   	Attributes        map[string]string     `json:"attributes"`
   	Resources         ResourcesView         `json:"resources"`
   	ActiveLeases      []LeaseView           `json:"active_leases"`
   	Devices           []DeviceView          `json:"devices"`
   	ReservedForDrain  *ReservedForDrainView `json:"reserved_for_drain,omitempty"`
   }
   ```
2. 在 `buildWorkerView`（第 `202` 行）填充：
   ```go
   SupportedRuntimes: resolveSupportedRuntimes(record.Attributes, record.AllowHostSandbox),
   NestedVirt:        strings.EqualFold(strings.TrimSpace(record.Attributes["cpu.nested_virt"]), "true"),
   ```
3. 新增辅助函数 `resolveSupportedRuntimes`：
   ```go
   func resolveSupportedRuntimes(attrs map[string]string, allowHostSandbox bool) []string {
   	seen := make(map[string]struct{})
   	if raw := attrs["runtime"]; raw != "" {
   		for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ';' }) {
   			if tok := strings.TrimSpace(part); tok != "" {
   				seen[tok] = struct{}{}
   			}
   		}
   	}
   	if allowHostSandbox {
   		seen["host"] = struct{}{}
   	}
   	if len(seen) == 0 {
   		return []string{}
   	}
   	out := make([]string, 0, len(seen))
   	for tok := range seen {
   		out = append(out, tok)
   	}
   	sort.Strings(out)
   	return out
   }
   ```
4. 在 `sanitizedAttributes`（第 `327` 行）：
   - 将 `case "os", "arch", "hostname", "ip", "runtime":` 改为：
     ```go
     case "os", "arch", "hostname", "ip", "runtime", "cpu.nested_virt":
     ```

---

### Step 3（Green）：修改 `internal/cli/workers_cmd.go` 与 `internal/uidemo/workers.go`

1. 在 `internal/cli/workers_cmd.go`：
   - `workerListEntry`（第 `23` 行）新增：
     ```go
     SupportedRuntimes []string `json:"supported_runtimes"`
     NestedVirt        bool     `json:"nested_virt"`
     ```
   - 新增两个格式化辅助函数（对旧服务端响应兼容回退读取 `Attributes`）：
     ```go
     func workerRuntimes(worker workerListEntry) string {
     	if len(worker.SupportedRuntimes) > 0 {
     		return strings.Join(worker.SupportedRuntimes, ",")
     	}
     	seen := make(map[string]bool)
     	var list []string
     	for _, part := range strings.Split(worker.Attributes["runtime"], ",") {
     		if tok := strings.TrimSpace(part); tok != "" && !seen[tok] {
     			seen[tok] = true
     			list = append(list, tok)
     		}
     	}
     	if worker.AllowHostSandbox && !seen["host"] {
     		list = append(list, "host")
     	}
     	if len(list) == 0 {
     		return "-"
     	}
     	return strings.Join(list, ",")
     }

     func workerNestedVirt(worker workerListEntry) string {
     	if worker.NestedVirt || strings.EqualFold(strings.TrimSpace(worker.Attributes["cpu.nested_virt"]), "true") {
     		return "yes"
     	}
     	return "no"
     }
     ```
   - 在 `writeWorkersTable`（第 `166-179` 行）把 `STATUS` 后插入 `RUNTIMES\tNESTED_VIRT`，打印参数对应插入 `workerRuntimes(worker)` 与 `workerNestedVirt(worker)`。
2. 在 `internal/uidemo/workers.go`：
   - `gpuNode.Attributes` 设为：`{"os": "linux", "arch": "amd64", "hostname": "gpu-h100-01", "ip": "10.24.8.11", "runtime": "docker,gvisor,katacontainer,nerdctl,podman", "cpu.nested_virt": "true", "meta.region": "us-west-2", "meta.pool": "gpu-inference"}`；
   - `cpuNode.Attributes` 设为：`{"os": "linux", "arch": "amd64", "hostname": "cpu-build-02", "ip": "10.24.8.22", "runtime": "docker,host,nerdctl,podman", "cpu.nested_virt": "false", "meta.region": "us-west-2", "meta.pool": "general-ci"}`；
   - `suspectNode.Attributes` 设为：`{"os": "darwin", "arch": "arm64", "hostname": "arm64-mac-03", "ip": "10.24.9.45", "runtime": "host,podman", "cpu.nested_virt": "false", "meta.region": "office-lab", "meta.pool": "apple-silicon"}`。

---

### Step 4（Verify & Commit Gate）：格式化、全仓回归测试（含 MCP `sofa://workers/capacity`）与提交

```powershell
gofmt -s -w ./internal/server ./internal/cli ./internal/uidemo
git diff --exit-code internal/actor/ web/
go vet ./...
go test -v -race ./internal/server/... ./internal/cli/... ./internal/mcpserver/... -count=1
go test ./... -count=1
```
