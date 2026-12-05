# 分片 112：服务端异步总线装配、代数防回填 `CachingBackend`、有序停机与 Dapr 集成验收

## 1. 目标与边界

本分片完成 `106`–`111` 在 `internal/server` 与 `internal/cli` 的全链路生产组装，并落地防旧值回填、零假 `404` 的控制面无锁读取缓存（覆盖审查问题 P1-5 & P2-3）：

1. **`sofa server`（`--dev` 单机模式与分布式模式）全链路装配**：
   - 创建 `relay.RelayBus` 与 `relay.NewDaprPublisher(cpClientProvider, daprhost.PubSubComponentName)`，在内部 Dapr 服务（`RegisterInternal`）上挂载两条内部订阅路由：
     - `protocol.TopicActorBus`（`"sofa.actor.bus"`，路由 `"/pubsub/sofa-actor-bus"`）
     - `protocol.TopicActorWake`（`"sofa.actor.wake"`，路由 `"/pubsub/sofa-actor-wake"`）
   - 将 `RelayPublisher` 统一注入 `NodeActor`、`MergeActor`、`ProcessRegistryActor`、`RunActor` 与 `OperatorActor`；
   - 将 `run.NewDefaultTaskDispatcher` 注入 `RunActor`，将锁外并发 `ProbeDispatcher` 注入 `ProcessRegistryActor`。
2. **带单调代数 `gen` 防旧值回填的 `CachingBackend` 与读穿透兜底（`internal/server`）**：
   - 完整实现 `Backend` 接口全部 **21 个方法**的装饰器 `NewCachingBackend(inner Backend, opts StateCacheOptions)`；
   - 对 `GetRunState(ctx, runID)` 实现 **`singleflight` 并发回源合并（`WithoutCancel` 隔离） + per-run 单调递增代数 `gen uint64` 防旧终态回填 + 双档 TTL 内存缓存**（活跃态 `2s`、终态 `30s`、深拷贝隔离）；
   - **三路精准失效（高命中率 + 零假 `404`）**：
     1. 写接口执行前后同步调用 `InvalidateRun(runID)`；
     2. 在 `ws_hub.go` 的 `registerPubSubHandlers` 中收到 `sofa.run.events` 时第一时间调用 `InvalidateRun(runID)`（**绝不在高频 `sofa-events` 工具日志上刷掉缓存**）；
     3. 在 `handlers.go` 的 `handleGetNode`、`handlePostBoardMessage` 与 `findArtifactInRun` 中，若首次 `GetRunState` 未查到目标节点或产物 ID，主动调用一次 `InvalidateRun(runID)` 穿透回源重试！
3. **无损排空的优雅停机序列（`Server.StopPublic`）与真实 Dapr 并发集成测试**：
   - 为 `Server` 增补 `StopPublic(ctx)` 方法（仅先关闭公网 HTTP 入口，保留内部 Actor 回调服务存活），使后台 `WorkerDaemon`、`TaskDispatcher`、`ProbeDispatcher` 与 `RelayBus` 在内部 Actor 服务关停前干净完成全部在途回调！

**前置依赖**：`107`, `108`, `108b`, `109`, `110`, `111`。

---

## 2. 涉及包与文件清单（严格限定 6 个文件）

- `internal/server/state_cache.go`（新增：`CachingBackend`、`CacheInvalidator` 接口、代数 `gen` 防回填、`singleflight` 隔离与深拷贝）
- `internal/server/state_cache_test.go`（新增：`singleflight` 防取消传染、并发写失效代数防旧 `SUCCEEDED` 回填锁死 30s、读未命中节点/产物穿透重试单测）
- `internal/server/ws_hub.go`（在 `registerPubSubHandlers` 处理 `sofa.run.events` 时先触发缓存失效再广播 WS）
- `internal/server/handlers.go` & `internal/server/server.go`（`handleGetNode` / `handlePostBoardMessage` / `findArtifactInRun` 未命中穿透重试；`Server` 新增 `StopPublic(ctx)`）
- `internal/cli/server_cmd.go`（`--dev` 与分布式统一装配 `RelayBus`、`TaskDispatcher`、`ProbeDispatcher`、`CachingBackend` 及五段式优雅停机）
- `internal/server/server_integration_test.go`（新增真实 `daprd` 下多分支流式合并 + 慢 Git 桩 + 高频 `GET /api/v1/runs/{id}` 低延迟零死锁集成测试）

