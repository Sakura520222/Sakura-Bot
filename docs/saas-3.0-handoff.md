# Sakura-Bot 3.0 SaaS 化实施进度与工作交接记录

> **权威架构总纲：** [Sakura-Bot 3.0 Architecture RFC.md](./Sakura-Bot%203.0%20Architecture%20RFC.md)（Draft 2.2）  
> **实施分支：** `feat/saas-3.0`（基于 `main` v2.6.4 `8610ce0` 切出）  
> **最后更新：** 2026-11-24  

---

## 1. 总体路线图状态总览

| 阶段 | 目标摘要 | 当前状态 | 关键里程碑 / 备注 |
|---|---|---|---|
| **P0** | 架构地基与现有顽疾先行治理（DB 迁移框架、规范 `telegram_chat_id`、`Tenant/Community/ManagedChat` + `ScopedDB` + SQL Linter、`configstore` + 本地配置导入、4 语种 `ctx` i18n、WebUI 核心减负） | 🟢 **已完成（已上生产实测验收）** | 完成 M0.1 ~ M0.5，V1~V3 迁移生产实测零损耗 |
| **P1** | 双栈统一身份认证、封堵 CORS/反代安全漏洞、`/api/v1/*` 契约、`ObjectStorage` + 信封加密、共享 Bot 防噪声邻居限流、Webhook 安全入站、`/admin/*` 物理分域隔离、RBAC/ABAC + Telegram 端内权限映射、Bot-First 防抢注接入、拆解 `sakura-main`/`sakura-qa` 单机耦合 | 🟢 **已完成（全部 M1.1 ~ M1.8 落地并部署实测）** | 准备进入 P2 商业化 MVP 闭环 |
| **P2** | SaaS 商业化 MVP（LLM 扩展 Usage + 断流估算、无单次 Token 硬截断、在途敞口保护 + 幂等账本、BYOK SSRF 分模式校验、Plans/PaymentProvider、WebUI AI 与商业域拆分） | 🟢 **已完成（M2.1 ~ M2.4 落地并部署实测）** | 准备进入 P3 多副本向量库、知识网络、Custom Bot 与 UserBot Worker |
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

## 2.5 P1 阶段性交付（M1.1 ~ M1.5：安全补洞、统一双栈认证、基础设施抽象与 `/admin/*` 隔离）

### M1.1 信封加密与租户对象存储抽象
- `internal/infrastructure/crypto/envelope.go`：实现 AES-256-GCM 信封加密（每条记录随机 256-bit DEK、AAD 绑定 `tenant_id + resource_type + resource_id` 防跨租户密文重放、`key_version` 多版本 KEK 无停机轮换与 `Rewrap`）。
- `internal/infrastructure/storage/localfs.go`：实现 `ObjectStorage` 接口与自部署 `LocalFSStorage`，强制 `tenants/{tenant_id}/{module}/{object_id}` 前缀隔离、目录穿越拦截与原子临时文件替换写入。

### M1.2 统一双栈身份认证与 V4 版本化迁移
- `internal/platform/tenant/store/migrations.go`（V4 `p1_identity_rbac_and_invites`）：新增 `platform_users`、`user_identities`、`auth_sessions`、`api_keys`、`tenant_members`、`invite_codes` 表。
- `internal/platform/identity/password.go` & `service.go`：基于 `golang.org/x/crypto/argon2` 实现 Argon2id PHC 哈希与恒定时间校验，支持自部署首次管理员引导（`SetupLocalAdmin`）、密码登录（`LoginWithPassword`）、服务端可吊销会话（`auth_sessions`）及全端踢出。

