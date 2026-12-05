// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package mainbot

import (
	"context"
	"errors"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"log/slog"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/edgerelay"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/userbotpool"
	"github.com/Sakura520222/Sakura-Bot/internal/submission"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/webapi"
	"golang.org/x/sync/errgroup"
)

// Shared between the independent role and the original Bot's WebUI. There is
// one archive instance with all hooks, including in-transaction cancellation.
func attachHostedArchive(cfg *config.Config, db *database.PlatformDB, service *billing.Service, deps *webapi.Deps) error {
	hosted, err := userbotpool.Open(cfg, db, database.DialectMySQL)
	if err != nil {
		return err
	}
	deps.HostedUserBots = hosted
	a := deps.KnowledgeArchive
	if hosted != nil {
		a = a.WithPauseHook(userbotpool.CancelOnPause)
	}
	a = a.WithPauseHook(edgerelay.CancelOnPause)
	deps.KnowledgeArchive = a
	if cfg.Env.GetBoolDef("SAKURA_EDGE_RELAY", false) {
		deps.EdgeRelay = edgerelay.New(db, database.DialectMySQL, service, a)
	}
	return nil
}

type hostedAccounts struct {
	main, assistant  *botingress.Runtime
	userbotTransport userbotpool.Telegram
	externalQA       bool
}

func attachHostedAccounts(cfg *config.Config, db *database.PlatformDB, deps *webapi.Deps, inPlace bool) (hostedAccounts, error) {
	var accounts hostedAccounts
	if err := cfg.ValidateMainTransport(); err != nil {
		return accounts, err
	}
	if err := cfg.ValidateQATransport(); err != nil {
		return accounts, err
	}
	if inPlace && deps.HostedUserBots != nil {
		transport, err := userbotpool.TelegramFromConfig(cfg)
		if err != nil {
			return accounts, err
		}
		accounts.userbotTransport = transport
	}
	life, err := webapi.OpenTenantLifecycle(cfg, db, deps.PrivateKnowledge, deps.Cache)
	if err != nil {
		return accounts, err
	}
	if life != nil && deps.Payments != nil {
		life.UsePaymentRetirement(deps.Payments.ReconcileTenantRetirement)
	}
	deps.TenantLifecycle = life
	if inPlace && !cfg.MainWebhookTransport() {
		accounts.main, err = botingress.NewNativeMain(cfg, db, database.DialectMySQL, deps.DirectBotAPI, deps.Logger)
	} else {
		accounts.main, err = botingress.NewMain(cfg, db, database.DialectMySQL, deps.DirectBotAPI, deps.Logger)
	}
	if err != nil {
		return accounts, err
	}
	if cfg.QAUsesWebhook() {
		accounts.externalQA = true // The dedicated QA process owns both legacy and hosted consumers.
		accounts.assistant, err = botingress.NewQAWebhookAssistant(cfg, db, database.DialectMySQL, deps.DirectBotAPI, deps.Logger)
	} else if inPlace {
		accounts.externalQA = true
		if cfg.QABotEnabled() && cfg.QABotToken() != "" {
			accounts.assistant, err = botingress.NewPollingAssistant(cfg, db, database.DialectMySQL, deps.DirectBotAPI, deps.Logger)
		}
	} else {
		accounts.assistant, err = botingress.NewAssistant(cfg, db, database.DialectMySQL, deps.DirectBotAPI, deps.Logger)
	}
	if err != nil {
		return accounts, err
	}
	custom, err := botingress.OpenCustomAccounts(cfg, db, database.DialectMySQL, deps.DirectBotAPI, deps.Billing, deps.Logger)
	if err != nil {
		return accounts, err
	}
	deps.CustomBots, deps.HostedAssistant = custom, accounts.assistant
	if main := accounts.main; main != nil {
		if cfg.MainWebhookTransport() {
			botID, ok := tg.BotIDFromToken(cfg.TelegramBotToken())
			if !ok {
				return accounts, errors.New("invalid original Bot identity")
			}
			queue, err := originalQueue(cfg, db, botID, newLegacyOwnership(cfg, deps.TenantRepo, db.Raw(), nil), deps.DirectBotAPI)
			if err != nil {
				return accounts, err
			}
			main.UseOriginalQueue(queue)
		}
		main.UseRedis(deps.Cache.Client())
		main.UseArchive(deps.KnowledgeArchive)
		main.UseForwardingMedia(deps.MediaAssets)
		if deps.Agents != nil {
			main.UseAgentApprovals(deps.Agents)
			deps.AgentApprovalBotIdentity = main.Identity
		}
		main.UseWorkflowSignals(deps.Workflows)
		deps.ManagedGuard = main.ManagedGuard()
		deps.Distribution = main.Distribution()
		deps.Publications = main.Publications()
		deps.CheckDistribution = main.CheckDistribution
		deps.CheckDistributionTarget = main.CheckDistributionTarget
		deps.CheckNativeCollectorTarget = main.CheckNativeCollectorTarget
		deps.ResolveDistributionSource = main.ResolveDistributionSource
		deps.SubmissionReviews = submission.NewReviewService(submission.ReviewDeps{
			Repo: deps.DB, ReviewedSender: main, Logger: deps.Logger,
		})
		deps.WebhookQueue = main
		if !inPlace || cfg.MainWebhookTransport() {
			main.UseStarsPayments(deps.Payments)
			deps.WebhookHandler = main.Handler
			deps.BindingBotIdentity = main.Identity
		}
	}
	if custom != nil {
		// Custom Bot accounts retain their own receiver and credentials.
		custom.UseRedis(deps.Cache.Client())
	}
	if accounts.assistant != nil {
		accounts.assistant.UseRedis(deps.Cache.Client())
	}
	if cfg.MainWebhookTransport() && accounts.main == nil {
		return accounts, errors.New("SAKURA_MAIN_TRANSPORT=webhook requires a configured TELEGRAM_WEBHOOK_SECRET")
	}
	return accounts, nil
}

