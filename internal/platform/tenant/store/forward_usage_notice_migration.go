// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func forwardUsageNoticeMigration() database.Migration {
	return database.Migration{
		Version:     58,
		Name:        "forward_usage_notices",
		Description: "在账单提醒中保存智能转发规则的 UTC 日用量快照",
		UpFunc: func(ctx context.Context, conn *sql.Conn) error {
			return database.EnsureColumn(ctx, conn, "billing_notices", "forward_usage_json", "JSON NULL, ALGORITHM=INSTANT")
		},
	}
}