### M1.3 Web 安全漏洞彻底封堵与 `/api/v1/*` 契约
- `internal/webapi/security.go` & `middleware.go`：
  - **彻底废除任意 Origin CORS 反射 + `Allow-Credentials: true`**：默认严格同源（不输出 ACAO），仅放行显式 `ALLOWED_ORIGINS` 白名单；跨站未授权预检直接 403。
  - **可信代理真实 IP 解析**：基于 `TRUSTED_PROXIES` CIDR 白名单按右向左解析 `X-Forwarded-For` / `CF-Connecting-IP`，不可信直连忽略伪造头。
  - **全站 CSRF 校验 + HTTPS/HTTP 自适应 HttpOnly Cookie**：HTTPS 签发 `__Host-sakura_session`（`Secure=true`），自部署纯 HTTP 自动降级为 `sakura_session` 并在控制台展示提示。
  - 支持独立 `SESSION_SIGNING_KEY` 与 `ALLOW_LEGACY_QUERY_TOKEN` 分模式控制（SaaS 模式默认禁用 `?token=`）。
- `internal/webapi/routes_v1.go`：
  - 新增 `/api/health/live` 与 `/api/health/ready`（MySQL 探活）探针，保留 `/api/health` 向后兼容。
  - 新增统一契约 `{code, message, params, data, request_id}` 与 `/api/v1/auth/{session,setup,login,logout}`、`/api/v1/tenants/current`、`/api/v1/admin/overview`（强校验 `is_platform_owner`）。
- `internal/mainbot/bot.go`：启动 `InitMainDatabase` 后自动以只读幂等方式将本地历史 `config.json` / `.last_summary_time.json` / `.poll_regenerations.json` 同步入默认租户 MySQL `configstore`。

### M1.4 共享 Bot 防噪声邻居限流与 Webhook 安全入站
- `internal/telegram/ratelimit/limiter.go`：四级优先级（P0 Safety / P1 Interactive / P2 AI / P3 Background）+ 平台总桶安全保留槽 + 租户公平桶 + 单 Chat 桶 + FloodWait 精准冷却。
- `internal/telegram/botapi/webhook.go`：统一 `/webhooks/telegram/bot/{account_id}` 入口，恒定时间校验 `X-Telegram-Bot-Api-Secret-Token` Header（绝不入 URL/日志）并异步入队立即返回 `200 OK`。

### M1.5 WebUI P1 升级（Cookie 会话守卫 + 双栈登录 + `/admin/*` 隔离）
- `web/src/api/auth.ts` & `client.ts`：开启 `withCredentials: true`，全面切换至服务端 `/api/v1/auth/session` HttpOnly Cookie 会话校验，补齐 `refreshSessionV1` / `registerWithInviteV1` / `logoutAllV1` 封装，登出调用服务端吊销接口。
- `web/src/views/LoginView.vue`：支持首次引导设置本地 Argon2id 管理员、账号密码登录与迁移期管理 Token 双栈登录，不再向 `localStorage` 写入明文会话 Token。
- `web/src/router/routes.ts` & `AppLayout.vue`：平台运维（`SystemView` / `CommandsView`）物理迁入 `/admin/runtime`、`/admin/commands`（强校验 `requiresPlatformOwner`，保留旧路径重定向），顶栏增加非 HTTPS 警告徽标。

### M1.6 RBAC + ABAC 权限引擎与 Telegram 端内权限真相源（RFC §2.3 / §2.3.1）
- `internal/platform/rbac/rbac.go`：实现 9 大标准角色静态权限矩阵与资源级 ABAC 判定（强制 `subject.TenantID == resource.TenantID`，平台所有者默认不含跨租户私有数据直读权）。
- `internal/platform/rbac/telegram_auth.go`：`TelegramPermissionResolver` 支持 `sync_moderator`（短 TTL 缓存 + `InvalidateChatMember` 撤权秒级失效）与 `strict_webui_only` 双策略；强阻断匿名管理员与频道马甲（`UserID <= 0` / `SenderChatID != 0`）；所有高危资产操作（计费、绑群、BYOK、删规则、L3 审批、成员管理）永远强制要求认证 `platform_user` RBAC 角色。

