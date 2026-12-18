# 分片 247：支持 `nib-harness-sdk` 标准 `.whl` 离线注入独立 Python 插件打包流水线

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [stateless-plugin-and-verified-turn-gate-design.md](./stateless-plugin-and-verified-turn-gate-design.md)。
> **所属阶段**：阶段 D（首批打样迁移 — `codex` 与 `claude` 独立化无状态改造）
> **前置依赖**：`241`。
> **工作量预算**：`C=2, B=2, L=2 (install-local-plugins.go 828 + claude/agy build_linux_bundle.py 648 LOC), S=2, G=0 => SWU=8`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在不引入任何 `../../` 相对源码路径黑魔法的前提下，打通 `241` 的 `nib/sdk/python`（`nib-harness-sdk`）向 `claude` 与 `agy` 两个独立 Python 插件构建自包含离线 bundle 的标准 PEP 517 Wheel 流水线：
  1. **支持预构建/传入 `--nib-sdk-wheel`**：升级 `plugins/sofa-harness-claude/scripts/build_linux_bundle.py` 与 `plugins/sofa-harness-agy/scripts/build_linux_bundle.py`（两个插件各自保留自包含打包入口，日后拆成独立仓库时：传 `--nib-sdk-wheel` 用本地 wheel，不传则直接从 PyPI/wheelhouse 安装版本化 `nib-harness-sdk`，插件源码零改动！）；
  2. **同步本地安装器 `scripts/install-local-plugins.go`**：在打包 `claude` 或 `agy`（含 `-host` 与跨平台 Linux 模式、`-skip-claude-sdk` / `-skip-agy-sdk` 快速开发模式）前，先将 `nib/sdk/python` 构建/缓存为标准 `.whl` 并注入插件打包环境的 `_bundled/` site-packages。
- **严禁触碰的禁区**：
  - 严禁破坏 `scripts/install-local-plugins.go` 现有的 `-only`、`-host`、`-skip-agy-sdk`、`-skip-claude-sdk` 参数契约；
  - 本片仅升级打包基础设施，不修改 `claude`（`248`）或 `agy`（`250`）业务源码。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `plugins/sofa-harness-claude/scripts/build_linux_bundle.py` | 支持 `--nib-sdk-wheel` 将 `nib-harness-sdk` 标准 wheel 打入离线 bundle |
| Modify | `plugins/sofa-harness-agy/scripts/build_linux_bundle.py` | 支持 `--nib-sdk-wheel` 将 `nib-harness-sdk` 标准 wheel 打入离线 bundle |
| Modify | `scripts/install-local-plugins.go` | 构建本地 `nib/sdk/python` wheel 并透传给 `claude` 与 `agy` 的 Host/Linux 安装流程 |
| Create | `scripts/plugininstall/python_wheel_test.go` | 验证离线 wheel 构建参数组装、`-only claude,agy` 选择与缓存复用逻辑 |

---

## 3. 核心契约与验收标准

1. **离线自包含验证**：使用 `-skip-claude-sdk` / `-skip-agy-sdk` 在临时目录执行 `go run ./scripts/install-local-plugins.go -host -only claude,agy -plugin-dir <tmp>`，确认生成的 bundle Python 环境可直接 `python -c "import nib_harness_sdk"` 成功且不依赖仓库工作树路径。
2. **质量门禁**：所有新增/修改 Go 函数 `funlen <= 80`、`gocognit <= 30`；`go test ./scripts/plugininstall/...` 与 `go run ./scripts/check-go-quality.go` 全绿。
