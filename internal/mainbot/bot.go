// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package mainbot

import (
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/sharedcache"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/runtimeconfig"

	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/botcmd"
	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/db"
	guarddb "github.com/Sakura520222/Sakura-Bot/internal/db/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/embedder"
	"github.com/Sakura520222/Sakura-Bot/internal/forwarding"
	"github.com/Sakura520222/Sakura-Bot/internal/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/i18n"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/opmetrics"
	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/logging"
	"github.com/Sakura520222/Sakura-Bot/internal/media"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/automation"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/configstore"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/mediaassets"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/sessions"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/userbotpool"
	"github.com/Sakura520222/Sakura-Bot/internal/poll"
	"github.com/Sakura520222/Sakura-Bot/internal/process"
	"github.com/Sakura520222/Sakura-Bot/internal/qaruntime"
	"github.com/Sakura520222/Sakura-Bot/internal/rag"
	"github.com/Sakura520222/Sakura-Bot/internal/scheduler"
	"github.com/Sakura520222/Sakura-Bot/internal/submission"
	"github.com/Sakura520222/Sakura-Bot/internal/summary"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/originalwebhook"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/Sakura520222/Sakura-Bot/internal/vectors"
	"github.com/Sakura520222/Sakura-Bot/internal/version"
	"github.com/Sakura520222/Sakura-Bot/internal/webapi"
	"github.com/Sakura520222/Sakura-Bot/internal/welcome"
	"github.com/Sakura520222/Sakura-Bot/internal/wiki"
	"golang.org/x/sync/errgroup"
)

