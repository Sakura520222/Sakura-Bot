// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func forwardingTargetReconciliationMigration() database.Migration {
	return database.Migration{
		Version: 49, Name: "forwarding_target_reconciliation", Description: "独立的目标频道核对游标与投递确认时间",
		UpFunc: func(ctx context.Context, conn *sql.Conn) error {
			hasSide, err := database.ColumnExists(ctx, conn, "forward_reconciliation", "side")
			if err != nil {
				return err
			}
			if !hasSide {
				// Adding the side and changing the key in one atomic DDL keeps
				// every existing source cursor, including active leases.
				if _, err = conn.ExecContext(ctx, "ALTER TABLE forward_reconciliation ADD COLUMN side VARCHAR(6) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'source', DROP PRIMARY KEY, ADD PRIMARY KEY (rule_id,side)"); err != nil {
					return err
				}
			}
			return database.EnsureColumn(ctx, conn, "forward_message_mappings", "target_applied_at", "BIGINT NOT NULL DEFAULT 0, ALGORITHM=INSTANT")
		},
	}
}
