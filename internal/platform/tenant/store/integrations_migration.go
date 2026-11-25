// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func externalAPIMigration() database.Migration {
	return database.Migration{Version: 24, Name: "community_api_keys_and_signed_deliveries", Description: "社区 API 密钥、限流窗口与可重试的签名出站事件", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS tenant_api_keys (
 id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY, tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, actor_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 name VARCHAR(100) NOT NULL, scopes JSON NOT NULL, token_hash BINARY(32) NOT NULL, expires_at BIGINT NOT NULL, created_at BIGINT NOT NULL,
 KEY idx_api_keys_tenant(tenant_id,community_id),FOREIGN KEY(community_id) REFERENCES communities(id) ON DELETE CASCADE
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS api_rate_windows (
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, bucket VARCHAR(40) NOT NULL, minute BIGINT NOT NULL, calls INT NOT NULL,
 PRIMARY KEY(tenant_id,bucket,minute),KEY idx_api_windows_expiry(minute),FOREIGN KEY(tenant_id) REFERENCES tenants(id) ON DELETE CASCADE
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS outgoing_webhooks (
 id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY, tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, actor_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 name VARCHAR(100) NOT NULL, topic VARCHAR(32) NOT NULL, endpoint_label VARCHAR(300) NOT NULL, sealed_url TEXT NOT NULL, sealed_secret TEXT NOT NULL, created_at BIGINT NOT NULL,
 KEY idx_outgoing_webhooks_scope(tenant_id,community_id,topic),FOREIGN KEY(community_id) REFERENCES communities(id) ON DELETE CASCADE
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS webhook_dispatch_gates (
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,available_at BIGINT NOT NULL DEFAULT 0,
			last_sent BIGINT NOT NULL DEFAULT 0,lease VARCHAR(32) NOT NULL DEFAULT '',
			KEY idx_webhook_gate_ready(available_at,last_sent), FOREIGN KEY(tenant_id) REFERENCES tenants(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS webhook_deliveries (
 seq BIGINT AUTO_INCREMENT PRIMARY KEY,id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL UNIQUE,
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 hook_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, asset_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 source_key VARCHAR(96) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, topic VARCHAR(32) NOT NULL, payload JSON NOT NULL,
 state VARCHAR(16) NOT NULL, attempts INT NOT NULL, next_at BIGINT NOT NULL, lease VARCHAR(32) NOT NULL, response_code INT NOT NULL DEFAULT 0,created_at BIGINT NOT NULL,updated_at BIGINT NOT NULL,
 UNIQUE KEY uq_webhook_deliveries_event(tenant_id,hook_id,asset_id,topic,source_key), KEY idx_webhook_deliveries_due(state,next_at,seq), KEY idx_webhook_tenant_due(tenant_id,state,next_at,seq),
 FOREIGN KEY(hook_id) REFERENCES outgoing_webhooks(id) ON DELETE CASCADE, FOREIGN KEY(asset_id) REFERENCES managed_chats(id) ON DELETE CASCADE
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
	}}
}
