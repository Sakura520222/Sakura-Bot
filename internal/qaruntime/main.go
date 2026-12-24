// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

// sakura-qa：qa_bot.py（Python QA 子进程）的单二进制 Go 替代。
//
// 启动序列逐项对齐 qa_bot.py 与设计 cont-2 §11：
//
//  1. 配置快照（env + data/.env override + config.json 首读，import 期语义）；
//  2. 组件日志（stdout + logs/components/qa-bot.log 双写）；
//  3. 语言设置与 QA_MENU_APPEAL 文案求值（core/config.py:438 的 import 期语义）；
//  4. QA_BOT_TOKEN 缺失 → error + exit 1；QA_BOT_ENABLED 非 true → exit 0
//     （qa_bot.py:96-103）；
//  5. GOMEMLIMIT 默认 96MiB（env 可调）经 debug.SetMemoryLimit（README 硬规则 5）；
//  6. 单例组（quota → 会话 → 引擎 → 用户系统，qa_bot.py:109-117 构造顺序）；
//  7. MySQL 池 + 业务 DDL + guard schema（post_init，qa_bot.py:943-947；
//     失败非零退出）；
//  8. set_my_commands 16 条（qa_bot.py:950-967；失败仅记日志不退出，R18）；
//  9. 分发链注册 + 两个 ticker goroutine（申诉 5s/first 5s；通知 30s/first 10s）；
//  10. b.Start(ctx) 长轮询。
//
// 信号：SIGTERM/SIGINT → cancel → 停轮询与 ticker → 等在途 handler ≤3s →
// 关 MySQL → exit 0，全程 ≤5s（process_manager.py:103-115 硬约束）。
package qaruntime

import (
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/sharedcache"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/runtimeconfig"

	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/db/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/engine"
	"github.com/Sakura520222/Sakura-Bot/internal/handlers"
	"github.com/Sakura520222/Sakura-Bot/internal/httpbridge"
	"github.com/Sakura520222/Sakura-Bot/internal/i18n"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/opmetrics"
	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/logging"
	"github.com/Sakura520222/Sakura-Bot/internal/media"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/sessions"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/qauser"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/Sakura520222/Sakura-Bot/internal/vectors"
)

// shutdownGrace 等待在途 handler 的上限（设计 §11：全程 ≤5s 预算内的 3s）。
const shutdownGrace = 3 * time.Second

// defaultMemoryLimit GOMEMLIMIT 未配置时的默认值（96MiB，README 硬规则 5）。
const defaultMemoryLimit = 96 << 20

// RunProcess runs the standalone assistant and returns its process exit code.
func RunProcess() int {
	// 信号：SIGTERM（主进程 stop）/ SIGINT（Ctrl-C）→ ctx 取消。
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	cfg, api := config.Default(), tg.NewDirectBotAPI().ForAccount(opmetrics.Assistant)
	if len(os.Args) == 2 && os.Args[1] == "--register-webhook" {
		call, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := registerSharedWebhook(call, cfg, api); err != nil {
			slog.Error("原 QA Webhook 注册未完成", "error", err)
			return 1
		}
		slog.Info("原 QA Webhook 已注册")
		return 0
	}
	return runQA(ctx, stop, cfg, api, nil)
}

func runQA(ctx context.Context, stop context.CancelFunc, cfg *config.Config, direct *tg.DirectBotAPI, extra []bot.Option) int {
	return runAssistant(ctx, stop, cfg, direct, extra, nil)
}

type embeddedAssistant struct {
	logger *slog.Logger
	wiki   *WikiLinks
}

type TelegramAPI struct {
	Direct  *tg.DirectBotAPI
	Options []bot.Option
}

