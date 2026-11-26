// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func forwardingReconciliationMigration() database.Migration {
	const id = "CHAR(32) CHARACTER SET ascii COLLATE ascii_bin"
	return database.Migration{
		Version: 48, Name: "forwarding_reconciliation", Description: "源频道增量核对游标、租约和已验证的消息版本",
		UpStatements: []string{
			`CREATE TABLE IF NOT EXISTS forward_reconciliation (
 rule_id ` + id + ` PRIMARY KEY,tenant_id ` + id + ` NOT NULL,community_id ` + id + ` NOT NULL,
 bot_id BIGINT NOT NULL,pts BIGINT NOT NULL DEFAULT 0,
 status VARCHAR(24) NOT NULL DEFAULT '',checked_at BIGINT NOT NULL DEFAULT 0,due_at BIGINT NOT NULL DEFAULT 0,earliest_at BIGINT NOT NULL DEFAULT 0,
 lease_id ` + id + ` NOT NULL DEFAULT '',lease_until BIGINT NOT NULL DEFAULT 0,
 KEY idx_forward_reconcile_tenant(tenant_id,community_id),KEY idx_forward_reconcile_due(bot_id,due_at),
 FOREIGN KEY(rule_id) REFERENCES forwarding_rules(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		},
		UpFunc: func(ctx context.Context, conn *sql.Conn) error {
			return database.EnsureColumn(ctx, conn, "forward_message_mappings", "source_pts", "BIGINT NOT NULL DEFAULT 0, ALGORITHM=INSTANT")
		},
	}
}
