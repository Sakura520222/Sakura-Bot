// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func detachTakeoverNoticesMigration() database.Migration {
	return database.Migration{
		Version:     72,
		Name:        "detach_managed_chat_takeover_notices",
		Description: "将原租户接管通知与另一租户的申请生命周期解耦",
		UpFunc:      detachTakeoverNotices,
	}
}

func detachTakeoverNotices(ctx context.Context, conn *sql.Conn) error {
	const table = "managed_chat_takeover_notices"
	// Nullable columns keep inserts from V71 binaries valid during an app rollback.
	for _, col := range []struct{ name, def string }{
		{"telegram_chat_id", "BIGINT NULL"},
		{"title", "VARCHAR(255) NULL"},
		{"created_at_ms", "BIGINT NULL"},
	} {
		if err := database.EnsureColumn(ctx, conn, table, col.name, col.def+", ALGORITHM=INSTANT"); err != nil {
			return err
		}
	}
	//nolint:tenantsql // Copy only the verified chat display fields from the request already linked to each source-owned notice.
	const backfill = `UPDATE managed_chat_takeover_notices n
		JOIN managed_chat_takeover_requests r ON r.id=n.request_id
		SET n.telegram_chat_id=COALESCE(n.telegram_chat_id,r.telegram_chat_id),
		    n.title=COALESCE(n.title,r.title),n.created_at_ms=COALESCE(n.created_at_ms,r.created_at_ms)
		WHERE n.telegram_chat_id IS NULL OR n.title IS NULL OR n.created_at_ms IS NULL`
	if _, err := conn.ExecContext(ctx, backfill); err != nil {
		return err
	}
	var hasCrossTenantFK bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM information_schema.REFERENTIAL_CONSTRAINTS
		WHERE CONSTRAINT_SCHEMA=DATABASE() AND TABLE_NAME=? AND CONSTRAINT_NAME='fk_chat_takeover_notice_request')`,
		table).Scan(&hasCrossTenantFK); err != nil {
		return err
	}
	if hasCrossTenantFK {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE managed_chat_takeover_notices
			DROP FOREIGN KEY fk_chat_takeover_notice_request, ALGORITHM=INPLACE, LOCK=NONE`); err != nil {
			return err
		}
	}
	// Catch any V71 inserts committed while the first copy was running.
	_, err := conn.ExecContext(ctx, backfill)
	return err
}
