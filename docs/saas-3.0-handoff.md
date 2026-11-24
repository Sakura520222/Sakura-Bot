# Sakura-Bot 3.0 SaaS 化实施进度与工作交接记录

> **权威架构总纲：** [Sakura-Bot 3.0 Architecture RFC.md](./Sakura-Bot%203.0%20Architecture%20RFC.md)（Draft 2.2）  
> **实施分支：** `feat/saas-3.0`（基于 `main` v2.6.4 `8610ce0` 切出）  
> **最后更新：** 2026-11-24  

---

## 1. 总体路线图状态总览

| 阶段 | 目标摘要 | 当前状态 | 关键里程碑 / 备注 |
|---|---|---|---|
| **P0** | 架构地基与现有顽疾先行治理（DB 迁移框架、规范 `telegram_chat_id`、`Tenant/Community/ManagedChat` + `ScopedDB` + SQL Linter、`configstore` + 本地配置导入、4 语种 `ctx` i18n、WebUI 核心减负） | 🟡 **进行中（核心地基与 WebUI 减负已落地，待全量接入业务层与 MySQL 真实快照升版验证）** | 已完成 M0.1 ~ M0.5，见第 2 节明细 |
| **P1** | 双栈统一身份认证、封堵 CORS/反代安全漏洞、`/api/v1/*` 契约、`ObjectStorage` + 信封加密、拆除 `sakura-main`/`sakura-qa` 回环耦合、Webhook + 防噪声邻居限流 | ⬜ 待启动 | 依赖 P0 收口验收 |
| **P2** | SaaS 商业化 MVP（LLM 扩展 Usage + 断流估算、无单次 Token 硬截断、在途敞口保护 + 幂等账本、BYOK SSRF 分模式校验、Plans/PaymentProvider） | ⬜ 待启动 | 依赖 P1 认证与隔离 |
| **P3** | 多副本 `VectorStore`（Qdrant / 分区 SQLite）、三层知识网络、Custom Bot、独立 `sakura-worker` + UserBot 托管池/Edge Relay、三模式转发同步 | ⬜ 待启动 | — |
| **P4** | 持久化 Outbox（`SKIP LOCKED` + 分区锁保序）、AI Agent Runtime + Policy Engine、可视化 Workflow Engine | ⬜ 待启动 | — |
| **P5** | 开放公开注册、外部 REST API / Webhook、跨频道知识图谱裁剪、数据导出与租户彻底注销、全链路压测与安全审计 | ⬜ 待启动 | — |

---

## 2. 本阶段已完成工作（P0 阶段性交付：M0.1 ~ M0.5）

### M0.1 数据库迁移框架与连接池/严格模式治理
- **版本化迁移执行器**（`internal/infrastructure/database/migrations.go`）：
  - 引入 `schema_migrations(version, name, checksum, applied_at, duration_ms)` 表。
  - MySQL 下自动通过 `GET_LOCK('sakura_schema_migration', 30)` 获取分布式迁移锁，防多实例并发冲突。
  - 自动计算并校验 SHA-256 校验和，拦截已应用迁移的漂移篡改。
  - 注册阶段强拦截破坏性 DDL（默认禁止 `DROP TABLE` 与 `SET SESSION sql_mode = ''`）。
  - 提供 `ColumnExists` / `TableExists` / `IndexExists` / `EnsureColumn` / `EnsureIndex` 等幂等 Expand 阶段辅助函数。
- **时间有序 UUIDv7**（`internal/infrastructure/database/uuidv7.go`）：
  - 实现符合 RFC 9562 的单调递增 UUIDv7 生成器（`NewUUIDv7Hex()` / `NewUUIDv7()`），适配 `CHAR(32) ascii_bin` 与 InnoDB B+ 树顺序写。
- **存量 DB 层顽疾修复**：
  - `internal/db/schema.go`：彻底移除 `SET SESSION sql_mode = ''`，保持严格模式执行建表 DDL。
  - `internal/db/migrations.go`：彻底移除 `DROP TABLE IF EXISTS forwarded_messages`，改为非破坏性幂等 `ALTER TABLE ADD COLUMN` 扩列。
  - `internal/db/pool.go` & `internal/config/env.go`：废除硬编码 `maxOpenConns = 6`，支持 `MYSQL_QA_POOL_SIZE` / `MYSQL_QA_POOL_IDLE` / `MYSQL_POOL_SIZE` / `MYSQL_MAX_OVERFLOW` / `MYSQL_CONN_MAX_LIFETIME_SEC` / `MYSQL_CONN_MAX_IDLE_SEC` 参数化配置；接入 `RunVersionedMigrations` 并暴露 `ScopedDB()` / `PlatformDB()`。

