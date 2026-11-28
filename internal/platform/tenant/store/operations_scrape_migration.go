// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func operationsScrapeMigration() database.Migration {
	return database.Migration{
		Version: 60, Name: "operations_scrape_indexes", Description: "后台积压与近 24 小时结算采样索引",
		UpFunc: func(ctx context.Context, conn *sql.Conn) error {
			for _, index := range []struct{ table, name, add string }{
				{"telegram_webhook_inbox", "idx_inbox_ops_backlog", `ALTER TABLE telegram_webhook_inbox
					ADD INDEX idx_inbox_ops_backlog(status,account_id), ALGORITHM=INPLACE, LOCK=NONE`},
				{"ai_usage_records", "idx_ai_usage_ops_window", `ALTER TABLE ai_usage_records
					ADD INDEX idx_ai_usage_ops_window(settlement_status,created_at), ALGORITHM=INPLACE, LOCK=NONE`},
			} {
				exists, err := database.IndexExists(ctx, conn, index.table, index.name)
				if err != nil {
					return err
				}
				if !exists {
					if _, err := conn.ExecContext(ctx, index.add); err != nil {
						return err
					}
				}
			}
			return nil
		},
	}
}
