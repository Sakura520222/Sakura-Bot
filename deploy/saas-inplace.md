# 在已有 Sakura-Bot 实例上启用 SaaS

在原 Compose 项目目录升级现有的 `sakura-summary-bot`。应用继续使用原容器名、WebUI 监听端口、反向代理、MySQL 库及 `data/`、`logs/` 挂载。已有平台账号、Telegram 身份、社区、账单和 Wiki 均沿用原库。

1. 记录 `docker compose ps`、当前镜像、端口和挂载。备份原数据库、`.env`、`data/.env`、Compose 覆盖文件、已有会话与加密密钥。先在恢复副本上运行候选镜像的 `sakura-main --migrate-platform` 和 `--migrate-default-config`。
2. 在原来的 `data/.env` 设置 `SAKURA_DEPLOY_MODE=saas`、`SAKURA_IN_PLACE=true`、`SAKURA_MULTI_REPLICA=false` 和 `QA_BOT_EXEC_MODE=subprocess`。保留原 MySQL 参数、两个 Bot Token、OIDC 来源、客户端密钥和会话签名配置。使用同一个 `SAKURA_MASTER_KEK` 密钥环；从自部署迁移时须包含历史密钥版本。原主 Bot 继续收 MTProto 更新，原 QA 继续长轮询。
3. 在同一项目配置 Redis、Qdrant 和 S3。如果沿用已有数据服务，直接配置其连接参数。如果接管已有 Docker 数据卷，可将 [原实例 Compose 覆盖文件](compose.inplace.yml) 加入原项目的 Compose 文件列表。在 `.sakura/inplace/` 分别准备仅相应服务可读的 `cache.env`、`qdrant.env`、`objects.env`。其中存放 `REDIS_PASSWORD`、`QDRANT__SERVICE__API_KEY` 及 MinIO 管理凭据。应用使用自己的桶级 S3 凭据。在项目 `.env` 中指定三个既有卷名和 `SAKURA_OBJECT_IMAGE`，先停止原卷的写入者，再由原项目接管。同一数据卷只能同时挂载给一个写入服务。
4. 将原项目的 `SAKURA_BOT_IMAGE` 指向候选镜像。V28 的运行配置和隐藏状态可用 `sakura-main --export-deployment-state <新的私有目录>` 导出回切副本。原本使用 LocalFS 的媒体可通过 `sakura-main --adopt-local-media` 复制到已配置的私有桶。命令逐条核对源与目标的大小和摘要，再切换原对象引用，保留源文件。存在旧私有 SQLite 向量分区时，还须先迁移并校验其数据。
5. 通过原目录的 `docker compose up -d` 启动服务。复核原入口的 `/api/v1/auth/session`（`deploy_mode=saas`）、`/api/health/ready`、既有登录、公开 Wiki、受保护接口和主/助手进程。原库已有所有者时继续使用其登录。公开 `/api/v1/auth/setup` 在托管模式返回 403。

### 回切到旧版本

回切到已验证兼容当前数据库迁移版本的上一 SaaS 镜像时，使用上版镜像和 Compose 配置，并保留当前租户数据。复查主 Bot 和 QA 的接收模式以及 WebUI、数据库和投递回执。

回切到 `v2.6.4` 时，用升级前的完整备份恢复独立旧库、Compose 配置和原数据目录。旧版总结读取和定期删除按全表范围执行，运行旧镜像前应确认它连接的是恢复后的旧库。先在隔离恢复副本验证启动与读写，再切换原服务。

保留当前 SaaS 数据库的独立备份。需要留存升级后变更时，可用 `sakura-main --export-deployment-state <新的私有目录>` 导出配置、水位线、投票状态及已入库的提示词，另行核对要迁回旧版的数据。

多进程部署先升级所有投递工作器，再启用转发人工审核。回切到 V57 之前的镜像前，先停用开启人工审核的转发规则，并确认这些规则的在途投递已结束。

托管模式通过健康检查和日志报告启动状态。需要向原 Telegram 管理员发送启动通知时，可显式设置 `SAKURA_NOTIFY_STARTUP=true`。自部署默认继续发送原通知。

首次平台所有者由部署者在服务器用 `sakura-main --bootstrap-owner` 建立。自部署如需在 WebUI 创建首个管理员，先在服务端配置至少 32 字符的随机 `WEBUI_SETUP_TOKEN`。已有管理员仍使用原密码登录。

### 核对反向代理与登录限流

将 `TRUSTED_PROXIES` 限定为应用实际连接的代理 IP 或网段。最后一跳代理需用观察到的客户端地址生成 `X-Forwarded-For`，多级代理需依次校验并追加来源。Cloudflare 直接回源时，应用仅在可信链路显示 Cloudflare 边缘节点后读取 `CF-Connecting-IP`。代理已经归一化地址时，直接传递归一化后的 `X-Forwarded-For`。

