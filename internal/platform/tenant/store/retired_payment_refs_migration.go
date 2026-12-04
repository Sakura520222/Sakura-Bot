// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func retiredPaymentRefsMigration() database.Migration {
	return database.Migration{
		Version:     81,
		Name:        "retired_payment_refs",
		Description: "保留支持验证晚到渠道回执的匿名付款引用",
		UpStatements: []string{`CREATE TABLE IF NOT EXISTS retired_payment_refs (
			provider VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			reference_hash BINARY(32) NOT NULL,
			receipt CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			order_ref CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			currency VARCHAR(8) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			amount_micros BIGINT NOT NULL,
			was_paid BOOLEAN NOT NULL,
			purge_after BIGINT NOT NULL DEFAULT 0,
			PRIMARY KEY (provider,reference_hash),
			INDEX idx_retired_payment_receipt (receipt),
			INDEX idx_retired_payment_expiry (purge_after)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`},
	}
}