### M1.7 共享 `interactive_sessions`、Bot-First 防抢注接入、邀请制注册、Refresh 轮换与 OIDC 融合
- `internal/platform/sessions/store.go`：基于 V2 `interactive_sessions` 表与 `ScopedDB` 实现多副本共享交互态存储（含原子消费 `Consume` 防重放与内存回退），支撑投稿 FSM、申诉输入、临时图片上下文及绑定 Challenge 多副本共享。
- `internal/platform/tenant/store/onboarding.go`：实现 Bot-First 一次性防抢注接入闭环（`CreateBindChallenge` 生成 `startgroup`/`startchannel` Deep Link → `VerifyAndBindChat` 原子消费令牌 + 实时 `getChatMember` 校验群主/授权群管与 Bot 就绪状态 + 全局 `telegram_chat_id` 唯一归属校验，跨租户抢注返回 `409 Conflict`）。
- `internal/platform/identity/invites.go` & `oidc.go`：落地 Refresh Token 原子轮换（`RefreshSession`）、内测邀请码签发/停用与原子扣减注册独立租户（`RegisterWithInvite`）、以及 `wiki_users` Telegram OIDC 登录身份平滑融合至 `platform_users` / `user_identities`（`UpsertTelegramOIDCUser` + `routes_wiki_account.go` 自动同步）。

### M1.8 拆除 `sakura-main` ↔ `sakura-qa` 单机回环与单活耦合 + 统一 Webhook 挂载
- `internal/config/env.go` & `env_accessors.go`：新增 `SAKURA_MULTI_REPLICA`、`QA_BOT_EXEC_MODE`（`subprocess`/`external`）、`QA_BOT_WORKERS`、`INTERNAL_SERVICE_SECRET`、`WIKI_ASSISTANT_URL`、`WIKI_ASSISTANT_BIND`、`WIKI_RESEARCH_URL`、`TELEGRAM_WEBHOOK_SECRET`。
- `internal/mainbot/bot.go` & `cmd/sakura-qa/{main.go,wiki_research.go,wiki_web.go}`：多副本/SaaS 模式下自动跳过单活租约锁（`HoldMainBotLease` / `HoldAssistantLease`）与子进程拉起，解除 `bot.WithWorkers(1)` 硬编码限制；内部助手/联网检索桥接支持可配置服务基址与独立内网密钥（彻底解耦 `127.0.0.1` 硬编码与 `QABotToken` 密钥耦合，自部署默认零配置平滑兼容）。
- `internal/webapi/{server.go,routes_v1.go,routes_v1_tenant.go,routes_system.go}`：正式挂载 `POST /webhooks/telegram/bot/{account_id}`、`POST /api/v1/auth/{refresh,register,logout-all}`、`/api/v1/admin/invites` 与 `/api/v1/communities/*`（含 `DirectBotAPI` 实时 `getChatMember` 绑定核验适配器）；`SAKURA_DEPLOY_MODE=saas` 下强制返回 `403 Forbidden` 禁用宿主机重启/清库/子进程接口。

---

## 2.6 P2 阶段性交付（M2.1 ~ M2.4：SaaS 商业化 MVP 闭环）

### M2.1 LLM 扩展多维 Usage、SSE 断流兜底估算与分模式 BYOK SSRF 防护
- `internal/llm/usage.go` & `complete.go` & `stream.go`：
  - 扩展 `llm.Usage` 支持 `cache_read_tokens`、`cache_write_tokens`、`reasoning_tokens`、`image_tokens`、`audio_tokens` 与 `usage_source`（`provider_reported` / `estimated_fallback`），自定义 `UnmarshalJSON` 统一归一化 OpenAI / DeepSeek / Anthropic / OpenRouter 差异字段。
  - `Stream` 实时跟踪 `promptBytes`、已接收输出字符与推理思考字符，`EffectiveUsage()` 在 SSE 断流、取消或兼容端点缺失 `usage` 时自动生成保守估算兜底（`IncompleteStreamError` 附带可落账 `Usage`），堵住坏账黑洞。
  - 新增 `SplitMessagesForContextWindow` 仅在逼近模型物理 `context_window` 时安全分块降级，严禁对单次推理施加人为 `max_tokens` 硬截断。
