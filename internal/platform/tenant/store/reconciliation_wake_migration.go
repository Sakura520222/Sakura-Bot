// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func reconciliationWakeMigration() database.Migration {
	return database.Migration{
		Version: 53, Name: "forwarding_reconciliation_wake", Description: "外部频道推送与增量核对的并发唤醒记录",
		UpFunc: func(ctx context.Context, conn *sql.Conn) error {
			return database.EnsureColumn(ctx, conn, "forward_reconciliation", "wake_revision", "BIGINT NOT NULL DEFAULT 0, ALGORITHM=INSTANT")
		},
	}
}