### M0.2 多租户核心模型、`telegram_chat_id` 归一化、`ScopedDB` 与 SQL 静态门禁
- **纯领域层**（`internal/platform/tenant/`，零 DB 依赖，避免循环导入）：
  - `context.go`：`TenantContext`（`TenantID` / `CommunityID` / `ActorID` / `Roles` / `Locale` / `TraceID`）、`RequireTenantID` Fail-Closed 强校验、`DefaultSelfHostedContext`。
  - `model.go`：`Tenant`、`Community`、`ManagedChat`、`ExternalSourceChat`、确定性默认自部署 ID（`DefaultTenantID` / `DefaultCommunityID`）及标准角色常量。
  - `chat_id.go`：统一规范带符号 `BIGINT` 解析与历史清洗工具（`ToCanonicalChannelID`、`ParseTelegramChatID`、`ExtractUsernameAlias`、`LoadPeerLookupFromFile`、`NormalizeLegacyChannels`），兼容无 `-100` 正整数、`t.me/c/...`、混合 URL 与 `*.peers.json` 离线映射。
- **租户强约束句柄**（`internal/infrastructure/database/scoped.go`）：
  - `ScopedDB` / `TenantTx`：每次查询/写入/事务强制校验 `TenantContext`，并在运行时检查 SQL 是否包含 `tenant_id`（缺失即 Fail-Closed 拒绝），且防跨租户复用同一事务。
  - `PlatformDB`：显式白名单化的平台跨租户句柄，供认证、防抢注与 Webhook 路由使用。
- **租户持久化与 P0 版本化迁移**（`internal/platform/tenant/store/`）：
  - `migrations.go`：注册 V1（`tenants`、`communities`、`managed_chats` 全平台唯一防抢注、`external_source_chats`、`channel_id_migration_map` + 默认租户种子）、V2（`tenant_configs`、`summary_watermarks`、`interactive_sessions`）、V3（对 RFC §14.2 全部高危存量表执行幂等 Expand 扩列与租户前导索引，不锁表改大表主键）。
  - `repo.go`：实现 `CreateTenant`、`ListCommunities`、`BindManagedChat`（含全平台防抢注与归属校验）、`GetManagedChat`、`ListManagedChats`、`ResolveChatOwner`。
- **CI 静态分析 Linter**（`cmd/tenant-sql-lint/` & `.github/workflows/ci.yml`）：
  - 基于 `golang.org/x/tools/go/analysis` 实现静态分析器，自动扫描面向租户表的 SQL 字面量，发现遗漏 `tenant_id` 即告警（白名单路径须显式标注 `//nolint:tenantsql`），并已接入 `.github/workflows/ci.yml` 门禁。

### M0.3 配置平面 `configstore` 与本地历史文件自动幂等导入
- `internal/platform/configstore/store.go`：基于 `ScopedDB` 的版本化配置存储（`tenant_configs`）+ 乐观锁 CAS（`expectedVersion`）+ L1 内存 TTL 缓存 + `InvalidationBus`（自部署默认内存广播，接口预留 Redis Pub/Sub）+ 总结水位线持久化（`summary_watermarks`）。
- `internal/platform/configstore/importer.go`：`ImportLegacyDataDir` 自动幂等导入 `data/config.json`（含按领域拆分命名空间）、`data/.last_summary_time.json`、`data/.poll_regenerations.json` 到默认租户，并生成 `.v2.archived` 归档备份。

