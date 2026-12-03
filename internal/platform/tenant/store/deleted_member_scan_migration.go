// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func deletedMemberScanMigration() database.Migration {
	const id = "CHAR(32) CHARACTER SET ascii COLLATE ascii_bin"
	return database.Migration{
		Version:     74,
		Name:        "hosted_deleted_member_scans",
		Description: "按租户保存托管群已销号成员扫描、分页进度与内部结果",
		UpStatements: []string{
			`CREATE TABLE IF NOT EXISTS userbot_deleted_member_scans (
				id ` + id + ` PRIMARY KEY, tenant_id ` + id + ` NOT NULL,
				community_id ` + id + ` NOT NULL, managed_chat_id ` + id + ` NOT NULL,
				actor_id ` + id + ` NOT NULL, account_id ` + id + ` NOT NULL, account_generation BIGINT NOT NULL,
				telegram_chat_id BIGINT NOT NULL, bot_id BIGINT NOT NULL,
				bot_account_id ` + id + ` NOT NULL DEFAULT '', bot_generation BIGINT NOT NULL DEFAULT 0,
				request_hash BINARY(32) NOT NULL, state VARCHAR(16) NOT NULL,
				active_scan TINYINT NULL, claim_fence ` + id + ` NOT NULL DEFAULT '', claim_until BIGINT NOT NULL DEFAULT 0,
				next_ms BIGINT NOT NULL DEFAULT 0, offset_id INT NOT NULL DEFAULT 0, seen_count INT NOT NULL DEFAULT 0,
				found_count INT NOT NULL DEFAULT 0, attempts INT NOT NULL DEFAULT 0,
				last_error VARCHAR(40) NOT NULL DEFAULT '', created_ms BIGINT NOT NULL, updated_ms BIGINT NOT NULL,
				UNIQUE KEY uq_deleted_member_scan_scope (tenant_id,id),
				UNIQUE KEY uq_deleted_member_scan_request (tenant_id,community_id,managed_chat_id,actor_id,request_hash),
				UNIQUE KEY uq_deleted_member_scan_active (tenant_id,bot_id,managed_chat_id,active_scan),
				KEY idx_deleted_member_scan_due (tenant_id,account_id,state,next_ms,id),
				KEY idx_deleted_member_scan_claim (tenant_id,state,claim_until),
				KEY idx_deleted_member_scan_list (tenant_id,community_id,managed_chat_id,actor_id,id),
				FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE CASCADE,
				FOREIGN KEY (managed_chat_id) REFERENCES managed_chats(id) ON DELETE CASCADE,
				FOREIGN KEY (account_id) REFERENCES tenant_userbots(id) ON DELETE CASCADE
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
			`CREATE TABLE IF NOT EXISTS userbot_deleted_member_scan_items (
				tenant_id ` + id + ` NOT NULL, scan_id ` + id + ` NOT NULL, telegram_user_id BIGINT NOT NULL,
				PRIMARY KEY (tenant_id,scan_id,telegram_user_id),
				FOREIGN KEY (tenant_id,scan_id) REFERENCES userbot_deleted_member_scans(tenant_id,id) ON DELETE CASCADE
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
	}
}
