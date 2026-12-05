// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func channelIndexProjectionMigration() database.Migration {
	return database.Migration{
		Version: 84, Name: "channel_index_projection", Description: "维护频道全文索引的持久进度与消费租约",
		UpStatements: []string{`CREATE TABLE IF NOT EXISTS channel_index_projection (
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			generation BIGINT NOT NULL,
			cursor_revision BIGINT NOT NULL,
			cursor_message_id BIGINT NOT NULL,
			target_revision BIGINT NOT NULL,
			target_message_id BIGINT NOT NULL,
			lease_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			available_at BIGINT NOT NULL,
			failures INT NOT NULL,
			PRIMARY KEY (tenant_id, community_id, managed_chat_id),
			INDEX idx_channel_index_projection_due (available_at, tenant_id, community_id, managed_chat_id),
			CONSTRAINT fk_channel_index_projection_enrollment FOREIGN KEY (tenant_id, community_id, managed_chat_id)
				REFERENCES channel_index_enrollments (tenant_id, community_id, managed_chat_id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`},
	}
}
