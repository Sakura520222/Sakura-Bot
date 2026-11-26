// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func hostedAssistantMigration() database.Migration {
	return database.Migration{Version: 27, Name: "hosted_assistant_and_dispatch", Description: "托管助手渠道授权、可恢复回复与租户公平调度", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS assistant_group_grants (
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 group_asset CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,source_asset CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 alias_name VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,version CHAR(32) NOT NULL,channel_version CHAR(32) NOT NULL,
 audience VARCHAR(12) NOT NULL,ask_enabled BOOLEAN NOT NULL,summary_enabled BOOLEAN NOT NULL,price_version VARCHAR(40) NOT NULL,
 updated_by VARCHAR(64) NOT NULL,updated_at BIGINT NOT NULL,
 PRIMARY KEY(tenant_id,community_id,group_asset,alias_name), UNIQUE KEY uq_assistant_source(tenant_id,community_id,group_asset,source_asset),
 FOREIGN KEY(group_asset) REFERENCES managed_chats(id) ON DELETE CASCADE, FOREIGN KEY(source_asset) REFERENCES managed_chats(id) ON DELETE CASCADE
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS assistant_replies (
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,bot_id BIGINT NOT NULL,update_id BIGINT NOT NULL,
 chunks MEDIUMTEXT NOT NULL,evidence TEXT NOT NULL,next_part INT NOT NULL DEFAULT 0,expires_at BIGINT NOT NULL,
 PRIMARY KEY(tenant_id,bot_id,update_id),KEY idx_assistant_reply_expiry(expires_at),
 FOREIGN KEY(tenant_id) REFERENCES tenants(id) ON DELETE CASCADE) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS assistant_source_permissions (
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,telegram_message_id BIGINT NOT NULL,revision BIGINT NOT NULL,
 PRIMARY KEY(tenant_id,community_id,managed_chat_id,telegram_message_id),
 FOREIGN KEY(tenant_id,community_id,managed_chat_id,telegram_message_id) REFERENCES private_knowledge_sources(tenant_id,community_id,managed_chat_id,telegram_message_id) ON DELETE CASCADE
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS assistant_request_windows (
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,bot_id BIGINT NOT NULL,actor_id BIGINT NOT NULL,
 minute BIGINT NOT NULL,used INT NOT NULL,PRIMARY KEY(tenant_id,bot_id,actor_id,minute),KEY idx_assistant_window(minute),
 FOREIGN KEY(tenant_id) REFERENCES tenants(id) ON DELETE CASCADE) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS telegram_dispatch_turns (
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,account_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 bot_id BIGINT NOT NULL,served_at BIGINT NOT NULL,PRIMARY KEY(account_id,bot_id,tenant_id),KEY idx_telegram_turn_expiry(served_at)
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
	}}
}
