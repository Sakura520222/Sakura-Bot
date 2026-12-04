// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func workflowKeyAuthorizationMigration() database.Migration {
	return database.Migration{
		Version: 82, Name: "workflow_key_authorization", Description: "记录外部工作流使用的密钥版本并唤醒升级前的待审批任务",
		UpFunc: func(ctx context.Context, conn *sql.Conn) error {
			if err := database.EnsureColumn(ctx, conn, "event_outbox", "api_key_id", "CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL, ALGORITHM=INSTANT"); err != nil {
				return err
			}
			if err := database.EnsureColumn(ctx, conn, "event_outbox", "api_key_fingerprint", "CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL, ALGORITHM=INSTANT"); err != nil {
				return err
			}
			// V81 parked approval heads without a wake time. The old
			// idempotency digest cannot recover which credential started them.
			_, err := conn.ExecContext(ctx, `UPDATE event_partition_locks p
				JOIN event_outbox e ON e.tenant_id=p.tenant_id AND e.community_id=p.community_id AND e.asset_id=p.asset_id AND e.seq=p.head_seq
				JOIN workflow_runs r ON r.tenant_id=e.tenant_id AND r.community_id=e.community_id AND r.id=e.public_id
				SET p.due_at=1
				WHERE p.due_at=0 AND r.state='approval' AND e.kind='external' AND e.api_key_id IS NULL`)
			return err
		},
	}
}