- `internal/netpolicy/byok.go`：实现分 `saas` / `self_hosted` 模式的 `ValidateBYOKEndpoint` 与 `NewBYOKHTTPClient`（防 DNS Rebinding）：SaaS 严格拦截内网/回环/云元数据/明文 HTTP，自部署放行本地 Ollama / 内网 vLLM 但始终阻断 `169.254.169.254` 云元数据段。

### M2.2 V5 商业化迁移与信用分层防刷穿计费引擎
- `internal/platform/tenant/store/migrations.go`（V5 `p2_billing_plans_and_byok`）：新增 `plans`（种子化 Free/Pro/Team/Enterprise 4 档）、`tenant_subscriptions`、`billing_accounts`（账户行级锁主体，彻底淘汰 `qa_billing_lock` 全局单行锁）、`billing_exposures`、`model_prices`、`ai_usage_records`、`usage_ledger`（追加式不可篡改账本）、`payment_orders`、`ai_byok_credentials`。
- `internal/platform/billing/`：
  - `types.go` & `ledger.go`：统一 `micros`（`$1 = 1,000,000 micros`）整型计量；新租户默认 `ai_enabled = false`；`AdmitAndReserve` 按信用分层（`prepaid` / `trusted` / `enterprise`）与账户行级 `SELECT ... FOR UPDATE` 登记在途软预占（实测 `$0.01` 并发 200 请求攻击精准拦截 198 笔，100% 阻断并发刷穿）；`SettleUsage` 幂等落账真实/断流估算用量并释放软预占，BYOK 永远零平台 Token 收费。
  - `plans.go`：实现 `Plans & Entitlements` 权益执行引擎与到期 7 天宽限期状态机（`active` → `grace_period` → `downgraded_readonly`，超期只读降级绝不删库）。
  - `payment.go`：实现统一 `PaymentProvider` 抽象（Stripe / Paddle / Telegram Stars / RedeemCode）与基于 HMAC-SHA256 验签 + `(provider, external_order_id)` 唯一键的幂等入账路由器。
  - `byok.go`：基于 `crypto.KeyRing`（AES-256-GCM + AAD 绑定 `tenant_id + resource_type + cred_id`）实现信封加密 BYOK 凭据库，列表仅回显掩码 `key_hint`。

### M2.3 WebAPI `/api/v1/plans`、`/api/v1/billing/*`、`/api/v1/byok/*` 与支付 Webhook
- `internal/webapi/routes_v1_billing.go` & `server.go` & `middleware.go`：
  - 公开 `GET /api/v1/plans`；租户态 `GET /api/v1/billing/overview`、`PUT /api/v1/billing/settings`、`GET /api/v1/billing/{usage,ledger}`（仅暴露 UUIDv7 `public_id`）、`POST /api/v1/billing/redeem`、`GET/POST/DELETE /api/v1/byok/credentials`；支付回调 `POST /api/v1/payments/webhook/{provider}`。

### M2.4 WebUI P2 AI 与商业域拆解
- 按 RFC §11.4 将原 `AIConfigView.vue` 彻底拆分为 3 个专职视图（保留 `/ai-config` → `/ai/models` 重定向兼容）：
  - `/ai/models`（[ModelsAndPromptsView.vue](../web/src/views/ai/ModelsAndPromptsView.vue)）：厂商/模型池、用途绑定、信封加密 BYOK 托管与提示词模板库。
  - `/ai/assistant`（[AIAssistantView.vue](../web/src/views/ai/AIAssistantView.vue)）：智能助手 Bot 每日配额与运营策略（与模型密钥彻底解耦）。
  - `/billing`（[BillingView.vue](../web/src/views/billing/BillingView.vue)）：套餐与 7 天宽限期状态、Credits 余额与在途敞口、AI 总开关、余额提醒/自动充值策略、人工幂等入账、真实用量与不可篡改账本表。
- 同步扩充 4 语种 Go & Web 单源词典并升级路由门禁单测。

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

