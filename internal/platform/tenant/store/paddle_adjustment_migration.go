// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func paddleAdjustmentMigration() database.Migration {
	return database.Migration{
		Version: 63, Name: "paddle_payment_adjustments", Description: "记录 Paddle 退款和拒付的对账作业、累计金额与预付权益复核",
		UpStatements: []string{`CREATE TABLE IF NOT EXISTS billing_paddle_adjustments (
			order_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			transaction_id VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			refund_micros BIGINT NOT NULL DEFAULT 0,
			dispute_micros BIGINT NOT NULL DEFAULT 0,
			revision INT NOT NULL DEFAULT 0,
			term_state VARCHAR(24) NOT NULL DEFAULT '',
			reviewer VARCHAR(64) NOT NULL DEFAULT '',
			evidence VARCHAR(96) NOT NULL DEFAULT '',
			last_event VARCHAR(128) NOT NULL,
			observed_object VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			observed_at_us BIGINT NOT NULL,
			serial INT NOT NULL,
			state VARCHAR(16) NOT NULL,
			lease_id CHAR(32) NOT NULL DEFAULT '',
			next_at BIGINT NOT NULL,
			failures INT NOT NULL DEFAULT 0,
			UNIQUE KEY uq_paddle_adjustment_transaction(transaction_id),
			KEY idx_paddle_adjustment_work(state,next_at),
			KEY idx_paddle_adjustment_tenant(tenant_id),
			CONSTRAINT fk_paddle_adjustment_order FOREIGN KEY (order_id) REFERENCES payment_orders(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`},
	}
}