func runBot(
	ctx context.Context, stop context.CancelFunc, restart func(string), releaseRestart func(string, string, string),
	cfg *config.Config, logger *slog.Logger,
	botOpts mtproto.BotOptions, userOpts mtproto.UserBotOptions, opts Options,
) error {
	originalWorker, allInOne := opts.OriginalWorker, opts.AllInOne
	startedAt := time.Now()
	manager := db.NewMain(cfg)
	if err := manager.OpenMain(ctx); err != nil {
		return fmt.Errorf("连接 MySQL: %w", err)
	}
	defer manager.Close()
	if !originalWorker && cfg.MultiReplicaEnabled() && !cfg.InPlaceSaaS() {
		logger.Info("多副本无状态模式运行：已跳过单机主 Bot 租约锁")
	} else {
		release, err := acquireOriginalLease(ctx, manager, stop, originalWorker)
		if err != nil {
			return err
		}
		defer release()
	}
	vectorLock, err := lockVectorDirectory(ctx, cfg.VectorDBPath())
	if err != nil {
		return err
	}
	defer vectorLock.Close()
	if err := checkLegacyVectorIndex(cfg.VectorDBPath()); err != nil {
		return err
	}
	if err := manager.InitMainDatabase(ctx); err != nil {
		return fmt.Errorf("初始化 MySQL: %w", err)
	}
	defer opmetrics.Start(ctx, manager.PlatformDB(), logger)()
	cache, err := sharedcache.Open(cfg)
	if err != nil {
		return err
	}
	defer cache.Close()
	detachCfg, err := runtimeconfig.Attach(ctx, cfg, manager.PlatformDB(), database.DialectMySQL, cache)
	if err != nil {
		return err
	}
	defer detachCfg()
	i18n.SetLanguage(cfg.Language())
	if level, ok := cfg.RawSnapshot()["log_level"].(string); ok {
		logging.SetDefaultLevel(level)
	}

	// P0/P1 平滑兼容：启动时幂等将本地历史配置文件同步至默认租户的 MySQL configstore（只读不改写原文件）。
	cfgStore := configstore.NewStore(manager.ScopedDB(), configstore.Options{})
	defer cfgStore.Close()
	bootstrapCtx := tenant.WithContext(ctx, tenant.DefaultSelfHostedContext("system", cfg.Language()))
	importLegacy := configstore.ImportLegacyDataDir
	if cfg.UsesDatabaseConfig() {
		importLegacy = configstore.ImportLegacyConfiguration
	}
	if importRep, importErr := importLegacy(bootstrapCtx, cfgStore, cfg.DataDirectory(), false); importErr != nil {
		logger.Warn("同步历史本地配置至 MySQL configstore 失败（不影响继续运行）", "error", importErr)
	} else {
		if importRep.ConfigImported || importRep.WatermarksImported > 0 || importRep.PollsImported {
			logger.Info("历史本地配置已幂等同步至默认租户 MySQL configstore",
				"config_imported", importRep.ConfigImported,
				"watermarks_imported", importRep.WatermarksImported,
				"polls_imported", importRep.PollsImported,
			)
		}
		if importRep.SecretsRedacted > 0 {
			logger.Warn("已清洗早期版本明文写入 MySQL 的配置凭据快照（密钥仍只保留在本地 config.json）",
				"namespaces_redacted", importRep.SecretsRedacted,
			)
		}
	}

	botPeers, err := mtproto.NewPeerCache(botOpts.SessionPath)
	if err != nil {
		return fmt.Errorf("读取主 Bot 会话实体: %w", err)
	}
	botOpts.PeerCache = botPeers
	botOpts.Dispatcher = mtproto.NewDispatcher(botPeers, logger)
	bot := mtproto.NewClient(mtproto.WithDispatcher(botOpts.Dispatcher), mtproto.WithPeerCache(botPeers),
		mtproto.WithLogger(logger), mtproto.WithRichMessages(), mtproto.WithNoEmoji())
	botClient := func() mtproto.Messenger { return bot }

	if userOpts.Enabled {
		peers, err := mtproto.NewPeerCache(userOpts.SessionPath)
		if err != nil {
			return fmt.Errorf("读取 UserBot 会话实体: %w", err)
		}
		userOpts.PeerCache = peers
		userOpts.Dispatcher = mtproto.NewDispatcher(peers, logger)
	}
	userOpts.SessionOnly = true
	user := mtproto.NewUserBotManager(userOpts)
	defer user.Stop()
	userClient := func() mtproto.Messenger {
		if c := user.Client(); c != nil && c.IsConnected() {
			return c
		}
		return nil
	}
	historyClient := func() mtproto.Messenger {
		if c := userClient(); c != nil {
			return c
		}
		if !userOpts.Enabled || userOpts.FallbackToBot {
			return bot
		}
		return nil
	}

	legacy := newLegacyOwnership(cfg, tenantstore.NewRepository(manager.PlatformDB()), manager.DB, func() []*mtproto.Client { return []*mtproto.Client{user.Client(), bot} })
	botClient = func() mtproto.Messenger { return legacy.wrap(bot) }
	legacyHistory := func() mtproto.Messenger { return legacy.wrap(historyClient()) }
	retrievalConfig := cfg.RetrievalEnvironment()
	retrieval := vectors.NewReadWrite(cfg.VectorDBPath(), retrievalConfig.EmbeddingDimension())
	defer retrieval.Close()
	embedding := embedder.NewGenerator(retrievalConfig, embedder.WithLogger(logger))
	embed := func(ctx context.Context, texts []string) ([][]float32, error) {
		if !embedding.IsAvailable() {
			return nil, errors.New("Embedding 服务未配置")
		}
		result := embedding.BatchGenerate(ctx, texts)
		return result, ctx.Err()
	}
	vectorIndex := indexedVectors{Store: retrieval, embed: embed}
	newLLM := func(purpose string) *llm.Client {
		return llm.NewClient(llm.AIConfigFunc(func() llm.AIConfig { return aiConfig(cfg, purpose) }), llm.WithLogger(logger))
	}

	mediaStore, err := mediaassets.Open(cfg, manager.PlatformDB(), database.DialectMySQL)
	if err != nil {
		return err
	}
	store := wiki.NewStore(manager.DB)
	if err := store.UseMedia(mediaStore, cfg.Env.Get("WIKI_MEDIA_MODE")); err != nil {
		return err
	}
	if err := store.Initialize(ctx); err != nil {
		return fmt.Errorf("初始化 Wiki: %w", err)
	}
	var images *media.ImagePipeline
	wikiRuntime := wiki.NewRuntime(store, cfg, func() (mtproto.Messenger, mtproto.Messenger) {
		return legacy.wrap(userClient()), legacy.wrap(bot)
	}, wiki.WithImageEnqueuer(func(ctx context.Context, channel *wiki.ChannelRecord, msg *mtproto.IncomingMessage) {
		if !msg.Media.IsStaticImage() {
			return
		}
		_, err := images.Capture(ctx, media.RemoteImageMessage{
			ChannelID: channel.ID, ChannelTitle: channel.Title, ChannelUsername: channel.Username,
			MessageID: int64(msg.ID), Caption: msg.Text, Date: msg.Date,
			MediaID: msg.Media.MediaID, FileSize: msg.Media.FileSize, RawMedia: msg.Media.Raw,
		})
		if err != nil && ctx.Err() == nil {
			logger.Warn("登记 Wiki 频道图片失败", "message_id", msg.ID, "error", err)
		}
	}))
	defer wikiRuntime.Avatar.Wait()
	if legacy != nil {
		wikiRuntime.SetLegacyChatGate(func(ctx context.Context, ref string) bool { _, ok := legacy.resolve(ctx, ref); return ok })
	}

	ragHandler := rag.NewHandler(rag.Deps{
		Config: cfg, VectorStore: retrieval, EmbedFn: embed, ImageText: manager.GetRecognizedImageText, Logger: logger,
	})
	images = media.NewImagePipeline(media.PipelineOptions{
		Store: manager, RootDir: filepath.Join(cfg.DataDirectory(), "images"),
		VisionProvider: func() media.VisionSettings { return visionSettings(cfg) },
		LLMClient:      newLLM("vision"), Publisher: ragHandler, WikiHook: wikiRuntime.Collector, Logger: logger,
		ReclaimDetachedCache: cfg.InPlaceSaaS(),
	})
	ragHandler.SetImagePipeline(images)
	ragHandler.Start(ctx)
	defer ragHandler.Stop()
	if err := images.Start(ctx, imageSource{client: func() *mtproto.Client {
		c, _ := historyClient().(*mtproto.Client)
		return c
	}}); err != nil {
		return fmt.Errorf("启动图片工作池: %w", err)
	}
	defer images.Stop()

	summaryState, pollState, err := runtimeconfig.StateDocuments(ctx, cfg, manager.PlatformDB(), database.DialectMySQL)
	if err != nil {
		return fmt.Errorf("初始化总结与投票持久状态: %w", err)
	}
	timeManager := summary.NewTimeManager(filepath.Join(cfg.DataDirectory(), ".last_summary_time.json")).WithSharedState(summaryState)
	polls := poll.NewService(poll.ServiceDeps{
		Config: cfg, Completer: newLLM("poll"), Pipeline: images, SummaryUpdater: timeManager, SummaryRepo: manager,
		RegenStore: poll.NewRegenStore(filepath.Join(cfg.DataDirectory(), ".poll_regenerations.json")).WithSharedState(pollState), Logger: logger,
	})
	autoPoll := poll.NewAutoPollHandler(poll.AutoPollDeps{
		Config: cfg, BotClient: botClient, Completer: newLLM("poll"), Pipeline: images, Logger: logger,
	})
	autoPoll.Start(ctx)
	defer autoPoll.Stop()
	welcomeHandler := welcome.NewHandler(welcome.Deps{
		Config: cfg, Repo: manager, BotClient: botClient, AutoPoll: autoPoll, Logger: logger,
	})
	welcomeHandler.Start(ctx)
	defer welcomeHandler.Stop()

	summaryLLM := newLLM("summary")
	directBot := tg.NewDirectBotAPI().ForAccount(opmetrics.Main)
	summaries := summary.NewService(summary.ServiceDeps{
		ScopeSource: legacy.summaryScope, SourceAllowed: legacy.permitsOrigin,
		Config: cfg, BotClient: botClient, HistoryClient: legacyHistory, DB: manager,
		Completer: func() (summary.Completer, string) { return summaryLLM, cfg.EffectiveAIConfig("summary").Model },
		WeeklyWebSearch: func(ctx context.Context, query string) (map[string]any, error) {
			return wikiRuntime.Research.Search(ctx, query, nil, false)
		},
		VectorStore: vectorIndex, ImagePipeline: images, TimeManager: timeManager, PollSender: polls,
		PushHandler: summary.NewPushHandler(manager, directBot, cfg.QABotToken, logger), Logger: logger,
	})
	// Forwarding uses the main Bot for both sides when UserBot is unavailable.
	forward := forwarding.NewService(forwarding.ServiceDeps{
		ScopeSource: legacy.source,
		Config:      cfg, Repo: manager, SendingClient: botClient,
		MonitoringClient: func() mtproto.Messenger {
			if c := userClient(); c != nil {
				return legacy.wrap(c)
			}
			return legacy.wrap(bot)
		},
		CacheDir: filepath.Join(cfg.DataDirectory(), "cache", "forwarding"), Logger: logger,
	})
	defer forward.Stop()
	requests := submission.NewRequestService(submission.RequestDeps{
		Config: cfg, Repo: manager, BotClient: botClient, Generator: summaries, Logger: logger,
	})
	submissionLLM := newLLM("summary")
	reviews := submission.NewReviewService(submission.ReviewDeps{
		Config: cfg, Repo: manager, BotClient: botClient,
		Completer: func() (submission.Completer, string) { return submissionLLM, cfg.EffectiveAIConfig("summary").Model },
		Logger:    logger,
	})

	guardRepo := guarddb.New(manager.DB)
	if err := guardRepo.Initialize(ctx); err != nil {
		return fmt.Errorf("初始化 Sakura Guard: %w", err)
	}
	// Wiki 与 Guard 的建表都晚于版本化迁移：全新安装时 V3 执行的瞬间这些表尚不存在，
	// 必须在全部子系统建表之后收敛一次租户扩列，否则它们将永久缺少 tenant_id。
	if err := manager.EnsureLegacyTenantColumns(ctx); err != nil {
		return fmt.Errorf("收敛存量表租户扩列: %w", err)
	}
	guardService := guard.NewService(guardRepo, cfg, legacy.guardOps(guard.NewMTProtoTelegramOps(bot, directBot)), newLLM("guard"), logger,
		guard.WithChatScope(legacy.allow),
		guard.WithVisionCompleter(newLLM("guard_vision")),
	)
	defer guardService.Stop()
	guardService.BindDispatcher(botOpts.Dispatcher)
	guardService.AttachUserBotObserver(userOpts.Dispatcher)

	loc, err := time.LoadLocation(cfg.SchedulerTimezone())
	if err != nil {
		return fmt.Errorf("解析调度时区: %w", err)
	}
	tasks := scheduler.New(loc, logger)
	var assistant *process.QAManager
	var assistantCommands botcmd.QAController
	var wikiLinks *qaruntime.WikiLinks
	if allInOne {
		wikiLinks = &qaruntime.WikiLinks{}
		assistant = process.NewEmbeddedQAManager(ctx, cfg, logger, func(ctx context.Context) error {
			return qaruntime.RunEmbedded(ctx, cfg, logger, wikiLinks, opts.assistantAPI)
		})
	} else if !originalWorker && !cfg.QABotExternal() {
		assistant = process.NewQAManager(cfg, ".", logger)
	}
	if assistant != nil {
		defer assistant.Stop(5 * time.Second)
		assistantCommands = assistantControl{assistant}
	}
	defer func() {
		grace, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := tasks.Stop(grace); err != nil {
			logger.Warn("等待调度器停止", "error", err)
		}
	}()
	registerJobs(tasks, cfg, manager, summaries, polls, requests, reviews, assistant, logger)
	reloadJobs := cfg.Subscribe(0, func(_ context.Context, ev config.ConfigChangedEvent) {
		legacy.refresh(cfg)
		i18n.SetLanguage(cfg.Language())
		if level, ok := ev.Config["log_level"].(string); ok {
			logging.SetDefaultLevel(level)
		}
		if err := guardService.Reload(ev.Config); err != nil {
			logger.Warn("重载 Sakura Guard 配置失败", "error", err)
		}
		if ev.HasChanged("channels") || ev.HasChanged("summary_schedules") {
			registerSummaryJobs(tasks, cfg, summaries, logger)
		}
		if ev.HasChanged("forwarding") || ev.HasChanged("forwarding_rules") {
			tasks.Wake("join_forwarding_sources", time.Second)
		}
	})
	defer reloadJobs()

	var sharedMenus *botcmd.SharedMenuSessions
	if cfg.IsSaaSMode() {
		botID, ok := tg.BotIDFromToken(botOpts.BotToken)
		if !ok {
			return errors.New("invalid main Bot identity for shared command sessions")
		}
		keys, err := runtimeconfig.KeyRing(cfg, true)
		if err != nil {
			return err
		}
		records := sessions.NewStore(manager.ScopedDB(), database.DialectMySQL)
		sharedMenus = botcmd.NewSharedMenuSessions(records, keys, botID)
		go records.RunExpiry(tenant.WithContext(ctx, tenant.DefaultSelfHostedContext("bot:main", "")), logger)
	}
	router := botcmd.NewRouter(botcmd.Deps{
		Config: cfg, BotClient: botClient, UserBot: func() botcmd.UserBotController { return user },
		SummaryService: summaries, TimeManager: timeManager, Scheduler: schedulerControl{tasks},
		QAManager: assistantCommands, DB: manager, VectorClearer: vectorIndex, GuardHandler: guardService, WikiHandler: wikiRuntime,
		TriggerRestart: restart, TriggerReleaseRestart: releaseRestart, TriggerShutdown: stop, WorkDir: ".", Logger: logger,
		SharedMenus: sharedMenus,
	})

	botOpts.RPCOnly = cfg.MainWebhookTransport()
	original, err := prepareOriginalReceiver(ctx, cfg, manager.PlatformDB(), legacy, directBot)
	if err != nil {
		return err
	}
	var receiptsInterrupted atomic.Bool
	if original != nil && !botOpts.RPCOnly {
		botOpts.Dispatcher.ObserveNative(func(eventCtx context.Context, event mtproto.WebhookEvent) bool {
			verify, done := context.WithTimeout(eventCtx, 3*time.Second)
			defer done()
			allow, err := original.RecordNative(verify, event)
			if errors.Is(err, originalwebhook.ErrNativeInactive) {
				stop()
				return false
			}
			if err != nil {
				receiptsInterrupted.Store(true)
				logger.Debug("原主 Bot 的接收回执暂不可用")
				return true
			}
			return allow
		})
	}
	group, runCtx := errgroup.WithContext(ctx)
	externalWorkers, err := cfg.ExternalPlatformWorkers()
	if err != nil {
		return err
	}
	embeddedTasks := !originalWorker && !externalWorkers
	platformTask := func(task func() error) {
		if embeddedTasks {
			group.Go(task)
		}
	}
	if mediaStore != nil {
		platformTask(func() error { return mediaStore.Run(runCtx) })
		platformTask(func() error { return store.RunWikiMedia(runCtx, logger) })
	}
	billingSvc := billing.NewService(manager.PlatformDB(), database.DialectMySQL)
	platformTask(func() error { billingSvc.RunInferenceRecovery(runCtx, logger); return nil })
	platformTask(func() error { billingSvc.RunPlanGrants(runCtx, logger); return nil })
	payments := webapi.OpenPaymentRouter(cfg, billingSvc)
	platformTask(func() error { payments.RunRecurring(runCtx, logger); return nil })
	events := newEventQueue(runCtx, group, logger)
	var onboarding *chatOnboarding
	tenantRepo := tenantstore.NewRepository(manager.PlatformDB())
	var workflowQuota func(context.Context, *database.TenantTx) error
	if cfg.IsSaaSMode() {
		workflowQuota = billingSvc.AdmitWorkflow
	}
	workflows := automation.New(manager.PlatformDB(), database.DialectMySQL, workflowQuota)
	if cfg.InPlaceSaaS() {
		guardRepo.WorkflowSignal = workflows.LegacyGuardSignal
	}
	agents := webapi.OpenAgentRuntime(cfg, manager.PlatformDB(), billingSvc)
	platformTask(func() error { agents.RunWorker(runCtx, logger); return nil })
	platformTask(func() error { workflows.Run(runCtx, logger); return nil })
	external := webapi.OpenIntegrations(cfg, manager.PlatformDB())
	platformTask(func() error { external.Run(runCtx, logger); return nil })
	archive := knowledgearchive.NewStore(manager.ScopedDB(), database.DialectMySQL).WithChangeHook(workflows.ArchiveChanged).WithChangeHook(external.ArchiveChanged)
	if channelProjector := openChannelProjector(cfg, manager.PlatformDB(), logger); channelProjector != nil {
		archive = archive.WithSourceCapture(channelProjector.CaptureSince, channelProjector.Observe)
		platformTask(func() error { channelProjector.Run(runCtx, logger); return nil })
	}
	platformDeps := webapi.Deps{Config: cfg, DB: manager, Cache: cache, RateGate: sharedcache.RateGate(cache, manager.DB, cfg.IsSaaSMode() || cfg.MultiReplicaEnabled()),
		Context: runCtx, TenantRepo: tenantRepo, DirectBotAPI: directBot, Integrations: external, Workflows: workflows, Agents: agents, Billing: billingSvc, Payments: payments,
		KnowledgeArchive: archive, MediaAssets: mediaStore, WikiMediaStatus: store.MediaProgress, SubmissionReviews: reviews,
		StartedAt: startedAt, Logger: logger, StaticDir: webStaticDir()}
	if cfg.InPlaceSaaS() {
		if err := attachHostedArchive(cfg, manager.PlatformDB(), billingSvc, &platformDeps); err != nil {
			return err
		}
		archive = platformDeps.KnowledgeArchive
	}
	privateIndex, err := webapi.OpenArchiveIndex(cfg, manager.PlatformDB(), archive, embedding)
	if err != nil {
		logger.Warn("私有频道索引不可用", "error", err)
	}
	if privateIndex != nil {
		defer privateIndex.Close()
		platformTask(func() error { privateIndex.RunArchiveWorker(runCtx, logger); return nil })
	}
	sharedKnowledge := webapi.OpenSharedKnowledge(cfg, manager.PlatformDB(), archive, privateIndex)
	platformTask(func() error { sharedKnowledge.Run(runCtx, logger); return nil })
	channelKnowledge := channelKnowledgeEvents{
		legacy: legacy, webhookOriginal: cfg.MainWebhookTransport(),
		resolve: tenantRepo.ResolveChatOwner, apply: archive.Apply, saas: cfg.IsSaaSMode(), logger: logger,
	}
	if botID, ok := tg.BotIDFromToken(botOpts.BotToken); ok {
		dist := distribution.New(manager.PlatformDB(), database.DialectMySQL, nil)
		channelKnowledge.distributeDeleted = func(ctx context.Context, chat tenant.ManagedChat, ids []int64) error {
			return dist.EnqueueDeleted(ctx, chat, botID, ids)
		}
	}
	var onboardingSvc *tenantstore.OnboardingService
	if cfg.WebUIEnabled() || originalWorker {
		if botID, ok := tg.BotIDFromToken(botOpts.BotToken); ok {
			onboardingSvc = tenantstore.NewOnboardingService(tenantRepo).WithChatBinding(workflows.ChatBound).WithChatBinding(external.ChatBound)
			if !cfg.MainWebhookTransport() && (cfg.InPlaceSaaS() || cfg.Env.Get("TELEGRAM_BINDING_TRANSPORT") != "webhook") {
				onboarding = &chatOnboarding{
					store: onboardingSvc, botID: botID, token: botOpts.BotToken,
					api: directBot, locale: cfg.Language, logger: logger,
				}
			}
		}
	}
	var nativeIngress atomic.Pointer[botingress.Runtime]
	bindMessages(events, botOpts.Dispatcher, userOpts.Dispatcher, userClient, router, ragHandler, forward, polls, welcomeHandler, wikiRuntime, onboarding, channelKnowledge,
		func(ctx context.Context, m *mtproto.IncomingMessage) bool {
			if ingress := nativeIngress.Load(); ingress != nil && !mtproto.IsWebhookDelivery(ctx) && botingress.IsNativeManagedAppealMessage(m) {
				return acceptNativeManagedAppeal(ctx, ingress, m, logger)
			}
			return false
		})
	bindCallbacks(events, botOpts.Dispatcher, legacy.wrap(bot), router, welcomeHandler, polls, requests, reviews, wikiRuntime, legacy)
	group.Go(func() error {
		wikiRuntime.Run(runCtx)
		return nil
	})
	group.Go(func() error {
		cfg.NewFileWatcher().Run(runCtx, time.Second)
		return nil
	})
	if userOpts.Enabled {
		tasks.AddInterval("join_forwarding_sources", "forwarding", 15*time.Minute, time.Second, false, func(ctx context.Context) {
			if c := user.Client(); c == nil || !c.IsConnected() {
				return
			}
			var sources []string
			for _, rule := range cfg.ForwardingConfig().Rules {
				if legacy == nil {
					sources = append(sources, rule.SourceChannel)
					continue
				}
				if id, ok := legacy.resolve(ctx, rule.SourceChannel); ok {
					sources = append(sources, strconv.FormatInt(id, 10))
				}
			}
			if len(sources) > 0 {
				result := user.JoinAllForwardingChannels(ctx, sources)
				if !result.Success {
					logger.Warn("未能加入所有转发源频道", "failed_count", result.FailedCount)
				}
			}
		})
		group.Go(func() error {
			maintainUserBot(runCtx, user, tasks, logger)
			return nil
		})
	}
	if cfg.WebUIEnabled() || originalWorker || allInOne {
		deps := platformDeps
		deps.BotClient, deps.UserBot, deps.CommandRouter = bot, user, router
		deps.Scheduler, deps.SummaryService, deps.TimeManager, deps.PollRegenerations = tasks, summaries, timeManager, polls.RegenStore()
		deps.Vector, deps.Embedding, deps.Images, deps.HistoryClient = retrieval, embedding, images, legacyHistory
		deps.Guard, deps.TriggerRestart, deps.Wiki = guardService, restart, wikiRuntime
		if assistant != nil {
			deps.QAManager = assistant
		}
		if wikiLinks != nil {
			deps.LocalWikiAssistant = wikiLinks.Assistant
		}
		deps.Onboarding, deps.SharedKnowledge, deps.PrivateKnowledge = onboardingSvc, sharedKnowledge, privateIndex
		var accounts hostedAccounts
		if cfg.InPlaceSaaS() {
			var err error
			accounts, err = attachHostedAccounts(cfg, manager.PlatformDB(), &deps, true)
			if err != nil {
				return err
			}
			if !cfg.MainWebhookTransport() {
				nativeIngress.Store(accounts.main)
				bindNative(events, botOpts.Dispatcher, bot, accounts.main, func(chat int64) bool { return guardService.Group(chat).Enabled }, logger)
			}
			if accounts.main != nil {
				accounts.main.UseDistributionTargetReader(bot)
				accounts.main.UseDistributionRichPublisher(bot)
				group.Go(func() error { return accounts.main.RunDistributionReconciliation(runCtx, bot) })
				if userOpts.Enabled && userOpts.Dispatcher != nil {
					userbotID := func() int64 {
						client := user.Client()
						if client == nil || !client.IsConnected() {
							return 0
						}
						return client.SelfID()
					}
					current := func() bool { return userbotID() > 0 }
					deps.OriginalUserBot = current
					deps.OriginalUserBotTelegramID = userbotID
					accounts.main.Distribution().UseOriginalUserBot(current)
					accounts.main.UseOriginalMediaRelay(func(ctx context.Context, w distribution.ExternalMediaWork) (string, distribution.Outcome) {
						return userbotpool.PrepareOriginalForwardingMedia(ctx, user.Client, bot, w)
					})
					if id, ok := tg.BotIDFromToken(botOpts.BotToken); ok {
						group.Go(func() error {
							return userbotpool.RunOriginalForwarding(runCtx, accounts.main.Distribution(), mediaStore, id,
								user.Client, userOpts.Dispatcher, logger)
						})
					}
				}
			}
		}
		server := webapi.New(deps)
		if wikiLinks != nil {
			wikiLinks.Research = server.InternalWikiResearchHandler()
		}
		if cfg.InPlaceSaaS() && embeddedTasks {
			accounts.start(runCtx, group, deps, server)
		}
		if deps.OriginalUserBot != nil && accounts.main != nil {
			if !embeddedTasks {
				accounts.main.UseSmartDistribution(server.RewriteDistribution)
			}
			group.Go(func() error { return accounts.main.RunOriginalDistribution(runCtx) })
		}
		defer server.StopSummaryJobs()
		if !originalWorker && cfg.WebUIEnabled() {
			group.Go(func() error { return serveWeb(runCtx, cfg, logger, server) })
		}
		if originalWorker {
			group.Go(func() error { return wikiRuntime.RunHostedWebTasks(runCtx) })
		}
	}

	ready := make(chan struct{}, 1)
	botOpts.OnReady = func(context.Context, *mtproto.ProfileSummary) {
		select {
		case ready <- struct{}{}:
		default:
		}
	}
	group.Go(func() error {
		if err := bot.StartBot(runCtx, botOpts); err != nil && runCtx.Err() == nil {
			return fmt.Errorf("主 Bot MTProto 连接: %w", err)
		}
		if runCtx.Err() == nil {
			return errors.New("主 Bot MTProto 连接已停止")
		}
		return nil
	})
	group.Go(func() error {
		select {
		case <-runCtx.Done():
			return nil
		case <-ready:
		}
		if err := guardService.Start(runCtx); err != nil {
			return fmt.Errorf("启动 Sakura Guard: %w", err)
		}
		if original != nil && botOpts.RPCOnly {
			endpoint := strings.TrimSpace(cfg.Env.Get("TELEGRAM_WEBHOOK_PUBLIC_URL"))
			if err := original.ActivateWebhook(runCtx, endpoint, func(c context.Context) (originalwebhook.RemoteReceiver, error) {
				return originalReceiverInfo(c, directBot, botOpts.BotToken)
			}); err != nil {
				return err
			}
			// Separate peer workers prevent a long-running original command from
			// blocking its reply or forwarded discussion message on another peer.
			for range 4 {
				group.Go(func() error {
					return original.Run(runCtx, originalDelivery(bot, botOpts.Dispatcher, directBot, botOpts.BotToken), logger)
				})
			}
		}
		if original != nil && !botOpts.RPCOnly {
			group.Go(func() error {
				return original.TrackNative(runCtx, bot.IsConnected, func() bool { return receiptsInterrupted.Swap(false) })
			})
		}
		tasks.Start(runCtx)
		if assistant == nil {
			logger.Info("问答 Bot 运行于外部独立服务模式（QA_BOT_EXEC_MODE=external），跳过本地子进程拉起")
		} else if cfg.QABotEnabled() && cfg.QABotToken() != "" {
			if result := assistant.Start(); !result.Success {
				logger.Warn("启动助手失败", "message", result.Message)
			}
		}
		cmdCtx, cancel := context.WithTimeout(runCtx, 15*time.Second)
		defer cancel()
		if err := bot.SetBotCommands(cmdCtx, "", botcmd.AllBotCommands()); err != nil && runCtx.Err() == nil {
			logger.Warn("注册主 Bot 命令菜单失败", "error", err)
		}
		if cfg.Env.GetBoolDef("SAKURA_NOTIFY_STARTUP", !cfg.IsSaaSMode()) {
			notifyStartup(cmdCtx, bot, cfg, logger)
		}
		for _, language := range []struct{ telegram, app string }{{"zh", i18n.LangZhCN}, {"en", i18n.LangEnUS}} {
			if err := bot.SetBotCommands(cmdCtx, language.telegram, botcmd.LocalizedBotCommands(language.app)); err != nil && runCtx.Err() == nil {
				logger.Warn("注册主 Bot 本地化命令菜单失败", "language", language.telegram, "error", err)
			}
		}
		// 部署重建后的新进程：回报上一次 /update 的宿主机部署结果（无记录时立即返回）。
		reportCtx, reportCancel := context.WithTimeout(runCtx, 2*time.Minute)
		botcmd.ReportPendingImageDeploy(reportCtx, bot, cfg.DataDirectory(), logger)
		reportCancel()
		return nil
	})
	return group.Wait()
}

