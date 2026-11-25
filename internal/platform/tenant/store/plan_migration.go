// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func prepaidPlanMigration() database.Migration {
	return database.Migration{Version: 16, Name: "prepaid_subscription_terms", Description: "预付订阅报价、服务期与逐月赠金进度",
		UpStatements: []string{`CREATE TABLE IF NOT EXISTS billing_plan_purchases (
			order_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			plan_code VARCHAR(32) NOT NULL,
			operator_id VARCHAR(64) NOT NULL DEFAULT '',
			months SMALLINT NOT NULL,
			monthly_grant_micros BIGINT NOT NULL,
			grace_days INT NOT NULL,
			starts_at BIGINT NOT NULL DEFAULT 0,
			ends_at BIGINT NOT NULL DEFAULT 0,
			next_grant_at BIGINT NOT NULL DEFAULT 0,
			grants_posted SMALLINT NOT NULL DEFAULT 0,
			KEY idx_plan_purchases_tenant (tenant_id,ends_at),
			KEY idx_plan_purchases_due (next_grant_at,order_id),
			CONSTRAINT fk_plan_purchase_order FOREIGN KEY(order_id) REFERENCES payment_orders(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`}}
}
