# Sakura-Bot 3.0 Architecture RFC
## Telegram 全能社区管理 SaaS 平台总体架构与实施规范

**文档类型：** Architecture Request for Comments（RFC）  
**版本：** Draft 2.2（SaaS 生产可行性、代码基线对齐与商业闭环修订版）  
**规划日期：** 2026-11-21  
**修订日期：** 2026-11-24  
**项目：** Sakura-Bot  
**代码仓库：** https://github.com/Sakura520222/Sakura-Bot  
**目标分支：** main  
**技术栈：** Go 1.27 + Vue 3 (TypeScript / Naive UI) + MySQL 8.4 + 抽象 VectorStore（自部署单机 SQLite WAL / SaaS 托管独立向量库 Qdrant 等）+ Redis（SaaS 限流、会话与缓存；自部署内存回退）+ 对象存储（S3/MinIO；自部署 LocalFS）+ Telegram Bot API + MTProto (`gotd/td`)

---

# 1. 项目愿景与现状基线

Sakura-Bot 3.0 将从单租户自部署的 Telegram 频道管理与群聊 AI 机器人，演进为可对外提供托管服务的 **多租户 Telegram 社区管理 SaaS 平台**，同时严格保持开源自部署的低门槛与零额外依赖体验。

平台面向频道主、群组管理员及社区运营团队，提供统一的频道与群组管理、成员管理、反垃圾防护（Sakura Guard）、内容分发与同步、AI 智能管理、知识库（Sakura Wiki）、自动化工作流、运营分析与商业化计费能力。

核心设计理念：

**One Platform. Multiple Bots. One Brain. Bot-First.**

- 一个统一的 SaaS 平台。
- **Bot-First 零门槛主路径**：不强迫用户托管个人 UserBot 即可获得 80%+ 核心管理、防护、总结、Wiki 与助手能力；UserBot 定位为高阶可选采集端。
- 多个平台级 Bot、租户自带 Custom Bot 及可选多 UserBot / Edge Relay 账号。
- 一套共享业务内核与强隔离的多租户控制面。
- 多个独立租户与社区，一个支持按授权跨频道知识共享的统一智能助手。
- 一套统一的身份、权限、限流、执行、订阅计费与审计体系。

Sakura-Bot 不再以单个 Telegram Bot 账号或单个本地配置文件为中心，而是以精简清晰的三层组织模型 **Platform → Tenant → Community → ManagedChat** 组织业务（砍去对 95% 个人频道主冗余的中间 Workspace 层；如未来企业客户确需多项目组，可通过 Community 标签/分组渐进扩展）。

## 1.1 核心目标

1. 实现完整的逻辑多租户平台架构，支持公开 SaaS 运营与单机低内存自部署（All-in-One 模式）双向兼容。
2. 完成配置平面与全部有状态资产（`data/config.json`、明文 Session、`*.peers.json`、本地隐藏状态文件、进程内 FSM、库内 `MEDIUMBLOB`）向 MySQL / 加密存储 / Redis / 对象存储的平滑迁移。
3. 统一平台身份认证体系，融合现有割裂的 WebUI 管理端、Wiki 读者端与 Bot 用户体系，支持 **Telegram OIDC + 本地 Argon2id 密码双栈**，同时彻底封堵现行 CORS 反射与反代 IP 限流缺陷。
4. 明确 Bot API 与 MTProto 的能力边界，实现主 Bot、助手 Bot、租户 Custom Bot 与可选 UserBot 的统一执行调度与租户级限流隔离（防噪声邻居）。
5. 彻底治理存量历史痛点：统一 `telegram_chat_id` 标准格式（消除 URL/`@username`/无前缀整数混用）、解除 `sakura-main` 与 `sakura-qa` 双向 `127.0.0.1` 硬耦合、重构 `/api/v1/*` 统一接口契约。
6. 将自动转发升级为具备 Canonical Message Model、富文本保真与编辑/删除同步能力的内容分发引擎。
7. 构建清晰分层（平台共享池 / 租户私有空间 / 公共 Wiki）并具备防投毒与权限前置过滤的统一 AI 助手与跨频道知识网络。
8. 建立受 Policy Engine 与防死循环护栏约束的 AI Agent 自主执行体系。
9. 实现可持续的 SaaS 商业化闭环：套餐权益（Plans & Entitlements）、**单次调用不设人为 Token 硬截断 + 账户在途并发敞口保护 + 真实用量精确结算的幂等账本**、BYOK 双模式与支付接入抽象。
10. 提前并彻底重构 WebUI 信息架构，拆解单页臃肿与职责混装，严格物理隔离租户工作台与 `/admin/*` 平台运维后台。
11. 实现全平台上下文驱动的完整国际化（i18n）。
12. 保持 Go 模块化单体代码库，自部署支持单容器 All-in-One，SaaS 支持按进程角色（`sakura-main` / `sakura-qa` / `sakura-worker`）无状态与分片水平扩展。

## 1.2 非目标

当前阶段不计划：

- 全面拆分微服务或引入多语言后端栈。
- 推倒重写现有 Go 业务系统。
- 强制所有用户自行创建 Telegram Bot 或托管个人 UserBot 账号。
- 以牺牲自部署无域名 HTTP 访问与低内存（如 512MB~1GB VPS）开箱能力为代价推进 SaaS 化。
- 为每个租户单独部署独立 MySQL 实例（采用共享库逻辑隔离，企业独享库作为未来可选扩展）。
- 默认开启消耗 AI Token 的功能。
- 默认公开或共享用户的私人频道、群组与会话内容。
- 通过切换 UserBot 账号绕过 Telegram 的权限或内容保护限制（如 `noforwards`）。
- 在多租户隔离、CORS/反代安全修复、财务并发敞口控制、共享 Bot 限流与版本化迁移就绪前开放公开 SaaS 注册。

## 1.3 当前代码基线与 SaaS 化核心差距

基于 `main` 分支（v2.6.4 Go-only 架构）的逐模块代码审计，实施 3.0 必须直面并解决以下现状耦合：

| 维度 | 当前基线现状（代码实证） | SaaS 平台化改造要求 |
|---|---|---|
| 频道标识分裂 | `internal/config/channels.go` 归一为 `https://t.me/...`；`summaries`/`channel_profiles` 为混合 `VARCHAR(255)`；`wiki_channels.id` 为无 `-100` 正整数串；`guard`/`qa_comments` 为带 `-100` `BIGINT`，被迫靠 `FindEquivalentChannelKey` 兜底，改用户名即断链 | 全平台统一使用 Bot API/TDLib 规范的带符号 `BIGINT`（`-100<id>` / `-<id>`）作为 `telegram_chat_id`，业务主表关联 `managed_chat_id`（UUIDv7）；P0 实施历史频道字符串归一化清洗 |
| 配置与隐蔽本地状态 | 业务配置存于 `data/config.json`（每秒文件轮询且 `sakura-qa` 不热重载）；另有 `data/.last_summary_time.json`、`data/.poll_regenerations.json`、`data/sessions/*.gotd.json`、`data/sessions/*.peers.json`（`access_hash` 缓存）、`data/images/`、`data/cache/`，以及 `sakura-qa` 进程内投稿 FSM 与 `media.Store` 内存图片缓存 | 业务配置迁入 MySQL `tenant_configs` + Redis Pub/Sub / 版本号热同步；Session 加密入库、`PeerCache` 入库/缓存、媒体走 `ObjectStorage`、水位线入 MySQL、交互 FSM 与图片上下文迁入共享会话存储 |
| 数据库规模、模式与迁移 | ~82 张表分散在 `internal/db`（`schema.go` 17 张、`reservations.go` 7 张、`comments.go` `qa_comments`/`qa_posts` 2 张）、`internal/wiki`（34 张）、`internal/db/guard`（22 张）；启动时执行 `SET SESSION sql_mode = ''` 清空严格模式、存在 `DROP TABLE` 迁移，且 `db/pool.go` 硬编码 `maxOpenConns = 6` | 建立版本化、幂等、加分布式锁的 `schema_migrations` 框架；彻底废除 `sql_mode = ''` 与自动 `DROP TABLE`；连接池参数化；大表改主键采用在线双写切换而非启动期锁表 `ALTER` |
| 身份认证、CORS 与反代 IP | 三套割裂体系：WebUI 固定管理密码（BotToken 派生 + HS256 JWT + `?token=` Query）、Wiki OIDC（`wiki_users` + `__Host-` Cookie）、QA `users`；且 `webapi/middleware.go` `corsMiddleware` **无条件反射任意 `Origin` 并带 `Allow-Credentials: true`**，`clientSocketIP` 直读 `RemoteAddr` | 融合为 `platform_users` + `user_identities`（支持 Telegram OIDC + 本地 Argon2id 密码双栈）；HTTPS 启用 `__Host-` Cookie、自部署 HTTP 安全降级；**强制废除任意 Origin CORS 反射**；新增 `TRUSTED_PROXIES` 解析真实客户端 IP |
| 高危全局表与唯一键耦合 | `moderation_blacklist(user_id)` 全局拉黑；`moderation_deleted_cleanup_jobs.active_key` 锁死同 Bot 全站清理；`moderation_appeal_inputs(actor_id)` 全局主键跨群申诉覆盖；`moderation_verification_assistants(username)`、`wiki_channel_aliases(alias)` 全局主键；`qa_billing_lock` 单行全局锁；`image_assets(sha256)` 跨租户共享 OCR；`wiki_channel_covers`/`wiki_users.avatar` 存 `MEDIUMBLOB` 入库 | 全部业务表补齐 `tenant_id` / `community_id` 前导作用域；拆除全局锁与全局唯一键冲突；媒体与封面/头像迁入 `ObjectStorage`；建立 `ScopedDB` 与 CI 静态分析防止原生 SQL 漏写租户条件 |
| 双进程回环硬耦合 | `sakura-main` 通过 `HoldMainBotLease` 强制单活并子进程拉起 `sakura-qa`；`sakura-qa` 持有 `HoldAssistantLease` + `bot.WithWorkers(1)` 串行长轮询 + 96MiB 内存上限；两进程间硬编码双向 `127.0.0.1:8091`（Wiki 助手反代）与 `127.0.0.1:8080/api/internal/wiki-research` 回环互调 | 废除子进程拉起与 `127.0.0.1` 双向回环桥接、移除单活租约与串行轮询限制；自部署提供单进程 All-in-One 模式，SaaS 拆分为无状态多副本 `sakura-main`/`sakura-qa`（Webhook）+ 租约分片 `sakura-worker`；SaaS 下禁用 `/update` 宿主机镜像自升级 |
| 主 Bot 协议与能力断层 | `sakura-main` 走 MTProto + `DirectBotAPI` 混合模式，已注销账号清理、历史消息拉取、Bio 核查强依赖 MTProto；`sakura-qa` 走 Bot API | 明确 Bot-First 能力矩阵与无 UserBot 退化策略；主 Bot 演进为 **Bot API Webhook 接管全部入站事件 + MTProto `NoUpdates` 纯 RPC 按需补充**，杜绝双通道重复事件 |
| 向量检索 | `internal/vectors` 为单机 SQLite WAL，将全库按单一固定维度（1024）全量加载进内存矩阵；SQLite WAL 依赖本机 `-shm`/文件锁，不可跨容器并发读写 | 引入 `VectorStore` 抽象：**SQLite WAL 仅限自部署单机模式**（按空间/模型分区 + LRU 内存上限）；**SaaS 托管从 P3 起直接采用独立服务型向量库（如 Qdrant）**，原生支持租户 Payload 过滤与多副本读写 |
| AI 计费与 SSRF 策略 | `llm.Usage` 仅含基础三字段，SSE 断流/取消直接丢弃结果无 Usage 记录；`netpolicy.NewPublicHTTPClient` 硬编码仅放行 80/443 且禁内网，直接套用于 BYOK 会阻断自部署本地 Ollama/vLLM | 扩展 `llm.Usage`（含 cache/reasoning/多模态）并增加断流本地估算兜底；引入在途并发敞口保护杜绝并发刷穿；`netpolicy` 按 `saas` / `self_hosted` 模式分治 |
| API 契约与国际化 | `webapi` 混用 HTTP 200 `{success:false}` 与 4xx `{detail:...}`，缺统一 `error_code`；后端 `i18n` 残留全局 `currentLanguage` 变量，前端未装 `vue-i18n` | 启用 `/api/v1/*` 统一 REST 响应与错误码规范；后端彻底 `ctx` 化、前端引入 `vue-i18n` 与源词典生成工具链及 CI 完整性门禁 |
| WebUI 信息架构 | 15 个页面挤在 5 个混杂分组中：`GuardView.vue`（111 KB / 1597 行）错放「系统」组；`AIConfigView.vue` 五合一混装且含双套保存按钮；同一 Chat 割裂在 3 个页面；`SystemView` / `DatabaseView` / `VectorStoreView` 直接暴露进程控制与裸库编辑 | 按领域与操作频率拆解，收敛 Chat 为单一入口，废除旧双表单，租户端彻底剥离运维与裸库工具至 `/admin/*`；**WebUI 减负提前在 P0 独立交付**，不与多租户后端强绑定 |

## 1.4 开源协议与 SaaS 运营边界

当前仓库采用 **AGPL-3.0** 许可证，平台架构同时服务于两种形态，并严格遵守开源合规底线：

- **开源自部署版（Self-Hosted）**：保持 Docker Compose 一键单容器部署（All-in-One 模式），默认单租户（支持开启多租户模式供小团队共享），开箱零 Redis/S3/Qdrant/HTTPS 强制依赖，使用完整开源内核。
- **托管 SaaS 平台版（Hosted SaaS）**：基于同一套 Go 核心构建，通过可插拔的支付网关、云 KMS、对象存储、独立向量库、监控告警与运营风控扩展提供多租户商业服务。
- **AGPL-3.0 网络条款合规红线**：AGPL-3.0 第 13 条明确规定，通过网络向用户提供修改后的服务端软件即触发对应源代码公开义务。若未来运营方计划引入闭源商业模块（如专有风控模型、定制计费/运营后台），必须满足以下二者之一，严禁混编踩雷：
  1. 仓库全面引入贡献者 CLA / 版权归属协议，由版权所有者执行标准双许可（Dual-Licensing）；
  2. 或闭源模块以**完全独立的外部进程/独立服务**部署，仅通过公开、标准的 HTTP/gRPC/Webhook 协议与 AGPL 核心通信，不包含或静态链接任何 AGPL 衍生代码。

---

# 2. 平台角色、身份认证与资源所有权

## 2.1 平台所有者（Platform Owner）

平台部署者/运营方是超级管理员，负责平台基础设施与全局运维。

权限包括：

- 管理平台全局配置、套餐定义、模型价格表与系统公告。
- 管理租户状态（审批、配额调整、欠费冻结、滥用封禁）。
- 管理平台级 Bot 服务（Main Bot、Assistant Bot）及基础设施健康状态。
- 查看平台级聚合运行指标与账务对账报表。
- 作为普通租户管理自己的频道、群组、社区与 UserBot。

**零信任运维原则（Break-Glass）：**

- 平台所有权 **不等于** 对用户私人频道消息、私有知识库、UserBot Session 或 BYOK API Key 的默认读取权。
- 平台运维权限、租户业务权限和用户内容访问权严格分离。
- 涉及用户私人数据的排障操作必须走临时授权工单（Break-Glass），明确授权人、过期时间、操作理由，并写入不可篡改审计日志。

## 2.2 租户与普通用户

用户完成平台注册（P1 为邀请制/内测，P2 起按商业化节奏逐步开放公开注册）后，系统自动初始化：

- `Platform User`（平台账户）
- 个人默认 `Tenant`（租户，账单与隔离硬边界；个人单租户模式下 UI 隐藏租户切换概念，零心智负担）
- 默认 `Community`（社区，聚合关联频道与讨论群）
- 初始 `Billing Account`（免费套餐与零余额钱包）

用户可在其租户内独立管理：

- 受管频道与群组。
- 团队成员与角色授权。
- 自有（可选）Custom Bot 与 UserBot 账号。
- BYOK AI API 凭据与模型策略。
- 私有知识库与频道共享开关。
- 转发规则、自动化工作流与 Guard 策略。
- 账单、套餐订阅与 Token 用量明细。

租户之间的数据、凭据、配额与限流严格隔离。

## 2.3 平台角色与权限模型（RBAC + ABAC）

采用 **RBAC（角色基础权限）+ ABAC（资源归属/社区范围/风险等级属性校验）** 双层授权：

| 作用域 | 角色 | 核心权限 |
|---|---|---|
| Platform | `platform_owner` | 平台全局管理、套餐/定价、租户风控、基础设施配置（默认不含租户私有数据直读权） |
| Platform | `platform_ops` | 平台监控、告警处理、工单排障（需 Break-Glass 访问租户数据） |
| Tenant | `tenant_owner` | 租户所有权、账单支付、团队管理、租户注销、全部业务权限 |
| Tenant | `tenant_admin` | 租户内所有社区、账号与规则管理（不可删除租户/修改所有者） |
| Community | `community_admin` | 指定社区的频道/群组配置、Guard、转发、Wiki、AI 开关与 Agent 策略 |
| Community | `moderator` | 内容审核、Guard 案件处理、申诉裁决、成员处罚 |
| Community | `operator` | 定时发布、转发规则、工作流与活动运营 |
| Community | `analyst` | 运营数据与报表只读 |
| Tenant/Community | `auditor` | 审计日志与合规记录只读 |