### M0.4 Context 驱动四语种国际化与单源词典门禁
- `internal/i18n/locales/{zh-CN,en-US,zh-TW,ja-JP}.json`：建立 3.0 结构化 JSON 单源词典并内嵌至 Go 二进制。
- `internal/i18n/catalog.go` & `internal/i18n/i18n.go`：
  - 支持 `zh-CN`、`en-US`、`zh-TW`、`ja-JP` 四语种；标注全局 `SetLanguage` 为 Deprecated。
  - 落地 RFC §12.3 双套语言解析链：`ResolvePersonalLocale`（私聊/WebUI/个人通知）与 `ResolveGroupLocale`（群聊公开/频道发布/公共 Wiki，杜绝个人偏好污染公共群）。
  - 落地 `ValidateLocaleCatalogs()` CI 完整性与占位符一致性校验。

### M0.5 WebUI P0 核心减负与导航重构
- **安全中心拆分**（`web/src/views/security/` + `GuardView.vue`）：
  - 将 111 KB 单页巨石 `GuardView.vue` 从「系统」组迁出至独立一级域「安全中心（Security）」，按操作频率拆为 3 个独立子路由：`/security/queue`（案件审核台）、`/security/policies`（防护策略）、`/security/ai-learning`（AI 风控学习）；保留 `/guard` 重定向兼容。
- **AI 配置去双保存**（`web/src/views/AIConfigView.vue`）：
  - 移除「旧版默认模型（未绑定用途时回退）」与重复 API Key 卡片及第二套保存按钮，统一由 `AIProfilesPanel` 唯一真相源管理。
- **社区资产统一收敛**（`web/src/views/CommunitiesView.vue`）：
  - 合并原割裂的 `ChannelsView` + `BotChatsView` 为统一「社区与频道群组」入口（`/communities`），保留 `/channels` 与 `/bot-chats` 平滑重定向。
- **移除租户侧危险裸库编辑**（`web/src/router/index.ts` & `AppLayout.vue`）：
  - 租户控制台导航与路由移除 `DatabaseView`（`/database` 重定向回工作台首页）。
- **导航重排与多语言切换器**（`web/src/components/AppLayout.vue` + `web/src/i18n/`）：
  - 左侧导航重构为 6 大清晰功能域，顶栏新增 `zh-CN` / `en-US` / `zh-TW` / `ja-JP` 语言切换器，并与后端 `internal/i18n/locales/*.json` 保持单测强制同步校验。

---

## 3. 架构决策与依赖层次约束（交接必读）

为防止包循环依赖，3.0 代码库严格遵循以下有向无环依赖层（DAG）：

```text
internal/platform/tenant          (纯领域模型、TenantContext、telegram_chat_id 解析 —— 零 DB 依赖)
          ▲
          │
internal/infrastructure/database  (UUIDv7、MigrationRunner、ScopedDB、TenantTx、PlatformDB)
          ▲
          │
internal/platform/tenant/store    (Tenant/Community/ManagedChat 仓储与 P0 版本化迁移)
internal/platform/configstore     (MySQL 配置存储、L1 缓存、失效广播、2.6.x 导入器)
internal/db                       (兼容现有 Manager，组合 ScopedDB/PlatformDB 与版本化迁移)
```

> **注意**：`Dockerfile` 的 `web-builder` 阶段仅拷贝 `web/` 目录独立构建前端，因此前端语言包存放在 `web/src/i18n/locales/*.json`，并通过 `web/tests/i18n-and-routes.test.ts` 与 `internal/i18n/locales/*.json` 做 CI 级逐键一致性门禁。

---

## 4. 下一步待办清单（交接入口）

### P0 剩余收口项（下一优先）
1. **启动期接线**：在 `internal/mainbot/bot.go` 初始化阶段（`InitMainDatabase` 之后）可选接入 `configstore.ImportLegacyDataDir` 与历史 `channel_id_migration_map` 离线清洗入库，完成 2.6.x 真实 MySQL 快照升级端到端验证（`MYSQL_TEST_DSN=... go test ./...`）。
2. **后端业务代码 `ctx` i18n 渐进清理**：逐步将 `internal/botcmd`、`internal/guard`、`internal/handlers` 中的全局 `i18n.T(...)` / `i18n.GetLanguage()` 替换为 `i18n.Text(ctx, ...)`。
3. **WebUI i18n 渐进覆盖与组件物理拆文件**：当前 `GuardView.vue` 已完成三子路由视图隔离；后续可按需将 `GuardView.vue` 内部三块模板进一步物理拆为独立 SFC 组件，并将各子页文案逐步迁入 `locales/*.json`。

