// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func forwardingHistoryReconciliationMigration() database.Migration {
	return database.Migration{
		Version: 50, Name: "forwarding_history_reconciliation", Description: "过期转发增量的频道快照锚点和分批回填游标",
		UpFunc: func(ctx context.Context, conn *sql.Conn) error {
			for _, field := range []string{"backfill_pts", "backfill_top_id", "backfill_before_id", "backfill_through_id"} {
				if err := database.EnsureColumn(ctx, conn, "forward_reconciliation", field, "BIGINT NOT NULL DEFAULT 0, ALGORITHM=INSTANT"); err != nil {
					return err
				}
			}
			return database.EnsureColumn(ctx, conn, "forward_reconciliation", "backfill_mappings", "BOOLEAN NOT NULL DEFAULT FALSE, ALGORITHM=INSTANT")
		},
	}
}