func (a hostedAccounts) start(ctx context.Context, g *errgroup.Group, deps webapi.Deps, server *webapi.Server) {
	g.Go(func() error { return server.RunWikiBuilds(ctx) })
	g.Go(func() error { return server.RunWikiDomainChecks(ctx) })
	g.Go(func() error { return server.RunManagedAppeals(ctx) })
	if deps.TenantLifecycle != nil {
		g.Go(func() error { return deps.TenantLifecycle.Run(ctx, deps.Logger) })
	}
	if r := a.main; r != nil {
		r.UseSmartDistribution(server.RewriteDistribution)
		g.Go(func() error { return r.Run(ctx) })
		g.Go(func() error { return r.RunDistribution(ctx) })
		g.Go(func() error { return r.RunPublications(ctx) })
	}
	if deps.CustomBots != nil {
		g.Go(func() error { return deps.CustomBots.Run(ctx) })
	}
	if a.userbotTransport.AppID > 0 {
		g.Go(func() error { return deps.HostedUserBots.Run(ctx, a.userbotTransport, deps.Logger) })
	}
	if r := a.assistant; r != nil {
		r.UseAssistantEngine(server)
		webapi.ConfigureHostedAssistantPublicAI(r, server)
		if deps.DB != nil {
			webapi.ConfigureHostedAssistantIndex(deps.Config, deps.DB.PlatformDB(), r, server, deps.Logger)
		}
		if !a.externalQA {
			g.Go(func() error { return r.RunAssistant(ctx) })
		} else if deps.Config.QAUsesWebhook() {
			external, _ := deps.Config.ExternalPlatformWorkers()
			if external {
				g.Go(func() error { return r.RunSharedHostedQA(ctx) })
			}
		}
	}
}

// acceptNativeManagedAppeal runs before legacy handling on the same peer lane.
// Classification failures keep the event private and have a bounded retry budget.
func acceptNativeManagedAppeal(ctx context.Context, r *botingress.Runtime, m *mtproto.IncomingMessage, logger *slog.Logger) bool {
	for attempt := 0; attempt < 3 && ctx.Err() == nil; attempt++ {
		work, cancel := context.WithTimeout(ctx, 2*time.Second)
		claimed, err := r.AcceptNativeManagedAppeal(work, m)
		cancel()
		if err == nil {
			return claimed
		}
		if attempt == 2 {
			logger.WarnContext(ctx, "主 Bot 私聊申诉归属暂时无法确认")
			break
		}
		timer := time.NewTimer(time.Duration(attempt+1) * 200 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	return true
}

// bindNative listens on the existing, authenticated Main MTProto dispatcher. No
// second Telegram connection, listener or default-tenant archive writer is created.
func bindNative(q *eventQueue, d *mtproto.Dispatcher, bot *mtproto.Client, r *botingress.Runtime, legacyGuard func(int64) bool, logger *slog.Logger) {
	submit := func(c context.Context, chat int64, fn func(context.Context) error) {
		q.submit(c, chat, func(work context.Context) {
			for i := 0; i < 3; i++ {
				if work.Err() != nil {
					return
				}
				if fn(work) == nil {
					return
				}
				if i == 2 {
					logger.Warn("处理主 Bot 的租户更新失败")
					return
				}
				t := time.NewTimer(time.Duration(i+1) * 200 * time.Millisecond)
				select {
				case <-work.Done():
					t.Stop()
					return
				case <-t.C:
				}
			}
		})
	}
	persist := func(c context.Context, write func(context.Context) error) {
		c, cancel := context.WithCancel(c)
		stop := context.AfterFunc(q.ctx, cancel)
		defer cancel()
		defer stop()
		for c.Err() == nil {
			if err := write(c); err == nil {
				return
			}
			select {
			case <-c.Done():
				return
			case <-time.After(time.Second):
			}
		}
	}
	handle := func(c context.Context, m *mtproto.IncomingMessage, edit bool) {
		if m == nil {
			return
		}
		if m.ChatID > 0 && !botingress.IsNativeAgentStart(m) {
			return
		}
		if !edit && m.ChatID < 0 && m.ReplyToMsgID > 0 && (m.Text == "/report" || strings.HasPrefix(m.Text, "/report@")) {
			persist(c, func(work context.Context) error { return r.NativeMessage(work, m, false, legacyGuard(m.ChatID)) })
			return
		}
		submit(c, m.ChatID, func(work context.Context) error {
			return r.NativeMessage(work, m, edit, !m.IsBroadcast && m.ChatID < 0 && legacyGuard(m.ChatID))
		})
	}
	d.OnNewMessage(func(c context.Context, m *mtproto.IncomingMessage) { handle(c, m, false) })
	d.OnParticipant(func(c context.Context, ev mtproto.ParticipantEvent) {
		// This callback is the native delivery boundary. Persist the member fact
		// before releasing the dispatcher, including through database reconnects.
		persist(c, func(work context.Context) error { return r.NativeMember(work, ev) })
	})
	d.OnMessageEdited(func(c context.Context, m *mtproto.IncomingMessage) { handle(c, m, true) })
	d.OnCallbackQuery(func(c context.Context, ev mtproto.CallbackEvent) {
		if !botingress.IsNativeAgentCallback(ev) {
			return
		}
		submit(c, ev.ChatID, func(work context.Context) error { return r.NativeCallback(work, ev, bot.GetMessages) })
	})
}
