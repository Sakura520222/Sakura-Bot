// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func starsHistoryMigration() database.Migration {
	return database.Migration{
		Version: 65, Name: "telegram_stars_history_reconciliation", Description: "持久化 Stars 账单分页进度、未关联退款和支付复核",
		UpStatements: []string{
			`CREATE TABLE IF NOT EXISTS billing_stars_history_cursors (
				bot_id BIGINT PRIMARY KEY,
				completed_head CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',
				scan_head CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',
				overlap_key CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',
				next_offset INT NOT NULL DEFAULT 0,
				next_at BIGINT NOT NULL DEFAULT 0,
				lease_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',
				retry_requested BOOLEAN NOT NULL DEFAULT FALSE
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
			`CREATE TABLE IF NOT EXISTS billing_stars_history_refunds (
				tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				bot_id BIGINT NOT NULL,
				receipt_key CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				PRIMARY KEY (tenant_id,bot_id,receipt_key),
				CONSTRAINT fk_stars_history_refund_tenant FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE CASCADE
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
			`CREATE TABLE IF NOT EXISTS billing_stars_history_reviews (
				order_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				direction VARCHAR(8) NOT NULL,
				updated_at BIGINT NOT NULL,
				PRIMARY KEY (order_id,direction),
				KEY idx_stars_history_review_tenant(tenant_id),
				CONSTRAINT fk_stars_history_review_order FOREIGN KEY (order_id) REFERENCES payment_orders(id) ON DELETE CASCADE
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		},
	}
}
