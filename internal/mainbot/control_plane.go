// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package mainbot

import (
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
	"github.com/Sakura520222/Sakura-Bot/internal/platform/automation"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/mediaassets"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/userbotpool"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/Sakura520222/Sakura-Bot/internal/webapi"
	"github.com/Sakura520222/Sakura-Bot/internal/wiki"
	"golang.org/x/sync/errgroup"
)

// RunControlPlane serves the tenant console without a Telegram polling or MTProto session.
func RunControlPlane(ctx context.Context, cfg *config.Config) error {
	if !cfg.IsSaaSMode() {
		return errors.New("--control-plane requires SAKURA_DEPLOY_MODE=saas")
	}
	if err := cfg.Init(); err != nil && !errors.Is(err, os.ErrNotExist) {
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
	repo := tenantstore.NewRepository(manager.PlatformDB())
	billingSvc := billing.NewService(manager.PlatformDB(), database.DialectMySQL)
	workflows := automation.New(manager.PlatformDB(), database.DialectMySQL, billingSvc.AdmitWorkflow)
	external := webapi.OpenIntegrations(cfg, manager.PlatformDB())
	archive := knowledgearchive.NewStore(manager.ScopedDB(), database.DialectMySQL).WithChangeHook(workflows.ArchiveChanged).WithChangeHook(external.ArchiveChanged)
	mediaStore, err := mediaassets.Open(cfg, manager.PlatformDB(), database.DialectMySQL)
	if err != nil {
		return err
	}
	deps := webapi.Deps{Integrations: external, Workflows: workflows, ControlPlane: true, MediaAssets: mediaStore, Context: ctx, Config: cfg, DB: manager, TenantRepo: repo,
		Onboarding: tenantstore.NewOnboardingService(repo).WithChatBinding(workflows.ChatBound).WithChatBinding(external.ChatBound), DirectBotAPI: tg.NewDirectBotAPI(),
		KnowledgeArchive: archive, StartedAt: time.Now(), Logger: slog.Default(), StaticDir: webStaticDir()}
	hostedUsers, err := userbotpool.Open(cfg, manager.PlatformDB(), database.DialectMySQL)
	if err != nil {
		return err
	}
	deps.HostedUserBots = hostedUsers
	if hostedUsers != nil {
		archive = archive.WithPauseHook(userbotpool.CancelOnPause)
		deps.KnowledgeArchive = archive
	}
	var wikiStore *wiki.Store
	if wiki.LoginConfigFrom(cfg) != nil {
		store := wiki.NewStore(manager.DB)
		if err := store.UseMedia(mediaStore, cfg.Env.Get("WIKI_MEDIA_MODE")); err != nil {
			return err
		}
		wikiStore = store
		deps.WikiMediaStatus = store.MediaProgress
		if err := store.Initialize(ctx); err != nil {
			return fmt.Errorf("initialize OIDC store: %w", err)
		}
		deps.WikiAccounts = wiki.NewAccountService(store)
	}
	index, err := webapi.OpenArchiveIndex(cfg, manager.PlatformDB(), archive, nil)
	if err != nil {
		return err
	}
	group, runCtx := errgroup.WithContext(ctx)
	life, err := webapi.OpenTenantLifecycle(cfg, manager.PlatformDB(), index)
	if err != nil {
		return err
	}
	deps.TenantLifecycle = life
	group.Go(func() error { return life.Run(runCtx, slog.Default()) })
	deps.Context = runCtx
	deps.Agents = webapi.OpenAgentRuntime(cfg, manager.PlatformDB(), billingSvc)
	ingress, err := botingress.NewMain(cfg, manager.PlatformDB(), database.DialectMySQL, deps.DirectBotAPI, slog.Default())
	if err != nil {
		if index != nil {
			_ = index.Close()
		}
		return err
	}
	deps.Billing = billingSvc
	custom, err := botingress.OpenCustomAccounts(cfg, manager.PlatformDB(), database.DialectMySQL, deps.DirectBotAPI, billingSvc, slog.Default())
	if err != nil {
		if index != nil {
			_ = index.Close()
		}
		return err
	}
	if mediaStore != nil {
		group.Go(func() error { return mediaStore.Run(runCtx) })
		if wikiStore != nil {
			group.Go(func() error { return wikiStore.RunWikiMedia(runCtx, slog.Default()) })
		}
	}
	if ingress != nil {
		ingress.UseArchive(archive)
		ingress.UseAgentApprovals(deps.Agents)
		deps.WebhookHandler = ingress.Handler
		deps.WebhookQueue = ingress
		deps.ManagedGuard = ingress.ManagedGuard()
		deps.Distribution = ingress.Distribution()
		deps.CheckDistribution = ingress.CheckDistribution
		group.Go(func() error { return ingress.RunDistribution(runCtx) })
		deps.BindingBotIdentity = ingress.Identity
		group.Go(func() error { return ingress.Run(runCtx) })
	}
	if custom != nil {
		deps.CustomBots = custom
		group.Go(func() error { return custom.Run(runCtx) })
	}
	group.Go(func() error { external.Run(runCtx, slog.Default()); return nil })
	group.Go(func() error { workflows.Run(runCtx, slog.Default()); return nil })
	group.Go(func() error { billingSvc.RunInferenceRecovery(runCtx, slog.Default()); return nil })
	group.Go(func() error { billingSvc.RunPlanGrants(runCtx, slog.Default()); return nil })
	if index != nil {
		deps.PrivateKnowledge = index
		defer index.Close()
		group.Go(func() error { index.RunArchiveWorker(runCtx, slog.Default()); return nil })
	}
	deps.SharedKnowledge = webapi.OpenSharedKnowledge(cfg, manager.PlatformDB(), archive, index)
	group.Go(func() error { deps.Agents.RunWorker(runCtx, slog.Default()); return nil })
	group.Go(func() error { deps.SharedKnowledge.Run(runCtx, slog.Default()); return nil })
	server := webapi.New(deps)
	group.Go(func() error { return serveWeb(runCtx, cfg, slog.Default(), server) })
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
