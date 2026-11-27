// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func forwardSourceHashMigration() database.Migration {
	return database.Migration{
		Version: 56,
		Name:    "forward_source_hash",
		UpFunc: func(ctx context.Context, conn *sql.Conn) error {
			return database.EnsureColumn(ctx, conn, "forward_message_mappings", "source_hash",
				"CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '', ALGORITHM=INSTANT")
		},
	}
}
