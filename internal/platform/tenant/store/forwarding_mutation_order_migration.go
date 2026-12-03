// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func forwardingMutationOrderMigration() database.Migration {
	return database.Migration{
		Version:     76,
		Name:        "forwarding_mutation_order",
		Description: "为转发规则保存编辑与撤回的入队序号",
		UpFunc: func(ctx context.Context, conn *sql.Conn) error {
			const integer = "BIGINT NOT NULL DEFAULT 0, ALGORITHM=INSTANT"
			if err := database.EnsureColumn(ctx, conn, "forwarding_rules", "mutation_tail", integer); err != nil {
				return err
			}
			if err := database.EnsureColumn(ctx, conn, "forward_message_mappings", "mutation_seq", integer); err != nil {
				return err
			}
			exists, err := database.IndexExists(ctx, conn, "forward_message_mappings", "idx_forward_mutation_order")
			if err != nil || exists {
				return err
			}
			_, err = conn.ExecContext(ctx, `ALTER TABLE forward_message_mappings
				ADD INDEX idx_forward_mutation_order (tenant_id,rule_id,bot_id,mutation_seq,sync_status),
				ALGORITHM=INPLACE, LOCK=NONE`)
			return err
		},
	}
}