### P1 启动前置项（P0 收口后立即展开）
1. **封堵现行 Web 安全漏洞（最高优先级阻断项）**：
   - 废除 `internal/webapi/middleware.go` 中 `corsMiddleware` 的任意 `Origin` 反射 + `Allow-Credentials: true`；
   - 实现 `TRUSTED_PROXIES` 真实客户端 IP 解析；
   - 落地 `/api/v1/*` 统一响应契约 `{code, message, params, data, request_id}`。
2. **统一双栈身份认证**：融合 `wiki_users` OIDC，建立 `platform_users` + `user_identities` + 自部署无域名 HTTP 兼容的本地 Argon2id 管理员初始化登录，废弃 BotToken 派生密码与 `?token=` Query。
3. **物理隔离 `/admin/*` 平台运维后台**、信封加密（AES-256-GCM + AAD）、`ObjectStorage` 抽象，以及拆除 `sakura-main` ↔ `sakura-qa` 的 `127.0.0.1` 回环与单活租约耦合。

---

## 5. 本轮提交清单与实测验证结果（2026-11-24）

### 分支 `feat/saas-3.0` 阶段提交记录
| Commit | 类型 | 说明 |
|---|---|---|
| `26aed05` | `docs(rfc)` | 纳管 `Sakura-Bot 3.0 Architecture RFC.md` 并建立本交接记录 |
| `1ee33de` | `feat(db)` | 版本化 `schema_migrations`、UUIDv7、`ScopedDB`/`PlatformDB`、`tenant-sql-lint`、移除 `sql_mode=''` 与 `DROP TABLE`、参数化连接池、接入 CI 门禁 |
| `f27509f` | `feat(platform)` | `Tenant/Community/ManagedChat` 领域模型、规范 `telegram_chat_id` 解析与清洗、P0 版本化迁移、防抢注仓储、`configstore` 与 2.6.x 本地状态自动导入器 |
| `ba3ce54` | `feat(i18n)` | 四语种 JSON 单源词典、双套场景语言解析链与 CI 完整性门禁 |
| `d624fe4` | `refactor(webui)` | 拆解 `GuardView` 至安全中心三子页、合并 `Communities & Chats`、移除 `AIConfigView` 旧版双保存、租户端移除 `DatabaseView`、接入 4 语种切换器与门禁单测 |

### 实测验证结果

| 检查项 | 命令 | 结果 |
|---|---|---|
| Go 格式 | `gofmt -l cmd internal` | ✅ 零差异 |
| Go 静态检查 | `go vet ./...` | ✅ 通过 |
| 3.0 租户 SQL 门禁 | `go run ./cmd/tenant-sql-lint ./internal/platform/... ./internal/infrastructure/...` | ✅ 零告警 |
| P0 后端单测（含双租户越权、防抢注、迁移校验、配置导入、四语种完整性） | `go test ./internal/infrastructure/database ./internal/platform/... ./cmd/tenant-sql-lint ./internal/i18n ./internal/db ./internal/config` | ✅ 全量通过 |
| WebUI 单元与路由/四语种同步测试 | `npm --prefix web test` | ✅ 48 / 48 通过 |
| WebUI 类型检查与生产构建 | `npm --prefix web run build` | ✅ `vue-tsc --noEmit` 与 `vite build` 均通过 |
| MySQL 8.4 真实库集成测试 | `MYSQL_TEST_DSN=... go test ./...` | ⏳ 待在带 MySQL 环境（或 GitHub Actions CI）执行 |

---

## 6. 验证命令速查（供接手者复核）

```bash
# 1. Go 格式、静态检查与全量单测
gofmt -l cmd internal
go vet ./...
go test ./...

# 2. 3.0 租户 SQL 静态门禁
go run ./cmd/tenant-sql-lint ./internal/platform/... ./internal/infrastructure/...

# 3. MySQL 集成测试（需要本地/测试 MySQL，切勿指向生产库）
MYSQL_TEST_DSN='root@tcp(127.0.0.1:3306)/sakura_go_test' go test ./...

# 4. WebUI 单测（含四语种前后端一致性 & 路由架构门禁）与类型/产物构建
npm --prefix web test
npm --prefix web run build
```
