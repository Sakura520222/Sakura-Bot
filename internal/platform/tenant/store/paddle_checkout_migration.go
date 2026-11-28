// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func paddleCheckoutMigration() database.Migration {
	return database.Migration{
		Version: 62, Name: "paddle_checkout_claims", Description: "持久化 Paddle 套餐结账请求和上游交易关联",
		UpStatements: []string{`CREATE TABLE IF NOT EXISTS billing_paddle_checkouts (
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			request_key CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			claim CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			amount_micros BIGINT NOT NULL,
			plan_code VARCHAR(32) NOT NULL,
			months INT NOT NULL,
			monthly_grant_micros BIGINT NOT NULL,
			grace_days INT NOT NULL,
			order_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			transaction_id VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			checkout_url VARCHAR(1024) NOT NULL,
			created_at DATETIME(6) NOT NULL,
			PRIMARY KEY (tenant_id,request_key),
			UNIQUE KEY uq_billing_paddle_checkout_claim (claim),
			CONSTRAINT fk_paddle_checkout_tenant FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`},
	}
}
