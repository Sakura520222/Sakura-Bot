# 在已有 Sakura-Bot 实例上启用 SaaS

在原 Compose 项目目录升级现有的 `sakura-summary-bot`。应用继续使用原容器名、WebUI 监听端口、反向代理、MySQL 库及 `data/`、`logs/` 挂载。已有平台账号、Telegram 身份、社区、账单和 Wiki 均沿用原库。

1. 记录 `docker compose ps`、当前镜像、端口和挂载。备份原数据库、`.env`、`data/.env`、Compose 覆盖文件、已有会话与加密密钥。先在恢复副本上运行候选镜像的 `sakura-main --migrate-platform` 和 `--migrate-default-config`。
2. 在原来的 `data/.env` 设置 `SAKURA_DEPLOY_MODE=saas`、`SAKURA_IN_PLACE=true`、`SAKURA_MULTI_REPLICA=false` 和 `QA_BOT_EXEC_MODE=subprocess`。保留原 MySQL 参数、两个 Bot Token、OIDC 来源、客户端密钥和会话签名配置。使用同一个 `SAKURA_MASTER_KEK` 密钥环；从自部署迁移时须包含历史密钥版本。原主 Bot 继续收 MTProto 更新，原 QA 继续长轮询。
3. 在同一项目配置 Redis、Qdrant 和 S3。如果沿用已有数据服务，直接配置其连接参数。如果接管已有 Docker 数据卷，可将 [原实例 Compose 覆盖文件](compose.inplace.yml) 加入原项目的 Compose 文件列表。在 `.sakura/inplace/` 分别准备仅相应服务可读的 `cache.env`、`qdrant.env`、`objects.env`。其中存放 `REDIS_PASSWORD`、`QDRANT__SERVICE__API_KEY` 及 MinIO 管理凭据。应用使用自己的桶级 S3 凭据。在项目 `.env` 中指定三个既有卷名和 `SAKURA_OBJECT_IMAGE`，先停止原卷的写入者，再由原项目接管。同一数据卷只能同时挂载给一个写入服务。
4. 将原项目的 `SAKURA_BOT_IMAGE` 指向候选镜像。V28 的运行配置和隐藏状态可用 `sakura-main --export-deployment-state <新的私有目录>` 导出回切副本。原本使用 LocalFS 的媒体可通过 `sakura-main --adopt-local-media` 复制到已配置的私有桶。命令逐条核对源与目标的大小和摘要，再切换原对象引用，保留源文件。存在旧私有 SQLite 向量分区时，还须先迁移并校验其数据。
5. 通过原目录的 `docker compose up -d` 启动服务。复核原入口的 `/api/v1/auth/session`（`deploy_mode=saas`）、`/api/health/ready`、既有登录、公开 Wiki、受保护接口和主/助手进程。原库已有所有者时继续使用其登录。公开 `/api/v1/auth/setup` 在托管模式返回 403。

应用回切使用升级前的镜像和 Compose 配置。回切到文件配置的版本前，应把迁移后新增的运行配置和状态导出到私有目录。原库的增量迁移与备份一并保留。

托管模式通过健康检查和日志报告启动状态。需要向原 Telegram 管理员发送启动通知时，可显式设置 `SAKURA_NOTIFY_STARTUP=true`。自部署默认继续发送原通知。