func notifyStartup(ctx context.Context, bot mtproto.Messenger, cfg *config.Config, logger *slog.Logger) {
	message := fmt.Sprintf("**Sakura-Bot v%s 已启动**\n\n频道总结、定时任务和管理服务已就绪。\n发送 /help 查看命令列表。", version.Version)
	admins := cfg.AdminIDs()
	delivered := 0
	defer func() {
		logger.Info("主 Bot 启动通知发送完成", "delivered", delivered, "configured", len(admins))
	}()
	for _, id := range admins {
		if ctx.Err() != nil {
			return
		}
		messageID, err := bot.SendMessage(ctx, id, message, mtproto.SendOptions{ParseMode: "markdown", NoWebpage: true})
		if err != nil && ctx.Err() == nil {
			logger.Warn("发送主 Bot 启动通知失败", "admin_id", id, "error", err)
		} else if err == nil && messageID > 0 {
			delivered++
		}
	}
}

func maintainUserBot(ctx context.Context, user *mtproto.UserBotManager, tasks *scheduler.Scheduler, logger *slog.Logger) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if c := user.Client(); c == nil || !c.IsConnected() {
			authCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			err := user.Start(authCtx)
			cancel()
			if err != nil {
				if ctx.Err() == nil {
					logger.Warn("UserBot 暂不可用", "error", err)
				}
			} else {
				tasks.Wake("join_forwarding_sources", time.Second)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
