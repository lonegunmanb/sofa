# 阶段十八（Stage 18）开发总纲：`nib` 一键拆仓就绪与共享集群版本化插件体系（`299a`–`305`，共 12 片）

> **总体设计真源**：[nib-extraction-readiness-and-versioned-plugins-design.md](./nib-extraction-readiness-and-versioned-plugins-design.md)
> **重要约束（NON-NEGOTIABLE）**：
> - **本阶段不执行物理拆仓**：`nib/` 继续保留在 `sofa` monorepo 中演进，不拆分外部 Git 仓库。
> - **阶段目标**：
>   - **Track A（`299a`–`302`，7 片）**：实现 `nib/` 零阻塞一键拆仓就绪态（`cmd/nib` 迁入 `nib/cmd/nib` 并以通用 `--host-helper-plugin` 解耦 Git、清零 16 个 `monorepoOnlyTests`、清空 4 处领域词冻结残留、`brand` 默认切向 `DefaultNib()`、收敛兼容字面量、完善 `verify-nib-standalone.go` 零跳过全量验收）。达成后，未来随时可将 `nib/` 整树切出，`sofa` 仅需修改 `go.mod` 与 import 路径。
>   - **Track B（`303a`–`305`，5 片）**：面向“`sofa`、`r42` 共享同一 `nib` 集群”愿景，建设跨平台摘要锁定的通用插件安装器 `nib/plugin/installer`、`ProcessRegistryActor` 动态源调度、租户隔离动态插件进程池、`sofa` HCL 声明式版本锁定（`executors.lock.json`）与多版本共存安全 E2E。
> - 全部 12 片均通过 `slice-sizing` SWU 量化门禁（最高 `SWU=11 <= 12`），且 **零 TLA+ 状态机改动**。本目录全部 14 份文档（总体设计 + 总纲 + 12 片微蓝图）已经过独立对抗审查（Hostile Design Critic + Implementation Readiness Auditor）两轮辩论与修订，均达成 `VERDICT: APPROVED`。

---

## 一、 Stage 18 实施铁律

1. **死守 `[NIB001]`–`[NIB003]`、`nib/model` 零外部依赖与 `hookspurity`**：`nib/cmd/nib` 迁入后受 `cmd/nibboundary ./nib/...` 管辖；`nib/model` 严格仅导入 Go 标准库；`nib/actor/registry/domain` 保持 100% `hookspurity` 纯函数。
2. **禁止在 `nib` 中引入业务概念**：`nib` 只认识通用 `HostHelper`、`model.PluginRef`、`ExecutorSource` 与 `brand.DefaultNib()`，绝不引入 Git、`sofa`、`r42` 专属逻辑。
3. **版本解析与执行验签严格分离**：浮动 semver 仅在 `sofa init` 解析锁定并写入多平台 `executors.lock.json`；`nib worker` 仅认规范化白名单（路径段边界 `/` 匹配）+ 本机 `GOOS_GOARCH` 的 `SHA256`（含缓存命中复验，Fail-Closed）。
4. **Secret 与 HostHelper 安全隔离**：外部 `HostHelper` 仅通过 `stdin` 单次传递授权 secret，使用固定子命令约定 `<binary> host-helper <helper-name>`（严禁从任务接收任意 `Args`），通过 POSIX 进程组 / Windows Job Object 回收整棵进程树，并拦截 `LD_PRELOAD`/`DYLD_*`/`PATH` 等危险返回环境变量。
5. **函数复杂度与质量门禁**：所有新增/修改生产函数满足 `funlen <= 80`、`gocognit <= 30`，通过 `go run ./scripts/check-go-quality.go`。

---

## 二、 依赖拓扑图

