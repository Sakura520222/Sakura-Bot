// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func customBotMigration() database.Migration {
	return database.Migration{Version: 15, Name: "tenant_custom_bot_accounts", Description: "租户专属 Bot、加密凭据、Webhook 注册状态和受管会话绑定",
		UpStatements: []string{
			`CREATE TABLE IF NOT EXISTS tenant_custom_bots (
				id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
				tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				bot_id BIGINT NOT NULL UNIQUE, username VARCHAR(64) NOT NULL, display_name VARCHAR(160) NOT NULL,
				generation BIGINT NOT NULL, status VARCHAR(16) NOT NULL, credential JSON NULL,
				registered_url VARCHAR(512) NOT NULL DEFAULT '', next_retry BIGINT NOT NULL DEFAULT 0, last_error VARCHAR(32) NOT NULL DEFAULT '',
				updated_at DATETIME(6) NOT NULL,
				INDEX idx_custom_bots_tenant (tenant_id,status), INDEX idx_custom_bots_retry (status,next_retry),
				FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE CASCADE
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
			`CREATE TABLE IF NOT EXISTS custom_bot_chat_bindings (
				tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
				account_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				INDEX idx_custom_bot_chats (tenant_id,account_id),
				FOREIGN KEY (managed_chat_id) REFERENCES managed_chats(id) ON DELETE CASCADE,
				FOREIGN KEY (account_id) REFERENCES tenant_custom_bots(id) ON DELETE CASCADE
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
	}
}
