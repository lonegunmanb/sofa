# 分片 135：`sandbox` HCL Schema 扩展（`katacontainer` / `gvisor` 隔离内核契约收敛）、`cpu.nested_virt` 约束白名单与 `SchedulerDemandFor` 运行时硬约束

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [multi-runtime-sandbox-and-nested-virt-scheduling-design.md](./multi-runtime-sandbox-and-nested-virt-scheduling-design.md) §1–§4。
> **前置依赖**：无（**仅修改 `internal/sandbox/spec` 单包内 4 个文件**，与全仓其余所有包零耦合，零 `internal/actor/*` 与零 `wontonsched` 改动）。

---

## 1. 本分片唯一目标与禁区（给开发 Agent 的硬边界）

- **唯一目标**：在 `internal/sandbox/spec` 包内完成：
  1. 支持 `sandbox.runtime = "katacontainer"` 与 `sandbox.runtime = "gvisor"` 的 HCL 解码、默认值推导与 **Plan 期严格契约校验**：
     - 隔离内核运行时（`IsIsolatedKernelRuntime`：`katacontainer` 与 `gvisor`）在 `Validate()` 中 **仅允许 `network = "bridge"`**（显式配置 `network = "host"` 或 `network = "none"` 在 Plan 期直接报错拦截，消除 Plan 期放行、Apply 期启动必崩的期次矛盾）；
     - 隔离内核运行时开启 `container_nesting` 时，**统一默认并强制仅允许 `container_nesting.runtime = "docker"`（默认镜像 `"docker:27-dind"`）**，为分片 `140` 的双沙箱 RSA-4096 mTLS Sidecar 奠定统一契约；
  2. 在 `nodeConstraintAttributes` 白名单中注册新节点属性 `"cpu.nested_virt"`，允许工作流显式编写 `constraint` / `affinity` 调度需要 L2 KVM 的任务；
  3. 在 `SchedulerDemandFor(cfg)` 中对 `"docker"`、`"nerdctl"`、`"katacontainer"`、`"gvisor"` 自动注入 `{LTarget: "runtime", Operand: "set_contains", RTarget: rt}` 硬约束（**注意：双平级 L1 Kata MicroVM Sidecar 架构无需宿主机嵌套虚拟化，故严禁在 `SchedulerDemandFor` 中对 `katacontainer` 自动强加 `cpu.nested_virt = "true"`**！）。
- **严禁触碰的禁区**：
  - **严禁**修改 `internal/sandbox/spec/` 以外的任何目录（不要改 `sysinfo`、`cli`、`sandbox/runtime`、`actor` 或 `wontonsched`）！

---

## 2. 精确修改文件清单（共 4 个文件）

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `internal/sandbox/spec/schema.go` | 运行时常量、`IsIsolatedKernelRuntime`、`Validate()`（隔离内核强制 `network == "bridge"`）、`containerNestingSpec()`、`validateContainerNesting()`（隔离内核强制 `docker` + `docker:27-dind`）、`nodeConstraintAttributes` |
| Modify | `internal/sandbox/spec/schema_test.go` | 更新 4 处旧错误文案断言（第 449、458、710、715 行），新增 `katacontainer`/`gvisor`/`network`/`container_nesting`/`cpu.nested_virt` 表驱动单测 |
| Modify | `internal/sandbox/spec/demand.go` | `SchedulerDemandFor` 仅注入 `runtime` 隐式硬约束并与用户显式 `Constraints` 保序去重合并 |
| Modify | `internal/sandbox/spec/demand_test.go` | 新增 5 种运行时隐式 `runtime` 约束单测（确认不误锁 `cpu.nested_virt`）及用户显式 `constraint { attribute = "cpu.nested_virt" value = "true" }` 的 `wontonsched` 准入评估单测 |

---

## 3. 手把手保姆级执行步骤（严格按 Step 1 → Step 4 顺序执行）

### Step 1（Red）：先在 `internal/sandbox/spec/schema_test.go` 与 `demand_test.go` 写失败单测

