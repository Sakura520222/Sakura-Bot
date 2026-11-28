// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func starsCheckoutMigration() database.Migration {
	return database.Migration{
		Version: 64, Name: "telegram_stars_checkout", Description: "绑定 Stars 预付订单、发票、付款许可及退款回执",
		UpStatements: []string{`CREATE TABLE IF NOT EXISTS billing_stars_checkouts (
			order_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			bot_id BIGINT NOT NULL,
			invoice_payload VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			checkout_url VARCHAR(512) NOT NULL DEFAULT '',
			link_claim CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',
			link_until BIGINT NOT NULL DEFAULT 0,
			query_id VARCHAR(512) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL DEFAULT '',
			payer_id BIGINT NOT NULL DEFAULT 0,
			charge_id VARCHAR(512) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NULL,
			refunded_charge_id VARCHAR(512) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NULL,
			refund_micros BIGINT NOT NULL DEFAULT 0,
			revision INT NOT NULL DEFAULT 0,
			term_state VARCHAR(24) NOT NULL DEFAULT '',
			reviewer VARCHAR(64) NOT NULL DEFAULT '',
			evidence VARCHAR(96) NOT NULL DEFAULT '',
			UNIQUE KEY uq_stars_invoice(bot_id,invoice_payload),
			UNIQUE KEY uq_stars_charge(bot_id,charge_id),
			KEY idx_stars_checkout_tenant(tenant_id),
			CONSTRAINT fk_stars_checkout_order FOREIGN KEY (order_id) REFERENCES payment_orders(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`},
	}
}