// RunEmbedded uses the main process's initialized configuration, logging and
// Wiki services. Its cancellation cannot stop the main bot.
func RunEmbedded(ctx context.Context, cfg *config.Config, logger *slog.Logger, links *WikiLinks, api TelegramAPI) error {
	if cfg.IsSaaSMode() || cfg.QABotExternal() || cfg.QAUsesWebhook() {
		return errors.New("the in-process assistant requires self-hosted polling mode")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if logger == nil {
		logger = slog.Default()
	}
	if links == nil {
		links = &WikiLinks{}
	}
	assistant := &embeddedAssistant{logger: logger.With("component", "qa"), wiki: links}
	if code := runAssistant(ctx, cancel, cfg, api.Direct.ForAccount(opmetrics.Assistant), api.Options, assistant); code != 0 && ctx.Err() == nil {
		return fmt.Errorf("assistant exited with status %d", code)
	}
	return nil
}

func runAssistant(ctx context.Context, stop context.CancelFunc, cfg *config.Config, direct *tg.DirectBotAPI, extra []bot.Option, embedded *embeddedAssistant) int {
	var logger *slog.Logger
	var err error
	if embedded == nil {
		if err := cfg.InitForService(); err != nil {
			slog.Error("配置初始化失败", "error", err)
			return 1
		}
		logger, _, err = logging.Setup(logging.SetupOptionsFromEnv(cfg.Env))
		if err != nil {
			slog.Error("日志系统初始化失败", "error", err)
			return 1
		}
		slog.SetDefault(logger)
		defer func() {
			if h, ok := logger.Handler().(*logging.Handler); ok {
				_ = h.Close()
			}
		}()
	} else {
		logger = embedded.logger
	}

	// ── 4. 令牌与开关检查（qa_bot.py:96-103）。
	token := cfg.QABotToken()
	if token == "" {
		logger.Error("未设置QA_BOT_TOKEN环境变量")
		logger.Error("请在.env文件中配置: QA_BOT_TOKEN=your_bot_token")
		return 1
	}
	if !cfg.QABotEnabled() {
		logger.Warn("问答Bot未启用 (QA_BOT_ENABLED=False)")
		return 0
	}
	if err := cfg.ValidateQATransport(); err != nil {
		logger.Error("QA 接收配置无效", "error", err)
		return 1
	}
	externalWorkers, workerModeErr := cfg.ExternalPlatformWorkers()
	if workerModeErr != nil {
		logger.Error("QA 工作器配置无效", "error", workerModeErr)
		return 1
	}

	// ── 5. Go 运行时内存上限（README 硬规则 5；Python 无此步骤）。
	if embedded == nil {
		applyMemoryLimit(cfg, logger)
	}

	// ── 6. 单例组（qa_bot.py:109-117 构造顺序：quota → 引擎 → 会话 → 用户系统；
	// Go 侧会话管理器先于引擎构造——引擎 Deps 需要其指针，行为等价）。
	dbMgr := db.New(cfg)
	// ── 7. MySQL 池 + 业务 DDL + guard schema（post_init，qa_bot.py:943-947；
	// 失败 DatabaseError 上抛 → 进程启动失败非零退出）。
	if err := dbMgr.Open(ctx); err != nil {
		logger.Error(fmt.Sprintf("MySQL初始化失败: %v", err))
		return 1
	}
	defer func() { _ = dbMgr.Close() }()
	if err := dbMgr.InitDatabase(ctx); err != nil {
		logger.Error(fmt.Sprintf("数据库初始化失败: %v", err))
		return 1
	}
	var shared *sharedcache.Store
	if embedded == nil && cfg.UsesDatabaseConfig() {
		if err := dbMgr.RunVersionedMigrations(ctx); err != nil {
			logger.Error("初始化共享配置结构失败", "error", err)
			return 1
		}
		cache, err := sharedcache.Open(cfg)
		if err != nil {
			logger.Error("Redis 配置无效")
			return 1
		}
		defer cache.Close()
		shared = cache
		detach, err := runtimeconfig.Attach(ctx, cfg, dbMgr.PlatformDB(), database.DialectMySQL, cache)
		if err != nil {
			logger.Error("共享配置不可用", "error", err)
			return 1
		}
		defer detach()
	}
	// ── 3. 语言与申诉菜单文案（core/config.py:438 的 import 期求值语义；
	// QA_MENU_APPEAL = t("appeal.menu") 每进程只求值一次）。
	if embedded == nil {
		defer opmetrics.Start(ctx, dbMgr.PlatformDB(), logger)()
		i18n.SetLanguage(cfg.Language())
		tg.MenuAppeal = i18n.T("appeal.menu", nil)
	}

	quota, qErr := newQuotaManager(cfg, dbMgr, logger)
	if qErr != nil {
		// __init__ 期限额刷新失败 = Python ValidationError 崩溃语义。
		logger.Error(fmt.Sprintf("Bot运行出错: %v", qErr))
		return 1
	}

	// 向量存储（QA 侧纯读者；构造不触盘，首次 Search 惰性加载）。
	vecStore := vectors.New(cfg.Env.Get(config.KeyVectorDBPath))
	defer func() { _ = vecStore.Close() }()

	conversations := engine.NewConversations(dbMgr)
	users := qauser.New(dbMgr)

	if err := dbMgr.InitComments(ctx); err != nil {
		logger.Error("评论表初始化失败", "error", err)
		return 1
	}
	var releaseBilling func()
	if cfg.QAUsesWebhook() {
		releaseBilling, err = dbMgr.HoldQABillingRuntime(ctx, stop)
	} else {
		releaseBilling, err = dbMgr.HoldAssistantLease(ctx, stop)
	}
	if err != nil {
		logger.Error("无法注册 QA 计费进程", "error", err)
		return 1
	}
	var detachQA func()
	defer func() {
		if detachQA != nil {
			detachQA()
		}
		releaseBilling()
	}()
	accountID, ok := tg.BotIDFromToken(token)
	if !ok {
		logger.Error("QA_BOT_TOKEN 身份无效")
		return 1
	}
	if !cfg.QAUsesWebhook() {
		if err := checkPollingWebhook(ctx, direct, token); err != nil {
			logger.Error("QA 长轮询无法取得接收权", "error", err)
			return 1
		}
		if err := botingress.SelectQATransport(ctx, dbMgr.PlatformDB(), accountID, false); err != nil &&
			(cfg.UsesDatabaseConfig() || !botingress.QAModeTableMissing(err)) {
			logger.Error("无法持久化 QA 接收模式", "error", err)
			return 1
		}
	}
	if !cfg.QAUsesWebhook() && !cfg.MultiReplicaEnabled() {
		if err := dbMgr.RecoverReservations(ctx); err != nil {
			logger.Error("恢复消息计费失败", "error", err)
			return 1
		}
	}
	if _, err := dbMgr.RecoverAbandonedQA(ctx); err != nil {
		logger.Error("无法恢复已退出的 QA 进程预约", "error", err)
		return 1
	}
	if !cfg.QAUsesWebhook() {
		if err := dbMgr.RecoverNotificationDeliveries(ctx); err != nil {
			logger.Error("无法恢复原 QA 通知投递", "error", err)
			return 1
		}
	}
	maintenance, stopMaintenance := context.WithCancel(ctx)
	maintained := make(chan struct{})
	go func() { defer close(maintained); dbMgr.RunQAMaintenance(maintenance, logger) }()
	defer func() { stopMaintenance(); <-maintained }()
	guardRepo := guard.New(dbMgr.DB)
	if err := guardRepo.Initialize(ctx); err != nil {
		logger.Error(fmt.Sprintf("Guard schema 初始化失败: %v", err))
		return 1
	}
	// QA 计费表与 Guard 表由本进程创建，晚于主进程执行的版本化迁移：全新安装（或外部编排下本进程先启动）时
	// 它们尚未拿到 tenant_id 扩列，在此收敛一次。该操作幂等且可并发；失败不阻断助手启动，下次启动会重试。
	if err := dbMgr.EnsureLegacyTenantColumns(ctx); err != nil {
		logger.Warn("收敛存量表租户扩列失败（将在下次启动重试）", "error", err)
	}
	// SQL-backed readers capture the pool pointer, so assemble them only after Open.
	qaEngine := assembleEngine(cfg, dbMgr, conversations, vecStore, logger)
	logger.Info("问答Bot初始化完成（向量检索、Wiki、会话与用户系统）")

	// ── 8/9. Bot 构造 + 分发链注册。
	var account *qaAccount
	if cfg.InPlaceSaaS() || cfg.QAUsesWebhook() {
		var err error
		account, err = openSharedQA(cfg, dbMgr.PlatformDB(), shared, direct, logger)
		if err != nil {
			logger.Error("QA 同账号租户路由装配失败", "error", err)
			return 1
		}
		defer account.close()
	}
	disp := tg.NewDispatcher(slogBridge{logger})
	workers := cfg.QABotWorkers()
	if account != nil {
		workers = 1
	}
	botOpts := []bot.Option{
		// 全 update 类型（对齐 run_polling(allowed_updates=Update.ALL_TYPES)）。
		bot.WithAllowedUpdates(bot.AllowedUpdates(allUpdateTypes)),
		// 默认 1（保持单机向后兼容）；高并发部署可通过 QA_BOT_WORKERS 提升并发，但属于实验性开关。
		bot.WithWorkers(workers),
		// 无论 worker 数为多少，单条 update 的处理器链都必须同步顺序执行：分发链按「处理器依次返回后
		// 才进入下一个处理器」编写，异步处理器会在状态写回之前就让后续处理器读到旧值。
		bot.WithNotAsyncHandlers(),
		// 长轮询错误经 slog（库默认 log.Printf 与组件日志格式不一致）。
		bot.WithErrorsHandler(func(err error) {
			tg.ObserveAssistantBotAPIError(err)
			// The SDK's decode errors can contain the original update JSON.
			var flood *bot.TooManyRequestsError
			switch {
			case errors.As(err, &flood):
				logger.Warn("Telegram 限流，暂停长轮询", "account_id", "assistant", "retry_after_s", flood.RetryAfter)
			case errors.Is(err, bot.ErrorConflict):
				logger.Error("Telegram 长轮询接收冲突", "account_id", "assistant")
			case errors.Is(err, bot.ErrorUnauthorized):
				logger.Error("Telegram 长轮询认证失败", "account_id", "assistant")
			default:
				logger.Error("TG 长轮询错误", "account_id", "assistant", "error_type", fmt.Sprintf("%T", errors.Unwrap(err)))
			}
		}),
		bot.WithDefaultHandler(func(ctx context.Context, _ *bot.Bot, upd *models.Update) {
			disp.HandleUpdate(ctx, upd)
		}),
	}
	if workers > 1 {
		logger.Warn(fmt.Sprintf("QA_BOT_WORKERS=%d 为实验性并发：不同 update 将被并行处理，处理器链按串行分发编写，请确认共享状态可安全并发", workers))
	}
	if cfg.QAUsesWebhook() {
		client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("unexpected Telegram API redirect") }}
		botOpts = append(botOpts, bot.WithHTTPClient(0, client))
	}
	botOpts = append(botOpts, extra...)
	qaBot, err := bot.New(token, botOpts...)
	if err != nil {
		tg.ObserveAssistantBotAPIError(err)
		logger.Error("QA Bot 初始化失败", "type", fmt.Sprintf("%T", err))
		return 1
	}
	tgClient := tg.NewClient(qaBot, slogBridge{logger}, tg.DefaultAPITimeout)
	if cfg.QAUsesWebhook() {
		tgClient.UseSendGate(account.runtime)
	}
	me, err := tgClient.GetMe(ctx)
	if err == nil && me != nil && me.ID > 0 && me.Username != "" {
		disp.Verification = handlers.NewVerificationHandler(guardRepo, tgClient, me.ID, me.Username)
		go verificationHeartbeat(ctx, guardRepo, me.ID, me.Username, logger)
	} else {
		logger.Warn("无法确认助手账号，入群验证不可用")
		// Consume verification updates even when account discovery fails.
		disp.Verification = handlers.NewVerificationHandler(guardRepo, tgClient, 0, "")
	}

	// 申诉层（组 -1）。
	appealHandler := handlers.NewAppealHandler(guardRepo, tgClient, qaBot, slogBridge{logger})
	appealHandler.IsAdmin = cfg.IsAdmin

	// 投稿 FSM（ConversationHandler 移植）。
	imageTTL, err := time.ParseDuration(cfg.Env.GetDefault("QA_IMAGE_CONTEXT_TTL_SECONDS", "300") + "s")
	if err != nil {
		imageTTL = 5 * time.Minute
	}
	imageStore := media.NewStore(imageTTL)
	var drafts *handlers.SubmissionDrafts
	if cfg.InPlaceSaaS() || cfg.QAUsesWebhook() {
		keys, keyErr := runtimeconfig.KeyRing(cfg, true)
		if keyErr != nil {
			logger.Error("原 QA 草稿密钥不可用", "error", keyErr)
			return 1
		}
		records := sessions.NewStore(dbMgr.ScopedDB(), database.DialectMySQL)
		drafts = handlers.NewSubmissionDrafts(records, keys, accountID)
		imageStore = media.NewSharedStore(imageTTL, records, keys, accountID)
		go records.RunExpiry(tenant.WithContext(ctx, tenant.DefaultSelfHostedContext("bot:qa", "")), logger)
	}
	submissionHandler := handlers.NewSubmissionHandler(handlers.Deps{
		API:       handlers.TGClientAdapter{Client: tgClient},
		Store:     &submissionStore{db: dbMgr},
		Registrar: dbMgr,
		Channels:  cfg.Channels,
		Log:       logger,
		Drafts:    drafts,
	})
	// Python submission_active 回调：申诉层据此拦截进入投稿会话的用户
	//（qa_bot.py:979-981）。
	appealHandler.SubmissionActive = submissionHandler.GetUserState

	// 组 0：命令 / 菜单 / 游离按钮 / 普通文本 AI 问答。
	poolConfig, err := cfg.AIPoolConfig()
	if err != nil {
		logger.Error("AI 并发配置无效", "error", err)
		return 1
	}
	aiPool := handlers.NewAIPool(ctx, poolConfig.Workers, poolConfig.QueueCapacity, time.Duration(poolConfig.TimeoutSeconds)*time.Second)
	defer aiPool.Close()
	assistantSettings, err := cfg.AssistantSettings()
	if err != nil {
		logger.Error("助手配置无效", "error", err)
		return 1
	}
	aiPool.MaxMessages = assistantSettings.MaxMessages
	aiPool.InboxCapacity = assistantSettings.InboxCapacity
	aiPool.PerUser = assistantSettings.PerUserConcurrency
	community := &handlers.Community{Config: cfg, DB: dbMgr, TG: tgClient}
	internalSecret := cfg.InternalServiceSecret()
	if internalSecret == "" {
		internalSecret = token
	}
	var research http.RoundTripper
	if embedded != nil {
		research = httpbridge.Transport{Handler: func() http.Handler { return embedded.wiki.Research }}
	}
	queryStream := withResearch(internalSecret, cfg.WikiResearchURL(), research, qaEngine.ProcessQueryStream)
	service := &wikiWeb{quota: quota, pool: aiPool, stream: queryStream, subscription: community.WebSubscription, log: logger}
	if embedded != nil {
		detach := embedded.wiki.attachAssistant(ctx, wikiWebHandler(internalSecret, service))
		defer detach()
	} else if webui, assistant := cfg.Env.Get("WEBUI_ENABLED"), cfg.Env.Get("WIKI_ASSISTANT_ENABLED"); cfg.QAUsesWebhook() || strings.EqualFold(webui, "true") || webui == "1" || strings.EqualFold(assistant, "true") || assistant == "1" {
		address := cfg.WikiAssistantBind()
		closeWeb, err := startWikiWeb(ctx, address, internalSecret, cfg.InternalServiceSecret() != "", service)
		if err != nil {
			logger.Error("Wiki 助手桥接未启动", "error", err)
			if cfg.QAUsesWebhook() {
				return 1
			}
		} else {
			defer closeWeb()
		}
	}
	commands := handlers.NewCommands(handlers.CommandsDeps{
		Pool: aiPool, Access: community.Access, Community: community,
		TG:          tgClient,
		Users:       users,
		Quota:       quota,
		Sessions:    conversations,
		Engine:      researchEngine{stream: queryStream},
		Persona:     cfg,
		Submissions: submissionHandler,
		Log:         slogBridge{logger},
		Images:      imageStore,
		Files:       tgClient,
		AIConfig: func() llm.AIConfig {
			conf := cfg.EffectiveAIConfig("assistant")
			return llm.AIConfig{APIKey: conf.APIKey, BaseURL: conf.BaseURL, Model: conf.Model, SupportsVision: conf.SupportsVision, ReasoningEffort: conf.ReasoningEffort}
		},
	})

	// 装配分发链（字段在 Start 前赋值；WithDefaultHandler 已引用 disp）。
	disp.Appeal = appealHandler
	disp.Submission = submissionHandler
	disp.Commands = commands

	// set_my_commands 16 条（qa_bot.py:950-967；失败仅记日志不退出，R18）。
	registerBotCommands(ctx, qaBot, logger,
		account != nil && account.runtime.AssistantIndexSearchEnabled(),
		account != nil && account.runtime.AssistantPublicSearchEnabled(),
		account != nil && account.runtime.AssistantPublicAIEnabled())

	if cfg.QAUsesWebhook() {
		detachQA, err = account.runtime.AttachQAConsumer(ctx, dbMgr.QABillingRuntimeID(), disp.HandleWebhookUpdate)
		if err != nil {
			logger.Error("无法加入原 QA Webhook 消费", "type", fmt.Sprintf("%T", err))
			return 1
		}
	}
	push := handlers.NewPushJob(dbMgr, tgClient, token, slogBridge{logger})
	stopJobs := startQAJobs(ctx, cfg, dbMgr, appealHandler.RunAppealDeliver, push.Run, logger)
	defer stopJobs()
	go imageStore.Run(ctx)

	// ── 10. 长轮询主循环（阻塞至 ctx 取消；workers=1 保证在途 handler
	// 完成或随 ctx 中止后 Start 才返回）。
	logger.Info("问答Bot已启动，等待消息...", "webhook_consumer", cfg.QAUsesWebhook())
	botDone := make(chan struct{})
	go func() {
		if cfg.QAUsesWebhook() {
			if err := account.runtime.RunQAWebhook(ctx, externalWorkers); err != nil && ctx.Err() == nil {
				logger.Error("QA Webhook 消费者停止", "error", err)
				stop()
			}
		} else if account != nil {
			account.run(ctx, disp.HandleUpdate, logger)
		} else {
			qaBot.Start(ctx)
		}
		close(botDone)
	}()
	<-botDone

	// ── 关停序列（设计 §11）：等在途 handler ≤3s → 关 MySQL（defer）→ exit 0。
	if ctx.Err() != nil {
		logger.Info("收到中断信号，正在关闭...")
	}
	waitInFlight(disp, logger)
	logger.Info("问答Bot已关闭")
	return 0
}

