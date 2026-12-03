// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func assistantReplyPartsMigration() database.Migration {
	return database.Migration{
		Version:     78,
		Name:        "assistant_reply_parts",
		Description: "分段保存超过单列容量的托管助手回复",
		UpStatements: []string{`CREATE TABLE IF NOT EXISTS assistant_reply_parts (
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			bot_id BIGINT NOT NULL,
			update_id BIGINT NOT NULL,
			part_number INT UNSIGNED NOT NULL,
			part_count INT UNSIGNED NOT NULL,
			part_text TEXT NOT NULL,
			PRIMARY KEY (tenant_id,bot_id,update_id,part_number),
			CONSTRAINT fk_assistant_reply_parts_reply FOREIGN KEY (tenant_id,bot_id,update_id)
				REFERENCES assistant_replies(tenant_id,bot_id,update_id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`},
	}
}
