// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func scheduledPublicationMigration() database.Migration {
	return database.Migration{
		Version: 67, Name: "scheduled_channel_publications", Description: "持久化频道定时发布和投递状态",
		UpStatements: []string{`CREATE TABLE IF NOT EXISTS scheduled_publications (
			id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			actor_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			client_key CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			markdown TEXT NOT NULL,
			message_json TEXT NOT NULL,
			publish_at BIGINT NOT NULL,
			next_attempt BIGINT NOT NULL,
			revision BIGINT NOT NULL,
			state VARCHAR(24) NOT NULL,
			lease_until BIGINT NOT NULL DEFAULT 0,
			telegram_message_id BIGINT NOT NULL DEFAULT 0,
			result_code VARCHAR(48) NOT NULL DEFAULT '',
			updated_at BIGINT NOT NULL,
			UNIQUE KEY uq_publication_request (tenant_id,community_id,client_key),
			KEY idx_publication_list (tenant_id,community_id,publish_at,id),
			KEY idx_publication_due (state,next_attempt,id),
			KEY idx_publication_expired (state,lease_until,id),
			CONSTRAINT fk_publication_chat FOREIGN KEY (managed_chat_id) REFERENCES managed_chats(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`},
	}
}
