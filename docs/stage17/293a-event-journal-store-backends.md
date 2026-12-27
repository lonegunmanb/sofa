# 分片 293a：纯 Go 零 SQLite `EventJournalStore` 存储引擎（`Memory` / `File` JSONL / `Dapr` ETag）

> **上位规范**：执行本分片前必须完整通读 [nib-universal-platform-design.md](./nib-universal-platform-design.md)（§4.4）。
> **所属阶段**：Stage 17 Track C（外部控制器可靠游标事件日志第 1 片：事件日志 DTO、共享环形索引与 `Memory`/`File`/`Dapr` 三后端存储层）
> **前置依赖**：`291a`、`291b`（可并行于存储层实现，合入后由 `293b` 接 HTTP/SSE 与 `293c` 接 Actor 入库）。
> **工作量预算**：`C=3 (journalRing+Memory / File JSONL+Windows安全压缩恢复 / Dapr ETag+3MiB保护), B=1 (Dapr StateStore 边界), L=0 (实测存量修改仅 nib/client/types.go(232 LOC) < 500 LOC；其余均为新建 nib/server/event_journal*.go), S=3 (EventID 幂等与 last_cursor/earliest_cursor/gap 边界、Windows 安全替换与断电半行恢复、Dapr 首次写入/ETag 重试与单事件超限拦截), G=0 => SWU=7`（上限 `<=12`；单文件行子能力 `<=2`；禁止 `*.go` 通配）

---

## 1. 本分片唯一目标与禁区

