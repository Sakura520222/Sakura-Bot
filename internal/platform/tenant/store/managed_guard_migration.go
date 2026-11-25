// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func managedGuardMigration() database.Migration {
	return database.Migration{Version: 13, Name: "managed_group_guard", Description: "受管群的 Guard 策略、消息版本、案件及审计", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS managed_guard_policies (
            tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            revision BIGINT NOT NULL, enabled_since BIGINT NOT NULL, mode VARCHAR(16) NOT NULL, rules_json TEXT NOT NULL,
            PRIMARY KEY(tenant_id,community_id,managed_chat_id),
            CONSTRAINT fk_mguard_policy FOREIGN KEY(managed_chat_id) REFERENCES managed_chats(id) ON DELETE CASCADE
        ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS managed_guard_cases (
            tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            message_id BIGINT NOT NULL, sender_id BIGINT NOT NULL, bot_id BIGINT NOT NULL,
            source_time BIGINT NOT NULL, update_id BIGINT NOT NULL, policy_revision BIGINT NOT NULL,
            rule_id VARCHAR(64) NOT NULL, target VARCHAR(16) NOT NULL, evidence VARCHAR(256) NOT NULL,
            status VARCHAR(24) NOT NULL, reviewed BOOLEAN NOT NULL DEFAULT FALSE, updated_at BIGINT NOT NULL,
            PRIMARY KEY(tenant_id,community_id,managed_chat_id,message_id),
            UNIQUE KEY uq_mguard_case(id), KEY idx_mguard_recent(tenant_id,community_id,managed_chat_id,updated_at),
            KEY idx_mguard_retention(updated_at),
            CONSTRAINT fk_mguard_case FOREIGN KEY(tenant_id,community_id,managed_chat_id)
              REFERENCES managed_guard_policies(tenant_id,community_id,managed_chat_id) ON DELETE CASCADE
        ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS managed_guard_audit (
            tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            actor VARCHAR(96) NOT NULL, event VARCHAR(40) NOT NULL, case_id VARCHAR(32) NOT NULL,
            policy_revision BIGINT NOT NULL, occurred_at BIGINT NOT NULL,
            PRIMARY KEY(tenant_id,community_id,managed_chat_id,id), KEY idx_mguard_audit_expiry(occurred_at),
            CONSTRAINT fk_mguard_audit FOREIGN KEY(tenant_id,community_id,managed_chat_id)
              REFERENCES managed_guard_policies(tenant_id,community_id,managed_chat_id) ON DELETE CASCADE
        ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
	}}
}
