// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func channelIndexMembershipMigration() database.Migration {
	return database.Migration{Version: 85, Name: "channel_index_main_membership", Description: "主 Bot 频道权限变更的消息顺序水位", UpFunc: func(ctx context.Context, conn *sql.Conn) error {
		if err := database.EnsureColumn(ctx, conn, "channel_index_enrollments", "membership_event_at", "BIGINT NOT NULL DEFAULT 0, ALGORITHM=INSTANT"); err != nil {
			return err
		}
		return database.EnsureColumn(ctx, conn, "channel_index_enrollments", "membership_update_id", "BIGINT NOT NULL DEFAULT 0, ALGORITHM=INSTANT")
	}}
}
