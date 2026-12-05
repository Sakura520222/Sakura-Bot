// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func edgeIndexHistoryPinsMigration() database.Migration {
	return database.Migration{
		Version: 87, Name: "edge_index_history_pins", Description: "记录 Edge 频道索引回填的主机器人及授权版本",
		UpFunc: func(ctx context.Context, conn *sql.Conn) error {
			for _, column := range []string{"index_main_bot_id", "index_revision", "index_generation"} {
				if err := database.EnsureColumn(ctx, conn, "edge_history_jobs", column, "BIGINT NULL, ALGORITHM=INSTANT"); err != nil {
					return err
				}
			}
			return nil
		},
	}
}
