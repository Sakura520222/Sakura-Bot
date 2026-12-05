# Sakura-Bot 托管控制台部署

已有 Sakura-Bot 服务请从[原地升级](saas-inplace.md)进入，沿用原数据库、端口、账号和 Telegram 接收链。本页的独立 Compose 实例用于全新安装。

`sakura-main --control-plane` 提供租户登录、邀请、社区与资产、模型与钱包、私有索引 API 和 WebUI。两份控制台可以共用 MySQL 和 Qdrant。原有 `docker-compose.yml` 继续启动主 Bot、助手与自部署管理界面。

## 首次启动

在仓库根目录运行以下命令。`deploy/.env` 保存本实例的密码和密钥，权限为仅当前用户可读。部署目录需包含当前版本的源码或已构建的镜像。

```sh
umask 077
( set -C
  {
    echo "MYSQL_PASSWORD=$(openssl rand -hex 32)"
    echo "MYSQL_ROOT_PASSWORD=$(openssl rand -hex 32)"
    echo "REDIS_PASSWORD=$(openssl rand -hex 32)"
    echo "QDRANT_API_KEY=$(openssl rand -hex 32)"
    echo "SAKURA_MASTER_KEK=$(openssl rand -hex 32)"
  } > deploy/.env
)
docker compose --env-file deploy/.env -f deploy/compose.saas.yml up -d --build
curl --fail http://127.0.0.1:8082/api/health/ready
```

在主机上初始化平台所有者。以下命令从终端读取密码，适用于 Bash。已有本地所有者的实例会拒绝重复初始化。

```bash
read -rs -p '平台所有者密码（至少 8 个字符）' owner_password
echo
printf '%s' "$owner_password" | docker compose --env-file deploy/.env -f deploy/compose.saas.yml exec -T control-plane \
  sakura-main --bootstrap-owner owner --owner-password-file /dev/stdin
unset owner_password
```

控制台默认监听 `127.0.0.1:8082`。从本机访问远程部署可运行 `ssh -L 8082:127.0.0.1:8082 linux-server`，然后打开 `http://127.0.0.1:8082`。对外提供服务时，在 HTTPS 反向代理上配置控制台域名，将 `ALLOWED_ORIGINS` 设为该来源，`TRUSTED_PROXIES` 填入实际连接应用的代理 IP 或网段。平台所有者可在控制台的「注册邀请码」页面或通过 `POST /api/v1/admin/invites` 创建注册邀请码。

## 使用现有基础设施

使用现有 MySQL 8.4 时，为此控制台单独创建数据库与仅能访问该库的用户。将 `MYSQL_HOST`、`MYSQL_PORT`、`MYSQL_DATABASE`、`MYSQL_USER`、`MYSQL_PASSWORD` 写入 `deploy/.env`。同一 Docker 主机上的 MySQL 可使用 `host.docker.internal`。依次启动 `qdrant` 与 `control-plane` 两个服务：

```sh
docker compose --env-file deploy/.env -f deploy/compose.saas.yml up -d cache qdrant
docker compose --env-file deploy/.env -f deploy/compose.saas.yml up -d --no-deps --build control-plane
```

控制台读取 `QDRANT_URL` 与 `QDRANT_API_KEY`。内置 Qdrant 仅通过 Compose 网络访问。扩展副本时为入口部署负载均衡器，并在各副本使用同一数据库、Qdrant 和 `SAKURA_MASTER_KEK`。单节点 Compose 的固定回环端口用于首个实例。

