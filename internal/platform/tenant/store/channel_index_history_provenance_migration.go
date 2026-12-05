// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func channelIndexHistoryProvenanceMigration() database.Migration {
	return database.Migration{Version: 86, Name: "channel_index_verified_history", Description: "记录独立核验的频道历史修订、采集代际与私有索引游标", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS channel_index_verified_history (
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, generation BIGINT NOT NULL,telegram_message_id BIGINT NOT NULL,
 main_bot_id BIGINT NOT NULL,enrollment_revision BIGINT NOT NULL,source_revision BIGINT NOT NULL,projection_revision BIGINT NOT NULL,
 published_at BIGINT NOT NULL, device_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,verified_at BIGINT NOT NULL,
 PRIMARY KEY(tenant_id,community_id,managed_chat_id,generation,telegram_message_id),
 KEY idx_channel_history_projection(tenant_id,community_id,managed_chat_id,generation,projection_revision,telegram_message_id),
 FOREIGN KEY(managed_chat_id) REFERENCES managed_chats(id) ON DELETE CASCADE,
 CHECK(generation>0 AND main_bot_id>0 AND enrollment_revision>0 AND telegram_message_id>0 AND source_revision>=0 AND projection_revision>=source_revision)
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
	}}
}
