// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func edgeForwardingMigration() database.Migration {
	return database.Migration{
		Version: 54, Name: "edge_forwarding", Description: "边缘采集的来源绑定和设备工作租约",
		UpFunc: func(ctx context.Context, conn *sql.Conn) error {
			exists, err := database.ColumnExists(ctx, conn, "forwarding_rules", "source_edge")
			if err != nil {
				return err
			}
			if !exists {
				if _, err = conn.ExecContext(ctx, `ALTER TABLE forwarding_rules
 ADD source_edge CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
 ADD KEY idx_distribution_edge(tenant_id,source_edge,enabled), ALGORITHM=INPLACE, LOCK=NONE`); err != nil {
					return err
				}
			}
			if err = database.EnsureColumn(ctx, conn, "edge_relay_devices", "forward_kind", "VARCHAR(16) NOT NULL DEFAULT '', ALGORITHM=INSTANT"); err != nil {
				return err
			}
			return database.EnsureColumn(ctx, conn, "edge_relay_devices", "forward_plan", "MEDIUMBLOB NULL, ALGORITHM=INSTANT")
		},
	}
}