1. 打开 `internal/sandbox/spec/schema_test.go`：
   - **定位并更新既有 4 处断言文案**（因为允许开启 `container_nesting` 的运行时列表新增了 `katacontainer` 和 `gvisor`）：
     - 第 `449` 行与第 `715` 行（`outer kirk runtime`）：将 `want` 改为：
       `` `sandbox container_nesting is only supported with runtime podman, docker, nerdctl, katacontainer, or gvisor (got "kirk")` ``
     - 第 `458` 行与第 `710` 行（`outer host runtime`）：将 `want` 改为：
       `` `sandbox container_nesting is only supported with runtime podman, docker, nerdctl, katacontainer, or gvisor (got "host")` ``
   - 在 `schema_test.go` 末尾新增 `TestSandboxKataAndGVisorValidation`：
     1. `runtime = "katacontainer"` + `image = "alpine:latest"`（默认 `network = "bridge"`）：解码与 `Validate()` 通过，`IsIsolatedKernelRuntime("katacontainer") == true`；
     2. `runtime = "gvisor"` + `image = "alpine:latest"`（默认 `network = "bridge"`）：解码与 `Validate()` 通过，`IsIsolatedKernelRuntime("gvisor") == true`；`IsIsolatedKernelRuntime("podman") == false`；
     3. **隔离内核 `network` Plan 期拦截**：`runtime = "katacontainer"` 或 `"gvisor"` 显式配置 `network = "host"` 或 `network = "none"` 时，Plan 期全部失败，错误精确匹配：
        `sandbox with runtime "katacontainer" only supports network = "bridge" (got "none"): isolated-kernel runtimes require loopback port forwarding for harness plugins`（及 `"host"` / `"gvisor"` 对应文案）；仅 `network = "bridge"` 通过；
     4. `runtime = "katacontainer"` 与 `"gvisor"` 配置 `resources { device "nvidia/gpu" { count = 1 } }`：均通过（仅 `"kirk"` 仍被拒绝）；
     5. **统一隔离内核 `container_nesting` 默认推导**：`runtime = "katacontainer"` 或 `"gvisor"` 配置空块 `container_nesting {}` 时，均自动推导 `ContainerNesting.Runtime == "docker"`、`ContainerNesting.Image == "docker:27-dind"`；
     6. **统一隔离内核 `container_nesting` 运行时限制**：`runtime = "katacontainer"` 或 `"gvisor"` 显式配置 `container_nesting { runtime = "podman" }` 时，Plan 期全部失败，错误精确为：
        `sandbox with runtime "katacontainer" only supports container_nesting runtime "docker" (got "podman")`（及 `"gvisor"` 对应文案）；
     7. `constraint { attribute = "cpu.nested_virt" value = "true" }` 与 `affinity { attribute = "cpu.nested_virt" value = "true" weight = 50 }`：Plan 期校验均通过。

2. 打开 `internal/sandbox/spec/demand_test.go`，在文件末尾新增 `TestSchedulerDemandForImplicitRuntimeAndExplicitNestedVirtConstraints`：
   - 子用例 1：`SandboxConfig{Runtime: "podman", ContainerNesting: &ContainerNestingSpec{Runtime: "podman"}}` → `demand.Constraints` **必须为空**（保护全仓存量未填 `Attributes["runtime"]` 的 `podman` 内存桩单测）；
   - 子用例 2：`SandboxConfig{Runtime: "docker"}`、`{Runtime: "nerdctl"}`、`{Runtime: "katacontainer"}`、`{Runtime: "katacontainer", ContainerNesting: &ContainerNestingSpec{Runtime: "docker"}}`、`{Runtime: "gvisor", ContainerNesting: &ContainerNestingSpec{Runtime: "docker"}}` → `demand.Constraints` **均恰好只有 1 条** `{LTarget: "runtime", Operand: "set_contains", RTarget: <runtime>}`，**绝不自动附加 `cpu.nested_virt`**；
   - 子用例 3（显式 `cpu.nested_virt` 约束 + `wontonsched` 真实评估）：`SandboxConfig{Runtime: "katacontainer", Constraints: []PlacementConstraint{{Attribute: "cpu.nested_virt", Operator: "=", Value: "true"}}}` → `demand.Constraints` 按顺序包含：
     1. `{LTarget: "runtime", Operand: "set_contains", RTarget: "katacontainer"}`
     2. `{LTarget: "cpu.nested_virt", Operand: "=", RTarget: "true"}`
     并用 `wontonsched.Constraint.Evaluate` 断言：`{"runtime": "katacontainer,nerdctl", "cpu.nested_virt": "false"}` 拒绝、`{"runtime": "katacontainer,nerdctl", "cpu.nested_virt": "true"}` 放行；
   - 子用例 4（去重）：若用户同时显式写了 `{Attribute: "runtime", Operator: "set_contains", Value: "katacontainer"}`，去重后 `demand.Constraints` 仍只出现 1 次。

3. 运行红灯验证命令：
   ```powershell
   go test ./internal/sandbox/spec/... -count=1
   ```
   确认编译失败或新增测试失败（Red 阶段达成）。

---

### Step 2（Green）：修改 `internal/sandbox/spec/schema.go`

1. 在 `internal/sandbox/spec/schema.go` 第 `21-30` 行常量区，替换为：
   ```go
   const (
   	PodmanRuntime  = "podman"
   	DockerRuntime  = "docker"
   	NerdctlRuntime = "nerdctl"
   	KataRuntime    = "katacontainer"
   	GVisorRuntime  = "gvisor"
   	HostRuntime    = "host"
   )

   const (
   	DefaultNestedPodmanImage       = "quay.io/podman/stable:v5.4"
   	DefaultNestedDockerImage       = "docker:27-dind-rootless"
   	DefaultNestedIsolatedDockerImg = "docker:27-dind"
   	DefaultNestingStartupTimeout   = "45s"
   )

   const (
   	AttrRuntime       = "runtime"
   	AttrCPUNestedVirt = "cpu.nested_virt"
   )

   // IsIsolatedKernelRuntime reports whether runtimeName runs workloads inside an isolated
   // guest VM kernel (Kata) or user-space kernel (gVisor) controlled via nerdctl.
   func IsIsolatedKernelRuntime(runtimeName string) bool {
   	switch strings.ToLower(strings.TrimSpace(runtimeName)) {
   	case KataRuntime, GVisorRuntime:
   		return true
   	default:
   		return false
   	}
   }
   ```