- **唯一目标**：
  1. **冻结事件日志 DTO 与共享 `journalRing` / `MemoryEventJournalStore`（`nib/client/types.go` + 新建 `nib/server/event_journal.go`）**：
     - 在 `nib/client/types.go` 冻结全部线协议结构体（`nib/server` 直接类型别名复用，零双套漂移）：
       ```go
       type JournalEvent struct {
           Cursor     uint64          `json:"cursor"`
           EventID    string          `json:"event_id"`
           Type       string          `json:"type"`
           Namespace  string          `json:"namespace,omitempty"`
           Service    string          `json:"service,omitempty"`
           OwnerKind  string          `json:"owner_kind,omitempty"`
           OwnerID    string          `json:"owner_id,omitempty"`
           RunID      string          `json:"run_id,omitempty"`
           TaskID     string          `json:"task_id,omitempty"`
           Generation uint64          `json:"generation,omitempty"`
           AdminOnly  bool            `json:"admin_only,omitempty"`
           Timestamp  time.Time       `json:"timestamp"`
           Payload    json.RawMessage `json:"payload,omitempty"`
       }

       type EventFilter struct {
           AfterCursor uint64
           Limit       int
           Namespace   string
           Service     string
           OwnerKind   string
           OwnerID     string
           RunID       string
           TaskID      string
           Types       []string
       }

       type EventGap struct {
           EarliestCursor       uint64 `json:"earliest_cursor"`
           RequestedAfterCursor uint64 `json:"requested_after_cursor"`
       }

       type EventPage struct {
           Events         []JournalEvent `json:"events"`
           NextCursor     uint64         `json:"next_cursor"`
           EarliestCursor uint64         `json:"earliest_cursor"`
           Gap            bool           `json:"gap"`
       }
       ```
     - 在新建 `nib/server/event_journal.go` 定义配置、查询与存储接口：
       ```go
       const (
           DefaultEventJournalMaxEvents = 50000
           DefaultEventJournalMaxAge    = 7 * 24 * time.Hour
           DefaultEventPageLimit        = 100
           MaxEventPageLimit            = 500
       )

       type EventJournalConfig struct {
           MaxEvents       int
           MaxAge          time.Duration
           MaxPayloadBytes int // Dapr 后端默认 3 << 20 (3 MiB)
           Clock           func() time.Time
       }

       type EventJournalQuery struct {
           Filter client.EventFilter
           Allow  func(client.JournalEvent) bool // nil 等价于全放行；ACL 过滤必须在 limit 计数循环内部执行
       }

       type EventJournalStore interface {
           Append(ctx context.Context, ev client.JournalEvent) (stored client.JournalEvent, inserted bool, err error)
           ListAfter(ctx context.Context, query EventJournalQuery) (client.EventPage, error)
           Subscribe() (wakeup <-chan struct{}, unsubscribe func())
           Close() error
       }
       ```
     - **精确 `journalRing` 水位线、去重与缺口数学契约（杜绝差一错误与内存泄漏）**：
       - 使用无歧义水位线 **`lastCursor`**（初始 `0`；每次写入新事件先递增 `lastCursor++` 再赋 `ev.Cursor = lastCursor`）与 **`earliestCursor`**（初始 `0`；首次成功写入时若仍为 `0` 则置 `1`）；
       - **`Append` 精确顺序**：
         1. 规范化并校验 `ev.EventID = strings.TrimSpace(ev.EventID)`、`ev.Type = strings.TrimSpace(ev.Type)`、`ev.Namespace = strings.TrimSpace(ev.Namespace)`（`EventID` 或 `Type` 为空返回参数错误），若 `ev.Timestamp.IsZero()` 默认填 `now.UTC()`；
         2. **先查重后淘汰**：先查 `byEventID[ev.EventID]`，命中直接返回 `(existing, false, nil)`（绝不因先淘汰再插入而为已过期但仍在保留窗口内的 Outbox 重试事件分配重复 Cursor）；
         3. 再对**既有**保留事件执行 `prune(now)`（淘汰超过 `MaxAge` 与腾出 `MaxEvents` 空间），并**同步 `delete(byEventID, evicted.EventID)`** 消除内存泄漏（文档明确去重保证覆盖当前保留窗口 `[MaxEvents, MaxAge]`）；
         4. 写入新事件并更新 `lastCursor` / `earliestCursor`（保证新受理事件绝不会在写入瞬间被自身触发的 `prune` 自淘汰）；
         5. 若发生任意淘汰：若保留队列非空则 `earliestCursor = max(earliestCursor, events[0].Cursor)`；若保留队列清空（全部因 `MaxAge` 过期淘汰）则 `earliestCursor = max(earliestCursor, lastCursor+1)`；
       - **`restore(ev)`（供文件/Dapr 恢复专用）**：按已持久化 `ev.Cursor` 原样恢复（绝不重新编号），若 `r.earliestCursor == 0` 则初始化为 `ev.Cursor`，并更新 `lastCursor = max(lastCursor, ev.Cursor)` 与 `byEventID[ev.EventID]`；
       - **`ListAfter(query)` 精确语义**：
         1. 读路径先按 `now` 执行 `MaxAge` 过期淘汰（同步更新 `earliestCursor` 与 `byEventID`）；
         2. 计算 `gap := earliestCursor > 1 && afterCursor > 0 && afterCursor < earliestCursor-1`（覆盖 6 种边界：全新空日志 `earliest=0 => false`、未淘汰 `earliest=1 => false`、部分淘汰后 `after=earliest-1 => false`、`after < earliest-1 => true`、全量过期清空 `last=3, earliest=4` 时 `after=3 => false` 而 `after=2 => true`、`after=0 => false`）；
         3. 从 `afterCursor` 之后顺序扫描，在循环**内部**同时应用 `Filter` 字段过滤与 `query.Allow(ev)` 权限谓词，收集最多 `limit`（`0` 默认 `100`，上限 `500`）条事件；始终返回非 nil 切片 `[]JournalEvent{}`；
         4. 游标推进：若因触达 `limit` 提前结束则 `NextCursor = matched[len(matched)-1].Cursor`；若扫描至日志末尾则 `NextCursor = max(afterCursor, lastCursor)`（即使全量过期清空或全被跨租户过滤，游标依然单调推进至 `lastCursor`，杜绝死循环重扫或反复 `gap: true`）；
     - 实现内存版 `MemoryEventJournalStore`（含无阻塞 `chan struct{}` 广播唤醒与幂等 `Close()`）。
  2. **实现 Windows/POSIX 安全的纯 Go `FileEventJournalStore`（新建 `nib/server/event_journal_file.go`）**：
     - 持久化格式：JSONL（`0o600` 权限），每条元数据水位线行 `{"_meta":true,"version":1,"earliest_cursor":...,"last_cursor":...}` 与事件行共存；正常 `Append` 在 `s.mu` 下向保持打开的追加句柄 `s.file` 写 1 行 JSON + `s.file.Sync()`（`O(1)` 落盘）；
     - **Windows 安全原子压缩与 POSIX 防失联 inode 顺序（在 `s.mu.Lock()` 下严格执行）**：
       1. 触发阈值：`droppedLines >= max(1000, MaxEvents/4)`；
       2. 在同目录 `os.CreateTemp` 创建 `0o600` 临时文件，写入 `_meta` 水位线行（含当前 `earliest_cursor`/`last_cursor`）+ 全部存活事件行 → `tmp.Sync()` → `tmp.Close()`；
       3. **先关闭并清空当前追加句柄**（`s.file.Close(); s.file = nil`），杜绝 Windows `os.Rename` 因占用句柄报 `ERROR_SHARING_VIOLATION`/`ERROR_ACCESS_DENIED` 与 POSIX 续写已 unlink 旧 inode 的静默丢数；
       4. 通过带退避的有界重试 `rename` 助手（镜像 `nib/blob/rename.go` 处理 Windows 瞬时共享锁）将临时文件原子替换至 `s.path`；
       5. 立即重新打开 `s.file`（`O_CREATE|O_WRONLY|O_APPEND`, `0o600`；若重开失败置 `s.file = nil` 并在下次 `Append` 重试打开）；`Close()` 幂等关闭 `s.file` 并释放订阅者，确保 Windows `t.TempDir()` 清理零报错；
     - **字节偏移精确恢复 `load()`**：
       - 使用带 `4 MiB` 单行上限的 `bufio.Reader`（`ReadBytes('\n')`）逐行读取并记录每条合法 `\n` 结尾行后的精确字节偏移 `lastGoodOffset`；
       - 应用 `_meta` 水位线（取 `max` 保证单调不回退）并用 `ring.restore(ev)` 恢复事件，**绝不重排 Cursor**；
       - 若文件末尾最后一行无 `\n` 或 JSON 残缺（硬断电半行），先关闭只读 fd（或以 `O_RDWR` 打开执行 `f.Truncate(lastGoodOffset)` + `f.Sync()`），容错恢复；若文件**中间**出现损坏 JSON 行则立即报错失败（不静默丢数据）；加载完成后执行一次 `prune(now)`。
  3. **实现分布式 `DaprEventJournalStore`（新建 `nib/server/event_journal_dapr.go`）与全量存储单测（新建 `nib/server/event_journal_store_test.go`）**：
     - 定义可注入的极简 `DaprStateClient` 接口（`GetState(ctx, storeName, key)` 与 `SaveBulkState(ctx, storeName, items...)`），提供基于 `DaprClientProvider` 懒求值的 `DaprStateClientAdapter`（复用 `nib/server/adapters.go` 模式，确保 `cmd/nib/server_cmd.go` `runManagedServer` 在 `mgr.Start()` 之前构造 `Server` 时零 nil 指针崩溃），状态存储组件名固定 `daprhost.StateStoreComponentName`（`"sofa-statestore"`）、键 `"nib:event-journal:v1"`；
     - **首次写入 ETag 与乐观并发重试**：
       - `GetState` 返回空 `Etag == ""`（键尚不存在）时，构造 `daprclient.SetStateItem{Key: key, Value: raw, Etag: nil, Options: &daprclient.StateOptions{Concurrency: daprclient.StateConcurrencyFirstWrite, Consistency: daprclient.StateConsistencyStrong}}`（**严禁传 `&ETag{Value: ""}`**）；键已存在时设置 `Etag: &daprclient.ETag{Value: item.Etag}`；
       - `Append` 最多执行 `8` 轮乐观并发重试（每轮首行检查 `ctx.Err()` 立即中止）：重读最新快照 → 恢复 `journalRing` → 执行 `EventID` 幂等检查（已被并发副本写入则直接返回 `(existing, false, nil)`）→ 追加并按 `MaxEvents`/`MaxAge` 与 **`MaxPayloadBytes`（默认 `3 MiB`）** 裁剪：
         - 裁剪循环严格守卫 **`len(events) > 1`**；若仅剩当前单条新事件仍超过 `MaxPayloadBytes`，直接返回 `ErrEventPayloadTooLarge`（绝不死循环或静默自淘汰）；
       - `ListAfter` 每次读均经 `GetState` 对比缓存 ETag（ETag 未变复用内存副本免重复反序列化，ETag 变化立即加载最新快照，原生支持多副本写入可见性）；
     - 新增 `nib/server/event_journal_store_test.go`：覆盖 `journalRing` 全部 6 种 `earliest_cursor`/`gap` 数学边界、`EventID` 幂等先于淘汰与淘汰释放 `byEventID`、ACL 谓词内嵌于 `limit` 分页与 `NextCursor` 无卡死推进、`FileEventJournalStore` 重启保留 Cursor + 原子压缩后继续写入重启不丢数（Windows 安全）+ 尾部半行截断恢复 vs 中间行损坏报错、`DaprEventJournalStore` 首次写入 `Etag: nil` + 8 轮并发冲突重试 + 多副本读取可见 + 单事件超 `3 MiB` 返回 `ErrEventPayloadTooLarge`。
