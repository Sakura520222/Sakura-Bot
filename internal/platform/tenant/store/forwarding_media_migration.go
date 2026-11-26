// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func forwardingMediaMigration() database.Migration {
	return database.Migration{
		Version: 52, Name: "forwarding_media", Description: "公开来源附件采集队列与私有对象引用",
		UpFunc: func(ctx context.Context, conn *sql.Conn) error {
			const table = "forward_message_mappings"
			if err := database.EnsureColumn(ctx, conn, table, "media_pending", "BOOLEAN NOT NULL DEFAULT FALSE, ALGORITHM=INSTANT"); err != nil {
				return err
			}
			if err := database.EnsureColumn(ctx, conn, table, "media_asset", "CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '', ALGORITHM=INSTANT"); err != nil {
				return err
			}
			var indexed int
			if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name=? AND index_name='idx_distribution_media'", table).Scan(&indexed); err != nil {
				return err
			}
			if indexed == 0 {
				if _, err := conn.ExecContext(ctx, "ALTER TABLE forward_message_mappings ADD KEY idx_distribution_media(tenant_id,rule_id,media_pending,due_at), ADD KEY idx_distribution_media_ref(tenant_id,community_id,media_asset), ALGORITHM=INPLACE, LOCK=NONE"); err != nil {
					return err
				}
			}
			_, err := conn.ExecContext(ctx, `UPDATE forward_message_mappings m JOIN forwarding_rules r
 ON r.tenant_id=m.tenant_id AND r.community_id=m.community_id AND r.id=m.rule_id
 SET m.media_pending=TRUE,m.sync_status='pending',m.reason_code='external_media_waiting',m.due_at=0,m.attempts=0,
 m.desired_json=JSON_REMOVE(m.desired_json,'$.media.file_id')
 WHERE r.external_source IS NOT NULL AND m.source_deleted=FALSE AND m.sync_status='blocked'
   AND m.reason_code='external_media_unavailable' AND JSON_VALID(m.desired_json)`)
			return err
		},
	}
}