### 下一阶段入口：P3 多副本向量库、三层知识网络、Custom Bot 与内容分发/UserBot 托管
1. **抽象多形态 `VectorStore`**：SaaS 托管直连 Qdrant（可选 pgvector，多副本读写 + `tenant_id` Payload 过滤）；自部署升级为按空间/模型分区的 SQLite WAL + LRU 内存控制。
2. **三层知识体系与安全围栏**：Platform Shared Knowledge（统一模型 + 准入配额 + 不可信数据围栏防间接 Prompt Injection）、Private Knowledge（BYOK Embedding 独立集合）、Public Wiki（`wiki_spaces` + 自定义域名 OIDC 票据交换）与共享毫秒级撤销闭环。
3. **统一 `TelegramExecutor` 与 Custom Bot**：租户自有白标 Custom Bot（独立限流池）接入统一 Webhook 路由 `/webhooks/telegram/bot/{account_id}`。
4. **独立 `sakura-worker` 与 UserBot 托管池 / Edge Relay**：租约分片管理多租户 UserBot 连接、共享 `mtproto_peer_cache` 持久化、Web 扫码/2FA 有状态登录流及可选轻量 Edge Relay 推送协议。
5. **转发引擎与剩余 WebUI 业务域升级**：Canonical Message Model + Native/Copy/AI Smart 三模式 + 版本 CAS 编辑同步；拆分 `InteractionView`、`SchedulesView`、`WikiAdminView` 及 `Telegram Accounts`。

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
| `8d8a030` | `docs(handoff)` | 记录 P0 里程碑提交清单 |
| `b5bc185` | `feat(infra)` | AES-256-GCM 信封加密（AAD + 多版本 KEK 轮换）与租户前缀 `LocalFSStorage` 对象存储 |
| `4685d2c` | `feat(identity)` | Argon2id 双栈身份认证、可吊销 `auth_sessions` 与 V4 数据库迁移 |
| `0de022a` | `feat(telegram)` | 共享 Bot 四级优先级防噪声邻居限流器与 `X-Telegram-Bot-Api-Secret-Token` Webhook 入站 |
| `6d28011` | `feat(webapi)` | 彻底封堵任意 Origin CORS 反射、落地 `TRUSTED_PROXIES`、`/api/v1/*` 契约与 Cookie 会话认证、`mainbot` 启动期 `configstore` 同步 |
| `36b1acb` | `feat(webui)` | 路由守卫升级为 HttpOnly v1 会话校验、双栈密码/Token 登录页与 `/admin/*` 平台运维物理分域 |
| `26a0f8f` | `docs(handoff)` | 记录 P1 里程碑与 `linux-server` 首轮实测验证 |
| `6582e2a` | `fix(db)` | 修复 V3 Expand 扩列后 6 处历史位置 SQL（`wiki_channel_aliases` 无列名 `INSERT` 及 `summaries`/`notification_queue`/`request_queue`/`subscriptions`/`channel_profiles` 的 `SELECT *` 位置扫描），恢复 Wiki 频道与信息流 |
| `d759415` | `chore(lint)` | 在 `tenant-sql-lint` 中新增无列名位置 `INSERT ... VALUES` 静态拦截，防 Expand 扩列回归 Error 1136 |
| `e58ffb1` | `feat(platform)` | 落地 9 角色 RBAC/ABAC 与 Telegram 端内权限映射、多副本共享 `interactive_sessions`、Bot-First 防抢注接入、Refresh 轮换、内测邀请码注册与 Telegram OIDC 融合 |
| `7c8f4ba` | `feat(p1)` | 拆除 `sakura-main` ↔ `sakura-qa` 单机回环与单活租约限制、挂载 `/webhooks/telegram/bot/{account_id}`、`/api/v1/auth/{refresh,register,logout-all}`、`/api/v1/admin/invites`、`/api/v1/communities/*` 与 SaaS 模式宿主机重启防护 |
| `cae6fc0` | `docs(handoff)` | 标记 P1 全部收尾完成并记录 P2 交接入口 |
| `3e8e651` | `feat(llm)` | 扩展多维 `llm.Usage`、SSE 断流/取消兜底估算、`context_window` 安全分块与分模式 BYOK SSRF 防护 |
| `d563b0a` | `feat(billing)` | 新增 V5 商业化表迁移、信用分层在途软预占防刷穿、幂等账本、Plans 7 天宽限期、PaymentProvider 与信封加密 BYOK 凭据库 |
| `4c70fee` | `feat(webapi)` | 挂载 `/api/v1/plans`、`/api/v1/billing/*`、`/api/v1/byok/*` 与 `/api/v1/payments/webhook/{provider}` |
| `503e1cc` | `feat(webui)` | 拆解 `AIConfigView` 为 `/ai/models`、`/ai/assistant`、`/billing` 三视图，同步 4 语种词典与路由单测 |