```mermaid
flowchart TB
    subgraph TA["Track A: nib 一键拆仓零阻塞就绪 (299a–302, 7片)"]
        A1["299a\n通用外部 HostHelper 协议\n& sofa-executor 子命令"]
        A2["299b\ncmd/nib -> nib/cmd/nib\n移除 Git 硬编码依赖"]
        A3["300\n清零 16 个 monorepoOnlyTests"]
        A4["301a\n清空 4 处领域词冻结残留"]
        A5["301b\nDefaultNib 默认回退\n与 sofa 入口显式注入"]
        A6["301c\nFrozenCompat 字面量收敛"]
        A7["302\nProto 对齐、README 刷新\n与独立拆仓零跳过总门禁"]
        A1 --> A2 --> A3 --> A7
        A4 --> A5 --> A6 --> A7
    end

    subgraph TB["Track B: 共享集群版本化插件体系 (303a–305, 5片)"]
        B1["303a\nmodel.PluginRef (多平台)\n& nib/plugin/installer"]
        B2["303b\nTaskSpec.ExecutorRef 与\nRegistry 动态源调度"]
        B3["303c\nWorker 租户隔离进程池\n& 分级白名单 Resolver"]
        B4["304\nsofa HCL 声明式版本配置\n& executors.lock.json"]
        B5["305\n共享集群多版本共存与\n安全拒止全栈 E2E"]
        B1 --> B2 --> B3 --> B4 --> B5
    end

    A2 --> B3
    A7 --> B5
```

---

## 三、 全量 12 切片 SWU 量化预算索引表（`299a`–`305`）

### Track A：`nib` 一键拆仓零阻塞就绪（`299a`–`302`，7 片）

| 切片 | 蓝图文档 | C | B | L | S | G | SWU | 等级 | 前置依赖 |
| :---: | :--- | :-: | :-: | :-: | :-: | :-: | :-: | :-: | :---: |
| **`299a`** | [299a-external-host-helper-protocol-and-sofa-subcmd.md](./299a-external-host-helper-protocol-and-sofa-subcmd.md) | 3 | 2 | 1 | 3 | 0 | **9** | M | 无 |
| **`299b`** | [299b-move-cmd-nib-into-nib-and-decouple-git.md](./299b-move-cmd-nib-into-nib-and-decouple-git.md) | 2 | 2 | 3 | 2 | 2 | **11** | M | `299a` |
| **`300`** | [300-eliminate-monorepo-only-standalone-tests.md](./300-eliminate-monorepo-only-standalone-tests.md) | 4 | 1 | 0 | 2 | 2 | **9** | M | `299b` |
| **`301a`** | [301a-purge-frozen-domain-residue-from-nib.md](./301a-purge-frozen-domain-residue-from-nib.md) | 3 | 2 | 1 | 2 | 0 | **8** | S | 无 |
| **`301b`** | [301b-default-nib-brand-and-sofa-injection.md](./301b-default-nib-brand-and-sofa-injection.md) | 2 | 2 | 1 | 2 | 0 | **7** | S | `301a` |
| **`301c`** | [301c-converge-frozen-compat-literals.md](./301c-converge-frozen-compat-literals.md) | 3 | 2 | 3 | 2 | 0 | **10** | M | `301b` |
| **`302`** | [302-proto-alignment-readme-and-zero-skip-extraction-gate.md](./302-proto-alignment-readme-and-zero-skip-extraction-gate.md) | 3 | 1 | 0 | 1 | 2 | **7** | S | `300`, `301c` |

### Track B：共享集群声明式版本化插件体系（`303a`–`305`，5 片）

| 切片 | 蓝图文档 | C | B | L | S | G | SWU | 等级 | 前置依赖 |
| :---: | :--- | :-: | :-: | :-: | :-: | :-: | :-: | :-: | :---: |
| **`303a`** | [303a-generic-plugin-installer-and-trust-cache.md](./303a-generic-plugin-installer-and-trust-cache.md) | 3 | 2 | 1 | 3 | 0 | **9** | M | 无 |
| **`303b`** | [303b-executor-ref-and-registry-dynamic-scheduling.md](./303b-executor-ref-and-registry-dynamic-scheduling.md) | 3 | 2 | 1 | 2 | 0 | **8** | S | `303a` |
| **`303c`** | [303c-versioned-worker-resolvers-and-tenant-pool.md](./303c-versioned-worker-resolvers-and-tenant-pool.md) | 3 | 3 | 1 | 4 | 0 | **11** | M | `299b`, `303b` |
| **`304`** | [304-sofa-hcl-required-executors-and-lockfile.md](./304-sofa-hcl-required-executors-and-lockfile.md) | 3 | 2 | 1 | 2 | 0 | **8** | S | `303c` |
| **`305`** | [305-shared-cluster-multi-version-security-e2e.md](./305-shared-cluster-multi-version-security-e2e.md) | 2 | 2 | 0 | 3 | 2 | **9** | M | `302`, `304` |
