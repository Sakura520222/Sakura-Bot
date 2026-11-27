// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func forwardRuleFiltersMigration() database.Migration {
	return database.Migration{
		Version: 55, Name: "forward_rule_filters", Description: "转发规则的内容与媒体筛选条件",
		UpFunc: func(ctx context.Context, conn *sql.Conn) error {
			return database.EnsureColumn(ctx, conn, "forwarding_rules", "filters_json", "TEXT NULL, ALGORITHM=INSTANT")
		},
	}
}
