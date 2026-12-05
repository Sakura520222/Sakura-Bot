// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package mainbot

import (
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/sharedcache"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/runtimeconfig"

	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/opmetrics"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/automation"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/mediaassets"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/Sakura520222/Sakura-Bot/internal/webapi"
	"golang.org/x/sync/errgroup"
)

// RunControlPlane serves the tenant console without starting a Telegram receiver.
func RunControlPlane(ctx context.Context, cfg *config.Config) error {
	external, err := cfg.ExternalPlatformWorkers()
	if err != nil {
		return err
	}
	return runHostedRole(ctx, cfg, true, !external)
}

// RunPlatformWorker runs the distributed job consumers for the platform.
func RunPlatformWorker(ctx context.Context, cfg *config.Config) error {
	return runHostedRole(ctx, cfg, false, true)
}

func runHostedRole(ctx context.Context, cfg *config.Config, serve, tasks bool) error {
	if !cfg.IsSaaSMode() {
		return errors.New("--control-plane requires SAKURA_DEPLOY_MODE=saas")
	}
	if err := cfg.InitForService(); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	manager := db.NewMain(cfg)
	if err := manager.OpenMain(ctx); err != nil {
		return err
	}
	defer manager.Close()
	if err := manager.EnsureAuditSchema(ctx); err != nil {
		return err
	}
	if err := manager.RunVersionedMigrations(ctx); err != nil {
		return err
	}
	defer opmetrics.Start(ctx, manager.PlatformDB(), slog.Default())()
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
	repo := tenantstore.NewRepository(manager.PlatformDB())
	billingSvc := billing.NewService(manager.PlatformDB(), database.DialectMySQL)
	workflows := automation.New(manager.PlatformDB(), database.DialectMySQL, billingSvc.AdmitWorkflow)
	external := webapi.OpenIntegrations(cfg, manager.PlatformDB())
	archive := knowledgearchive.NewStore(manager.ScopedDB(), database.DialectMySQL).WithChangeHook(workflows.ArchiveChanged).WithChangeHook(external.ArchiveChanged)
	channelProjector := openChannelProjector(cfg, manager.PlatformDB(), slog.Default())
	if channelProjector != nil {
		archive = archive.WithSourceCapture(channelProjector.CaptureSince, channelProjector.Observe)
	}
	mediaStore, err := mediaassets.Open(cfg, manager.PlatformDB(), database.DialectMySQL)
	if err != nil {
		return err
	}
	deps := webapi.Deps{Cache: cache, RateGate: sharedcache.RateGate(cache, manager.DB, true), Integrations: external, Workflows: workflows, ControlPlane: true, MediaAssets: mediaStore, Context: ctx, Config: cfg, DB: manager, TenantRepo: repo,
		Onboarding: tenantstore.NewOnboardingService(repo).WithChatBinding(workflows.ChatBound).WithChatBinding(external.ChatBound), DirectBotAPI: tg.NewDirectBotAPI(),
		KnowledgeArchive: archive, StartedAt: time.Now(), Logger: slog.Default(), StaticDir: webStaticDir()}
	if err := attachHostedArchive(cfg, manager.PlatformDB(), billingSvc, &deps); err != nil {
		return err
	}
	archive = deps.KnowledgeArchive
	originalWiki, err := OpenHostedOriginalWiki(ctx, cfg, manager, mediaStore)
	if err != nil {
		return fmt.Errorf("initialize original Wiki HTTP: %w", err)
	}
	deps.Wiki = originalWiki
	defer originalWiki.Avatar.Wait()
	wikiStore := originalWiki.Store
	deps.WikiMediaStatus = wikiStore.MediaProgress
	index, err := webapi.OpenArchiveIndex(cfg, manager.PlatformDB(), archive, nil)
	if err != nil {
		return err
	}
	if index != nil {
		defer index.Close()
	}
	deps.PrivateKnowledge = index
	deps.Agents = webapi.OpenAgentRuntime(cfg, manager.PlatformDB(), billingSvc)
	deps.Billing = billingSvc
	deps.Payments = webapi.OpenPaymentRouter(cfg, billingSvc)
	accounts, err := attachHostedAccounts(cfg, manager.PlatformDB(), &deps, cfg.InPlaceSaaS() && !serve)
	if err != nil {
		return err
	}
	group, runCtx := errgroup.WithContext(ctx)
	deps.Context = runCtx
	if serve {
		deps.MainIndexHistory = startStandaloneMainHistory(runCtx, group, cfg, deps.Logger)
	}
	deps.SharedKnowledge = webapi.OpenSharedKnowledge(cfg, manager.PlatformDB(), archive, index)
	server := webapi.New(deps)
	defer server.StopSummaryJobs()
	if tasks {
		group.Go(func() error { deps.Payments.RunRecurring(runCtx, slog.Default()); return nil })
		if mediaStore != nil {
			group.Go(func() error { return mediaStore.Run(runCtx) })
			if wikiStore != nil {
				group.Go(func() error { return wikiStore.RunWikiMedia(runCtx, slog.Default()) })
			}
		}
		group.Go(func() error { external.Run(runCtx, slog.Default()); return nil })
		group.Go(func() error { workflows.Run(runCtx, slog.Default()); return nil })
		group.Go(func() error { billingSvc.RunInferenceRecovery(runCtx, slog.Default()); return nil })
		group.Go(func() error { billingSvc.RunPlanGrants(runCtx, slog.Default()); return nil })
		if index != nil {
			group.Go(func() error { index.RunArchiveWorker(runCtx, slog.Default()); return nil })
		}
		if channelProjector != nil {
			group.Go(func() error { channelProjector.Run(runCtx, slog.Default()); return nil })
		}
		group.Go(func() error { deps.Agents.RunWorker(runCtx, slog.Default()); return nil })
		group.Go(func() error { deps.SharedKnowledge.Run(runCtx, slog.Default()); return nil })
		accounts.start(runCtx, group, deps, server)
	}
	if serve {
		group.Go(func() error { return serveWeb(runCtx, cfg, slog.Default(), server) })
	}

	return group.Wait()
}

// BootstrapOwner is available only to the local deployment operator. The secret
// may come from a mounted Docker secret or a pipe via /dev/stdin.
func BootstrapOwner(ctx context.Context, cfg *config.Config, username, passwordPath string) error {
	file, err := os.Open(passwordPath)
	if err != nil {
		return err
	}
	defer file.Close()
	password, err := io.ReadAll(io.LimitReader(file, 4097))
	if err != nil {
		return err
	}
	if len(password) > 4096 {
		return errors.New("password file exceeds 4096 bytes")
	}
	manager := db.NewMain(cfg)
	if err := manager.OpenMain(ctx); err != nil {
		return err
	}
	defer manager.Close()
	if err := manager.RunVersionedMigrations(ctx); err != nil {
		return err
	}
	service := identity.NewService(manager.PlatformDB(), database.DialectMySQL)
	_, err = service.SetupLocalAdmin(ctx, username, username, strings.TrimSuffix(strings.TrimSuffix(string(password), "\n"), "\r"))
	return err
}
