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
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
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
	archive := knowledgearchive.NewStore(manager.ScopedDB(), database.DialectMySQL)
	deps := webapi.Deps{ControlPlane: true, Context: ctx, Config: cfg, DB: manager, TenantRepo: repo,
		Onboarding: tenantstore.NewOnboardingService(repo), DirectBotAPI: tg.NewDirectBotAPI(),
		KnowledgeArchive: archive, StartedAt: time.Now(), Logger: slog.Default(), StaticDir: webStaticDir()}
	if wiki.LoginConfigFrom(cfg) != nil {
		store := wiki.NewStore(manager.DB)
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
	deps.Context = runCtx
	ingress, err := botingress.NewMain(cfg, manager.PlatformDB(), database.DialectMySQL, deps.DirectBotAPI, slog.Default())
	if err != nil {
		if index != nil {
			_ = index.Close()
		}
		return err
	}
	billingSvc := billing.NewService(manager.PlatformDB(), database.DialectMySQL)
	deps.Billing = billingSvc
	custom, err := botingress.OpenCustomAccounts(cfg, manager.PlatformDB(), database.DialectMySQL, deps.DirectBotAPI, billingSvc, slog.Default())
	if err != nil {
		if index != nil {
			_ = index.Close()
		}
		return err
	}
	if ingress != nil {
		deps.WebhookHandler = ingress.Handler
		deps.WebhookQueue = ingress
		deps.ManagedGuard = ingress.ManagedGuard()
		deps.BindingBotIdentity = ingress.Identity
		group.Go(func() error { return ingress.Run(runCtx) })
	}
	if custom != nil {
		deps.CustomBots = custom
		group.Go(func() error { return custom.Run(runCtx) })
	}
	group.Go(func() error { billingSvc.RunInferenceRecovery(runCtx, slog.Default()); return nil })
	group.Go(func() error { billingSvc.RunPlanGrants(runCtx, slog.Default()); return nil })
	if index != nil {
		deps.PrivateKnowledge = index
		defer index.Close()
		group.Go(func() error { index.RunArchiveWorker(runCtx, slog.Default()); return nil })
	}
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