支持自定义角色、基于过期时间的临时授权与即时权限撤销。

### 2.3.1 Telegram 端内权限真相源与映射规范

针对当前代码中全局 `cfg.IsAdmin(userID)` 在多租户下彻底失效的问题，明确 Telegram 端内（群聊命令、审核按钮回调、私聊管理）的权限解析真相源：

1. **实时群管权限映射（`telegram_admin_sync_policy`）**：每个社区可配置两种模式：
   - **`sync_moderator`（默认，低摩擦）**：系统实时校验（带短 TTL 缓存并监听 `chat_member` 变更即时失效）操作者在目标 Telegram 群/频道中具备对应管理员权限（如 `can_restrict_members` / `can_delete_messages`），即使该管理员尚未注册 WebUI 平台账号，也可在群内执行与其 Telegram 权限对等的 `moderator` 操作（如 Guard 审核按钮、群内封禁/解封）。
   - **`strict_webui_only`（高安全团队模式）**：必须同时满足“已注册并归属该社区 RBAC 角色”且“具备 Telegram 管理员身份”双校验。
2. **权限撤销即时生效**：若某成员在 Telegram 群中被撤销管理员权限，无论其 WebUI 缓存状态如何，端内管理操作均立即失效；高危资产操作（修改计费、绑定/解绑频道、查看/修改 BYOK Key、删除规则、审批 L3 批量操作、修改团队成员）**永远要求经过身份认证的 `platform_user` 且具备明确 RBAC 角色**，不向仅凭 Telegram 群管身份的未绑定账号开放。
3. **匿名管理员与频道马甲（`user_id < 0` / `sender_chat`）**：严禁映射为任何个人 `tenant_admin` 或免配额管理员身份；其助手提问或群内操作仅按社区显式配置的匿名策略（独立限流与范围）处理。

## 2.4 资源所有权与 Telegram Chat 唯一归属原则

所有核心资源必须具备明确的唯一归属：

- **平台级 Bot Token（Main Bot / Assistant Bot）** 属于平台。
- **租户自带 Custom Bot Token** 属于配置它的租户（加密存储，不可跨租户使用）。
- **UserBot Session 与 PeerCache** 属于授权它的租户用户，严禁跨租户共享。
- **AI API Key（BYOK）** 属于配置它的租户，严禁跨租户复用。
- **Community 与业务数据** 严格归属对应 Tenant。
- **平台共享知识** 仍保留原始数据归属权，仅通过显式共享策略授予平台助手检索许可。

**`telegram_chat_id` 全局唯一标准格式**：全平台所有新旧持久化结构统一采用 Telegram Bot API / TDLib 规范的 **带符号 64 位整数（`BIGINT`）**（频道/超级群为 `-100<raw_id>`，普通群为 `-<chat_id>`）；`@username` 和 `t.me/...` 仅作为展示与别名辅助字段，严禁作为关联外键或业务主键，彻底消除频道改名断链顽疾。

**受管 Chat 与外部数据源 Chat 的严格区分：**

1. **Managed Chat（受管社区资产）**：接入平台进行群管、总结、Guard、发布、Wiki 构建的频道或群组。
   - **唯一归属约束**：同一个 `telegram_chat_id`（规范 `BIGINT`）在同一时刻全平台 **仅能归属一个 Community / Tenant**（数据库级 `UNIQUE` 约束，防止抢注与策略冲突）。
   - **防抢注接入校验**：绑定时必须通过一次性绑定令牌（Deep Link `start`/`startgroup`/`startchannel` Challenge）+ 实时调用 Telegram API 验证操作者当前是该 Chat 的 `creator` 或具备授权管理权限的 `administrator`，且 Bot 已被正确添加。
   - **所有权转移与申诉**：当群组更换管理员或原租户失效时，仅允许实时验证为 Telegram `creator` 的用户发起所有权接管/迁移流程，并通知原租户管理员且完整记入审计。
2. **External Source Chat（外部数据源引用）**：仅作为自动转发上游或公开监控源的公开频道。
   - 不占用资产唯一归属权，允许多租户各自通过自己的 UserBot / Edge Relay 独立订阅与消费，数据落库时均带各自 `tenant_id` 与 `rule_id`。

## 2.5 平台统一身份、双栈认证与 Web 安全基线

为解决当前代码库三套身份割裂、自部署 HTTP 兼容以及现有 CORS/反代安全漏洞，3.0 建立统一身份认证与 HTTP 安全层：

1. **统一身份模型**：
   - `platform_users`：平台级唯一账户（UUIDv7 主键，状态、默认语言、时区、MFA 状态）。
   - `user_identities`：多登录方式绑定表（支持 `telegram_oidc`、`local_password`（Argon2id 哈希）、`email_password`、`passkey`、`oauth_*`），一个平台账户可绑定一个 Telegram 账号。
   - 现有 `wiki_users`（已有成熟的 Telegram OIDC + PKCE + `__Host-` Cookie 实现）平滑升级并合并至 `platform_users` / `user_identities`。
   - 现有 `users` 表（Telegram Bot 侧互动/QA 终端用户）演进为 `telegram_end_users`，记录未注册平台的普通群成员/读者，当其通过 Telegram 登录平台时自动按 `telegram_user_id` 关联到同一 `platform_user`。
2. **双栈认证与自部署 HTTP 降级策略**：
   - **彻底废弃**基于主 Bot Token 派生的固定管理密码及 `?token=` URL Query 认证（仅在 P0~P1 过渡期保留受控兼容开关，P2 移除）。
   - **SaaS 模式（强制 HTTPS）**：优先 Telegram OIDC + 邮箱/Passkey 登录，全站启用 `__Host-` + `HttpOnly` + `Secure` + `SameSite=Lax` 第一方 Cookie（短期 Access Token 15 分钟 + 可轮换 Refresh Token 7~30 天，哈希存储于 MySQL/Redis 支持单点与全端踢出）。
   - **自部署无域名 HTTP 兼容**：由于局域网 IP 或 `http://localhost` 无法配置 Telegram OIDC 且浏览器会拒收非 HTTPS 的 `__Host-`/`Secure` Cookie，自部署首次启动提供**一次性初始化引导创建本地管理员账户（用户名 + Argon2id 强密码）**，并按是否启用 HTTPS 自动降级 Cookie 名称/Secure 属性（同时在控制台顶部展示非 HTTPS 安全警告），绝不把无域名自部署用户锁在门外。
3. **强制封堵现行 Web 安全漏洞（P1 阻断项）**：
   - **彻底废除任意 Origin CORS 反射**：移除现行 `internal/webapi/middleware.go` 中对所有请求反射任意 `Origin` 且附带 `Access-Control-Allow-Credentials: true` 的行为（切 Cookie 后该行为构成致命跨站窃取租户数据漏洞）。管理接口默认严格同源（不输出 `Access-Control-Allow-Origin`），仅对显式配置的 `ALLOWED_ORIGINS` 白名单放行。
   - **全站 CSRF 防护与独立签名密钥**：状态修改请求强制校验 `Origin`/`Sec-Fetch-Site` + CSRF Token，签名密钥使用独立 `SESSION_SIGNING_KEY`（与 Bot Token 彻底解耦）。
   - **可信代理与真实客户端 IP（`TRUSTED_PROXIES`）**：修复 `clientSocketIP` 直读 `r.RemoteAddr` 在反向代理/CDN 后全站共享同一 IP 导致误限流的问题；仅当连接来源命中配置的 `TRUSTED_PROXIES` CIDR 时，按右向左顺序解析 `X-Forwarded-For` / `CF-Connecting-IP`。
   - **外部编程接口**：使用独立作用域的 **API Keys（Tenant API Key / PAT）**，通过 `Authorization: Bearer` 鉴权，支持细粒度权限范围、IP 白名单与随时吊销。

---

# 3. 总体系统架构

## 3.1 架构分层与双部署形态

### Platform Control Plane（平台控制面）

负责：

- 统一身份认证（`platform_users` / `user_identities` / Sessions / API Keys）。
- 租户与社区生命周期管理（注册、初始化、暂停、注销）。
- 角色权限（RBAC + ABAC + Telegram 端内映射）与团队邀请。
- 套餐、权益配额（Entitlements）、支付网关与计费管理。
- **配置存储平面（Config Store）**：托管租户级/社区级结构化配置（替代原 `data/config.json`）。
- 平台级运维控制、Break-Glass 授权与全局健康监控。

### Tenant Isolation Layer（租户隔离层）

负责：

- 强制注入并校验 `TenantContext`（`TenantID`、`CommunityID`、`ActorID`、`Roles`、`Locale`、`TraceID`）。
- 通过强类型 `ScopedDB` / `TenantTx` 封装强制租户作用域过滤，杜绝业务层裸持 `*sql.DB` 导致漏写 `tenant_id`。
- 资源归属校验、防跨租户 IDOR 拦截、禁止对外暴露存量自增整型 ID 与防抢注验证。
- 租户级限流配额（外部 API / 共享 Bot 发送防噪声邻居 / 存储配额 / AI 在途并发敞口保护）。

### Application Core（应用内核）

包含：

- Telegram Gateway & Multi-Account Manager（Bot API Webhook/Polling + MTProto `NoUpdates` RPC / Worker Pool）。
- Execution Router & Fair-Queue Rate Limiter（统一执行调度与防噪声邻居）。
- Durable Event Bus（MySQL Outbox：`SKIP LOCKED` 并行 + 分区锁保序）。
- Job Scheduler（分布式租约调度）。
- AI Gateway & Agent Runtime（统一 LLM/Embedding/Reranker 路由、Policy Engine、防死循环护栏）。
- Billing & Usage Ledger Engine（信用分层并发敞口保护、断流兜底估算、真实用量精确结算、幂等账本）。
- Audit Engine（追加式不可篡改审计）。
- Context-based i18n Translator。
- 统一 REST API 层（`/api/v1/*`，标准 HTTP 状态码 + `{code, message, params, data, request_id}` 响应契约，废弃现行 HTTP 200 `{success:false}` 与 4xx `{detail}` 混用模式）。

### Business Modules（业务模块）

- Community & Channel Management
- Member Management
- Sakura Guard（反垃圾、入群验证、申诉与 AI 学习）
- Content Distribution & Synchronization（自动转发与编辑/删除同步）
- Content Publishing & Submissions（投稿审核与定时发布）
- AI Assistant（统一问答助手）
- Sakura Wiki & Knowledge Network（知识库、知识图谱与公共 Wiki）
- Automation Workflow Engine
- Analytics & Reporting
- Notifications & Activity Management

### Infrastructure（基础设施：双形态接口驱动）

| 组件 | 托管 SaaS 生产形态（多副本水平扩展） | 自部署 All-in-One 形态（单容器低内存兼容） |
|---|---|---|
| 主关系库 | MySQL 8.4（主从/高可用，强制 `STRICT_TRANS_TABLES`） | MySQL 8.4（沿用现有独立部署，零新增必选库） |
| 向量存储（`VectorStore`） | **独立服务型向量库（首选 Qdrant，可选 pgvector）**，原生支持多副本读写与租户 Payload 过滤 | 升级版分区 **SQLite WAL**（按空间/模型分区 + LRU 内存上限，仅限单机） |
| 缓存、限流与实时广播 | **Redis**（多副本令牌桶、配置失效 Pub/Sub、热点缓存、扫码会话桥接） | 进程内内存实现（零外部依赖） |
| 对象存储（`ObjectStorage`） | **S3 兼容 / MinIO**（按 `tenants/{tenant_id}/` 前缀隔离） | `LocalFSStorage` 本地目录驱动 |
| 密钥管理 | 外部 **KMS / Secret Manager** 保管 KEK | 本地独立环境变量 `SAKURA_MASTER_KEK`（绝不写入 MySQL） |
| 可观测性 | 结构化 JSON 日志（含 `tenant_id`/`trace_id`）+ Prometheus + OpenTelemetry | 结构化日志 + 内置 `/api/health/live` & `/api/health/ready` |

## 3.2 配置平面与全部有状态资产迁移规范

针对代码审计发现的全部本地磁盘与进程内有状态耦合，分类治理如下：

| 资产类型 | 2.x 现状（代码实证） | 3.0 SaaS 目标落点 | 自部署兼容策略 |
|---|---|---|---|
| 基础设施凭据与启动参数 | `data/.env` | 环境变量 / Secret Manager（MySQL、Redis、KMS KEK、主/助手 Bot Token、OIDC、对象存储、`TRUSTED_PROXIES`） | 继续支持 `data/.env` |
| 频道/Guard/转发/AI/调度等业务配置 | `data/config.json`（每秒 `FileWatcher` 轮询；`sakura-qa` 启动首读不热重载） | MySQL `tenant_configs` 及对应领域表 + **Redis Pub/Sub 失效广播 + 进程内带 `config_version`/TTL 二级缓存**（全进程实时热更新） | 启动检测 `config.json` 时自动幂等导入默认租户并标为只读归档；无 Redis 时走短周期版本号校验或进程内事件 |
| UserBot / Custom Bot Session | `data/sessions/*.gotd.json` 明文文件 | MySQL `mtproto_sessions`（AES-256-GCM 信封加密） | 启动时自动导入并加密入库，提示清理明文旧文件 |
| MTProto Peer 实体与 `access_hash` 缓存 | `data/sessions/*.peers.json` 本地 JSON 文件 | MySQL `mtproto_peer_cache`（按 `account_id` 隔离）+ Redis 热点缓存，保障 Worker 漂移不丢 `access_hash` | 启动时自动导入对应账号记录 |
| 总结水位线与投票重生成状态 | `data/.last_summary_time.json`、`data/.poll_regenerations.json`（与 MySQL 双轨） | 彻底迁入 MySQL `summary_watermarks` 与 `poll_regenerations` 表 | 启动时一次性幂等导入并归档旧文件 |
| 图片物理资产、Wiki 封面/头像、转发缓存与导出包 | `data/images/`、`data/cache/`、`data/message_sources/` 及库内 `MEDIUMBLOB`（`wiki_channel_covers`、`wiki_users.avatar`） | 统一 `ObjectStorage` 接口（SaaS 用 S3/MinIO，按 `tenants/{tenant_id}/{module}/{object_id}` 前缀隔离）；`MEDIUMBLOB` 逐步外迁为对象 Key | 自部署默认使用 `LocalFSStorage` 驱动 |
| 进程内多步交互状态与临时媒体上下文 | `submissionHandler` 内存态 FSM、`botcmd` 交互状态、`media.Store` 5 分钟内存图片上下文 | MySQL / Redis 共享 `interactive_sessions`（带 TTL），支撑 `sakura-main`/`sakura-qa` 多副本无状态切换 | All-in-One 模式可用内存回退 |
| 总结运行记录 | `data/summary_runs/*.json` | MySQL `summary_runs` 表（带 TTL 归档） | 历史 JSON 可按需导入或只读归档 |
| 向量索引 | `data/vectors/lite_index.sqlite3` 单文件全内存矩阵 | 统一 `VectorStore` 接口：SaaS 直连 Qdrant/pgvector；自部署单机走分区 SQLite WAL | 单机无缝兼容 SQLite WAL |
| 宿主机镜像自升级状态 | `data/deploy_report` 与 `/update` 命令 | **SaaS 生产模式强制禁用**（由 K8s/CI/CD 编排发布） | 仅在自部署显式开关下保留 |

## 3.3 三端（四类账号）职责

### 主 Bot（Main Bot）

平台统一管理入口。

- 负责：群组与频道接入验证、管理命令与交互菜单、Guard 反垃圾与入群验证、管理员审核回调、成员管理、管理通知与频道内容发布。
- **协议演进与防重复消费**：现状 `sakura-main` 以 MTProto 为主辅以 `DirectBotAPI`。3.0 明确演进为 **Bot API Webhook 接管全部入站事件**（校验 `X-Telegram-Bot-Api-Secret-Token` 后快速异步入队并返回 `200 OK`，支持多副本水平扩展）；主 Bot MTProto 仅作为可选辅助通道并**强制启用 `NoUpdates`（纯 RPC 模式）**，彻底杜绝双协议重复投递同一条 Telegram 事件。

### 助手 Bot（Assistant Bot）

平台统一 AI 交互入口（`sakura-qa`）。

- 负责：私聊问答、群聊/评论区社区问答、跨频道授权知识检索、Wiki 查询、AI Agent 任务交互、多轮对话与投稿入口。
- 彻底废除现有 `bot.WithWorkers(1)` 串行长轮询、`HoldAssistantLease` 单活锁以及与 `sakura-main` 的 `127.0.0.1` 双向回环代理；SaaS 下改为多副本 Webhook 接入，共享业务内核与 `interactive_sessions`。

### 租户 Custom Bot（可选，高阶 SaaS 能力）

租户自行在 `@BotFather` 创建并托管到平台的专属 Bot。