> **严禁越界修改**：本分片严禁修改前端 `web/` 代码！

---

## 3. 保姆级实现细则与防坑约束

### 3.1 `CachingBackend` 代数防回填与 21 方法完整契约（`state_cache.go`）

1. **接口完整性校验**：
   - 编译期断言 `var _ Backend = (*CachingBackend)(nil)`，完整代理 `handlers.go` 中 `Backend` 接口的全部 **21 个方法**；
   - 定义可选接口 `type RunCacheInvalidator interface { InvalidateRun(runID string) }` 供 `Server` 类型断言调用（这样既不破坏现有 `memBackend` 测试桩，又无需修改 `Backend` 主签名！）。
2. **解决 Cache-Aside 旧终态回填竞态的 `gen uint64` 算法（核心防坑点！）**：
   - **竞态场景**：读请求 A 在 `t=0` 未命中发起回源读到旧 `SUCCEEDED`；`t=2ms` `RerunNode` 调用 `InvalidateRun`（此时缓存尚空）；`t=3ms` 请求 A 返回若盲目写入缓存，会把已重跑的 Run 锁死在旧 `SUCCEEDED` 达 `30s`！
   - **精确实现**：
     ```go
     // CachingBackend 内部维护：
     // mu      sync.Mutex
     // entries map[string]cachedRunEntry // {resp *run.GetRunStateResp, expiresAt time.Time}
     // gens    map[string]uint64         // 单调递增失效代数
     // sf      singleflight.Group

     func (c *CachingBackend) InvalidateRun(runID string) {
         runID = strings.TrimSpace(runID)
         if runID == "" {
             return
         }
         c.mu.Lock()
         c.gens[runID]++
         delete(c.entries, runID)
         c.mu.Unlock()
         c.sf.Forget(runID)
     }
     ```
   - 在 `GetRunState(ctx, runID)` 未命中缓存准备进入 `sf.DoChan(runID, ...)` 时：
     1. 在 `sf` 闭包启动瞬间先加 `c.mu.Lock()` 读取 **`fetchGen := c.gens[runID]`** 后解锁；
     2. 使用 **`fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), protocol.DefaultStepRPCTimeout)`** 调用 `c.inner.GetRunState(fetchCtx, runID)`（防止单个早退客户端取消 `ctx` 连坐中断同批其余请求！）；
     3. 回源成功拿到 `resp` 后，加 `c.mu.Lock()`：**当且仅当 `c.gens[runID] == fetchGen` 时**，才计算 TTL（`isTerminal(resp.Status)` 用 `TerminalTTL = 30s`，否则 `ActiveTTL = 2s`，超出 `MaxEntries = 512` 淘汰最早过期项）并将深拷贝副本存入 `c.entries[runID]`；若 `c.gens[runID] != fetchGen`（说明回源途中发生过写操作或 PubSub 失效！），**放弃写入缓存**；
     4. 外层等待 `select { case res := <-ch: return cloneGetRunStateResp(res.Val), res.Err case <-ctx.Done(): return nil, ctx.Err() }`（每次对外返回均深拷贝，严防 `?reveal_sensitive=true` 或脱敏逻辑互相污染！）。
3. **写接口双端失效**：
   - 在 `StartRun(req.RunID)`、`PauseRun(runID)`、`ResumeRun(runID)`、`DeleteRun(runID)`、`RerunNode(runID)`、`EnqueueInterjection(runID)`、`SubmitDecision(runID)`、`DeleteRunScope(runID)` 执行后（含 `defer c.InvalidateRun(runID)`）强制失效对应 `runID`。

### 3.2 `ws_hub.go` 事件联动与 `handlers.go` 查无目标二次穿透

1. **`ws_hub.go`（`registerPubSubHandlers`，约 L247）**：
   - 当 `topic == run.DefaultRunEventsTopic`（`"sofa.run.events"`）时，从 `e.RawData` 解析 `struct { RunID string `json:"run_id"` }`，若 `RunID != ""` **先调用 `s.invalidateRunCache(runID)`，再调用 `s.hub.HandlePubSubEvent(...)`**（确保前端收到 WS 立即拉取 REST 时缓存必已更新）；
   - **`topic == daemon.EventsTopic`（`"sofa-events"`）严禁调用 `invalidateRunCache`**，保护高并发流式会话下的读缓存命中率！
