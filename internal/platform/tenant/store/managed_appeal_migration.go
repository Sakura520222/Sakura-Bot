// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func managedAppealMigration() database.Migration {
	return database.Migration{Version: 70, Name: "managed_group_appeals", Description: "托管群的封禁申诉、审核记录与执行回执", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS managed_guard_appeals (
            tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            bot_id BIGINT NOT NULL, user_id BIGINT NOT NULL, ban_until BIGINT NOT NULL,
            status VARCHAR(24) NOT NULL, revision BIGINT NOT NULL, active_key TINYINT NULL,
            prompt_id BIGINT NOT NULL DEFAULT 0, evidence_json MEDIUMTEXT NOT NULL,
            decision_reason VARCHAR(1000) NOT NULL DEFAULT '',
            ban_changed BOOLEAN NOT NULL DEFAULT FALSE,
            opened_at BIGINT NOT NULL, updated_at BIGINT NOT NULL,
            PRIMARY KEY (tenant_id,community_id,managed_chat_id,id), UNIQUE KEY uq_mgap_id(id),
            UNIQUE KEY uq_mgap_active(tenant_id,community_id,managed_chat_id,user_id,active_key),
            KEY idx_mgap_prompt(bot_id,user_id,prompt_id),
            KEY idx_mgap_list(tenant_id,community_id,managed_chat_id,updated_at,id),
            KEY idx_mgap_subject(tenant_id,community_id,managed_chat_id,user_id,bot_id,opened_at,id),
            CONSTRAINT fk_mgap_chat FOREIGN KEY(managed_chat_id) REFERENCES managed_chats(id) ON DELETE CASCADE
        ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS managed_guard_appeal_prompts (
            tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            appeal_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            bot_id BIGINT NOT NULL, user_id BIGINT NOT NULL, prompt_id BIGINT NOT NULL,
            PRIMARY KEY(bot_id,user_id,prompt_id),
            KEY idx_mgap_prompt_appeal(tenant_id,community_id,managed_chat_id,appeal_id),
            CONSTRAINT fk_mgap_prompt_appeal FOREIGN KEY(tenant_id,community_id,managed_chat_id,appeal_id)
              REFERENCES managed_guard_appeals(tenant_id,community_id,managed_chat_id,id) ON DELETE CASCADE
        ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS managed_guard_appeal_reviews (
            tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            appeal_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            request_key CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            actor_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
            telegram_actor BIGINT NOT NULL, bot_id BIGINT NOT NULL,
            revision BIGINT NOT NULL, action VARCHAR(12) NOT NULL, reason TEXT NOT NULL,
            status VARCHAR(16) NOT NULL, result_code VARCHAR(48) NOT NULL DEFAULT '',
            lease_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',
            unban_armed BOOLEAN NOT NULL DEFAULT FALSE,
            available_at BIGINT NOT NULL, created_at BIGINT NOT NULL, updated_at BIGINT NOT NULL,
            PRIMARY KEY(tenant_id,community_id,managed_chat_id,appeal_id,id),
            UNIQUE KEY uq_mgap_review(actor_id,appeal_id,request_key),
            KEY idx_mgap_review_due(status,available_at,id),
            CONSTRAINT fk_mgap_review_appeal FOREIGN KEY(tenant_id,community_id,managed_chat_id,appeal_id)
              REFERENCES managed_guard_appeals(tenant_id,community_id,managed_chat_id,id) ON DELETE CASCADE
        ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
	}, UpFunc: func(ctx context.Context, conn *sql.Conn) error {
		return database.EnsureColumn(ctx, conn, "tenant_custom_bots", "appeal_updates_v", "TINYINT UNSIGNED NOT NULL DEFAULT 0, ALGORITHM=INSTANT")
	}}
}