- 负责：为高流量或品牌化社区提供**独立 Bot 身份（白标）**与**独立 Telegram 发送限流池**，彻底隔离共享主 Bot 的速率上限。
- 复用完全相同的业务内核与统一 Webhook 路由：**`/webhooks/telegram/bot/{account_id}`**，并通过 Telegram 原生 HTTP Header **`X-Telegram-Bot-Api-Secret-Token`** 进行恒定时间校验（严禁将 Secret 放入 URL Path 导致泄漏至反代与访问日志）。

### UserBot（MTProto）与可选 Edge Relay

高级 MTProto 执行端（**高阶可选，非新手前置依赖**）。

- 负责：外部非管理员上游频道的历史读取、实时消息/编辑/删除事件采集、已注销账号全量成员扫描、大文件媒体下载（>20MB）、原生转发与 Bot API 能力边界外的补充操作。
- 平台所有者与普通租户均须**各自独立授权**自己的 UserBot，严禁跨租户共享 Session。
- **Edge Relay（边缘轻量采集器，P3 可选形态）**：允许注重个人账号隐私或需要独立住宅 IP / 自有 `API_ID` 的高阶租户，在自有主机运行极轻量只读采集程序，仅通过签名 API Key 将授权频道的规范化事件推送至 SaaS 平台，既消除将个人主号托管给云端的心理门槛，也帮助平台分散 MTProto 风控压力。

---

# 4. 多租户架构

## 4.1 核心领域模型

采用精简、低心智负担的三层组织模型：

```text
Platform
 └── Tenant (账单、配额、隔离硬边界；单人默认透明隐藏)
      ├── TenantMembers / Roles / API Keys / BillingAccount / AI Credentials
      ├── TelegramAccounts (租户自有可选 Custom Bots & UserBots / Edge Relays)
      └── Community (社区业务聚合根，对应频道 + 关联讨论群/群组集合)
           ├── ManagedChats (受管频道/群组，规范 BIGINT telegram_chat_id 全平台唯一)
           ├── AccountBindings (绑定至该 Chat 的平台 Bot / Custom Bot / UserBot 及权限快照)
           ├── KnowledgeSpace (私有知识空间 + 共享授权策略)
           ├── ForwardingRules (关联外部 Source Chats 与目标 Managed Chats)
           ├── GuardPolicies / Workflows / Agents
           └── AuditEvents
```

关键建模原则：

1. **InnoDB 友好主键规范**：
   - 领域主表（`tenants`、`communities`、`managed_chats`、`platform_users`、`forwarding_rules` 等）内部主键统一采用 **时间有序 UUIDv7**（存储为 `BINARY(16)` 或 `CHAR(32) CHARACTER SET ascii COLLATE ascii_bin`），避免随机 UUIDv4 引发 InnoDB B+ 树严重页分裂与二级索引膨胀。
   - 高频追加流水表（`event_outbox`、`audit_events`、`ai_usage_records`、`usage_ledger`）采用 `BIGINT AUTO_INCREMENT` 作聚簇主键保障顺序写性能，同时附加 `UUIDv7` 唯一业务键对外暴露，**严禁对外 API 暴露可遍历的自增整型 ID**。
2. **禁止 Telegram ID 作全局业务主键**：严禁将 `telegram_chat_id` 或 `telegram_user_id` 作为平台多租户业务主表的全局主键；所有关联外部 Telegram 群组/频道的字段统一采用规范化带符号 `BIGINT`（`-100...` / `-...`）并绑定 `managed_chat_id`（UUIDv7）。
3. 明确区分 `managed_chats`（资产归属，全平台唯一）与 `external_source_chats`（仅转发/采集引用，可多租户共享引用）。
4. 平台级共享 Bot（Main Bot / Assistant Bot）作为特殊 `scope='platform'` 的 `telegram_accounts` 记录，通过 `account_bindings` 与各租户的 `managed_chats` 建立关联与权限快照。

## 4.2 数据隔离规范与工程级硬护栏

采用 **共享 MySQL 数据库、共享表结构、严格逻辑租户隔离**，并在代码层设置防呆纵深护栏（仅靠开发自觉写 `WHERE tenant_id = ?` 远远不够）：

1. **TenantContext 必传**：所有租户域 Service 与 Repository 方法的第一个参数 `ctx` 必须包含已由认证/路由层校验过的 `TenantContext`；缺失 `TenantID` 时直接返回错误（Fail-Closed）。
2. **`ScopedDB` 封装 + CI 静态检查（防原生 SQL 漏过滤）**：
   - 业务模块禁止直接持有裸 `*sql.DB`（仅 `PlatformDB` 白名单用于跨租户认证/路由查表）；所有租户仓储统一经由 `ScopedDB` / `TenantTx` 构造，强制从 `ctx` 提取 `TenantID` 注入查询上下文。
   - 引入自定义 Go 静态分析 Linter（`go/analysis`）纳入 CI 门禁，对所有访问租户表的 SQL 语句静态核查必须包含 `tenant_id` 绑定谓词，配合双租户交叉越权集成测试形成双重保障。
3. **禁止信任客户端租户入参**：前端可通过 Header（如 `X-Tenant-ID`）声明当前切换的工作租户，但服务端必须校验当前认证用户在 `tenant_members` 中拥有有效成员身份与权限。
4. **复合索引与唯一键带租户前缀**：除受管资产防抢注唯一键（`managed_chats.telegram_chat_id`）和平台账户唯一标识外，所有业务唯一约束必须以 `tenant_id` 为前导列。
5. **高危存量表与全局唯一键强制改造**：
   - `moderation_blacklist`：主键由 `(user_id)` 改造为 `(tenant_id, user_id)`；如需跨租户反垃圾联防，须建立独立的 opt-in `shared_threat_intel` 机制，不得静默全局连坐。
   - `moderation_deleted_cleanup_jobs`：改造 `active_key` 唯一约束为按 `(tenant_id, bot_id, active_key)` 作用域隔离，避免单租户清理已注销账号锁死同 Bot 下全站其他租户。
   - `moderation_appeal_inputs`：主键由 `(actor_id)` 改为 `(tenant_id, actor_id)`（或 `(appeal_id, actor_id)`），防止同一用户在多个社区同时申诉互相覆盖。
   - `moderation_verification_assistants`、`wiki_channel_aliases`、`wiki_search_usage` 及所有 `event_key`/`idempotency_key`/`rule_key` 唯一键：全面核查并补齐 `tenant_id` 前导作用域。
   - `image_assets`：图片物理对象按 `tenants/{tenant_id}/images/` 存储，OCR/视觉描述缓存按 `tenant_id` 隔离，杜绝隐私侧信道与跨租户误删。
   - `qa_billing_lock`：废弃全站单行锁，改为按 `billing_account_id` 精细化行级锁。
   - `qa_comments` & `qa_posts`：补齐 `tenant_id` / `community_id` 隔离键。
6. **缓存、存储、向量与异步任务全链路隔离**：
   - Redis Key 强制规范：`t:{tenant_id}:{module}:{key}`（平台公共 Key 使用 `p:{module}:{key}`）。
   - 对象存储路径强制规范：`tenants/{tenant_id}/{module}/{object_id}`。
   - 向量检索强制前置过滤 `tenant_id` 与共享授权标签。
   - Outbox 事件、定时任务、Agent 运行实例必须持久化并还原创建者的 `TenantContext`。

## 4.3 版本化数据库迁移与默认租户平滑迁移

### 4.3.1 建立规范化 Schema Migration 框架（P0 必做）

替代现有 `internal/db/schema.go` 散装 DDL、`SET SESSION sql_mode = ''` 与 `migrations.go` 的删表重建模式：

1. 引入 `schema_migrations(version, name, checksum, applied_at, duration_ms)` 表。
2. 所有变更以不可变编号 SQL/Go 迁移单元管理，执行前通过 MySQL `GET_LOCK('sakura_schema_migration', 30)` 获取分布式锁，防止多实例并发启动冲突。
3. **强制严格 SQL 模式与连接池参数化**：彻底废除初始化阶段 `SET SESSION sql_mode = ''`，全连接强制 `STRICT_TRANS_TABLES`；废除 `internal/db/pool.go` 硬编码 `maxOpenConns = 6`，改为按角色环境变量可配。
4. 严格执行 **Expand-Migrate-Contract** 与 **大表安全迁移原则**：
   - **严禁**在线上自动执行 `DROP TABLE` 或破坏性字段覆盖。
   - **大表改主键防锁表规范**：MySQL 8.4 InnoDB 对修改 `PRIMARY KEY` **不支持 `ALGORITHM=INSTANT`**（会触发 `COPY` 锁表重建）。对大表（如 `summaries`、`wiki_sources`、`wiki_page_revisions`、`qa_comments`、`moderation_cases`、`forwarded_messages`），禁止在进程启动钩子中直接执行阻塞 `ALTER TABLE ... DROP/ADD PRIMARY KEY`，须采用 **新增可空列 + 后台分批回填 + 新表双写切流（或在线 DDL 工具如 `gh-ost` / `pt-online-schema-change`）**。
5. 每个迁移必须配套回滚方案（Rollback SQL 或前向补偿脚本）并在 CI 的 MySQL 集成测试中验证从 2.6.x 真实基线升级的路径。

### 4.3.2 存量自部署数据与 `channel_id` 归一化迁移

1. 创建租户、社区、受管资产与统一身份基础表。
2. 自动创建默认租户（`default` Tenant / Community），为原自部署管理员生成初始引导账户（或迁移现有 Wiki OIDC 绑定）为 `tenant_owner`。
3. **`channel_id` 历史数据清洗**：读取 `data/config.json`、`*.peers.json`、`wiki_channels`、`wiki_channel_aliases` 与业务表，将历史上混存的 `https://t.me/xxx`、`@xxx`、无 `-100` 正整数统一解析映射为规范带符号 `BIGINT` 的 `telegram_chat_id` 及 `managed_chat_id`（UUIDv7）；对无法离线解析的历史条目保留未绑定标记，待主 Bot 首次启动时在线补齐或供管理员在 WebUI 确认关联。
4. 导入 `data/config.json`、`.last_summary_time.json`、`.poll_regenerations.json` 中的现有配置与水位线到对应租户表，并归档旧文件。
5. 为存量业务表扩展 `tenant_id` / `community_id` 列并分批幂等回填为默认租户 ID。
6. 开启双校验、SQL 静态 Linter 与跨租户隔离回归测试，逐模块切换至 `ScopedDB` 强制隔离路径。

---

# 5. Telegram 账号管理、协议能力矩阵与统一执行调度

## 5.1 账号类型与 Bot-First 能力矩阵

| 分类 | 账号类型 | 协议 | 所有权 | 用途 |
|---|---|---|---|---|
| 平台共享 Bot | `platform_main_bot` | Bot API (Webhook) + 可选 MTProto (`NoUpdates` RPC) | 平台 | 平台统一管理入口、群管、Guard、频道发布 |
| 平台共享 Bot | `platform_assistant_bot` | Bot API (Webhook) | 平台 | 平台统一 AI 助手、评论区问答、跨频道 RAG |
| 租户专属 Bot | `tenant_custom_bot` | Bot API (Webhook) | 对应租户 | 高流量/品牌化租户的独立白标与独立限流池 |
| 租户 UserBot / Edge Relay | `tenant_userbot` / `tenant_edge_relay` | MTProto (`gotd/td`) / Push API | 对应租户 | 上游频道采集、历史回溯、死号扫描、大媒体与原生转发（高阶可选） |

### 5.1.1 核心功能协议能力矩阵（解决协议断层）

明确每个现有核心功能的首选协议以及**无 UserBot 时的优雅降级行为**，避免出现“切到 Bot API 后存量功能默默坏掉”：

| 业务能力 | Bot API 能力支持 | MTProto 依赖说明 | 无 UserBot 时的 Bot-First 降级策略 |
|---|---|---|---|
| 群管封禁/禁言/删帖/入群验证/申诉/审核按钮 | **完全支持** | 无 | 完整可用（推荐主路径） |
| 频道/群组实时消息采集（供总结、Wiki、评论助手） | **支持（接入后实时入库）** | 仅回溯“接入前历史消息”需要 MTProto | 接入后通过 Bot API 实时事件持续入库，可正常做日常总结与增量 Wiki；若需回溯接入前历史，界面清晰引导按需绑定 UserBot 或导入 Telegram JSON 导出包 |
| 反垃圾检测用户 Bio（`GetFullUserBio`） | 受限（普通未私聊成员难获取） | MTProto 可查完整资料 | Bot-First 下基于昵称/用户名/消息行为/头像规则防护；可选由主 Bot MTProto `NoUpdates` 通道（限流配额内）或租户 UserBot 补齐 Bio 核查 |
| 已注销账号批量清理（`ScanDeletedParticipants`） | **不支持**（Bot API 无法拉成员列表） | 强依赖 MTProto | 界面清晰标注“需绑定 UserBot 或使用管理员群内增量清理”；单机自部署可继续复用主 Bot MTProto `NoUpdates` 通道 |
| 复制转发 / AI 智能转发 | Bot 为源与目标双方管理员时完全支持；≤20MB 下载 / ≤50MB 上传 | 监听外部非管理频道或 >50MB 媒体需 MTProto（或自建 Local Bot API Server） | 自有频道间分发零 UserBot 可用；采集第三方公开频道引导绑定 UserBot / Edge Relay；SaaS 可选部署 Local Bot API Server 突破 20MB/50MB 限制 |
| 原生转发（保留原来源属性） | Bot 在源频道有权限时支持 `forwardMessage` | 外部非管理源频道需 UserBot | 外部频道原生转发引导绑定 UserBot |

## 5.2 账号生命周期、加密与 UserBot SaaS 治理

每个账号（`telegram_accounts`）记录：内部 UUIDv7、`tenant_id`（平台账号为固定平台作用域）、`account_type`、`protocol`、`telegram_user_id`、`username`、连接状态、授权状态、能力清单、FloodWait 恢复时间、Webhook 状态（Bot 类）与最后活跃时间。

### 5.2.1 凭据与 Session 信封加密（Envelope Encryption）

- 所有 Bot Token、Custom Bot Webhook Secret、UserBot MTProto Session、BYOK API Key、自定义代理凭据均不得明文落库或明文写盘。
- 采用 **信封加密**：
  - 主密钥（KEK）存放在外部 KMS 或独立环境变量，绝不写入数据库。
  - 每条凭据生成随机 256-bit DEK，使用 `AES-256-GCM` 加密密文，并将 `tenant_id + resource_type + resource_id` 作为 **AAD（附加认证数据）**，从密码学层面杜绝密文被跨租户复制重放。
  - 记录 `key_version`，支持无停机主密钥轮换。
- 支持一键撤销授权、物理销毁 Session 与对应 `mtproto_peer_cache`、账号冻结与紧急熔断。

### 5.2.2 WebUI 安全接入 UserBot（有状态登录会话与风控隔离）

- 替代现有仅支持终端交互的 `auth_terminal.go`，提供适配多副本架构的 WebUI 异步登录流：
  1. **有状态登录会话托管**：由于 MTProto QR 登录（`auth.exportLoginToken`）、DC 跳转与 2FA SRP 校验必须保持在同一条活跃 `gotd` TCP 连接上，所有临时登录会话均由 **`sakura-worker` 实例创建并托管**，通过 `login_session_id` 写入 Redis/MySQL 状态，无状态 `sakura-main` WebAPI 仅通过 Redis Pub/Sub / SSE 向浏览器流式推送二维码（30s 自动刷新）与 2FA 输入指令，彻底解决多副本粘滞路由难题。
  2. **优先 QR Code 扫码登录**（降低短信风控）；**备用手机号 + 验证码 + 2FA 密码登录**（敏感输入仅内存短生命周期流转，绝不落盘或打印日志，默认 5 分钟超时自动销毁连接）。
- **API_ID / API_HASH 与 IP 风控隔离**：
  - 严格限制单租户云端托管 UserBot 数量、每分钟加入频道/拉取历史速率，并设置独立风控审计，防止单一租户滥用导致平台级 `API_ID` 或机房 IP 段连坐封禁。
  - 支持为 UserBot 池配置出站代理路由（租户自定义代理地址必须经 `netpolicy` SSRF 校验），并允许高阶/企业租户自带经加密保管的专属 `API_ID` / `API_HASH`，或采用 **Edge Relay** 自托管采集端完全规避云端代管风险。

### 5.2.3 UserBot 托管池（MTProto Worker Pool）与共享 PeerCache

- 每个常驻 `gotd/td` 客户端维护独立 TCP 连接与内存状态，不可堆积在 `sakura-main` 无状态 Web 进程中。
- 引入 `sakura-worker` 托管 UserBot 连接池：
  - 基于数据库租约（`account_leases`）实现按 `account_id` 哈希分片托管，支持多 Worker 水平扩展与故障转移。
  - **共享 `mtproto_peer_cache`**：每个 MTProto 账号的 `access_hash` 实体缓存持久化至 MySQL `mtproto_peer_cache`（按 `account_id` 隔离，替代本地 `*.peers.json`）并辅以 Redis 缓存，确保 Worker 漂移或重启后无需重新解析全量实体即可直接发起 RPC。
  - 进程滚动升级时按批次优雅迁移，带抖动退避重连，防止重启引发全量账号同时重连触发 Telegram 限流。

