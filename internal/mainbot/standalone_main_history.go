// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package mainbot

import (
	"context"
	"errors"
	"log/slog"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/Sakura520222/Sakura-Bot/internal/webapi"
	"golang.org/x/sync/errgroup"
)

const standaloneMainHistoryRPC = "SAKURA_MAIN_HISTORY_RPC"

func standaloneMainHistoryOptions(cfg *config.Config) (opts mtproto.BotOptions, enabled bool, err error) {
	if cfg == nil || cfg.Env == nil || !cfg.Env.GetBoolDef(standaloneMainHistoryRPC, false) {
		return opts, false, nil
	}
	apiID, apiErr := cfg.TelegramAPIID()
	hash := cfg.TelegramAPIHash()
	token := cfg.TelegramBotToken()
	_, validBot := tg.BotIDFromToken(token)
	if apiErr != nil || apiID <= 0 || hash == "" || !validBot {
		return opts, true, errors.New("需要有效的 TELEGRAM_API_ID、TELEGRAM_API_HASH 和主 Bot 令牌")
	}
	return mtproto.BotOptions{RPCOnly: true, APIID: apiID, APIHash: hash, BotToken: token}, true, nil
}

func startStandaloneMainHistory(ctx context.Context, group *errgroup.Group, cfg *config.Config, logger *slog.Logger) webapi.MainIndexHistoryReader {
	opts, enabled, err := standaloneMainHistoryOptions(cfg)
	if err != nil {
		logger.WarnContext(ctx, "独立控制面主 Bot 历史回读不可用", "error", err)
		return nil
	}
	if !enabled {
		return nil
	}
	opts.Logger = logger
	client := mtproto.NewClient(mtproto.WithLogger(logger), mtproto.WithSessionStorage(mtproto.NewHybridSessionStorage("")))
	group.Go(func() error {
		err := client.StartBot(ctx, opts)
		if ctx.Err() == nil {
			logger.WarnContext(ctx, "独立控制面主 Bot 历史回读连接已停止", "error", err)
		}
		return nil
	})
	return client
}