外部 Qdrant 集群通过 `QDRANT_URL` 使用健康检查后的服务入口。要复现三节点容错配置，新集合使用 `QDRANT__STORAGE__COLLECTION__REPLICATION_FACTOR=3` 和 `QDRANT__STORAGE__COLLECTION__WRITE_CONSISTENCY_FACTOR=2`。已有集合应核对每个分片的实际副本数和写入确认数。`quorum` 查询可在两个副本可用时继续。`strong` 写入依赖每个分片的固定写入主节点，离线时等待该节点恢复后重试。[Qdrant 一致性说明](https://qdrant.tech/documentation/scaling/consistency-guarantees/)

## 功能配置

| 功能 | 部署设置 |
| --- | --- |
| Telegram 控制台身份 | `WIKI_LOGIN_ENABLED`、`WIKI_LOGIN_ORIGIN`、`WIKI_TELEGRAM_CLIENT_SECRET`、`QA_BOT_TOKEN`，在 Telegram 注册 `https://<域名>/api/wiki/account/callback`。`PLATFORM_OWNER_TELEGRAM_IDS` 指定允许映射为平台所有者的数字账号 |
| 主 Bot 接入 | `TELEGRAM_BOT_TOKEN`、`TELEGRAM_WEBHOOK_SECRET`。提供 `TELEGRAM_WEBHOOK_PUBLIC_URL=https://<域名>/webhooks/telegram/bot/main` 时，控制台消费服务向 Telegram 注册 Webhook。应为同时运行的独立部署配置不同 Bot |
| 租户自有 Bot | `CUSTOM_BOT_WEBHOOK_ORIGIN` 指向本实例的公开 HTTPS 来源。租户管理员在 Telegram 账号页接入、轮换或停用自己的 Bot |
| 租户 BYOK | 用稳定的 32 字节 `SAKURA_MASTER_KEK` 加密保存。保留密钥及其版本用于恢复备份 |
| 平台 AI | 在「模型与提示词」保存厂商、模型和用途绑定。平台所有者在已添加模型旁选择「定价」，修改每百万 Token 单价后保存。请求自动沿用受理时的价格 |
| Stripe 钱包充值 | `STRIPE_SECRET_KEY`、`STRIPE_WEBHOOK_SECRET` 和 `STRIPE_RETURN_URL=https://<域名>/billing`。在 Stripe 配置 `/api/v1/payments/webhook/stripe`，订阅 `checkout.session.completed`、`checkout.session.async_payment_succeeded`、`checkout.session.async_payment_failed` 和 `checkout.session.expired` |
| Paddle 预付套餐 | `PADDLE_API_KEY`、`PADDLE_WEBHOOK_SECRET`、`PADDLE_PRODUCT_ID`、`PADDLE_CHECKOUT_URL` 和 `PADDLE_ENVIRONMENT`。在 Paddle 配置 `/api/v1/payments/webhook/paddle`，订阅 `transaction.created`、`transaction.completed`、`adjustment.created` 和 `adjustment.updated`。在账单页购买现有月付或年付套餐 |
| Telegram Stars 预付套餐 | 配置 `TELEGRAM_STARS_PLAN_PRICES` 与 `TELEGRAM_STARS_SUPPORT_TEXT`，启用主 Bot Webhook。在账单页选现有套餐与时长，通过 Telegram 发票使用 XTR 付款 |

`PADDLE_CHECKOUT_URL` 填写在 Paddle 获批的 HTTPS 默认付款链接，页面需已初始化 Paddle.js。`PADDLE_ENVIRONMENT` 使用 `sandbox` 或 `live`，省略时连接正式环境。套餐的 USD 报价和权益来自 Sakura-Bot 的现有套餐配置。[默认付款链接](https://developer.paddle.com/build/transactions/default-payment-link)

Paddle API 密钥需要 `transaction.write` 和 `transaction.read` 权限。退款和拒付回调会触发交易核对。在「支付核对队列」决定保留或终止受影响的预付套餐。[交易与调整读取](https://developer.paddle.com/api-reference/transactions/get-transaction)

原生 Stripe 在请求上游前登记本地结账请求和报价。同一请求键重试沿用已绑定的会话。结果不明时，仅在首次尝试后的安全窗口内以原参数重试，超过窗口后等待已验证的回执确认。升级前的旧会话仍可通过原会话 ID 核销。[Stripe 幂等请求](https://docs.stripe.com/api/idempotent_requests)

`TELEGRAM_STARS_PLAN_PRICES` 使用按套餐代码和时长组织的整数 XTR 报价，例如 `{"pro":{"1":600,"12":6000}}`。实际报价由运营者填写。`TELEGRAM_STARS_SUPPORT_TEXT` 是 Bot 对 `/paysupport` 的回复。暂停新发票时可清空报价并保留支持说明。主 Bot 继续按本地订单核销已发行发票的付款及退款回执。[Telegram Stars 支付流程](https://core.telegram.org/bots/payments-stars)

升级前备份 MySQL、Qdrant 数据和部署密钥，记录正在运行的镜像。使用候选镜像的 `sakura-main --migrate-platform` 在恢复副本上执行迁移。回切应用时使用已记录的旧镜像，保留兼容的新增表。功能交付范围与真实环境验收记录见 [3.0 交接文档](../docs/saas-3.0-handoff.md)。


## 空间 Wiki 的生成与审校

空间 Wiki 支持由租户所有者或租户管理员提交 AI 生成任务。平台模式分别使用现有模型池中的「Wiki 生成」和「Wiki 审校」用途。为两种用途绑定不同的模型，在模型列表中保存对应价格，然后由租户启用 AI。租户也可以选用自己的 BYOK 凭据和两个不同的模型。构建与审校按真实 Token 各自记账。

原地 SaaS 主进程和独立控制面均消费 MySQL 任务队列。构建只写待人工审批的修订，来源编辑、保护状态、授权或发起者权限变化都会重新校验。工单显示 `uncertain` 时，先在推理账单核对供应商回执；需要重新生成时由管理员单独提交任务。相同请求键会返回原有任务。

### 自定义域名

在原服务配置 `SAKURA_WIKI_PLATFORM_ORIGIN=https://控制台域名`，沿用 Telegram OIDC 现有回调主域。启用后对外提供控制台的域名以此设置为准。租户通过空间的域名设置获取 DNS TXT 记录。将该域名的 HTTPS 流量转发到原 WebUI 并保留 Host，配置对应证书，然后在空间页验证 TXT。租户域名只提供绑定空间的阅读和登录入口。

请保留 TXT 记录。服务每天复核域名，权属记录被移除时会停用该绑定及读者会话。DNS 暂时不可用时会重试，上一次成功验证最长有效 30 天。登录在控制台主域完成，30 秒的一次性交换码绑定目标域、浏览器和平台会话。目标域只签发本域的读者 Cookie，实际读取会重新核验成员和空间授权。

## 套餐与线下收款

托管钱包和套餐均支持 Stripe 一次性付款。租户可在账单页选择充值，或预付一个月或一年的套餐。年度金额为月价乘以 12，月度赠金按服务月发放。新购买的服务期接在已有付费期限之后，按首日的日历日期续算，遇到短月取该月末日。账单页展示已购买的当前与未来服务期。

银行转账或其他渠道到账后，平台所有者可在「租户订阅」选择租户、套餐和期限，录入到账金额与收款凭证编号。核销会记录操作人，并以凭证编号去重。当前租户看到的套餐、社区与成员配额取自生效中的服务期。公网真实支付需另行配置并验收商户账号。


## 对象存储与社区工作流

私有媒体使用专用 S3 兼容桶。设置 `OBJECT_STORAGE_DRIVER=s3` 以及 `S3_ENDPOINT`、`S3_BUCKET`、`S3_REGION`、`S3_ACCESS_KEY_ID`、`S3_SECRET_ACCESS_KEY`，临时凭据还可提供 `S3_SESSION_TOKEN`。桶保持私有，应用凭据仅可操作本桶的对象。版本化桶需要读取版本状态、列举版本和删除对象版本的权限。

社区工作流位于 `/workflows`。选择社区和触发事件后，为匹配及未匹配分支配置步骤。预演使用样本文本，只展示分支与步骤。保存并启用后，手动运行需选择受管资产，Cron 使用租户时区。通知、审批和失败重试位于同一页面。标签动作需配置者授予写权限。工作流的运行顺序按资产隔离，同一资产等待审批期间，其他资产可继续运行。


## 社区 API 与签名 Webhook

在「外部集成」中选择社区，再创建 API 密钥。密钥固定归属该社区，每次请求重新检查签发人的成员身份。控制台只在创建或轮换时展示完整密钥。默认每分钟每把密钥最多 120 次、每租户共 600 次，超限返回 `429`。每个租户最多保留 32 把密钥和 16 个 Webhook。

| Scope | 接口 |
| --- | --- |
| `assets.read` | `GET /api/v1/external/communities/{community_id}/managed-chats` |
| `workflows.read` | `GET /api/v1/external/communities/{community_id}/workflows` |
| `workflows.run` | `POST /api/v1/external/communities/{community_id}/workflows/{workflow_id}/runs`，提交 `{"managed_chat_id":"…"}`，使用 `Idempotency-Key`，工作流触发类型选择「外部 API 触发」 |

可从控制面 `/api/v1/external/openapi.json` 下载 OpenAPI 描述并导入客户端工具。下载描述无需密钥。

请求使用 `Authorization: Bearer <社区密钥>`。工作流审批和账务管理通过平台会话进行。

外部触发的工作流绑定提交请求时的密钥版本。密钥撤销、轮换或到期后，尚未执行的后续步骤会在复验时取消。等待审批的外部任务会定期复验。相同发起人使用相同密钥 ID 和 `Idempotency-Key` 重试，仍会返回原任务编号。如需用新密钥重新运行，请使用新的幂等键。

出站 Webhook 按订阅的社区和事件类型推送 JSON 元数据，包括受管资产 ID、事件时间以及适用的消息 ID、归档修订号。接收端应以 `X-Sakura-Event-ID` 去重，验证 `X-Sakura-Timestamp` 的新鲜度，使用界面签发的 UTF-8 密钥对 `timestamp + "." + 原始请求字节` 计算 HMAC-SHA256，并以常数时间比较 `X-Sakura-Signature` 中 `sha256=` 后的小写十六进制摘要。验签后返回 2xx。网络中断、408、429 和 5xx 在 24 小时内最多尝试八次。每个租户同时最多有一笔进行中的投递，消费者优先调度最近最少获服务的租户。配置地址须为公网 HTTPS，服务在实际建连时复核 DNS 结果。投递状态和人工重试入口均位于原社区的集成页。

## 租户设备上的 Edge Relay

在控制面设置 `SAKURA_EDGE_RELAY=true`。设备只向操作员指定的 HTTPS Origin 发起请求。平台主 Bot 或已绑定的 Custom Bot 需要具备目标频道的管理员权限，以便在发放任务和接收回填时核验频道内容保护状态与授权人的 Telegram 管理员身份。设备与服务器请保持时间同步，签名的时间偏差上限为 90 秒。

独立控制面如需用主 Bot 核验频道索引的 Edge 历史补采，可显式设置 `SAKURA_MAIN_HISTORY_RPC=true`，并为该进程提供 `TELEGRAM_API_ID`、`TELEGRAM_API_HASH` 和现有 `TELEGRAM_BOT_TOKEN`。该开关默认关闭。RPC 客户端只按候选 ID 读取消息，使用进程内存会话，Webhooks 继续由现有接收器处理。控制面重启后会重新登录。如果主 Bot 尚未连接或无权读取指定消息，历史补采暂不可用。

1. 在「Telegram 账号 → Edge Relay」创建配对码。租户管理员须先关联自己的 Telegram 身份。配对码有效五分钟。
2. 在自己的终端运行 `sakura-worker edge pair --origin https://console.example.com --device <控制台设备ID>`。按提示设置本地状态文件口令并输入配对码。将终端打印的完整公钥指纹粘贴回控制台确认。
3. 在设备本机配置自己的 `TELEGRAM_API_ID`、`TELEGRAM_API_HASH`，执行 `sakura-worker edge login`。使用本人 Telegram 扫描终端二维码。如有两步验证，密码与 SRP 计算均留在本机。
4. 在设备上执行 `sakura-worker edge allow --channel=-1001234567890 --days=30`，仅授权此频道从任务创建时间起最多回溯 30 天。新版设备与服务端续跑同一任务时沿用该时间范围和已确认游标，任务有效期为 7 天。首次解析已加入的私有频道时可追加 `--private-invite`，在终端输入邀请链接。设备不会自行加入频道。
5. 开启该频道的社区私有归档，从账号页给此设备创建历史回填任务，运行 `sakura-worker edge run`。每页最多检查 40 条消息。设备读取前后都核验当前真实频道 ID、管理权限和内容保护标记；服务器也在回写前通过 Bot API 检查。任务断开后从服务端已确认的游标恢复。

本地会话、设备私钥、频道邀请提示和 access hash 保存在口令加密的状态文件中。可用 `--state <文件>` 隔离不同设备配置，守护进程可通过 `--passphrase-file <本地受保护文件>` 解锁。每个配置同时只允许运行一个进程。一次性运行使用 `edge run --once`，撤销某个频道的本地许可使用 `edge deny --channel=<ID>`，密钥轮换使用 `edge rotate`，查看非敏感状态使用 `edge status`。修改本地配置或轮换前先停止正在使用相同状态文件的进程。

公开频道分发在「内容分发与转发」配置。选择公开来源、已配对设备和受管目标频道，保存规则后从设置复制 `edge allow` 命令。在配对设备授权频道并运行 `sakura-worker edge run`，再启用规则。设备使用本地会话采集，平台发送 Bot 完成复制或 AI 改写投递。

在控制台解除配对会立即拒绝原设备签名并取消待处理任务。设备端的 `edge unlink` 会撤销云端授权、尝试注销本机 Telegram 设备会话并删除加密状态文件。若已在 Telegram「设置 → 设备」手动注销，可用 `edge forget` 删除本地配置。设备回填到私有归档的消息版本仅供该租户使用，平台共享知识索引会排除这些版本。


## 运行配置、回切与监控

V28 起，主 Bot、助手和控制台使用默认租户的 MySQL 运行配置。第一次启动读取本地 `data/config.json`，验证后使用信封加密保存。现有文件保留为导入源。后续保存会锁定配置行、更新版本，并保留最近 20 个加密历史版本。可在服务器用 `sakura-main --restore-default-config <历史版本> --expected-config-version <当前版本>` 恢复为新版本，冲突时会拒绝覆盖。Redis 广播只包含命名空间。通知丢失时各副本会重新检查数据库版本。未配置 Redis 的自部署每秒检查版本。

总结时间、排除的消息 ID 和投票重新生成状态使用独立的事务文档。多个实例可以安全累计投票，原有时间和消息 ID 格式仍可读取。旧的本地状态文件不会在每次启动时覆盖数据库中的新状态。单实例自部署若有意继续用文件作为真实配置，可显式设置 `SAKURA_CONFIG_BACKEND=file`。

自部署未配置 `SAKURA_MASTER_KEK` 时，在 `data/.sakura-secrets/keyring` 生成随机密钥，并保留迁移时使用的旧派生密钥供历史凭据解密。应一并备份这个私有目录。在尚未迁移的旧实例，更换 Bot Token 或签名密钥前先迁移并验证历史凭据。托管部署需要显式的稳定主密钥。

用 `sakura-main --migrate-default-config` 可预先执行导入。回切到文件配置版本前，用当前镜像执行 `sakura-main --export-deployment-state /私有目录/新目录` 导出一致的 `config.json` 和已有的两种隐藏状态文件。导出目标需为新目录，文件中含部署凭据。回切旧程序时，需将 `data/.sakura-secrets/keyring` 中的密钥环通过受保护的 `SAKURA_MASTER_KEK` 配置提供给旧程序，才能读取迁移后新保存的凭据。

`REDIS_URL` 连接本部署的私有 Redis 或 Valkey。`REDIS_NAMESPACE` 可分隔同一缓存实例上的多个部署。配置了 Redis 后，登录限流使用跨副本滑动窗口。缓存故障时认证接口返回 503。未配置 Redis 的托管控制台使用 MySQL 共享认证窗口。单实例自部署默认使用内存限流。`/api/health/ready` 检查 MySQL、已配置的 Redis 和 Qdrant。Qdrant 探针用配置中的凭据读取集合列表。平台所有者可在 `/admin/operations` 查看构建、数据库、队列与配置版本。

为 `SAKURA_METRICS_TOKEN` 配置独立随机值后，Prometheus 可以用 Bearer 认证读取 `GET /metrics`。指标包含按固定入口划分的 HTTP 耗时、按账号类型聚合的 Telegram 收件积压、工作流积压与死信、当前账务预占，以及近 24 小时已结算的 Token 和费用。`sakura_operations_snapshot_up` 为 0 时，本次详细数据库采样失败，进程和既有数据库指标仍可读取。

各运行角色在同一 MySQL 库累计 Telegram 上游限流响应和向量库检索耗时。FloodWait 计数按协议和账号类型汇总，向量耗时按 Qdrant 或 SQLite 分桶。托管 UserBot 在线人数取身份已核验、连接就绪且观测期限和租约有效的账号，在线率以已授权的就绪账号为分母。运行观测查询失败时，`sakura_runtime_observations_up` 为 0。计数每十秒批量写入，数据库写入结果未确认的批次会跳过重放。

应用日志沿用现有时间、级别和组件前缀，并写入 `tenant_id`、`community_id`、`actor_id`、`trace_id` 和 `account_id`。进程级日志中无法归属的字段留空。Web API 响应的 `X-Request-ID`、V1 响应体的 `request_id` 和访问日志的 `trace_id` 使用同一个服务端编号。访问日志记录注册路由。Telegram 持久化更新和工作流重试可以按其 `trace_id` 查找。凭据字段、常见凭据格式及带凭据的 URL 在写入控制台和文件前脱敏，助手异常日志记录更新编号及异常类型。

MySQL 生命周期工作进程并行领取不同租户的注销任务，导出由独立消费者处理。领取时跳过其他工作进程锁定的行，慢对象或向量清理期间释放数据库连接。只有仍持有原租约的工作进程可以写回清理进度。

启用 Redis 时，注销会先清除租户的发送限流桶和其独占 Custom Bot 的限流状态，再释放自定义 Bot 归属。共享 Bot 的全局及对话限流继续使用已有桶。散列标记在 25 小时后自动过期，用于挡住旧发送任务写回已清理的状态。Redis 不可用时，任务保留 Custom Bot 归属并延后重试。
