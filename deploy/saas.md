# Sakura-Bot 托管控制台部署

`sakura-main --control-plane` 提供租户登录、邀请、社区与资产、模型与钱包、私有索引 API 和 WebUI。两份控制台可以共用 MySQL 和 Qdrant。原有 `docker-compose.yml` 继续启动主 Bot、助手与自部署管理界面。

## 首次启动

在仓库根目录运行以下命令。`deploy/.env` 保存本实例的密码和密钥，权限为仅当前用户可读。部署目录需包含当前版本的源码或已构建的镜像。

```sh
umask 077
( set -C
  {
    echo "MYSQL_PASSWORD=$(openssl rand -hex 32)"
    echo "MYSQL_ROOT_PASSWORD=$(openssl rand -hex 32)"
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
docker compose --env-file deploy/.env -f deploy/compose.saas.yml up -d qdrant
docker compose --env-file deploy/.env -f deploy/compose.saas.yml up -d --no-deps --build control-plane
```

控制台读取 `QDRANT_URL` 与 `QDRANT_API_KEY`。内置 Qdrant 仅通过 Compose 网络访问。扩展副本时为入口部署负载均衡器，并在各副本使用同一数据库、Qdrant 和 `SAKURA_MASTER_KEK`。单节点 Compose 的固定回环端口用于首个实例。

## 功能配置

| 功能 | 部署设置 |
| --- | --- |
| Telegram 控制台身份 | `WIKI_LOGIN_ENABLED`、`WIKI_LOGIN_ORIGIN`、`WIKI_TELEGRAM_CLIENT_SECRET`、`QA_BOT_TOKEN`，在 Telegram 注册 `https://<域名>/api/wiki/account/callback`。`PLATFORM_OWNER_TELEGRAM_IDS` 指定允许映射为平台所有者的数字账号 |
| 主 Bot 接入 | `TELEGRAM_BOT_TOKEN`、`TELEGRAM_WEBHOOK_SECRET`。提供 `TELEGRAM_WEBHOOK_PUBLIC_URL=https://<域名>/webhooks/telegram/bot/main` 时，控制台消费服务向 Telegram 注册 Webhook。应为同时运行的独立部署配置不同 Bot |
| 租户自有 Bot | `CUSTOM_BOT_WEBHOOK_ORIGIN` 指向本实例的公开 HTTPS 来源。租户管理员在 Telegram 账号页接入、轮换或停用自己的 Bot |
| 租户 BYOK | 用稳定的 32 字节 `SAKURA_MASTER_KEK` 加密保存。保留密钥及其版本用于恢复备份 |
| 平台 AI | 设置 `SAKURA_PLATFORM_AI_BASE_URL`、`SAKURA_PLATFORM_AI_API_KEY`、`SAKURA_PLATFORM_AI_MODEL`，由平台所有者在 `/admin/pricing` 发布价格版本 |
| Stripe 钱包充值 | `STRIPE_SECRET_KEY`、`STRIPE_WEBHOOK_SECRET` 和 `STRIPE_RETURN_URL=https://<域名>/billing`。在 Stripe 配置 `/api/v1/payments/webhook/stripe`，订阅 `checkout.session.completed` 和 `checkout.session.async_payment_succeeded` |

升级前备份 MySQL、Qdrant 数据和部署密钥，记录正在运行的镜像。使用候选镜像的 `sakura-main --migrate-platform` 在恢复副本上执行迁移。回切应用时使用已记录的旧镜像，保留兼容的新增表。功能交付范围与真实环境验收记录见 [3.0 交接文档](../docs/saas-3.0-handoff.md)。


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

请求使用 `Authorization: Bearer <社区密钥>`。工作流审批和账务管理通过平台会话进行。

出站 Webhook 按订阅的社区和事件类型推送 JSON 元数据，包括受管资产 ID、事件时间以及适用的消息 ID、归档修订号。接收端应以 `X-Sakura-Event-ID` 去重，验证 `X-Sakura-Timestamp` 的新鲜度，使用界面签发的 UTF-8 密钥对 `timestamp + "." + 原始请求字节` 计算 HMAC-SHA256，并以常数时间比较 `X-Sakura-Signature` 中 `sha256=` 后的小写十六进制摘要。验签后返回 2xx。网络中断、408、429 和 5xx 在 24 小时内最多尝试八次。每个租户同时最多有一笔进行中的投递，消费者优先调度最近最少获服务的租户。配置地址须为公网 HTTPS，服务在实际建连时复核 DNS 结果。投递状态和人工重试入口均位于原社区的集成页。
