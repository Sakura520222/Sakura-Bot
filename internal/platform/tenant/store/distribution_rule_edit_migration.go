// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func distributionRuleEditMigration() database.Migration {
	return database.Migration{
		Version: 69, Name: "forwarding_rule_revisions", Description: "保留旧路由的投递记录",
		UpFunc: func(ctx context.Context, conn *sql.Conn) error {
			if err := database.EnsureColumn(ctx, conn, "forwarding_rules", "replaced_by",
				"CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '', ALGORITHM=INSTANT"); err != nil {
				return err
			}
			done, err := database.IndexExists(ctx, conn, "forwarding_rules", "uq_distribution_current_route")
			if err != nil || done {
				return err
			}
			_, err = conn.ExecContext(ctx, "ALTER TABLE forwarding_rules "+
				"DROP INDEX uq_distribution_route, DROP INDEX uq_distribution_external, "+
				"ADD UNIQUE KEY uq_distribution_current_route(tenant_id,community_id,source_asset,target_asset,replaced_by), "+
				"ADD UNIQUE KEY uq_distribution_current_external(tenant_id,community_id,external_source,target_asset,replaced_by), "+
				"ADD KEY idx_distribution_replaced_by(tenant_id,community_id,replaced_by), ALGORITHM=INPLACE, LOCK=NONE")
			return err
		},
	}
}
