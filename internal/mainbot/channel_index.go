// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package mainbot

import (
	"log/slog"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/channelindex"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/Sakura520222/Sakura-Bot/internal/webapi"
)

func openChannelProjector(cfg *config.Config, db *database.PlatformDB, logger *slog.Logger) *channelindex.Projector {
	if !cfg.IsSaaSMode() {
		return nil
	}
	index, err := webapi.OpenChannelSearch(cfg)
	if err != nil {
		logger.Warn("频道全文索引配置无效")
		return nil
	}
	if index == nil {
		return nil
	}
	mainBotID, ok := tg.BotIDFromToken(cfg.TelegramBotToken())
	if !ok {
		logger.Warn("频道全文索引缺少主 Bot 身份")
		return nil
	}
	return channelindex.NewProjector(db, index, mainBotID)
}
