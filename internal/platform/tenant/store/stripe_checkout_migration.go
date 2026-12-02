// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func stripeCheckoutMigration() database.Migration {
	return database.Migration{
		Version:     73,
		Name:        "stripe_checkout_claims",
		Description: "持久化原生 Stripe 结账请求、报价和会话关联",
		UpStatements: []string{`CREATE TABLE IF NOT EXISTS billing_stripe_checkouts (
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			request_key CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			amount_micros BIGINT NOT NULL,
			plan_code VARCHAR(32) NOT NULL DEFAULT '',
			months INT NOT NULL DEFAULT 0,
			monthly_grant_micros BIGINT NOT NULL DEFAULT 0,
			grace_days INT NOT NULL DEFAULT 0,
			config_digest CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			first_attempt_ms BIGINT NOT NULL,
			lease_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',
			lease_until_ms BIGINT NOT NULL DEFAULT 0,
			order_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',
			session_id VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NULL,
			checkout_url TEXT NOT NULL,
			PRIMARY KEY (tenant_id,request_key),
			UNIQUE KEY uq_billing_stripe_checkout_request (request_key),
			UNIQUE KEY uq_billing_stripe_checkout_session (session_id),
			CONSTRAINT fk_stripe_checkout_tenant FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`},
	}
}