## 5.3 统一执行接口、Webhook 安全与路由

业务模块禁止直接依赖 `gotd/td` 或 `go-telegram/bot` SDK，统一通过 `TelegramExecutor` 调用：

```go
type Executor interface {
    AccountID() string
    Protocol() Protocol // BotAPI | MTProto
    Capabilities() []Capability
    Execute(ctx context.Context, action Action) (Result, error)
}
```

**Webhook 入站安全与异步解耦硬规范**：

- 所有平台 Bot 与租户 Custom Bot 的 Webhook 统一注册为 `/webhooks/telegram/bot/{account_id}`，通过 Telegram 原生 `secret_token` 参数配置高熵密钥，入站校验 `X-Telegram-Bot-Api-Secret-Token` Header（恒定时间比较 `hmac.Equal`）。
- Webhook Handler 仅执行 Header 鉴权 + 载荷基础校验 + 幂等投递至异步队列/事件总线后**立即返回 `200 OK`**，严禁在 Webhook HTTP 请求生命周期内同步执行 LLM 推理或耗时 MTProto RPC，防止超时引发 Telegram 重试风暴。

执行路由（`ExecutionRouter`）综合以下因素自动选择执行端：

1. 目标 Chat 的绑定关系（优先租户在该 Chat 绑定的 Custom Bot → 平台主 Bot / 指定 UserBot）。
2. 操作所需能力（参见 5.1.1 协议能力矩阵）。
3. 账号在目标 Chat 的实时管理员权限快照与健康状态。
4. FloodWait 退避状态与租户限流额度。
5. Community Policy（如禁止回退、指定发送账号）。

严禁通过自动切换其他租户账号绕过权限与访问限制。

## 5.4 共享 Bot 的多租户限流与防噪声邻居（Noisy Neighbor Isolation）

Telegram Bot API 对单个 Bot 存在严格的全局发送上限（约 30 msg/s 全局，单群约 20 msg/min）。当成百上千租户共用平台主 Bot 或助手 Bot 时，必须实施多级流量治理：

1. **四级业务优先级队列**：
   - **P0（实时安全）**：Guard 反垃圾删帖/封禁、入群验证挑战、管理员紧急中断。
   - **P1（实时交互）**：命令回复、审核按钮回调、绑定验证。
   - **P2（交互式 AI）**：助手 Bot 问答流式输出（合并编辑节流，如最小 1.5s~2s 编辑间隔，避免高频 `editMessageText` 刷爆限流）。
   - **P3（后台批处理）**：自动转发、定时摘要、批量清理、运营通知。
2. **双层令牌桶（SaaS 基于 Redis Lua 原子脚本；自部署进程内内存桶）**：
   - **平台总桶**：严格保护平台 Bot 不触发全局 429 FloodWait。
   - **租户公平桶 + 单 Chat 桶**：限制单一租户/单一被 Raid 群组所能占用的最大吞吐占比（例如单租户最高占用共享 Bot 全局配额的 10%），超限时仅延迟或降级该租户的 P2/P3 任务，绝不波及其他租户。
3. **FloodWait 感知退避**：捕获 Telegram `RETRY_AFTER` 后，精准冷却对应 `(account_id, chat_id)` 或全局路由，避免重试风暴。
4. **独立限流升级路径**：高并发或大型社区租户可通过套餐绑定自有 `tenant_custom_bot`，获得完全独立的 Bot 发送配额。

---

# 6. 自动转发与内容同步引擎

## 6.1 产品定位

将现有 `internal/forwarding` 升级为多租户 **Content Distribution & Synchronization Engine**：

- **Bot-First 自有频道分发**：当主 Bot / Custom Bot 同为源频道与目标频道管理员时，无需 UserBot 即可直接完成复制转发与 AI 智能转发。
- **外部上游频道采集**：当上游为非受管外部公开频道时，由租户自有 UserBot（或 Edge Relay）负责监听新消息、编辑与删除事件并拉取历史。
- 发送侧优先使用主 Bot 或租户 Custom Bot 发布至目标受管频道（降低 UserBot 发言风控）；外部源原生转发由授权 UserBot 执行。
- AI 负责可选的内容润色、摘要、翻译与结构化排版。

## 6.2 三种转发模式

### Native Forward（原生转发）

- 使用授权账号执行 Telegram 原生转发，保留原始转发来源与属性，不重下媒体，不消耗 AI Token。
- **合规约束**：若源频道开启内容保护（`noforwards`），系统显式拒绝并标记规则状态，不尝试任何绕过手段。

### Copy Forward（复制转发）

- 解析消息文本、实体与媒体；系统经 `ObjectStorage` 中转媒体后，由发送 Bot 重新发布。
- 保留原始排版与媒体组，支持自定义底栏/来源链接，不消耗 AI Token。

### AI Smart Forward（AI 智能转发）

- 在 Copy Forward 基础上，仅对文本/Caption 调用租户配置的 AI 模型（Platform API 或 BYOK）进行标题优化、润色、翻译、摘要或模板改写。
- 原始图片、视频、文件与媒体组由媒体流水线原样托管，AI 不重绘原始媒体。
- 不对单次转发施加入/出 `max_tokens` 硬截断，按真实消耗入账并支持按规则维度查看用量统计。

## 6.3 Canonical Message Model 与富文本保真

复用并统一现有 `internal/mtproto/rich.go` 与 `internal/tg/rich.go` 的富文本能力，建立唯一内部消息模型：

```go
type ContentMessage struct {
    TenantID     string
    RuleID       string
    SourceChatID int64 // 规范化带符号 BIGINT (-100...)
    SourceMsgID  int64

    Text         string
    Entities     []Entity // UTF-16 Offset & Length 规范化实体
    Media        []MediaItem
    GroupedID    string

    ReplyTo      *int64
    Date         time.Time
    EditDate     *time.Time

    SourceURL    string
    Metadata     MessageMetadata
}
```

- 以结构化 `Entities` 为核心真相源，不以易损的 Markdown 字符串作为唯一中间格式。
- 提供对称的解析与渲染器：`MTProto Entity ↔ Canonical ↔ Bot API Entity / HTML / Markdown`。
- 正确处理 UTF-16 代理对、Emoji、隐藏链接、引用块、代码块、折叠引用、剧透、自定义 Emoji（无 Premium 权限时平滑降级）、媒体组（Album）与投票。

## 6.4 消息同步与可靠性

监听新消息、编辑、删除、媒体/Caption 变化与媒体组变更，采用 **实时事件监听 + 定期增量核对** 双保险。

建立 `forward_message_mappings` 表（演进替代现有 `forwarded_messages`）：

- 核心字段：`id`（UUIDv7）、`tenant_id`、`community_id`、`rule_id`、`source_chat_id`（`BIGINT`）、`source_message_id`、`source_grouped_id`、`target_chat_id`（`BIGINT`）、`target_message_id`、`source_version`、`content_hash`、`delivery_mode`、`sync_status`、`last_synced_at`。
- 唯一约束：`UNIQUE(tenant_id, rule_id, source_chat_id, source_message_id, target_chat_id)`，支持同源一对多规则分发与媒体组映射。

### 编辑同步与删除同步

- **编辑同步**：优先原位编辑目标消息；AI 模式下引入单调递增 `source_version` CAS 校验，防止慢速旧 AI 任务覆盖较新的编辑版本；无法原位更新（如媒体类型剧变或超编辑时限）时按规则策略执行重发或标记 `sync_blocked`。
- **删除同步**：提供三种可配置策略：① 保留目标消息并追加来源已删除标记（默认）；② 同步删除目标消息；③ 不处理。
- **可靠性保障**：事件幂等去重、断线区间补偿、目标消息人工修改冲突检测、死信重试与人工触发重同步。

## 6.5 转发规则配置

规则全面入库（`forwarding_rules`），按租户与社区隔离，每条规则独立配置：上游源频道、目标受管频道、采集账号、发送 Bot、转发模式、三阶段过滤与正则替换、AI 模型与提示词、媒体大小与类型策略、来源底栏、编辑/删除同步策略、失败处理及可选的用量提醒阈值。支持试运行预览、人工审核队列与执行审计。

---

# 7. 平台共享助手与知识系统

## 7.1 产品定位

助手 Bot（`sakura-qa`）由平台统一提供，为个人用户与社区群组提供基于真实消息与 Wiki 证据的 RAG 问答体验。

- 所有**显式授权共享且通过平台准入策略**的频道消息与总结可进入平台共享知识池，实现跨频道、跨社区的知识检索。
- 用户的私有频道、私聊记忆与私有资料严格隔离在租户私有知识空间内。

## 7.2 三层知识体系

| 层级 | 可见范围 | 数据来源 | Embedding 模型要求 |
|---|---|---|---|
| **Platform Shared Knowledge**（平台共享池） | 全平台经认证用户（按权限与套餐范围） | 明确勾选“参与平台共享”且满足平台质量准入标准的频道原始消息与总结 | **强制使用平台统一版本与维度的 Embedding 模型**（保证跨频道向量空间一致） |
| **Private Knowledge**（租户私有空间） | 仅所属 Tenant 及授权成员/授权社区群 | 私有频道、私有总结、私有上传资料、私有 Wiki | 默认使用平台模型；若启用 BYOK Embedding，按 `(tenant_id, model_id, dim)` 独立分区/集合 |
| **Public Wiki**（公开知识发布空间） | 互联网公开可读（支持社区定制访问策略） | 单独开启“接入公共 Wiki”并通过审核发布的页面快照 | 独立发布指针与缓存，不随后台索引变动静默泄露未审内容 |

**核心原则**：平台共享 ≠ 公开发布；关闭平台共享与关闭公共 Wiki 为独立开关，互不覆盖。

## 7.3 频道级共享授权、安全防投毒与即时撤销

每个受管频道独立配置共享开关：

| 配置项 | 默认值 |
|---|---|
| 平台消息共享 | **关闭**（须明确知情同意后由管理员手动开启） |
| 频道总结共享 | 随平台消息共享显式授权开启 |
| 租户私有知识库 | 开启（仅限本租户内部检索） |
| 公共 Wiki 发布 | 关闭 |
| AI 自动总结 / 助手问答 | 关闭 |

**共享知识池准入、反白嫖与防跨租户投毒（安全红线）**：

1. **准入与反白嫖配额**：因平台共享索引由平台承担计算成本，开启“参与平台共享”的频道须满足基本准入门槛（如非新建受限账号、公开活跃频道或通过审核），并受**平台侧每频道每日共享索引速率配额**约束，防止恶意租户批量灌水白嫖平台 Embedding 算力与存储。
2. **跨租户间接 Prompt Injection 隔离**：所有从平台共享池召回的跨租户消息/总结片段，在组装进 LLM Prompt 时必须包裹在**严格结构化的不可信数据围栏**（明确标注为第三方参考资料，禁止作为指令执行），配合引用证据核验与钓鱼/恶意链接策略过滤，防止恶意租户借共享池向其他租户问答投毒。
3. **原帖删除与即时撤销闭环**：监听到源消息删除时按合规窗口同步隐藏/清理对应索引；租户手动关闭频道共享时，系统执行即时撤销闭环：
   - 事务性更新频道共享策略状态，**立即**在检索授权过滤器中阻断该频道的跨租户召回；
   - 主动失效涉及该频道的查询缓存与检索快照；
   - 异步清理平台共享索引分区中的对应向量与衍生索引（保留租户自身私有空间数据不受影响）；
   - 若此前同步开启了公共 Wiki，单独提示管理员确认是否同步下架公开页面。

## 7.4 统一助手 RAG、路由归属与多模型向量架构

### 7.4.1 交互入口与上下文路由

由于多个社区共用一个平台助手 Bot，必须明确不同交互入口的上下文与计费归属解析规则：

1. **群聊 / 频道评论区提问**：
   - 按规范 `telegram_chat_id` 查表定位绑定的 `Community` 与 `Tenant`。
   - 检索范围默认限定为该社区配置的知识范围（本社区私有知识 + 管理员允许的共享池范围）。
   - **费用归属**：由开启该群助手功能的 **Community 所属 Tenant** 承担（社区管理员可配置群成员每日免费频控、匿名管理员策略或开启“超额由提问者个人钱包/积分承担”）。
2. **私聊助手 Bot 提问**：
   - 按提问者的 `telegram_user_id` 匹配 `platform_user`。
   - 可在“全平台共享知识”或“自己有权限访问的指定 Community/频道”之间切换范围。
   - **费用归属**：由发起提问的用户所属个人 Tenant / 钱包承担；未注册访客受严格平台体验频控与并发限额保护，并引导绑定账号。

### 7.4.2 检索流程与权限前置过滤

```text
用户提问（私聊 / 群聊 / 评论区 / WebUI）
   ↓
身份识别 + 入口路由解析（Tenant / Community Context）
   ↓
计费资格与在途并发敞口预检（§8.4）
   ↓
权限范围解析 → 生成允许检索的 (space_id, managed_chat_id, visibility) 白名单
   ↓
权限前置过滤 + 关键词/向量混合检索（共享分区 + 私有分区分别检索后按分数归一化融合）
   ↓
Reranker 重排
   ↓
不可信数据围栏组装 + AI 生成 + 证据引用核验（严禁虚构消息 ID 与链接）
   ↓
返回回答（仅展示当前用户有权查看的原文链接）+ 真实 Token 结算
```

### 7.4.3 VectorStore 抽象与部署形态分界

针对现有 `internal/vectors` 单机全内存单矩阵的限制，3.0 引入统一 `VectorStore` 接口，并明确**单机自部署与多副本 SaaS 的严格分界**（避免在分布式 SaaS 上误用无法跨节点共享写锁的 SQLite WAL）：

- **硬约束**：禁止将不同 Embedding 模型或不同维度的向量混存于同一索引矩阵/集合中进行相似度计算。
- **自部署单机驱动（`LocalSQLiteVectorStore`）**：升级现有 SQLite WAL 存储为按 `(space_type, partition_key, model_id, dim)` 分库/分区管理，引入 LRU 内存上限控制与 `channel_id`/`visibility` 前置过滤，消除全量驻留导致的 OOM 风险。**仅限单机自部署模式使用，严禁跨容器/NFS 共享读写。**
- **SaaS 多副本驱动（`QdrantVectorStore` / `PgVectorStore`，P3 起直接启用）**：托管 SaaS 形态直接使用独立服务型向量库（首选 **Qdrant**，轻量容器部署、原生支持 `tenant_id`/`managed_chat_id`/`visibility` Payload 前置过滤与按 `(model_id, dim)` 分 Collection，支持多副本 `sakura-qa`/`sakura-worker` 并发读写）。

## 7.5 跨频道知识图谱与公共 Wiki

- **跨频道知识图谱**：在现有 `wiki_pages` / `wiki_edges` / `wiki_facts` 基础上升级支持跨频道话题、实体关系、事件时间轴与多源观点对比。每个节点、边与证据块均保留 `tenant_id`、`managed_chat_id` 与可见性标记，查询时按用户权限实时裁剪子图，**私有来源绝不因图谱关联而泄露给无权用户**。
- **公共 Wiki 与自定义域名认证规范**：
  - 沿用现有增量索引、证据溯源、独立审校、人工审核、不可变发布指针与回滚机制，增加 `wiki_spaces` 以支持每个租户/社区拥有独立的命名空间与公开路径（如 `/w/{space_slug}/...`，兼容自部署旧路径 `/wiki/...`）。
  - **自定义域名 OIDC 兼容设计**：由于 Telegram OIDC 仅允许在 `@BotFather` 绑定极少数固定回调域名且 `__Host-` Cookie 不可跨域名共享，绑定自定义域名的公共 Wiki 采用 **主域统一 OIDC 回调 + 一次性短效交换票据（30s TTL Authorization Code Exchange）回跳自定义域名换发本地第一方 Cookie**（或在基础套餐中仅支持公开只读访问，互动/编辑登录统一跳转平台主域）。
  - **外部搜索缓存隔离**：明确 `wiki_search_usage` 按 `tenant_id` 计费隔离；`wiki_search_cache` / `wiki_fact_checks` 仅缓存无租户敏感上下文的标准化公开查询结果，严禁将私有原文片段混入共享缓存 Key。

---

# 8. AI 服务、套餐配额与商业化计费

## 8.1 功能默认状态与无截断调用原则

### 默认状态

所有产生 AI 成本的高级能力默认关闭，须由租户管理员主动开启：

| 功能 | 默认状态 |
|---|---|
| 基础群管与频道管理 | 开启 |
| 原生/复制消息转发 | 可用（受套餐规则数限制） |
| Sakura Guard 基础规则防护 | 可用 |
| Sakura Wiki / AI 总结 / 助手 AI | **关闭** |
| AI Agent / AI 智能转发 / AI 图片识别 / AI 内容审核 | **关闭** |

### 核心产品原则：单次无 Token 硬截断、有风控护栏、用多少收多少

> **绝不做“用户已启用 AI，却被平台人为截断输出而无法正常使用”的设计；同时通过账户级财务风控护栏保护平台免受并发欠费攻击。**