2. 在 `SandboxConfig.Validate()`（原第 `119-133` 行）：
   - 将 `case "podman", "docker", "nerdctl", "kirk":` 扩展为：
     ```go
     case PodmanRuntime, DockerRuntime, NerdctlRuntime, KataRuntime, GVisorRuntime, "kirk":
     default:
     	return fmt.Errorf("sandbox runtime must be podman, docker, nerdctl, katacontainer, gvisor, kirk, or host")
     ```
   - 在 `switch c.Network` 校验通过之后（原第 `133` 行后），立即插入 **Plan 期隔离内核网络强制门禁**：
     ```go
     if IsIsolatedKernelRuntime(c.Runtime) && c.Network != "bridge" {
     	return fmt.Errorf(
     		"sandbox with runtime %q only supports network = %q (got %q): isolated-kernel runtimes require loopback port forwarding for harness plugins",
     		c.Runtime, "bridge", c.Network,
     	)
     }
     ```
3. 在 `nodeConstraintAttributes`（原第 `186-194` 行）中加入 `"cpu.nested_virt": {},`。
4. 在 `validateContainerNesting()`（原第 `355-370` 行）：
   - 将外层 `switch c.Runtime` 改为：
     ```go
     switch c.Runtime {
     case PodmanRuntime, DockerRuntime, NerdctlRuntime, KataRuntime, GVisorRuntime:
     default:
     	return fmt.Errorf("sandbox container_nesting is only supported with runtime podman, docker, nerdctl, katacontainer, or gvisor (got %q)", c.Runtime)
     }
     ```
   - 在 `switch nesting.Runtime`（`"podman", "docker"`）校验之后，立即插入统一隔离内核限制：
     ```go
     if IsIsolatedKernelRuntime(c.Runtime) && nesting.Runtime != DockerRuntime {
     	return fmt.Errorf("sandbox with runtime %q only supports container_nesting runtime %q (got %q)", c.Runtime, DockerRuntime, nesting.Runtime)
     }
     ```
5. 在 `containerNestingSpec(b *SandboxBlock)`（原第 `507-521` 行）：
   ```go
   runtimeName := PodmanRuntime
   if b.Runtime == DockerRuntime || IsIsolatedKernelRuntime(b.Runtime) {
   	runtimeName = DockerRuntime
   }
   if nesting.Runtime != nil {
   	runtimeName = *nesting.Runtime
   }

   image := DefaultNestedPodmanImage
   if runtimeName == DockerRuntime {
   	if IsIsolatedKernelRuntime(b.Runtime) {
   		image = DefaultNestedIsolatedDockerImg
   	} else {
   		image = DefaultNestedDockerImage
   	}
   }
   if nesting.Image != nil {
   	image = *nesting.Image
   }
   ```

---

### Step 3（Green）：修改 `internal/sandbox/spec/demand.go`

打开 `internal/sandbox/spec/demand.go`：
1. 在 `SchedulerDemandFor(cfg SandboxConfig)`（原第 `58` 行 `demand.Constraints = MapConstraints(cfg.Constraints)`）替换为：
   ```go
   demand.Constraints = mergeConstraints(implicitSystemConstraints(cfg), MapConstraints(cfg.Constraints))
   ```
2. 在文件末尾新增两个纯函数（仅注入 `runtime` 约束，不绑架 `cpu.nested_virt`）：
   ```go
   func implicitSystemConstraints(cfg SandboxConfig) []wontonsched.Constraint {
   	rt := strings.TrimSpace(cfg.Runtime)
   	switch rt {
   	case DockerRuntime, NerdctlRuntime, KataRuntime, GVisorRuntime:
   		return []wontonsched.Constraint{{
   			LTarget: AttrRuntime,
   			Operand: "set_contains",
   			RTarget: rt,
   		}}
   	default:
   		return nil
   	}
   }

   func mergeConstraints(system, user []wontonsched.Constraint) []wontonsched.Constraint {
   	if len(system) == 0 && len(user) == 0 {
   		return nil
   	}
   	out := make([]wontonsched.Constraint, 0, len(system)+len(user))
   	seen := make(map[wontonsched.Constraint]struct{}, len(system)+len(user))
   	for _, c := range system {
   		if _, dup := seen[c]; dup {
   			continue
   		}
   		seen[c] = struct{}{}
   		out = append(out, c)
   	}
   	for _, c := range user {
   		if _, dup := seen[c]; dup {
   			continue
   		}
   		seen[c] = struct{}{}
   		out = append(out, c)
   	}
   	return out
   }
   ```

---

### Step 4（Verify & Commit Gate）：格式化、全仓回归测试与提交

依次执行以下全部验收门禁，必须 0 报错通过：

```powershell
gofmt -s -w ./internal/sandbox/spec
git diff --exit-code internal/actor/ internal/third_party/wontonsched/
go vet ./...
go test -v -race ./internal/sandbox/spec/... -count=1
go test ./... -count=1
```
