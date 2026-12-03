// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func paymentRetirementMigration() database.Migration {
	return database.Migration{
		Version: 77, Name: "payment_retirement", Description: "记录注销前已完成渠道收尾的支付请求",
		UpFunc: func(ctx context.Context, conn *sql.Conn) error {
			const timestamp = "BIGINT NOT NULL DEFAULT 0, ALGORITHM=INSTANT"
			for _, table := range []string{"payment_orders", "billing_stripe_checkouts", "billing_paddle_checkouts"} {
				if err := database.EnsureColumn(ctx, conn, table, "retirement_closed_at", timestamp); err != nil {
					return err
				}
			}
			return database.EnsureColumn(ctx, conn, "payment_orders", "retirement_checked_at", timestamp)
		},
	}
}
