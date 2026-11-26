// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func mainWebhookHandoverMigration() database.Migration {
	return database.Migration{Version: 46, Name: "original_main_webhook_handover", Description: "主 Bot 原地切换的短期交接记录", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS main_bot_webhook_handover (
 bot_id BIGINT PRIMARY KEY, endpoint_sha256 BINARY(32) NOT NULL,
 native_generation_ms BIGINT NOT NULL, observed_since_ms BIGINT NOT NULL,
 heartbeat_ms BIGINT NOT NULL, expires_ms BIGINT NOT NULL
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
	}}
}
