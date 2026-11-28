// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func runtimeObservabilityMigration() database.Migration {
	return database.Migration{
		Version: 61, Name: "runtime_observability", Description: "工作进程指标累计与 UserBot 连接状态",
		UpStatements: []string{`CREATE TABLE IF NOT EXISTS operations_runtime_totals (
			metric_key VARCHAR(96) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
			total BIGINT UNSIGNED NOT NULL DEFAULT 0
		) ENGINE=InnoDB`},
		UpFunc: func(ctx context.Context, conn *sql.Conn) error {
			for _, column := range []struct{ name, ddl string }{
				{"online_fence", `ALTER TABLE tenant_userbots ADD COLUMN online_fence CHAR(32)
					CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '', ALGORITHM=INSTANT`},
				{"online_until", `ALTER TABLE tenant_userbots ADD COLUMN online_until BIGINT NOT NULL DEFAULT 0, ALGORITHM=INSTANT`},
			} {
				exists, err := database.ColumnExists(ctx, conn, "tenant_userbots", column.name)
				if err != nil {
					return err
				}
				if !exists {
					if _, err := conn.ExecContext(ctx, column.ddl); err != nil {
						return err
					}
				}
			}
			return nil
		},
	}
}