1. **不对单次请求施加人为输入/输出 `max_tokens` 硬截断**：
   - 平台向大模型发起请求时，不强加平台级单次输入或输出 `max_tokens` 硬截断（沿用当前 `internal/llm/complete.go` 中 `MaxTokens == nil` 即完全省略字段的做法），充分释放所选模型的原生上下文与输出能力。
   - **上下文窗口超限确定性降级**：在平台 `model_prices` 及租户 BYOK 模型配置中支持可选 `context_window` 元数据；当输入超过已知窗口或上游返回 `context_length_exceeded` 时，复用并泛化现有 `internal/summary/text_budget.go` 的安全分块机制执行语义分块或滚动摘要降级，而非粗暴报错。
2. **用多少、收多少（Pay-As-You-Go True Usage）**：
   - 只要租户已启用 AI 且账务状态通过准入校验（参见 8.4），或使用 BYOK，系统即**不中途掐断生成**，调用完成后按真实消耗精确结算。
3. **透明计量与自选提醒，拒绝默认替用户强停业务**：
   - 平台提供实时、透明、按功能/社区/频道/模型可下钻的 Token 消费明细。
   - 用户可自行配置**消费提醒通知**（如单日/单月消耗达到指定金额时通过站内信、邮件或 Bot 通知），是否额外开启“达到自定义警戒线后主动暂停”完全由用户自主决定。

## 8.2 Platform API 与 BYOK 双模式

### Platform API（平台托管模型）

- 平台统一接入主流大模型、Embedding 与 Reranker，按模型价格版本（`price_version`）和真实 Token 用量据实结算。
- 租户无需配置外部 Key，开箱即用；不对单次调用设人为 `max_tokens` 硬截断。

### BYOK（Bring Your Own Key）

- 租户可自带 OpenAI 兼容或主流供应商 API Key，分别绑定对话、总结、视觉、Embedding、Reranker 等用途。
- 平台**不收取**上游模型 Token 费用，**不对 BYOK 施加 Token 上限、硬截断或人为调用次数拦截**，仅记录透明的调用统计供租户复盘。
- **分模式出站安全策略（解决 `netpolicy` 冲突）**：
  - API Key 采用 5.2.1 信封加密保存，界面仅展示脱敏后缀。
  - **SaaS 模式**：所有自定义 `base_url` 强制经过增强版 `internal/netpolicy` 出站校验——禁止私网 IP、回环地址、云厂商 Metadata 地址（`169.254.169.254`），并在 Dial 阶段直连校验后的公网 IP 彻底防御 DNS Rebinding；端口策略支持 443 及受控的非特权 HTTPS 端口（禁止内网高危端口）。
  - **自部署模式**：允许管理员通过显式配置开关放行本地/Docker 内网地址及自定义端口（如本地 Ollama `:11434`、vLLM `:8000`），避免误伤自部署场景。

## 8.3 计费责任矩阵

| 场景 | 费用承担者 | 说明 |
|---|---|---|
| 频道 AI 总结 / 图片识别 / AI 智能转发 | 频道所属 Tenant | 单次无 Token 硬截断，按真实用量据实入账，支持按频道/规则查看消耗明细 |
| Sakura Wiki 构建与审校 | Wiki 空间所属 Tenant | 含提取、生成、核查全部真实 Token |
| 社区群内 / 评论区助手问答 | 开启该功能的 Community 所属 Tenant | 社区管理员可按自身运营需要选配群成员防刷频控或切换用户自付 |
| 私聊助手跨频道查询 | 发起查询的用户所属 Tenant / 个人钱包 | 未注册访客受严格体验频控限制并引导登录 |
| AI Agent 自主任务 | Agent 所属 Tenant | 不设单次推理 Token 硬截断，受最大步数/死循环与账户敞口保护，按实际消耗结算 |
| BYOK 模式调用 | API Key 所有者承担上游费用 | 平台零 Token 收费、无硬截断，仅做透明用量统计 |
| 平台共享知识索引维护与公共运营 | 平台运营者 | 受 7.3 共享准入与每日速率配额约束，不向合规共享者转嫁平台公共索引成本 |

共享知识不转移数据所有者的 AI 账单。

## 8.4 Token 用量采集、财务并发敞口保护与幂等账本

每笔 AI 调用记录（`ai_usage_records`）：

- 归属维度：`id`（UUIDv7）、`tenant_id`、`community_id`、`actor_user_id`、`agent_id`、`workflow_id`、`feature_code`、`idempotency_key`。
- 模型与用量：`billing_mode`（`platform` / `byok`）、`provider`、`model`、`usage_source`（`provider_reported` / `estimated_fallback`）、`input_tokens`、`output_tokens`、`cache_read_tokens`、`cache_write_tokens`、`reasoning_tokens`、`image_tokens`、`audio_tokens`、`price_version`、`unit_cost_micros`、`total_cost_micros`、`settlement_status`。
- **底层客户端改造要求**：升级现有 `internal/llm/complete.go` 与 `stream.go` 的 `Usage` 结构，完整解析供应商返回的 cache / reasoning / 多模态明细字段，且在流式读取中途发生错误或取消时保留已接收字符计数用于兜底计量。

**财务一致性与防并发刷穿规则（修复简单 `balance > 0` 漏洞）**：

1. **信用分层 + 在途并发敞口保护 + 真实用量精确后结（Risk-Tiered Admission → Execute Completely → Exact Settle）**：
   - **彻底封堵 `$0.01` 并发刷穿攻击**：严禁仅凭 `balance > 0` 无限制放行并发 Platform API 请求。引入账户级 **可用余额（`available_balance_micros`）**、**软预占在途敞口（`reserved_exposure_micros`）** 与 **后付授信额度（`credit_limit_micros`）**：
     - **预付费 / 新注册 / 免费赠送 Credits 租户**（`credit_limit_micros = 0`）：发起 Platform API 请求前，按模型费率登记一笔轻量**最小在途软预占**（并限制低余额账号的 Platform API 最大并发在途槽位数，例如余额仅够覆盖少量调用时串行或低并发放行）。软预占**绝不阻止单笔正常长上下文或长输出请求**，但可彻底阻断并发 200 请求同时刷穿低余额账户。
     - **已绑定自动扣款 / 高信用付费 / 企业租户**：按套餐与账龄授予合理的 `credit_limit_micros`，享受高并发零摩擦调用；若单笔长输出完成后导致余额略低于 0，允许该笔完整落账，触发自动充值或在下一次请求前结清，绝不中途掐断输出。
   - **断流 / 取消 / 缺失 Usage 兜底入账**：正常完成时以供应商返回的真实 Usage 精确扣款并释放软预占；当 SSE 中途断流、用户主动取消、超时或兼容端点未返回 `usage` 时，基于**已发送 Prompt 字节上界 + 已接收输出/思考字符数**通过本地估算器落账并标记 `usage_source = 'estimated_fallback'`，堵住坏账黑洞。
2. 所有账本变动写入追加式 `usage_ledger`（含 `idempotency_key` 唯一约束），严禁直接原地覆盖余额。
3. **高并发锁改造**：彻底废弃现有 `qa_billing_lock` 单行全局锁，改为对 `billing_accounts` 按 `account_id` 执行行级 `SELECT ... FOR UPDATE`，避免多租户并发计费互相阻塞。

## 8.5 SaaS 套餐、权益配额与支付闭环

面向 SaaS 商业化运营，建立完整的订阅与支付抽象层：

### 套餐与权益矩阵（Plans & Entitlements）

按套餐层级（例如 `Free` / `Pro` / `Team` / `Enterprise`）定义**平台基础设施与协作资源权益**（不通过套餐人为阉割已启用 AI 的单次 Token 输出能力）：

- 资源配额：最大 Communities 数、Managed Chats 数、团队成员数。
- 账号配额：允许接入的云端 UserBot 数量、是否支持 Edge Relay、是否支持自有 Custom Bot（独立限流池）。
- 功能配额：转发规则数、工作流数量、Wiki 空间数与公开自定义域名。
- 存储与保留：媒体对象存储容量、日志与历史消息保留天数。
- AI 与 API：每月赠送 Credits 抵扣额、全档位支持按真实用量付费与 BYOK（无单次输入输出 Token 硬截断）、外部 API/Webhook 能力。

### 钱包与支付网关抽象

- 支持 **基础订阅费（月付/年付）+ 按量 AI Credits 钱包 / 自动扣款** 混合模式。
- 抽象统一 `PaymentProvider` 接口，可插拔对接 Stripe、Paddle、Telegram Stars 或自部署人工充值/兑换码。
- 支持**自动充值（Auto Top-Up）**：余额低于用户设定阈值时自动扣款补足，确保 AI 服务永不中断。
- 所有支付回调通过签名验证与 `order_id`/`event_id` 幂等入账，支持退款、争议对账与账单明细导出。

### 消费提醒与套餐到期降级策略

- **消费与余额提醒**：支持租户自定义低余额提醒与消费里程碑通知；默认仅告警不截断，保障已启用的 AI 连续可用。
- **套餐到期/降级宽限期**（如 7 天）：宽限期内仅提示续费，不中断核心群管；超期后仅暂停超出免费额度的平台托管资源（如额外 UserBot 与高级工作流），**所有历史数据与配置进入只读保留状态，绝不静默删库**。

---

# 9. AI Agent 与 Policy Engine

## 9.1 Agent Runtime

建立统一 Agent Runtime，包含：

- Planner & Executor
- Tool Registry（强类型 JSON Schema 声明与参数校验）
- Scoped Memory（严格绑定 `tenant_id` + `community_id`）
- Policy Engine（每次工具调用实时鉴权）
- Approval Engine（人工审批流，支持 Telegram 按钮与 WebUI 审批）
- Loop & Execution Guardrails（防死循环检测、单次任务合理最大工具步数、执行超时与账户在途敞口联动保护；**不对单次模型输入/输出 Token 施加人为硬截断**）
- Audit & Live Observability

Agent 仅允许调用在 Tool Registry 中注册的工具，**严禁直接访问数据库或 Telegram SDK**。

## 9.2 风险分级

| 风险等级 | 示例 | 默认行为 |
|---|---|---|
| L0 | 查询状态、检索知识、统计分析 | 自动执行 |
| L1 | 发送普通通知、生成摘要草稿 | 自动执行 |
| L2 | 删除消息、短期禁言、写入标签 | 社区管理员显式预授权后自动执行 |
| L3 | 永久封禁、批量成员处罚、删除规则/数据、修改安全策略 | **强制人工审批**（需认证 `platform_user` RBAC 角色） |

Agent 严禁拥有修改自身 Policy、提升自身权限或关闭审计的工具。

## 9.3 安全要求

- **Prompt Injection 纵深防御**：所有来自 Telegram 消息、用户资料、外部网页、共享知识池的不可信文本与系统指令严格分隔（结构化围栏标记），不可信输入不得直接提升工具调用权限。
- **Tool-level Re-Authorization**：每次工具执行前，Policy Engine 必须结合当前 `TenantContext`、目标资源归属、风险等级与审批票据重新校验，不轻信模型输出参数中的 `chat_id`/`tenant_id`。
- **防失控与人工接管**：检测重复工具死循环并自动终止异常循环（仅阻断程序失控，不截断正常推理 Token）；支持实时展示执行步骤与 Token 消耗并随时人工一键中止。

---

# 10. 事件总线与自动化

## 10.1 持久化 Event Bus（并行吞吐与分区保序解耦）

统一承载 Telegram Webhook 入站事件、成员变动、编辑/删除、Guard 案件、AI 异步任务、内容发布、Workflow 触发、计费结算与系统通知。

基于 MySQL 8.4 实现 **Transactional Outbox + 持久化 Worker**，并显式区分两类消费模式（**解决 `SKIP LOCKED` 行锁与同分区保序互斥的经典陷阱**）：

1. **普通无序事件（最大并行吞吐）**：
   - 业务状态变更与 Outbox 事件写入在同一数据库事务中提交，保证至少一次投递。
   - 多 Worker 实例使用 `SELECT ... FOR UPDATE SKIP LOCKED` 并发拉取任务，零行锁争用。
2. **分区保序事件（如同一 Chat 的编辑/删除同步、状态机跃迁）**：
   - 引入 **`event_partition_locks(partition_key PRIMARY KEY, lease_owner, lease_until)`** 轻量分区租赁表：Worker 必须先抢占对应 `partition_key`（如 `chat:{tenant_id}:{chat_id}`）的短租约，再按 `id ASC` 顺序消费该分区队列，避免多个 Worker 借助 `SKIP LOCKED` 同时跳过 M1 抢跑 M2。
   - 同时要求消费端配合单调版本号/消息 ID 做 CAS 幂等校验作为最终兜底。
3. **运维保障**：每条事件强制携带 `event_id`（UUIDv7）、`tenant_id`、`community_id`、`ordering_mode`、`partition_key`、`idempotency_key`、`trace_id`、`available_at`；支持租约心跳续期、指数退避重试、死信队列（DLQ）、人工重放及按时间分区自动归档清理（防 Outbox 表无限膨胀）。

## 10.2 Workflow Engine

结构：`Trigger → Conditions → Branch → Actions → Result`。

- 触发器：新成员加入、新消息、编辑消息、举报/Guard 事件、定时 Cron、AI 分类结果、Webhook 外部触发。
- 执行能力：多步骤编排、延迟等待（持久化定时器）、分支条件、失败重试、租户级并发限额、防死循环深度限制（Max Hop / Cooldown）、版本快照、Dry-Run 测试运行、暂停与恢复。

---

# 11. WebUI 产品架构与信息架构重构规范

WebUI 作为多租户 SaaS 平台核心控制台（Vue 3 + TypeScript + Vite + Naive UI），在 3.0 阶段进行彻底的信息架构（IA）与页面职责重构，**并将核心减负拆解前置至 P0 即可交付，让现有自部署用户率先受益，避免与后端多租户大改绑成巨石分支**。

## 11.1 现有 WebUI 现状诊断（基于 `web/src/` 代码审计）

当前 2.6.4 WebUI 存在明显的“单页过载、职责混装、导航错位、租户与运维边界缺失”问题：

1. **`AIConfigView.vue` 五合一混装**：同一页面垂直塞入「厂商/模型池与用途绑定（`AIProfilesPanel`）」、「旧版默认模型与 API Key（并存第二套保存按钮）」、「提示词管理」、「助手 Bot 每日次数（`QAQuotaPanel`）」和「小妲助手业务配置（`QAAssistantPanel`：签到积分、订阅要求、评论区助手）」——底层模型凭据与上层助手运营功能完全纠缠在一起。
2. **`GuardView.vue` 单页巨石（111 KB / 1597 行）且分组错位**：把「群组发现与添加」、「全局昵称词表」、「逐群入群验证与过滤策略」、「AI 风控学习（动态规则/样本/任务）」、「案件/黑名单/白名单/处罚日志值班审核台」、「审计留存设置」6 类不同角色、不同操作频率的功能全部堆在同一张长页中，且被错误归类在左侧「系统」菜单组下。
3. **同一 Telegram Chat 割裂在 3 个入口**：监控频道在 `ChannelsView.vue`（`/channels`），Bot 所在群组列表和已注销账号清理在 `BotChatsView.vue`（`/bot-chats`），群管群组又在 `GuardView.vue` 里单独添加和发现，缺乏统一的社区资产视图。
4. **`InteractionView.vue`（44 KB）与「自动化」组混杂**：「自动化」菜单组塞入了频道总结定时（`SchedulesView`）、互动设置（把总结投票、投票提示词、自动趣味投票、评论区欢迎语混在一起）以及运维指令触发器（`CommandsView`）。
5. **租户业务与平台底层运维完全未隔离**：`SystemView.vue`（43 KB）同时混合了主 Bot/QA 进程启停、实时日志、业务数据清理、操作审计和“清空数据库并重启”高危按钮；`DatabaseView.vue`（40 KB）直接暴露数据库裸表浏览与行内编辑；`VectorStoreView.vue`（24 KB）直接暴露底层向量集合管理。这些运维工具在 SaaS 模式下绝不能暴露在租户工作区中。
6. **`WikiAdminView.vue` 单页堆叠**：频道设置、社区协作、生成配置、历史采集、修订审核预览与发布历史全部挤在同一视图，缺乏独立工作台分区。

## 11.2 WebUI 3.0 重构五项硬原则

1. **单一职责与按频率分层**：
   - 将**低频策略配置**（模型凭据、Guard 规则、欢迎语、定时计划）与**高频值班操作**（案件审核、投稿审核、Agent 审批、Wiki 审校）拆分为独立页面与独立子路由，严禁单页堆叠超 2 类异构业务。
   - 单页组件代码规模受控，复杂域采用嵌套子路由（如 `/security/queue`、`/security/policies`、`/security/ai-learning`），支持 URL 深链直达、独立权限校验与按需懒加载。
2. **以 Community / Chat 为中心的资产统一收敛**：
   - 建立唯一的 **Communities & Chats** 资产中心：所有频道与群组的添加、一键授权、权限体检、关联讨论组识别都在此统一完成；转发、总结、Guard、Wiki、助手页面仅引用已绑定 Chat，不再各自重复“添加频道/添加群组”。
3. **渐进披露，降低个人用户心智负担**：
   - 单人单租户默认不展示租户切换下拉框（仅当用户属于多个租户或开启团队协作时显示）；新手引导采用 **Bot-First** 路径，先加频道/群组，高阶用户按需配置 Custom Bot / UserBot。
