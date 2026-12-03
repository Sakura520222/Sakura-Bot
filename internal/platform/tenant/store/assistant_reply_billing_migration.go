// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func assistantReplyBillingMigration() database.Migration {
	return database.Migration{
		Version:     79,
		Name:        "assistant_reply_billing",
		Description: "把托管助手回复与结算检查点关联",
		UpFunc: func(ctx context.Context, conn *sql.Conn) error {
			return database.EnsureColumn(ctx, conn, "assistant_replies", "billing_call_id", "CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL, ALGORITHM=INSTANT")
		},
	}
}