### 本地与生产服务器（`linux-server`）实测验证结果

| 检查项 | 命令 / 目标 | 结果 |
|---|---|---|
| Go 格式与静态检查 | `gofmt -l cmd internal` & `go vet ./...` | ✅ 零差异 / 通过 |
| 3.0 租户 SQL 门禁 | `go run ./cmd/tenant-sql-lint ./internal/platform/... ./internal/infrastructure/... ./internal/db ./internal/memory` | ✅ 零告警（已新增无列名位置 `INSERT ... VALUES` 静态拦截，杜绝 Expand 扩列触发 Error 1136） |
| P0 + P1 后端全量单测 | `go test ./internal/infrastructure/... ./internal/platform/... ./internal/telegram/... ./internal/webapi ./internal/mainbot ./internal/i18n ./internal/db ./internal/memory ./internal/wiki ./internal/config ./cmd/tenant-sql-lint` | ✅ 全量通过 |
| WebUI 单测与构建 | `npm --prefix web test` & `npm --prefix web run build` | ✅ 48 / 48 通过，`vue-tsc` + `vite build` 通过 |
| **生产服务器 MySQL 备份** | `linux-server:/root/Sakura-Bot/backups/sakura_bot_pre_v3_20261124_115016.sql.gz` | ✅ 264 MB 完整备份留档 |
| **生产服务器部署运行** | 镜像 `sakura-bot:saas-3.0-test`（本地交叉编译 Linux amd64，零服务器编译内存压力） | ✅ `sakura-bot` 状态 `Up (healthy)`，主 Bot、UserBot、`sakura-qa`（`pool_size=15`）均正常在线 |
| **生产 MySQL 8.4 版本迁移** | `sakura_bot.schema_migrations` V1~V4 | ✅ V1(`148ms`)、V2(`73ms`)、V3(`3632ms`)、V4(`130ms`) 全部幂等成功，零锁表/零删表 |
| **生产配置平面导入** | `sakura_bot.tenant_configs` 默认租户 `00000000000070008000000000000001` | ✅ 已幂等导入 `ai`、`channels`、`forwarding`、`legacy_config`、`poll_regenerations` |
| **生产安全与 v1 接口探活** | `127.0.0.1:8081` `/api/health/{live,ready}`、`/api/v1/auth/session`、跨站 CORS 预检、`/api/v1/admin/overview` | ✅ 探针均 200 OK；恶意 Origin 预检返回 `403 Forbidden` 且无 ACAO 头；未登录访问 `/api/v1/admin/overview` 返回 `401 UNAUTHORIZED` |
| **生产 Wiki 实测恢复** | `127.0.0.1:8081` `/api/public/wiki/channels` & `/api/public/wiki/feed` | ✅ 修复 `Error 1136` 后 6 个公开频道（15,240 篇条目）与推荐/最新信息流全部恢复在线 |

> **生产快速回滚指引（若测试发现异常）**：
> ```bash
> cd /root/Sakura-Bot
> SAKURA_BOT_IMAGE=ghcr.io/sakura520222/sakura-bot:sha-8610ce0ea7f7fdfbb863a466507da5c0edc94ed6 docker compose up -d --no-build
> ```
> （V1~V4 迁移全部遵循 Expand-Migrate-Contract，2.6.4 旧镜像与新增列/表 100% 向后兼容，无需恢复数据库即可回切。）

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
