// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func chatTakeoverMigration() database.Migration {
	return database.Migration{
		Version:     71,
		Name:        "managed_chat_takeover_requests",
		Description: "受管会话创建者接管申请和原租户通知",
		UpStatements: []string{
			`CREATE TABLE IF NOT EXISTS managed_chat_takeover_requests (
				id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
				tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				actor_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				source_asset_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				telegram_chat_id BIGINT NOT NULL,
				title VARCHAR(255) NOT NULL,
				created_at_ms BIGINT NOT NULL,
				UNIQUE KEY uq_chat_takeover_actor (tenant_id,community_id,actor_id,source_asset_id),
				KEY idx_chat_takeover_out (tenant_id,community_id,actor_id,created_at_ms,id),
				CONSTRAINT fk_chat_takeover_tenant FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE CASCADE,
				CONSTRAINT fk_chat_takeover_community FOREIGN KEY (community_id) REFERENCES communities(id) ON DELETE CASCADE,
				CONSTRAINT fk_chat_takeover_actor FOREIGN KEY (actor_id) REFERENCES platform_users(id) ON DELETE CASCADE
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
			`CREATE TABLE IF NOT EXISTS managed_chat_takeover_notices (
				request_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
				tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				KEY idx_chat_takeover_in (tenant_id,community_id,request_id),
				CONSTRAINT fk_chat_takeover_notice_request FOREIGN KEY (request_id) REFERENCES managed_chat_takeover_requests(id) ON DELETE CASCADE,
				CONSTRAINT fk_chat_takeover_notice_tenant FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE CASCADE,
				CONSTRAINT fk_chat_takeover_notice_community FOREIGN KEY (community_id) REFERENCES communities(id) ON DELETE CASCADE
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		},
	}
}
