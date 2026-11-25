// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func managedDistributionMigration() database.Migration {
	return database.Migration{Version: 17, Name: "managed_content_distribution", Description: "受管频道的租户分发策略、持久发件与消息映射", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS forwarding_rules (
 id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 source_asset CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 target_asset CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 mode VARCHAR(12) NOT NULL, sync_edits BOOLEAN NOT NULL, delete_policy VARCHAR(12) NOT NULL,
 enabled BOOLEAN NOT NULL, enabled_since BIGINT NOT NULL, revision BIGINT NOT NULL,
 created_by VARCHAR(96) NOT NULL, updated_by VARCHAR(96) NOT NULL,
 UNIQUE KEY uq_distribution_route(tenant_id,community_id,source_asset,target_asset),
 KEY idx_distribution_target(tenant_id,community_id,target_asset),
 CONSTRAINT fk_distr_src FOREIGN KEY(source_asset) REFERENCES managed_chats(id) ON DELETE CASCADE,
 CONSTRAINT fk_distr_dst FOREIGN KEY(target_asset) REFERENCES managed_chats(id) ON DELETE CASCADE
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS forward_message_mappings (
 id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 rule_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 source_chat_id BIGINT NOT NULL, source_message_id BIGINT NOT NULL, source_grouped_id VARCHAR(96) NOT NULL DEFAULT '',
 target_chat_id BIGINT NOT NULL, target_message_id BIGINT NOT NULL DEFAULT 0, bot_id BIGINT NOT NULL,
 source_time BIGINT NOT NULL, source_update BIGINT NOT NULL, source_deleted BOOLEAN NOT NULL DEFAULT FALSE,
 desired_json MEDIUMTEXT NOT NULL, applied_json MEDIUMTEXT NOT NULL, applied_hash CHAR(64) NOT NULL DEFAULT '',
 sync_status VARCHAR(24) NOT NULL, reason_code VARCHAR(48) NOT NULL DEFAULT '',
 attempts INT NOT NULL DEFAULT 0, due_at BIGINT NOT NULL DEFAULT 0, lease_id CHAR(32) NOT NULL DEFAULT '',
 updated_at BIGINT NOT NULL,
 UNIQUE KEY uq_distribution_message(tenant_id,rule_id,source_message_id),
 KEY idx_distribution_due(bot_id,sync_status,due_at),
 KEY idx_distribution_target_msg(tenant_id,community_id,target_chat_id,target_message_id),
 KEY idx_distribution_album(tenant_id,rule_id,source_grouped_id,source_message_id),
 CONSTRAINT fk_distr_map_rule FOREIGN KEY(rule_id) REFERENCES forwarding_rules(id) ON DELETE CASCADE
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
	}}
}