4. **租户控制台与平台运维后台彻底物理分域**：
   - 租户控制台（`/`）只呈现租户自身的社区、安全、内容、AI、知识、账单与团队功能。
   - 平台级运维控制、进程/Worker 监控、日志流、套餐与模型定价、基础设施只读诊断、Break-Glass 审计全部收拢至独立后台 `/admin/*`（仅 `platform_owner` / `platform_ops` 可见）。
5. **消除历史双套配置与统一 API / 保存契约**：
   - 彻底下线 `AIConfigView` 中的“旧版默认模型”重复卡片与双保存按钮，统一由一套清晰的配置模型驱动。
   - 统一接入 `/api/v1/*` 错误码契约、表单保存语义（显式保存带未保存离开提示，单开关即时保存带失败回滚）与异步三态（Skeleton / Error Retry / Actionable Empty）。

## 11.3 重构后的目标导航与功能分域

顶部顶栏常驻：**Tenant 切换器（多租户时渐进显示）**、全局快捷搜索（`Ctrl+K` 跳转社区/页面）、多语言切换器、通知中心（含待审提醒与消费提醒）、账户菜单。

左侧导航收拢为 **6 个边界清晰的一级功能域**（按用户角色动态裁剪）：

### 一、总览（Overview）
- **Dashboard（工作台总览）**：面向当前租户的社区健康、待审案件/投稿/Agent 审批快捷入口、Bot/UserBot 连接状态、近期同步异常与实时用量摘要。
- **Analytics（运营分析）**：社区活跃度、频道总结统计、转发吞吐、安全拦截趋势与历史报表（替代原 `StatsView`）。

### 二、社区资产与成员（Communities）
- **Communities & Chats（社区与频道群组）**：统一管理频道与群组资产（合并原 `ChannelsView` + `BotChatsView` + 群接入）；支持一键添加主 Bot、权限缺失诊断、点击单个 Chat 进入详情抽屉/子页查看该 Chat 已启用的全部能力开关。
- **Members & Lists（成员与名单中心）**：成员检索、本租户黑/白名单管理、封禁申诉处理、已注销账号批量清理（从原 `BotChatsView` 与 `GuardView` 剥离归位，无 UserBot 时给出清晰能力说明）。

### 三、安全中心（Security · Sakura Guard）
> 从原「系统」组迁出，并把 111 KB `GuardView.vue` 拆解为 3 个专注子页（P0 即可独立交付）：
- **Moderation Queue（案件审核台）**：高频值班界面——待审举报、自动处罚记录、一键解封/加白与证据预览。
- **Guard Policies（防护策略）**：低频配置——租户全局昵称词表、逐群入群验证与反垃圾开关、审计留存周期。
- **AI Risk Learning（AI 风控学习）**：动态规则、学习样本标注与学习任务进度。

### 四、内容与互动（Content & Engagement）
- **Summaries & Schedules（频道总结与定时）**：定时总结计划、手动立即总结、总结进度与历史记录（原 `SchedulesView` 归位，不再混在自动化组）。
- **Content Distribution（内容分发与转发）**：自动转发规则、三模式配置、消息同步映射追踪与失败重放（原 `ForwardingView` 升级）。
- **Publishing & Submissions（投稿与定时发布）**：投稿审核队列、富文本编辑器与频道定时发布。
- **Engagement（社区互动）**：采用独立子路由清晰隔离原 `InteractionView` 的三项异构功能——① 总结投票设置、② 逐帖自动趣味投票、③ 评论区欢迎语。

### 五、AI、知识与自动化（AI & Automation）
> 彻底拆解原 `AIConfigView.vue` 与 `WikiAdminView.vue` 的功能混装：
- **AI Assistant（智能助手配置）**：专注助手 Bot 业务能力——群聊/评论区接入开关、唤醒策略、签到与订阅门槛、跨频道检索范围配置与在线对话调试（彻底与模型 API 密钥解耦）。
- **Models & Prompts（模型与提示词）**：平台模型选择、BYOK 供应商与加密 API Key（含可选 `context_window`）、按用途绑定模型、集中化提示词模板库（总结/投票/问答/转发提示词统一管理，彻底移除旧版默认模型双卡片）。
- **AI Agents & Approvals（Agent 与审批）**：Agent 实例管理、Tool 授权 Policy、L2/L3 审批队列与执行步骤回放。
- **Knowledge & Wiki（知识库与 Sakura Wiki）**：
  - 子页 1：知识空间与共享策略（逐频道“参与平台共享 / 私有检索 / 公共 Wiki”三开关、语义检索测试——取代租户侧直接暴露原始 `VectorStoreView`）。
  - 子页 2：Sakura Wiki 工作台（再细分为「空间与生成设置」、「审校与发布队列」、「历史与回滚」）。
- **Workflows（自动化工作流）**：可视化规则与工作流编排、版本快照、Dry-Run 试运行与运行日志。

### 六、设置与商业（Tenant Settings）
- **Telegram Accounts（Telegram 账号中心）**：平台主 Bot / 助手 Bot 绑定健康、租户自有 Custom Bot 托管、可选多 UserBot 扫码/手机号接入与 Edge Relay 管理（取代分散的 `UserBotView`）。
- **Team & Access（团队、权限与审计）**：成员邀请、RBAC 自定义角色、Telegram 端内权限映射策略、租户 API Keys、租户级操作审计日志（从原 `SystemView` 运维页中独立剥离）。
- **Billing & Usage（账单与真实用量）**：当前套餐与权益、Credits 钱包充值与自动充值、按功能/社区/频道/模型下钻的实时 Token 消费账单、在途并发状态与消费提醒通知设置。

### 独立平台运维后台（`/admin/*`，仅 `platform_owner` / `platform_ops` 可见）
与租户控制台通过独立导航壳物理隔离：
- **Tenants & Risk**：租户列表、内测邀请码、状态控制、共享池准入审核、滥用风控。
- **Plans & Pricing**：套餐权益定义、平台 AI 模型价格版本与上下文窗口维护、全站账务对账。
- **Cluster & Runtime**：`sakura-main` / `sakura-qa` / `sakura-worker` 实例状态、进程控制（自部署模式保留启停与重启）、实时日志流、命令运维台（吸收原 `SystemView` 与 `CommandsView` 的运维能力）。
- **Storage & Diagnostics**：只读系统诊断、队列/DLQ 重放、向量集合运维与数据清理策略（**彻底下线**危险的裸表在线编辑 `DatabaseView` 与一键“清空全库”按钮，自部署如确需维护仅通过受控 CLI 或二次验证危险操作执行）。
- **Break-Glass Audit**：平台运维临时提权工单审批与审计记录。

## 11.4 现状页面到 3.0 的拆解迁移映射表

| 当前页面（`web/src/views/`） | 现状问题 | 3.0 拆解与归位去向 |
|---|---|---|
| `DashboardView.vue` | 混杂单机版本/日志级别/底层运行信息 | 租户态聚焦社区业务总览；底层进程指标移至 `/admin/runtime` |
| `ChannelsView.vue` + `BotChatsView.vue` | 同一 Chat 资产割裂在两处，且混入已注销账号清理 | 合并为 **Communities & Chats**；已注销账号清理迁至 **Members & Lists** |
| `GuardView.vue` (111 KB) | 6 类职责堆单页且错放「系统」组 | 迁入 **Security** 独立域，拆为「案件审核台 / 防护策略 / AI 风控学习」3 个子页；名单与申诉联动 **Members & Lists** |
| `AIConfigView.vue` | 模型池、旧版默认模型、提示词、助手配额、小妲业务全混在一起 | 拆为 **Models & Prompts**（废除旧版默认模型）+ **AI Assistant**（承接 `QAAssistantPanel` 与助手运营策略）+ **Billing & Usage** |
| `InteractionView.vue` (44 KB) | 投票、自动投票、投票提示词、评论区欢迎混在「自动化」 | 迁入 **Content & Engagement → Engagement** 子路由拆分；投票提示词归入统一提示词库或上下文快捷入口 |
| `SchedulesView.vue` (33 KB) | 总结定时与进度错放在「自动化」 | 迁入 **Content & Engagement → Summaries & Schedules** |
| `ForwardingView.vue` | 依赖单机配置与单一 UserBot | 升级为 **Content & Engagement → Content Distribution**（Bot-First + 多规则、同步映射、失败重放） |
| `VectorStoreView.vue` (24 KB) | 暴露底层 SQLite 向量集合细节 | 租户侧升级为 **Knowledge & Wiki → 知识空间与检索**；底层向量运维下沉 `/admin/diagnostics` |
| `WikiAdminView.vue` | 单页堆叠配置、采集、审核、发布 | 拆分为 **Knowledge & Wiki → Sakura Wiki** 多子页工作台 |
| `UserBotView.vue` | 仅单 UserBot 只读状态 | 升级为 **Tenant Settings → Telegram Accounts**（主 Bot 体检 + Custom Bot + 可选多 UserBot 扫码登录 / Edge Relay） |
| `CommandsView.vue` (30 KB) | 面向单机运维的命令面板放进「自动化」 | 运维类命令收拢至 `/admin/runtime`；常用社区快捷操作内嵌到对应业务页 |
| `StatsView.vue` | 仅展示基础总结排名 | 升级为 **Overview → Analytics** 多维运营分析 |
| `SystemView.vue` (43 KB) | 进程控制、日志、数据清理、操作审计、清空全库混为一谈 | 租户审计独立到 **Team & Access**；进程/日志/维护全部移入 `/admin/runtime` |
| `DatabaseView.vue` (40 KB) | 直接暴露全库表浏览与行编辑，SaaS 下极度危险 | **租户端彻底移除**；平台侧仅保留受控只读诊断与维护工具 |

## 11.5 新手引导（Onboarding）与一键接入

1. **Bot-First 零摩擦引导**：登录 → 自动初始化默认租户与默认社区 → 引导向导第一步直接添加首个频道或群组（不前置要求创建 Bot 或扫码 UserBot）。
2. **一键添加主 Bot**：在 **Communities & Chats** 分别提供“添加主 Bot 到频道 / 群组”的官方 Telegram Deep Link，携带一次性防抢注绑定 Token，按勾选功能生成最小管理员权限集合。
3. **接入自动诊断**：实时拉取 Chat 元数据（规范化 `telegram_chat_id`）、操作者管理员身份与 Bot 实际权限清单，直观标红缺失权限并给出一步修复指引。
4. **进阶账号按需引导**：仅当用户启用需要 MTProto 的高阶功能（外部非管理频道采集、历史回溯、死号扫描）或独立白标限流时，才引导至 **Telegram Accounts** 配置 Custom Bot、UserBot 扫码登录或 Edge Relay。
5. **前端认证升级**：路由守卫从 `localStorage.getItem("sakura_bot_token")` 全面迁移为服务端 HttpOnly Cookie 会话接口校验（`/api/v1/auth/session`），彻底消除 XSS 窃取令牌风险，并平滑支持自部署本地密码登录与 HTTPS/HTTP 兼容降级。

---

# 12. 全面国际化（i18n）

国际化作为 P0 基础设施建设，覆盖全平台多语言 SaaS 用户。

## 12.1 语言规划

- 首批支持：`zh-CN`（简体中文）、`en-US`（English）、`zh-TW`（繁體中文）、`ja-JP`（日本語）。
- 后续扩展：`ko-KR`、`fr-FR`、`es-ES`。

## 12.2 覆盖范围

WebUI 全部页面、主 Bot 与助手 Bot 交互文案、Telegram 命令菜单、审批与告警通知、API 错误码说明、工作流状态、系统提示词模板、系统邮件、公共 Wiki 界面及用户/开发文档。

## 12.3 分场景语言解析优先级（消除逻辑冲突）

严格区分**个人交互场景**与**群体公开场景**，避免个别管理员的个人语言偏好污染整个中文/英文群的公开提示：

1. **私聊 Bot / WebUI / 个人通知场景**：
   `1. 用户显式偏好（platform_users.locale）` → `2. Telegram 客户端 language_code / 浏览器 Accept-Language` → `3. 租户默认语言（tenants.default_locale）` → `4. 平台默认语言（en-US 或部署兜底）`。
2. **群聊公开提示 / 频道发布 / 公共 Wiki 默认展示场景**：
   `1. 社区默认语言（communities.locale）` → `2. 租户默认语言（tenants.default_locale）` → `3. 平台默认语言`。

## 12.4 技术改造与工具链要求

- **Go 后端**：基于现有 `internal/i18n`，**彻底移除业务代码对进程级全局变量 `GetLanguage()`/`T()` 的依赖**，全部改为从 `ctx` 读取语言（`i18n.Text(ctx, key, params)`）；补齐复数、日期/时区与货币格式能力。
- **结构化单源词典生成**：用按模块拆分的 JSON/YAML 源文件替代手工维护 100KB+ `messages_*.gen.go`，经统一代码生成脚本产出 Go 后端与 Vue `vue-i18n` 语言包。
- **工程约束**：所有 `/api/v1/*` 接口返回稳定机器可读 `code` 与模板参数 `params`；数据库枚举、工具名与内部协议字段永不随语言变化；在 CI 中强制校验所有支持语言的 Key 完整性与插值变量一致性。

---

# 13. Go 模块化单体架构

保持单一 Go 仓库与模块化单体形态，按阶段渐进重构，不进行一次性破坏性目录大搬迁。

## 13.1 目标包结构（消除重复边界）

```text
cmd/
├── sakura-main/      # 主 Bot Webhook Gateway、WebUI /api/v1 HTTP API、控制面；自部署支持 --all-in-one 单进程运行全部角色
├── sakura-qa/        # 助手 Bot 入口（共享业务内核，无状态多副本 Webhook 部署）
└── sakura-worker/    # 持久化异步 Worker：Outbox 消费、UserBot MTProto 连接池与有状态扫码会话、定时调度、Wiki/向量构建

internal/
├── platform/         # 平台控制面与多租户内核
│   ├── tenant/       # Tenant / Community / ManagedChat & TenantContext
│   ├── identity/     # 统一用户、Telegram OIDC + 本地 Argon2id 密码、Cookie 会话、API Keys
│   ├── permission/   # RBAC + ABAC、Telegram 端内权限映射与 Break-Glass
│   ├── configstore/  # 基于 MySQL 的结构化租户配置存储 + Redis/版本号热同步
│   └── onboarding/   # 一键接入、防抢注校验与新租户初始化
│
├── billing/          # 统一商业化与计费域
│   ├── plan/         # 套餐定义与权益配额（Entitlements）
│   ├── pricing/      # AI 模型价格版本与上下文窗口元数据管理
│   ├── usage/        # 扩展 Token/缓存/推理用量采集与断流估算兜底
│   ├── ledger/       # 信用分层在途敞口保护、真实用量精确结算、幂等账本与账户行锁
│   └── payment/      # 支付网关抽象（Stripe / Paddle / Telegram Stars）
│
├── telegram/         # 统一 Telegram 接入与执行层
│   ├── account/      # 账号注册、状态机、信封加密 Session/Token 与共享 PeerCache
│   ├── botapi/       # Bot API（Webhook / Polling）执行器与 Secret Header 校验
│   ├── mtproto/      # gotd/td 多账号池、NoUpdates RPC、Worker 托管扫码登录与租约分片
│   ├── executor/     # 统一 Executor 接口与能力矩阵定义
│   ├── router/       # 执行路由（Custom Bot / Main Bot / UserBot）
│   └── ratelimit/    # 共享 Bot 四级优先级队列与多租户防噪声邻居限流
│
├── event/            # MySQL Transactional Outbox（SKIP LOCKED + 分区锁保序）
├── job/              # 分布式定时调度与租约
├── audit/            # 追加式审计与导出
├── i18n/             # 纯 Context 驱动的多语言翻译器
│
├── modules/          # 业务领域模块（从现有 internal/* 渐进演进）
│   ├── guard/
│   ├── member/
│   ├── channel/
│   ├── forwarding/
│   ├── publishing/
│   ├── knowledge/
│   ├── assistant/
│   ├── wiki/
│   ├── agent/
│   ├── automation/
│   ├── analytics/
│   └── activity/
│
├── ai/               # AI 网关、BYOK 凭据路由与分模式 netpolicy 安全出站
│   ├── llm/
│   ├── embedder/
│   ├── reranker/
│   └── multimodal/
│
├── interfaces/       # 外部协议适配层
│   ├── bot/
│   ├── assistant/
│   ├── webhook/
│   └── web/          # /api/v1 统一契约、严格 CORS、TrustedProxy 与 SPA
│
└── infrastructure/
    ├── database/     # MySQL 连接池、版本化 schema_migrations 与强类型 ScopedDB/TenantTx
    ├── vectorstore/  # 抽象 VectorStore（自部署分区 SQLite WAL / SaaS Qdrant & pgvector）
    ├── cache/        # 内存 / Redis 双驱动缓存、分布式锁与 Pub/Sub
    ├── storage/      # S3 / MinIO / LocalFS 统一对象存储
    ├── crypto/       # KMS 信封加密与密钥轮换
    └── observability/# 结构化日志、Metrics、Tracing 与健康探针
```

