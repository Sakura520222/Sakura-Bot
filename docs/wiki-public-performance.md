# 公开 Wiki 性能与可见性验证

对应 [#161](https://github.com/Sakura520222/Sakura-Bot/issues/161)。浏览器用合成公开数据及实际生产构建，SQL 用独立 MySQL 8.4.10。生产数据和账号未参与测试。

## 浏览器

2026-11-13，Windows Chrome，1440 × 950 桌面及 Pixel 7 模拟器。移动端使用 150 ms RTT、200 KB/s 下行、90 KB/s 上行和 4 倍 CPU 降速。每组 3 次独立冷访问，表中为中位数。原版取 `4736cca`。

| 指标 | 桌面原版 | 桌面改造后 | 模拟 4G 原版 | 模拟 4G 改造后 |
| --- | ---: | ---: | ---: | ---: |
| 首页 LCP | 256 ms | 144 ms | 3,904 ms | 1,700 ms |
| 首页 CLS | 0 | 0 | 0 | 0 |
| 首页文档 TTFB | 0.7 ms | 0.8 ms | 150.2 ms | 150.1 ms |
| 首页资源请求 | 18 | 19 | 18 | 19 |
| 首页脚本 gzip 传输 | 438.2 KB | 79.6 KB | 438.2 KB | 79.6 KB |
| 打开文章至标题可见 | 275 ms | 84 ms | 960 ms | 924 ms |
| 返回首页至标题可见 | 207 ms | 13 ms | 246 ms | 83 ms |

脚本记录 Event Timing 单次交互样本。真机 INP p75、线上 Core Web Vitals 和生产 API 时延仍需部署后测量。

240 条移动端测试中，信息流发出 12 次分页请求，达到终点时有 40 张卡片挂载。测试还覆盖返回原位置、搜索高亮、频道入口、时间轴、画像图表、图谱抽屉、文章深链、按需来源、图片预览、本机收藏和深色模式。

```sh
npm --prefix web ci
npm --prefix web exec -- playwright-core install chromium
npm --prefix web run build
npm --prefix web run test:wiki:browser
```

也可用 `CHROME_PATH` 指向已安装的 Chrome。设定 `WIKI_BASELINE_DIST` 为原版构建目录即可运行前后对比。设定 `WIKI_RESULTS_DIR` 可保存 JSON 和桌面、手机截图。

## 数据库

8 个频道，共 8,008 条当前快照条目，均带公开证据。每次返回 20 条。改造后的实测结果如下。

| 读取 | MySQL 中位时延 | Reader 中位时延 | Reader p95 样本 | JSON |
| --- | ---: | ---: | ---: | ---: |
| 最新 | 3.6 ms | 4.7 ms | 7.1 ms | 14.7 KB |
| 推荐 | 233.0 ms | 233.7 ms | 285.3 ms | 17.0 KB |
| 关键词搜索 | 197.4 ms | 198.1 ms | 224.3 ms | 14.7 KB |

最新流的 `EXPLAIN ANALYZE` 走 `wiki_feed_latest`，首批读取 21 个候选修订。推荐和关键词搜索先按当前发布版本连接，扫描并排序这组测试的 8,008 条候选，之后仅读取当批卡片字段。关键词搜索保留已有的中文子串、别名召回和标题加权。性能随可见快照大小、查询选择性和真实证据分布变化。

基准脚本属于 Python 旧版工具链，随旧源码归档在 `legacy/python` 分支（`tests/wiki/benchmark_public_reads.py`）。其结论仍适用于当前 Go 版本的公开 Wiki 查询路径；需要重跑时可在该归档分支检出脚本，对同一套 SQL 形态计时。

## 缓存边界

匿名成功响应使用私有条件缓存。每次条件请求重新核对当前发布、频道状态、主题和证据，随后才决定是否返回 304。匿名错误和管理接口使用 `no-store`。Wiki 客户端保留短期内存缓存和在途去重，页面可见时每 30 秒及切回前台检查可见性版本。检查到版本变化便清除受影响的内容。离线时内存只能展示最近一次成功读取的内容，无法感知离线期间的撤回。搜索词建议保存在当前标签会话，收藏只保存本机条目标识。

## `/api/public/wiki/channels` 服务端缓存与覆盖索引

线上 MySQL 8.4.10（128 MiB InnoDB 缓冲池，6 个公开频道、约 15,244 个当前发布快照候选词条）的只读观测显示，频道列表冷查询耗时约 8–10 秒（一次只读 `EXPLAIN ANALYZE` 约 9.16 秒，其中 `wiki_page_revisions` 主键查找约 4.0 秒）。针对该入口实施两项互补优化，分别降低冷查询成本与消除热请求重复聚合，同时完整保留 `VisibleSQL` 实时撤回语义与精确 `page_count`：

### 1. 服务端结果缓存与失效契约

- **适用范围**：仅缓存 `GET/HEAD /api/public/wiki/channels`（`PublicReader.Channels` / `ChannelsPayload`），不扩大到 `sitemap`、`search`、`timeline` 或带随机 seed 的 `recommended` 推荐流。
- **每次请求强校验**：每次请求（包括带 `If-None-Match` 的条件请求）都先对 `wiki_channels` 执行单表轻量状态查询，按 MySQL 自身时钟（`UTC_TIMESTAMP(6)`）实时判定 `ChannelVisibleSQL`，并对所有可见频道的 `id`、`title`、`username`、`coverage`、`updated_at`、`published_revision`、`source_generation`、`JSON_EXTRACT(config, '$.hidden_topics')` 及排序字段计算 SHA-256 状态指纹。
- **写路径失效信号审计与补齐**：
  - 发布、回滚与单页修订发布：同事务更新 `published_revision` 与 `updated_at`；撤回/清空同事务置 `published_revision=NULL` 或下线频道。
  - 频道启停、转私有、隐藏主题配置：`ConfigureChannel` 在同事务更新 `enabled`、`public`、`config`（及 `source_generation`）。
  - 访问核验过期与吊销：`verified_until > UTC_TIMESTAMP(6)` 每次请求由 MySQL 时钟直接判断，无需等待下次写入；`RegisterChannel`、`invalidateAccess`、`flushOutbox` 对 `access_verified`、`verified_until`、`title`、`username` 的修改直接反映在状态指纹中。
  - 页面隐藏/显示、修订拒绝、来源删除/隐藏/修改与图片父帖失效：均在同一写事务中递增 `wiki_channels.source_generation`。
  - 本次审计补齐的两处写路径（均已抽取为独立函数并有 MySQL 回归用例 `TestWikiChannelsInvalidationBumpsOnExclusionAndTopicChange`）：
    - `updateAlbumPageMetaTx`（由 `Knowledge.ApplyAlbum` 调用）：已发布词条的 `topic` 参与 `hidden_topics` 判定，主题一旦变化就在同事务递增 `source_generation`。判定只比较新旧主题，主题从空串变为隐藏主题同样算变化；只有当前发布快照里的词条才递增，查询出错时让事务失败而不是悄悄跳过。
    - `excludeUnavailableSourceTx`（由 `Collector.RepairExclusions` 调用）：把取不回的来源标记为排除。是否递增以 `UPDATE ... WHERE excluded=FALSE` 的实际影响行数为准，不依赖事务外更早读到的旧值——期间来源可能已被其他路径恢复，按旧值判断会漏掉递增。先锁频道行再写来源行，与 `PutSource` 保持相同的加锁顺序。
  - 证据级联删除：`PurgeChannel` 同事务清空 `published_revision` 并下线频道，`Knowledge.Prune` 仅清理 `wiki_evidence` 未引用的旧分块。
  - 频道元数据与排序字段（`title`、`username`、`coverage`、`updated_at`）：直接纳入状态指纹，覆盖 `RegisterChannel`、`UpdateCoverage`、`RepairExclusions`、`SetCover` 等写路径。
  - 不需要递增的写入：`CreateCorrection` 与 `ApproveRevision` 只作用于尚未发布的新修订，不影响当前可见集合；`repairPageTitleSeparator` 只改标题与正文，不参与可见性判定。
- **快照一致性、并发去重与失败语义**：
  - 缓存填充在同一个 `REPEATABLE READ` 只读事务与同一个 MySQL `UTC_TIMESTAMP(6)` 刻点下读取版本指纹和聚合结果，并严格挂到快照内读到的版本键下，避免跨快照错绑。
  - 同版本并发请求通过进程内 singleflight 去重；旧查询在途而新撤回已提交时，新请求读取新状态指纹并直接独立计算，不命中也不等待旧版本；有界 LRU 缓存（默认最多 16 项）结合启动序号保护，确保慢旧查询完成后不会覆盖或挤出新版本。
  - 单个调用方取消请求不会中断仍有其他调用方等待的共享查询；当所有等待者均断开时主动取消在途查询，且失败结果永不写入缓存。
  - 状态查询或快照查询失败时直接返回错误（HTTP 500 + `Cache-Control: no-store`），绝不回退旧缓存或错误返回 304。
  - 有效空结果（`[]`）可缓存；返回给调用方的切片、嵌套 `coverage` 与 JSON 字节均做防御性拷贝。
  - 当调用方已位于外部 `WithSnapshot` 事务中，或可见频道数超过安全上限（500）时自动绕过缓存。
- **条件请求（ETag / 304）**：缓存条目保存序列化 JSON 与对应弱 ETag（`W/"<sha256>"`）。命中时完成轻量 DB 状态校验后直接比对 `If-None-Match` 返回 304，彻底跳过逐词条聚合与重复 JSON 编码。

### 2. `wiki_page_revisions` 覆盖索引与在线 DDL 迁移

- **索引定义**：在 `wiki_page_revisions` 上新增复合二级索引 `wiki_revision_visibility(id, channel_id, approved, rejected)`，同时写入 `SchemaStatements`（全新建库）与 `AdditiveAlterStatements`（存量库通过 `Store.Initialize` 幂等追加，忽略 MySQL 1061 重复索引错误，不修改 3.0 版本化迁移、不删表、不重建主键）。
- **索引提示原因**：按 MySQL 的成本模型，「主键取整行」与「覆盖二级索引取一项」的估算成本相近，不能指望优化器一定改选新索引；而只有走新索引才能跳过宽列（`document` JSON 与 `search_text` LONGTEXT）带来的随机页读。因此仅在 `Channels()` 专用的 `channelsJoinSQL` 上使用 `FORCE INDEX (wiki_revision_visibility)`，不影响 `pageJoinSQL` 等需要读取正文的查询，也不改动全局优化器参数。优化器在无提示时的默认选路尚未实测，基准用例会把它一并输出。
- **首次升级启动注意事项**：
  - 追加迁移显式声明 `ALGORITHM=INPLACE, LOCK=NONE`，利用 InnoDB 在线二级索引构建，执行期间允许并发读写 DML。
  - 准备阶段与提交阶段仍各需获取一次短暂的元数据锁（Metadata Lock）；若升级启动时数据库正存在长事务或 10 秒级频道聚合查询，DDL 会等待其释放并短暂阻塞后续涉及该表的元数据锁请求，建议在业务低峰期升级。
  - 构建阶段需要扫描 `wiki_page_revisions` 并在排序缓冲（`innodb_ddl_buffer_size`）与临时空间中构建新索引；在 128 MiB 缓冲池实例上会短暂抬高磁盘读 I/O。`Store.Initialize` 完成前公开 Wiki 接口返回 503；后续重启因触发 1061 幂等跳过，无额外开销。

### 3. 实测基准与验证记录

- **本机验证（Windows / Go 1.27.4，无本地 MySQL 与 CGO race 工具链）**：已运行 `gofmt -l cmd internal`、`go vet ./...`、`go run ./cmd/tenant-sql-lint ./...` 与 `go test ./...`（覆盖缓存命中/未命中、空结果、防御性拷贝、同版本并发去重、在途撤回不等待/不覆盖、调用方取消隔离、状态/快照失败不兜底、HTTP `GET`/`HEAD`/ETag/304/500 语义）。
- **MySQL 8.4.10 执行计划与四组耗时基准（由 CI 或独立测试库执行）**：
  - `go test -v ./internal/wiki -run 'TestWikiRevisionVisibilityIndexMigration|TestPublicChannelsCoveringIndexExplainAndBenchmark|TestPublicChannelsMySQLSnapshotBypass'`
  - `go test -v ./internal/webapi -run TestPublicWikiChannelsMySQLVisibilityAndRevocations`
  - `go test -v ./internal/wiki -run TestWikiChannelsInvalidationBumpsOnExclusionAndTopicChange`：先预热缓存再触发写入，通过公开读取路径的 `page_count` 断言版本标记确实推进，覆盖主题变更、空串变隐藏主题、未发布词条不递增、来源排除翻转与重复排除不递增。
  - `TestPublicChannelsCoveringIndexExplainAndBenchmark` 会使用独立临时库（`MYSQL_TEST_DSN`，绝不连接生产库）校验新库/老库升级幂等性、对比有无覆盖索引的返回结果一致性、验证 `EXPLAIN` 走 `wiki_revision_visibility` + `Using index`，并输出**无缓存基线、加索引后缓存未命中、缓存命中、条件请求（ETag）**四组实测耗时（默认 6 频道 / 600 宽行修订；可通过 `WIKI_BENCH_REVISIONS=15244` 在测试库复现生产规模）。本轮在无本地 MySQL 的环境下尚未采集实机 MySQL 8.4 数值，需在 CI 或预发测试库运行后补充实测数据。

### 4. 本次未解决的慢接口

缓存只作用于 `/api/public/wiki/channels`。线上其余带同一套可见性判定的公开接口仍然很慢，2026-11-24 在生产实例上的只读实测（最大频道约 7,400 个词条）：

| 接口 | 耗时 |
| --- | ---: |
| `/api/public/wiki/channels/{id}/changes` | 16.7 秒 |
| `/api/public/wiki/sitemap?page=N` | 15.7 秒 |
| `/api/public/wiki/channels/{id}/timeline` | 13.1 秒 |
| `/api/public/wiki/channels/{id}` | 10.9 秒 |
| `/api/public/wiki/search?q=…` | 9.5 秒 |
| `/api/public/wiki/channels/{id}/profile` | 9.1 秒 |
| `/api/public/wiki/feed?mode=recommended` | 8 秒 |
| `/api/public/wiki/feed?mode=search` | 4.9 秒 |
| `/api/public/wiki/channels/{id}/graph` | 3.6 秒 |
| `/api/public/wiki/feed?mode=latest`、`/visibility` | 毫秒级 |

这些接口每个请求都要对整个频道的候选词条逐行评估同一条谓词，其中一部分一次要跑两遍（先 `COUNT(*)` 再取当页）。`latest` 快是因为它用 `FORCE INDEX (wiki_feed_latest)` 加 `LIMIT`，只评估约 21 个候选行。

后续可选的方向，都需要先在真实 MySQL 上用 `EXPLAIN` 验证再改：

- 覆盖索引目前只对 `Channels()` 生效。其余接口的宽范围过滤阶段同样只用 `id`、`channel_id`、`approved`、`rejected`，可在确认执行计划后逐个加索引提示。
- 推荐流首页每次请求生成随机 `seed` 排序，并通过游标延续，不能直接缓存响应体；若要加速需要缓存未排序的候选集并在内存里按请求的 `seed` 排序。
- `sitemap` 每页都重算整个可见集合（约 300 页），适合按版本缓存完整列表后在内存里分页。

### 5. InnoDB 缓冲池

生产实例的 `innodb_buffer_pool_size` 是默认的 128 MiB，而 Wiki 相关表的数据加索引接近 800 MiB。一次约 13 秒的频道列表请求期间，`Innodb_buffer_pool_read_requests` 增加约 86.5 万次，`Innodb_buffer_pool_reads` 增加约 6.8 万次，`Innodb_buffer_pool_pages_free` 降到 0，`Innodb_buffer_pool_wait_free` 也在增长。这些是同期的全局计数，不能全部归因于这一个请求，但方向一致：工作集放不进缓冲池，每次请求都在反复换页。

把缓冲池调大不需要改代码，对上面所有接口都有效，应当与本次的代码优化分开评估。缓冲池的实际大小和调整属于部署决策，本文档不给出具体数值。