2. **`handlers.go` 未命中穿透重试辅助 `s.getRunStateWithRetryOnMiss(ctx, runID, pred func(*run.GetRunStateResp) bool)`**：
   - 首次调用 `s.cfg.Backend.GetRunState(ctx, runID)`：若 `pred(st) == true` 直接返回；
   - 若 `pred(st) == false` 且 `inv, ok := s.cfg.Backend.(RunCacheInvalidator); ok`：调用 `inv.InvalidateRun(runID)` 后再调一次 `s.cfg.Backend.GetRunState(ctx, runID)` 返回！
   - 将该辅助应用于 `handleGetNode`（`findNodeSummary(st, canonical) != nil`）、`handlePostBoardMessage`（目标节点存在）与 `findArtifactInRun`（目标 `artifactID` 存在），彻底杜绝极端 PubSub 延迟窗口内的假 `404`！

### 3.3 `Server.StopPublic` 与五段式无损优雅停机（`server.go` & `server_cmd.go`）

1. 在 `internal/server/server.go` 为 `*Server` 新增幂等方法 `StopPublic(ctx context.Context) error`：
   - 仅优雅关闭公网 `s.publicHTTP` 与客户端 WebSocket `s.hub.Close()`，**保持 `s.internalHTTP` / `s.internalSvc`（承载 Actor RPC 与 PubSub 回调）继续运行**；随后调用的 `s.Stop(ctx)` 对已关闭的 `publicHTTP` 自动跳过，最后关闭 `internalHTTP`。
2. 在 `internal/cli/server_cmd.go`（`runDevServer` 与 `runDistributedServer`）严格执行**五段式停机顺序**：
   1. `srv.StopPublic(shutCtx)`（切断外部新 HTTP/WS 请求）；
   2. `wd.Stop(shutCtx)`（仅 `--dev` 模式：停止内嵌 Worker 守护进程，让其完成最后汇报）；
   3. `taskDispatcher.Shutdown(shutCtx)`、`probeDispatcher.Shutdown(shutCtx)`、`relayBus.Shutdown(shutCtx)`（排空所有在途 Git / After / Probe / Outbox 回调，此时内部 Actor 服务仍存活，所有 `OnGitTaskResult` / `AckOutbox` 均能正常落盘！）；
   4. `srv.Stop(shutCtx)`（关闭内部 Actor HTTP 服务）；
   5. `daprClient.Close()` / `mgr.Stop(shutCtx)`（关闭 `daprd` Sidecar）。
3. **安全隔离校验**：`/pubsub/sofa-actor-bus` 与 `/pubsub/sofa-actor-wake` 严格仅注册在内部 `svc`（`InternalAddr`）上，公网 `PublicHandler` 访问上述路径必须返回 `404`。

---

## 4. 必测 TDD Red → Green 用例清单

1. **`internal/server/state_cache_test.go`**：
   - `TestCachingBackend_GenerationGuardPreventsStaleTerminalPopulateAfterInvalidate`：请求 A 回源阻塞在读取旧 `SUCCEEDED` 途中，并发触发 `RerunNode`（调用 `InvalidateRun` 使后端变为 `RUNNING`），放行请求 A 返回旧 `SUCCEEDED` 后，立即发起请求 B，断言请求 B **不会命中被污染的 30s 缓存**，而是回源拿到最新 `RUNNING`！
   - `TestCachingBackend_SingleflightIsolatesCallerCancellation`：验证取消首个并发调用方的 `ctx` 不会连坐中断共享回源。
   - `TestServer_GetNodeAndArtifactRetryOnStaleCacheMiss`：缓存中暂存不含新展开子节点的旧快照，后端已含新子节点，请求 `GET /api/v1/runs/{id}/nodes/{new_child}` 断言自动穿透刷新返回 `200 OK`（零假 `404`）。
2. **`internal/server/server_integration_test.go`（`//go:build integration`）**：
   - `TestDaprServer_AsyncActorBusStreamingMergeZeroDeadlockAndFastReads`：在真实 `daprd` + SQLite 下运行多节点 `dynamic_worker -> merge` 工作流，合并期间循环并发调用 `GET /api/v1/runs/{id}`，断言全程单次响应 `< 200ms`（缓存命中 `< 5ms`）、Run 顺利 `SUCCEEDED`、全部 Actor 发件箱清零且停机零报错。
