// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func hostedUserBotMigration() database.Migration {
	return database.Migration{Version: 21, Name: "tenant_userbot_workers", Description: "租户授权的 MTProto 会话、账号工作租约与频道历史回填", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS tenant_userbots (
			id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			owner_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,telegram_user_id BIGINT NOT NULL,
			state VARCHAR(24) NOT NULL,generation BIGINT NOT NULL,consented_ms BIGINT NOT NULL,deadline_ms BIGINT NOT NULL DEFAULT 0,
			session_box JSON NULL,prompt_box JSON NULL,proof_box JSON NULL,prompt_nonce CHAR(32) NOT NULL DEFAULT '',
			prompt_kind VARCHAR(16) NOT NULL DEFAULT '',prompt_until BIGINT NOT NULL DEFAULT 0,
			fence CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',lease_until BIGINT NOT NULL DEFAULT 0,
			next_ms BIGINT NOT NULL DEFAULT 0,last_error VARCHAR(40) NOT NULL DEFAULT '',
			UNIQUE KEY uq_hosted_tg_identity (tenant_id,telegram_user_id), KEY idx_hosted_tenant_owner(tenant_id,owner_id),
			KEY idx_hosted_worker(state,next_ms,lease_until), FOREIGN KEY(tenant_id) REFERENCES tenants(id) ON DELETE CASCADE,
			FOREIGN KEY(owner_id) REFERENCES platform_users(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS userbot_peer_cache (
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,account_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, peer_box JSON NOT NULL,
			PRIMARY KEY(tenant_id,account_id,managed_chat_id),FOREIGN KEY(account_id) REFERENCES tenant_userbots(id) ON DELETE CASCADE,
			FOREIGN KEY(managed_chat_id) REFERENCES managed_chats(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS userbot_history_jobs (
			id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,account_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,generation BIGINT NOT NULL,state VARCHAR(24) NOT NULL,
			since_sec BIGINT NOT NULL,max_messages INT NOT NULL,seen_count INT NOT NULL DEFAULT 0,saved_count INT NOT NULL DEFAULT 0,
			offset_id INT NOT NULL DEFAULT 0,invite_box JSON NULL,last_error VARCHAR(40) NOT NULL DEFAULT '',attempts INT NOT NULL DEFAULT 0,created_ms BIGINT NOT NULL,
			KEY idx_userbot_jobs(tenant_id,account_id,state,id),FOREIGN KEY(account_id) REFERENCES tenant_userbots(id) ON DELETE CASCADE,
			FOREIGN KEY(managed_chat_id) REFERENCES managed_chats(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
	}}
}
