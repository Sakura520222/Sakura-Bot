// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func deletedMemberRemovalMigration() database.Migration {
	const id = "CHAR(32) CHARACTER SET ascii COLLATE ascii_bin"
	return database.Migration{
		Version:     75,
		Name:        "hosted_deleted_member_removals",
		Description: "保存托管群已销号成员移除确认与逐项处理记录",
		UpStatements: []string{
			`CREATE TABLE IF NOT EXISTS userbot_deleted_member_removals (
				tenant_id ` + id + ` NOT NULL, scan_id ` + id + ` NOT NULL, managed_chat_id ` + id + ` NOT NULL,
				ticket_hash BINARY(32) NOT NULL, expires_ms BIGINT NOT NULL, state VARCHAR(16) NOT NULL,
				active_run TINYINT NULL, total_count INT NOT NULL, removed_count INT NOT NULL DEFAULT 0,
				skipped_count INT NOT NULL DEFAULT 0, review_count INT NOT NULL DEFAULT 0,
				cursor_user_id BIGINT NOT NULL DEFAULT 0, dispatch_user_id BIGINT NOT NULL DEFAULT 0,
				claim_fence ` + id + ` NOT NULL DEFAULT '', claim_until BIGINT NOT NULL DEFAULT 0,
				created_ms BIGINT NOT NULL, updated_ms BIGINT NOT NULL,
				PRIMARY KEY (tenant_id,scan_id), UNIQUE KEY uq_deleted_member_removal_active (tenant_id,managed_chat_id,active_run),
				KEY idx_deleted_member_removal_work (tenant_id,state,claim_until),
				KEY idx_deleted_member_removal_expired (state,claim_until),
				FOREIGN KEY (tenant_id,scan_id) REFERENCES userbot_deleted_member_scans(tenant_id,id) ON DELETE CASCADE
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
			`CREATE TABLE IF NOT EXISTS userbot_deleted_member_removal_items (
				tenant_id ` + id + ` NOT NULL, scan_id ` + id + ` NOT NULL, telegram_user_id BIGINT NOT NULL,
				state VARCHAR(16) NOT NULL, updated_ms BIGINT NOT NULL,
				PRIMARY KEY (tenant_id,scan_id,telegram_user_id),
				FOREIGN KEY (tenant_id,scan_id) REFERENCES userbot_deleted_member_removals(tenant_id,scan_id) ON DELETE CASCADE,
				FOREIGN KEY (tenant_id,scan_id,telegram_user_id)
					REFERENCES userbot_deleted_member_scan_items(tenant_id,scan_id,telegram_user_id) ON DELETE CASCADE
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
		UpFunc: func(ctx context.Context, conn *sql.Conn) error {
			return database.EnsureColumn(ctx, conn, "userbot_deleted_member_scan_items", "access_box", "JSON NULL")
		},
	}
}
