// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func activityReportMigration() database.Migration {
	return database.Migration{
		Version: 66, Name: "tenant_activity_report_indexes", Description: "租户社区的运营记录按日期聚合",
		UpFunc: func(ctx context.Context, conn *sql.Conn) error {
			for _, index := range []struct{ table, name, add string }{
				{"private_knowledge_sources", "idx_activity_archive", `ALTER TABLE private_knowledge_sources
					ADD INDEX idx_activity_archive(tenant_id,community_id,published_at,deleted), ALGORITHM=INPLACE, LOCK=NONE`},
				{"summaries", "idx_activity_summaries", `ALTER TABLE summaries
					ADD INDEX idx_activity_summaries(tenant_id,community_id,created_at), ALGORITHM=INPLACE, LOCK=NONE`},
				{"forward_message_mappings", "idx_activity_forward", `ALTER TABLE forward_message_mappings
					ADD INDEX idx_activity_forward(tenant_id,community_id,target_applied_at,target_message_id), ALGORITHM=INPLACE, LOCK=NONE`},
				{"managed_guard_audit", "idx_activity_guard", `ALTER TABLE managed_guard_audit
					ADD INDEX idx_activity_guard(tenant_id,community_id,event,occurred_at), ALGORITHM=INPLACE, LOCK=NONE`},
			} {
				tableExists, err := database.TableExists(ctx, conn, index.table)
				if err != nil {
					return err
				}
				if !tableExists {
					continue
				}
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