- **严禁触碰的禁区**：
  - 严禁在 `go.mod` 引入任何 SQLite 或 CGo 依赖；
  - 严禁在 `FileEventJournalStore` 压缩期间持有未关闭的 `s.file` 执行 `os.Rename`；
  - 严禁在本片修改 `nib/server/{server,auth,ws}.go`、`nib/client/{ws,events}.go`、`cmd/nib/server_cmd.go` 或 `TaskActor`（依次由 `293b` 与 `293c` 完成）。

---

## 2. 精确修改文件清单

| 操作 | 相对路径 | 修改范围 |
| :---: | :--- | :--- |
| Modify | `nib/client/types.go` | 冻结 `JournalEvent`、`EventFilter`、`EventGap` 与 `EventPage` 线协议结构体 |
| Create | `nib/server/event_journal.go` | 定义 `EventJournalConfig`/`EventJournalQuery`/`EventJournalStore`、共享 `journalRing`（`lastCursor`/`earliestCursor`/`gap`/去重/内嵌 ACL 分页）与 `MemoryEventJournalStore` |
| Create | `nib/server/event_journal_file.go` | 实现 Windows/POSIX 安全的 `FileEventJournalStore`（`0o600` JSONL、先关后换再重开原子压缩与 `bufio.Reader` 字节偏移断电半行恢复） |
| Create | `nib/server/event_journal_dapr.go` | 实现 `DaprStateClient`/`DaprStateClientAdapter`（懒求值 `DaprClientProvider`）与 `DaprEventJournalStore`（首写 `Etag: nil`、8 轮 ETag 重试、ETag 读缓存与 `3 MiB` 保护） |
| Create | `nib/server/event_journal_store_test.go` | 全量覆盖 `Memory`/`File`/`Dapr` 三后端、`gap` 6 边界、`EventID` 幂等、Windows 压缩重启与 ETag 并发冲突单测 |

---

## 3. 实施要点与验收门禁

1. **零 SQLite、Windows 安全落盘与精确游标铁律**：所有新增/修改生产函数严格满足 `funlen <= 80`、`gocognit <= 30`；严禁引入 SQLite/CGo；水位线统一命名为 `lastCursor`（初始 `0`）与 `earliestCursor`（初始 `0`）；`FileEventJournalStore` 压缩必须严格“先写临时并 Sync → 关旧 `s.file` → 重试 Rename → 重开 `s.file`”；`DaprEventJournalStore` 必须懒求值 `DaprClientProvider`、首写传 `Etag: nil` 并守卫单事件超 `3 MiB` 返回明确错误。
2. **验收命令**：
   - `go test -race ./nib/server/... ./nib/client/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./scripts/check-go-quality.go`