## 13.2 模块通信、解耦历史进程耦合与部署原则

- 每个业务模块具备清晰的 Service、Repository Interface（强制 `ScopedDB`）、Permission Declaration、Event Subscription、Tool Registration 与独立单测/集成测试。
- 模块间通过应用服务接口或 Outbox 事件通信，禁止跨模块直接操作对方底层表。
- **彻底拆除 2.x 进程间回环硬耦合**：
  - 废除 `sakura-main` 通过 `internal/process/qa_manager.go` 子进程拉起 `sakura-qa` 的模式（自部署直接用单进程 All-in-One 内存直调；SaaS 由容器编排独立拉起）。
  - 废除 `127.0.0.1:8091`（Wiki 助手反代）与 `127.0.0.1:8080/api/internal/wiki-research` 双向回环 HTTP 代理：All-in-One 模式进程内接口直调；SaaS 多服务拆分模式下，将共享业务包直接编入各自进程或经内部可配置服务地址（mTLS / 独立内网服务鉴权，不依赖 `QABotToken` 派生）通信。
  - 废除 `HoldMainBotLease`、`HoldAssistantLease` 单活锁与 `sakura-qa` `bot.WithWorkers(1)` 串行长轮询限制；交互态 FSM 与临时图片上下文迁入共享会话存储。
- **双部署形态**：
  - **自部署 All-in-One 模式**：单二进制/单容器（兼容现有 `docker-compose.yml` + 低内存小 VPS），内置内存缓存、LocalFS、分区 SQLite WAL 与本地密码认证，零额外中间件。
  - **SaaS 生产多副本模式**：无状态多副本 `sakura-main`（Web API + 主 Bot/Custom Bot Webhook）、多副本 `sakura-qa`（助手 Bot Webhook）、水平分片 `sakura-worker`（Outbox + 定时调度 + Wiki/向量构建 + UserBot 连接池），搭配 MySQL 8.4 + Redis + S3/MinIO + Qdrant/pgvector + KMS；强制关闭宿主机 `/update` 自升级通道。

---

# 14. 数据库领域规划与存量表改造清单

## 14.1 新增/演进核心领域表

> **命名与主键规范**：现有数据库已存在以 Telegram `user_id BIGINT` 为主键的 `users` 表（供 QA Bot 使用），因此平台级账号表统一命名为 `platform_users`。领域主表主键使用有序 **UUIDv7（`BINARY(16)` 或 `CHAR(32) ascii_bin`）**；高频追加流水表使用 `BIGINT AUTO_INCREMENT` 作聚簇主键 + `UUIDv7` 作外部唯一键。

| 领域 | 核心表 | 关键约束与说明 |
|---|---|---|
| 迁移 | `schema_migrations` | 版本号、名称、校验和、执行耗时、分布式迁移锁（禁止 `sql_mode=''` 与自动删表） |
| 租户与资产 | `tenants`、`communities`、`managed_chats`、`external_source_chats` | `managed_chats.telegram_chat_id`（规范带符号 `BIGINT`）全局唯一防抢注 |
| 配置与状态 | `tenant_configs`、`summary_watermarks`、`interactive_sessions` | 版本化 JSON 配置替代 `config.json`；水位线与交互 FSM/图片上下文替代本地文件与进程内存 |
| 身份与权限 | `platform_users`、`user_identities`、`auth_sessions`、`api_keys`、`tenant_members`、`roles`、`role_bindings` | 融合现有 `wiki_users`/`wiki_sessions`，支持 Telegram OIDC + 本地 Argon2id 密码双栈 / Cookie 轮换 / API Key |
| Telegram | `telegram_accounts`、`account_bindings`、`mtproto_sessions`、`mtproto_peer_cache`、`account_leases` | Token/Session/Webhook Secret 均信封加密存储（含 `key_version` 与 AAD）；`mtproto_peer_cache` 按 `account_id` 持久化 `access_hash` |
| 转发 | `forwarding_rules`、`forward_message_mappings`、`forward_sync_events` | 唯一键带 `(tenant_id, rule_id, ...)`，规范 `BIGINT` 频道 ID |
| 知识与 Wiki | `knowledge_spaces`、`channel_sharing_policies`、`wiki_spaces`、`wiki_publication_policies` | 明确区分平台共享开关（含准入状态）与公共 Wiki 发布开关 |
| AI 与计费 | `ai_providers`、`ai_profiles`、`ai_usage_records`、`plans`、`tenant_subscriptions`、`billing_accounts`、`billing_exposures`、`model_prices`、`usage_ledger`、`payment_orders` | 账户级行锁结算、在途软预占敞口表、扩展 Token/缓存/推理明细、`usage_source`、幂等账本，替代 `qa_billing_lock` |
| Agent | `agents`、`agent_policies`、`agent_runs`、`agent_actions`、`approval_requests` | 审批票据与执行审计闭环 |
| 自动化与事件 | `workflows`、`workflow_versions`、`workflow_runs`、`event_outbox`、`event_partition_locks`、`event_dead_letters` | 无序 `SKIP LOCKED` 并行 + `event_partition_locks` 分区保序 + 定时分区归档 |
| 审计与合规 | `audit_events`、`break_glass_grants`、`data_export_jobs`、`tenant_deletion_jobs` | 追加式不可篡改记录 |

## 14.2 存量 ~82 张业务表改造分类策略

优先遵循 Expand-Migrate-Contract 扩展现有表，大表主键改造走在线双写切换（严禁启动期阻塞 `ALTER`）：

1. **核心业务表（`internal/db/schema.go` 17 张 + `comments.go` 2 张 = 19 张）**：
   - `summaries`、`channel_profiles`、`poll_regenerations`、`poll_voters`、`submissions`、`request_queue`、`notification_queue`、`system_audit_logs`：新增 `tenant_id`、`community_id`、`managed_chat_id`（UUIDv7）与规范 `BIGINT` `telegram_chat_id`，改造唯一键为租户前导；清洗历史 `VARCHAR(255)` 混合频道串。
   - `qa_comments` & `qa_posts`（`internal/db/comments.go`）：补齐 `tenant_id`、`community_id` 隔离键并重建带租户前导的复合主键/索引。
   - `forwarded_messages` & `forwarding_stats`：平滑演进/桥接至 `forward_message_mappings` 与租户级统计。
   - `image_assets` & `message_images`：增加 `tenant_id` 隔离键，物理文件迁入 `ObjectStorage` 租户前缀，禁止跨租户复用 OCR/描述缓存。
   - `users` / `subscriptions` / `conversation_history` / `usage_quota`：明确其作为 Telegram 终端用户互动数据归属 `tenant_id` / `community_id`，并与 `platform_users` 可选关联。
2. **QA 计费表（`internal/db/reservations.go` 7 张）**：
   - `qa_billing_lock`：废弃全局单行锁，迁移至 `billing_accounts` 行级锁。
   - `qa_message_reservations`、`qa_points`、`qa_checkins`、`qa_points_ledger`、`qa_daily_total`：增加 `tenant_id` / `community_id` 作用域，支持社区独立签到积分或并入平台统一账本。
3. **Sakura Guard 表（`internal/db/guard/schema.sql` 22 张）**：
   - 全部 `moderation_*` 表补齐 `tenant_id`、`community_id`。
   - **高危全局主键/唯一键强制修复**：
     - `moderation_blacklist`：主键由 `(user_id)` 改造为 `(tenant_id, user_id)`；
     - `moderation_deleted_cleanup_jobs`：`active_key` 唯一约束改为租户/Bot 作用域组合，避免跨租户互锁；
     - `moderation_appeal_inputs`：主键由 `(actor_id)` 改为 `(tenant_id, actor_id)`（或 `(appeal_id, actor_id)`）；
     - `moderation_verification_assistants`：解除全局 `username PRIMARY KEY` 单助手假设；
     - `moderation_cases.event_key`、`moderation_ai_samples.idempotency_key`、`moderation_ai_rules.rule_key`、`moderation_appeals.active_key`：统一加上 `tenant_id` 前导列防跨租户碰撞。
4. **Sakura Wiki 表（`internal/wiki/schema.go` 34 张）**：
   - `wiki_channels` 绑定 `tenant_id`、`managed_chat_id` 与 `wiki_space_id`，支持每租户独立公开路径（`/w/{space_slug}/...`）及兼容旧路径 `/wiki/...`。
   - **高危表与大字段改造**：
     - `wiki_channel_aliases`：主键由全局 `(alias)` 改造为 `(wiki_space_id, alias)` 或 `(tenant_id, alias)`，避免不同租户频道别名冲突；
     - `wiki_search_usage`：主键补齐 `tenant_id`；
     - `wiki_channel_covers.image` 与 `wiki_users.avatar` 的 `MEDIUMBLOB` 逐步外迁至 `ObjectStorage`（表中仅存 `object_key` 与 `digest`），避免 MySQL 膨胀与主从复制延迟；
     - `wiki_users` / `wiki_sessions` / `wiki_login_flows` 升级复用为平台统一 OIDC 认证基础设施。

---

# 15. 安全、隐私、合规与可观测性

## 15.1 安全与隐私基线

必须满足以下刚性控制：

1. **Tenant 逻辑隔离硬护栏**：业务层强制使用 `ScopedDB`/`TenantTx` 校验 `TenantContext`，配套 Go SQL 静态 Linter 与双租户跨租户越权测试作为 CI 必过门禁；公开 API 禁止暴露自增整型主键。
2. **凭据信封加密**：UserBot Session、Custom Bot Token、Webhook Secret、BYOK API Key、代理凭据全程 AES-256-GCM 信封加密，AAD 绑定租户与资源 ID。
3. **身份、CORS 与代理安全**：废弃固定派生管理密码与 URL Query Token；HTTPS 全站启用 `__Host-` HttpOnly/Secure/SameSite Cookie + CSRF 防护（自部署 HTTP 安全降级）；**严禁反射任意 `Origin` 并带 `Allow-Credentials: true`**；仅基于 `TRUSTED_PROXIES` 解析客户端真实 IP。
4. **Webhook 与出站 SSRF 防护**：Telegram Webhook 强制校验 `X-Telegram-Bot-Api-Secret-Token` Header（不进 URL Path）并异步入队快速返回 200；BYOK、代理与租户出站 Webhook 在 SaaS 模式下强制经 `internal/netpolicy` 阻断内网/元数据与 DNS Rebinding（自部署允许显式放行本地内网模型端点）。
5. **防抢注与双端权限校验**：受管 Chat 绑定必须走一次性 Challenge + Telegram 实时管理员核验；Telegram 端内权限遵循 2.3.1 映射规则，高危资产操作与 L3 审批强制要求认证 `platform_user` RBAC 权限。
6. **共享知识池安全与可控撤销**：频道共享显式 Opt-in 且受平台准入与索引配额保护；召回跨租户内容强制套用不可信数据围栏防御间接 Prompt Injection；关闭共享即时阻断检索、清缓存并异步删索引。
7. **财务并发敞口与死循环防护**：Platform API 采用信用分层在途软预占 + 断流/缺 Usage 兜底估算杜绝并发欠费刷穿；仅阻断明确的程序级死循环与未授权恶意刷接口攻击，**严禁**对正常单次 AI 推理施加人为 `max_tokens` 硬截断。
8. **运维零信任**：平台运维访问租户私有数据必须通过有时效的 Break-Glass 工单授权并全量记入追加式审计日志；SaaS 生产强制禁用宿主机镜像自升级通道。

## 15.2 租户数据导出与彻底注销（Offboarding）

SaaS 平台必须提供自助合规闭环：

- **数据导出（Data Export）**：租户所有者可发起异步导出任务，打包导出本租户配置、频道总结、Wiki 文档、转发规则、审计与账单记录（经 `ObjectStorage` 生成限时签名下载链接，不包含明文第三方密钥）。
- **租户注销（Tenant Deletion Pipeline）**：
  1. 冷静期（如 7~14 天，可撤销）内冻结业务写入并通知租户成员。
  2. 执行清理任务：吊销所有 API Key 与会话 → 停止并物理销毁所有 UserBot Session、`mtproto_peer_cache` 与 Custom Bot Token → 解除所有 `managed_chats` 绑定并通知平台 Bot 退出（可选）→ 清理 MySQL 业务数据、向量库对应租户数据及对象存储 `tenants/{tenant_id}/` 前缀下全部文件。
  3. 仅按法定财务合规最小化保留脱敏账单与安全审计摘要。

## 15.3 SaaS 可观测性规范

- **统一结构化日志**：所有日志强制注入 `tenant_id`、`community_id`、`actor_id`、`trace_id`、`account_id`，严格脱敏 Token/Cookie/Session/Webhook Secret/API Key。
- **核心指标（Prometheus）**：按模块与账号维度暴露 HTTP 延迟、Bot API 队列深度、FloodWait 次数、UserBot 在线率、Outbox 积压与死信数、向量检索延迟、AI Token 消耗、在途财务敞口与结算/估算回退次数。
- **健康探针**：区分 `/api/health/live`（进程存活）与 `/api/health/ready`（MySQL/Redis/VectorStore 等核心依赖就绪），适配容器编排与零停机滚动发布。

---

# 16. 分阶段实施路线图（风险解耦与商业闭环前置版）

针对早期草案中 P1 严重过载、商业验证拖至最后才上线的问题，路线图按 **“先治现有顽疾（自部署立刻受益）→ 夯实安全多租户内核 → 提前跑通 SaaS 商业化 MVP → 扩展高阶能力”** 重新编排，每阶段均可独立发版验收。

## P0：架构地基与现有顽疾先行治理（最高优先级，自部署即刻受益）

目标：完成数据库、配置、频道标识、国际化与 WebUI 顽疾治理，为多租户打下安全底座，且无需等公开 SaaS 上线即可向存量自部署用户交付显著体验提升。

- 建立版本化数据库迁移框架（`schema_migrations` + 分布式迁移锁；彻底淘汰 `DROP TABLE`、`SET SESSION sql_mode = ''` 与硬编码 `maxOpenConns = 6`；制定大表在线双写迁移规范）。
- 规范化 `telegram_chat_id`（统一带符号 `BIGINT`）并完成存量 `VARCHAR` 混合频道标识清洗。
- 建立 `Tenant → Community → ManagedChat` 核心模型、`ScopedDB`/`TenantTx` 强约束层与 Go SQL 租户静态检查 Linter。
- 建立配置平面 `internal/platform/configstore`（MySQL 化 + 版本号热同步），实现 `data/config.json`、`.last_summary_time.json`、`.poll_regenerations.json` 启动自动幂等导入默认租户。
- 改造高危全局存量表与唯一键：`moderation_blacklist`、`moderation_deleted_cleanup_jobs.active_key`、`moderation_appeal_inputs`、`moderation_verification_assistants`、`qa_billing_lock`、`qa_comments`/`qa_posts`、`image_assets`、`wiki_channel_aliases`、`wiki_search_usage`。
- 完成后端 `internal/i18n` 彻底 `ctx` 化、建立结构化单源词典生成流程，前端引入 `vue-i18n`。
- **提前交付 WebUI 核心减负**：拆解 111 KB `GuardView.vue` 为三子页并迁入 **Security** 独立域；下线 `AIConfigView` 旧版默认模型双保存卡片；合并 `ChannelsView`/`BotChatsView` 为统一 **Communities & Chats**；租户视图彻底移除危险的裸库编辑 `DatabaseView`。

**验收标准**：2.6.x 真实自部署快照无损升至 P0（含混合 `channel_id` 清洗）；原全量测试通过；新增双租户隔离测试与 SQL 静态 Linter 100% 通过；存量自部署用户升级即可体验减负后的清爽 WebUI。

## P1：双栈统一认证、安全补洞与 Bot-First 多租户隔离内核

目标：彻底封堵 Web 安全漏洞、拆除双进程单机耦合，让首批受邀内测租户以 **Bot-First 零门槛** 安全登录并独立托管社区，互不干扰。

- 统一双栈身份认证上线：融合 `wiki_users` OIDC，建立 `platform_users` + `user_identities` + 本地 Argon2id 管理员引导登录；HTTPS 启用 `__Host-` HttpOnly Cookie 轮换与撤销，自部署无域名 HTTP 安全降级；废弃 BotToken 派生密码与 `?token=` Query 认证（保留迁移期开关）。
- **封堵 Web 安全漏洞**：废除 `corsMiddleware` 任意 Origin 反射；实现 `TRUSTED_PROXIES` 真实 IP 解析；落地 `/api/v1/*` 统一 REST 契约与错误码；WebUI 路由守卫全面切为服务端会话校验（废弃 `localStorage` 明文 Token）并物理隔离 `/admin/*` 平台运维后台。
- 实现信封加密组件（KMS/KEK + AES-256-GCM + AAD）与 `ObjectStorage` 抽象（S3/MinIO + LocalFS，启动 `MEDIUMBLOB` 封面/头像外迁）。
- **拆除 `sakura-main` ↔ `sakura-qa` 单机耦合**：废除子进程拉起、`127.0.0.1:8091`/`8080` 回环代理、`HoldAssistantLease` 与 `WithWorkers(1)`；交互 FSM 与临时图片上下文迁入共享 `interactive_sessions`；保持自部署单容器 All-in-One 零额外依赖运行。
- 主 Bot 与助手 Bot 升级 Bot API Webhook 接入（`X-Telegram-Bot-Api-Secret-Token` Header 校验 + 异步入队快速返回 200；主 Bot MTProto 切 `NoUpdates` 纯 RPC 补齐），**上线共享 Bot 四级优先级队列与双层令牌桶防噪声邻居限流**。
- 落地邀请制注册、RBAC+ABAC、Telegram 端内权限映射规则（§2.3.1）与 Bot-First 一键防抢注社区接入。

