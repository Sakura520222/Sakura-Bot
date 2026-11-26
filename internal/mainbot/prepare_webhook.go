// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package mainbot

import (
	"context"
	"errors"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/originalwebhook"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

// PrepareMainWebhook uses the replacement configuration to record the
// readiness of the currently running original MTProto receiver.
func PrepareMainWebhook(ctx context.Context, cfg *config.Config) error {
	if !cfg.InPlaceSaaS() || !cfg.MainWebhookTransport() {
		return errors.New("preparing main Webhook requires the original SaaS instance's replacement configuration")
	}
	token := cfg.TelegramBotToken()
	id, ok := tg.BotIDFromToken(token)
	if !ok {
		return errors.New("invalid main Bot identity")
	}
	endpoint := strings.TrimSpace(cfg.Env.Get("TELEGRAM_WEBHOOK_PUBLIC_URL"))
	secret := cfg.TelegramWebhookSecret()
	if endpoint == "" || secret == "" || secret == strings.TrimSpace(cfg.Env.Get("ASSISTANT_WEBHOOK_SECRET")) {
		return errors.New("main Webhook requires an HTTPS endpoint and an independent secret")
	}
	manager := db.NewMain(cfg)
	if err := manager.OpenMain(ctx); err != nil {
		return err
	}
	defer manager.Close()
	pdb := manager.PlatformDB()
	api := tg.NewDirectBotAPI()
	if _, err := botingress.NewMain(cfg, pdb, database.DialectMySQL, api, nil); err != nil {
		return err
	}
	queue := originalwebhook.New(pdb, id, nil, originalwebhook.Policy{})
	return queue.PrepareWebhook(ctx, endpoint, func(call context.Context) (originalwebhook.RemoteReceiver, error) {
		return originalReceiverInfo(call, api, token)
	})
}
