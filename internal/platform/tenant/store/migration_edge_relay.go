// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func edgeRelayMigration() database.Migration {
	return database.Migration{Version: 25, Name: "tenant_outbound_edge_relays", Description: "出站只读设备身份、一次性认领、防重放与私有频道回填租约", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS edge_relay_devices (
		id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		owner_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,telegram_user_id BIGINT NOT NULL,name VARCHAR(96) NOT NULL,state VARCHAR(16) NOT NULL,
		claim_hash BINARY(32) NULL,claim_until BIGINT NOT NULL,pubkey VARBINARY(32) NULL,generation BIGINT NOT NULL DEFAULT 1,
		expires_ms BIGINT NOT NULL,created_ms BIGINT NOT NULL,last_seen BIGINT NOT NULL DEFAULT 0,
		holder CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',fence CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',
		current_job CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',lease_until BIGINT NOT NULL DEFAULT 0,next_ms BIGINT NOT NULL DEFAULT 0,
		INDEX idx_edge_devices_owner(tenant_id,owner_id,state),FOREIGN KEY(tenant_id) REFERENCES tenants(id) ON DELETE CASCADE,
		FOREIGN KEY(owner_id) REFERENCES platform_users(id) ON DELETE CASCADE
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS edge_request_nonces (
		tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,device_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		nonce CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,expires_ms BIGINT NOT NULL,
		PRIMARY KEY(tenant_id,device_id,nonce),INDEX idx_edge_nonce_expiry(device_id,expires_ms),
		FOREIGN KEY(device_id) REFERENCES edge_relay_devices(id) ON DELETE CASCADE
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS edge_history_jobs (
		id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		device_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, since_sec BIGINT NOT NULL,max_messages INT NOT NULL,
		state VARCHAR(16) NOT NULL,seen_count INT NOT NULL DEFAULT 0,saved_count INT NOT NULL DEFAULT 0,offset_id BIGINT NOT NULL DEFAULT 0,
		attempts INT NOT NULL DEFAULT 0,last_receipt CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',last_error VARCHAR(32) NOT NULL DEFAULT '',
		created_ms BIGINT NOT NULL,expires_ms BIGINT NOT NULL,INDEX idx_edge_jobs(tenant_id,device_id,state,id),
		FOREIGN KEY(device_id) REFERENCES edge_relay_devices(id) ON DELETE CASCADE,FOREIGN KEY(managed_chat_id) REFERENCES managed_chats(id) ON DELETE CASCADE
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS edge_source_origins (
		tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,telegram_message_id BIGINT NOT NULL,
		revision BIGINT NOT NULL,device_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		PRIMARY KEY(tenant_id,community_id,managed_chat_id,telegram_message_id),
		FOREIGN KEY(tenant_id,community_id,managed_chat_id,telegram_message_id)
		REFERENCES private_knowledge_sources(tenant_id,community_id,managed_chat_id,telegram_message_id) ON DELETE CASCADE
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
	}}
}
