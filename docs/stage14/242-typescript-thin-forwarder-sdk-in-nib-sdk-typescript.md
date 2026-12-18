# 分片 242：新建 TypeScript 独立传声筒薄底座 SDK（`nib/sdk/typescript`，包名 `@nib/harness-sdk`）与跨平台参考插件

> **上位规范**：执行本分片前必须完整通读 [README.md](./README.md) 与 [stateless-plugin-and-verified-turn-gate-design.md](./stateless-plugin-and-verified-turn-gate-design.md)。
> **所属阶段**：阶段 C（`nib/sdk/` 三语独立传声筒薄底座 SDK 与 `nib harness verify` 黑盒混沌体检）
> **前置依赖**：`234`。
> **工作量预算**：`C=3, B=2, L=0 (新建独立 npm 包), S=3, G=0 => SWU=8`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  在 `nib/sdk/typescript` 新建可独立发布 npm（`npm pack` `.tgz`）的 TypeScript 官方传声筒薄底座 SDK（包名 `@nib/harness-sdk`）及跨平台可执行参考插件 `echo-harness`：
  1. **`go-plugin` 线协议 100% 精确兼容的 Node AutoMTLS 底座（`src/handshake.ts`）**：
     - 基于 `@grpc/grpc-js` 与 `node:crypto`/`node:tls` 动态生成 **RSA-4096** 服务端自签名 X.509 证书，启用 mTLS 校验客户端 `PLUGIN_CLIENT_CERT`（Node OpenSSL 原生支持 Go `go-plugin` 的 ECDSA P-521 客户端证书）；
     - **严格注册 `grpc.health.v1.Health` 服务名 `"plugin"` 与 `""` -> `SERVING`**（严禁错填 `"agent_harness"`！），并实现 **`/plugin.GRPCController/Shutdown`** RPC 以支持宿主 `Kill()` 无孤儿进程优雅退出；
     - 输出握手单行 `1|1|<unix|tcp>|<addr>|grpc|<unpadded_der_b64>`（**必须 `.replace(/=+$/, "")` 剥离 Base64 末尾 `=` 填充**），写出后立即执行 `scrubPluginEnv()` 并将 `process.stdout.write` 重绑至 `process.stderr.write`；支持 Unix Domain Socket 与容器 `0.0.0.0:<port>` TCP 双模式；
  2. **保序传声筒与动态命名空间（`src/forwarder.ts`、`src/manifest.ts`）**：提供 Promise 链式串行发流的 `TurnForwarder`、单源 FIFO `PipeChannel` + 自动 `FlushRequest -> FlushAck` 屏障、`buildCapabilities` 清单校验器与动态 `HostToolNamespace`；
  3. **跨平台参考插件构建产出（`examples/echo-harness.ts`）**：编译生成 `dist/examples/echo-harness.js` 的同时，生成 POSIX 可执行脚本 `bin/nib-harness-echo` 与 Windows 启动脚本 `bin/nib-harness-echo.cmd`（解决 Windows `exec.Command` 无法直接运行 `.js` shebang 的问题）。
- **严禁触碰的禁区**：
  - 严禁向 `stdout` 泄漏任何非握手文本；严禁在握手 DER Base64 保留 `=` 填充或错填健康检查服务名（铁律 10）；
  - 严禁依赖仓库外层 `web/` 目录的 `node_modules`（`nib/sdk/typescript` 必须拥有自包含 `package.json`）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Create | `nib/sdk/typescript/package.json`、`tsconfig.json` | 定义独立 `@nib/harness-sdk`、`@grpc/grpc-js` 依赖、编译产物与 `vitest` 脚本 |
| Create | `nib/sdk/typescript/proto/nib/harness/v2/harness.proto`（或构建同步脚本） | 自包含打包 `nib.harness.v2` proto 定义以支持 `npm pack` 独立分发 |
| Create | `nib/sdk/typescript/src/handshake.ts` | RSA-4096/P-521 AutoMTLS、`"plugin"` 健康检查、`GRPCController/Shutdown`、无填充 DER 握手与 stdout 重定向 |
| Create | `nib/sdk/typescript/src/manifest.ts`、`src/forwarder.ts`、`src/index.ts` | `BuiltinToolSpec` 校验、动态 `HostToolNamespace`、`PipeChannel` 与 `TurnForwarder` 自动 `FlushAck` |
| Create | `nib/sdk/typescript/examples/echo-harness.ts`、`scripts/gen-bin-wrappers.mjs` | 对接本地 OpenAI 兼容 HTTP SSE 的参考插件及 POSIX + Windows `.cmd` 双平台启动器生成 |
| Create | `nib/sdk/typescript/tests/handshake.test.ts`、`tests/forwarder.test.ts` | 覆盖无 `=` DER Base64、`"plugin"` 健康服务、`GRPCController/Shutdown`、多管道 `FlushAck` 保序与 stdout 防污染 |

---

## 3. 核心契约与验收标准

1. **`go-plugin` 五项线协议逐条单测覆盖**：`handshake.test.ts` 显式断言①握手行第 6 字段正则匹配 `/^[A-Za-z0-9+/]+$/`（零 `=` 号）；②`Health.Check({service: "plugin"})` 返回 `SERVING`；③调用 `GRPCController/Shutdown` 正常关闭服务；④`NIB_HARNESS_PLUGIN` 与 `PLUGIN_*` 从 `process.env` 消失。
2. **独立打包自检**：在 `nib/sdk/typescript` 下执行 `npm test`、`npm run build` 与 `npm pack --dry-run` 全绿，且生成 `bin/nib-harness-echo` 与 `bin/nib-harness-echo.cmd`。