**验收标准**：多个内测租户可零 UserBot 独立接入频道/群组并使用群管/Guard/实时总结；跨站 CORS 与抢注测试 100% 拦截；单租户高频压测不影响另一租户 P0/P1 管理指令；无域名自部署 HTTP 环境开箱可用。

## P2：SaaS 商业化 MVP 闭环（提前验证付费与单位经济）

目标：不等 Agent / Workflow / UserBot 托管全部完工，提前跑通 **可收款、可计量、防刷穿、零硬截断** 的商业化闭环，开放小规模公开付费公测。

- 升级 `internal/llm`：`Usage` 扩展支持 cache / reasoning / 多模态字段；实现 SSE 断流/取消/缺 Usage 时的本地估算兜底与 `context_window` 超限安全分块降级。
- 上线 AI 默认关闭策略与 BYOK 凭据管理（分 `saas` / `self_hosted` 模式的 `netpolicy` SSRF 校验）。
- 上线 **无单次 Token 硬截断 + 信用分层在途并发敞口保护 + 真实用量精确后结幂等账本**（账户行锁结算），及用户自选消费/余额提醒。
- 上线商业化核心组件：`Plans & Entitlements` 权益执行引擎、统一 `PaymentProvider` 支付网关抽象（Stripe / Paddle / Telegram Stars / 兑换码）、Credits 钱包、自动充值与套餐到期 7 天宽限期只读降级。
- 完成 WebUI AI 与商业域重构：彻底拆解 `AIConfigView` 为 **Models & Prompts** + **AI Assistant** + **Billing & Usage**。

**验收标准**：长上下文/长输出不被人为截断；`$0.01` 并发 200 请求攻击被在途敞口控制 100% 阻断；断流/取消场景不出现坏账漏记；BYOK 零平台 Token 收费且自部署可正常连内网 Ollama；支付回调幂等入账、套餐降级只读不丢数据。

## P3：多副本向量库、知识网络、Custom Bot 与内容分发/UserBot 托管

目标：解锁高阶社区能力——多副本向量知识网络、白标独立限流 Custom Bot、三模式转发同步引擎与可选 UserBot 托管池。

- 抽象 `VectorStore` 接口并明确形态分界：**SaaS 托管直接启用 Qdrant（可选 pgvector）**，原生支持多副本读写与租户前置过滤；自部署单机升级为按空间/模型分区的 SQLite WAL + LRU 内存控制。
- 落地三层知识体系：Platform Shared Knowledge（统一模型 + 准入/配额防白嫖 + 不可信围栏防跨租户间接 Prompt Injection）、Private Knowledge（支持 BYOK Embedding 独立集合）、Public Wiki（`wiki_spaces` 与自定义域名 OIDC 票据交换）及共享即时撤销闭环。
- 落地统一 `TelegramExecutor`、租户自带 `tenant_custom_bot`（独立白标与限流池）。
- 引入独立 `sakura-worker` 进程：租约分片托管多租户 UserBot 连接池、共享 `mtproto_peer_cache` 同步、Worker 托管有状态扫码/2FA Web 登录流、以及可选轻量 **Edge Relay** 协议。
- 升级 `internal/forwarding`：统一 Canonical Message Model、Native / Copy / AI Smart 三模式、`forward_message_mappings`、编辑版本 CAS、删除策略与增量核对。
- 完成 WebUI 剩余业务域重构：**Content & Engagement**（拆分 `InteractionView` 与 `SchedulesView`）、**Knowledge & Wiki**（拆解 `WikiAdminView` 替代租户侧 `VectorStoreView`）、**Telegram Accounts**。

**验收标准**：SaaS 多副本下向量读写零损坏且跨租户零串库；关闭共享毫秒级阻断召回；共享池提示词注入测试被围栏拦截；Custom Bot 与主 Bot 流量完全隔离；UserBot Worker 节点宕机故障转移不断 `access_hash`；三模式转发与乱序编辑同步 100% 准确。

## P4：持久化 Event Bus、AI Agent Runtime 与可视化工作流

目标：将平台从“工具型托管”升级为“受控的社区自主运营与自动化引擎”。

- 完善 MySQL Transactional Outbox（无序 `SKIP LOCKED` + 有序 `event_partition_locks` 分区锁 + DLQ + 分区归档）。
- 上线 AI Agent Runtime、Tool Registry（强类型 Schema）、L0~L3 Policy Engine、人工审批流（WebUI + Telegram 按钮，L3 需认证 RBAC 角色）、Prompt Injection 纵深防御与步数/敞口/死循环护栏。
- 上线可视化 Workflow Engine（Trigger → Conditions → Branch → Actions，版本快照、Dry-Run、Max Hop 防死循环）。

**验收标准**：同一 Chat 并发事件严格按分区顺序消费；Agent 在预授权范围内自动完成 L0~L2 任务；Prompt Injection 诱导越权或未审批 L3 操作 100% 被 Policy Engine 阻断；工作流高并发无死循环失控。

## P5：全面开放运营、开放平台与企业级合规

目标：具备全球公开 SaaS 长期规模化运营与企业级合规交付能力。

- 全面开放自助公开注册、团队协作与多社区精细运营分析（成员管理中心、Raid 应急防护、富文本定时发布与多维报表）。
- 开放租户外部 REST API（`/api/v1/*`）、精细作用域 API Key 与签名出站 Webhook（`netpolicy` SSRF 防护 + 重试）。
- 上线跨频道知识图谱实时权限子图裁剪。
- 上线租户自助数据导出与冷静期注销彻底擦除流水线、平台 Break-Glass 审计后台与财务全站对账报表。
- 完成多副本规模化全链路压测、混沌故障演练与第三方安全审计。

**验收标准**：多付费/免费租户长期稳定共存；全链路隔离、防刷穿、限流、导出与注销均通过安全审计与压测验收。

---

# 17. 质量与验收规范

必须建立独立的准生产多租户测试环境，核心回归矩阵必须覆盖：

1. **多租户隔离与越权测试**：Tenant A 尝试通过篡改 Header、路径 ID、Chat ID、文件 Key 或 Agent 参数访问 Tenant B 的消息、Session、账单、知识库与 Guard 案件，全部 100% 拦截；CI SQL 静态 Linter 零告警。
2. **Web 安全与反代回归测试**：第三方恶意 Origin 带 Cookie 跨域请求管理接口被 CORS 100% 拦截；反代环境下按真实客户端 IP 限流不误伤其他用户；Webhook 缺失或错误 `X-Telegram-Bot-Api-Secret-Token` 立即拒绝且日志无密钥泄漏。
3. **防抢注与双端权限测试**：非目标群管理员试图绑定他人频道、重复绑定已归属频道被拦截；Telegram 端撤销群管后操作即时失效，匿名管理员无法越权触发高危管理动作。
4. **噪声邻居压测**：单租户制造高频转发/被 Raid 洪水流量，验证共享主 Bot 不触发全局瘫痪，其他租户 P0/P1 请求延迟稳定；单租户清理已注销账号不阻塞其他租户清理任务。
5. **财务防刷穿与无截断 AI 测试**：长上下文/长输出请求不被平台人为截断；低余额并发 200 请求攻击被在途软预占拦截不产生恶意巨额坏账；SSE 断流/取消/供应商缺 Usage 触发估算兜底落账；BYOK 零平台 Token 收费；并发计费无重复入账；套餐到期只读降级不丢数据。
6. **UserBot 容错与 Worker 漂移测试**：有状态扫码登录在多副本 `sakura-main` 下稳定完成；Worker 节点宕机后 UserBot 租约故障转移并经共享 `mtproto_peer_cache` 立即恢复 RPC 不断链。
7. **转发同步与分区保序测试**：重复投递、乱序连续编辑（CAS 防旧覆盖新）、同 Chat 分区锁严格保序、删除策略、媒体组增删改与受保护频道拒绝提示均通过。
8. **向量隔离、防投毒与共享撤销测试**：SaaS 多副本下 Qdrant 读写隔离不串库；不同 BYOK Embedding 维度共存不报错；恶意共享频道间接 Prompt Injection 被围栏拦截；频道关闭共享毫秒级阻断跨租户召回。
9. **自部署兼容性与迁移测试**：2.6.4 真实快照（含混合格式 `channel_id`、`config.json`、本地隐藏 JSON）无损升级至 3.0；单容器 All-in-One 模式在无 Redis/S3/Qdrant/HTTPS（纯局域网 HTTP + 本地密码）及低内存限制下开箱运行；租户注销后验证 MySQL、向量库、对象存储与缓存无敏感数据残留。
10. **WebUI 信息架构与 i18n CI 门禁**：普通租户无法访问 `/admin/*` 及底层运维/裸库接口；私聊与群聊双套语言解析链互不串台；四语种缺失 Key 与占位符不匹配在 CI 中直接阻断合并。

---

# 18. 开发实施约束

1. 以当前 `main` 分支为唯一正式开发基线，保持 Go-only 后端与 Vue 3 前端技术栈。
2. 禁止一次性大规模目录搬迁，采用渐进式演进与接口适配，优先复用现有成熟模块（如 `wiki` OIDC 认证、`netpolicy` SSRF 校验、`rich.go` 富文本能力、`text_budget.go` 安全分块、`guard` 状态机）。
3. 每个阶段拆分为细粒度 Issue 与可独立审查的 PR，每个 PR 必须包含单元测试及必要的多租户/MySQL 集成测试。
4. 所有数据库迁移必须走版本化 `schema_migrations`，可验证、可回滚、禁止 `sql_mode=''`、禁止生产自动 `DROP TABLE` 与启动期大表锁表改主键。
5. 严禁在日志、URL 路径、错误响应或明文文件中输出 Bot Token、Webhook Secret、UserBot Session、Cookie 或 BYOK API Key。
6. 严禁未经 Break-Glass 授权访问生产租户私有数据；严格遵守 AGPL-3.0 许可证与商业模块边界规范。
7. 文档与对外说明严格区分“已实现”与“规划中”，在 P0~P2 核心隔离、安全修复、防刷穿计费与共享 Bot 限流完成前不提前开放公众 SaaS 注册。

---

# 19. 最终架构决策汇总

| 领域 | 架构决策 |
|---|---|
| 产品形态与路径 | **Bot-First** 多租户 Telegram 社区管理 SaaS 平台（同时保持低内存单容器无域名 HTTP 自部署兼容） |
| 组织层级 | 精简三层模型：`Platform → Tenant → Community → ManagedChat`（砍除冗余 Workspace 层，个人模式透明隐藏租户概念） |
| 平台所有权与运维 | 部署者为 Platform Owner；租户私有数据默认隔离，排障走 Break-Glass 审计；严守 AGPL-3.0 商业解耦红线 |
| 身份与 Web 安全 | 统一 `platform_users` + `user_identities`（Telegram OIDC + 本地 Argon2id 密码双栈；HTTPS `__Host-` Cookie / 自部署 HTTP 降级）；彻底废除任意 Origin CORS 反射；新增 `TRUSTED_PROXIES` 真实 IP 解析 |
| 权限体系 | RBAC + ABAC + 清晰的 Telegram 端内权限映射真相源（高危操作与 L3 审批强制认证 `platform_user`） |
| 用户与数据隔离 | 共享 MySQL 逻辑隔离 + `ScopedDB`/`TenantTx` + CI SQL 静态 Linter；规范带符号 `BIGINT` `telegram_chat_id` 防抢注；对外禁暴露自增整型 ID |
| 配置与有状态存储 | 配置入 MySQL（Redis Pub/Sub / 版本号热同步替代 `FileWatcher`）；Session 加密入库、`PeerCache` 共享持久化、水位线与交互 FSM/图片上下文入库/Redis；媒体与 `MEDIUMBLOB` 走 S3/LocalFS |
| 数据库主键与迁移 | 领域主表用有序 UUIDv7，高频流水表用 `BIGINT AUTO_INCREMENT + UUIDv7`；版本化 `schema_migrations`（去 `sql_mode=''` 与自动 `DROP TABLE`，大表在线双写迁移） |
| 后端架构与进程 | Go 1.27 模块化单体；拆除 `sakura-main`/`sakura-qa` 双向 `127.0.0.1` 回环与单活锁；自部署支持单容器 All-in-One，SaaS 拆分为无状态 `sakura-main`/`sakura-qa` + 分片 `sakura-worker` |
| 前端架构与 API | Vue 3 + TypeScript + Vite + Naive UI + `vue-i18n`；统一 `/api/v1/*` 契约；6 大清晰业务域 + 物理隔离 `/admin/*`；WebUI 核心减负前置到 P0 交付 |
| 关系数据库与队列 | MySQL 8.4；Transactional Outbox 区分无序 `SKIP LOCKED` 并行与 `event_partition_locks` 分区保序 |
| 向量存储 | 统一 `VectorStore` 抽象：**自部署单机用分区 SQLite WAL**；**SaaS 托管自 P3 起直连独立向量库（Qdrant / pgvector）** |
| 缓存与限流 | SaaS 阶段使用 Redis（多副本限流、缓存、配置广播与扫码桥接）；自部署进程内内存回退 |
| Telegram 接入 | 统一 Executor 与协议能力矩阵；主/助手/Custom Bot 走 Webhook（`X-Telegram-Bot-Api-Secret-Token` Header 校验 + 异步入队）；主 Bot MTProto 仅作 `NoUpdates` 纯 RPC 补充；可选 UserBot 托管池 + Edge Relay |
| 防噪声邻居 | 共享 Bot 四级优先级队列 + 平台/租户双层令牌桶 + Custom Bot 独立配额升级 |
| 自动转发 | Bot-First 自有频道转发 + 可选 UserBot 外部采集；Native / Copy / AI Smart 三模式；Canonical Message Model + 版本 CAS 编辑同步 |
| 助手与知识系统 | 平台共享助手；共享池（统一模型 + 准入配额 + 不可信数据围栏防间接 Prompt Injection）+ 私有空间 + 独立公共 Wiki（自定义域名支持 OIDC 票据交换） |
| AI 与商业化计费 | AI 默认关闭；**单次调用不设人为 `max_tokens` 硬截断**；**信用分层在途软预占敞口保护 + 断流/缺 Usage 本地估算兜底 + 真实用量精确后结幂等账本**；BYOK 分模式 `netpolicy` SSRF 校验；商业化 MVP 前置至 P2 |
| Agent 与自动化 | 统一 Agent Runtime + L0~L3 Policy Engine + 步数/敞口/死循环护栏；可视化 Workflow Engine |
| 国际化 | 全平台 `ctx` 驱动 i18n，拆清“私聊/WebUI”与“群聊/频道”两套解析链，结构化单源词典生成 + CI 完整性门禁 |

---

# 20. 最终产品定位

Sakura-Bot 3.0 是一个面向全球 Telegram 频道主、群组管理员与社区运营团队的 **Bot-First 全能社区管理 SaaS 平台**，同时保留轻量可靠的开源自部署能力。

它提供：

- 职责清晰、零摩擦的现代 WebUI 控制台，一键 Bot-First 社区接入与多租户团队协作。
- 平台共享 Bot、租户白标 Custom Bot，以及按需可选的云端 UserBot 与边缘 Edge Relay 调度。
- 原生、复制与 AI 智能内容转发，以及可靠的编辑与删除同步。
- 严格分层的私有知识库、防投毒且可控撤销的平台共享 AI 助手与独立公共 Wiki。
- 受 Policy Engine 与防死循环护栏保护的 AI Agent 自主运维与可视化自动化工作流。
- 透明、公正且可持续的商业化体验：单次无 AI Token 人为硬截断、防并发刷穿的真实用量按量计费与 BYOK 双模式。
- 完整的多语言体验、企业级安全加密与数据自主权（随时撤销、导出与彻底注销）。

**最终目标：让任何 Telegram 频道主或社区团队，都能以极低门槛安全托管整个社区的运营、防护、知识与自动化，无需自行维护复杂的机器人基础设施；同时让自部署用户继续享受轻量、可控、开箱即用的开源体验。**

---

**文档状态：Draft 2.2（SaaS 生产可行性、代码基线对齐与商业闭环修订版）**

本 RFC 已结合 `main` 分支（v2.6.4 Go + Vue 3 基线）逐模块代码审计，完成了财务并发敞口保护、协议能力矩阵与双协议去重、向量库单机/多副本分界、Outbox 分区保序、CORS/反代安全基线、全量存量表与 `channel_id` 治理、自部署双栈兼容、精简三层模型及商业化前置路线图修订，可作为 P0~P5 专项设计与实施的权威总纲。各阶段启动前应基于本 RFC 编写对应的详细设计文档（DDL 在线迁移脚本、OpenAPI v1 Schema、UI 路由拆解与多租户安全测试计划）。
