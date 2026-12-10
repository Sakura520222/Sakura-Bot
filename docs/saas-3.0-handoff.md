# Sakura-Bot 3.0 SaaS 化实施进度与工作交接记录

> **权威架构总纲：** [Sakura-Bot 3.0 Architecture RFC.md](./Sakura-Bot%203.0%20Architecture%20RFC.md)（Draft 2.2）  
> **实施分支：** `feat/saas-3.0`（基于 `main` v2.6.4 `8610ce0` 切出）  
> **最后更新：** 2026-12-10
>
> 既有服务器使用[原地升级步骤](../deploy/saas-inplace.md)，目标为原 Compose 服务、原端口和原数据库。下文关于独立控制台端口的记录是此前的阶段部署记录。
>
> **最近一次核验的生产部署**在 `server:/root/Sakura-Bot` 运行源码快照 `47904fd33072`（V82，见 §5.142）。服务为 `sakura-bot-go / sakura-summary-bot`，容器为 `sakura-bot`，应用监听 `127.0.0.1:8081`，数据库为 `sakura_bot`。主 Bot 和 QA Bot 均通过 Webhook 接收。 [原登录入口](https://pd.firefly520.top/login)
>
> Webhook 交接及完整数据库备份见 §5.113。当前镜像的回滚点见 §5.142，V82 迁移演练见 §5.136，完整应用回切演练见 §5.122。

---

## 1. 总体路线图状态总览

| 阶段 | 已接入的主要能力 | 验收边界 |
|---|---|---|
| P0 | 版本化迁移、加密运行配置、总结与投票状态、跨进程通知、租户 SQL 检查 | 存量频道标识及全局表仍需逐域核对 |
| P1 | 本地账号、OIDC、团队与社区权限、Bot 绑定、私有媒体和共享发送调度 | 原主 Bot 与 QA 已切换至 Webhook。真实个人授权需由账号本人完成 |
| P2 | 模型准入、BYOK、可恢复用量账本、年/月付套餐、授权扣费、退款与财务核对 | 财务回归使用隔离网关，真实商户参数由运营方管理 |
| P3 | 私有归档与向量、授权共享、Custom Bot、云端 UserBot、Edge Relay、原生/复制/智能分发、托管 Wiki 跨频道图谱、双侧核对、公开频道采集、规则筛选、正文替换、来源底栏、样例预演、投递审核与用量提醒 | V61 已原地部署。真实 UserBot 扫码与 Worker 接管已通过隔离验收，见 §5.52。真实 Edge Relay 设备和内容投递仍待验收 |
| P4 | 持久工作流、预演、分区保序、受控 Agent、审批、取消与费用归属 | 实际工具范围见 §5.13、§5.14。原实例已启用终态 Outbox 归档 |
| P5 | 社区范围 API 密钥、签名 Webhook、团队协作、导出、冷静期注销、财务留存、可控自助注册和 Break-Glass | 平台财务对账已随 V61 部署。原实例关闭公开注册。第三方审计及全平台规模压测仍待验收 |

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
- `internal/mainbot/bot.go` 与 `internal/qaruntime/{main.go,wiki_research.go,wiki_web.go}` 支持多副本 SaaS 下由编排器启动独立角色，Wiki 助手与联网检索可通过带独立密钥的内部服务通信。单进程自部署入口见 §5.61。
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

资产接入先完成了 §5.5.2 的安全前置项。租户管理员可通过真实 Telegram 回执登记受管会话，见 §5.6。

1. **抽象多形态 `VectorStore`**。私有向量 API 支持分区 SQLite 和 Qdrant，见 §5.8。受管频道已可自动归档并输出增量，见 §5.9。归档变更消费、自动向量化和助手检索仍待接入。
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

> 当时的旧镜像对应 `v2.6.4` 提交 `8610ce0`。V1–V4 的表结构兼容记录适用于当时的单租户数据。当前数据库已承载多租户数据，切回 `v2.6.4` 须先恢复升级前的独立旧库。 [回切步骤](../deploy/saas-inplace.md#回切到旧版本)

---

## 5.5 全面代码审查修复记录（2026-11-24）

对分支做了一次全面代码审查并直接修复。本节记录**行为发生变化**的部分，以及审查发现的**文档与实现不一致**之处，供接手者校准预期。除两处只能在 MySQL 上执行的改动（V3 扩列收敛、`forwarded_messages` 索引补齐）与 `sakura-qa` 的处理器装配外，其余修复均带回归测试；涉及 MySQL 方言的改动（迁移、`FOR UPDATE`、`COALESCE` 部分更新）因本地无 MySQL 只经过代码审查与 SQLite 等价验证，**首次部署前请在 CI 的 MySQL 集成任务或预发库上复核**。

### 5.5.1 需要校准的认知：已实现 ≠ 已接线

下列组件在 2026-11-24 审查时只有库实现。后续接线见 §5.6。

| 组件 | 现状 | 影响 |
|---|---|---|
| `internal/telegram/ratelimit.SharedBotLimiter` | 没有任何发送路径经过它 | 共享 Bot 的防噪声邻居限流实际未生效，P1 验收项「单租户高频压测不影响其他租户」目前不成立 |
| `internal/platform/rbac.TelegramPermissionResolver` | 未被 Guard 或命令处理调用 | Telegram 端内权限仍沿用全局 `cfg.IsAdmin`；撤权即时失效、匿名管理员拦截均未生效 |
| `billing.AdmitAndReserve` / `SettleUsage` | 无生产调用方 | AI 调用不经准入与结算，在途敞口保护与断流估算入账只存在于库与单测中 |
| `billing.SetCreditTier` / `UpsertSubscription` / `CheckResourceEntitlement` | 无调用方；绑定受管 Chat 时不校验套餐配额 | 套餐权益尚未强制执行 |
| `BYOKStore.ResolveDecryptedCredential` / `netpolicy.NewBYOKHTTPClient` | 推理仍读取 `config.json` | BYOK 凭据只做加密存储，不参与实际调用 |
| `internal/infrastructure/storage.LocalFSStorage` | 媒体仍写入 `data/images` | 对象存储抽象未被使用，`MEDIUMBLOB` 外迁未开始 |
| Bot API Webhook | 处理器已挂载并校验密钥，但没有任何代码调用 `setWebhook`，也没有事件总线 | 未接入队列时现在返回 `503` 让 Telegram 重试（原先返回 `200` 并静默丢弃 update） |
| `identity.IssueSessionForPrincipal` | 无调用方 | Telegram OIDC 登录只同步到 `platform_users`：不签发控制台会话，也未与本地密码账号关联 |
| Bot-First 绑定 | `bind_<token>` 深链载荷没有 Bot 侧处理，WebUI 也没有调用这两个接口 | 见 5.5.2 第 4 条 |

另有两处与 RFC 不同：访问令牌有效期为 24 小时（RFC §2.5 为 15 分钟）；`tenant_configs` 是启动时导入的只读快照，`config.json` 仍是运行期真相源。

### 5.5.2 行为变更：安全修复

1. **旧版 `/api/*` 管理接口按租户门禁**（`internal/webapi/middleware.go`）。这些接口直接读写默认租户数据且没有逐接口的角色校验，原先任何已登录会话都能访问——包括通过邀请码注册的其他租户。现在只有默认租户的所有者/管理员（或迁移期管理 Token 身份）可以进入；`/api/system/*` 与裸表编辑 `/api/tables/*` 进一步要求平台所有者，且 `/api/tables/*` 在 SaaS 模式下一律 `403`。受邀租户访问旧版接口会得到 `403`，在 WebUI 业务域完成多租户改造（P3）之前，受邀租户可用的只有 `/api/v1/*`。
2. **成员关系解析失败关闭**（`internal/platform/identity/service.go`）。`resolvePrimaryMembership` 在账号没有有效租户成员关系（或查询出错）时会回退成默认租户的 `tenant_owner`，且角色取自「任意租户中最早加入的成员关系」，与实际会话绑定的租户可能不是同一个。现在会话校验与续期只认会话所绑定租户内的 `active` 成员关系，缺失即 `401`；登录时账号不属于任何租户返回 `NO_TENANT_MEMBERSHIP`。
3. **SaaS 模式禁用本地管理员自助初始化**。`/api/v1/auth/setup` 是公开接口且创建的是平台超级管理员；自部署先到先得是预期行为，但托管实例上通常永远不会创建本地管理员，放行等于任何人都能自助成为平台所有者。现在 `SAKURA_DEPLOY_MODE=saas` 下返回 `403 LOCAL_SETUP_DISABLED`，`/api/v1/auth/session` 也不再报告 `needs_local_setup`。
4. **绑定接口暂只对部署所有者开放**。`managed-chats/verify` 的 `telegram_user_id` 完全由客户端自报，`getChatMember` 只能证明「某个 Telegram 用户是该群管理员」，无法证明其就是当前登录账号——受邀租户填入他人群组的真实管理员 ID 即可抢注「平台 Bot 已是管理员但尚未登记」的群。在 Bot 侧回执流落地之前，非部署所有者调用返回 `403 BIND_RECEIPT_REQUIRED`（判断在消费一次性令牌之前，不会烧掉令牌）。**P3 需先实现回执流**：主 Bot 收到 `startgroup` / `startchannel` 深链产生的 `/start bind_<token>` 后核验发送者并把回执写入 `interactive_sessions`，`verify` 接口只信任服务端回执，届时才能对普通租户开放。
5. **配置导入脱敏**（`internal/platform/configstore/importer.go`）。导入器把整份 `config.json` 原样写入 MySQL，其中包含 `ai_profiles[].api_key` 与 `ai_providers[].api_key`。现在导入前把这些凭据字段置空，并在每次启动时清洗早期版本已明文写入的旧快照（只处理 `updated_by = legacy_importer` 的行，业务代码接管后的命名空间不受影响）。**已部署过本分支早期构建的实例（含生产测试实例）下次启动会自动完成清洗**，日志会打印 `namespaces_redacted`；此前生成的数据库备份中仍含有明文密钥，请按需轮换密钥并清理旧备份。
6. **助手桥接的非回环监听要求独立密钥**（`internal/qaruntime/wiki_web.go`）。`WIKI_ASSISTANT_BIND` 不是回环地址时必须配置 `INTERNAL_SERVICE_SECRET`，否则拒绝监听并记录错误（原先 `0.0.0.0` 无条件放行，鉴权密钥回退为由 QA Bot Token 派生）。

### 5.5.3 正确性修复

- **计费**（`internal/platform/billing/`）：图像/音频 token 已包含在 `prompt_tokens` 内，不再重复加收；每次准入前回收已过期的在途软预占并把在途总额对齐到有效敞口之和（进程崩溃遗留的预占原先会永久占用额度）；同键重放结算时顺带释放残留的敞口；账务设置改为只更新请求给出的列，消除并发保存时的丢更新；同一支付订单号不得给不同租户重复入账；短 BYOK 密钥的摘要不再泄露首尾字符。
- **迁移**：V3 扩列执行时 Wiki、Guard 与 QA 计费表尚未建表，全新安装会永久缺少 `tenant_id` 列。现在主进程与 `sakura-qa` 在各自建表完成后都会调用 `EnsureLegacyTenantColumns` 收敛一次（幂等、可多实例并发，重复的「列/索引已存在」视为成功）；存量升级实例上是空操作。`forwarded_messages` 的非破坏式迁移补回三字段唯一键与配套索引。
- **SQL 门禁覆盖全部包**：`tenant-sql-lint` 原先只扫描 `internal/platform` 与 `internal/infrastructure`，出过 Error 1136 的 `internal/wiki` 不在范围内。`internal/wiki` 中 19 处无列名的位置 `INSERT` 已改为显式列名，CI 改为 `go run ./cmd/tenant-sql-lint ./...`。这些语句不在任何本地测试的执行路径上，因此新增 `internal/wiki/insert_columns_test.go`：从真实源码提取每条 `INSERT ... VALUES` 并对照 DDL 校验列名与列数（当前覆盖 50 条）。
- **LLM 用量估算**：供应商未回报 usage 时，兜底估算不再把内联 base64 图片的编码串当作文本 token。
- **`sakura-qa`**：`QA_BOT_WORKERS>1` 时仍保留同步处理器（`WithNotAsyncHandlers`），分发链按处理器串行返回编写；启用时打印实验性告警。
- **WebUI**：收到 `401` 时先用刷新 Cookie 续期一次再重放请求（`web/src/api/client.ts`），登录页在访问令牌过期但刷新令牌有效时自动续期进入；刷新令牌此前从未被前端使用。会话存储暂时不可用时续期接口返回 `503` 且不清除 Cookie（原先数据库故障也会返回 `401` 并清除），前端此时不跳转登录页。被认证拒绝的响应现在同样带安全响应头与白名单 CORS 头。
- `SET SESSION sql_mode` 改为校验后内联字面量，不再依赖预编译语句对系统变量赋值。

### 5.5.4 审查发现、本轮未改（需要决策或真实环境验证）

- **支付回调按载荷入账**：`/api/v1/payments/webhook/{provider}` 入账的租户与金额直接取自回调 JSON。接入 Stripe / Paddle 等真实网关前必须改为「回调只携带订单号 → 按平台自己创建的订单落账」；当前的通用 HMAC 适配器与 Stripe / Paddle 的真实签名格式也不兼容。
- **自部署 KEK 回退**：未配置 `SAKURA_MASTER_KEK` 时 BYOK 密钥环由 Bot Token 派生，更换 Bot Token 会导致已存凭据无法解密。
- **OIDC 身份同步**：`is_platform_owner` 只升不降；非管理员的 Telegram 用户登录 Wiki 后会被挂为默认租户的 `analyst` 成员，与 RFC「每个用户独立租户」的模型不一致。在 OIDC 开始签发控制台会话之前需要先设计账号关联流程。
- **`ScopedDB` 的运行时守卫**只检查 SQL 文本是否出现 `tenant_id` 子串，不校验它是否真正作为过滤条件或绑定值；静态门禁同理。真正的隔离仍取决于各业务模块迁移到 `ScopedDB` 时逐条编写正确的租户谓词与跨租户集成测试。
- `DatabaseView.vue` 与 `AIConfigView.vue` 已无任何引用，属于死代码；`DatabaseView` 按 RFC §11.3 应彻底删除。
- `SetupLocalAdmin` 的「是否已初始化」检查与插入不在同一把锁内，首次启动瞬间若有两个请求同时到达理论上可能创建两个管理员（需要外部能在所有者完成初始化前访问到该实例）。

### 5.5.5 审查修复对应提交

按领域拆分，每个提交都可独立构建并通过所涉包的测试（已在隔离 worktree 中逐个验证）。

| Commit | 类型 | 说明 |
|---|---|---|
| `479d5c3` | `fix(identity)` | 成员关系解析失败关闭；会话角色只取会话所绑定租户；续期时区分存储故障与令牌无效 |
| `ff6eac1` | `fix(webapi)` | 旧版 `/api/*` 按租户门禁；宿主机与裸库接口仅平台所有者；SaaS 禁用 setup；绑定接口仅部署所有者；续期存储故障返回 503；CORS 与安全头移到认证之外 |
| `7dd4eb6` | `fix(configstore)` | 导入前脱敏凭据，并清洗早期版本已明文写入的快照 |
| `582f9d7` | `fix(db)` | 建表后收敛 V3 扩列；转发表补齐唯一键与索引；`SET sql_mode` 内联字面量 |
| `e9f072d` | `fix(sakura-qa)` | 非回环监听要求独立密钥；`QA_BOT_WORKERS>1` 时仍同步执行处理器 |
| `623b8e8` | `fix(billing)` | 多模态不重复计费；回收过期敞口；重放结算释放残留敞口；设置部分更新；订单不跨租户入账；短密钥摘要不泄露 |
| `c3c992b` | `fix(llm)` | 兜底估算不计入内联 base64 图片 |
| `d3d1e83` | `fix(wiki)` | 19 处位置 `INSERT` 改显式列名；新增对照 DDL 的静态一致性测试；CI 门禁扩到全部包 |
| `7f9bd41` | `fix(webui)` | 收到 401 先续期再重放；存储不可用时不登出 |
| `8702485` | `fix(botapi)` | 未接入事件总线时 Webhook 返回 503 |

---

## 5.6 Bot-First 资产接入（2026-11-25）

- `ff1b562` 在「社区与频道群组」提供 15 分钟绑定链接。操作者打开主 Bot 私聊，使用 Telegram 原生选择器选择频道或群组，再返回 WebUI 确认。群组与频道统一走私聊，因为 `startchannel` 不会回传启动参数。[Telegram 深链规范](https://core.telegram.org/api/links#groupchannel-bot-links)
- V6 为短期 Challenge 和回执建立 `chat_bind_challenges`。使用令牌摘要以及 `(bot_id, picker_id)` 唯一索引路由 Telegram 回执。已关联 Telegram OIDC 的账号须从关联身份发起选择。本地账户使用私聊链接和选择器确认授权。Web 确认绑定到原租户、原社区和原平台账号，实时调用 `getChatMember` / `getChat` 核验权限及元数据。写入资产与完成 Challenge 同事务提交，冲突由 `managed_chats.telegram_chat_id` 唯一键判定。
- 本轮交付受管资产的登记与列表。Guard、总结、计费配额和转发的租户化接线仍待完成。
- `go test ./...`、`go vet ./...`、全包租户 SQL 门禁、54 个 WebUI 单测及构建通过。隔离的 MySQL 8.4.10 通过 V5→V6、重复迁移和并发抢占。浏览器使用测试响应验证发起、等待回执、确认及列表更新，并检查 390 px 布局。
- `linux-server:/root/Sakura-Bot` 已运行 `sakura-bot:saas-3.0-bind-ff1b562`，主 Bot 和助手进程在线。生产探针确认 V6、WebUI、公开 Wiki、登录态生成 Challenge，以及缺少回执时返回 `409 BIND_RECEIPT_REQUIRED`。真实 Telegram 客户端选择频道或群组并完成绑定的验收待进行。
- 迁移前备份为 `/root/Sakura-Bot/backups/sakura_bot_pre_bind_v6_20261125_202959.sql.gz`。应用回切可使用下面的镜像，保留增量表。

```bash
cd /root/Sakura-Bot
SAKURA_BOT_IMAGE=sakura-bot:saas-3.0-bind-prev-6e313d7a5de2 docker compose up -d --no-deps --no-build --pull never sakura-summary-bot
```

---

## 5.7 P3 自部署 SQLite 有界检索

- `0f8afa0` 已部署到 `linux-server:/root/Sakura-Bot`。主 Bot、助手和 WebUI 沿用现有 SQLite 索引与查询入口。生产探针读到 290 条总结向量、23,946 条消息向量，容器健康。
- 每进程的总结、消息集合各有 16 MiB 的缓存估算预算，小集合按版本缓存。超过预算的集合用独立只读连接逐行评分，保留精确 Top-K，再读取命中文档。全库查询的评分和正文读取使用同一 WAL 快照。隔离测试验证了写入可以在扫描期间提交。[SQLite WAL 并发说明](https://www.sqlite.org/wal.html#concurrency)
- 在服务器上用线上索引的只读备份和 `GOMEMLIMIT=96MiB` 比较新旧 Linux 二进制。全库、单集合、频道与时间过滤共五组查询的结果摘要一致。

  | 指标 | 原版 | 有界检索 |
  |---|---:|---:|
  | 冷启动后的首次全库查询 | 3,250 ms | 852 ms |
  | 热全库查询中位耗时 | 135 ms | 486 ms |
  | 探针回收后的保留堆 | 135.9 MiB | 2.6 MiB |

- 全量 Go 测试、`go vet ./...`、租户 SQL 门禁通过。回切可使用 `sakura-bot:saas-3.0-rights-598e8a9`，上线前的 SQLite 备份在服务器的 `/root/sakura-vector-search-4tUC0qZp/index-fixture/`。

---

## 5.8 P3 受管会话私有向量 API

- `608ac22` 已部署到 `linux-server:/root/Sakura-Bot`。线上以现有受管会话验证了分区 SQLite 的模型探测和检索，使用 `BAAI/bge-m3`、1024 维。主 Bot、助手、旧向量库及公开 Wiki 探针正常。回切镜像为 `sakura-bot:saas-3.0-vectors-0f8afa0`。
- 服务端从已登录租户和受管会话读取归属，仅租户范围的所有者和管理员可操作。分区包括租户、社区、受管会话、模型 ID 与维度。解绑后旧会话 UUID 失去 API 访问权限，旧分区的物理清理仍待接入生命周期任务。
- 自部署默认使用 `VECTOR_DB_PATH/private-v1` 下的 SQLite WAL 分区，每进程最多缓存 4 个分区。配置 `QDRANT_URL` 后使用 Qdrant，可通过 `QDRANT_API_KEY` 提供访问凭据。SaaS 或多副本模式的私有索引需要配置 Qdrant。同一模型与维度共享一个 Qdrant collection，搜索和删除携带租户、社区、会话及私有可见性过滤。[Qdrant 多租户过滤](https://qdrant.tech/documentation/manage-data/multitenancy/)
- 全量 Go 测试、静态检查与 SQL 门禁通过。使用真实 Qdrant 1.18.1、有 API Key 的隔离实例完成 20 轮验证，覆盖两个客户端并发初始化与写入、租户重复文档 ID、会话及模型隔离、同一文档覆盖及幂等删除。
- 三节点 Qdrant 1.18.1 使用每分片三个副本和两个写入确认。读取改用 `quorum`，停掉固定写入主节点后，其余两个节点的查询继续按租户和会话过滤。`strong` 写入在固定主节点失联时返回失败。恢复该节点后，停掉 Raft 主节点并观察到重选，随后在存活节点间验证更新及删除。失联节点重新加入后，验证删除结果及另一租户的数据。单节点回归通过，临时节点已清理。[Qdrant 一致性说明](https://qdrant.tech/documentation/scaling/consistency-guarantees/)

以下接口使用 WebUI 会话认证。基路径为 `/api/v1/communities/{community_id}/managed-chats/{asset_id}/knowledge`。

| 方法 | 相对路径 | 请求或结果 |
|---|---|---|
| `GET` | 根路径 | 返回部署当前的 `model`、`dimension`、`backend` |
| `PUT` | `/vectors` | 提交 `model` 和 `points`。每条记录包含 `id`、`text`、`vector`，同分区同 ID 覆盖 |
| `POST` | `/search` | 提交 `model`、`vector` 和可选 `limit`。返回 `items`，每项包含 `id`、`text`、`score` |
| `DELETE` | `/vectors` | 提交 `model` 和 `ids`，删除对应记录 |

当前 API 使用 `EMBEDDING_MODEL` / `EMBEDDING_DIMENSION` 指定的模型，向量由调用方提前生成。写入或删除每批至多 32 条，检索默认 20 条、上限 50 条。更换不兼容的 embedding 模型时为新模型设置不同 ID，使存量记录与新模型保持隔离。

---

## 5.9 P3 受管频道私有归档

- `17bb516` 已部署到 `linux-server:/root/Sakura-Bot`，V7 新增归档配置和源消息表，保留 V1–V6 的迁移校验和。线上验证了受管频道的鉴权查询、默认关闭状态和空源列表。现有向量库、主 Bot、助手及公开 Wiki 探针正常。
- 租户管理员可在「已接入的频道与群组 → 频道归档」开启或暂停。首次开启后，主 Bot 收到的新频道文字消息和媒体说明会进入当前绑定的归档。暂停期间保留已归档内容，Telegram 撤回和清空说明仍可清理原正文。取消接入时归档随绑定清除，确认框会提示这一行为。
- Telegram 频道 PTS 用于对同一消息的重复和乱序事件去重。归档为每次提交分配单调版本，迟到的其他消息也会出现在增量页。来自其他租户的频道实时事件会跳过默认租户的旧处理链。托管模式中，未绑定频道的实时事件也不会进入该处理链。[Telegram 频道更新顺序](https://core.telegram.org/api/updates#message-related-event-sequences)
- 源消息增量路径已接线。自动向量化、助手问答检索、历史回填以及归档写入失败后的独立重试仍待实现。

接口前缀为 `/api/v1/communities/{community_id}/managed-chats/{asset_id}/knowledge`，使用租户所有者或管理员会话。

| 方法 | 路径 | 用途 |
|---|---|---|
| `GET` | `/archive` | 查看开关、开启时间和当前归档版本 |
| `PUT` | `/archive` | 提交 `{"enabled":true}` 开启，提交 `{"enabled":false}` 暂停 |
| `GET` | `/sources` | 可传 `after_revision`、`after_message_id`、`limit`。返回 `items`、`next`、`has_more`，下一页沿用 `next` 中的两个游标字段 |

全量 Go 测试、SQL 门禁、57 个 WebUI 测试和构建通过。隔离 MySQL 8.4.10 三轮验证 V6→V7、并发写入、去重、撤回和解绑清理。浏览器覆盖开启、暂停、保存失败及 390 px 布局。迁移前备份在服务器的 `/root/sakura-private-archive-ptWaKIww/managed-chat-schema-before-v7.sql.gz`，回切镜像为 `sakura-bot:saas-3.0-knowledge-608ac22`。

---

## 5.10 控制台身份、租户模型调用、钱包充值及私有索引（2026-11-26）

- **控制台登录**沿用已在 Telegram 登记的 HTTPS Origin 和 Wiki OIDC 回调。登录、关联本地账户、公开 Wiki 阅读各自绑定到一次性授权意图。新租户用邀请进入自己的社区，已有本地用户用有效平台会话、当前密码和 Telegram 授权关联账户。托管模式下运营方使用 `PLATFORM_OWNER_TELEGRAM_IDS` 明确指定可通过 Telegram 获得平台所有者身份的账号。新签发的平台访问会话有效期 15 分钟，刷新期为 14 天。
- **模型试用与定价**在现有账单页和平台运维页 `/admin/pricing` 提供。本节记录 V9 最初的环境变量配置方式。当前模型池与定价流程见 §5.19。租户可开启 AI，按展示的报价进行一次真实调用。`POST /api/v1/ai/completions` 也支持使用本租户保存的 BYOK 凭据。V9 当时保留了原业务的单独模型配置。当时接入新账本的范围是这一推理入口，旧 Telegram QA、总结、Wiki 的费用归集以及模型调用期间进程崩溃后的结算恢复仍待接入。
- **托管受管频道配额**在最终确认绑定的同一数据库事务内按租户串行核验。套餐在宽限期内沿用原额度，超期按免费额度限制新增。重复确认已完成的 Challenge 返回已绑定资产。自部署保留原有接入方式。
- **钱包充值**在租户所有者的账单页使用原生 Stripe Checkout。`STRIPE_SECRET_KEY`、`STRIPE_WEBHOOK_SECRET`、`STRIPE_RETURN_URL` 配置完整后显示支付按钮。返回地址填写本实例的 HTTPS 账单页。Webhook 路径为 `/api/v1/payments/webhook/stripe`，订阅 `checkout.session.completed` 和 `checkout.session.async_payment_succeeded`。服务器创建 USD 报价，按已付款会话 ID 匹配本地订单。金额、币种一致后，在同一事务中核销渠道事件、追加钱包流水并推进订单状态。签名、重复事件、并发确认和失败回滚使用模拟回调验收。真实商户清算、退款争议、自动扣费与订阅续费仍需单独验收。[Stripe Checkout](https://docs.stripe.com/checkout/fulfillment)
- **现有自建支付中转**使用已配置的 `PAYMENT_WEBHOOK_SECRET_*` 校验 HMAC。中转方需先由租户经 `POST /api/v1/billing/checkout` 下单，携带 `Idempotency-Key` 和 `{"provider":"paddle","amount_cents":500}`，再使用返回的 `external_order_id` 对接实际付款。签名回调提供 `external_order_id`、`external_event_id`、`amount_micros`、`currency`。应计租户和 Credits 取自订单。运营者现有手动入账入口继续可用。
- **频道归档语义索引**在原归档弹窗中单独开启，使用 MySQL 游标记录重试进度。SaaS 与非默认租户需选择自己的嵌入凭据。搜索按源消息当前版本校验，撤回和停用即时阻止召回。派生索引异步清理并与手工向量分开。当前检索入口为受管频道归档弹窗，Telegram 助手跨频道查询和历史回填仍待接线。
- **迁移**新增 V8 私有归档索引任务和 V9 支付事件回执。`sakura-main --migrate-platform` 可以在启动新实例前单独运行版本化迁移，数据库使用 `MYSQL_*` 配置。可选 `MYSQL_UNIX_SOCKET` 指向本地套接字。上线时先备份数据库，复核恢复副本上的迁移和重跑结果，再切换镜像。

---

## 5.11 独立托管控制台、推理结算恢复与团队协作（2026-11-26）

`sakura-main --control-plane` 启动带数据库会话的独立控制台，可在没有 MTProto 会话、个人手机号或 Telegram 凭据的情况下使用本地账号、邀请、团队及账单功能。新实例上的管理员通过服务器命令 `--bootstrap-owner` 创建。部署文件及配置示例见 [托管控制台部署](../deploy/saas.md)。服务器仅挂载租户 API 和控制台 OIDC 回调，菜单按当前会话可用的接口展示。

- V10 为租户模型试用保存准入、发送、用量与结算记录。已保存用量的请求可自动补结算。无法确认上游结果的调用保留财务敞口，在 `/admin/pricing` 核对。恢复不会再次请求上游。V9 中缺少价格快照的历史记录需要运营方提供可核对的历史价格版本或免除费用。
- V12 支持平台内已有用户的双方确认邀请、跨租户切换、内置角色与多社区授权、所有权移交、撤权和移除。社区、成员和受管资产在写事务内校验套餐。切换租户会轮换会话，旧标签页携带旧租户标识的写入会被拒绝。平台所有者可从 `/admin/invites` 管理注册邀请码。团队邀请位于 `/team`。
- 在两个同时运行的 SaaS 控制台进程和独立 MySQL 8.4 实例上，已从首次所有者登录实测到邀请注册、社区配额、团队加入、切换和移除后撤销。树内测试还覆盖最后一个席位和最后一个社区的竞争。财务恢复、成员配额和 Telegram Webhook 的隔离 MySQL 集成测试均连过三轮。
- 现阶段 Telegram Webhook 的租户业务范围如下。旧版 QA/总结/Wiki 调用的租户计费、自定义角色及临时授权到期、跨频道知识共享、专用 UserBot 托管、自动化工作流和注销清除等仍在整体路线图内。

### 主 Bot Webhook 配置与投递运维

控制面角色 `sakura-main --control-plane` 支持主 Bot 的私聊绑定选择器、选择回执、受管频道新消息与编辑归档。每个实例使用同一 MySQL，V11 保存收件回执、处理租约、发送配额和归档事件时间。

- 设置 `TELEGRAM_BOT_TOKEN` 和 `TELEGRAM_WEBHOOK_SECRET` 启用 `POST /webhooks/telegram/bot/main`。反代需要透传 `X-Telegram-Bot-Api-Secret-Token`。可用 `TELEGRAM_WEBHOOK_PUBLIC_URL=https://域名/webhooks/telegram/bot/main` 在启动时向 Telegram 注册该地址，并保留待处理更新。其他方式已完成注册时可留空。切换前先确认这个 Bot 当前的接收端，Telegram 每个 Bot 使用一个 Webhook。[Telegram Webhook 参数](https://core.telegram.org/bots/api#setwebhook)
- 常规自部署继续通过 MTProto 收取绑定事件。同一 Bot 同时运行旧主进程和 Webhook 控制面时，在旧主进程配置 `TELEGRAM_BINDING_TRANSPORT=webhook`，将绑定选择器交给控制面唯一发送。其他旧功能仍依赖原运行角色。Bot API 的普通频道更新涵盖新增和编辑，撤回继续依赖有权限的 MTProto 监听。仅启动控制面时，Telegram 普通频道撤回无法同步。[Telegram 更新类型](https://core.telegram.org/bots/api#update)
- 本版本启用 `main` 账号。控制面只接受已验签的投递。频道内容入队前检查归档授权，消费时再校验租户、社区和绑定 UUID。未接入频道、未授权正文及未支持的消息类型只留下不含正文的去重回执。每个 Bot 账号与 Telegram Bot ID 独立去重。先前已入队的同频道更新按编号处理，迟到事件再按源版本校验。
- 绑定发送共享 MySQL 中的账号、租户和目标会话配额。明确的 Telegram 429 按 `retry_after` 延后。对已发出请求但未收到明确确认的 `sendMessage`，记录 `unknown`，避免重复发送。用户可重新打开有效绑定链接。独立存储故障或可重试的发送最多尝试 10 次。
- 平台所有者可在 **平台运维 → Telegram 投递** 查看最近的异常和状态计数。仍在 24 小时窗口内的 `failed` 更新支持重新入队。已完成、拒绝和送达未知的任务会清除载荷，队列表按 48 小时窗口分批清理。运维 API 为 `GET /api/v1/admin/telegram/webhooks/main` 和 `POST /api/v1/admin/telegram/webhooks/main/{update_id}/retry`。

### 受管群 Sakura Guard

V13 为每次群组绑定保存独立策略和案件。控制台「社区与频道群组」中，租户所有者、租户管理员或该社区管理员可打开群组的 **Sakura Guard**，先用「仅记录」核对命中，再选择「删除命中消息」。社区审核员可查看案件、复核及取消仍在队列中的删除。新绑定默认关闭。策略按版本保存，同时修改会提示重新加载。

- 每群最多 24 条规则，规则可针对消息正文、媒体说明或链接。关键词使用现有 Guard 的归一化匹配，正则在保存时校验并在匹配时使用现有时间预算。Bot API 的隐藏链接也参与链接匹配。配置删除模式及实际执行时分别检查主 Bot 的权限，执行前另行查询发言者群身份。群主、管理员、匿名身份和身份无法确认的消息不会执行删除。[Telegram 删除消息权限](https://core.telegram.org/bots/api#deletemessage)
- 主 Bot Webhook 需接收 `message` 与 `edited_message`。由控制面注册时会提交所需更新列表。主 Bot 收到普通成员群消息后，只将匹配证据的短摘录写入对应绑定的案件。执行删除之前已入库的正常编辑、人工取消、策略变更或解绑都会阻止该旧任务。相同 Telegram 消息删除重试时，已不存在的消息按实际状态记录。Custom Bot 的绑定选择器和自部署原有的 Guard 规则独立运行。迁移同一群时应关闭旧规则后再启用新策略，避免两个处理端同时执行管理操作。
- 「案件」和「审计记录」各显示最近 50 条。清理任务保留案件及审计 30 天，仅用于防止迟到编辑覆盖的无命中版本标记保留 48 小时。解绑会清除该绑定的 Guard 记录。接口前缀为 `/api/v1/communities/{community_id}/managed-chats/{asset_id}/guard`，支持 `GET/PUT` 策略、`GET /cases`、`GET /audit` 和 `POST /cases/{case_id}/review`。

## 5.12 频道 AI、自有 Bot 与付费服务期（2026-11-26）

- V13 支持上一节的受管群 Guard。V14 在受管频道归档页接入频道总结和问答。租户管理员选择平台模型或本租户 BYOK 并开启功能，获授权的社区管理员可以调用。用量及恢复记录保存租户、社区和频道归属。问答优先检索私有索引，未启用索引时只在最近 100 条归档中匹配关键词。交付答案前会重新校验来源和权限，页面展示原始 Telegram 消息链接。
- V15 支持租户自有 Bot 的加密凭据、专用 Webhook 账户、独立发送配额、租户内白标绑定、轮换和停用。`CUSTOM_BOT_WEBHOOK_ORIGIN` 为公开 HTTPS 来源，亦可由主 Bot 的 `TELEGRAM_WEBHOOK_PUBLIC_URL` 推导。同一 Bot ID 全平台唯一，平台主 Bot 和助手预留。真实 Telegram 注册和授权需要对应租户的 Bot 和域名。
- V16 支持账单页通过 Stripe 一次性购买按月或按年的预付服务期，按成交时的价格与每月赠金建单。下单成功后等待已验证的付款回调，服务期按付款顺序衔接。运营方可在 `/admin/tenants` 登记已确认的线下收款，凭证编号重复提交不会再增加服务期。月度赠金的进度持久化，可跨副本补发。银行卡自动续费、主动自动充值、退款及争议对账仍待实施。
- `72e22e9` 的独立控制台已在 `linux-server:/root/Sakura-Bot/hosted` 启动，监听 `127.0.0.1:8082`，使用独立 `sakura_saas` 数据库和 Qdrant。运营账号为 `owner`，初始密码位于服务器权限为 `0600` 的 `/root/Sakura-Bot/hosted/owner-password`。原 `127.0.0.1:8081` 实例使用 `ed70603`。对新租户、套餐和 Bot 的写回归均在隔离库运行。

### 受管频道分发

托管控制台的「内容与互动 → 自动转发」可在同一社区的两个受管频道之间配置原生转发或复制。新规则默认为暂停，启用时检查主 Bot 的来源频道管理员身份、目标频道发布权和来源内容保护。创建规则会在同一事务内检查套餐数量、重复路由和循环。删除规则或解绑资产会删除对应的投递映射，保留 Telegram 上已发布的消息。

- 主 Bot 的 `channel_post` 和 `edited_channel_post` 直接驱动 V17 发件记录，独立于私有归档开关。复制和原生模式都使用 Telegram 已授权的消息引用。首次发送、同步编辑前检查消息保护标志与来源频道实时状态。保护内容会显示为已阻止。富文本保留 Bot API 实体及 UTF-16 偏移，支持文本、说明和兼容媒体的原位编辑。Telegram 不允许的编辑会显示具体状态。[Telegram 消息字段](https://core.telegram.org/bots/api#message)
- 相册按 `media_group_id` 收集，经 2 秒静默窗口使用 `copyMessages` 或 `forwardMessages` 批量发出。Telegram 不提供相册总张数。晚于已发布批次到达的成员不会被单独补发，数量不符的回执记为送达未知。创建目标消息的回执不确定时停止自动重发，防止重复发布。受限流、短暂故障或可修复权限问题影响的记录支持在「投递记录」查看和安全重试。[Telegram 批量复制](https://core.telegram.org/bots/api#copymessages)
- 实际收到的 MTProto 源频道撤回按规则处理，可保留目标、标记撤回或同步删除。仅运行控制面时，普通频道撤回无法从 Bot API 获取。观察到目标被人工编辑、内容和上次同步不一致时，保留冲突状态。媒体组跨批次重建、断线历史比对、外部 UserBot 来源和 AI Smart 改写仍待实现。[Telegram 更新类型](https://core.telegram.org/bots/api#update)

接口前缀为 `/api/v1/communities/{community_id}/forwarding/rules`。支持列出、创建、按版本更新与删除规则，`GET /{rule_id}/deliveries` 查看最近 50 条投递，`POST /{rule_id}/deliveries/{mapping_id}/retry` 重试可安全重做的记录。

## 5.13 内容分发、授权共享、对象存储与工作流（2026-11-26）

- V17 在托管工作台提供受管频道之间的原生转发和复制，保留 Telegram 实体、相册映射和编辑版本。撤回有独立策略，目标已人工编辑或首次发送结果不明时保留异常记录供复核。普通频道撤回依赖有权限的 MTProto 监听端。外部来源、停机历史补偿和 AI Smart 改写仍待接入。
- V18 对共享归档执行来源租户显式授权与平台审核，使用独立的统一嵌入空间。提问方可选择最多八个已授权频道。查询前、交付前及打开引用时均核对授权和源版本。真实 Qdrant 1.18.1 三轮测试中，上游嵌入阻塞时，撤回授权至确认旧引用失效的耗时为 1.17–1.95 毫秒。
- V19 在社区页提供私有媒体上传、下载与删除。自部署可用 LocalFS，托管实例可配置私有 S3 兼容桶。Wiki 封面与读者头像支持 `mirror` 双写、`object` 校验后释放库内副本和 `restore` 回填。回切旧版前，以 `GET /api/v1/admin/media/migration` 的 `legacy_blobs_ready` 核实恢复结果。真实 MinIO 已验证签名读写、匿名拒绝、租户作用域及删除，MySQL 8.4 已验证并发空间配额和 Wiki 图片迁移、回填，均使用合成数据。
- V20 社区工作流支持手动运行、频道接入、归档变更和按租户时区的 Cron。编辑器提供条件分支、预演、版本快照、站内通知、显式授权的标签动作、持久化等待、人工审批和取消。资产接入或有效消息变更与发件箱写入使用同一事务。消费者按受管会话排序，失败退避，重复失败进入可重试的待处理记录。审批、来源版本和作者当前角色在执行时核验。工作流中的通知可在该社区的执行记录中查看。
- `ee03db1` 已升级 `linux-server` 的现有 Bot 和独立托管实例，两个数据库均已验证 V16。继续部署时使用 [托管控制台部署说明](../deploy/saas.md)。

### 租户导出和注销

托管实例的「团队 → 租户数据」支持租户所有者创建 ZIP 快照、申请注销和撤销。写请求要求当前平台账户会话、同源校验和会话 CSRF 值，服务器重新读取成员关系。保留的部署默认租户承载全局兼容数据，只开放导出。注销针对租户，个人平台账户及其在其他租户的成员关系继续独立存在。

- 导出读取一致性快照，按白名单输出 NDJSON。内容包括社区、受管会话、可归属本租户的总结与 Wiki 正文、私有归档、转发/Guard 规则、审计、钱包和账单，以及校验摘要后的私有媒体。配置快照仅导出已识别的非敏感设置。平台用户密码、第三方密钥、UserBot Session、身份证明、Webhook URL 和内部队列载荷都不作为导出字段。ZIP 以 2 MiB 分片保存在对象存储中，有效期 24 小时。下载需要当前所有者会话和 10 分钟有效的随机票据。
- 所有者输入当前租户 ID 后进入 7 天冷静期。成员登录时会看到通知，控制面对业务写入实施冻结，共享检索随租户状态立即失效。到期后后台吊销租户会话、撤销共享并清理业务数据。MySQL 清理按外键依赖及租户键分批执行，发现异常跨租户外键时保留数据并等待修复。通过绑定关系保存的频道会解除登记，此流程不会代用户在 Telegram 退群或删除消息。
- S3 / MinIO 按精确租户前缀清理对象、历史版本、删除标记和未完成的分片上传。部署凭据需要相应的版本列举和分片清理权限。Qdrant 对所有 Sakura 私有模型集合使用租户过滤删除，并核验剩余点数为零。停用或迁移过的对象/向量后端需要以对应配置重新挂载。LocalFS 限制在租户目录内；旧版 SQLite 匿名分区若仍无法确认归属，清理会报告失败，保留待核对的分区。[S3 对象版本删除](https://docs.aws.amazon.com/AmazonS3/latest/userguide/DeletingObjectVersions.html)
- 注销完成后仅留不含租户 ID、账号、原始订单号及备注的对账记录和注销摘要，所有者可在冷静期保存核对凭据。未结敞口或需要人工核对的 AI 用量会延后清理。余额按实际金额留存用于核对，流程不会自动退款。运营方可设置 `TENANT_FINANCIAL_RETENTION_DAYS`，从注销完成日起计算脱敏记录到期时间，默认 0 表示由运营方决定清理周期。平台所有者可用 `GET /api/v1/admin/tenant-lifecycle` 查看排队阶段及阻塞原因。备份、Telegram 远端内容和已下载的副本由各自的保管方管理。

## 5.14 托管 Worker、受控 Agent、租户生命周期与外部集成

- V21 引入独立 `sakura-worker` 和租户自选 MTProto 账号。使用官方 QR 认证与 SRP 证明，数据库内的 Session、PeerCache 和临时授权信息按租户加密并带租约围栏。指定频道历史回填会校验当前 Telegram 身份、频道管理权、受管归属、归档开关和内容保护，不触发实时转发。启用方式见[托管部署](../deploy/saas.md)。独立 Edge Relay 属于后续工作。
- V22 Agent 每次执行绑定一个社区和受管资产。模型轮次经过用量准入，L0 查询、L1 草稿、L2 显式预授权标签、L3 审批后删除指定草稿均使用注册工具。任务支持重启恢复、超时、取消、重复步骤和轮数限制。审批绑定到特定步骤与参数，可使用控制台或已关联 Telegram 身份；模型响应不确定的轮次停止重发。
- V23 团队页支持租户所有者导出脱敏数据、申请注销和在 7 天冷静期内撤销。后台按租户清除业务行、对象及向量，并单独保留核对所需的脱敏财务记录。后端无法确认对象归属、存储可用性或未结敞口时转入待复核。部署默认租户承载兼容业务数据，只开放导出。运维备份保留期由部署方管理。
- V24 社区 API 密钥具有资源与动作范围，持久化哈希，支持轮换、撤销和到期。签名 Webhook 通过事务发件箱投递元数据。在实际拨号时复核公网地址，按租户分配发送机会，网络重试沿用同一投递 ID。外部 API、HMAC 验签及额度说明见[集成文档](../deploy/saas.md#社区-api-与签名-webhook)。
- `8e0890f` 已在现有 Bot 和托管控制台运行，两个数据库均已验证 V20。托管媒体桶位于独立私有网络，应用仅持有该桶的操作权限。服务已升级至上游 `RELEASE.2025-10-15T17-29-55Z`（`9e49d5e`），已使用同一数据卷验证签名访问与匿名拒绝。[MinIO 上游安全修复版](https://github.com/minio/minio/releases/tag/RELEASE.2025-10-15T17-29-55Z)

### 托管群助手与共享 Bot 调度

V27 允许控制面使用独立 Assistant Bot 为受管群提供频道问答与总结，无需 UserBot Session。设置 `HOSTED_ASSISTANT_BOT_TOKEN`、`ASSISTANT_WEBHOOK_SECRET`，并将 Telegram Webhook 指向 `/webhooks/telegram/bot/assistant`。设置完整的 HTTPS `ASSISTANT_WEBHOOK_PUBLIC_URL` 会在启动时注册该地址。主 Bot、租户 Custom Bot、已配置的旧轮询 QA Bot 和托管助手使用各自的身份。常规自部署保留原来的接收方式。

1. 将专用助手添加为目标群管理员；主 Bot 需要继续担任来源频道管理员。在来源频道开启归档、所需的 AI 功能和租户模型。
2. 租户所有者或管理员在「社区与频道群组 → 目标群 → 群助手」选择同社区来源，设置命令别名、受众及操作，并确认向全群公开答案和引用。使用平台模型时会锁定当前报价；变更模型授权或价格后需要重新确认。在群里执行 `/ask 别名 问题`、`/summary 别名`。私聊的格式为 `/ask 群ID 别名 问题`、`/summary 群ID 别名`，需要已关联 Telegram 身份且有该社区访问权。
3. 群问答可明确授权普通群成员；管理员受众或总结操作同时要求实时 Telegram 群管理员身份及本租户/社区管理角色。不接收匿名管理员、频道马甲、转发的指令或不属于原绑定的投递。主 Bot 支持回复一条群消息并发送 `/guard_review` 复核其案件，按群配置执行 `sync_moderator` 或 `strict_webui_only`。Telegram 对其他成员身份查询的可靠性取决于 Bot 管理员身份。[Telegram getChatMember](https://core.telegram.org/bots/api#getchatmember)
4. 仅采纳当前频道授权、归档修订和主 Bot 已从 Telegram 确认可跨聊天引用的消息。旧归档缺少消息保护标志时仍可用于原有 WebUI 私有查询。受保护频道、受保护消息及撤回或已编辑的旧证据会阻止外发。发送前复核真实成员资格，并锁定本地授权、证据修订及相关平台角色。Telegram 平台自身的实时撤权与已经发出的网络请求仍可能竞态。
5. 请求使用租户账本及稳定的 Bot/update 幂等键。完整回答生成后按 Telegram 消息长度分段并保留话题 ID、服务端引用链接、费用归属。模型输出已记账但结果未能持久化、或 Telegram 第一次发送回执不明时，任务标为 `unknown`，避免重复付费或重发。明确的 429 保留已生成分段和发送游标。

共享 Bot 发送分为 P0 安全、P1 交互、P2 AI、P3 后台。跨副本同时限制 Bot、租户和 Chat，P2/P3 的合计速率和突发最多使用平台默认容量的 70%，后台自身最多使用 50%；媒体组按消息数扣除容量。相同优先级在有待处理任务的租户间轮转，同分区保持顺序。配置 `REDIS_URL` 时使用同槽 Lua 原子判定；故障时延后操作。未配置 Redis 时使用 MySQL 事务桶。单个 Chat 的 429 首先在该 Chat 冷却，5 秒内不同 Chat 连续触发则升级为同 Bot 冷却。每个租户每分钟受理最多 24 个助手命令，每名用户最多 4 个，每个租户最多 32 个排队/在途请求，同时只允许一个该租户的助手生成分区活动。平台运维的「Telegram 投递」可切换所选账号查看状态。[Telegram Bot 发送限制](https://core.telegram.org/bots/faq#my-bot-is-hitting-limits-how-do-i-avoid-this)

## 5.15 原实例部署与 V25–V29

- V25–V28 增加可选 Edge Relay、明确授权的自动充值和钱包续期、托管群助手、共享限流和加密运行配置。旧自动充值偏好本身不会签发扣款授权。默认租户配置和隐藏状态可在回切前导出为原格式。
- V29 直接通过原有 `sakura-main`、WebUI 和 QA 长轮询接入租户功能。主账号 MTProto 收据按 Bot 及事件摘要去重，同一 QA 长轮询按实际租户归属分流。原 Wiki、登录、受管会话和后端保留在既有服务与数据库。
- 原地切换前应核对旧监控及调度资产、显式 Guard 群、实际频道 ID 与已有 peer 缓存。归属冲突以数据库绑定为准。隐藏状态及媒体的恢复演练使用独立恢复副本。原地部署的操作步骤见[说明](../deploy/saas-inplace.md)。

### 生产原地切换验收

- 源码已同步到原工作目录，原有 `start.sh` 与三份本地提示词的校验和在切换前后相同。部署沿用已有 Git 用户修改、Compose 项目、端口、反向代理、数据库和数据卷。Redis、Qdrant 与私有对象存储使用同项目的内部服务。
- 在原库完整备份的恢复副本上完成 V24→V29、重复迁移和运行配置往返。3 个原 LocalFS 媒体对象逐项核验源与目标的大小和摘要，保留原 ID、Wiki 引用及本地源文件。
- 原登录会话在切换后仍绑定原租户。原有用户、身份、受管频道均通过数据库基线核对。原主 Bot 和 QA 的 Telegram 身份已通过只读 `getMe` 确认，两者的 Webhook URL 均为空。进程表确认 QA 仍是原主进程唯一的助手子进程。
- Docker 健康检查和 MySQL、Redis readiness 通过。公网登录入口和公开 Wiki API 均返回 HTTP 200，HTTPS 会话报告 `deploy_mode=saas`、OIDC 可用。原有 6 个公开频道及已发布封面可读取。
- 回切资料位于同一服务器 `/root/Sakura-Bot/backups/saas-inplace-kkS1zR0d/`。旧的临时应用容器及网络已移除，原临时库已备份、登录账号已锁定。隔离恢复演练的 MySQL 进程及其临时数据目录已清理。

### V32 租户所有者批准的排障工单

- SaaS 平台所有者可在 `/admin/break-glass` 授予现有账号排障席位。租户所有者在团队页选择受管群组或频道并提供资源代码，可选填一条已归档消息的 ID。运维人员提交固定范围、排障理由及 1–60 分钟有效期。计时从申请时开始。
- 只接受来源租户当前所有者审批。审批人和申请人须不同。应用在读取时核对数据库会话、运维席位、原审批人的成员关系、资源归属及工单期限。版本变化、部门换岗、所有权变更、撤销和到期都会使原授权失效。诊断返回绑定、归档及 Guard 状态；单条消息读取限审批时的消息版本。
- 每次已识别工单的读取、拒绝及审批提交至独立的追加式审计链。读取前要求审计与链头更新在同一数据库事务内提交。平台和租户所有者可在各自授权的工单中查看审计。创建 V32 触发器需要迁移账户具备 MySQL `TRIGGER` 权限，开启二进制日志的部署还需满足实例的触发器创建策略。数据库管理员仍控制数据库权限与备份。
- 租户导出包含工单元数据和审批结果。擦除租户时清理工单、理由与审计盐，审计表保留不含正文、账号 ID 或租户 ID 的摘要。会话、凭据、其他资源及通用租户后台均不在工单读取范围内。
- 隔离验收命令为 `go test ./internal/webapi -run '^TestMySQLBreakGlassHTTP$' -count=3`。通过 `MYSQL_TEST_DSN` 指向专用 MySQL 8.4 测试实例；测试自建随机数据库，使用合成账号、消息和独立的审计故障注入触发器。

## 5.16 原实例的 V30–V33 升级

- V30 的公开注册开关在原有邀请码页。初始为邀请制。平台所有者启用公开注册后，密码或首次 Telegram 登录会创建独立租户和社区。已有账户、邀请及登录关联继续使用原身份。两个入口共享数据库限额。
- V31 在现有转发规则中增加 AI 改写。规则所有者确认来源、目标和模型价格后才会调用模型。账单按规则与源消息版本去重，保留已生成的文本以处理明确的 Telegram 限流。结果不确定的外部写入可在投递记录中核查。
- V32 将运维排障限定在单个操作者、资源和有效期。租户所有者从团队页批准或撤销，已批准的消息版本改变后须重新申请。工单操作与每次读取均有审计。开启 MySQL 二进制日志的部署可用现有数据库管理员通过本机 Unix socket 执行一次 `sakura-main --migrate-platform`，以安装审计触发器。
- V33 可在原容器内运行 `docker exec sakura-bot sakura-main --backfill-channel-ids`。命令按每批 64 行处理原租户的总结、画像、Wiki 频道与总结水位，以主键游标续跑。邀请链接只在映射表中留下摘要。未解析及有冲突的记录可在运维页由原租户所有者确认，再执行同一命令回填。公共入口、Bot 账号和已验证的资产归属保持在原服务上。

V33 后仍待实现的 RFC 范围包括租户独立 Wiki 的创作、审校、发布和自定义域登录，普通业务角色的自定义与到期，旧 QA 计费锁及 Guard 主键的租户化，以及新成员、举报和 AI 分类工作流触发器。原公共 Wiki、租户私有归档和聚合搜索各自已有服务入口。生产真实扣款、规模负载和跨节点故障演练需要另外验收。

2026-11-26 已将 `87f854c` 部署到原目录、原数据库和 `8081` 服务。原库迁移到 V33，211 条记录完成原地回填，其中未解析和冲突均为 0，第二次执行更新 0 条。既有会话指纹、195 条总结、9 条 Wiki 频道记录及原主/助手进程关系通过核对。公网登录返回 200，6 个公开 Wiki 频道可读取，公开注册仍关闭。切换前完整库备份、原镜像及配置保存在服务器 `/root/Sakura-Bot/backups/saas-v33-aCh9ZjMi/`。

## 5.17 原实例上的租户 Wiki（V34–V36）

租户可在社区中创建空间，明确授予来源频道的出版许可，使用当前可见的消息修订撰稿并提交独立审校。发布、回滚和撤回各自记录版本。公开入口为 `/w/{space_slug}`；读者打开正文、引用、搜索或图谱时都会重新核验来源。原公共 `/wiki` 和既有链接继续使用原发布记录。

可选 AI 草稿和独立审校按两次实际推理计费。运营方提供两个已定价模型或由租户提供 BYOK。通过 DNS TXT 验证的域名可将读者带到平台主域登录，再用 30 秒单次票据换取本域读者会话。配置方法见[托管部署说明](../deploy/saas.md)。

2026-11-26 已在原 Compose 服务和原库部署 `fac6531`，数据库版本为 36。公网登录为 HTTP 200，HTTPS 会话报告 SaaS 和 Telegram OIDC 就绪。原 Wiki 的 6 个公开频道可读取，原库保有 195 条总结及 9 条频道记录。未知空间返回 404，匿名管理请求返回 401。生产库中新增 Wiki 空间数为 0。自定义域名的统一登录入口配置为原控制台 `https://pd.firefly520.top`。DNS 绑定、双域浏览器换票和付费 AI 的功能验收使用合成域名、账户和模拟服务完成。

数据库完整备份、原镜像标签、两份原环境配置和本地修改校验和在服务器 `/root/Sakura-Bot/backups/saas-wiki-7V0G6dee/`。本次升级后仍待承接的范围包括旧 QA 与 Guard 的租户化、限时业务角色、工作流事件及规模化运营验收。

## 5.18 租户授权、QA 计费和 Guard（V37–V40）

V37 支持租户所有者在团队页管理业务角色，按租户或社区设定生效范围及到期时间。Wiki 编辑、独立审校、社区媒体读取和上传均在业务入口按数据库中的当前授权复核。审校者仍需与作者不同。发布、模型付费授权和平台权限保留原有的专门校验。

V38 按租户、社区和实际用户分隔 QA 钱包、积分流水、签到、当日额度、消息预约和退款。原 Telegram QA 和 Wiki 助手继续共用原钱包。后台每批迁移 64 行，原六张业务表的写入由同事务触发器同步。回滚应用时仍可使用原账务表。开启 MySQL 二进制日志的部署可由数据库管理员在原机执行一次 `sakura-main --migrate-platform`。

### V39 工作流业务事件

- 工作流编辑器可选择受管资产以及“新成员加入”“收到 Guard 举报”“AI 分类完成”。成员或举报条件针对已绑定的群组。分支以服务器生成的事件标签匹配，如 `invited`、`report`、`guard violation spam` 和 `wiki supported`。通知、标签、等待和批准仍由版本化工作流执行。
- 主 Bot 的 Webhook 接收群服务消息及 `chat_member` 成员状态变更，原地运行时使用现有 MTProto 成员事件。每条传输单独登记回执，再对同一次进入去重。接收 `chat_member` 要求主 Bot 已是群管理员，且 Webhook 的 `allowed_updates` 包含此类型。[Telegram Bot API](https://core.telegram.org/bots/api#update)
- 启用托管 Guard 的群组中，成员可回复目标消息发送 `/report`。主 Bot 核验举报人当前群成员身份并建立待审核案件。原实例已经使用旧 Guard 的已绑定群继续沿用旧案件入口。举报本身只登记案件和触发工作流；现有标签授权与人工批准继续适用。
- 已提交的旧 Guard 举报 AI 分类和已核验的 Wiki 段落审校结果进入分类工作流。工作流只接收固定分类标签。Wiki 证据版本、授权和保护状态在执行动作前再次验证。事件与出箱在同一 MySQL 事务中写入，不额外调用模型。

### V40 Guard 名单和原表兼容

受管群的 Guard 对话框可分页管理租户封禁名单和本群豁免。租户所有者和租户管理员可管理跨社区生效的租户名单。群管理员可调整本群豁免，审核员可读取。豁免优先，执行已排队的删帖动作之前会重新核验当前名单。原部署的黑白名单、申诉输入和验证助手心跳由原服务在一次事务内写入原表与复合键表。其他租户的数据只写入各自的作用域。

在原实例执行 `docker exec sakura-bot sakura-main --backfill-guard-state` 可把历史记录分批复制到租户表。每批 64 行，主键游标随该批提交。再次执行可校准由旧版写入的原始数据。旧表保留，单行导入不会覆盖其他租户的数据。

2026-11-26 已将 `e26ff9a` 部署至原 Compose 项目 `sakura-bot-go`，继续使用原 `8081` 和 `sakura_bot`。六张 QA 原表均已完成在线回填；四张 Guard 原表复制了 486 条记录。十张原表与租户表在同一数据库快照中的逐行字段比对差异均为 0。既有登录会话指纹相同，公网登录、6 个公开 Wiki 频道和原主/助手进程关系通过复核。

首次切换的进程检查因 `docker top` 缺少 PID 列而触发镜像回切。改用 `pid,ppid,comm` 校验父子关系并重试后通过。发布脚本、切换前的完整库备份、原镜像及配置位于 `/root/Sakura-Bot/backups/saas-guard-QxE4knlc/`。托管部署的 Telegram 启动通知可使用 `SAKURA_NOTIFY_STARTUP` 显式启用。

## 5.19 模型池与平台定价

「模型与提示词」中的厂商、已添加模型及用途绑定同时供原业务和平台推理使用。平台所有者可从已保存模型进入 `/admin/pricing`，也可在运维页直接选择已配置模型。多个厂商提供同名上游模型时，共用该模型的平台对外售价；实际调用的厂商和凭据由用途绑定决定。

保存价格时服务端自动保存计费快照。已受理的请求按原价结算，页面只要求填写价格。历史请求缺少快照时，核对队列按请求受理时间查找可核对的价格。租户 BYOK 继续单独管理租户自己的凭据。只部署过旧平台环境变量的实例可在原模型池看到原有模型及 Wiki 审校配置。

## 5.20 原 Bot 的 Webhook 接入和后台工作器

- V42 为独立控制面保留原 Wiki 阅览、登录回调、投稿与受限管理入口。多副本共享头像、可见性和后台工单。原实例 WebUI 沿用现有端口，原 Wiki 读取继续按已绑定租户判定。
- V43 复用原 QA Bot 身份和 WebUI 的助手 Webhook 路由。旧业务更新在数据库中加密排队，由原 QA 进程消费。启用外部工作器后，托管问答由平台工作器分区消费。丢失 Telegram 回执的旧请求留在待核查状态。
- V44 为主 Bot 增加 MTProto 无更新的 RPC 模式、原受管事件桥和跨传输去重。原主 Bot 在 MTProto 模式开始记录消息、编辑、回调和成员事件的接收回执。首次切换遇到待送达积压时，要求已连续记录一个完整保留窗口。[Telegram Bot API](https://core.telegram.org/bots/api#getting-updates)
- 原实例的进程组以原 WebUI 为唯一公开入口。原主 Bot、QA 和平台后台工作器在同一个容器中分工。独立部署同样可使用控制面和工作器角色。独立 QA 的 Wiki 内部请求需通过内部服务密钥鉴权。

2026-11-26 已把 `c478c60` 部署到 `linux-server:/root/Sakura-Bot` 的原服务。Compose 项目为 `sakura-bot-go`，容器为 `sakura-bot`，WebUI 端口为 `8081`，数据库已迁移至 V44。原 QA 账号从无待确认积压的轮询切换到已注册的 HTTPS Webhook。切换前后均核对了 Telegram 的接收状态，站点通过 Webhook 请求头验证、MySQL 和 Redis 健康检查、登录、定价入口及 6 个公开 Wiki 频道的读取检查。

切换前，主 Bot 在 Telegram 侧有 387 条待投递更新。主 Bot 继续用 MTProto 接收，数据库已开始更新接收观察窗口。下一次切换需实时复核该窗口和 Telegram 积压。切换前的环境及账务和迁移表备份位于服务器 `/root/Sakura-Bot/backups/original-transport-EqHvUqSQ/`。原域名上的主 Bot Webhook 地址和专用密钥已准备在该目录的私有 `main-webhook.env` 中，供原地切换时合并到实际运行配置。

### QA 共享投稿草稿和图片上下文候选版

原 QA Bot 的私聊投稿草稿按租户、Bot 和发起人写入 `interactive_sessions`，使用现有密钥环加密，保存期为 24 小时。草稿中的附件保留 Telegram 文件引用，确认投稿时再为原审核流程取回文件。提示和按钮在草稿状态落库后发送。确认事务同时消费当前草稿并创建待审投稿，支持进程重启接续和确认重试。

原 QA 的临时图片上下文同样通过共享会话存储加密保存 Telegram 文件引用，按租户、Bot、用户、聊天及话题隔离。图片问答使用原配置的有效期及数量上限。工作进程中断后，下一个进程可接续有效图片或重新领取尚未处理的图片。清除对话也会清除该会话的图片引用。

隔离 MySQL 验收覆盖了进程重启接续投稿、附件引用、入库失败时保留草稿、并发确认只入库一次及 Telegram 回执丢失后的重放。合成 Webhook 验证了原 QA 进程收图、重启及 `/clear`，独立工作进程的图片存储测试覆盖了作用域隔离、相册顺序、并发领取、过期回收及迟到回执。这些改动已随 `05bf87d` 部署到原实例。

### V45 原 QA Webhook 多进程候选版

初始化完成的 QA 进程使用各自的 MySQL 连接登记消费资格。Webhook 注册检查同一 Bot 的可用进程，活跃消费者会拦截轮询切换。不同聊天可由不同进程并行处理。一个聊天由同一进程接续在途问答及相册，进程退出或聊天闲置一小时后可重新分配。

申诉回执与推送通知由取得后台任务锁的 QA 进程处理。进程退出后，其余 QA 进程可以接手任务，将缺少回执的通知标记为待核对。隔离 MySQL 验证从 V44 升到 V45 时保留既有主 Bot 接收回执和 QA 接收模式。两个原 QA 进程的合成 Telegram 验收覆盖跨聊天并行、聊天内保序、闲置重新分配、强制终止后的投稿和图片上下文接续，以及通知任务接管。`05bf87d` 包含多进程能力，原实例仍运行一个 QA 进程。

### 主 Bot 管理交互和提示词候选版

SaaS 主 Bot 把待确认的管理命令、参数和待输入提示词的步骤加密保存在 `interactive_sessions`。记录按租户、社区、Bot、聊天和操作者隔离，有效期为十分钟。确认按钮同时校验原消息和操作令牌，在共享存储中消费一次。主 Bot 提示词仍通过原菜单编辑，SaaS 模型和供应商统一在 WebUI 的「模型与提示词」配置。SaaS 全库清空入口停用。

总结、投票和问答人格模板并入既有加密运行配置。首次连接时按模板补录仍缺失的存量内容，问答人格保留原配置、环境变量和本地文件的有效优先级。主 Bot、QA 和 WebUI 从同一配置版本读取，旧提示词文件可用于核对和回切。导出部署状态时会生成旧版本可读取的提示词和有效人格配置。本地自部署继续使用原文件读写流程。

隔离 MySQL 的原主 Bot Webhook 测试使用两个独立配置目录，验证了切换路由器后继续确认和输入、确认只执行一次以及跨租户访问拦截。共享配置回归覆盖原提示词补录、并发保存、恢复默认后重新连接和旧版文件读取回切导出的结果。

### V46 主 Bot 接收交接候选版

原实例重建前，`sakura-main --prepare-main-webhook` 用候选配置核对 Telegram 的接收器、积压和原 MTProto 回执。通过检查的结果只在同一 Bot、目标地址和原接收进程对应的观察期内有效，保存期限为五分钟。准备阶段继续使用原接收器。替换进程启动为纯 RPC 后，接收模式变更和交接记录消费在同一事务提交。

V46 仅增加交接表。隔离 MySQL 回归覆盖带积压时的 24 小时检查、超过 30 秒的重建交接，以及地址变更、接收器重启、观察失效或记录过期的拒绝。注册仍保留 Telegram 待投递更新。原服务器的候选发布目录含原 `8081` 的检查和原地替换脚本。

### 原主 Bot 兼容队列的载荷保护

兼容事件暂存复用 SaaS 密钥环进行信封加密，密文绑定租户、社区、Bot、聊天、资源和更新编号。消费端可接续升级前的待处理记录。密钥暂不可用时，该聊天按顺序延后，其余聊天继续消费。已处理或过期的事件清除载荷并保留去重回执。

原讨论组的关联缺少确认时，Webhook 将可能匹配的事件加密入队后响应。消费端核对 Telegram 的频道关联和当前归属，再执行原处理器。独立网关与原工作器分批升级时，先升级读队列的工作器。回切到旧版本前完成兼容队列排空。

隔离 MySQL 验收覆盖更换密钥后的接续、更新编号与密文绑定、旧待投递记录、过期清理和聊天保序。模拟 Telegram 延迟核对时，同一更新的重试和其他聊天仍可完成入站，关联不符的讨论组记录会丢弃并清除载荷。

### 原案件审核台和首次管理员授权

密码登录使用平台账号 ID。原 Guard 审核台曾只识别 Telegram 数字 ID，导致默认租户的平台所有者通过会话检查后仍被拒绝。原审核台继续使用原案件库，默认租户内具备管理角色的平台所有者可以使用原 Guard 接口，审核记录保留实际 WebUI 操作者 ID。隔离回归验证了密码管理员通过以及普通租户、跨租户会话和缺少管理角色时的拦截。

自部署 WebUI 的首次管理员初始化需要部署者设置的 `WEBUI_SETUP_TOKEN`。原服务器也可用 `sakura-main --bootstrap-owner` 初始化本地密码身份。SaaS 和控制面持续关闭公开管理员初始化，注册和邀请码创建的账号只取得其个人租户的所有者权限。

2026-11-26，`05bf87d` 已更新原 `sakura-summary-bot` 服务，继续使用原 `8081`、配置、账号和数据库。上线后核对了公网登录、健康检查、QA Webhook、默认租户所有者权限，以及原案件表的 5,092 条记录。主 Bot 继续使用 MTProto，连续接收观察从这次重建重新计时。下次 Webhook 切换以这个运行版本和新的观察窗口为基线。完整数据库和配置备份位于服务器 `/root/Sakura-Bot/backups/original-transport-EqHvUqSQ/guard-bootstrap-05bf87d/rollback-1toKPw/`。

[同镜像交接脚本](../deploy/original-main-webhook.py) 已保存到上述回滚目录的上一级，并使用原 `8081`、V46 数据库和真实 Telegram 接收状态完成只读预检。预检显示待投递更新仍未清空，主 Bot 继续使用 MTProto。积压清空或带积压的连续接收观察达到 24 小时后，可按[原地切换步骤](../deploy/saas-inplace.md)用当前镜像重建原服务。

## 5.21 托管 Wiki 跨频道图谱（V47 候选）

- 在既有「编辑与发布」中为草稿添加指向其他话题的关系或带日期的事件，每项关联同一修订内的一条来源引用，按原审校和发布流程生效。旧页面的链接继续显示。V47 新建图谱表，原修订数据和已发布指针仍由现有表保存。
- 在现有 Wiki 空间的图谱选择话题后，可查看双向相关关系、按日期排序的事件以及分频道的来源对照。每次读取从当前发布快照核验源版本、引用授权和关系两端的可见性。界面使用来源编号与已审校的引文。撤销授权、停用归档或来源版本变化会在下一次读取裁剪对应页面、事件和关系。
- 隔离 MySQL 8.4.10 三轮 HTTP 验收覆盖双频道同消息 ID、租户隔离、读者授权、匿名公开图谱、引用和撤销后的 ETag。Wiki 与租户生命周期回归覆盖迁移、导出和清除。浏览器验收覆盖原工作台审校发布、键盘选题、桌面和移动布局及跳转引用。
- V47 已通过候选验收。原 `8081` 继续运行 V46 并积累主 Bot 接收回执，避免在交接前重置观察窗口。

## 5.22 受管频道转发增量核对（V48 候选）

- 原主 Bot 使用同一个已登录的 MTProto 客户端定期核对已启用规则，支持 MTProto 接收和 Webhook 接管后的纯 RPC 模式。每条规则首次核对建立 Telegram PTS 基线，随后补齐基线后的新增、编辑和撤回。暂停规则会撤销核对租约，重新启用时重新建立基线。[Telegram 频道增量接口](https://core.telegram.org/method/updates.getChannelDifference)
- 核对前检查来源保护、Bot 的频道管理权和目标发布权。分页内获取当前消息版本，按现有转发规则入队。消息写入和 PTS 推进使用同一个事务，核对租约过期或规则改动会丢弃迟到结果。跨批次相册在分页完成后才交给原投递队列。
- 「频道转发」沿用现有规则列表，显示核对状态并允许有权限的社区操作者提前安排核对。手动安排仍遵守 Telegram 建议的等待时间。若 Telegram 已移除该段历史，页面标记「历史缺口待核对」并保留最后已核实的 PTS，实时投递继续按规则工作。[Telegram 更新缺口说明](https://core.telegram.org/api/updates#recovering-gaps-for-very-old-messages)
- 全量 Go 测试、静态检查、租户 SQL 审计和 WebUI 构建通过。MySQL 隔离回归连续通过三轮，覆盖分批相册补齐、撤回、历史缺口和失败回滚。桌面及移动端浏览器验证了核对入口和状态展示。
- 原 `8081` 仍运行 V46。V47 与 V48 随候选镜像在同一实例原地启用，需待主 Bot 交接条件和服务器部署空间确认后执行。

## 5.23 目标频道断线核对与写入保护（V49 候选）

- 来源和目标各自保存 Telegram PTS、租约和核对状态，沿用原主 Bot 的 MTProto 连接。目标补齐只比较已投递的映射，发现改动或撤回便标记冲突。迟到的目标快照与期间完成的正常投递不一致时，会在旧游标上重新读取。
- 原实例每次编辑、标记或删除目标消息前都会读取该消息的当前快照。内容出现差异或无法核实会停止本次写入。若重试时目标已经精确匹配预期内容，则直接登记结果。媒体标识、文本实体和受支持的媒体展示参数按 Telegram 语义比较。核对与写入是两次独立的 Telegram RPC，两次调用之间的人工改动仍可能并发发生。[Telegram Bot API 编辑接口](https://core.telegram.org/bots/api#updating-messages)
- 转发规则列表沿用原有样式显示双侧状态。原核对按钮安排两侧任务，仍遵守各自的租约和等待时间。独立 Bot API 部署继续通过实时更新检测目标改动。
- 全量 Go 测试、租户 SQL 审计、58 项 WebUI 测试以及桌面和手机宽度的浏览器验收通过。隔离 MySQL 验证 V48 既有来源游标及租约原样迁移，并连续通过三轮双侧核对和频道分发回归。

## 5.24 受管频道过期历史回填（V50 候选）

- Telegram 增量过期时，原主 Bot 读取受管频道的权威 PTS 和最新消息 ID。来源按消息 ID 分批查找规则启用后可读取的漏转消息，并核对已持有的映射。后续缺口只需发现上次核实范围之后的新消息，同时复查仍有效的旧映射。目标始终只核对该规则已有的投递映射。[Telegram 更新缺口恢复](https://core.telegram.org/api/updates#recovering-gaps-for-very-old-messages) · [频道消息查询](https://core.telegram.org/method/channels.getMessages)
- 每页最多 100 条，游标与映射在同一事务更新。RPC 失败后从原页续跑。来源新增暂缓投递，等回填完成并消费锚点之后的增量再按原顺序发布。历史快照中的不可读消息单独标记待核对，已投递的目标保留。明确的撤回更新仍按原规则处理。
- 「内容分发与转发」沿用现有状态标签和投递记录展示双方进度。来源内容保护、频道权限与规则启用时间继续生效。Telegram 已清除或不再向该账号提供的旧正文无法补回。
- 全量 Go 测试、静态检查、租户 SQL 审计与 58 项 WebUI 测试通过。1366 和 390 像素宽度的浏览器复核了双侧状态和投递异常说明。隔离 MySQL 保留了 V49 既有游标及租约，连续三轮通过历史回填与频道分发回归，覆盖过时快照重试和随后收到明确撤回的场景。

## 5.25 公开频道文本分发（V51 候选）

- 在现有转发规则里选择公开频道和本人已授权的云端 UserBot。公开来源用 Telegram 返回的频道 ID 固定身份，按租户及社区独立登记。目标仍是本社区已经绑定的受管频道，发布前检查主 Bot 的目标频道权限。[Telegram getChat](https://core.telegram.org/bots/api#getchat)
- 采集端在账号和规则双重租约下持续拉取频道增量。首次从规则启用时间回填，并在之后补偿断线区间。账号的 peer 加密缓存与游标可由接管 Worker 继续使用。采集前后检查同一频道仍为公开且允许转发，别名改动后仍按固定 ID 校验。[Telegram 更新协议](https://core.telegram.org/api/updates)
- 纯文本复制保留已识别的富文本实体，AI 改写复用现有计费和授权。两种模式复用原有投递映射、撤回策略和目标冲突检查。公开频道媒体会在投递记录标记待处理。原 8081 通过现有后台任务角色运行已启用的云端 UserBot，独立托管部署继续用已有 UserBot Worker。
- 全量 Go、静态检查、租户 SQL 审计和 58 项 WebUI 测试通过。实际浏览器在 1366 和 390 像素宽度完成公开规则创建。隔离 MySQL 连续三轮保留旧规则并通过 Worker 接管、过期租约拦截、外部文本投递和撤销授权清理加密缓存。用例使用合成 Telegram 账号和消息，真实租户会话与原实例上线尚未验收。

## 5.26 公开频道附件分发（V52 候选）

- 云端 UserBot 按来源消息 ID 和附件标识采集普通图片、视频、文档、音频、动画、语音、贴纸和视频便笺。下载前后复核来源身份、内容保护和附件版本。私有对象复用租户存储额度，发送完成或转为冲突后释放临时对象。V51 已记录的待补附件可重新进入采集队列。
- 复制和智能改写沿用同一投递队列，智能改写只处理文字及字幕。照片与视频可混合成组，文档组及音频组各自保持同类型。相册等附件齐备后整组发送，保留顺序和字幕实体。图片暂存上限为 10 MiB，其余普通附件暂存上限为 50 MiB，最终限制以对应 Telegram 接口为准。[Telegram 文件上传](https://core.telegram.org/bots/api#sending-files) · [Telegram 媒体组](https://core.telegram.org/bots/api#sendmediagroup)
- 投递凭回执记录目标文件标识。仅改字幕复用目标已有文件，更换附件时按来源新版本重新采集。目标被人工更改时保留冲突记录，回执不明确时停止自动重发。未配置共享存储的部署会标记附件失败，后续文本可以继续分发。
- 全量 Go、静态检查、租户 SQL 审计和 58 项 WebUI 测试通过，桌面和手机宽度复核存储提示。隔离 MySQL 连续三轮验证旧附件迁移、跨租户对象隔离、相册顺序与原始附件字节、字幕更新、更换附件、对象清理及无存储时继续处理文本。Bot 回执和文件均使用合成用例，生产 Telegram 会话与实际 S3 投递尚待验收。

## 5.27 公开频道原生转发（V53 候选）

- 在现有转发表单中选择原生模式。启用前使用已绑定的账号身份核对该 UserBot 在目标频道的发布权限。投递时使用同一账号重新验证来源保护、目标身份和发布权限。私有目标从该账号自己的对话中定位，接管 Worker 可读取租户加密缓存。
- 首次发布沿用现有投递队列和数据库发送围栏。UserBot 通过 Telegram 原生接口按组转发，保留来源和字幕，相册作为一次请求提交。以每条映射的稳定请求标识匹配回执，并读取目标帖子核对频道和原始来源。回执不明的任务保留为待核对。附件暂存用于复制及改写，AI 计费发生在改写步骤。[Telegram 原生转发](https://core.telegram.org/method/messages.forwardMessages) · [Telegram 回执映射](https://core.telegram.org/constructor/updateMessageID)
- 原帖编辑进入待人工核对。撤回继续按照保留、删除或标记策略执行。对可核对的目标，标记以回复的形式附在原转发帖子上，保留来源。目标内容发生人工修改时保留冲突记录。
- 全量 Go、静态检查、租户 SQL 审计和 58 项 WebUI 测试通过。桌面和手机宽度都完成原生规则创建。隔离 MySQL 连续三轮使用合成 Telegram 响应校验私有目标权限、加密缓存接管、原生相册的回执及来源、内容保护、撤回标记及回执丢失后的状态。真实 Telegram 账号投递和原 8081 上线仍待验收。

## 5.28 公开来源实时接收（V54 候选）

- 授权 UserBot 通过在线 MTProto 会话接收发帖、编辑和撤回的频道更新。采集、相册投递、附件处理和归档复用同一账号租约。两个现有 Worker 槽位会为其他待处理账号让出执行机会。
- 在线推送按租户、账号和频道唤醒已有核对任务。正文继续由频道游标、历史补偿及内容保护检查决定是否入库。数据库 V53 记录核对期间的新唤醒，保证这次查询完成后还有机会处理后来的变化，同时保留 Telegram 的退避时间。
- 依据 Telegram 的短轮询协议，每个账号最多维持十个公开来源的主动订阅。在线通知可唤醒该账号已配置的来源，其他来源继续定期增量核对。连接恢复后从已提交的游标接续。[Telegram 频道更新订阅](https://core.telegram.org/api/updates#subscribing-to-updates-of-channelssupergroups)
- 全量 Go、静态检查、租户 SQL 审计和 58 项 WebUI 测试通过。隔离 MySQL 连续三轮验证同账号租约互斥、推送触发发帖和编辑及撤回、核对期间的新唤醒、退避保留与套餐变更后归档任务的状态。测试使用合成 Telegram 更新，生产会话实时推送仍待验收。

## 5.29 公开来源 Edge Relay 分发（V55 候选）

- 在现有「内容分发与转发」表单选择公开频道，再选择本人已确认的 Edge Relay 设备。保存后可从规则设置复制设备授权命令。设备按本地允许的频道和历史范围采集，SaaS 使用现有投递队列发布到本社区的受管目标。Edge Relay 支持复制和 AI 改写，外部原生转发使用云端 UserBot。
- 设备复用本机一条 MTProto 会话接收发帖、编辑和撤回通知。签名通知只传送获授权频道及游标提示，正文从增量核对和断线补偿读取。数据库 V54 将规则绑定到设备。每页采集和每份附件都受租户、设备代次、规则修订和租约约束，仍按已提交的频道游标恢复。既有设备回填任务继续使用同一租约槽。
- Telegram 会话、私钥和频道 access hash 保存在设备本地。设备在读取前后复核频道身份与转发限制。附件经有界的签名上传暂存为租户私有对象，再由原发送队列读取。配对、授权和启动步骤见[托管部署](../deploy/saas.md#租户设备上的-edge-relay)。
- 全量 Go 测试、静态检查、租户 SQL 检查、58 项 WebUI 测试和生产前端构建通过。1366 与 390 像素宽度的浏览器验证了采集方切换、规则新建和修改及本机授权命令。隔离 MySQL 8.4.10 各运行三轮，覆盖设备配对、旧归档、频道白名单、历史补齐、附件原字节读取、撤回、实时唤醒和旧 UserBot 与转发回归。验收使用合成 Telegram 数据，真实租户设备和原 8081 升级待验收。
- 使用原服务的完整 V44 数据库备份演练候选版迁移，执行 V54 升级、默认租户配置导入和重复迁移均通过。核对保留原平台账号、Telegram 身份、31,285 条 Wiki 页面记录及 5,092 条审核案件。恢复副本清除后，原 8081 健康探针继续返回 200。

## 5.30 原运维页的助手 Bot 状态

原 8081 的助手和主 Bot 由同一进程组管理。旧运维页仅使用主进程内的子进程管理器，导致助手进程已注册并消费 Webhook 时仍显示「未运行」。旧启停按钮在受管模式下会被服务器拒绝。

运维状态和健康检查现在读取实际工作进程的 MySQL 连接租约。Webhook 注册和历史消费者记录均不能单独证明进程存活。系统区分运行、停止、未启用和无法核对状态。受管模式显示接收方式和健康检查。本地子进程继续通过原按钮控制。

隔离 MySQL 连续三轮验证活跃进程、连接断开后残留的消费者记录、不可核对状态与受管启停限制。桌面和手机宽度均验证了受管模式的页面状态和健康检查。本地子进程控制通过兼容性回归。

## 5.31 转发规则筛选与预演

- 原「内容分发与转发」的规则表单增加「筛选与预演」。来源筛选沿用原帖限定、关键词黑白名单、正则黑白名单三阶段语义。附件可按类型和大小筛选，相册首次投递按整组判定。智能改写通过来源筛选后走原计费流程，输出在发布前接受正则黑名单检查。撤回仍按规则的保留、删除或标记策略执行。
- 预演用样例调用同一套筛选逻辑。模式含 AI 改写时，可填入 AI 输出样例核对发布前筛选。API 按社区权限检查，返回通过、拦截原因或待提供 AI 输出样例。
- 数据库 V55 增加可空的筛选配置。旧客户端更新规则时保留已有配置，提交空对象可清除。原帖或附件大小无法核对时，投递记录给出相应的拦截原因。
- 全量 Go 测试、静态检查、租户 SQL 检查、58 项 WebUI 测试和前端构建通过。1366 和 390 像素宽度的浏览器验证了样例预演、新建规则及再次编辑。隔离 MySQL 8.4.10 连续三轮验证实际投递筛选、相册阻断及受管频道核对，另对云端 UserBot、Edge Relay 和助手状态各执行三轮回归。

## 5.32 转发正文替换与来源底栏

- 复制和智能规则可在原表单设置按顺序执行的 Go 正则替换、自定义底栏和原帖链接。智能规则先生成 AI 正文，再处理替换和底栏，发布前黑名单检查最终正文。预演用样例调用相同的处理逻辑，显示最终正文、说明和原帖链接。智能预演使用输入的 AI 输出样例。
- 替换保留未受影响的格式和实体，并按 UTF-16 重新计算位置。底栏适用于正文和支持说明的附件。相册只附一份底栏，优先使用已有说明的成员，后续编辑沿用首次选定的位置。受管相册按 Bot API 文件标识成组发送，缺少标识的投递记录会标明拦截原因。
- 数据库 V56 分开记录源内容指纹和已发布内容。历史补偿重读到相同源内容时只推进游标。新的源内容即使碰巧等于上次发布正文，也会作为新变更处理。智能规则调整发布筛选后的重试可复用已计量的模型结果。
- 全量 Go 测试、静态检查、租户 SQL 检查、58 项 WebUI 测试和前端构建通过。1366 和 390 像素宽度的浏览器验证了替换、底栏、正文预演、新建规则及再次编辑。隔离 MySQL 连续三轮验证受管频道投递与补偿、正文与相册处理、智能缓存重试、云端 UserBot、Edge Relay 和助手状态。

## 5.33 转发投递人工审核（V57 候选）

- 每条规则可在原转发表单启用人工审核。通过筛选的投递进入「待审核」，展示实际准备的正文、相册成员及原帖链接。批准后重新进入投递队列，拒绝后在投递记录标明原因。智能改写按准备审核正文时的实际用量计费。
- 审核绑定规则修订和消息版本。已收到的原帖编辑、撤回、相册成员变化及目标内容冲突会使旧审核失效。发送前再核对 Telegram 权限。原生转发在发送前再次读取来源，附件无法按审核结果发送时显示原因。
- V57 记录每次审核的决定和操作者。审核完成或失效后清除预览正文。解绑或删除规则会级联清除审核数据。租户导出只包含审核元数据。
- 全量 Go、静态检查、租户 SQL 检查和 58 项 WebUI 测试通过。1366 和 390 像素宽度的浏览器验证了预演、分页、批准、拒绝及过期记录刷新。隔离 MySQL 8.4.10 的 7 个用例各通过三轮，覆盖并发审核、权限变更后的投递、撤回、双侧核对、智能分发、UserBot、Edge Relay、助手状态及租户生命周期。测试使用模拟 Telegram 回执。
- 候选 `e42bc5d` 使用原实例 V44 备份演练升级到 V57，重复执行版本迁移和默认配置导入均通过。平台账号、Telegram 身份、社区、受管频道、账单、Wiki 和审核表的行数及校验值一致。演练库已清理。服务器镜像 `sakura-bot:saas-inplace-e42bc5d` 已核对提交号，原 8081 的切换仍以主 Bot 交接预检为准。
- [原地切换脚本](../deploy/original-main-webhook.py) 支持在主 Bot 交接时选定候选镜像。原 8081 上的只读预检已核对候选镜像 ID、现有 Compose 配置、QA 消费连接和实际提供的 WebUI 入口，仍在等待主 Bot 的连续回执窗口。单元测试覆盖只替换原服务、部分配置写入失败、待投递保护、审核规则保护及回切时恢复现有 WebUI。服务器上经过预检的 `cutover-e42bc5d-4d66fc0.py` 保存于 V46 回滚目录的上一级。

## 5.34 智能转发用量提醒（V58 候选）

- 租户所有者可在原智能转发规则表单设置每日 Token 提醒阈值。用量取每个 UTC 日已结算的输入和输出 Token 合计，涵盖平台和 BYOK。达到阈值时为该规则生成当天的一条账单提醒，保存来源与目标频道、阈值和触发时的用量。填 0 或留空可关闭提醒。
- V58 为账单提醒添加可空的用量快照列。旧版客户端更新规则时省略阈值字段会保留设定。修改阈值可继续使用已有的智能改写结果，结算重放沿用原有的幂等记录。
- 全量 Go、静态检查、租户 SQL 检查及 58 项 WebUI 测试通过。桌面和窄屏浏览器验证了规则保存、关闭提醒和账单展示。隔离 MySQL 8.4.10 的智能转发、支付重放及钱包续期用例各通过三轮，并验证了并发结算只生成一条规则提醒。
- 候选 `a2f5f44` 已在 `linux-server` 构建，镜像为 `sakura-bot:saas-inplace-a2f5f44`，ID 为 `sha256:45f49f7a04e98cc83ea56e59496b3ca14beab1df8ef6cf92a7c14f75d8158ed1`。原 8081 现行 V46 数据经只读流式快照完成隔离升级至 V58。重复迁移及默认配置导入通过，账号、频道、31,285 条 Wiki 页面、5,415 条审核记录和账务表的校验一致。临时库已清理。
- 现有原地切换脚本已使用 V58 镜像完成只读预检。原 8081 的 Compose 配置摘要、容器标识和健康检查均通过核对，QA 消费连接活跃。上线仍以主 Bot 的交接预检为准。服务器已回收 V57 备用镜像，D 盘已校验并保留对应的重建包。

## 5.35 含 Qdrant 查询容错的 V58 原地升级候选

- 候选 `cdb537b` 加入 §5.8 的 Qdrant 查询容错修复。服务器镜像为 `sakura-bot:saas-inplace-cdb537b`，ID 为 `sha256:b1efee9bc73022c660e1e820dddab8661298377cf14a9ed49510963d77cd9c05`。构建使用已验收的 WebUI 产物，读取镜像内三份程序与 WebUI 入口核对校验和。构建上下文和精确提交的 Git bundle 位于本机 `D:\Sakura-Bot-releases\saas-inplace-cdb537b`。
- 全量 Go 测试、租户 SQL 校验及 58 项 WebUI 测试通过。移动宽度的浏览器回归覆盖频道映射、从已配置模型修改价格和助手表单。用新候选程序再次演练原 8081 的 V46 只读快照，迁移到 V58 和重复导入通过。平台账号、频道、31,285 条 Wiki 页面、5,421 条审核记录和账务表校验值一致。隔离数据库和构建临时目录已清理。
- 原 8081 的候选镜像预检已核对原 Compose 配置、WebUI 和 QA 消费连接。主 Bot 的连续接收回执仍在积累，达到交接条件时使用同一个 Compose 服务执行原地升级。

## 5.36 持续发送限流与 MySQL 队列验收

- 隔离 Redis 8.12.0 上，两份客户端共享一个合成 Bot 的桶。12 个租户持续发出 P2/P3 请求，每轮约 12 秒，共五轮。各轮均受每租户、后台和全局配额约束，每轮放行 249 次 P2/P3 配额申请，其余低优先级申请延后。另一租户的 120 次 P0/P1 配额申请均即时获准，各轮 Redis 申请耗时 p95 为 1.52–2.67 毫秒。突发、跨客户端 FloodWait 和断开 Redis 后停止申请也通过回归。
- 隔离 MySQL 8.4.10 对助手公平派发、Guard、转发和核对、工作流信号，以及原主 Bot 的 MTProto 和 Webhook 收件路径共执行 10 项集成回归。助手队列中另一租户在第 2 次领取时获得处理机会，P0 先于 59 条更早入队的低优先级任务。本节测试使用合成 Telegram 回执。
- Redis 和 MySQL 测试资源均已回收，原 8081 健康检查返回 200。

## 5.37 原 8081 的 V58 部署与主 Bot 交接修复

- 2026-11-27 16:44（北京时间），主 Bot 累计满 24 小时连续回执，`cdb537b` 通过交接预检。候选启动后通过健康检查，Telegram 尚未确认主 Bot Webhook，切换脚本恢复原镜像、MTProto 接收和 WebUI。数据库保留 V58 的增量迁移。该次备份保存在 `/root/Sakura-Bot/backups/main-webhook-cutover-ceyotpca/`。
- 隔离 MySQL 复现工作进程先于主 Bot 激活交接时延后注册的问题。`e2e70cd` 在等待数据库状态切换期间每秒复查。实际 Telegram 注册出错仍间隔一分钟重试，确认脚本允许一次该类重试。回归三轮确认状态切换后注册事务完成，每轮只发出一次模拟注册请求，并显式设置 `drop_pending_updates=false`。原生 MTProto 路由、Webhook 收件与载荷保护的 MySQL 回归和 15 项切换脚本测试通过。
- 2026-11-27 17:16（北京时间），同一 Compose 服务原地更新到 `sakura-bot:saas-inplace-e2e70cd`，镜像 ID 为 `sha256:cc10cf7862c54bed79c68509e29c4070bcdf62121dce78c4767742926d4f0a50`。端口、挂载、提示词及 `data/.env` 校验通过。原库为 V58，保留 2 个平台账号、2 个受管会话及 31,285 条 Wiki 页面。公网登录、会话和公开 Wiki API 返回 200，公开 Wiki 可列出 6 个频道。助手 Webhook 消费连接活跃。
- 本次镜像替换保留主 Bot 的 MTProto 接收，已观察到重建后新的连续回执。交接已重新计时。通过当前镜像的只读预检后，使用已校验的 `/root/Sakura-Bot/backups/original-transport-EqHvUqSQ/guard-bootstrap-05bf87d/cutover-e2e70cd-8ed8b18.py` 在原服务切换接收方式。现行回滚备份在 `/root/Sakura-Bot/backups/original-v58-image-update-3qous0me/`，构建上下文及源代码包在本机 `D:\Sakura-Bot-releases\saas-inplace-e2e70cd`。

## 5.38 平台财务对账候选

- 平台所有者可在现有「租户订阅」页按 UTC 日期查询平台汇总并下载 CSV。订单按创建日期和查询时点的状态聚合，钱包流水及支付调整按发生日期聚合，当前钱包余额和在途预占按查询时点统计。订单面额、支付变动与钱包变动分列，金额以精确微单位传递。
- 汇总取自同一只读快照。租户注销进入删除阶段后，匿名财务留存接续原账务记录的统计，已达到保留期的记录退出报表。输出字段为来源、渠道、币种、类型、笔数和金额等汇总数据。[MySQL 一致性读取](https://dev.mysql.com/doc/refman/8.4/en/innodb-consistent-read.html)
- 全量 Go、Go vet、租户 SQL 门禁、58 项 WebUI 测试和前端构建通过。隔离 MySQL 8.4.10 的对账与既有续费各通过两轮，覆盖注销切换去重、日期边界、分币种统计和金额精度。接口回归验证匿名 401、普通租户 403 和平台所有者的 JSON/CSV 读取。1366 及 390 像素宽度通过查询、错误后重试、切换分类、金额显示和下载验证。
- 候选 `9b537b2` 在 `linux-server` 装载为 `sakura-bot:saas-inplace-9b537b2`，镜像 ID 为 `sha256:926d756765240ccc95450774c82ad6675d970cdfe88fbec061099a09c2ad3f0e`，核对通过三份程序及全部 123 个新 WebUI 文件。现有 V58 库的报表依赖表、原 Compose 配置与助手消费连接均通过预检。原 8081 运行 `e2e70cd` 并继续累积主 Bot 交接回执。通过交接预检时，可用 §5.37 的脚本加 `--candidate-image` 和 `--candidate-id` 在原服务一并更新。构建上下文及 Git bundle 位于本机 `D:\Sakura-Bot-releases\saas-inplace-9b537b2`。

## 5.39 原实例图片缓存回收候选

- 原 Wiki、总结和投票复用图片采集及识别流水线。流水线将下载的原始图片按 SHA-256 写入 `data/images`，识别结果存入 MySQL。原服务器盘点该目录约占 3.6 GiB。其中 115 个已识别原图缓存满足闲置时间、作用域、路径和引用检查，共占 574,218,240 字节（约 548 MiB）。
- 原服务的后台流水线每批检查最多 128 条记录。仅清理默认租户已识别、超过 24 小时、无活跃消息引用的缓存文件，保留关联历史、OCR 和描述。回收和写入共用摘要锁，删除前再次核对引用及文件路径。文件删除错误时回滚缓存指针。重新识别需要原图而缓存缺失时，从对应的 Telegram 消息重取并核对媒体标识和 SHA-256。
- 全量 Go 测试、Go vet 和租户 SQL 门禁通过。隔离 MySQL 8.4.10 连续两轮验证跨租户引用保护、回收期间重新关联、删除失败回滚和识别结果保留。本地测试覆盖近期文件、忙碌文件、根目录之外的文件及识别重取时的媒体或内容变化。生产盘点仅进行只读查询。
- 累计候选 `ffda318` 包含 §5.38 平台财务对账，服务器镜像为 `sakura-bot:saas-inplace-ffda318`，ID 为 `sha256:0749cf0574529ea54292ec206ec888483bf9915ca47b51135f6a9aad1cae7c62`。已校验三份程序和 WebUI 入口。现有 V58 数据库即可运行。原 8081 仍健康运行 `e2e70cd`，回收会随原服务升级后的后台任务执行。通过原主 Bot 交接预检后，可沿用 §5.37 的脚本加候选镜像及 ID 原地更新。构建上下文及 Git bundle 位于 `D:\Sakura-Bot-releases\saas-inplace-ffda318`。

## 5.40 工作流终态 Outbox 归档候选

- V59 将已完成或已取消、早于当前分区头且超过七天的事件归入 UTC 完成月份。每个事务先取原分区锁，再归档事件、运行、动作及相关死信元数据，最后删除热表中的原记录。每批最多 64 条，忙碌分区交由后续周期处理。月份通过索引组织，保留受管资产解绑时的 InnoDB 外键级联清理。[MySQL 行锁](https://dev.mysql.com/doc/refman/8.4/en/innodb-locking-reads.html) · [MySQL 分区与外键](https://dev.mysql.com/doc/refman/8.4/en/partitioning-limitations-storage-engines.html)
- 旧去重键同时覆盖热表和归档。原工作流历史及租户导出的同名文件合并两处记录，分区头尾序号保持原值。归档开关初始关闭，便于首次切换时回退。原服务完成 V59 切换和健康验收后，使用 `docker exec sakura-bot sakura-main --workflow-archive enable` 启用定时归档。回切 V58 前执行 `docker exec sakura-bot sakura-main --workflow-archive restore`，确认 `archived_runs=0` 和 `workflow_archive_enabled=false`，恢复的终态记录仍处于队列头之前。
- 全量 Go、Go vet 和租户 SQL 门禁通过。最终提交在隔离 MySQL 8.4.10 中两轮验证 V58→V59、重复迁移、回切版本兼容、跳过忙碌分区、写入失败事务回滚、月桶、去重、原历史还原与解绑级联。租户导出回归覆盖合并历史与作用域。原服务器当前工作流 Outbox 为空，已有表结构与候选迁移兼容。
- 累计候选 `8e058c6` 已在 `linux-server` 装载为 `sakura-bot:saas-inplace-8e058c6`，镜像 ID 为 `sha256:1e74a661223e352b3d471b88cafb639b02d14a37b8136d8c4bedd860898b7633`。已验证三份程序、原 WebUI 入口及归档命令。原 8081 仍健康运行 `e2e70cd`（V58）。通过 §5.37 原主 Bot 的交接预检后，可用候选镜像和 ID 一并原地升级。构建上下文和源码包位于 `D:\Sakura-Bot-releases\saas-inplace-8e058c6`。

## 5.41 原 8081 迁机与当前生产基线

- 2026-11-28，原 Sakura-Bot 从 `linux-server` 经两机 SSH 直传迁往 `server:/root/Sakura-Bot`。生产仍使用修订 `e2e70cd` 和数据库 V58。目标机使用原 8081、原域名 `pd.firefly520.top` 及原 Compose 项目 `sakura-bot-go`。Cloudflare 回源到目标机 8443，由 Caddy 提供在目标机签发的证书。
- 原 `sakura-summary-bot` 服务依次使用 `docker-compose.yml`、`docker-compose.override.yml`、`deploy/compose.inplace.yml` 和 `deploy/compose.server.yml`。新机的 MySQL 容器 `db-mysql` 在 `db-net` 上提供独立的 `sakura_bot` 库。Redis、Qdrant 和对象存储使用迁移后的专用数据卷。模型仍通过目标机专用网桥及 HTTPS 访问 `linux-server` 上的 New API。
- 停写后文件校验无差异。源库和目标库核对了 242 张表、24 个触发器、2 个平台账号、31,285 条 Wiki 页面，以及受管会话、图片和 Telegram 队列的行数。目标机的原 WebUI、公开 Wiki、主 Bot 心跳、助手消费连接和模型列表均完成上线复核。
- 源机上的 Sakura-Bot 容器、专用库、数据卷、部署目录、镜像、旧回滚文件及反向代理已按用户授权移除。后续生产备份、候选镜像和切换脚本部署都以 `server` 的实例为准。主 Bot 的连续 MTProto 回执在迁机后重新计时。

## 5.42 Qdrant 就绪检查与运维指标（V60 候选）

- `/api/health/ready` 使用 Qdrant 的配置凭据读取集合列表。返回有效的空集合时通过，凭据无效、响应格式异常或无法连接时返回 503。`/api/health/live` 继续报告进程活性。
- 已有 Bearer 认证的 `/metrics` 增加 `sakura_http_request_duration_seconds` 直方图，以及按账号类型汇总的 `sakura_telegram_backlog`。工作流指标记录分区头尾之间的积压量和仍处于失败状态的死信。账务指标记录预占金额，并按计费模式和用量来源汇总近 24 小时已结算的输入、输出 Token 与费用。标签取固定集合。详细数据库采样失败时，`sakura_operations_snapshot_up` 为 0，仍返回原有指标和 HTTP 直方图。
- V60 为 Telegram 收件状态和近 24 小时结算采样增加 InnoDB 在线索引。通过全量 Go 测试、Go vet、租户 SQL 门禁及 17 项切换脚本测试。隔离 MySQL 8.4.13 连续两轮验证 V59→V60、重复迁移、Qdrant 探针、延迟分桶、各类积压和用量，以及详细采样失败后的指标读取。
- 在 `server` 将生产 V58 的一致性快照直接流式恢复到无外部网络的临时 MySQL 8.4.13。候选程序执行 V58→V60 和重复迁移，再用原 `e2e70cd` 程序验证回退兼容。平台账号、受管会话、Wiki 页面与修订、配置、图片资产和账务共七张表的校验和一致，归档保持关闭且归档记录数为零。生产库仍为 V58，临时库已删除。
- 累计候选 `ef59694` 已在新生产主机 `server` 构建，镜像为 `sakura-bot:saas-inplace-ef59694`，ID 为 `sha256:0eb0c82c06256ca01136c1099203c14daf601a31ab3e1ea9f7ba8daede0f1946`。以当前生产镜像为底层并复用 §5.38 经验收的 WebUI。已逐一校验三份程序、123 个 WebUI 文件及原镜像的启动配置。构建上下文及源代码包位于本机 `D:\Sakura-Bot-releases\saas-inplace-ef59694`。
- 新机上的切换脚本为 `/root/Sakura-Bot/deploy/original-main-webhook-ef59694.py`。设置 `SAKURA_CUTOVER_MYSQL_CONTAINER=db-mysql` 后，脚本通过 MySQL 容器的本机套接字执行查询和备份，并核对正在运行的服务的数据库网络。调用时从容器的 Compose 标签设置 `COMPOSE_PROJECT_NAME` 和 `COMPOSE_FILE`，按原顺序提供 §5.41 的四份文件。真实的新机 MySQL 连接、只读结构备份、候选镜像和原 8081 WebUI 均通过预检。
- 本轮最后一次预检读取到 1,094 条上游待处理更新和 3,335 秒连续回执，交接条件尚未满足。生产保持 `e2e70cd` 和 V58。下一次切换仍使用原 8081，按 §5.37 的交接条件重新确认积压、心跳和连续回执。V59 的归档开关及回退流程见 §5.40。

## 5.43 Telegram 限流、向量检索与 UserBot 在线指标（V61 候选）

- V61 将主 Bot、助手和工作进程的 Telegram 限流次数及向量检索耗时汇总到同一部署库。限流次数按协议和账号类型聚合，覆盖助手投稿的文件请求。检索直方图按 SQLite 和 Qdrant 分桶。托管 UserBot 只有在身份已核验、连接就绪、观测期限及租约均有效时才计入在线。
- 全量 Go 测试、Go vet 和租户 SQL 检查均通过。隔离 MySQL 8.4.13 连续两轮验证 V60→V61、重复迁移、跨进程累加、实际 SDK 的投稿文件限流处理、检索分桶、指标鉴权，以及授予租约、连接失效和授权变更时对在线人数的影响。
- 累计候选 `a97c403` 已在 `server` 构建，镜像为 `sakura-bot:saas-inplace-a97c403`，ID 为 `sha256:276176993cbd09d38b52833eba8f643f2b14d6827133287e64b700e0a4b924de`。镜像内三个程序、123 个现有 WebUI 文件和原服务启动配置逐一校验通过。构建上下文、源码包和校验清单位于 `D:\Sakura-Bot-releases\saas-inplace-a97c403`。
- 在新机从生产 V58 一致性快照演练升级到 V61 和重复迁移。原 `e2e70cd` 程序也能使用升级后的库。七张核心表的校验和一致，UserBot 连接观测字段保持默认值，工作流归档仍为关闭。临时库、容器及构建目录已清理。
- 最后一次交接预检读取到 1,122 条上游待处理更新、6,103 秒连续回执和 3,853 毫秒心跳延迟，交接条件尚未满足。原 8081 仍运行 V58，就绪检查返回 HTTP 200，助手消费活跃。已用 §5.42 所列的切换脚本核对 V61 镜像 ID。正式切换按 §5.37 的条件执行。

## 5.44 运行日志追踪与凭据脱敏（累计 V61 候选）

- 主 Bot、助手和 Worker 沿用现有日志前缀，在写入控制台与文件时附加 `tenant_id`、`community_id`、`actor_id`、`trace_id` 和 `account_id`。V1 响应的 `request_id` 与 `X-Request-ID` 及访问日志关联。租户和操作者取已认证的上下文。访问日志记录注册路由，助手异常日志记录更新编号和异常类型。
- Telegram 持久化更新和工作流按队列记录关联重试。托管 UserBot 工作日志记录获授权的账号和租户。凭据字段及常见凭据格式在两个日志输出端写入前脱敏。
- 通过全量 Go 测试、Go vet 和租户 SQL 检查。隔离 MySQL 8.4.13 的七项回归覆盖请求编号与租户归属、运行指标、工作流、UserBot 生命周期和使用模拟 Telegram 服务的助手跨进程投递。通过双输出端脱敏和镜像内 Worker 启动异常检查。
- 候选 `667668e` 已在 `server` 构建。镜像为 `sakura-bot:saas-inplace-667668e`，ID 为 `sha256:e1ab0e1a8dc5bc32d51dda469b6e5c21fb1eef6ee8f674198816de7a43e3df76`。已核对三个程序、123 个现有 WebUI 文件和原镜像启动配置，继续使用 §5.43 验证过的 V61 数据库结构。构建包和校验清单位于 `D:\Sakura-Bot-releases\saas-inplace-667668e`。
- 当前原 8081 就绪检查返回 HTTP 200，继续运行 `e2e70cd`（V58），助手消费活跃。最新交接预检有 1,135 条上游待处理更新、8,395 秒连续回执和 1,806 毫秒心跳延迟，仍待达到 §5.37 的切换条件。隔离数据和临时构建文件已清理。

## 5.45 不同租户的注销任务独立执行（累计 V61 候选）

- MySQL 使用两个注销消费者和一个独立的导出消费者。领取注销任务时以短事务登记租约，并跳过其他工作进程锁定的队列行。向量库和对象存储的清理释放 MySQL 连接后运行，写回进度前复核租约。导出领取和冷静期转入清理共用租户行锁。
- 隔离 MySQL 8.4.13 连续三轮验证 RFC §17.4 的注销隔离。只有一条数据库连接时，暂停第一个租户的对象清理，第二个租户在 3.035–3.116 秒完成清理，第三个租户的导出也就绪。暂停租户恢复后完成清理，未注销租户的文件仍可读取。另一项回归验证了领取任务时跳过被锁定或已领取的行。
- 在隔离环境使用 MySQL、Qdrant 1.18.1 和开启版本控制的 S3 兼容存储完成两轮注销回归。隔离存储最终没有向量点、对象版本或删除标记。全量 Go 测试、Go vet 和租户 SQL 检查通过，服务器上的隔离资源已移除。
- 累计候选 `a1edc3a` 已在 `server` 构建为 `sakura-bot:saas-inplace-a1edc3a`，镜像 ID 为 `sha256:664ca6be7491872bf89e8b92a4cc14995c68efc0ba718663e00090de752296ce`。已逐一核对三个程序、123 个现有 WebUI 文件和原镜像启动字段。沿用已演练的 V61 数据库结构。发布包与校验清单位于 `D:\Sakura-Bot-releases\saas-inplace-a1edc3a`。
- 原 8081 当前运行 `e2e70cd`（V58），就绪检查返回 HTTP 200，助手消费活跃。最新预检有 1,183 条上游待处理更新、10,123 秒连续回执和 4,012 毫秒心跳延迟，仍待达到 §5.37 的正式切换条件。

## 5.46 租户注销清理 Redis 发送限流状态（累计 V61 候选）

- 在 SQL 删除 Custom Bot 归属前，注销工作进程按租户清理配置中的主 Bot 和助手的租户限流桶，以及该租户独有的 Custom Bot 桶。共享 Bot 的全局和对话限流继续使用已有状态。Redis 不可用时，任务保留 Bot 归属供恢复后重试。
- 旧发送和迟到的 Custom Bot FloodWait 会检查散列标记。标记只记录清理阶段，有效期为 25 小时。相同 Bot 以后绑定到另一个租户时，新归属拥有独立的检查键。
- 隔离 MySQL 8.4.13 和 Redis 8.12.0 完成两轮回归。覆盖 Redis 故障恢复、独占桶清理、迟到写入、重新绑定、其他租户和共享全局状态的保留，以及前一轮的并发注销。两轮持续负载各有 24 次 P0/P1 获准，Redis 申请耗时 p95 分别为 1.05 和 1.07 毫秒。全量 Go 测试、Go vet 和租户 SQL 检查已通过。
- `74b090f` 已在 `server` 构建为 `sakura-bot:saas-inplace-74b090f`，镜像 ID 为 `sha256:219039b7a0d39fd4a7383410716257dfff85a1da3fb043260bf1006ff66d019b`。三个程序、123 个现有 WebUI 文件和原镜像启动字段已核对。继续使用 V61 数据库结构。发布清单位于 `D:\Sakura-Bot-releases\saas-inplace-74b090f\release.txt`。
- 原 8081 运行 `e2e70cd`（V58），就绪检查返回 HTTP 200，助手消费活跃。最新预检有 1,201 条上游待处理更新、11,304 秒连续回执和 1,438 毫秒心跳延迟，仍待达到 §5.37 的切换条件。隔离资源和服务器中间文件已移除。

## 5.47 成员在线查看注销通知（累计 V61 候选）

- `GET /api/v1/tenant/lifecycle/notices` 按已认证账号的有效成员关系读取各所属租户的名称、注销状态和截止时间。WebUI 沿用现有警告条，前台每 30 秒刷新，回到页面立即刷新。成员在其他租户工作时仍可看到提醒，撤销或失去成员权限后会移除。
- 58 项 WebUI 单测和浏览器回归通过。实际检查了 1440 像素桌面和 390 像素手机宽度，覆盖长名称换行、截止时间、撤销、临时失败和过期会话。四语种前后端词典同步。
- 隔离 MySQL 8.4.13 两轮验证普通成员、未加入该租户的平台所有者、撤权、撤销和响应缓存策略。旧自定义角色回归已改用完整迁移结构，使 Wiki 草稿读回包含所需图谱表。全量 Go 测试、Go vet 和租户 SQL 检查通过。
- 候选 `24708c9` 已在 `server` 构建为 `sakura-bot:saas-inplace-24708c9`，镜像 ID 为 `sha256:4ab7103355c57295503d52220bd17030ec8e54712f57388c94eeed04e26604d9`。三个程序、原启动字段和同一提交构建的 123 个 WebUI 文件已逐一核对。数据库使用 V61。发行清单位于 `D:\Sakura-Bot-releases\saas-inplace-24708c9\release.txt`。
- 原 8081 运行 `e2e70cd`（V58），就绪检查返回 HTTP 200，助手消费活跃。最新预检有 1,211 条上游待处理更新、13,147 秒连续回执和 2,666 毫秒心跳延迟，尚未达到 §5.37 的切换条件。隔离资源与临时构建产物已移除。

## 5.48 租户清理时吊销会话和 API Key（累计 V61 候选）

- 会话校验在同一次查询中核对会话、当前成员角色和租户状态。密码与 Telegram 登录选择仍可进入的成员租户。签发、刷新和 Telegram 绑定在事务内复核租户状态，租户切换按固定顺序锁定来源和目标。
- 冷静期仍能读取、续期、切换至本人所属租户、导出和撤销。团队邀请接受要求目标租户可写。进入清理时，同一事务吊销该租户的会话并移除 API Key。旧会话在显式吊销之外也受租户状态校验。
- 隔离 MySQL 8.4.13 两轮通过登录回退、迟到身份绑定、冷静期拒绝邀请、跨租户会话以及并发签发与清理的回归。既有自定义角色、在线注销通知与公开注册测试均通过。全量 Go 测试、Go vet 和租户 SQL 检查通过。
- 候选 `2b5c582` 已在 `server` 构建为 `sakura-bot:saas-inplace-2b5c582`，镜像 ID 为 `sha256:8084252a0cbcec6664543a0dd5215ebe25c38e2c04be1574cc9b4e9e5bbc54d2`。三个程序、原镜像启动字段和 §5.47 的 123 个 WebUI 文件已逐一核对。沿用已验证的 V61 结构。发布清单位于 `D:\Sakura-Bot-releases\saas-inplace-2b5c582\release.txt`。
- 原 8081 当前运行 `e2e70cd`（V58），就绪检查返回 HTTP 200，助手消费活跃。最新预检有 1,225 条上游待处理更新、14,306 秒连续回执和 2,975 毫秒心跳延迟，尚未达到 §5.37 的切换条件。隔离资源和临时构建文件已移除。

## 5.49 存储清理前停用 Bot 并清除凭据（累计 V61 候选）

- 冷静期转入清理时，同一事务停用租户 UserBot 和 Custom Bot，清除持久化会话、登录提示和证明、对等端缓存、历史回填邀请及 Custom Bot 凭据。更新账号代次并释放原租约。Custom Bot 归属记录保留到其 Redis 路由清理完成。
- 旧版本已经推进到 SQL 阶段的任务，在调用 Redis 前通过短事务执行同样的清理。重复重试保持清理结果。Custom Bot 的注册、停用和投递队列只在租户活跃时调度，已领取的发送任务在投递前再次核对租户状态。
- 隔离 MySQL 8.4.13 和 Redis 8.12.0 两轮验证正常进入清理、旧任务重试、Redis 故障时的凭据销毁及其他租户的隔离。模拟 Telegram 验证冷静期或清理中的租户不会触发注册，租户恢复活跃后继续处理待投递记录。全量 Go 测试、Go vet 和租户 SQL 检查通过。
- 候选 `add699d` 已在 `server` 构建为 `sakura-bot:saas-inplace-add699d`，镜像 ID 为 `sha256:3b5649c5672a0dcbf341f2871180db49b268c0a6ed468b3e013851a62466acfb`。已核对三个程序、原镜像启动字段和现有的 123 个 WebUI 文件。沿用 V61 数据库结构。发布清单位于 `D:\Sakura-Bot-releases\saas-inplace-add699d\release.txt`。
- 原 8081 运行 `e2e70cd`（V58），就绪检查返回 HTTP 200，助手消费活跃。最新预检有 1,225 条上游待处理更新、15,469 秒连续回执和 3,233 毫秒心跳延迟，尚未达到 §5.37 的切换条件。服务器临时文件和隔离资源已清理。

## 5.50 UserBot 会话检查点与进程故障接管（累计 V61 候选）

- 托管 UserBot 在身份核验后把变更的会话快照加密写入 MySQL，写入受当前租约限制。会话在核验期间发生变化时继续保留上一个已核验快照。长期转发连接在工作循环中检查变化，快照相同时复用现有身份核验结果。
- 使用模拟 Telegram、隔离 MySQL 8.4.13 和独立工作进程完成两轮故障接管。结束首个进程时会话检查点已提交，待处理页尚未提交。接手进程使用正常租约，在 45.044 秒和 45.037 秒后从已保存会话、共享对等端缓存及上次分页位置继续处理。已失效的租约无法覆盖新快照。
- 检查点、连接复用和原 UserBot 生命周期回归通过。全量 Go 测试、Go vet 和租户 SQL 检查通过。真实账号的多副本扫码与连接故障验收仍待执行。
- 候选 `8059820` 已在 `server` 构建为 `sakura-bot:saas-inplace-8059820`，镜像 ID 为 `sha256:91a92fe04163cac72275b15d9205cf00c875f7f807f9cfaa48b82e11cee87738`。三个程序、现有 WebUI 的 123 个文件和原镜像启动字段已核对。使用 V61 数据库结构，发布清单位于 `D:\Sakura-Bot-releases\saas-inplace-8059820\release.txt`。
- 原 8081 运行 `e2e70cd`（V58），就绪检查返回 HTTP 200，助手消费活跃。最新预检有 1,222 条上游待处理更新、16,727 秒连续回执和 744 毫秒心跳延迟，尚未达到 §5.37 的切换条件。隔离资源与临时构建产物已移除。

## 5.51 原 8081 上线 V61 与租户导出重试

- 2026-11-28 17:00（北京时间），`server` 原 Compose 服务 `sakura-bot-go/sakura-summary-bot` 原地更新到 `f43b64c`。现行镜像为 `sakura-bot:saas-inplace-f43b64c`，ID 为 `sha256:952da1ec451f8c20425afbb9917a14cfc0623c7a1bc24b34982cb81b6eea8797`。原端口、挂载和 `data/.env` 通过比对，MySQL、Redis、Qdrant 与对象存储的容器启动时间保持一致。
- 生产 MySQL 由 V58 迁移到 V61。迁移前后均有 2 个平台账号、2 个租户、2 个受管会话和 31,285 条 Wiki 页面。原 8081 和公网健康接口均报告 `f43b64c`。公网登录与 Wiki 返回 200，三个 WebUI 入口资源与原实例文件逐一匹配。
- 导出中断后，重试分批回收同一导出的残留分片，再重新生成 ZIP。SQLite、本地存储结合 MySQL 8.4.13、开启版本控制的 MinIO 结合 MySQL 均已验证写入中断、过期租约恢复、完整下载和对象范围隔离。全量 Go 测试、Go vet 和租户 SQL 检查通过。
- 已启用工作流归档，启用时归档记录为零。需要回切 V58 时先按 §5.40 恢复已归档记录。此次回滚点位于 `/root/Sakura-Bot/backups/original-v61-image-update-8l8nzbpb/`，包含已通过压缩校验的 318,442,029 字节 MySQL 备份、配置和原 WebUI。已清理 9 个本任务早期的候选镜像，服务器保留现行镜像与 `e2e70cd` 回滚镜像。发布清单在 `D:\Sakura-Bot-releases\saas-inplace-f43b64c\release.txt`。
- 助手 Webhook 消费连接活跃，原主 Bot 继续通过 MTProto 接收。只读抽查 Telegram 队列发现消息、入群申请和投票更新，部分消息身份键没有可匹配的原生检查点。最后一次预检有 1,203 条待处理更新，连续回执 567 秒，心跳延迟 1,413 毫秒。主 Bot Webhook 继续使用 §5.37 的无丢弃交接流程，当前准备脚本是 `/root/Sakura-Bot/deploy/original-main-webhook-ef59694.py`。
- 当时生产库没有托管 UserBot。真实账号的扫码与接管随后按 §5.52 完成隔离验收。

## 5.52 真实 Telegram UserBot 扫码和进程接管

- 2026-11-28（北京时间），使用用户亲自扫码授权的测试账号，在 `server` 上的隔离 MySQL 8.4.13 库验证 V61。两个独立 Worker 争抢真实登录租约，保存的会话通过 Telegram 本人身份核验。测试 Worker 通过实际 RPC 读取公开频道元数据并写入加密的共享对等端缓存。
- 首个 Worker 使用共享对等端执行真实 RPC 后，在工作提交前结束进程。备用进程经过正常的租约到期，在 45.209 秒后复用 MySQL 中的会话和对等端信息，完成实际 Telegram RPC 并提交队列。测试没有镜像生产租户或频道正文。
- 测试会话已在 Telegram 撤销，隔离数据库、网络和临时文件已回收。原 8081 保持运行 `f43b64c`，就绪检查返回 200。主 Bot 的最后一次只读交接预检有 1,204 条上游待处理更新、1,674 秒连续回执和 3,247 毫秒心跳延迟。助手 Webhook 消费连接活跃。

## 5.53 主 Bot Webhook 按会话并发收件

- SaaS 主 Bot 的 Webhook 收件复用四个消费者。原消费者负责注册和每分钟清理，同一会话继续使用数据库分区租约保序。现有 Telegram 发送限流和未知送达回执继续适用。
- 隔离 MySQL 两轮验证四个不同会话同时进入派发。在其中一个会话首条发送仍待返回时，释放其他会话的消费者可领取第五个会话，首个会话的后一条更新继续等待。六条回执均完成。助手公平派发、主 Bot 注册与收件回归及相关 Go、vet、租户 SQL 检查通过。
- 候选 `d22ef62` 已在 `server` 构建并验明三个程序、运行字段和 123 个 WebUI 文件。镜像为 `sakura-bot:saas-inplace-d22ef62`，ID 为 `sha256:3d5b09f01c4ca9041639a4417c7d51023ae3d811201f7ffe79a685de784cf7a4`。发布清单位于 `D:\Sakura-Bot-releases\saas-inplace-d22ef62\release.txt`。
- 原 8081 仍运行 `f43b64c`（V61），健康检查返回 200。Telegram 上游仍有 1,199 条待处理更新，本地两个主 Bot 收件池在排查时均为空。最新交接预检记录连续回执 2,668 秒，心跳延迟 2,549 毫秒。通过 §5.37 交接预检后，用上述候选与主 Bot 同一次原地切换，避免先行重启中断已有回执观察。

## 5.54 Paddle 原生预付套餐与交易恢复

- V62 持久化 Paddle 预付月付和年付套餐的结账预占。同一个租户和请求只发起一次交易创建，付款链接在本地订单和报价写入后返回。创建响应不明确时保留预占，`transaction.created` 的签名回调可按服务器签发的关联标识恢复订单。迁移只增加 `billing_paddle_checkouts`。[Paddle API 重试语义](https://developer.paddle.com/sdks/libraries/)
- 账单页沿用现有套餐、时长和支付入口。`transaction.completed` 回调按原始请求体验签。金额、币种与本地报价相符后，既有套餐服务推进权益并幂等入账。旧 Paddle 中转继续凭原闭环处理其订单。[Paddle 回调签名](https://developer.paddle.com/webhooks/about/signature-verification)
- 两轮隔离 MySQL 8.4.13 验证并发创建只向上游发一次请求、响应丢失后回调恢复、报价不符拒绝、重复付款仅入一次账和套餐生效。Go 检查、租户 SQL 检查、四语种一致性及生产 WebUI 构建通过。线上尚无 Paddle 商户参数，支付验收使用模拟网关。真实商户扣款仍待验收。退款和拒付处理见 §5.55。
- 累计候选 `1ed4e61` 包含 §5.53 的四路收件。镜像 `sakura-bot:saas-inplace-1ed4e61` 已在 `server` 验证，ID 为 `sha256:0422113b78b99ffe6b553d2581a848d349becbfaece03ff7c1fab0b51cc76a38`。核对通过三个程序和 123 个 WebUI 文件。前一候选 `d22ef62` 的服务器镜像已清理，本机发布包仍在。累计发布清单位于 `D:\Sakura-Bot-releases\saas-inplace-1ed4e61\release.txt`。
- 原 8081 就绪检查返回 200。此次候选预检有 1,315 条上游待处理更新、7,042 秒连续回执和 1,868 毫秒心跳延迟。助手 Webhook 消费活跃。主 Bot 放行后使用当前候选一次原地切换。

## 5.55 Paddle 退款、拒付与套餐复核

- V63 增加 `billing_paddle_adjustments`。验签后的 `adjustment.created` 和 `adjustment.updated` 按本地交易合并排队。核对作业读取 Paddle 的交易及调整记录，在查到已通知的版本后计算已批准退款和拒付净额。退款审批中保留原账，拒付撤销按相应金额冲回，金额或币种不匹配进入复核。[读取交易及调整](https://developer.paddle.com/api-reference/transactions/get-transaction)
- 账单与平台对账继续使用现有支付流水。受影响的预付套餐进入「支付核对队列」，暂缓后续月度权益和自动付款，运营可凭审核依据保留或终止套餐。未核对的 Paddle 财务事项继续参与租户擦除前的结算判断。
- 两轮隔离 MySQL 8.4.13 验证过时快照重试、退款批准、通知重放与乱序、拒付和撤销、复核重试及终止套餐。原有 Stripe 和 Paddle 下单回归、Go 检查、租户 SQL 检查和 WebUI 生产构建通过。支付渠道使用模拟网关，真实商户验收仍需正式配置。
- 累计候选 `9e8c70f` 已在 `server` 核对三个程序、运行字段和 123 个 WebUI 文件。镜像 `sakura-bot:saas-inplace-9e8c70f` 的 ID 为 `sha256:d0c005d88ed48ecc1a34bc554d697a0aec06a50fca7478168ddef2bfb9c4ae0f`。已清理 V62 服务器候选镜像，本机 V62 复原包仍在。V63 发布清单位于 `D:\Sakura-Bot-releases\saas-inplace-9e8c70f\release.txt`。
- 原 8081 就绪检查返回 200，助手 Webhook 消费活跃。最新交接预检有 1,316 条上游待处理更新、8,318 秒连续回执以及 4,294 毫秒心跳延迟。线上未配置 Paddle 商户参数。主 Bot 交接放行后使用本候选完成一次原地切换。

## 5.56 Telegram Stars 原生预付与币种对账

- V64 增加 `billing_stars_checkouts`。账单页按运营者的 XTR 报价购买现有月付或年付套餐。主 Bot 创建 Telegram 发票链接，通过受验签的 Webhook 核对 `pre_checkout_query` 的付款人、订单和金额。一个订单只接受一个付款许可，且 `/paysupport` 复用现有派发通道。[Telegram Stars 支付流程](https://core.telegram.org/bots/payments-stars)
- `successful_payment` 与 `refunded_payment` 按本地订单、Bot 和付款回执幂等处理。已知退款先于付款通知时记录两笔对应流水，套餐权益停止发放。已生效套餐的退款进入现有运营复核。账单、CSV、平台对账及注销后的匿名留存按原订单渠道和币种记录调整，XTR 与 USD 分列。[Bot API 支付对象](https://core.telegram.org/bots/api#successfulpayment)
- 两轮隔离 MySQL 8.4.13 通过实际 Webhook 入口和模拟 Bot API 验证签名校验、并发付款许可、金额和付款人检查、重放、退款乱序及 XTR 对账。Go 回归、租户 SQL 检查、四语种一致性与生产 WebUI 构建通过。真实 Stars 商户和付款验收仍待完成。
- 累计候选 `e08c5ed` 已在 `server` 核对三个程序、运行字段和 123 个 WebUI 文件。镜像 `sakura-bot:saas-inplace-e08c5ed` 的 ID 为 `sha256:494796bc7c43d9d10b306af74077a5ec3a0018c38ce6ff66d15eee7ffdc3bfee`。已清理 V63 服务器候选镜像，本机 V63 复原包仍在。V64 发布清单位于 `D:\Sakura-Bot-releases\saas-inplace-e08c5ed\release.txt`。
- 原 8081 就绪检查返回 200，助手 Webhook 消费活跃。最近交接预检有 1,321 条上游待处理更新、10,045 秒连续回执和 347 毫秒心跳延迟。线上未配置 Stars 报价及付款支持说明。预检放行后使用本候选完成一次原地切换。

## 5.57 Telegram Stars 账单补核与断点恢复

- V65 增加按 Bot 保存的 Stars 账单游标，复用现有账务周期任务。只有存在已经许可付款的本地订单时才读取 `getStarTransactions`。分页使用重叠记录校验位置，并在成功处理后保存游标。接口失败保留原进度，进程重启后可以接续。[Telegram Stars 账单接口](https://core.telegram.org/bots/api#getstartransactions)
- 付款与退款沿用本地订单核销。缺少发票编号的退款以付款编号、付款人和金额的组合指纹暂存，在核对原付款时关联。金额或归属异常进入现有支付复核，运营可触发重新读取账单。通过核对后清除复核项。待核对事项继续参与租户擦除前的财务判断。
- 两轮隔离 MySQL 8.4.13 使用模拟 Bot API 验证了跨页退款、分页偏移移动、接口失败后恢复、进程接管、金额不符及重新补核。两轮均通过 Paddle 下单与退款回归。Go 检查、租户 SQL 检查、四语种一致性和 WebUI 生产构建通过。真实 Stars 商户验收仍需线上配置。
- 累计候选 `9a6510c` 已在 `server` 核对三个程序、运行字段和 123 个 WebUI 文件。镜像 `sakura-bot:saas-inplace-9a6510c` 的 ID 为 `sha256:c5e8bbc5268d08ae6d2d1d4f8493d4fe3c62b9f65d78faca2feb956c6103e2a1`。旧 V64 候选镜像已从服务器清理，本机 V64 复原包仍在。V65 发布清单位于 `D:\Sakura-Bot-releases\saas-inplace-9a6510c\release.txt`。
- 原 8081 就绪检查返回 200，助手 Webhook 消费活跃。此时交接预检有 1,323 条上游待处理更新、11,304 秒连续回执和 4,877 毫秒心跳延迟。线上未配置 Stars 报价及付款支持说明。累计版本的后续部署见 §5.58。

## 5.58 V65 含助手状态热修原地上线

- `e9e68f6` 合入 `322f0aa` 助手状态修复，复用 `9a6510c` 的 123 个 WebUI 文件。服务器镜像 `sakura-bot:saas-inplace-e9e68f6` 的 ID 为 `sha256:cfab46a8fb8693b21d0122b8c773c4c42b7114fee13d350ce1cfa4a033db8c39`。发布清单位于 `D:\Sakura-Bot-releases\saas-inplace-e9e68f6\release.txt`。
- 在断开外部网络的 MySQL 8.4.13 上还原生产 V61 一致性快照，验证 V65 升级、重复迁移及 V61 程序对 V65 库的兼容。六张核心表的校验和一致，六张新增账务表齐全。Paddle 调整、Stars Webhook 与账单补核、助手状态及同会话保序回归通过。四路收件回归通过，隔离 Redis 压测中 P0/P1 限流等待 P95 为 1.17 毫秒。
- 2026-11-28 20:45（北京时间），原 8081 和公网返回 `e9e68f6`，就绪、登录与 Wiki 均返回 200。上线复核了原配置、挂载、依赖容器和助手消费连接。主 Bot 的 MTProto 心跳正常，交接预检有 1,376 条上游待处理更新和 35 秒连续回执。
- 已校验的回滚快照与原 Compose 镜像配置位于 `/root/Sakura-Bot/backups/original-v65-image-update.Ca4Eu2AD/`。回滚镜像为 `527ecb2`，其程序已通过 V65 数据库兼容检查。真实商户付款与主 Bot 线上 Webhook 交接仍待验收。

## 5.59 WebUI 按页面加载组件与静态缓存

- 旧版进入控制台前会加载完整的 Naive UI。该资源原始体积为 1.36 MB，本机公网读取压缩资源耗时 7.35 秒。源站登录页面和会话接口的抽样耗时为毫秒级。新版本按页面导入组件，并行加载控制台公共组件和页面依赖，并合并小型分包。
- 同一限速浏览器环境下，登录页可见耗时由 6.20 秒降至 3.63 秒，已登录的仪表板由 6.73 秒降至 4.17 秒。登录页加载的压缩脚本由 527,323 字节降至 286,091 字节。58 项 WebUI 单测、生产构建、浏览器渲染及 Go 静态资源和鉴权回归通过。
- `7c7da4a` 已更新到原 8081。带内容哈希的脚本和样式可以长期缓存，HTML 会重新验证，授权接口返回 `no-store`。镜像留有上一版的有哈希资源供已打开的页面继续请求。生产确认主 Bot 的 MTProto 心跳、助手消费、就绪、登录及 Wiki 可用。
- 镜像 `sakura-bot:saas-inplace-7c7da4a` 的 ID 为 `sha256:07cfde5c73978ef89c3d53647e1d6504ae4f3ab648285b0d9211f91b34fd3873`。回滚镜像为 `e9e68f6`，Compose 回滚点位于 `/root/Sakura-Bot/backups/original-v65-webui-2jh9y5vk/`。发布清单位于 `D:\Sakura-Bot-releases\saas-inplace-7c7da4a\release.txt`。

## 5.60 主 Bot Webhook 的高优先级收件隔离

- 主 Bot 的四个通用收件协程加一个 P0/P1 协程。每个运行进程按租户限制最多四个在途更新，领取时跳过已饱和的租户。任何单一租户占满四个槽位时，另一个租户的审核和交互仍可进入处理。继续使用同一会话的数据库分区租约和收件顺序。
- 使用隔离 MySQL 和模拟 Telegram 复现四个群的审核请求阻塞。在旧版中，另一租户的删帖请求和绑定回复在三秒内均未发出。修复后连续两轮都完成两种请求，此时原四个审核请求仍在等待，第五个同租户请求仍排队。四会话并发、同会话保序、助手公平收件、主 Bot 交接与 Stars Webhook 回归通过。
- Redis 持续负载验证中，另一租户的 24 次 P0/P1 发送全部获准，限流等待 P95 为 1.25 毫秒。Go 单测、静态检查和租户 SQL 门禁通过。候选继续使用 V65 数据库结构。
- `server` 上的候选镜像 `sakura-bot:saas-inplace-7d98801` 的 ID 为 `sha256:630e67167cbae24e5c616bedf9558afd70ca20a2d27c76fe6614143d8cb2bf9e`。已核验三个程序、220 个原 WebUI 文件与 Compose 启动字段。发布清单位于 `D:\Sakura-Bot-releases\saas-inplace-7d98801\release.txt`。
- 原 8081 就绪检查返回 200，助手消费活跃。候选与现网的交接预检记录 1,371 条上游待处理更新、1,122 秒连续回执，尚未达到主 Bot Webhook 交接条件。交接时使用本节候选及其镜像 ID。

## 5.61 单进程自部署入口与助手生命周期

- `sakura-main --all-in-one` 把轮询助手和既有内置工作任务接入同一进程。助手复用原有长轮询、配额、投稿、申诉和问答装配；控制台和 Bot 命令继续通过原管理器启停助手。重启等待上一轮退出。助手使用进程总内存与主日志配置。独立 `sakura-qa` 继续使用同一套运行时和现有 SaaS Webhook 接收方式。[自部署命令](go-deployment.md#单进程自部署)
- Wiki 助手和联网检索在单进程模式通过本地 Handler 互相调用，沿用会话鉴权、流式响应和取消信号。独立进程的服务地址和鉴权设置继续有效。
- 在 512 MiB 隔离测试容器中，连接隔离 MySQL 和模拟 Telegram，验证了进程内助手轮询、停止、Wiki 内部鉴权、全局内存配置和日志设定的保留。原 SaaS 双进程助手 Webhook 联合消费、全量 Go 单测、静态检查及租户 SQL 门禁通过。真实主 Bot 配合低内存整机启动仍待验收。
- 累计候选镜像 `sakura-bot:saas-inplace-56ee729` 的 ID 为 `sha256:76378ea69e5a6be6dc18181aa8fa2eed63b5406f70f1c9e56cfc2acc1efe94b0`。已核验三个程序、220 个 WebUI 文件、启动字段和 Linux 主程序的 `--all-in-one` 入口。发布清单位于 `D:\Sakura-Bot-releases\saas-inplace-56ee729\release.txt`。
- 原 8081 运行 `7c7da4a`，就绪检查返回 200，助手消费活跃。最新交接预检有 1,332 条上游待处理更新和 3,101 秒连续回执，尚未放行。

## 5.62 单进程整机启动与普通 HTTP 登录验收

- `5a43952` 使用 gotd 的 MTProto 测试服务器、模拟助手 Bot API 和隔离 MySQL 8.4.13 运行正常的单进程启动链。应用容器限额 512 MiB 并关闭额外交换空间，主 Bot、助手、内置工作任务和 WebUI 共同运行。无额外 Redis、S3、Qdrant 或 HTTPS 服务，容器峰值约 239 MiB，包含模拟器与测试程序。
- 实测首次管理员设置、重新输入密码登录、管理员会话、WebUI HTML 和运维接口。运维状态的助手 PID 与同一进程 PID 一致。通过运维接口停止助手后，主服务仍健康。真实 Telegram 账号及长期资源负载仍待验收。

## 5.63 原 8081 控制台响应热修

- 首屏提前发出会话请求和资源加载。首页取得授权后预取仪表板主数据；会话失效或租户变化时丢弃已预取的内容。首次登录缺少刷新 Cookie 时省去额外的续期请求。语言目录按需加载，定时与运行状态接口独立更新，导航预取使用 Vue Router 实际路由加载器。
- 50 毫秒延迟、4 MiB/s 的同一限速对照中，登录表单从 1.15 秒降至 0.63 秒，仪表板主数据约 1.09 秒，定时任务切页从 351 毫秒降至 119 毫秒。模拟定时接口延迟 1.75 秒时，仪表板主数据从 2.63 秒降至 1.08 秒。首屏压缩脚本从约 286 KB 降至 226 KB。
- 实现分支为 `c37ef1a`，由现网基线单独回移得到 `ee8a670`，已更新原 8081。原端口和公网入口、启动资源、无缓存会话元数据及助手消费均已复核。镜像 ID 为 `sha256:960b6bf00a5084f6844b45e546473347fe9ac46a555334e9edc67d54ad59bc28`，回滚镜像为 `7c7da4a`，回滚点为 `/root/Sakura-Bot/backups/original-v65-response-63mc99k8/`。发布清单位于 `D:\Sakura-Bot-releases\saas-inplace-ee8a670\release.txt`。

## 5.64 智能助手及总结进度频道标签

- 智能助手的必订阅频道选项、已选标签、评论助手、诊断和补录复用统一频道标签。可按名称、用户名、链接或原 ID 筛选必订阅频道，保存继续使用原频道引用。定时任务中的总结进度选项复用同一规则。
- 生产频道缓存确认截图中私有链接对应 `@FireflyMC · FireflyMC`。隔离浏览器检查了频道选项、已选标签、诊断及保存值，59 项 WebUI 单测和生产构建通过。
- 实现提交 `3391e74` 回移到 `894c8f3`，原 8081 和公网已提供新版本。就绪、登录、Wiki、主 Bot 心跳及助手消费已复核。镜像 ID 为 `sha256:b4812a244d3bd9eaed2e17dc685db6250f9dca643279fa43433a34e237b918c1`，回滚镜像为 `ee8a670`，回滚点位于 `/root/Sakura-Bot/backups/original-v65-assistant-labels-gqkmwn0i/`。发布清单位于 `D:\Sakura-Bot-releases\saas-inplace-894c8f3\release.txt`。

## 5.65 累计候选与 Windows Edge Relay

- `b1835d4` 已编译含单进程启动、收件隔离和控制台响应改进的 V65 累计候选。全量 Go 单测及租户 SQL 门禁通过，服务器核验了三个程序、240 个 WebUI 文件、启动字段以及 Linux 主程序和 Edge Relay 入口。
- Windows AMD64 便携包位于 `D:\Sakura-Bot-releases\saas-inplace-b1835d4\sakura-edge-relay-windows-amd64.zip`。解包运行通过，离线命令验证了加密状态更新及其余频道状态保留。真实设备授权与内容投递仍待验收。
- 最新累计候选 `8e62eba` 已带上 §5.64 的频道标签修复及上一版页面资源。服务器核验了三个程序、236 个 WebUI 文件和容器启动字段。镜像为 `sakura-bot:saas-inplace-8e62eba`，ID 为 `sha256:03431950d3cb906a4ab6b8e89259125b0817a234deb6a6e97cdd81c760725693`。发布清单位于 `D:\Sakura-Bot-releases\saas-inplace-8e62eba\release.txt`。
- 只读交接预检确认候选镜像和原 Compose 匹配。Telegram 待投递 1,007 条，原 MTProto 连续回执 717 秒，心跳延迟 2,358 毫秒，预检返回 2。原 8081 返回就绪 HTTP 200，继续积累交接回执。
- 已在隔离 MySQL 8.4.13 的 V65 库通过 Edge Relay 的 HTTPS 签名配对和设备指纹确认。验收入口为 `TestMySQLEdgeRelayLivePublicSource`，由测试账号本人扫码后读取 `@BotNews` 的公开内容，并核对签名投递进入对应租户的转发队列。本轮停在扫码，二维码和隔离资源已清理。
- 2026-11-29，测试账号的真实扫码已触发 Telegram 两步验证。验收用例支持通过私有临时目录交换 Telegram 的 SRP 挑战和本机计算的一次性证明，现有浏览器算法与 gotd 的测试向量比对通过。第二次授权窗口到期，实际账号登录和公开频道采集仍待完成。

## 5.66 租户社区运营分析与 V66 交接候选

- 原「运营分析」入口支持按当前租户的可见社区及日期范围统计私有归档消息、频道总结、已送达分发记录和 Guard 成功拦截。支持社区对照和每日 UTC 明细的 CSV 导出。分发记录按每条映射最近一次成功送达或更新计数。原历史总结入口在具备原站管理权限时仍可使用。
- 隔离 MySQL 8.4.13 两轮通过 V65 存量数据升级、V66 幂等、四项聚合和社区授权复核。浏览器通过桌面与 390 像素宽布局、筛选、导出、失败重试与旧总结入口验收。59 项 WebUI 测试、全量 Go 回归和租户 SQL 门禁通过。
- 候选 `0a50b5a` 已在 `server` 核验三个程序、243 个 WebUI 文件和运行配置，保留原 8081 的 97 个旧版本静态资源。镜像 `sakura-bot:saas-inplace-0a50b5a` 的 ID 为 `sha256:bfa82d5e57117b531cfcf7497a8249284acee1614e03bad5f58d35d64240cfa1`。发布清单位于 `D:\Sakura-Bot-releases\saas-inplace-0a50b5a\release.txt`。
- 只读预检确认候选与原 Compose 匹配。Telegram 待投递 1,082 条，原 MTProto 连续回执 45,215 秒，预检返回 2。原 8081 就绪检查返回 HTTP 200。

## 5.67 富文本定时发布与 V67 交接候选

- 「内容与互动」加入定时发布。运营者可对社区频道编写并预览 Telegram 富文本，设置发布时间、编辑和取消待发计划。选择器沿用 `@用户名 · 频道名称`。资料导出包含发布记录，租户擦除沿用现有租户表清理流程。[Telegram 消息格式](https://core.telegram.org/bots/api#formatting-options)
- V67 持久化请求去重、计划版本和投递租约。原主 Bot 使用既有限流发送。每次投递核对租户、作者、频道绑定和 Telegram 发布权限。发件前复核租约，明确限流后延迟重试，回执不明时转为「投递待确认」。
- 两轮隔离 MySQL 与模拟 Telegram 验收通过，覆盖权限隔离、幂等创建、版本冲突、取消、两个 Worker、权限撤销、回执中断和发件前租约失效。桌面和移动端通过格式工具、预览、计划保存、编辑定位和取消。全量 Go、59 项 WebUI 和租户 SQL 门禁通过。
- 累计候选 `362d8c4` 已在 `server` 核验三个程序、246 个 WebUI 文件和启动配置，保留原 8081 的 98 个旧静态资源。镜像为 `sakura-bot:saas-inplace-362d8c4`，ID 为 `sha256:3702ff1cbf1e13fea21c3709fda417b836bd30b598a710512a6ed343f6f4c77f`。发布清单位于 `D:\Sakura-Bot-releases\saas-inplace-362d8c4\release.txt`。
- 原 Compose 的只读预检返回 2。Telegram 待投递 1,081 条，连续回执 47,284 秒。原 8081 就绪 HTTP 200。

## 5.68 原 8081 的周报、转发与 UserBot 更新

- 周报复用频道历史与联网搜索，并默认使用新总结提示词。周报、转发和助手发送保留原生遮罩。转发底栏支持 Markdown、`{source_link}` 和 `{target_channel}`，样例预演使用实际投递的渲染逻辑。
- 第三方公开来源走已授权的 UserBot，单个受管目标就可新建规则。「Telegram 账号」新增平台管理员部署开关，保存应用时原主 Bot 重启。原 8081 已启用云端 UserBot。上线后核对到零个已授权云端账户和零条 SaaS 转发规则，15 条迁移规则待账号授权与目标绑定。
- `1660003` 通过 68 个 Go 包、59 项 WebUI 测试和浏览器流程验证。原 8081、公网就绪与登录、主 Bot 心跳和助手 Webhook 均已复核。镜像为 `sakura-bot:saas-inplace-1660003`，回滚镜像为 `894c8f3`，配置回滚点在 `/root/Sakura-Bot/backups/original-userbot-1660003-opivndqa/`。

## 5.69 原实例 UserBot 与平台管理员转发

- 原实例管理员在现有「Telegram 账号」页查看当前 UserBot。在现有「内容分发与转发」页，默认租户和默认社区可选择这条已经授权的连接。消息、编辑、断线补采和附件复用现有采集与投递流程。主 Bot 继续执行频道发布。
- 原地托管模式的默认租户平台所有者可创建自己的转发规则，继续核验租户状态和目标归属。普通租户按现有套餐准入。Go 权限回归覆盖普通租户、普通租户管理员及已停用租户。沿用原 WebUI 的四语种、样式与表单，浏览器验证了旧管理员会话选用原 UserBot。
- 已核对原 8081 与公网就绪、原 UserBot 重新连接及助手消费。镜像为 `sakura-bot:saas-inplace-87dc088`，ID 为 `sha256:e51532e207539802ebaa76bc7503b8de3f2fceb923b5b56f966787a285f42ed7`。回滚镜像为 `f2f91c3`，配置备份在 `/root/Sakura-Bot/backups/forwarding-admin-87dc088-1uyorr4h/`。
- 已验证三个目标频道的管理员和发布权限并绑定。14 条迁移规则已保存为停用，真实新投递为 0。`@Firefly520423` 仍待授权。旧机 `tg-forward-bot` 保持运行，等待确定切换范围。

## 5.70 转发规则编辑

- 在现有转发页选择 UserBot 已加入的公开频道，按 `@用户名 · 频道名称` 显示，可搜索。来源、读取账号、目标和转发方式可编辑。列表可直接启用或停用规则。底栏恢复原模板选择，选中即填。
- 附件类型和大小留空均显示「不限」。筛选和底栏直接显示，编辑时保存按钮保持可见。V69 在改动转发路线时保留已发送消息的记录和原来的规则名额。
- 70 个 Go 包、租户 SQL 检查、59 项 WebUI 测试和五项隔离 MySQL 8.4.13 测试通过。桌面与 390 像素宽的浏览器验收覆盖选择来源和目标、底栏填入、保存和启用。本次一并部署运营分析、定时发布和投稿审核。
- 原 8081 已升级到 `2bb6afa`。原端口、程序校验和、V69 迁移、主 Bot 收件、助手 Webhook 和公网转发页资源已核对。镜像为 `sakura-bot:saas-inplace-2bb6afa`，ID 为 `sha256:b630cd16e308ca35a01c6715064a42957c4a37c9a1c3667662816ac3213d2baf`。原镜像 `87dc088` 与回滚备份 `/root/Sakura-Bot/backups/original-v69-forwarding.y8ehumil/` 可用于恢复。发布清单位于 `D:\\Sakura-Bot-releases\\saas-inplace-2bb6afa\\release.txt`。
- 上线后有 14 条规则，其中 1 条已启用。暂未产生转发记录。旧 `tg-forward-bot` 仍在运行。它能发往 `@Firefly520423`，原 8081 的主 Bot 仍缺该频道的发帖权限。
- 随后启用了原 8081 的全部 14 条规则，沿用各规则已保存的设置。旧容器重载后只启用 `@jffnekjdnfn → @Firefly520423`。原旧配置备份在旧机 `/root/TG-Forwarder/config/.sakura-cutover-uLth8P58.rollback`。旧 Bot 无权给新主 Bot 授予该目标的发帖权限。
- 切换后 12 条来源状态正常。`@HoYoMusicLeak` 的两条规则遇到来源内容保护，暂未产生转发回执。
- 主 Bot 获得 `@Firefly520423` 的发帖权限后，已迁入 `@jffnekjdnfn → @Firefly520423`，并停止旧 `tg-forward-bot`。原 8081 的 15 条规则均已启用，13 条来源核对完成，另两条仍受 Telegram 内容保护。复核时尚无实际投递回执。

## 5.71 平台运维导航

- `/admin` 单独挂载导航，复用现有布局和主题。工作台从「平台运维」进入，运维页从「返回工作台」回去。菜单和直达地址使用同一套会话权限。运维页停止轮询租户账单角标与注销通知。
- 本地提交 `0da8907` 的构建与 60 项 WebUI 测试通过。桌面和手机浏览器验收了入口切换和平台财务对账，另逐一验证原平台管理员、托管平台管理员、映射审核员、支持操作员、普通租户和未登录访问。已将转发提示改为「已提交核对」。
- 候选 `0da8907` 已在 `server` 核对三个程序、452 个前端文件及原 Compose 配置。镜像 ID 为 `sha256:0c2d6473006ed4b5d36facf06a4e156c2f5506d2f073eb305cd0b5d91568fc19`。该导航待合入下一次累计升级。

## 5.72 转发、助手遮罩与入群资料

- AI 改写移除每日次数与旧的 512 字限制。旧规则里保存的次数已停止生效，旧客户端仍可提交该字段。现有计量、确认和用量提醒继续执行。
- 原 UserBot 的复制与改写任务由持有连接的进程领取。暂时断线进入等待并重试。原生模式使用同一账号和已有的 MTProto 发送流程，发送前核对源频道与目标权限，按原生回执记录结果。普通 Worker 可回收过期的发送记录。
- 助手提示词明确使用 `||…||`。独立的遮罩演示请求直接走既有富文本发送。入群卡片的资料按钮优先使用公开用户名或 MTProto 原生资料按钮。无法取得成员引用时，成员本人或有权的管理员可在弹窗查看本次验证的成员资料。[Telegram 原生资料按钮](https://core.telegram.org/constructor/inputKeyboardButtonUserProfile)
- 桌面和手机宽度浏览器验证了原生模式保存、删除每日次数字段和长提示词保存。隔离 MySQL 验证了原账号任务领取、断线后继续、原生回执和改写计量。助手遮罩及守护的原生资料和回退按钮测试通过。
- `c9cd7ee` 已在原 8081 原地更新，镜像 ID 为 `sha256:ce46725abcd38ee7a13f416344ddf3f0d398896505970c36b59649f74daa294f`。原端口、程序校验和、V69、主 Bot 接收、助手消费、15 条启用规则已核对。原 `tg-forward-bot` 处于停止状态。配置回滚点在 `/root/Sakura-Bot/backups/original-forwarding-recovery.u3u8zbom/`。发布包位于 `D:\Sakura-Bot-releases\saas-inplace-c9cd7ee`。
- 仅重试了确认为发送前误拦的 `@jffnekjdnfn` #2271。已收到 `@Firefly520423` #990 的发送回执。

## 5.73 转发模型选择和未定价改写

- 改写规则从「模型与提示词」选择具体厂商和模型，BYOK 选项读取当前凭据的模型列表。转发表单移除了次数、Token 提醒和手填模型 ID。
- 租户所有者可直接保存并启用使用未定价模型的规则。该规则记录实际用量，平台钱包扣款为零。选择已定价模型时，保存所见的价格版本，价格变更后重新确认才能按新价调用。
- 通过桌面与手机浏览器保存未定价、已定价和 BYOK 模型。SQLite 与隔离 MySQL 核对未定价模型可保存、调中所选厂商与模型、记下实际 Token 和零扣款，以及后续发布价格时旧授权不会触发付费请求。
- 原 8081 已升级至 `6687183`，镜像 `sha256:4d939ab619b7eddff056ee490bafad0e8df4ebb699170bc462cf0da21e907cf4`。公网 HTML 与转发脚本、主 Bot 和助手接收、V69 与 15 条启用规则已核对。现网有效平台价格仍为零项。回滚配置在 `/root/Sakura-Bot/backups/original-smart-models.giq9hzwa/`，发布包在 `D:\Sakura-Bot-releases\saas-inplace-6687183`。SaaS 分支包含同一修复 `06e494c`。

## 5.74 原管理员改写与默认底栏

- 全局默认底栏用 `@{target_channel}` 显示目标频道。助推路径用裸用户名。旧版同款底栏在读取与渲染时补齐 `@`，现网核到了 7 条。
- 原实例默认社区的已认证管理员可保存已启用的改写规则。第三方来源的改写用量记在目标频道和对应规则下。SQLite 与隔离 MySQL 已通过同一管理员会话的保存、所选模型调用、零扣款和底栏渲染。普通租户权限回归通过。
- 原 8081 运行 `8de75e6`，镜像 ID 为 `sha256:4b9e40e00aa2a9f0d58e24f60d23c5c255ed7579677b72ded332eb5957a5f1c7`。公网入口与转发底栏资源、V69、原主 Bot 与助手接收、15 条已启用规则均已核对。现网管理员预览确认了目标提及和助推地址，并查到未定价的 `xing4.1-preview`。回滚配置在 `/root/Sakura-Bot/backups/original-smart-admin-footer.glmtt5g2/`。SaaS 分支对应提交为 `4eccc3d`。

## 5.75 AI 转发保留 Telegram 格式

- 改写请求随正文提交原消息的格式位置和链接。发送前按原实体恢复加粗、链接和遮罩。遮罩正文作为占位符传给模型，恢复时沿用原文。格式标记不完整时沿用原消息格式。无格式源可以用 Markdown 生成 Telegram 实体。
- 新的改写结果以 `ready_rich` 保存正文与 UTF-16 实体。重试读取同一份结果。旧改写缓存沿用纯文本结构。SQLite 和隔离 MySQL 用模拟模型与 Telegram 发送验证了链接、加粗和遮罩，包含 429 后重试与原 UserBot 路径。
- 原 8081 已升级到 `5bc5284`，镜像 `sha256:9e896d8cb56f9b54b571d61f9ac5fc5954effb98d39c35b6bbfbcdfe575fb3a2`。V69、原主 Bot、助手收件和 15 条启用规则已核对。回滚配置在 `/root/Sakura-Bot/backups/original-smart-rich.9grrh6ru/`。SaaS 分支对应提交为 `bc2fa27`，发布包在 `D:\Sakura-Bot-releases\saas-inplace-5bc5284`。

## 5.76 原生 Rich 复制

- 原 UserBot 采集投递保留 MTProto Rich 块。部分正文通过同一个已授权会话补读。主 Bot 走现有原生发送接口，复制正文块并追加底栏。对目标核对时比较块结构，忽略会刷新的文件引用。原生 Rich 的 AI 改写当前沿用源文档。
- `@FireflyLeak` #10301 发布前，`@FireflyMC` 的复制规则已经启用。原 UserBot 后来核对至最新，旧采集器未写入这条原生 Rich 消息。目标发帖权限与来源内容保护状态已核对。该消息的目标回执仍为空。
- Go、租户 SQL 审计与三项隔离 MySQL 验收通过。验证了 Rich 部分正文补读与内容保护、完整标题块与链接及遮罩、底栏、原 UserBot 锁与断线重试、回执保存、撤回标记及人工修改块类型的冲突保护。
- 原 8081 运行 `a747eab`，镜像 `sha256:5315f5bcacc3ce9faa9ff55a1b85ca82bcf73e382f0cb74af7b9fdf8683f2214`。核对了 V69、主 Bot 和助手接收及 16 条启用规则。回滚点为 `/root/Sakura-Bot/backups/original-native-rich.26x6gyc5/`。SaaS 分支对应提交为 `dcc0de7`。

## 5.77 成员与名单及原实例封禁申诉

- 成员页支持群内成员查找、名单、按群清理和封禁申诉。原实例审核者可查看材料与附件、提交决定并查看回执。桌面和手机验收覆盖范围切换、请求被拒后的草稿保留及状态回读。
- 旧 Guard 的 4 个启用群通过常规社区绑定所需的主 Bot 权限和配置管理员归属检查。迁移命令按已核对的计划在同一个事务中接入默认社区。写入结果保存在 `/root/Sakura-Bot/backups/original-guard-group-adoption.CougsT7B/`。现网可列出 4 个群，4 个申诉入口都通过了有作用域的读取。
- 隔离 MySQL 验证了既有绑定的冲突回滚、重复核对、同群材料下载、超级群审核、通过解封、驳回、等待补材料、执行前撤权和断线后恢复。托管群的申诉执行链路仍待接入。

## 5.78 Rich 底栏频道链接

- 转发底栏渲染公开目标的 `@{target_channel}` 时写入显式频道链接。原生 Rich 发送沿用该实体。代码内的用户名按原模板渲染，已经嵌入链接的文字沿用其目标。助推路径使用裸用户名。
- 单测覆盖 UTF-16 偏移、预置链接与原生 Rich 投递。现网 `@FireflyLeak → @FireflyMC` 的规则预览确认 `@fireflymc` 对应频道地址，助推也解析到同一频道。现网入口引用了验收过的成员页资源。
- 原 8081 运行 `5cf1cca`，镜像 `sha256:2eb7fe739bb04d1def6a9badb27b2f5de41e95370626dd5d1109d5420a7c6668`。复核了 V69、主 Bot 与助手接收及 16 条启用规则。原配置回滚点在 `/root/Sakura-Bot/backups/original-members-footer.am7_5mae/`，发布包在 `D:\Sakura-Bot-releases\saas-inplace-5cf1cca`。

## 5.79 WebUI 首屏与原 UserBot 转发

- 原 UserBot 的成功轮询曾把 Telegram 建议的 300 秒间隔写成了最早可采集时间。自 `2418793` 起，实时通知可在下次定时轮询前唤醒采集。隔离 MySQL 验证了旧状态的立即领取、原游标保留及失败后的重试等待。生产已记录 14 次符合新逻辑的原 UserBot 来源核对，待发记录为 0，复核期间尚无新原帖完成投递的样本。
- `dffc817` 让加载和失败卡片复用登录页的样式及用户选用的深浅色。启动逻辑随 HTML 返回，公共控件一起打包，会话验证通过后加载相应页面。限速 Chrome 测试中，案件审核页脚本请求从 26 个降到 7 个，转发页从 18 个降到 7 个。普通刷新重新下载了 0 个脚本。公开 Wiki 测试正常，限速冷启动比 `2418793` 多用约 0.5 秒。
- 登录态 Chrome 已打开公网案件审核页和转发页，确认新版入口及 16 条启用规则。原 8081 的现行镜像为 `sha256:142bf52db2b6960c806d82253ddf4e2ce27404baa7eef7bac2d478280c740c76`。回滚点在 `/root/Sakura-Bot/backups/original-webui-theme.48ez06sz/`，对应 `2418793`。发布包在 `D:\Sakura-Bot-releases\saas-inplace-dffc817`。

## 5.80 原实例大附件转发

- 外部来源在下载附件前执行原帖、关键词、正则和规则媒体筛选。相册按整组说明匹配。超出 Bot API multipart 上限的原实例附件由主 Bot 的 MTProto 会话暂存，再以同一 Bot 的文件引用发布。发送前重新确认源和目标权限，暂存期间续租，实际发布使用既有发送防重机制。
- Go 及隔离 MySQL 验证了旧超限记录重入队、大小检查顺序、相册中较晚一项的说明和上传续租。公网重入队 `@Seele_Leaks` #40549 的三条记录后，`@zzz_leak` 收到 #3924，回执为 83,836,544 字节。`@nahida_leak` 和 `@fireflyleak` 均因关键词未命中而停下。
- 原 8081 的现行镜像为 `sha256:f340989afe6fbae73ec29e8e7d849459c433d3d4ff2e6dc999d1931db829f844`。原配置回滚点在 `/root/Sakura-Bot/backups/original-forwarding-media-40549.2b1u5vzj/`，对应 `dffc817`。发布包在 `D:\Sakura-Bot-releases\saas-inplace-5cce466`。

## 5.81 Wiki 相册断流恢复

- 相册生成遇到已确认的流式中断时，用同一个模型补跑一次非流式请求。已发出的其他相册请求可完成并保存结果。任务页显示模型响应中断的具体类型。
- 隔离 MySQL 和模拟模型验证了断流恢复及用量记录。并发测试确认失败的请求不会取消已发出的其他请求。公网 `/wiki/admin`、MySQL、Redis 及两个接收器均已复核。`@FireflyLeak` 原增量任务仍为失败状态，保留 1,056 组处理进度及 `message:1905` 断点。
- 现行镜像为 `sha256:ecd7449a5bb92997f768f799cfc2349ab4081a35b2c1d735be045b8255f752eb`。回滚点在 `/root/Sakura-Bot/backups/original-wiki-album-recovery.sdivg96q/`，对应 `5cce466`。发布包在 `D:\Sakura-Bot-releases\saas-inplace-34a0384`。

## 5.82 Wiki 历史核对限流续跑

- `@zaihuapd` 的历史核对失败与 Telegram UserBot 限流记录对应。读取消息时识别 Telegram 返回的等待时间，等到指定时间再继续核对。已经确认的计数、查询断点和普通失败重试额度均保留。
- 隔离 MySQL 验证了 `FLOOD_WAIT_73` 场景中的等待时间、任务领取条件和下一批消息 ID。生产原任务状态为失败，保留 `#2752` 续跑断点。原 8081 WebUI、MySQL、Redis 和两个接收器均已复核。
- 现行镜像为 `sha256:0648fedc38fd2b39db095f4636c1115f56c5185edfa52f43a719e262499ca59f`。回滚点在 `/root/Sakura-Bot/backups/original-wiki-history-recovery.38fc1t6s/`，对应 `34a0384`。发布包在 `D:\Sakura-Bot-releases\saas-inplace-281c30d`。

## 5.83 原实例应用环境配置迁移

- `data/.env` 中 18 项应用参数已迁入 MySQL 加密配置，包含模型默认值、助手配额、举报管理员、监控令牌和云端 UserBot 开关。52 项启动配置继续提供数据库连接、密钥、Bot 身份与基础设施连接。平台所有者可在「平台运维 → 运行配置 → 部署配置」编辑、保存和应用。云端 UserBot 开关在 Telegram 账号页。首次上线与回切使用[原地迁移命令](../deploy/saas-inplace.md#将应用环境参数迁到后台)。
- 隔离 MySQL 验证了加密入库、移出旧键后的启动回读、并发版本校验和敏感值遮罩。桌面与手机宽度验证了保存、应用和状态回读。应用配置会重载原进程组。外部助手由进程组管理，主进程只在持有本地助手时注册本地健康检查。
- 第一次切换的校验将空键清单判为错误，已自动恢复旧镜像和原文件。修正校验后完成上线，逐项核对源值、备份及精简后的启动文件，原 8081 和两个接收器通过复核。
- 镜像为 `sha256:fe7984ce40800acabb71ac61915ee6c08c89021d45a7f52b0104ac718c8e04e6`。回切文件、旧 WebUI 和数据库备份保存在 `/root/Sakura-Bot/backups/original-deployment-environment.zsz4npo3/`，对应 `281c30d`。发布包在 `D:\Sakura-Bot-releases\saas-inplace-df9a19c`。

## 5.84 原实例统一模型配置

- 「模型与提示词」的厂商配置同时为默认推理、用途绑定、嵌入和重排服务提供凭据。服务配置随厂商和用途统一保存。保存检索参数后，可在原页申请重启原进程组。助手配额由「AI 助手」维护。旧的 AI 环境字段从部署配置移出，旧草稿保存在加密历史中。原先未参与重排请求的候选条数参数已退役。
- 隔离 V69 MySQL 验证了迁移、旧设置拒写、未应用草稿保留及两份配置文档的事务回滚。桌面和手机宽度验证了统一保存和检索重启请求。现网只读核验比对了 8 个用途的原业务与平台路由、嵌入、重排和助手配额。实际使用的模型、凭据与参数完全一致。
- `72c6053` 已部署到原 8081，V69、主 Bot MTProto 与助手 Webhook 接收器通过核验。镜像为 `sha256:cadd148eb7f24121923075328e3881a499ddc105d3e2708f4114f60978713e32`。原文件、两份加密配置和数据库备份保存在 `/root/Sakura-Bot/backups/original-unified-ai.7smj1to5/`，对应 `df9a19c`。发布包在 `D:\Sakura-Bot-releases\saas-inplace-72c6053`。

## 5.85 托管申诉、会话接管申请和 Wiki 引用修复

- 托管群申诉按 Bot、申请人与群组隔离。审核前重核平台身份、Telegram 权限与当前封禁。解封结果不明时保留待核实回执。会话接管申请实时核验 Telegram 创建者，并给原租户管理员留通知及审计记录。原管理员释放会话后，申请方重新核验绑定。
- Wiki 增量整理只继承仍有效的修订。来源编辑、删除或失去核实后，系统会重新整理受影响词条，继续使用仍有效的证据。发布和历史回滚继续核对证据。五项定向验收覆盖迁移、申诉、接管、Wiki 组装及引用恢复。
- `@zaihuapd` 的 15:17 增量任务已从原断点续跑并发布。新出版记录 `714e0ea87696cb26610b959be8bb9151` 包含 738 篇，717 篇沿用原修订，失效引用为 0。原帖 #45487 编辑后，依赖旧内容的词条找不到可用支撑，暂不进入新出版记录。
- 原 8081 已升级至 V71，已确认公网、WebUI 资源、主 Bot MTProto 和助手 Webhook 消费。镜像 `sha256:187697df696a30833f82160412e184485cc3519e277c6abf90dbdcdd3a704ac2`，源码快照 SHA-256 为 `d91ceb1a10cdaaf1bb13c178d0bb1c80b10da790b9974527a37f8316665ebce3`。回滚备份在 `/root/Sakura-Bot/backups/original-v71-wiki.4w4033_1/`。构建与定向验收在 `server` 串行限额运行，对 `github.com/gotd/td/tg` 使用 `-N -l`。

## 5.86 接管通知的租户隔离与主 Bot 收件公平性

- V72 回填原租户自有的接管通知，然后移除通知到另一租户申请的外键。生产核对到两个本地归属外键、零个跨租户外键。接管通知支持分页，资产页按当前社区权限显示接入、解绑、Bot 权限与接管入口。
- 原主 Bot 的 MTProto 收件沿用 Webhook 的四个普通消费者和一个高优先级预留消费者，保留账号隔离与同分区顺序。原生 `/guard_review` 通过现有 Telegram 权限校验。三项定向 MySQL 用例通过，包含 V71→V72 兼容迁移、接管权限与分页、两种收件模式下的租户隔离。
- 原 8081 的源码快照 SHA-256 为 `b6083415218047fdf1a8ebf7ff9106666bf8eaa0e19aad50534af3187e058d6a`，镜像为 `sha256:2bcebc38f47fdbe3aeb19b2620553c135c68291de30378304a0a243aa4566ccd`。公网版本与就绪状态、原主 Bot 心跳、助手消费及接管列表未登录 `401` 已复核。回滚点 `/root/Sakura-Bot/backups/original-v72-tenant-notices.vm8sshkw/` 保留 V71 配置、原镜像和受影响表。构建和临时 MySQL 均已退出。

## 5.87 主 Bot 交接诊断与托管助手注销清理

- 「平台运维 → Telegram 投递」显示主 Bot 当前接收方式、心跳、连续观察以及 Telegram 上游待投递量。此诊断仅供平台所有者读取，可手动重新核对。真实浏览器于北京时间 16:30 核对到 MTProto、1,023 条上游待投递、165 秒连续观察，页面显示仍需满足 24 小时观察条件。公网匿名请求返回 `401`。
- 交接脚本校验 Git 修订或完整源码 SHA-256、镜像 ID 和在线版本，并核对助手 Webhook 本地消费。预检时无积压、激活时出现积压的交接，必须有覆盖 24 小时的原接收凭据。生产只读预检识别了上述两份镜像。20 项脚本回归、三项定向 Go 检查及 MySQL 交接回归通过。交接脚本在 `/root/sakura-transport-release.P5nZ98Vw/src/deploy/original-main-webhook.py`。
- 使用独立托管助手的租户在注销时会清除对应 Bot 的租户限流状态，并设置防止旧任务重新写入的标记。已验证收集主 Bot、原 QA 和独立助手的账号标识，复用现有 Redis 注销机制。
- 生产源码快照为 `e05c61eb6920271184c926dc9bcff3d799c2d93553214675c81997c37eed1f0f`，镜像为 `sha256:11378c2c6e3cd37f471c8e9b078a76eca69b00b71397580f35c6635c642c65c8`。数据库仍为 V72；原 8081、主 Bot 与助手接收均通过复核。回滚点在 `/root/Sakura-Bot/backups/original-main-transport-status.lgzz1oy8/`。构建和临时 MySQL 已退出。

## 5.88 计费恢复、共享向量清理与接入引导候选

- 模型已确认接收但尚无输出时，断流或取消按本地估算的输入用量结算。来源标签由客户端按实际来源写入。定向回归验证账务写入失败后重启只落一次账、释放预占、BYOK 零平台费用，以及 200 个低余额并发申请的敞口准入。
- 共享索引遇到嵌入错误或配额阻塞时，受租约保护的清理会删除已失效的向量和引用，并保留有效资料及原分页位置。私有归档界面显示实时采集起点，可按当前权限跳到同一频道的历史回填配置。
- 交接脚本区分 Webhook 注册成功与当前接收器已留下经过鉴权的入库回执。接收器已注册但尚无回执时返回 2，可用 `--check` 再核对。候选源码完整 SQL 门禁零告警，21 项脚本回归与五项定向 Go 检查通过。
- 候选保存在 `/root/sakura-saas-candidate.RmtfDUql/`，镜像为 `sakura-bot:saas-inplace-next-28fadc8e46f1`，ID `sha256:675e355fbe6c10f713687acafb83b2f541ad40194a47e72f62d2a2a0db95613c`。已验收的源码归档为 `source-verified.zip`，SHA-256 为 `28fadc8e46f11b6642f90509d86a1fbdd2744e8c1a41a8cadf456be45fa77576`。只读预检识别候选，读取到 1,010 条上游积压、1,284 秒连续观察，返回 2。生产继续运行 §5.87 所列快照以累积 MTProto 观察。

## 5.89 Agent 公平调度、Edge Relay 回填与共享检索候选

- Agent 每进程的两个工作位最多给同一租户一个模型规划位。已有工具步骤、审批及到期恢复继续按数据库租约领取。定向用例让一个租户的模型调用停住，验证另一租户仍能完成规划、取消后可领取原租户的下一步。
- Edge Relay 控制请求断线或 Telegram 权限核验暂时不可用时，历史回填在当前租约释放或到期后按原游标和剩余次数恢复。真实读取失败及明确拒绝仍按原策略处理。客户端故障用例和隔离 MySQL 的实际 HTTPS 签名协议回归通过。共享检索遇到来源撤回或证据变化时清除旧回答、刷新目录并移除失效选项。
- 候选源码归档在 `/root/sakura-relay-agent-candidate.5KfHVyYO/source.zip`，SHA-256 为 `8a9b9745f91f298b2e8fdaf713f86a3db4902963e91d456ef6a1774e50044019`，镜像 `sakura-bot:saas-inplace-next-8a9b9745f91f`，ID `sha256:0d47c71fd034466a8b50d27da7742720e84e3e421c73d98d5c6cfaea7e67e4d6`。全仓租户 SQL 门禁零告警、21 项脚本回归和三项定向 Go 检查通过。构建与临时 MySQL 均已退出。
- 候选只读交接预检核对到 1,011 条 Telegram 上游积压、2,102 秒连续观察，返回 2。原实例继续运行 §5.87 的快照。生产运行环境尚未配齐 Stripe、Paddle 原生支付参数及 Stars 套餐价格，真实设备授权和真实支付仍待验收。

## 5.90 后台支付渠道与旧配置快照清洗候选

- 原地 SaaS 的部署配置新增「支付渠道」。Stripe、Paddle 和 Stars 使用独立的加密文档 `merchant_environment_v1`。现有商户参数在首次启动时导入。平台所有者可保存掩码配置草稿，应用时校验同一支付渠道的必填项，重启原进程组后读取已生效版本。原 `.env` 可供旧镜像回切使用。Stars 仍要求主 Bot 通过 Webhook 接收。
- 旧配置导入在读取本地文件前清洗该租户的导入器快照，即使旧配置文件缺失。仅导入配置时跳过旧总结水位和投票数据。生产只读查询在原租户的 5 份导入快照中未发现所抽查字段的非空 AI 密钥。
- 全仓租户 SQL 门禁零告警。四项定向 Go 检查通过，其中隔离 MySQL 验证独立加密空间、凭据掩码、完整版本应用、重启读取和原部署配置。构建与临时 MySQL 已退出。真实商户支付和新版页面的生产验收待后续执行。
- 候选源码归档在 `/root/sakura-merchant-candidate.UNzUW4q1/source.zip`，SHA-256 为 `709d329884f09e8e9069969062ec65a26b48f63772149fc1ba97a2cc9dc3f00b`。镜像 `sakura-bot:saas-inplace-next-709d329884f0`，ID `sha256:f077d3c7044dda600257623fa7404c5a3f41e497c5911bc0babc95fdce26c78f`。只读交接预检为 1,031 条 Telegram 上游积压、3,014 秒连续观察。原实例继续运行 §5.87 的快照。

## 5.91 Windows Edge Relay 便携包

- 在 `server` 限额交叉构建 §5.90 源码快照的 `cmd/sakura-worker`，包含 §5.89 验证过的断线续跑代码。Windows AMD64 PE32+ 包在 `/root/sakura-merchant-candidate.UNzUW4q1/windows-amd64/sakura-edge-relay-windows-amd64-709d329884f0.zip`，SHA-256 为 `53b5bc642987b02ba5287dfa4caddc7e9062253831b6a06bbf69dda2980d6ece`。
- 下载后在 Windows 核对了包哈希，并在临时解包目录执行 `--version`、`edge --help` 和指定不存在的状态、口令文件的 `edge run --once --help`。版本输出 `2.6.4`，三条命令退出码均为 0，未创建会话文件。包内 README 包含从解包目录运行的 PowerShell 命令和配对、验证指纹及扫码说明。
- 生产 8081 就绪，Windows 构建进程已退出。此次只读核对生产的 Edge Relay 启动开关为关闭。真实设备验收需使用启用 Edge Relay 的 HTTPS 实例，并由已关联的 Telegram 账号本人完成扫码，随后核对签名回执及多页任务的断点续跑。

## 5.92 Wiki 增量任务引用修复

- `@zaihuapd` 的 Telegram 原帖 #45487 被编辑后，旧词条「OpenAI 200亿美元融资遇阻」唯一的引用失效。12 月 2 日 15:17 开始的任务在 §5.85 修复上线后，于 15:52 用原任务 ID 完成发布。新版依据修订后的原帖发布「OpenAI 融资传闻」，旧修订保留在历史记录。
- 增量续跑核对所有暂存修订的证据，集中重建失效词条并保留有效修订。单页发布过滤失效的继承项。数据库故障按原重试策略处理。人工审校后的自动发布失败时，保留审批并回滚发布写入。五项定向 MySQL 回归通过，构建和临时数据库均已退出。
- 生产镜像 `sakura-bot:saas-wiki-evidence-dfe1f07e9e63-verified` 的 ID 为 `sha256:b3f594561588a88378bad3658ede171a10990bb479c0fbd77d36b99e879b3f58`。源码包在 `/root/sakura-wiki-evidence.Om9L80RZ/source.zip`，SHA-256 为 `dfe1f07e9e634a120486e26e858d5b84d168cf126977efb110b01a904dc9c383`。补丁只替换原实例的 `sakura-main`，沿用 §5.87 的 WebUI、Worker 和 QA 程序。已核对就绪状态、原 WebUI、V72、MTProto 心跳和助手接收。回滚至补丁前程序的配置备份在 `/root/Sakura-Bot/backups/wiki-evidence-release.mtqsnt99/`。

## 5.93 V73 候选与验收记录

下列构建和验收均在 `server` 完成。当时原 8081 运行 §5.92 的 V72 镜像。

| 提交 | 已验收范围 | 服务器记录 |
| --- | --- | --- |
| `14d8395` | 补齐旧时间格式的总结水位，保留已有水位及投票记录。All-in-One 在隔离 MySQL、模拟 Telegram 和 512 MiB 限额下完成本地密码登录及助手启停，应用峰值约 209 MiB。 | `/root/sakura-legacy-watermark.QkgNsuIx/` |
| `40ba670` | 注销后的迟到收件与路由写入被挡住。旧接管通知归属另一租户时仍可查看。隔离 MySQL、Redis、S3 和 Qdrant 回归及对象版本、删除标记、未完成上传和向量残留核查通过。 | `/root/sakura-tenant-erase.qHb4CbCb/` |
| `13daed1` | Stripe 切换兼容旧中转订单，Stars 停售后仍处理已有订单及退款，Edge 回填按创建时间校验范围。六项定向检查和独立 SaaS Compose 支付字段检查通过。 | `/root/sakura-payments-edge.99ZnAR1a/run/` |
| `ce998bb` | V73 Stripe 结账申请、并发及跨重启重试、已验签迟到回执恢复。Edge 常驻启动重连、改动包 SQL 检查、四语与路由门禁和 WebUI 构建通过。 | `/root/sakura-stripe-durable.LduGdNdb/run/` |

- V73 增加租户隔离的 `billing_stripe_checkouts`，保存原报价、请求租约及 Stripe 会话关联。真实商户启用前，HTTP 回调和下单进程需要运行支持该表的版本。升级前已发出的会话仍按原会话 ID 核销。
- 累计候选 `sakura-bot:saas-inplace-next-ce998bb8314c` 的镜像 ID 为 `sha256:4ff58a7457c726313d4db9e65b6c7a3ae97861dcf24a974a1a8e0403c4fffa15`，源码归档 SHA-256 为 `bacea9c8152baffae381a371f2482842385024ee764ec0556003f911aba1f0ef`。同目录保存 `release-status.json`、WebUI 入口校验和及 Windows AMD64 便携包。测试容器和构建任务已退出。
- 该次生产预检确认助手 Webhook 活跃，主 Bot 仍通过 MTProto 接收。实测 683 条上游待投递更新和 16,884 秒连续观察。正式交接前需按 §5.37 复核当前积压和观察窗口。
- RFC §17.9 的真实 2.6.4 快照恢复仍缺源文件。在授权的 `server` 上核对过交接记录中的快照名称和备份目录。真实 Edge 扫码、多页设备续跑及真实商户验收也需要各自的真实回执。隔离回归使用测试账号及模拟支付事件。

## 5.94 原服务上线 V73

- 在 `server` 用已验收的 `0bec1af` 候选替换原 `sakura-summary-bot`。生产镜像为 `sakura-bot:saas-inplace-next-0bec1afd20ca`，ID 为 `sha256:80b96f0eaf0e6aee6b6b438c77d4e814ca598ccf27b59b743f01e30694cd8a4e`，源码归档 SHA-256 为 `b393be13afbd426d31f95dae9838ca226c99b21dee91974a70c72604d54be80d`。应用保留原端口、挂载、运行配置和依赖容器。部署任务已退出。
- 定向回归覆盖 Stripe 入账与 PaymentIntent 同事务提交、关联写入失败的回滚，以及隔离 MySQL V72 样本在 V73 上重复迁移和旧订单结算。生产迁移记录已应用 `73 stripe_checkout_claims`。运行镜像与验证记录保存在 `/root/sakura-stripe-settle.4mJlbyWm/run/`，其中 `native-deploy.json` 记录本次替换。
- 公网和原 8081 的就绪状态及源码版本一致，`/login`、`/wiki/admin`、`/forwarding` 的入口 JS 和 CSS 字节一致。Cloudflare 为公网 HTML 注入挑战代码。支付配置接口的匿名请求返回 401。
- 主 Bot 的 MTProto 心跳和助手 Webhook 消费连接均已复核。替换后重新累计原接收器的观察时间。复核时 Telegram 上游有 668 条待投递更新、551 秒连续观察，未出现可验证的新增受管收件样本。Webhook 正式交接仍按 §5.37 核对。
- 自然流量复核以同一容器的启动时间为起点。主 Bot 新增 1 条 MTProto 成员事件记录，助手收到并完成 4 条原 QA Webhook 入箱。原 UserBot 启用的 16 条规则中，14 条成功完成来源核对，另 2 条来源受内容保护。该时段尚无新增转发成功回执。V73 仍保留 §5.80 所述 #40549 的目标 #3924 回执及两条关键词过滤结果。公网会话接口报告 HTTPS 和 SaaS 模式，公开 Wiki 目录返回 JSON。只读证据保存在 `post-deploy-traffic.json` 与 `historical-forwarding-readback.json`。
- 替换前保存了 354,148,677 字节的单事务 MySQL 压缩备份，完成压缩完整性和 SHA-256 校验。回切目录为 `/root/Sakura-Bot/backups/v73-native-release.iokc6yih/`。回切镜像时保留 V73 表和已发生的账务记录。

## 5.95 RFC §17 验收覆盖与待办

按当前 V73 现网源码 `b393be13afbd` 核对。历史隔离验收按对应版本保留，现网观察按已记录样本判定。

| RFC | 已核对证据 | 剩余验收或实现 |
| --- | --- | --- |
| §17.1 租户隔离 | CI 配置包含全仓租户 SQL 检查。会话、账单、媒体、Agent、知识库和 Guard 各有隔离回归。候选 `5bd0747` 的改动包 SQL 检查见 §5.96。 | 同一发布版本上的完整双租户矩阵及独立审计。 |
| §17.2 Web 与反代 | V73 公网与 8081 均拒绝未授权 Origin 预检，返回 403，且响应无允许源和允许凭据头。公网匿名访问注册管理接口、支付设置和指标均返回 401。Cookie、CSRF、代理 IP 解析和 Webhook 密钥有历史回归。 | 以真实反代链路确认客户端 IP 和限流键，核对代理对 `CF-Connecting-IP` 的可信来源和清洗。 |
| §17.3 防抢注与双端权限 | 双租户绑定及匿名管理员拒绝有权限回归。创建者接管审核和权限变化后执行保护见 §5.85–5.86。 | 已授权 Telegram 测试群的实际撤权与操作拦截。 |
| §17.4 噪声邻居 | §5.36 隔离 Redis 的 P0/P1 配额申请 P95 为 1.52–2.67 毫秒。§5.60 的隔离 MySQL 覆盖一个租户占满四个收件位时另一租户仍能审核和交互。§5.45 另外验证了不同租户的注销任务并行。 | 同时施加转发与群管负载的端到端验收。托管群已销号成员清理仍需实现独立租户租约、MTProto 成员读取和执行前权限校验。现有清理入口使用原 Bot 全局活跃位。 |
| §17.5 计费与长输出 | 低余额 200 次并发准入、BYOK、断流与取消结算回归见 §5.88，V73 Stripe 幂等和账务回滚见 §5.93–5.94。候选 `5bd0747` 的完整长提示词到达模拟上游，三段 SSE 完整汇入 HTTP 答复，只落一笔账。 | 真实商户付款需有效商户配置和经授权的交易。 |
| §17.6 UserBot 接管 | §5.52 用真实 Telegram 登录和两个隔离 Worker 验证了会话及 peer 复用，备用 Worker 在 45.209 秒后完成实际 RPC。 | 当前版本的双控制面登录切换验收，以及已关联账号在真实 Edge 设备上的授权与跨页续跑。 |
| §17.7 转发与保序 | 双侧核对、原生、复制、改写及内容保护有历史回归。V73 已验证原 UserBot 的 3 条新复制映射和目标回执，旧 #40549 目标回执仍可读。 | 同一发布版本的乱序编辑、删除、相册、保序及保护策略组合回归和现网原生、改写的新回执样本。 |
| §17.8 向量与共享撤销 | §5.8 的真实隔离三节点 Qdrant、§5.13 的共享撤销 1.17–1.95 毫秒。当前源码有不同维度、非可信提示词及生成期间撤销用例。 | 当前发布版本下的长时间多节点运行证据。 |
| §17.9 自部署迁移与注销 | §5.93 记录了 512 MiB All-in-One、本地 HTTP 密码登录和隔离 MySQL、Redis、版本化 S3、Qdrant 的实际注销残留核查。§5.94 验证了 V72 到 V73 的兼容迁移。 | 仍需真实的 2.6.4 库、配置与隐藏 JSON 快照；现有迁移样本覆盖各自版本和输入范围。 |
| §17.10 WebUI 与语言 | 四语种词典键与占位符一致性和后台路由门禁见 §5.93。V73 公开资源和匿名入口保护见 §5.94。候选 `5bd0747` 的同一已关联用户在群聊和私聊分别收到英文和日文回复，SQLite、MySQL 回归均通过。 | 候选上线后的私聊与群聊语言验收。完整角色范围用既有授权会话核对。 |

- §15 仍需原地 SaaS 旧管理员兼容登录的退出验证。独立控制面已关闭该入口；退出原地兼容路径前，先确认现有所有者可以使用平台账户登录。
- `v73-acceptance-readonly.json` 保存本次公网和原端口的只读核查。线上公开注册关闭。主 Bot 保持 MTProto，助手消费者活跃。此次复核上游有 661 条待投递更新和 1,573 秒连续观察，交接继续按 §5.37 核对。

## 5.96 暂停后恢复的候选与交接准备

- `server` 已保留候选 `sakura-bot:saas-inplace-next-5bd0747a121b`。镜像 ID 为 `sha256:2e445635284db37016e7931ea310f8412330aae18f5634727485d78d39ca1914`，源码归档 SHA-256 为 `baece94e87442444cf45ebee69ec186d8e383879b6c230b53ae677b710902200`。托管助手 SQLite/MySQL 与长 SSE HTTP 三项回归通过，改动包 SQL 检查通过。构建任务和临时容器已退出，现网沿用 §5.94。
- 2026-12-03 09:29 UTC 复核同一 V73 生产进程。主 Bot 有 247 条原 MTProto 检查点、77 条成员记录和 7 条受管收件路由记录。助手已消费 425 条原 QA Webhook 入箱。原 UserBot 的 14 条来源成功核对、2 条受保护，3 条部署后新建的复制映射已有目标消息 ID 和回执摘要。复核时启用规则的发送队列为空。
- 服务器候选目录为 `/root/sakura-v73-acceptance.86Wi6gqw/run/`，`resumed-live-readback.json` 保存该次自然流量元数据。主 Bot 的交接配置保存在同目录的权限 `0600` 私有文件 `main-webhook.env`。应用继续使用原配置。带候选镜像及私有配置的正式 `--check` 返回 2，上游待投递 590 条，连续观察 57,984 秒。通过 §5.37 条件后再执行正式交接。
- 未携带密钥的入口探测经公网和 8081 均返回原应用的 404，公网探测未遇到 Cloudflare 挑战。结果保存在 `handover-https-preflight.json`。正式交接完成仍须收到第一条已鉴权的主 Bot 回执。

## 5.97 托管群已销号成员扫描候选

- 「成员与名单」提供托管群只读扫描。租户所有者或管理员选择自己已授权的 UserBot 并确认后，可扫描已核验的群组、查看进度或取消。每个租户同时处理至多一页，保存游标前复核群绑定、账号和任务租约。WebUI 只展示状态和统计，实际移除阶段仍待实现。
- 提交 `c685768` 仅在 `server` 上构建。隔离 MySQL 8.4.13 通过 V74 迁移、双租户同时扫描、取消后拒绝旧进度、UserBot 兼容回归和托管群路由权限回归。改动包租户 SQL 检查、四项前端检查及 WebUI 构建通过。验证服务已停止，临时容器数为零。候选保存在 `/root/sakura-managed-scan.f5lA0Jlk/run-next/`，镜像 `sakura-bot:saas-inplace-next-c685768a2eeb`，ID `sha256:9ef01a92320e15d65e235d1facd111b6314253c371e7983ba4ff5d278b130eb3`。
- 本次只读预检记录 V73 生产容器健康、重启 0 次、主 Bot 仍用 MTProto、QA Webhook 活跃。Telegram 上游待投递 658 条，连续观察 59,309 秒，未达到 §5.37 交接条件。`@zaihuapd` 在 2026-12-02 07:17:06 UTC 创建的增量 Wiki 更新于 07:52:10 UTC 进入 `published`。

## 5.98 托管群已销号成员清理候选

- V75 将已完成扫描的候选集合绑定到一张五分钟确认票据。操作者看到成员数后手动确认，Worker 才能逐项领取。扫描和清理共用租户并发限制。实际调用前再次检查候选仍是已销号的普通成员、UserBot 仍有群管理权限、账号与群绑定及任务租约。回执不明确的操作停在待核查，Worker 不会重放。
- `server` 上定向回归通过。隔离 MySQL 验证 V75 迁移、确认幂等、候选与账号隔离、一个租户等待回执时另一租户可完成清理，以及待核查任务不会重放。模拟 Telegram 验证普通群移除保留历史消息、超级群仅解除与本次操作完全相符的临时限制。托管群权限、UserBot 兼容、租户 SQL 检查、四项前端检查和 WebUI 构建均通过。仍需在授权测试群核验真实 Telegram 行为和 RFC 第 17 节的混合负载。
- 构建源码为 `1fe38babfc75`，服务器候选位于 `/root/sakura-managed-removal.3B9KH3/run/`，镜像 ID 为 `sha256:54c02c50fe4e80b46b402c7a5d1f02e9789ef33f2d7b8b78213eb22c6502ab11`，源码归档 SHA-256 为 `a6b6527704f52463394a4b9f222c2f76513a3fb3cf7c8f2dcef46653fec68d66`。验证服务已退出，临时容器数为零。
- `server` 只读预检确认 V73 生产容器健康、重启 0 次。Telegram 上游待投递 651 条，主 Bot 连续观察 60,017 秒，尚未通过 §5.37 交接检查。

## 5.99 相册派发竞态与 V75 转发验收

- 发布相册前统一复核整组成员。领取后新增或删减成员时释放旧批次，下一次按当前完整相册领取。回归通过真实收件处理入口模拟第三项在发送前到达，验证旧批次一次都未送出，三个源成员分别收到正确的目标消息 ID。
- 提交 `fa0a4ed` 仅在 `server` 上构建。隔离 MySQL 的 `TestMySQLChannelDistribution`、`TestMySQLChannelReconciliation` 及两个包的租户 SQL 检查通过。候选沿用 §5.98 验证的 WebUI，镜像 ID `sha256:0df18b6a429489d74a97318b423a464424030c7a62749326d45c76fb625bde4f` 位于 `/root/sakura-v75-forwarding.li8QK9/album/`。同一 V75 基线另外通过 `TestMySQLSmartDistribution`、原 UserBot 领取、超限视频关键词优先，以及两个真实隔离进程的 UserBot 故障接管。备用进程在 45.028 秒后复用已保存的 peer 和游标。验证服务已停止，临时容器数为零。
- RFC §17.7 的转发工作批次按同规则的原始消息 ID 阻塞，尚需补足同一来源 Chat 按观察事件入队顺序消费编辑及删除的验收。现网原生与改写新回执仍需采样。
- 生产 V73 复核健康、重启 0。主 Bot 上游待投递 657 条，连续观察 60,608 秒，交接未就绪。应用端口绑定宿主机回环。生效的 Caddy 路由将该域名转往 8081，当前路由无客户端 IP 头归一化配置。RFC §17.2 仍需贯通 HTTPS 入口验证应用可见的真实客户端地址与独立限流键。

## 5.100 原 UserBot 并发转发与旧管理员迁移

- 原 UserBot 的复制和 AI 改写由两个工作器消费，发往同一目标频道的批次仍需等待在途批次完成。媒体下载和暂存改为单独运行，慢附件不会挡住频道同步及原生发送。隔离 MySQL 验证同一来源发往两个目标时，第二个目标能在第一个目标的发送调用期间完成，同时阻止另一个规则抢占第一个目标。
- `5361364` 为原地 SaaS 增加启动项 `SAKURA_LEGACY_ADMIN_AUTH=false`。停用后拒绝旧派生管理 Token、Cookie、Bearer、URL Token、Telegram 旧登录组件及旧刷新。已签发和新登录的数据库平台所有者仍可续期并访问原管理接口。检查已覆盖自部署及独立控制面。生产关闭开关前仍需通过原站点验证平台所有者能重新登录。
- 含上述两项的候选 `da0b773` 仅在 `server` 构建。六项后端定向回归、改动包 SQL 检查、七项前端会话检查以及 WebUI 构建通过。候选在 `/root/sakura-v75-concurrency.eBE9VA/run/`，镜像 ID `sha256:1eb3e1f5e139e605798b05060ddc89af953c68daef11bd462c9f4cbe5f9a521b`。验证服务已退出，临时容器数为零。
- 生产主 Bot 尚为 MTProto。上游待投递 654 条时的无确认取样包含 65 条消息、30 条投票更新、4 条入群申请和 1 条频道帖。应用收件与已启用转发规则的发送队列为空。候选预检确认生产 V73 健康、重启 0 次，上游仍有 652 条、连续观察 61,550 秒，未达到交接条件。

## 5.101 已发布转发消息的编辑与撤回保序

- V76 为每条转发规则持久化已接受的编辑与撤回序号。两个工作器同时领取时，已发布消息按该序号执行。仍待首次发布的消息沿用源消息 ID 和相册规则。迁移为历史行使用默认序号 `0`，这些在途编辑或撤回按原有消息 ID 排序。批次发送前再次校验已领取版本和序号，防止发送过期准备结果。
- 候选 `ee06bfc` 在 `server` 通过 SQLite、MySQL 的编辑与撤回回归。同一账号的同聊天收件保序、忙碌租户隔离、原 Webhook 桥接和不同目标并发回归均通过。更早的 Telegram 更新如果尚未送达，无法参与已入库任务的排序。已有检查点仍会拦截过时源状态。租户 SQL 检查通过，沿用 §5.100 同一份 WebUI。
- 候选位于 `/root/sakura-v76-order.3N47D7/run/`。镜像 ID `sha256:19d263e7ee88ccc29319e7f758b6d4c8b7f1f65b31b98474bfcf50aea79effc0`，源码归档 SHA-256 `c240780b6756203632df90ada472c52bb27ad338e6d6f6c3e6078b679406d322`。验证进程已退出，临时容器数为零。
- Chrome 公网健康接口返回 `ready`，MySQL、Redis 和 Qdrant 均通过。回读生产 V73 重启 0 次。主 Bot 上游待投递 679 条，连续观察 62,432 秒，交接未就绪。只读数据库核对确认一位有效默认租户所有者有本地登录凭据及未到期会话。旧管理员关闭项尚未设置，仍需在实际站点核对所有者能重新登录。

## 5.102 反代客户端 IP 候选与原地交接配置

- 生产 Caddy 的 8443 端口观测到来自 Cloudflare 回源网段的连接。应用端口的实测直连代理为 `192.168.32.1`，现有 `TRUSTED_PROXIES` 仍包含旧地址。候选先验证转发链中的实际 Cloudflare 节点，再读取该节点提供的客户端地址。普通反代继续按可信 `X-Forwarded-For` 链路解析。
- `a727e8e` 的六项定向检查在 `server` 通过，覆盖反代地址、独立登录限流、CORS、会话兼容、代理参数验证及配置原子替换。暂停前已完成编译与检查，恢复后仅用原二进制完成镜像导出。沿用 V76 的 WebUI。镜像 ID `sha256:1d354e3801e7bd19fca0aa8c673f6158808bec7ba379c50a95587b65980fe467`，源码 SHA-256 `ea448d56fdc6d3e5e2c16f5570392ec2deb79374957572fdc889a44c005b6148`。候选目录为 `/root/sakura-v76-proxy.4O83jG/run/`，验证服务已停止，临时容器数为零。
- 同目录权限为 `0600` 的 `main-webhook.env` 已包含原主 Bot 三项 Webhook 配置及正确的代理地址。真实 `--check` 核对候选镜像后返回 2，上游待投递 1,118 条，连续观察 69,144 秒。生产继续使用原配置。上线后需核对真实公网路径中的客户端限流与首条已鉴权的主 Bot 回执。

## 5.103 反代真实连接与共享 Redis 限流隔离验收

- 在 `server` 的独立回环监听器运行与生产同一份 Caddy 2.11.9。两个不同 TCP 源地址通过默认反代设置分别得到对应的 `X-Forwarded-For`，自带的转发地址和协议头被规范化。Caddy 会透传其他请求头。该结果与应用只接受经验证的 Cloudflare 客户端地址的回归配套。
- 提交 `abf6e89` 只增加 `TestRedisLoginRateGateIsolatesProxyClientsAcrossReplicas`。用原 `a727e8e` 候选的验收源码及单个测试文件在 `server` 编译测试，两个独立 WebAPI 登录实例使用同一个隔离 Redis。九个用例通过，同一地址的限额跨副本累积，不同地址独立计数，重复或无效的 Cloudflare 头不会重置限额。使用原 `a727e8e` 镜像，未另行构建发布镜像。
- 定向验证保存在 `/root/sakura-v76-proxy-gate.VWQFYq/`，Caddy 试验进程和临时验证容器已退出。生产健康且重启 0 次。该证据覆盖真实 TCP 反代行为与共享限流的隔离验证，生产的 Cloudflare 至应用路径仍需在切换后实测。

## 5.104 生产 V73 表结构的迁移与旧镜像兼容演练

- 在 `server` 读取生产 V73 的 9 份表定义及 73 条 `schema_migrations` 记录。隔离 MySQL 使用生产同一镜像和数据库字符集，在空结构中写入合成频道、转发规则和已送达映射。生产业务行复制数为零。
- `a727e8e` 候选的 `sakura-main --migrate-platform` 仅应用 V74–V76。原 73 条迁移记录和合成样本的旧字段逐字节一致。既有行的转发顺序字段默认 `0`，核对通过新增表、可空字段和索引列顺序。第二次执行新版命令，以及用线上 V73 镜像执行迁移命令后，迁移记录、表结构和样本投影保持一致。该结果覆盖迁移命令的回切兼容，完整应用回切行为仍待实网验收。
- 在生产两张待改表上查得 InnoDB 历史行版本分别为 `1` 和 `0`，无 FULLTEXT 索引。两张表的数据和索引估计合计 3,604,480 字节。空结构演练中的执行耗时仅用于验收，正式索引构建仍取决于生产元数据锁和负载。证据保存在 `/root/sakura-v73-v76-schema.rBdIyZ/`，验证服务和隔离容器已退出。
- 复检时生产服务健康、重启 0 次。主 Bot 上游待投递 1,145 条，连续观察 69,986 秒，正式交接预检返回 2。

## 5.105 转发与群管混合负载验收

- 用 `a727e8e` 的服务器候选源码和 `b248d0a` 的单个测试文件，在隔离 MySQL、Redis 和模拟 Telegram 中运行实际转发及群管入口。繁忙租户的一次复制转发和四个群管删除保持在途时，另一租户的 P0 删除和 P1 私聊申诉均在约 46.6 毫秒内写入完成回执。释放模拟发送后，繁忙租户的转发映射正常提交。
- 同一候选的 Redis 定向负载用例持续约 12 秒，P2/P3 获准 249 次、延迟 5,511 次，P0/P1 24 次均获准，配额申请 P95 约 0.70 毫秒。这是隔离夹具中的配额时延。实网混合流量的端到端时延仍待观测。日志保存在 `/root/sakura-v76-mixed.QiZIH8/mixed-load.log`，验证服务及临时容器均已退出。
- 生产复核时原接收和 Webhook 收件队列均为空，没有启用人工审核的转发规则，宿主镜像部署服务未运行，备份目录可写且分区可用约 77.5 GiB。主 Bot 上游待投递 1,147 条，正式交接预检仍返回 2。

## 5.106 共享撤销与模型兼容重试

- `fdf527c` 在首次模型发送及兼容重试发送前重新验证会话权限和共享证据。隔离 HTTP 测试验证未撤销时仍能从不支持 `stream_options` 的响应恢复。第一轮已发出、返回兼容错误前撤销时，接口返回 409，模型仅收到第一轮。已经完成的生成使用原有结算和输出前检查。
- `server` 隔离 MySQL 与真实 Qdrant 1.18.1 回归通过。两套应用对象通过独立连接共用存储。撤销后直接检查旧向量仍在时，读取副本已拒绝新搜索及已取出的旧引用，仍可召回另一个批准来源。这覆盖跨应用副本撤销和清理前隔离，Qdrant 多节点故障恢复沿用 §5.8 的验收记录。
- 候选仅在 `server` 构建，保留同一 V76 WebUI。镜像 ID `sha256:81508b3c10f0cfe9790ecbbfe2bc819412d62a2339bf09784595bb63588f19a0`，源码归档 SHA-256 `1804caa3ed56db77dc3b14f23282cfe56bc477f349d2529ac60d208d6ad920c3`，目录 `/root/sakura-v76-knowledge.rT9UON/run/`。验证服务和临时容器已退出。沿用 §5.102 的私有切换设置核对该候选，主 Bot 上游待投递 1,148 条，连续观察 72,373 秒，正式预检返回 2。

## 5.107 主 Bot 鉴权回执与处理状态诊断

- `4c1bfae` 保留现有首条鉴权回执判定和交接退出码，并在 Webhook 启用后输出 `main_processing_sample`。它汇总本次接收周期至多 100 条回执，分别记录原处理链和托管收件箱状态。元数据回执、排队、处理器结束和结果不明分别计数。转发、归档或群管是否实际生效仍按各自的业务回执核对。
- 五项脚本回归及隔离 MySQL 查询通过。验证了排除旧周期和无关账号、元数据回执可证明接收、两条处理链分别统计及 100 条上限。用于真实预检的脚本在 `/root/sakura-v76-receipts.kDzUFx/source/deploy/original-main-webhook.py`，SHA-256 为 `c8689c8486a34f76bafc33cd95d1f60b62e2cdd5920032228279f47af1121fdb`。应用镜像沿用 §5.106，验证服务和临时容器均已退出。
- 新脚本对 §5.106 候选执行的正式预检返回 2。生产 V73 健康、重启 0 次，主 Bot 上游待投递 1,161 条，连续观察 73,095 秒。

## 5.108 计费精度、并发准入和租户权限验收

- `9b3713b` 使用整数累加全部 token 费用分项后统一向上取整。应收 6 微元的回归按 6 微元结算；多模态不重复计费，无法以 `int64` 表示的费用进入现有异常处理。隔离 MySQL 双连接池同时发起 200 个不同幂等请求，$0.01 余额下获准 2 个、拒绝 198 个。跨副本释放后余额仍为 $0.01，剩余预占归零。这次验收只模拟准入与释放。
- 同一候选通过了有效期角色检查、会话租户头校验、跨租户媒体隔离、调用 Telegram 前拒绝外租户转发资产，以及审核权限撤销后不执行已入队解封。群管测试使用模拟 Telegram，真实群组撤权仍待验证。
- 候选仅在 `server` 构建，沿用 V76 WebUI。镜像 ID `sha256:5fd96182a316ea13157e26b70dec6e32edf8382a0b11f038f2fa9d53ae26b41e`，源码归档 SHA-256 `afc3eb32528bb772ec2acc9b7fe9f47a0de7232d043d3e8757297f5e5b496ff8`，目录为 `/root/sakura-v76-finance.wniVCB/run/`。验证服务和临时容器均已退出。使用 §5.107 切换脚本及 §5.102 私有设置核对候选，生产健康、重启 0 次，待投递 1,174 条、连续观察 78,019 秒，正式预检返回 2。

## 5.109 从 v2.6.4 实际初始化结构迁移至 V76

- 在 `server` 从 `v2.6.4` 的精确提交 `8610ce0` 构建了一次性夹具。使用该版本的主库、助手计费、Wiki 和 Guard 初始化方法建表，用旧程序写入总结水位与投票隐藏 JSON，再插入含数字、用户名和 URL 的频道引用。隔离 MySQL 只含合成数据。历史生产快照仍缺失。
- 用 §5.108 候选镜像依次执行平台迁移、默认配置导入、频道标识回填及部署状态导出。旧业务列和三个原文件逐字节一致。导出 JSON 保留总结消息 ID、投票状态及频道配置。核对了实际总结水位投影、旧字段仍保留及新 `telegram_chat_id` 映射。重跑导入、回填和导出后，应用状态与三个文档版本保持一致。
- 夹具和结果保存在 `/root/sakura-v264-v76.JcONik/`，验证服务及临时容器已退出。生产 V73 健康、重启 0 次。当前候选预检仍返回 2，Telegram 上游待投递 1,179 条，连续观察 78,936 秒。

## 5.110 最终候选镜像内容核对与切换入口

- 在 `server` 按候选镜像 ID 和源码归档 SHA-256 核对 §5.108。镜像内三个可执行程序逐字节匹配服务器构建清单，全部 100 个 WebUI 文件逐字节匹配已验收的 WebUI 构建。镜像审计容器以只读文件系统读取内容，随后已退出。
- §5.108 候选目录的 `apply-verified.sh` 已准备完毕，SHA-256 为 `28dbca938e1da1fa8f9e027928710f283f1906c98de2ff5852f75dc0e4074160`。启动入口重新核对镜像、验证清单及私有配置，确认原服务健康且没有宿主部署请求，再用 §5.107 脚本执行正式预检和原地切换。通过正式门槛后使用独立 systemd 单元运行该入口，SSH 断开时继续由服务器托管。
- 最新预检返回 2，生产 V73 健康、重启 0 次，Telegram 上游待投递 1,183 条，连续观察 79,272 秒。备份分区可用 77,819 MiB。切换入口未启动。

## 5.111 V76 当前候选的 RFC 验收清单

§5.110 核验的 `9b3713b` 已按 §5.113 完成生产接收器切换。权限、媒体、向量和原生转发验收见 §5.114–5.119，注销与付款收尾见 §5.120–5.121。V77 自部署、回切及平台入口验收见 §5.122–5.123，转发并发与当前反代修复见 §5.124–5.125。

| RFC | 已有验证 | 待验收 |
| --- | --- | --- |
| §17.1 租户隔离 | §5.114 修复裸库统计根路径漏检。§5.115 验证会话、租户头、转发资产、账单、私有知识、Guard、媒体和 Agent。§5.116 验证旧 Guard 案件详情的数据来源、验证会话、通知和排障审计链隔离。§5.118 用真实 MySQL 和版本化 MinIO 验证媒体 HTTP 入口。§5.123 验证普通租户会话的平台后台路由矩阵。 | 完整角色组合的线上联验及独立审计。 |
| §17.2 Web 与反代 | §5.94 验证公网 CORS 和匿名保护。§5.102–103 验证可信链解析、Caddy 转发和跨副本共享 Redis 限流。§5.125 核对两个真实公网出口在生产 Redis 的独立限流桶，并在当前版本验证代理 HTTPS 和 Cookie 同源校验。 | 登录组的阈值及跨副本累计由隔离回归验证。 |
| §17.3 防抢注与双端权限 | §5.85–86 验证接管和权限复核。§5.108 验证模拟撤权后拒绝已入队解封。 | 授权 Telegram 测试群的实际撤权、匿名操作拦截和托管成员清理。 |
| §17.4 噪声邻居 | §5.98 验证不同租户的清理互不阻塞。§5.124 在 Native 和 Webhook 两种入口验证繁忙转发与群管在途时，另一租户的高优先级回执落库。原 UserBot 的两个大件任务在途时，独立目标仍有普通投递容量。 | 生产自然混合负载的时延和真实清理并行。 |
| §17.5 计费与长输出 | §5.108 验证精确计费及双 MySQL 连接池 200 个请求的准入与预占释放。§5.88、§5.96 覆盖长输出、断流、BYOK 和用量幂等。 | 已配置商户和授权交易的真实结算。 |
| §17.6 UserBot 容错 | §5.52 用真实 Telegram 回执验证扫码接管及会话、peer 复用。§5.99 验证独立进程崩溃后的租约接续。 | 当前版本真实多控制面扫码，以及真实 Edge 设备跨页续跑。 |
| §17.7 转发同步与保序 | §5.99、§5.101 验证相册变化、过时版本拦截、已入库事件保序和不同目标并发。§5.118 复查历史目标回执。§5.119 验证原生转发按最新源帖核对筛选依据，覆盖同秒编辑、整组等待采集、取消及恰好一次发送。 | 上线后的新原生转发和 AI 改写业务回执。 |
| §17.8 向量隔离与撤销 | §5.117 在当前版本通过真实三节点的并发初始化、故障与恢复、92 秒持续读回、跨节点授权撤销和不同 BYOK 维度。模拟供应商覆盖实际请求中的提示词边界。 | 更长时间的多节点运行及真实供应商行为验收。 |
| §17.9 自部署与迁移 | §5.104 演练生产 V73 表结构迁移，§5.109 验证 `v2.6.4` 实际结构及合成数据的迁移。§5.118 核对旧版回切所需的旧库。§5.120–5.121 验证多存储清理、付款收尾及 V77 加列。§5.122 验证 V77 512 MiB All-in-One 及两版实际控制台进程的同库往返。 | 真实历史快照、长期运行、线上实际回切、历史回执脱敏及真实商户结算演练。 |
| §17.10 路由与多语言 | CI 校验四语词典及路由分离。§5.96 有私聊与群聊语言回归。§5.121 验证当前镜像沿用的 WebUI 文件与词典。§5.123 验证真实数据库会话对平台路由、旧裸库和命令中心的访问门槛。 | 授权线上会话中的普通租户后台拒绝、同一已关联用户私聊与群聊语言。 |

## 5.112 当前候选的 512 MiB All-in-One 验收

- 从 §5.110 的精确源码编译单个 `TestMySQLAllInOneLocalConsole` 测试，在候选镜像中读取实际 WebUI。应用和模拟器所在容器限制为 512 MiB 且关闭交换空间。使用隔离 MySQL 和模拟 Telegram，按自部署模式验证无 Redis、S3、Qdrant 和 HTTPS 时的本地密码登录、同进程助手启停及就绪接口。
- 测试通过，容器内存峰值 221,106,176 字节，约 210.9 MiB，OOM 计数为零。MySQL 在另一隔离容器。日志位于 `/root/sakura-v76-allinone.7ysd6U/all-in-one.log`，验证服务和容器均已退出，发布镜像沿用 §5.110。
- 生产仍健康且重启 0 次，主 Bot 待投递 1,184 条，连续观察 80,910 秒，正式预检返回 2。

## 5.113 生产 V76 原地切换

- 2026-12-04 01:25（北京时间），`server` 上的 MTProto 接收器已连续观察 86,451 秒，心跳延迟 838 毫秒，主 Bot 在 Telegram 上游有 1,228 条待投递，正式预检返回 `0`。`sakura-v76-original-cutover.service` 在完成备份后原地替换原服务，切换命令以 `0` 退出。
- 生产镜像为 `sakura-bot:saas-inplace-next-9b3713b53488`，镜像 ID `sha256:5fd96182a316ea13157e26b70dec6e32edf8382a0b11f038f2fa9d53ae26b41e`，运行版本 `afc3eb32528bb772ec2acc9b7fe9f47a0de7232d043d3e8757297f5e5b496ff8`。MySQL 迁移至 V76。配置及数据库备份位于 `/root/Sakura-Bot/backups/main-webhook-cutover-94zvt5y0`，目录权限为 `0700`，`data.env` 和 353,373,932 字节的 `database.sql.gz` 权限为 `0600`。前序镜像 ID `sha256:80b96f0eaf0e6aee6b6b438c77d4e814ca598ccf27b59b743f01e30694cd8a4e`。
- 主 Bot 与 QA 均运行 Webhook，QA 消费进程正常，主 Bot 收到本接收周期首条鉴权回执。切换核验时上游还有 1,009 条待投递，部署后检查已降至 0。替换后的容器健康，重启计数为 0。切换单元已停止，验收容器已退出。
- `127.0.0.1:8081` 和公网均核对 `/api/health/live`、`/api/health/ready` 和 `/login` 返回 `200`。两端运行版本匹配发布镜像，MySQL、Redis、Qdrant 均就绪。公网登录页 HTML 与源站存在字节差异，所引用的四个 WebUI 脚本及样式文件哈希均与源站一致。生产仍使用已核对的可信反代地址配置，旧鉴权兼容仍开启。
- 部署后以原主 Bot 当前 Webhook 启用时间为起点查询真实转发映射，首轮复核尚未查到带目标消息 ID 的已发送回执。原生转发和 AI 改写的业务验收、实际 Cloudflare 客户端限流及线上授权会话继续按 §5.111 完成。

## 5.114 旧版裸库表列表的权限修复

- 独立审查发现 `/api/tables` 匹配旧版表列表路由，却未匹配此前只判断 `/api/tables/` 的平台权限与 SaaS 禁用规则。通过旧接口身份检查的默认租户所有者或管理员有机会读取全库表的行数和空间统计。`e7d3c7b` 统一集合路径和子路径的判定，自部署沿用平台运维权限，SaaS 拒绝整组旧版裸表路由。
- 在 `server` 用 `e7d3c7b` 的精确源码执行定向 HTTP 回归。平台所有者认证后访问 `/api/tables`、表定义和行列表，三项均返回 `403`。同一次回归验证 Webhook Secret 和托管模式的初始化禁用。上一镜像的隔离双租户批次中 `TestMySQLBreakGlassHTTP` 和 `TestMySQLTimedCustomRolesHTTP` 通过，批次在 `TestMySQLGuardTenantSubjects` 运行期间达到 75 秒总时限。其余用例仍待验证。日志分别位于 `/root/sakura-v76-db-gate.fjZNUR/regression.log` 与 `/root/sakura-v76-tenant-audit.tLaXlG/results.log`。
- 2026-12-04 01:48（北京时间）在原 `server` 服务部署镜像 `sakura-bot:saas-inplace-next-e7d3c7bcedc6`，镜像 ID `sha256:9b876a7d7c2399c3d11ec75d5fa9642a4ac64bb4ffaf8ba63f36e3161ad5b6c7`，运行版本 `648cc34a9358205358e8b89eeacd356ec45dbf62165c3cd5253f156048b0b253`。数据库仍为 V76。回切所需的上一个镜像和 Compose 配置记录在 `/root/Sakura-Bot/backups/db-table-gate-_qxlmmgk`。
- 公网登录与就绪检查通过，匿名访问 `/api/tables` 返回 `401`。核对了原 WebUI 产物及服务重新创建后的主 Bot 和 QA Webhook，QA 消费连接活跃，Telegram 上游待投递为 0。01:51 复查确认本次启动后的两条自然鉴权更新已经处理，主 Bot 交接检查返回 `0`，容器健康且重启计数为 `0`。当时生产启用 15 条复制与 1 条智能改写规则，原生模式没有启用规则。验证容器和临时部署单元均已退出。

## 5.115 当前版本的媒体续传修复与双租户验收

- `68aa14c` 把续传期限更新限制到刚查出的租户、社区、模块、媒体 ID 和存储对象 ID。定向回归使用同租户不同社区的相同媒体 ID，先模拟存储写入失败，再成功续传。只有当前社区的暂存期限和完成状态发生变化。外租户上传请求返回 `404`，原媒体仍可读取。
- 当前版本通过 19 个顶层用例。数据库会话、租户切换头、转发双端资产、账单导出、私有向量查询及 Guard 主体与申诉输入均有双租户证据。Agent 使用真实存在于夹具的外租户资产和草稿，在 SQLite 与 MySQL 中分别验证入队拒绝、跨租户草稿删除阻止、无审批以及目标草稿完整保留。局部 HTTP 测试使用 LocalFS，另用真实隔离 MinIO 验证租户 Key、匿名读取拒绝和版本清除。
- 全仓 `tenant-sql-lint` 返回 `0`。在 `server` 串行执行验收。全仓分析复用了编译缓存，隔离 MySQL 8.4.13 使用 tmpfs 且关闭 binlog。此前达到批次时限的 `TestMySQLGuardTenantSubjects` 本轮通过，耗时 4.18 秒。日志位于 `/root/sakura-v76-tenant-fix.N4aQxS/` 的 `tenant-sql.log`、`matrix-local.log`、`matrix-mysql.log` 与 `matrix-s3.log`。
- 2026-12-04 02:10（北京时间）在 `server` 原服务部署 `sakura-bot:saas-inplace-next-68aa14ca7c43`。镜像 ID `sha256:40dc987922935dcdeef6a491ce53b2e5f3e682409dddaff98b890022a6e6de40`，运行版本 `91fcd9457a2ed49f889e955075edb35e4ab9f7db5f6913501d47860401005d4a`，数据库仍为 V76。上一个镜像和 Compose 配置的回滚点位于 `/root/Sakura-Bot/backups/media-staging-scope-xkfd4lay`。
- 公网登录页返回 `200`，运行版本匹配镜像，MySQL、Redis 和 Qdrant 均就绪。QA 消费连接活跃，主 Bot 的 Telegram 上游待投递为 0。02:12 复查确认本次启动周期已有自然鉴权回执，交接检查返回 `0`，容器健康且重启计数为 `0`。验收容器和临时部署单元均已退出。

## 5.116 管理权限修复与生产投递清点

- `66e5b55` 将旧 Guard 案件和验证会话按租户过滤，通知按所属案件的租户过滤，查询结果和分页总数使用同一条件。隔离 MySQL 回归使用真实数据库会话，确认默认租户可以读取本租户记录，按外租户 Chat ID 筛选无结果，外租户会话访问三个旧版列表均返回 `403`。
- 平台后台 39 个显式方法与路径完成独立源码审查。未分配到工单的请求者须具备有效平台运维授权，才能在排障工单写入拒绝审计。普通租户的请求返回 `404`，外租户工单的事件数与哈希链头保持原值。云端 UserBot 的 HEAD 请求走与 GET 相同的只读分支，PUT 保持原部署写入和重启能力。三个定向回归及全仓 `tenant-sql-lint` 均通过，日志位于 `/root/sakura-v76-admin-gates.i6ja3j/`。
- 部署前生产投递清点中，主 Bot 和 QA 的 Telegram 上游待投递均为零，原接收队列、检查范围内的托管收件箱、通知、到期定时发布、HTTP Webhook 和启用规则的转发在途项均为空。15 条复制规则中 13 条完成来源核对，2 条来源受内容保护。唯一的 AI 改写规则完成来源核对。本启动周期暂无含目标消息 ID 的新转发发送回执。
- 2026-12-04 02:25（北京时间）更新 `server` 原服务至 `sakura-bot:saas-inplace-next-66e5b55a6cbb`。镜像 ID `sha256:1dab082cdda2a84fdb782e62cd76233c024856eca350a2edbdec9710851c6a0b`，运行版本 `715b776951ebe79c6bd6d710635173ec50b330bc7bc16183d1a19ddc88b4aa21`。上一个镜像与 Compose 配置回滚点为 `/root/Sakura-Bot/backups/admin-gates-_4_hrp3e`。
- 公网登录返回 `200`，运行版本匹配镜像，MySQL、Redis 和 Qdrant 就绪。MySQL 保持 V76，主 Bot 和 QA 保持 Webhook 模式，QA 消费连接活跃，主 Bot 上游为零。02:42 复查确认本次启动后的首条自然鉴权回执，检查返回 `0`。临时验收容器和部署单元均已退出。

## 5.117 Qdrant 初始化修复与三节点验收

- 实际 Qdrant 1.18.1 三节点复现了同一模型集合并发写入时一方的集合详情读取返回 `500`。在全新集群及故障恢复后的集群均能复现，故障点随后在三个节点均可读取。`e338c89` 在集合元数据 `GET` 返回 `500` 或 `503` 时有界重查，刚创建集合的元数据短时 `404` 也可等待可见性。授权、结构校验或持续失败仍正常返回错误。创建、索引写入与数据写入仍各用原有调用路径。 [Qdrant 1.18.1 集合详情汇总](https://github.com/qdrant/qdrant/blob/v1.18.1/lib/collection/src/collection/collection_ops.rs#L348-L366)
- 定向用例验证短暂出错后的单次数据写入、持续 `503`、401/403 和维度不符。修复后的 `TestQdrantPrivateIndex` 在全新节点和故障恢复后分别通过。实际集合配置为每个分片三个副本、两个写入确认。停掉固定写入主节点后，`quorum` 查询保持租户隔离，`strong` 写入返回失败。恢复该节点并停掉独立 Raft 主节点后，重选及更新、删除通过。三个节点恢复后持续抽查 92 秒，六次查询结果一致。 [Qdrant 一致性说明](https://qdrant.tech/documentation/scaling/consistency-guarantees/)
- 两个应用对象通过独立 MySQL 连接和不同 Qdrant 节点运行共享撤销。即使旧向量仍存在，撤销提交后，新查询和旧证据复验均被拒绝，另一来源仍可用。本轮一次测量约 2.28 毫秒，计入撤销和拒绝验证，扣除直接检查旧向量的耗时。两租户分别用独立加密 BYOK 凭据和模拟 HTTPS 嵌入服务生成 2 维及 3 维向量，复用同一真实集群且检索隔离。模拟模型回归同时核对证据内容边界及撤销后的兼容重试。
- 2026-12-04 02:50（北京时间）在 `server` 原服务部署 `sakura-bot:saas-inplace-next-e338c89ad0d8`。镜像 ID `sha256:6bf3fc38a074433c624637f5fcc56a63667127989e9a3070c2948fcd31ab3cc8`，运行版本 `0453ef8ffea155bf8a563c8daed596d890842272b37786a975e876ba05c10468`，数据库为 V76。上一个镜像和 Compose 配置回滚点在 `/root/Sakura-Bot/backups/vector-init-luaoncvy`。生产登录与就绪接口通过。主 Bot 上游为零，QA 消费接续，02:52 按当前启动周期核对到三条自然鉴权更新已经处理，检查返回 `0`。隔离容器、网络、数据卷及临时单元已退出或移除，日志保存在 `/root/sakura-v76-vector-cluster.MxWcfT/` 和 `/root/sakura-v76-vector-init-fix.TsxGs7/`。

## 5.118 真实 S3 媒体隔离与旧版回切边界

- 在 `server` 以生产 `e338c89` 的相同运行时代码执行 `aa2809b` 的验收测试。LocalFS 回归和真实 MySQL 8.4.13、开启版本控制的 MinIO 回归均通过。两个租户使用相同的媒体 ID，HTTP 会话各自读取正确字节，跨租户 GET、PUT 被拒绝。删除 A 的媒体并清理后，直接从对象存储核对 A 的对象已移除且 B 的对象字节一致。同租户内两个社区使用相同媒体 ID 的暂存续传也通过。两个用例分别耗时约 0.89 秒和 3.26 秒，日志位于 `/root/sakura-v76-s3-http.vLeSES/media-http.log`。隔离容器、网络与验收单元已清理。
- 旧版 `8610ce0` 的总结查询和按日期删除使用全表范围，V76 的总结数据已包含租户作用域。回切到兼容当前 schema 的上一 SaaS 镜像可复用当前库，恢复到 `v2.6.4` 须使用升级前的独立旧库。已修正历史交接记录及[原地回切步骤](../deploy/saas-inplace.md#回切到旧版本)。真实旧生产快照和旧应用完整回切仍待验收。
- 本轮只读复核中，生产仍可定位旧转发 `@Seele_Leaks` #40549 到 `@zzz_leak` #3924 的已发送回执。启用的 15 条复制规则和 1 条智能改写规则均无在途项，本次启动暂未查到新增目标回执。主 Bot 和 QA 的 Telegram 上游待投递均为零。

## 5.119 原生转发发送前核对源帖

- 有来源或输出筛选的未审核原生转发，原先可在队列中通过旧内容的筛选，随后按 Telegram 消息 ID 发出已编辑的源帖。`ccbf686` 在原生发送前比较当前 MTProto 源帖与待投递内容的版本及指纹。发现变化时延后整组并等待采集同步，新的来源观察可恢复符合规则的投递。审核规则继续使用审核快照。源帖核对与实际转发是两次 Telegram RPC，期间的变化仍由后续同步处理。
- `TestMySQLHostedUserBotLifecycle` 在隔离 MySQL 和模拟 MTProto 中覆盖相册唯一命中标题被同秒编辑、采集更新后取消及合法整组恰好一次发送。首次回归的模拟目标将其中一张图回读为 `native_opaque`，导致读取目标标题的断言失败。`5c562c8` 将标题断言移到模拟 Telegram 收到发送请求时。最终用例通过，耗时 7.34 秒。全仓 SQL 检查已在相同运行时代码通过，最后仅修正测试夹具。初次及最终日志位于 `/root/sakura-v76-native-fresh.XeHZv7/` 和 `/root/sakura-v76-native-recheck.qoYLaV/`。
- 2026-12-04 03:12（北京时间）原服务部署 `sakura-bot:saas-inplace-next-5c562c8008c3`。镜像 ID `sha256:e89cbdbcb6144f85c84736f4d921b6913071f8a0760671d3c4f7f50e695a985a`，运行版本 `05b85cb373a32f06537b59ae59de76e8d36687a897991bae21f304b7f8396c34`，数据库为 V76。上一镜像及 Compose 配置的回滚点位于 `/root/Sakura-Bot/backups/native-fresh-z0pix8z2`。公网登录和就绪接口通过，主 Bot 上游待投递为零，QA 消费连接正常。03:14 复查时当前周期仍在等待首条自然鉴权回执。临时验收容器及部署单元已清理。

## 5.120 租户注销存储清查与原主 Bot 回执脱敏

- `80a684b` 在新建无归属的忽略回执中移除 Telegram 群与私聊的实际 ID。群回执使用固定标记保留原拒绝类别及去重能力。MySQL 回归覆盖冷静期群更新、旧格式回执重放、绑定请求拒绝及合法私聊中断恢复。部署前只读统计发现 15 条该主 Bot 的历史无归属忽略群回执仍带原编号，后续需按主键有界脱敏。
- 在隔离 MinIO `9e49d5e` 直接发起并写入分片。按租户目录前缀列举返回空，整桶列举可看到当前进程中的上传。重启隔离 MinIO 后整桶列举返回空，但使用完整对象 Key 和原上传 ID 仍可读取分片。`f4eb105` 让租户注销枚举可见的桶级上传，按租户前缀和上传 ID 精确中止，验证另一租户的原分片仍在。对外部程序直接写入、已在重启后失去索引的上传，依赖存储提供方的过期清理或凭完整 Key 和上传 ID 处置。应用自身上传使用单次对象写入。 [固定版本 MinIO 枚举实现](https://github.com/minio/minio/blob/9e49d5e7a648f00e26f2246f4dc28e6b07f8c84a/cmd/erasure-server-pool.go#L1599-L1627)
- 全仓 SQL 检查与六项定向回归通过，覆盖注销、并行租户、Redis 路由、迟到发送、原主 Bot 收件及注销后的收件。直接检查隔离桶的当前对象、版本、删除标记及未完成分片均为零，Qdrant 精确点数和夹具 Redis 键数为零。MySQL 回归核对租户及关联业务数据清除、其他租户和脱敏账务留存。上一轮前置失败和更正后的结果分别位于 `/root/sakura-v76-retirement.fbDqpT/` 与 `/root/sakura-v76-retirement-fix.IjxmLK/`。
- 该版本的财务清理可能删除仍可完成结算的订单及未绑定 checkout，导致已验签的迟到回执失去关联。§5.121 记录后续修复。
- 2026-12-04 03:36（北京时间）原服务部署 `sakura-bot:saas-inplace-next-f4eb10539d29`，镜像 ID `sha256:c6d48799b7c34503995344063dcdab64b0f86b05229a880fee2516e4fa70163e`，运行版本 `ef42849b97a6e37441adc15aa376cb9c46dac346bb51678011b8211c779a142d`，数据库保持 V76。上一镜像和 Compose 回滚点位于 `/root/Sakura-Bot/backups/retirement-redaction-kmjf77mi`。公网登录和依赖检查正常，本次启动已收到自然鉴权回执，未新增带原群 ID 的无归属忽略回执。Telegram 上游待投递为 0，QA 消费连接正常，临时验收容器与部署单元已退出。

## 5.121 V77 注销前付款收尾与部署

- 冷静期结束后、进入删除前，后台用已绑定订单查询 Stripe 或 Paddle，核对订单身份、币种和金额。可确认已收款的订单沿已有幂等路径入账，可确认未付款且已终止的订单记录收尾时间。未结清的订单和未绑定的结账请求继续保持财务复核状态。Stars 在租户锁下只关闭从未获付款许可、无退款或复核证据的待付订单。Paddle 与 Stars 开单发布链接以及付款回执均有租户状态校验。 [Stripe Checkout 状态](https://docs.stripe.com/api/checkout/sessions/object) · [Paddle 交易状态](https://developer.paddle.com/api-reference/transactions/update-transaction/) · [Telegram Stars 支付](https://core.telegram.org/bots/payments-stars)
- 平台付款复核列出仍未关闭的订单和申请。平台所有者须勾选已在渠道核对并填写依据，确认后把带盐依据摘要写入脱敏财务留存。外部查询与取消在 SQL 事务外完成，注销阶段转换重新核验任务租约、租户状态及付款门槛。旧版已进入 SQL 删除阶段的任务同样受门槛保护。
- 在 `server` 验证模拟 Stripe 和 Paddle 状态、开单冻结与付款回执、已付幂等、Stars 历史恢复、租户注销租约及复核权限。九项定向后端用例和全仓 SQL 检查通过。首次 Web 校验发现付款复核文案遗漏源词典，`d39e997` 同步四语源文件后，路由与词典校验、Vue 类型检查及 WebUI 生产构建通过。隔离库用上一 V76 镜像初始化，候选仅应用 V77 的四个新增列，上一镜像的迁移程序再次执行时保留 V77 和这四列。日志位于 `/root/sakura-v77-payment-retirement.fL3OHi/` 与 `/root/sakura-v77-payment-release.iOVkFT/`。
- 2026-12-04 04:12（北京时间）在原 `server` 服务部署 `sakura-bot:saas-inplace-next-d39e997e6fd8`。镜像 ID `sha256:8e496597b0f55e84f4b19a342a8132b4b1924bd02e3a67c38576daf7ef6d4ca4`，运行版本 `3930175b9dc02f357090ff255eb78919b62e77dc1ce638521bd51fcb661e75e9`，生产 schema 为 V77。上一镜像和 Compose 回滚点在 `/root/Sakura-Bot/backups/payment-retirement-v77-q0u0jqs1`。公网登录、WebUI 入口脚本和依赖就绪检查通过，匿名进入付款复核返回 `401`。QA 消费活跃，主 Bot 上游待投递为零，Telegram 自启动后未报告投递错误，当前周期等待自然鉴权回执。上线时没有待执行的注销作业。验收使用模拟付款和隔离数据库，真实商户交易仍待授权验收。临时验收容器及部署单元已退出。

## 5.122 V77 自部署及真实镜像回切演练

- 在 `server` 从已部署 `d39e997` 的精确源码编译 `TestMySQLAllInOneLocalConsole`，测试进程使用同一发布镜像的 WebUI。隔离 MySQL 加模拟 Telegram，在 512 MiB、关闭交换空间的容器内验证纯 HTTP 本地密码登录和内置助手启停。用例耗时 6.03 秒，容器内存峰值 220,315,648 字节，约 210.1 MiB，OOM 次数为零。
- 使用两个原始发布镜像的真实 `sakura-main --control-plane` 进程，依次启动 V76 `f4eb105`、V77 `d39e997`、V76 `f4eb105` 与 V77 `d39e997`。四次启动均连接同一隔离 MySQL 和配置卷，每次重新执行本地密码登录并核对同一个平台所有者与租户。两个版本各自通过 HTTP 创建一条合成邀请，回切与再升级均能读回两条邀请。首次升级将 schema 从 76 迁到 77。回切后保留 V77 schema、四个新列和合成付款收尾字段的非零值。演练的控制台进程配置为外部 Worker 模式，隔离环境只启动了控制台、MySQL 及 Qdrant。
- All-in-One 日志、四次启动摘要和版本读回证据位于 `/root/sakura-v77-runtime-roundtrip.qzWggv/`。合成数据卷、容器和验收单元已回收，实测使用隔离合成数据。生产本轮复核健康，实际历史生产备份和线上回切仍按 §5.121 与升级指引处理。

## 5.123 平台管理入口矩阵与命令中心门禁

- 在 `server` 的一份完整 MySQL 迁移夹具中，新建普通租户所有者和默认租户管理员的真实会话。`TestMySQLTenantOwnerDeniedPlatformAdminMatrix` 覆盖 39 个显式 `/api/v1/admin` 方法、云端 UserBot 的隐式 HEAD、6 个旧裸库方法及 9 项命令中心对照。回归核对请求匹配实际路由及 CSRF，验证真实 Break-Glass 工单的审计链保持原值。该用例、托管模式已有系统接口回归及全仓 SQL 检查均通过。
- `fc0ce75` 将旧 `/api/commands` 和子路径纳入平台运维门禁。SaaS 命令执行端与现有托管系统限制对齐，重启、关闭、更新及清库操作均返回 `403`。隔离回归验证平台所有者能够读取名录，默认租户普通管理员也不能执行运维指令，四项受限操作均未触发模拟进程回调。日志位于 `/root/sakura-v77-admin-matrix.S4JyqH/`。
- 2026-12-04 04:34（北京时间）在 `server` 原服务部署 `sakura-bot:saas-inplace-next-fc0ce7516da8`。镜像 ID `sha256:186004ff9be4a028428710ca07749316b91c9654c76dee2eefa4ff7f30e998e9`，运行版本 `9a73d8d3d0dfbbe39bf13ec805f56842a1a34c0c018e0298e615cbb32f53302c`，数据库仍为 V77。上一镜像和 Compose 回滚点位于 `/root/Sakura-Bot/backups/admin-command-fence-yq011hwv`。公网登录和就绪检查正常，匿名读取命令名录返回 `401`。主 Bot 上游待投递为零，QA 消费正常，首轮核对等待本次启动后的自然回执。临时验收容器及部署单元均已回收。

## 5.124 原 UserBot 大附件与普通投递并发

- `6784869` 保留原 UserBot 的两条通用投递 worker，并在大附件中转可用时增加一条普通投递 worker。普通 worker 在现有队列中查找各目标可领取的队首，在原目标锁内检查完整待发批次。需要大附件中转时跳过该目标，同目标后续任务继续等待。原目标租约、源更新顺序、相册规则、共享限流与未确认发送收尾继续生效。
- 隔离 MySQL 验证两条大附件投递已领取时，另一个独立目标的短消息仍可领取，含后置大视频的相册和同目标后续消息保持顺序。来源筛选优先于大件传输、相册字幕和旧阻止记录重试的既有用例通过。混合负载用同一套 MySQL、Redis 和模拟 Telegram 运行 `main-native` 与鉴权 `main-webhook` 两种入口。繁忙租户的转发与群管仍在途时，另一租户的 P0 删除及 P1 申诉先完成落库。错误 Secret 的 Webhook 不写回执。全仓 SQL 检查通过。
- 首次夹具启动漏设 Redis 容器变量并留下一个隔离 MySQL 容器。已按同一验收实例标签回收该容器，修正脚本后复用原测试二进制完成验收。日志位于 `/root/sakura-v77-forward-capacity.MI6TY5/`，验收完成后临时容器和单元均已退出。
- 2026-12-04 04:49（北京时间）在 `server` 原服务部署 `sakura-bot:saas-inplace-next-6784869233ad`。镜像 ID `sha256:e40014147ac162eb18bec8ff8379be99f6a37d8d8ef527e34581e26a2d46428c`，运行版本 `c5233a9366ba28a5f9811d3f6ddf14d3bb0eec310ec73d5ebddad85ef5e64439`，数据库仍为 V77。前一镜像及 Compose 回滚点位于 `/root/Sakura-Bot/backups/forward-capacity-5tgkb8jv`。公网登录及依赖就绪，容器健康且重启计数为 0。主 Bot 已处理本次启动后的三条鉴权更新，主 Bot 和 QA 上游待投递均为零。复查时无转发在途项，旧 #40549 到 #3924 的目标回执仍在，本次启动尚无新目标消息回执。

## 5.125 公网分桶验收与代理协议校验

- 两个不同公网出口各发出一条 `GET /api/public/wiki/visibility`，两条请求均返回 `200`。通过 `X-Request-ID` 匹配生产应用日志，两个 `client` 分别与各自 Cloudflare `/cdn-cgi/trace` 地址一致。只读检查对应的两条 Redis `wiki_public` 键，两桶各在观测时间窗新增 1 个事件，TTL 仍有效。验收过程使用普通只读请求。登录使用同一个客户端地址解析和独立 `auth` 限流组，其阈值和跨副本累计在隔离回归验证。 [Cloudflare 诊断入口](https://developers.cloudflare.com/fundamentals/reference/cdn-cgi-endpoint/)
- `57d85e0` 限定 SaaS 的 `X-Forwarded-Proto` 来自已信任的直接反代且只有一个有效值。自部署原有私网反代兼容保留。Cookie 写请求的同源回退同时核对协议、主机和有效端口，显式允许来源继续使用当前配置。真实 Redis 的代理 IP 限流、CORS、Cookie/CSRF 及协议边界七项回归均通过，日志位于 `/root/sakura-v77-proxy-origin.6ug0XN/proxy-origin.log`。
- 2026-12-04 05:04（北京时间）在 `server` 原服务部署 `sakura-bot:saas-inplace-next-57d85e0317b9`。镜像 ID `sha256:c8c1f1735e3f992c69dcb439b5da647fbdb9fa64f0f852e51e22da56f50ff5a3`，运行版本 `f0202e3768367078ef1d109ebda301987f824a195474736b22edd49fd2cfe77d`，数据库保持 V77。上一镜像和 Compose 回滚点位于 `/root/Sakura-Bot/backups/proxy-origin-6_hyao_h`。公网会话接口回报 `https=true`、`deploy_mode=saas`，登录和就绪均通过。主 Bot 与 QA 上游待投递为零，Telegram 未报告本次启动后的新投递错误，首条自然鉴权回执仍待观察。转发无在途项，历史 #40549 到 #3924 已发送记录仍可查，当前周期暂无新目标频道回执。临时容器与部署单元已回收。

## 5.126 托管助手长回复与 V78 上线

- `3e69594` 将超过 `MEDIUMTEXT` 容量的回复分段入库。回复和分片在同一事务内保存，工作器续领时只读取当前段，完成和过期清理沿用父记录并级联删除分片。普通回复和历史行沿用原格式。WebUI 和托管 Telegram 助手展示模型返回的长度限制或内容过滤原因，保留已生成正文。四语种词典同步更新。
- RFC §17.5 定向验收使用独立 MySQL 和模拟模型、Telegram。两个独立连接池对单个低余额账户并发发起 200 次请求，只放行 2 次，剩余 198 次拒绝。断开请求、用量兜底、BYOK 零平台费、单次结算和账务恢复检查通过。HTTP 回归验证长提示完整送到模拟上游，三段 SSE 完整进入回答并保留 `finish_reason`。托管助手 Webhook、共享 QA Webhook 和超出单列容量的分片存储、游标恢复及级联清理均通过。全仓租户 SQL 门禁、WebUI 词典与路由测试及构建通过。日志位于 `/root/sakura-v78-assistant-reply.uXv8Da/`。
- 隔离库用上一生产镜像初始化至 V77，再以候选镜像升级至 V78。父表定义一致，新表外键支持级联，上一镜像执行迁移命令后仍能读取 V78。上一版工作器无法消费分段回复。计划回切前应核对仍待投递或可重试的分段回复，并保留这些记录供新版在原 TTL 内续发。模型账务提交到首次保存回复之间仍有崩溃窗口。真实商户交易和实际 Telegram 长回复仍待授权验收。
- 2026-12-04 05:30（北京时间）在 `server` 原服务部署 `sakura-bot:saas-inplace-next-3e6959463460`。镜像 ID `sha256:0e1e83e70fda21e8a5bae780660c90d4a57ee25992c70eb66a3d5d4eabbfc27e`，运行版本 `889c6099cd77ee5996aab28b3e8d7933c92202d7ced3ce503491a86df41f85e8`，生产 schema 为 V78。回滚点位于 `/root/Sakura-Bot/backups/assistant-reply-v78-tgyics_l`。公开登录和入口脚本返回 200，MySQL、Redis、Qdrant 就绪，容器重启计数为零。QA Webhook 消费活跃，主 Bot 上游待投递为零，本次启动后尚未观察到自然回执。临时容器和三个作业单元均已回收。
- 同次生产只读核对确认 `data/.env` 和运行容器的旧 LLM、Embedding、Reranker、DeepSeek、平台模型及 Wiki 审校配置键中，没有非空值。默认租户配置记录的版本为 `ai=2`、`deployment_environment_v1=2`、`runtime_config_v1=14`、`merchant_environment_v1=1`。核对范围为环境键和配置版本。

## 5.127 托管助手结算和回复恢复

- `986a127` 将模型用量的 `ready` 状态、完整回复和来源修订引用写入同一事务。回复继续按当前 Webhook 租约写入，沿用 `completion:tg-assistant-…` 幂等键。结算恢复后工作器依据现有游标续发，逐段复验群组授权和来源。原有 HTTP 完成接口、Wiki 构建的请求键和上游重试策略保留。过期助手回复按批清理。
- RFC §17.5 的 11 项定向回归及全仓租户 SQL 门禁通过。隔离 MySQL 用触发器在保存用量和回复后拒绝入账。换连接池和工作器后，账务等待期间发送量为零。去除故障并执行两次恢复，只落一笔账，回复完整续发且不重复调用模型。第二次请求在账务完成前撤销来源授权，结算后拒绝发送并清理回复。专用 Webhook、共享 QA Webhook、轮询和旧行读取均有回归。验证日志位于 `/root/sakura-v79-assistant-settlement.I1lG9N/`。
- 隔离库从 V78 至 V79 只新增可空的回复账务关联列。上一镜像可读取已升级的库，旧回复内容和分片表定义均保持一致。V78 会拒绝发送 V79 保存的计费回复，重试耗尽会记为失败。计划回切前先排空相关回复。紧急回切后保留受影响的更新编号，回升至 V79 后可由平台所有者在原任务创建 24 小时内从 Telegram 投递队列重试。模型结果尚未提交到检查点时发生崩溃，依然可能没有可恢复的正文，并按账务规则进入核对。真实商户交易和真实 Telegram 长回复仍待授权验收。
- 2026-12-04 05:45（北京时间）在 `server` 原服务部署 `sakura-bot:saas-inplace-next-986a12790f1f`。镜像 ID `sha256:d39eb50eaeeb08fba06b1a09665bc2085e31855f67112a7348c8184a870ff2c8`，运行版本 `ed93383fee3bf8154950c7f9df62f8ae865050cd971d177ea6ff921bffc36f44`，生产 schema 为 V79。回滚点位于 `/root/Sakura-Bot/backups/assistant-settlement-v79-vs70jr6l`。公网登录和入口脚本返回 200，MySQL、Redis、Qdrant 正常，容器重启计数为零。QA Webhook 工作器活跃，主 Bot 上游待投递为零，本次启动后的自然回执待观察。临时验证容器与作业单元均已回收。

## 5.128 Webhook 等锁修复与 V79 双租户验收

- `d2347a9` 修复主 Bot Webhook 的数据库连接争用。同群已有删帖请求持锁时，原始回执接收和托管群管的同步处理都会立即返回可重试的 503。Telegram 重新投递后依照既有绑定、权限检查和收件去重继续处理。
- RFC §17.4 使用隔离 MySQL、Redis 和模拟 Telegram。独立和混合两条 Webhook 路径各收到三条同群并发更新，整批约 3.19 和 3.94 毫秒内返回 503，未留下成功收件记录。释放删帖锁后重投两次，只留下一个收件及对应案件。在繁忙租户的一个转发和四个群管操作同时等待时，另一租户的 P0 群管和 P1 申诉分别在两个入口测试中用约 44 和 57 毫秒完成落库。独立限流用例持续 12 秒，P0/P1 24 次都获准，配额申请 P95 为 1.37 毫秒。慢注销、租户租约竞争和托管群已销号成员清理各有独立回归。Telegram 对共享 Bot 触发全局冷却时仍遵循平台退避。
- RFC §17.1 在同一候选版验证了真实 MySQL HTTP 会话下的账单、带有效外租户资产的 Agent 入参、归档详情与消息分页、Guard 案件与申诉，以及只吊销注销租户的会话。版本化 MinIO 按实际对象 Key 核对媒体隔离和回收。平台后台权限矩阵同步通过，覆盖 §17.10 的后台和裸库门禁。共 16 项定向回归及全仓租户 SQL 门禁通过，日志位于 `/root/sakura-v79-webhook-isolation.7r1PTe/`。真实 Telegram 混合流量、独立审计、旧生产快照和外部商户验收仍待补齐。
- 2026-12-04 06:03（北京时间）在 `server` 原服务部署 `sakura-bot:saas-inplace-next-d2347a987b2d`。镜像 ID `sha256:dfaf1426f530b5d41d9a54e17ef1323165d604ce5702d849408b65a9559b9f0c`，运行版本 `fc54206cae5faf458e557f5c85139219ffb4c38029e478095fba29cc1fa0096b`，数据库版本 V79。回滚点位于 `/root/Sakura-Bot/backups/webhook-isolation-v79-dsizou7s`。公网登录和入口脚本返回 200，MySQL、Redis、Qdrant 就绪，容器重启 0 次。QA 消费活跃，主 Bot 上游待投递为零，本次启动周期尚无自然回执。临时验证容器与作业单元已回收。

## 5.129 同目标转发保序与共享消息保护

- `eadf434` 让原生、复制和普通附件工作器按同一目标中当前可领任务的到期时间和 ID 选择队首，并在目标锁内再次核验。不同目标可同时投递。已到期的同目标队首遇到原 UserBot 断线时等待其恢复。隔离 MySQL 用例覆盖两个投递方式的先后顺序，验证后继工作器先进入时仍按目标顺序写入回执。重复摄取、乱序编辑、撤回、相册完整性、目标侧核对及 UserBot 原生发送回归通过。
- `6461572` 让 Rich 自定义表情的可读文本参与关键词匹配。测试发送回执保留原生表情文档、标题、链接和剧透。旧行中的文本摘要即使缺少表情，回读相同 Rich 文档也能识别为同一条目标消息。
- `d40afb6` 要求共享消息具备当前修订的 Telegram 非保护证明。保护状态未知的历史消息保留在私有归档。源帖变为受保护后，即使正文和旧向量还在，也会从共享嵌入、搜索、引用和证据复验中排除。重新取得证明后通过现有索引游标更新。隔离回归覆盖保护撤销、旧向量清理、生成嵌入期间撤销及恢复。HTTP 回归核对模型输入边界及授权撤销后拒绝兼容重试。上线前只读核对到生效共享授权和引用均为零。
- RFC §17.8 当前候选通过 Qdrant 1.18.1 三节点验证。实际集合为三个副本和两个写入确认。固定写入节点停止后，quorum 读取保持租户隔离，强一致写入按预期失败。恢复该节点并停止另一 Raft 主节点后，重选和写入恢复。节点恢复后 31 秒内三次跨节点读回通过。另用独立 MySQL 连接及不同 Qdrant 节点验证整项共享授权的撤销和另一来源的可用性。2 维和 3 维 BYOK 向量在同集群隔离。全仓租户 SQL 检查通过，日志位于 `/root/sakura-v79-forward-shared.Oqc1dd/`。真实 Telegram 新目标回执和更长时段的集群运行仍待观察。
- 2026-12-04 06:22（北京时间）在 `server` 原服务部署 `sakura-bot:saas-inplace-next-d40afb6c3f63`。运行版本为 `ddb965fd0f2b3f4868b3ab3f7a3ffec4d4f425125775b91be81a8d2d292e984d`，镜像 ID 为 `sha256:2e61a8950a98b861f221977814088b8b76d7d92c27b45ef37972a77953ae3dc6`，数据库版本 V79。回滚点位于 `/root/Sakura-Bot/backups/forward-shared-v79-xycqxm4v`。公网登录及入口脚本返回 200，依赖就绪、容器重启 0 次。主 Bot 上游和应用转发在途均为零，QA Webhook 消费活跃。临时容器、数据卷、网络和作业单元均已回收。

## 5.130 UserBot 续跑、多副本会话与登出

- `5aed06c` 和 `2c95f03` 在 Telegram 明确拒绝缓存的频道引用时重新解析同一频道。公开来源要求用户名仍指向原频道 ID，私有回填使用已加入的精准邀请或同一账号的现有会话列表。权限、频道归属和保护状态重新核对。模拟 RPC 验证了公开别名换绑、保护状态、失效邀请和读页期间哈希再次变化。成功后把最终验证的 peer 写入该页回执并继续使用原分页游标。
- `cbaef9e` 将 UserBot 2FA 证明的会话复验放进保存证明的事务。单端登出可凭访问或刷新 Cookie 撤销该会话。数据库拒绝撤销时单端和全端均返回 503，WebUI 保留会话并提示重试。两个独立 HTTPS 控制面实例及连接池共享隔离 MySQL，实际从 1 号实例发起登录，换 2 号读取扫码提示、换回读取 2FA，再回 2 号完成。旧 Cookie 在另一实例被拒绝。持有账号行锁时已进入的证明请求，也在登出提交后被拒绝并未写入。只带刷新 Cookie 登出后无法重续，另一设备会话仍可续期。
- RFC §17.6 的独立进程夹具使用真实 MySQL 租约及模拟 Telegram。首个进程保存已核验会话后崩溃，备用进程在 45.028 秒后从已保存会话、加密 peer 和原分页游标继续。旧租约无法再写入检查点。Edge Relay 使用隔离 MySQL、TLS 和模拟 Telegram 验证既有设备流程。首次运行的私有回填断言漏计了读页后的权限复验。后续只改读取后保留新 peer 的赋值及对应夹具，重新通过该路径和 Edge 单测，同时复用已通过的双实例、生命周期与崩溃接管结果。全仓 SQL 检查、11 项 WebUI 测试及 WebUI 构建通过。日志位于 `/root/sakura-v79-userbot-auth.My4sf4/` 和 `/root/sakura-v79-userbot-auth.mvJtlk/`。真实 Telegram 多控制面扫码和真实 Edge 设备续跑仍待验收。
- 双实例夹具在登记 UserBot 授权时记录了缺少旧 `system_audit_logs` 表的警告。其直接构造 WebAPI，跳过了控制面的建表步骤。认证、扫码和会话撤销断言通过。正式启动及原生产库均包含旧表，后续操作审计与空库验证见 §5.131。
- 2026-12-04 06:49（北京时间）在 `server` 原服务部署 `sakura-bot:saas-inplace-next-2c95f0329f6b`。运行版本 `ee486013bb22c3fab5d7e5e09d3dfb52ac08273f4641106433eb7c03ea37a23b`，镜像 ID `sha256:cc757c02bfb6210e94a8a9a6a14a415917814dd3de5b624622350f942c0e7b18`，数据库版本 V79。回滚点位于 `/root/Sakura-Bot/backups/userbot-auth-v79-rsewvyto`。公网登录和入口脚本返回 200，依赖就绪，容器重启计数为零。主 Bot 上游待投递为零，QA Webhook 消费活跃。本次部署后的自然主 Bot 回执仍待观察。临时容器和作业单元已回收。

## 5.131 V80 平台及租户操作审计

- `d594829` 新增按平台和租户范围隔离的 `audit_events`。SaaS WebAPI 操作和登录、续期、登出等会话事件写入结构化记录。租户记录使用可信会话的租户范围。平台事件独立于操作者当前工作区。面向 API 的 ID 为 UUIDv7，记录只包含动作、操作者、可验证的资源 ID、结果和时间。租户事件已接入导出白名单和注销清理目录。
- 原地 SaaS 系统状态仍可用于工作台探活，旧审计摘要仅平台所有者可读。旧审计清理接口在 SaaS 返回 `403`，历史由原运维入口读取。`0247a73` 在已有团队和平台运维页加入按需加载的审计面板。租户面板发出预期租户标识，API 拒绝已切换租户的旧标签请求。四语种词典已同步。
- `b76aebe` 让新装控制面在旧 `summaries` 缺失时继续统计归档、投递和拦截，旧实例的历史总结继续计入。两个真实监听从隔离空 MySQL 启动，普通租户运行分析返回 200，平台审计返回 403。平台所有者跨实例登录、创建邀请码、查看对应审计均通过。WebAPI 隔离回归验证两租户各自只看到自己的事件、默认租户管理员从状态页看不到旧审计正文，以及拒绝旧清理后记录仍在。六项后端定向回归、全仓租户 SQL 检查、四语种与路由验证及 WebUI 构建通过。日志位于 `/root/sakura-v80-operation-audit.EhteIm/`。
- 隔离 MySQL 用实际上一镜像迁移至 V79，以 V80 候选增量升级。原历史行保持一致，平台事件带租户归属的无效记录被 MySQL 约束拒绝。上一镜像运行迁移命令后仍能读取 V80，旧记录和新事件均保留。部分领域事务仍使用各自的旧审计记录，通用 WebAPI 审计仍在业务提交后写入。完整的原子审计和独立审计验收仍待完成。
- 2026-12-04 07:13（北京时间）在 `server` 原生产服务部署 `sakura-bot:saas-inplace-next-0247a739ca79`，数据库版本 V80。镜像 ID `sha256:8363a017ec5468889df248e2734087a7f348f0780f552f64f48df1201a164148`，运行版本 `d3e617362d0182ce46b182430d1ed3e6af2a44fde9660c19e95626cb30b27555`。上一镜像及 Compose 回滚点位于 `/root/Sakura-Bot/backups/operation-audit-v80-2ayvddqe`。公网登录及入口脚本返回 200，匿名访问两个新审计接口返回 401，MySQL、Redis、Qdrant 就绪，容器重启 0 次。主 Bot 上游待投递为零，QA Webhook 消费活跃，临时容器与作业单元均已回收。

## 5.132 关键会话、注册及频道操作的同事务审计

- `6e6b405` 将 SaaS 会话签发、续期、单端和全端撤销的审计放入认证事务。签发按核验后的会话主体归属，撤销按实际受影响的租户或平台去重，一次平台所有者全端撤销记录一条平台事件。仅持刷新 Cookie 的撤销也按数据库中实际会话归属记录。已撤销或不存在的会话幂等处理。用于定位签发记录的目标为会话 UUID。邀请码创建、撤销和公开注册策略修改使用各自固定动作，在同一事务写入平台记录。
- `fc8e3ab` 将历史频道映射确认和聊天接管请求写入集中审计，与业务、通知及既有领域流水同事务。跨租户接管的原持有方只收到系统事件和请求 ID。同租户跨社区接管记录一次。
- 隔离 MySQL 用两个 HTTPS 控制面和数据库触发器验证审计失败。登录、注册、续期和两种登出返回 503，没有签发新 Cookie 或改变旧会话。注册账号和邀请码次数也回滚。平台策略、邀请码、频道映射和聊天接管各有失败及成功对照。八项后端定向回归和全仓租户 SQL 门禁通过。补充了三个 SQLite 测试夹具的审计表，邀请注册、OIDC、共享知识和 Cookie 回归四项通过。通过归档差异核对确认 `9653221` 只改测试夹具，沿用运行时代码 `fc8e3ab` 的镜像。日志位于 `/root/sakura-v80-audit-tx.MgkGFk/`。其他 WebAPI 的通用审计仍在业务之后写入，独立审计仍待验收。
- 2026-12-04 07:30（北京时间）在 `server` 原生产服务部署 `sakura-bot:saas-inplace-next-fc8e3ab2611b`，数据库版本 V80。镜像 ID `sha256:10d6d3816b7e1ddc3fb4ce2d7fb8a14e133b097a02f65658ab4339caaa04e6e1`，运行版本 `606e147725eaeb61450429a0a2b21e977bbfb74a20ccf08b4e401b7f14d5aa33`。回滚点位于 `/root/Sakura-Bot/backups/audit-tx-v80-8jlc7kyt`。公网登录及入口脚本返回 200，MySQL、Redis、Qdrant 就绪，容器重启 0 次。主 Bot 上游待投递为零，QA Webhook 消费活跃，临时容器与作业单元均已回收。

## 5.133 导出撤权、注销残留与晚到付款

- `0c5c14e` 在导出分片读写前分别复核租户所有者、当前网页会话、租户状态、票据和导出版本。权限撤销、会话吊销、票据替换或开始删除时，已打开的下载停止发送后续内容。完整导出包含原 Wiki 修订的结构文档、订阅账期、退款及争议变动明细。新审计按租户范围导出，无法可靠判定归属的旧审计流水排除。旧转发配置按白名单提供两个布尔设置。
- `b04965e` 将独立租户审计与注销的状态边界排序。通用审计写入前锁定租户行，在同一事务内确认仍处于活跃或冷静期。真实 MySQL 并发回归验证注销切换后及租户删除后均拒绝晚到写入。完整擦除夹具核对租户的审计、网页会话、助手回复和分片均清除，并保留另一租户的对照记录及平台审计。
- `f464de6`、`8372e0a` 将已结清绑定订单的晚到有效付款按原单去重，在同一租户注销任务下脱敏留存。合成 Stripe 签名回调验证失败单和套餐单的晚到付款、错误金额及重复通知。晚到事件不入钱包或套餐。留存可由授权财务查询；复核界面以及租户已擦除、原单关联已不存在时的统一回调处理仍待实现。
- RFC §15.2 与 §17.9 的九项定向回归、全仓租户 SQL 检查通过。隔离 MySQL 核对逻辑数据，版本化 S3 核对旧版本、删除标记和未完成分片上传的清理，Qdrant 核对原租户查询归零和另一租户数据，Redis 核对缓存撤销及恢复。测试使用合成租户和付款数据。完整历史 2.6.4 库、配置和隐藏 JSON 仍缺授权的原始快照。首次付款回归因留存 SQL 缺少租户条件被拒绝。补上注销任务范围后通过，独立审计擦除回归的代码差异已核对。日志位于 `/root/sakura-v80-lifecycle.bxeOoM/` 和 `/root/sakura-v80-lifecycle.6FaXuS/`。
- 2026-12-04 07:56（北京时间）在 `server` 原生产服务部署 `sakura-bot:saas-inplace-next-8372e0a931fd`，数据库版本 V80。镜像 ID `sha256:916536433bbd87ceb0c4d0326a76985de76a5cd14071435dc92030bc238f3e17`，运行版本 `5368d53209b32950c0a9f39152c117b5afdb0071ac019f58f7a96ca753498598`。回滚点位于 `/root/Sakura-Bot/backups/lifecycle-v80-n7bmxrax`。公网登录及入口脚本返回 200，匿名生命周期请求返回 401，MySQL、Redis、Qdrant 就绪，容器重启 0 次。生产无在途导出及注销作业，主 Bot 上游待投递为零。临时容器、数据卷、网络与作业单元均已回收。

## 5.134 V81 注销后渠道回执与匿名对账凭证

- `7990111` 在注销删除支付表之前归档已绑定渠道交易的 HMAC 摘要。摘要区分渠道、标识种类及 Stars 的 Bot。归档只关联匿名凭证和订单摘要，并保存币种、原金额、付款状态和留存期限。密钥环同时尝试仍保留的历史密钥。旧财政记录及新引用沿用现有财务留存期限。
- Stripe、Paddle、Stars 优先处理实际本地订单。已验证的正常关联缺失时，可按确切摘要保留晚到付款、退款、拒付和渠道支持的拒付撤销证据。未知、跨 Bot、金额不符或指向多个退役订单的证据不能用于匹配。已入账付款收到旧回放只确认接收，重复晚到事件去重。已匹配的证据独立留存，禁止重建原租户、订单和钱包。可信回执带来的新支付意图或扣款 ID 也能归入同一匿名凭证，供后续精确核对。
- `272aea7` 在已有平台财务对账页加入「注销后凭证」，按所选 UTC 日期显示最近 50 条有效证据。凭证显示渠道、类型、金额币种、接收时间和匿名编号。余额、实际收退款汇总和 CSV 使用原有账务来源。九项后端定向回归、全仓租户 SQL 检查、四语种与 WebUI 构建通过。Stripe、Paddle、Stars 使用合成签名和模拟渠道。实际隔离 MySQL 跑完整租户擦除，验证密钥轮换、重复事件、期限检查和另一租户的订单保留。V81 起建档的订单可精确回查，先前已物理擦除的订单缺对应摘要。真实商户交易仍待授权验收。日志位于 `/root/sakura-v81-retired-payments.dD2tmk/`。
- 隔离演练从实际上一个镜像迁移至 V80，再由候选升级至 V81。旧财务留存保持一致，上一镜像的迁移命令可读取 V81，并保留新匿名引用。回调匹配由 V81 应用提供。
- 2026-12-04 08:22（北京时间）在 `server` 原生产服务部署 `sakura-bot:saas-inplace-next-272aea729b38`，数据库版本 V81。镜像 ID `sha256:43c01437c3148aac493372e39424e7f309d9a7c551facc303730ed554755afc1`，运行版本 `cd6faf8cb6e70fe26d3e1ca836f5a133ea575cb72dbcf2848d6021a5b8a5a8e4`，回滚点位于 `/root/Sakura-Bot/backups/retired-payments-v81-t88hs1sl`。公网登录与入口脚本返回 200，匿名财务对账返回 401。MySQL、Redis、Qdrant 就绪，容器重启 0 次。生产退役付款引用为零，主 Bot 上游待投递为零。临时容器和作业单元均已回收。

## 5.135 工作流跨会话并行与 Agent 过期阻断

- `94dfc20` 将每个 MySQL 工作进程的工作流执行循环从一个增加到两个。独立调度循环负责 Cron。出箱仍以数据库分区行锁保护队首，动作、步骤和队首推进在同一事务提交。真实 MySQL 回归先锁住频道 A 的标签写入，确认同一工作进程在锁释放前完成频道 B。A 的两个任务保留原顺序，三个动作各提交一次。
- 手动和外部触发的工作流使用现有事件记录恢复发起人，再校验发起人、作者及适用的批准权限。运行中撤权会阻止下一步。MySQL 执行事务按每条查询读取最新已提交数据。既有外部事件保留发起人和去重摘要。单独撤销 API Key 会阻止新请求，已经入队的任务仍按发起人当前权限判断。
- Agent 在审批落库、调用模型、记录模型回复及应用工具时复验截止时间。SQL 工具写入跨过截止时间时回滚到同一租户事务中的保存点，然后记录超时。在隔离 MySQL 和 SQLite 验证超时后原草稿仍在。工作流、Agent 共九项定向测试和全仓租户 SQL 门禁通过。日志位于 `/root/sakura-v81-workflow-runtime.lkTBMk/`。
- 2026-12-04 08:47（北京时间）在 `server` 核实原生产服务运行 `sakura-bot:saas-inplace-next-94dfc2013aa3`，镜像 ID `sha256:1b1b79423f8a7f2a6711e611115e71aece3913ff2f9ca7c1f5b75427dcc03ddb`，运行版本 `d4f4a8a13fbb2d9eac9272cfa8ae15fb391273b062e020b92d8a01937fd2a31d`，数据库 V81。原 WebUI 登录和入口脚本返回 200，三项存储依赖就绪，容器重启 0 次。主 Bot Webhook 上游待投递为零，QA Worker 活跃。回滚点位于 `/root/Sakura-Bot/backups/workflow-runtime-v81-4scept_9`，验证用容器和作业已退出。

## 5.136 外部工作流密钥撤销与分区领取

- `a68e528` 在外部工作流入队及每一步执行前复核密钥 ID、代际指纹、租户、社区、发起人、有效期和 `workflows.run` 权限。密钥共享锁保持至 SQL 动作提交。密钥轮换、撤销或到期会在复验时取消待执行步骤。待审批的外部队首每 30 秒复验一次。相同发起人以同一密钥 ID 重试同一幂等键仍返回原记录。
- 首轮隔离测试中，一个频道的标签写入被锁后，另一个频道未能执行。`e807814` 将领取改为先按到期时间查找候选，再用完整主键逐行尝试锁住一个分区。取锁时复核队首序号和到期时间。修复后在隔离 MySQL 确认其他分区继续执行、同分区保序和动作去重。
- V82 新增两个可空列，仅唤醒原本停在审批状态、缺少密钥版本的外部队首，交给执行器取消。隔离库从实际 V81 镜像迁移，核对外部审批队首已唤醒、手动审批仍停留、历史与去重键保持一致。重复迁移和旧镜像读取 V82 成功。回切旧执行器前须停止接收和处理外部触发，先处置已入队的外部任务，因为旧执行器缺少密钥复验。
- 六项定向回归及租户 SQL 门禁通过，覆盖实际 HTTP 路由、轮换后旧请求与新请求、工作流归档和分区并行。服务器日志位于 `/root/sakura-v82-workflow-key.nHgsgC/`。
- 2026-12-04 09:09（北京时间）核实原生产服务在 `server` 运行 `sakura-bot:saas-inplace-next-e80781495cd5`，镜像 ID `sha256:480d3a7b6c68f63be02d63cfc7e3082507a69f6135b6d65e9c7010040c1f9457`，运行版本 `50ee91f933083c2c63694012b8c73c2fea62782939071854e0fe8e495c5b741c`，数据库 V82。升级前外部待执行任务为零。公网登录与入口脚本返回 200，MySQL、Redis、Qdrant 就绪，容器重启 0 次，主 Bot 上游待投递为零，QA Worker 活跃。回滚点位于 `/root/Sakura-Bot/backups/workflow-key-v82-n35h6j89`，验证容器和作业均已退出。

## 5.137 Telegram Agent 审批与收件提交

- `3e21ace` 让 Agent 的 Telegram 决定与对应收件状态在同一 MySQL 事务提交。租约、账号、Bot、租户与更新 ID 必须匹配。收件写入失败会回滚决定，工作进程可重领。成功提交后再尝试 Telegram 应答，应答失败不重做审批。已入队但处理前失效的按钮得到通用提示。
- WebUI 使用独立的 Agent 审批 Bot 身份。Webhook 和原地 MTProto 主 Bot 均可提供待审批链接。用户须有审批权限并绑定 Telegram。获取 Bot 身份前后均检查截止时间，过期链接不显示。
- 七项定向回归和租户 SQL 门禁在 `server` 通过。主 Bot 测试通过 Webhook 密钥校验后进入 V82 MySQL，使用真实接收队列、Agent 审批与工作进程，模拟 Telegram API。注入收件写入错误后决定回滚，重试后审批成功，Telegram 应答失败仍保留成功状态。重复投递只删除一次，Telegram 绑定到另一位管理员后，旧点击被拒绝。原接收器只保留无内容的收件记录。日志位于 `/root/sakura-v82-agent-approval.4oPxXq/`。
- 2026-12-04 09:26（北京时间）核实原生产服务在 `server` 运行 `sakura-bot:saas-inplace-next-3e21acefe439`，镜像 ID `sha256:5068542071c7cbf56d76513871ffe5e375c114de18d319de025dd660d9427b60`，运行版本 `8d6d3f66cfdd9b8aecdc97cbe189d2f5a07359b67205b004761892151cf6e16e`，数据库 V82。登录与入口脚本返回 200，MySQL、Redis、Qdrant 就绪，容器重启 0 次。主 Bot Webhook 上游待投递为零，QA Worker 活跃。回滚点位于 `/root/Sakura-Bot/backups/agent-approval-v82-_bh1f6yk`，验证容器和作业均已退出。

## 5.138 运维指标与 Telegram 安全恢复

- `b8f3e0d` 保留数据库采样失败时已鉴权的 HTTP 计数和延迟直方图。失败的数据库样本用 `sakura_operations_snapshot_up 0` 标记，并省略无效指标。并发抓取共享一次刷新，失败短暂退避。就绪探针并行检查各已装配的依赖，SaaS 缺少 MySQL 时返回 503。
- 原主 Bot 在 Webhook 与 MTProto 间切换前检查旧接收方的待处理、处理中和发送中记录。切换、实际入队和人工重试共用接收模式行锁。SaaS 的收件重试与审计同事务提交，审计目标保存投递日志所用的追踪编号。外部 API 鉴权成功后，访问日志采用已验证的租户、社区和操作者。
- 租户 SQL 门禁和 16 项定向回归在 `server` 通过。故障注入覆盖数据库指标降级、收件重试审计回滚、双向切换的队列保护和过期接收方写入拒绝。修正旧 Telegram 订阅测试夹具后，额外在 MySQL 和 SQLite 核对入站重试。日志位于 `/root/sakura-v82-ops-recovery.hoxpDD/`。实际生产接收继续使用 Webhook。
- 2026-12-04 09:54（北京时间）核实原生产服务在 `server` 运行 `sakura-bot:saas-inplace-next-63ddd0c00b27`，镜像 ID `sha256:1f9599fe7931e3e7dd22b4f5a973aa454f87805e84163a37d3fe6b4096f511c0`，运行版本 `a9abee11067fa116b9b242de348195a7b9e7dc2a64ab066cb79066c548de7c5f`，数据库 V82。公网登录和入口脚本返回 200，未认证的指标请求返回 401，MySQL、Redis、Qdrant 就绪，容器重启 0 次，QA Worker 活跃。回滚点位于 `/root/Sakura-Bot/backups/ops-recovery-v82-1ctqbyw9`。12 月 5 日恢复工作时复核了相同生产镜像和就绪状态。

## 5.139 工作流阻塞队首恢复

- `eee38aa` 在社区工作流加入分页的阻塞队首列表，显示待审批和失败的有序任务。查询直接按租户、社区和分区队首匹配。队首排到最近 50 次运行之外仍可查看。具备当前社区管理权限的用户可审批、重试或取消，工作流操作员可查看。
- 审批和重试须携带页面返回的 `expected_step`。服务端在分区及运行行锁内复核步骤，过期请求返回 409，WebUI 刷新状态。取消当前失败队首后会放行同分区下一条；失败记录保留供核查。缺少固定版本或当前版本定义时写入 `definition_unavailable` 死信，等待管理员处置。
- 在 `server` 通过七项定向 MySQL 回归、全仓租户 SQL 检查、四项 WebUI 路由和语言检查及生产构建。覆盖超过 50 条后续提交、26 个阻塞分区分页、跨租户和社区拒绝、旧审批请求冲突、缺失版本后的限域恢复和同分区保序。生产切换前现有阻塞队首为零，恢复动作在隔离库验证。旧版和候选的入口 HTML 均引用一个脚本、两个预加载模块。日志位于 `/root/sakura-v82-workflow-recovery.S8Njkc/`。
- 2026-12-05 16:07（北京时间）核实原生产服务运行 `sakura-bot:saas-inplace-next-eee38aa98454`，镜像 ID `sha256:4001e1e4cafdd638f65d134763ef143b8bbd56f5a92eb7e53194a1be61de414c`，运行版本 `a9830ab03e9588da2c98535705a8d49a0ff45b275e6e6174372762f674d82359`，数据库 V82。生产登录和入口脚本返回 200，MySQL、Redis、Qdrant 就绪，容器重启 0 次，主 Bot 上游待投递为零，QA Worker 活跃。回滚点位于 `/root/Sakura-Bot/backups/workflow-recovery-v82-z_7k3ki7`，验证容器和作业已退出。

## 5.140 历史频道身份与公开 Wiki 归属

- 总结查询优先核对规范 Telegram 频道 ID。用户名被复用时，已归属其他频道的总结不会因相同旧文本混入结果。未回填的记录保留无歧义时的兼容查询，私有邀请链接须大小写精确匹配。频道回填复核管理员确认过的资产 UUID。解绑后同一 Telegram 频道重新绑定会产生新资产；旧确认进入冲突状态，等待再次确认。
- 原 Wiki 的目录、内容与媒体，以及主 Bot 兼容入口复核原租户的有效绑定。已记录绑定的频道解绑后不可通过旧入口恢复，未绑定的历史频道保留兼容路径。该检查应用于独立 SaaS 控制面和原地内嵌 SaaS。
- 停用或填错自定义域的主站配置时，已登记的 Wiki 域名仍隔离控制台。HTTP 存活探针和经 Bearer 鉴权的指标继续可用。生产当前没有自定义 Wiki 域名，功能在隔离 MySQL 和合成域名上验收。十项定向后端回归和全仓租户 SQL 检查通过，日志位于 `/root/sakura-v82-channel-scope.TjlVEC/`。
- 2026-12-05 16:34（北京时间）核实原生产服务运行 `sakura-bot:saas-inplace-next-a2b0bd2073ce`，镜像 ID `sha256:d4b5f763a1620f34485acbf85ebd11fbbedba0c03a9544fed9baabe2b72fade3`，运行版本 `2bf5a13eab6082c616a590ae30971f05eb3b78e7c1a5975ad47a70dbd2c7c25e`，数据库 V82。公网登录和入口脚本返回 200，回环和公网均列出 6 个旧公开 Wiki 频道。MySQL、Redis、Qdrant 就绪，容器重启 0 次。主 Bot 上游待投递为零，QA Worker 活跃。回滚点位于 `/root/Sakura-Bot/backups/channel-scope-v82-nrcr2dj8`，验证容器和作业已退出。

## 5.141 Wiki 自定义域的多租户登录

- `0935ee9` 允许同一账号在多个租户间完成 Wiki 自定义域登录。主站核实账号在目标租户有有效成员关系后才返回切换提示。用户明确确认后，主站轮换会话，并按新会话重新签发一次性票据。旧确认随会话轮换失效，旧授权页也不能替换新登录的账号。
- 在 `server` 通过四组定向 MySQL 测试、租户 SQL 门禁、四语种和路由检查、WebUI 生产构建及隔离 Chromium 验收。浏览器覆盖显式租户切换、同源读者会话、跳转校验及票据仅消费一次。日志位于 `/root/sakura-v82-wiki-tenant.4VbGG2/`。
- 2026-12-05 16:54（北京时间）核实原生产服务运行 `sakura-bot:saas-inplace-next-0935ee9853ea`，镜像 ID `sha256:6df529dbd302a2fb0d735ecdd56357abf996a4b8d4f9b3b22dd05467de2076d6`，运行版本 `602538121d2a2b69a434dfd24fe7f13568ff882066d639359b6eb4a53a726da9`，数据库 V82。公网登录和入口脚本返回 200，MySQL、Redis、Qdrant 就绪，容器重启 0 次。主 Bot Webhook 上游待投递为零，QA Worker 活跃。回滚点位于 `/root/Sakura-Bot/backups/wiki-tenant-v82-6cemz24r`，隔离验证容器和作业均已清理。

## 5.142 Qdrant 大索引查询与容量验收

托管手工文档、归档索引和共享索引共用向量适配层。物理集合按嵌入模型 ID 和维度划分，查询继续限定租户、社区、资产和可见性代际并校验返回的点。查询使用 HNSW 时启用 ACORN，`hnsw_ef=128`。小分区仍由 Qdrant 的查询计划选择扫描。精确查询可通过 `NewQdrantWithSearchOptions` 的 `Exact` 选项用于召回率对照。[Qdrant 过滤查询](https://qdrant.tech/documentation/search/search/#acorn-search-algorithm)

新集合启用磁盘向量、磁盘 HNSW 和磁盘 payload，过滤所用的 keyword 索引沿用原配置。现有集合保持原存储布局。写入发现已有数据但缺少必要索引时会返回错误；中断初始化留下的空集合经精确计数确认后才能补索引。成功校验在一个客户端中最多缓存 128 个集合，五分钟后复验；替换同名集合须协调正在使用它的客户端。

本次生产只读核对时，Qdrant 1.18.1 的集合清单为空。千万点是容量目标。验收须在隔离环境按实际维度、正文大小、过滤选择率和副本数导入，等待 HNSW 建索引，再和同数据的精确查询对照召回率、P95/P99、磁盘和内存，同时检验撤权、删除和恢复。原主 Bot 的 SQLite 向量与公开 Wiki 的 MySQL 检索仍有独立读写路径，切换它们需要迁移和权限对账。[Qdrant 1.18 集合参数](https://api.qdrant.tech/v-1-18-x/api-reference/collections/create-collection)

- `62785f3` 使用真实 Qdrant 1.18.1 验证了 8192 条 1024 维合成向量。所有向量已建 HNSW，遥测确认 12 次近似图查询和 12 次精确查询。正式候选的 Recall@10 为 1.00，五组范围外近邻均未返回。该用例验证过滤与查询路径，生产容量仍须单独实测。旧 SQLite 只读盘点为 290 条总结和 24,933 条消息向量，均为 1024 维，未执行迁移。
- `f9c0d80` 发布了社区外部 API 的 OpenAPI 契约。两种部署形态的路由测试和真实 MySQL 的外部工作流密钥撤回回归通过。公网契约返回 200，包含三条外部操作。归档的租户凭据与模型维度隔离、共享撤回、向量请求参数及租户 SQL 门禁通过。 [外部 API 契约](https://pd.firefly520.top/api/v1/external/openapi.json)
- 已在 `server` 部署 `sakura-bot:saas-inplace-next-62785f362fe8`，镜像 ID `sha256:288b8be50d966cce39c320494e582eb8983a1bba778b1d1cb03c63a16bb4f534`，运行版本 `47904fd3307281646c8fa7a4eb822cefe53949b87adfcc9b011a3dba7bc5f973`，数据库 V82。公网登录 200，MySQL、Redis、Qdrant 就绪，容器重启 0 次，主 Bot Webhook 上游待投递为零，QA Worker 活跃。回滚点 `/root/Sakura-Bot/backups/index-contract-v82-35at_jmj`。日志 `/root/sakura-v82-index-contract.JZnefGhA/`，隔离作业、容器和网络已清理。

## 5.143 Telegram 频道索引与资讯

- 产品确认公开频道须由当前频道主另行确认发布，发布后可纳入本次登记以来已授权收录的消息。其他频道的内容保留在租户权限范围内。助手 AI 搜索首版使用已收录的频道及资讯，保留原文引用。频道主自托管设备用于发现历史消息，平台所有者的账号与会话不对外分配。
- `50021a7`、`4b46406` 完成 V83 登记及公开授权、V84 同事务投影进度。采集前验证精确主 Bot、当前频道主和 Telegram 内容保护状态。索引按原发布时间分区，带租户和登记批次、源消息和版本。助手管理会话的 `/search` 使用 OpenSearch 候选、读取当前归档证据并复核投递时登记版本。`/ask` 沿用带引用的 AI 链路。公区 Wiki 首页使用现有主题并切换为资讯入口。
- 此批在 `server` 完成隔离验证。真实 MySQL 应用 V83/V84，频道主登记、公开授权、旧 Wiki 公区兼容及助手防越权投递回归通过。OpenSearch 请求契约使用 HTTP 夹具验证，归档独立采集门禁、租户 SQL、主 Bot 和 QA 编译、四项 WebUI 词典及路由回归通过。日志 `/root/sakura-v84-channel-index.UPdzxcNH/`。未改变线上 V82 版本，未启用或压测生产 OpenSearch。
- 下一阶段汇总当前明确公开的频道消息和租户供稿，接入 Edge 独立核验历史回填、成员变更撤权及平台级双搜索。供稿、全局检索及自托管历史的后续改动需要按实际合入提交分别验收。

## 5.144 真实全文引擎与 V85 撤权验收

- `dd9e86c` 在 `server` 的无外部端口实例通过 `TestOpenSearchLiveChannelIndex`。OpenSearch 3.10.1 实际写入两个月分区，CJK 短语和精确用户名检索正常，跨租户与旧登记代际结果被过滤。消息删除后重新提交旧版本，结果仍为空。该用例使用少量合成数据，用于协议与权限验收。 [OpenSearch 版本记录](https://opensearch.org/releases/)
- 同一候选在隔离 MySQL 应用至 V85，验证 Telegram 主 Bot 失权撤销、乱序及重新登记保护、频道主授权和助手收件。公开频道搜索保留显式 `no-store`，带条件请求的 GET/HEAD 不返回可复用旧摘要的 304。旧公开 Wiki 缓存回归与四项 WebUI 词典和路由检查通过。
- 验证目录 `/root/sakura-v85-search-live.2RsMwTU6/`。隔离 OpenSearch、MySQL 和测试进程已退出。生产继续运行 §5.142 的 V82 镜像。真实规模及独立生产索引存储待验收。

## 5.145 V87 频道索引和助手候选版

- V86/V87 接入频道主授权的 Edge 回填。索引导入只采用设备回执中的候选消息 ID，使用现有主 Bot RPC 核验原帖和保护状态，并在同一租户事务中复核登记、社区和代际。历史证据默认限于私有全文搜索。旧设备任务的处理路径继续可用，旧版工作器不会领取索引专用任务。频道归档弹窗可登记采集、单独确认公开、撤销授权并发起自托管回填。
- `/search_public` 查询公开帖子。`/ai_search_public` 使用绑定的 Telegram OIDC 账号和明确的社区付费范围。模型只改写用户关键词，结算检查点保存计划，重试时重新读取公开频道、已发布资讯和获准供稿。Web 规划接口支持平台或租户自带模型。OpenSearch 地址、索引前缀和账户参数进入平台部署配置，密码读回时隐藏。
- `fd439a0` 在 `server` 完成隔离 MySQL 的回填、越权、重复提交、撤权、旧 Edge 兼容、助手的计费检查点以及部署参数保密测试。查询规划和主 Bot 历史核验使用测试传输，未调用真实模型或访问真实历史频道。四语词典与路由检查、WebUI 生产构建和三个应用二进制打包通过。
- 候选 `sakura-bot:saas-inplace-next-fd439a0a7ef1`，镜像 ID `sha256:d8e9e2f671ca632279d51df81575abd08e2e6f37dd760abf7f9829baf33d8f10`，版本 `77bb5a4430181541712b6407272aed9d9f246ec1639a44a3fab95eff8ca99ad6`。在生产 V82 的纯表结构副本上升级到 V87，上一镜像再次执行迁移检查通过。日志和候选位于 `/root/sakura-v87-history-search.yZ4yoYbu/`。生产仍为 V82，需确定索引的生产存储后再启用。

## 5.146 资讯页频道消息搜索与公开复核

- 资讯页增加频道消息搜索入口。探索页保留默认知识条目，公开帖子走独立接口。视图离开时清除摘要，回到前台时重新请求。真实 Chromium 验证了 1440 px 和 390 px 视口、入口与请求分流、原帖链接、失败重试、部分结果及返回页面后的重新确认。
- Web 和 Bot 公开 AI 组合搜索先完成各来源的远程检查，再按当时的源版本和许可重取内容。真实 MySQL 回归验证了候选期修改原帖和撤销供稿授权后的最终读。兼容重试进入模型前须重新验证 payer 权限，撤权会停止重试并释放预留。Bot 在没有可用公开引用来源时不显示付费搜索入口。
- 独立控制面可显式开启 `SAKURA_MAIN_HISTORY_RPC=true` 启用主 Bot 回读，会话在内存中，只接入 Edge 历史核验。公开频道冷启动时，以实时核验的用户名回查并校验精确数字 ID，保护、受限、不同频道、非广播实体不会用于缓存。上述运行测试使用合成 Telegram 响应；无公开用户名且冷缓存的真实私有频道回读仍需实频道验收。 [独立部署设置](../deploy/saas.md)
- `41995be` 对应 `sakura-bot:saas-inplace-next-41995becb771`，镜像 ID `sha256:e2b1d1c97fc0491007d12b974ad659cfcd3a85950515be6911cf920933b5d3dc`，运行版本 `83c93229072e40cc2464641221fa3a6a3f3c8c98accbcea7d94668f0fe8c2d1d`。隔离验收在 `/root/sakura-v87-wiki-search.t3VMRxMJ/` 完成。V87 迁移定义与 §5.145 演练候选一致。当前生产仍为 V82，存储方案待确认。

## 5.147 历史回读、Rich 转发与原地升级准备

- `31b7ca7` 补上无公开用户名的私有频道冷启动回读。原历史请求遇到 `CHANNEL_INVALID` 时，仅使用同一主 Bot 会话查询精确频道，确认广播频道身份、访问权限和内容保护状态后重试。索引写入仍以频道主授权和当前登记代际为准。
- `2a8a764` 将 Telegram 返回的 Rich 消息结构转换为可重新发送的格式，保留正文、排版和媒体。可解析的显式提及保留为链接，原来自动识别的 `@用户名` 和 `#标签` 在发送时可重新识别。发送和编辑失败会记录 Telegram 返回的错误。
- `c8f08c9` 增加现有 Webhook 接收器的应用升级模式，校验原镜像与数据库版本，备份数据，在同一 Compose 服务切换镜像。重启后的主 Bot 接收验证只采用新容器启动之后的鉴权回执。回切保留数据库迁移与已接收更新。 [原地升级步骤](../deploy/saas-inplace.md#保留现有-webhook-升级应用)
- 本批源码通过 `git diff --check` 和 Go 格式检查。`server` 的 SSH 连接中断，本批的运行验证和候选镜像打包仍待完成。最近的隔离验收镜像见 §5.146，最近核验的生产版本为 §5.142 的 V82。正式启用频道索引仍需确认生产存储并完成千万级容量验收。

## 6. 验证命令速查（供接手者复核）

```bash
# 1. Go 格式、静态检查与全量单测
gofmt -l cmd internal
go vet ./...
go test ./...

# 2. 3.0 租户 SQL 静态门禁（覆盖全部包，见 §5.5.3）
go run ./cmd/tenant-sql-lint ./...

# 3. MySQL 集成测试（需要本地/测试 MySQL，切勿指向生产库）
MYSQL_TEST_DSN='root@tcp(127.0.0.1:3306)/sakura_go_test' go test ./...

# 4. WebUI 单测（含四语种前后端一致性 & 路由架构门禁）与类型/产物构建
npm --prefix web test
npm --prefix web run build
```