更换入口后，用两条受控 HTTPS 会话核对客户端地址分别落入各自的限流窗口。将对外访问留在反向代理入口，应用监听端口只供最后一跳代理连接。使用 Tunnel 或其他中继时，在转发之前完成该路径的来源校验。 [Caddy 请求头处理](https://caddyserver.com/docs/caddyfile/directives/reverse_proxy#headers) · [Cloudflare 回源地址](https://www.cloudflare.com/ips/)

### 停用原地 SaaS 的旧管理员登录

先用平台所有者密码或 Telegram OIDC 在新浏览器会话中登录。确认 `/api/v1/auth/session` 返回 `is_platform_owner=true` 和 `legacy_admin_access=true`，并能读取原 Guard 与原 Wiki 的管理信息。保留一份权限受限的原 `data/.env`，然后在同一 Compose 项目的 `data/.env` 加入 `SAKURA_LEGACY_ADMIN_AUTH=false` 并重建原 WebUI 服务。

重建后，用平台账户重新登录并核对同一组权限。`legacy_token_auth` 应为 `false`。此前签发的旧 Cookie、Bearer 和 URL Token 无法访问管理接口。此开关由启动配置读取。需要恢复兼容时，从原环境备份还原该设置并重建原服务。独立 SaaS 控制面始终关闭旧登录。

### 将应用环境参数迁到后台

支持迁移的应用参数在原地 SaaS 启动时导入现有的 MySQL 加密配置库。「模型与提示词」统一管理厂商凭据、默认模型、用途模型、嵌入和重排设置。保存检索设置后可选择「应用检索配置」重启原进程组。「AI 助手」管理助手配额。「平台运维 → 运行配置 → 部署配置」提供举报管理员、监控令牌和助手用户名的编辑入口。云端 UserBot 通过 Telegram 账号页的开关管理。敏感值可在各自的配置入口替换或清除。

MySQL 连接、主密钥、Bot 凭据、接收方式、对外监听和基础设施连接由启动环境提供。新版服务通过健康检查后，核对 `data/.env` 中已经入库且值一致的应用参数：

```bash
docker exec sakura-bot sakura-main --migrate-deployment-env=check
docker exec sakura-bot sakura-main --migrate-deployment-env="$plan_sha256"
```

从第一条命令的 JSON 结果取得 `plan_sha256`。执行命令以私有文件备份原 `.env`，再移出核对通过的键。输出包含键名与备份路径。回切到本功能上线前的镜像时，先恢复这份完整 `.env`。

原地 SaaS 的「平台运维 → 系统运维 → 部署配置 → 支付渠道」使用独立的加密配置文档保存 Stripe、Paddle 和 Telegram Stars 参数。首次启动导入现有商户参数；之后按后台的草稿、应用版本和原进程组重启生效。通用 `.env` 清理命令不移出商户键，原文件可用于旧镜像回切。Telegram Stars 还要求主 Bot 已接入 Webhook。

回切至统一模型配置上线前的镜像时，恢复该次部署备份中的两份加密配置 `runtime_config_v1` 和 `deployment_environment_v1`。这两份配置分别保存旧模型定义和旧部署参数。

### 接入原 Guard 群组

在原容器中核对已启用的旧 Guard 群组。主 Bot 权限和 `REPORT_ADMIN_IDS` 中的管理员归属沿用社区绑定的 Telegram 校验。已归属其他社区或租户的群组计入冲突。

```bash
docker exec sakura-bot sakura-main --adopt-original-guard-groups=check
docker exec sakura-bot sakura-main --adopt-original-guard-groups="$plan_sha256"
```

第二条命令的 `plan_sha256` 取自第一条命令的 JSON 结果。执行时重新核对权限和启用群组，并在同一事务接入默认社区。结果中的 `new_assets` 是本次写入的资产 ID，可供部署核对。

### 使用原 Bot 账号接收 Webhook

原项目可以通过 `SAKURA_ORIGINAL_PROCESS_GROUP=true`、`SAKURA_WORKER_MODE=external` 启动原 WebUI、平台工作器和 QA。三者由原服务统一启动和停止，外部继续通过原 WebUI 端口访问。

1. 记录两个原 Bot 的 `getWebhookInfo` 状态，备份原 Compose 参数和 `data/.env`。为各个 Webhook 配置独立密钥，给内部 Wiki 助手配置单独的 `INTERNAL_SERVICE_SECRET`。外部 HTTPS 地址仍指向原 WebUI。
2. 原 QA 开启 `QA_BOT_EXEC_MODE=external`、`QA_BOT_TRANSPORT=webhook`，并设置 `ASSISTANT_WEBHOOK_PUBLIC_URL` 为 `https://原站点/webhooks/telegram/bot/assistant`。由原 Compose 重建服务，让旧长轮询退出并等待新 QA 启动。使用 `docker exec sakura-bot sakura-qa --register-webhook` 注册。命令检查同一 Bot 是否有可用的 QA 工作进程、当前注册地址和长轮询积压。
3. 主 Bot 首次进入 Webhook 模式前，先运行包含 V44 回执的 MTProto 版本。Telegram 仍有积压时，等待数据库连续保留至少 24 小时的原接收回执。完成备份和 V46 迁移后，让候选二进制读取用于替换的 `SAKURA_MAIN_TRANSPORT=webhook`、`TELEGRAM_WEBHOOK_SECRET`、`TELEGRAM_WEBHOOK_PUBLIC_URL=https://原站点/webhooks/telegram/bot/main`，并在原 MTProto 接收器仍在线时执行 `sakura-main --prepare-main-webhook`。准备命令核准后，原项目在五分钟内重建同一个服务。替换进程以 MTProto 纯 RPC 模式运行，消费本次交接记录并注册 Webhook。
4. 回切前核对 Telegram 和数据库中正在投递的更新。调用 `deleteWebhook` 时保留待投递更新，核对返回地址为空。数据库收件队列排空后，在原 Compose 恢复环境并重启原进程组。[Telegram Bot API](https://core.telegram.org/bots/api#deletewebhook)

原 `8081` 已运行 V46 接收交接功能时，可在原 Compose 目录用 [主 Bot 切换脚本](original-main-webhook.py) 执行第 3 步。将这一步的三个主 Bot 配置项放在权限为 `0600` 的独立文件：

```bash
python3 deploy/original-main-webhook.py --check /path/to/main-webhook.env
python3 deploy/original-main-webhook.py --apply /path/to/main-webhook.env
```

如果已确认反向代理连接地址发生变化，可在同一私有文件中加入 `TRUSTED_PROXIES`，随接收方式和应用镜像一并切换。此项随旧 `data/.env` 备份与回切。

`--check` 读取当前接收状态。通过后运行 `--apply` 会备份原 `data/.env`，用当前镜像替换原 Compose 服务，并核对原端口、主 Bot 与 QA 的 Telegram 接收状态及 QA 消费连接。返回码 2 表示交接条件仍待满足，或 Webhook 已注册、当前接收器尚未留下经过鉴权的入库回执。后一种情况会显示 `main_delivery=awaiting_receipt`，等正常更新到达后可用 `--check` 再核对。

Webhook 已启用时，`main_processing_sample` 对本次切换后更新编号最大的至多 100 条鉴权回执，按原处理链和托管收件箱分别计数。`original.delivered` 与 `managed.done` 表示对应处理器已结束。`managed.not_recorded` 表示未找到对应的托管队列记录。`ignored` 可以是仅保留元数据的回执。核对具体转发、归档或群管是否生效时，继续查对应的业务回执。处理计数只用于诊断。

要在同一次重建中部署已验收的本地候选镜像，在 `--check` 和 `--apply` 命令中都加入 `--candidate-image <镜像标签> --candidate-id <完整的 sha256 镜像 ID>`。预检核对镜像 ID、运行配置及 Compose 所选的服务镜像。执行时备份两份环境配置、MySQL 和当前实际提供的 WebUI 文件，在原接收器在线时申请交接许可，再用候选镜像重建原服务。

只有主 Bot 的上游 Webhook 地址为空、收件队列已排空且没有启用人工审核的规则时，才允许自动回切旧镜像。回切时一并恢复原环境配置及 WebUI 文件。

### 保留现有 Webhook 升级应用

主 Bot 和 QA 已经使用 Webhook 时，先在隔离数据库演练候选镜像的迁移与应用回切。以下以 V82 升至 V87 为例。`settings` 指向上节的私有配置文件，两个镜像 ID 均使用完整的 `sha256:` 值。

```bash
python3 deploy/original-main-webhook.py --check --application-upgrade \
  --candidate-image "$candidate_tag" --candidate-id "$candidate_id" \
  --current-image-id "$current_image_id" --source-schema 82 --target-schema 87 "$settings"
```

预检通过后，将 `--check` 换成 `--apply` 可重建原服务。脚本备份数据库、环境文件和当前提供的 WebUI，核对 Compose 只改镜像，重启后检查目标数据库版本、WebUI 和两个 Webhook。`new_main_receipt=awaiting_receipt` 表示应用已启动，仍需观察一条重启后写入的鉴权回执才能确认新进程接到了 Telegram 更新。

自动回切恢复原镜像，保留数据库中的迁移和已接收消息。V87 新增的索引专用任务须等支持该任务的工作器重新上线后继续处理。