func verificationHeartbeat(ctx context.Context, repo *guard.Repository, botID int64, username string, logger *slog.Logger) {
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := repo.VerificationHeartbeat(writeCtx, username, botID)
		cancel()
		if err != nil && ctx.Err() == nil {
			logger.Warn("入群验证助手心跳写入失败", "type", fmt.Sprintf("%T", err))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// allUpdateTypes 对齐 PTB Update.ALL_TYPES 的全量 update 类型
// （run_polling(allowed_updates=Update.ALL_TYPES)，qa_bot.py:1076）。
var allUpdateTypes = []string{
	"message", "edited_message", "channel_post", "edited_channel_post",
	"message_reaction", "message_reaction_count", "inline_query",
	"chosen_inline_result", "callback_query", "shipping_query",
	"pre_checkout_query", "poll", "poll_answer", "my_chat_member",
	"chat_member", "chat_join_request", "chat_boost", "removed_chat_boost",
	"business_connection", "business_message", "edited_business_message",
	"deleted_business_messages",
}

// waitInFlight 等待在途 handler 结束，上限 shutdownGrace；超时记警告
// （进程即将退出，残留 handler 随之终止）。
func waitInFlight(disp *tg.Dispatcher, logger *slog.Logger) {
	deadline := time.Now().Add(shutdownGrace)
	for disp.InFlight() > 0 {
		if !time.Now().Before(deadline) {
			logger.Warn(fmt.Sprintf("关停等待超时，仍有 %d 个在途 handler", disp.InFlight()))
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// applyMemoryLimit 设置 Go 运行时软内存上限（README 硬规则 5）：
// GOMEMLIMIT 缺省 96MiB；配置非法时告警回退默认。
func applyMemoryLimit(cfg *config.Config, logger *slog.Logger) {
	raw := cfg.Env.Get(config.KeyGoMemLimit)
	if raw == "" {
		debug.SetMemoryLimit(defaultMemoryLimit)
		return
	}
	limit, err := parseMemLimit(raw)
	if err != nil {
		logger.Warn(fmt.Sprintf("GOMEMLIMIT 配置非法，回退默认 96MiB: %q (%v)", raw, err))
		debug.SetMemoryLimit(defaultMemoryLimit)
		return
	}
	debug.SetMemoryLimit(limit)
}

// registerBotCommands 注册命令菜单（qa_bot.py:950-967 清单与文案逐字对齐；
// appeal 三条走 i18n）。失败仅记日志不退出（qa_bot.py:969-973，R18）。
// 调用带 5s 超时（对齐 PTB 默认请求超时，避免启动期挂死）。
func registerBotCommands(ctx context.Context, b *bot.Bot, logger *slog.Logger, indexSearch, publicSearch, publicAI bool) {
	cmds := botCommandsList(indexSearch, publicSearch, publicAI)
	callCtx, cancel := context.WithTimeout(ctx, tg.DefaultAPITimeout)
	defer cancel()
	if _, err := b.SetMyCommands(callCtx, &bot.SetMyCommandsParams{Commands: cmds}); err != nil {
		tg.ObserveAssistantBotAPIError(err)
		logger.Error(fmt.Sprintf("注册命令菜单失败: %T: %v", err, err))
		return
	}
	logger.Info(fmt.Sprintf("问答Bot命令菜单注册完成，共 %d 个命令", len(cmds)))
}

// botCommandsList 只在词法索引检索已接入当前 Bot 时显示相应入口。
func botCommandsList(indexSearch, publicSearch, publicAI bool) []models.BotCommand {
	cmds := []models.BotCommand{
		{Command: "start", Description: "查看欢迎信息"},
		{Command: "ask", Description: "指定频道的 AI 搜索"},
	}
	if indexSearch {
		cmds = append(cmds, models.BotCommand{Command: "search", Description: "按关键词搜索已授权频道的索引"})
	}
	if publicSearch {
		cmds = append(cmds, models.BotCommand{Command: "search_public", Description: "按关键词搜索公开频道索引"})
	}
	if publicAI {
		cmds = append(cmds, models.BotCommand{Command: "ai_search_public", Description: "AI 搜索公开来源（私聊需指定受管群 ID）"})
	}
	return append(cmds, []models.BotCommand{
		{Command: "status", Description: "查看使用配额和会话状态"},
		{Command: "clear", Description: "清除对话记忆"},
		{Command: "help", Description: "显示使用帮助"},
		{Command: "listchannels", Description: "列出可订阅的频道"},
		{Command: "mysubscriptions", Description: "查看我的订阅列表"},
		{Command: "subscribe", Description: "订阅频道总结推送"},
		{Command: "unsubscribe", Description: "取消频道订阅"},
		{Command: "request_summary", Description: "请求生成频道总结"},
		{Command: "submit", Description: "投稿"},
		{Command: "cancel_submit", Description: "取消投稿"},
		{Command: "view_persona", Description: "查看当前助手人格设定"},
		{Command: "appeal", Description: i18n.T("appeal.command", nil)},
		{Command: "appeals", Description: i18n.T("appeal.command_history", nil)},
		{Command: "cancel_appeal", Description: i18n.T("appeal.command_cancel", nil)},
	}...)
}
