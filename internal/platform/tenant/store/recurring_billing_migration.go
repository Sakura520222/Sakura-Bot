package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func recurringBillingMigration() database.Migration {
	return database.Migration{Version: 26, Name: "consented_recurring_billing", Description: "有上限的钱包自动充值授权、预付套餐钱包续期与支付调整对账", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS billing_autopay_consents (
			id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			actor_id VARCHAR(64) NOT NULL,terms_version VARCHAR(32) NOT NULL,threshold_cents BIGINT NOT NULL,amount_cents BIGINT NOT NULL,
			monthly_cap_cents BIGINT NOT NULL,state VARCHAR(24) NOT NULL,active_marker TINYINT NULL,customer_id VARCHAR(128) NOT NULL DEFAULT '',
			checkout_id VARCHAR(128) NULL,method_id VARCHAR(128) NOT NULL DEFAULT '',setup_id VARCHAR(128) NOT NULL DEFAULT '',
			failures INT NOT NULL DEFAULT 0,next_at BIGINT NOT NULL,created_at BIGINT NOT NULL,accepted_at BIGINT NOT NULL DEFAULT 0,
			UNIQUE KEY uq_auto_consent(tenant_id,active_marker),UNIQUE KEY uq_auto_setup(checkout_id),KEY idx_auto_due(state,next_at),
			CONSTRAINT fk_auto_consent_tenant FOREIGN KEY(tenant_id) REFERENCES tenants(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS billing_auto_charges (
			order_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			consent_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,charge_day DATE NOT NULL,amount_cents BIGINT NOT NULL,
			intent_id VARCHAR(128) NULL,state VARCHAR(24) NOT NULL,lease_id CHAR(32) NOT NULL DEFAULT '',next_at BIGINT NOT NULL,
			created_at BIGINT NOT NULL,updated_at BIGINT NOT NULL,UNIQUE KEY uq_auto_day(tenant_id,charge_day),
			UNIQUE KEY uq_auto_pi(intent_id),KEY idx_auto_charge_due(state,next_at),CONSTRAINT fk_auto_charge_order FOREIGN KEY(order_id) REFERENCES payment_orders(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS billing_wallet_renewals (
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,actor_id VARCHAR(64) NOT NULL,version INT NOT NULL,
			state VARCHAR(24) NOT NULL,plan_code VARCHAR(32) NOT NULL,months INT NOT NULL,cap_cents BIGINT NOT NULL,
			remaining INT NOT NULL,term_end BIGINT NOT NULL,next_at BIGINT NOT NULL,updated_at BIGINT NOT NULL,
			KEY idx_wallet_renew_due(state,next_at),CONSTRAINT fk_wallet_renew_tenant FOREIGN KEY(tenant_id) REFERENCES tenants(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS billing_renewal_versions (
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,version INT NOT NULL,actor_id VARCHAR(64) NOT NULL,
			enabled BOOLEAN NOT NULL,plan_code VARCHAR(32) NOT NULL,months INT NOT NULL,cap_cents BIGINT NOT NULL,cycles INT NOT NULL,
			accepted_at BIGINT NOT NULL,PRIMARY KEY(tenant_id,version),CONSTRAINT fk_wallet_auth_tenant FOREIGN KEY(tenant_id) REFERENCES tenants(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS billing_stripe_links (
			order_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			intent_id VARCHAR(128) NOT NULL,loss_micros BIGINT NOT NULL DEFAULT 0,wallet_debit BIGINT NOT NULL DEFAULT 0,
			revision INT NOT NULL DEFAULT 0,term_state VARCHAR(24) NOT NULL DEFAULT '',reviewer VARCHAR(64) NOT NULL DEFAULT '',
			evidence VARCHAR(96) NOT NULL DEFAULT '',UNIQUE KEY uq_payment_intent(intent_id),
			CONSTRAINT fk_stripe_link_order FOREIGN KEY(order_id) REFERENCES payment_orders(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS billing_stripe_adjustments (
			object_id VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,kind VARCHAR(12) NOT NULL,
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,order_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
			provider_status VARCHAR(32) NOT NULL DEFAULT '',principal_micros BIGINT NOT NULL DEFAULT 0,
			reviewer VARCHAR(64) NOT NULL DEFAULT '',evidence VARCHAR(96) NOT NULL DEFAULT '',
			serial INT NOT NULL,completed INT NOT NULL DEFAULT 0,last_event VARCHAR(128) NOT NULL,
			lease_id CHAR(32) NOT NULL DEFAULT '',next_at BIGINT NOT NULL,failures INT NOT NULL DEFAULT 0,
			state VARCHAR(16) NOT NULL,created_at BIGINT NOT NULL,updated_at BIGINT NOT NULL,
			KEY idx_stripe_adjust_work(state,next_at),KEY idx_stripe_adjust_order(tenant_id,order_id),
			CONSTRAINT fk_stripe_adjust_order FOREIGN KEY(order_id) REFERENCES payment_orders(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS billing_payment_movements (
			id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			order_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,revision INT NOT NULL,object_id VARCHAR(128) NOT NULL,
			kind VARCHAR(32) NOT NULL,amount_micros BIGINT NOT NULL,wallet_change BIGINT NOT NULL,created_at BIGINT NOT NULL,
			reviewer VARCHAR(64) NOT NULL DEFAULT '',evidence VARCHAR(96) NOT NULL DEFAULT '',
			UNIQUE KEY uq_payment_movement(order_id,revision),KEY idx_move_tenant(tenant_id,created_at),
			CONSTRAINT fk_payment_move_order FOREIGN KEY(order_id) REFERENCES payment_orders(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS billing_notices (
			id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			kind VARCHAR(40) NOT NULL,reference_id VARCHAR(128) NOT NULL,amount_micros BIGINT NOT NULL DEFAULT 0,
			dedupe_key VARCHAR(160) NOT NULL,created_at BIGINT NOT NULL,read_at BIGINT NOT NULL DEFAULT 0,UNIQUE KEY uq_billing_notice(tenant_id,dedupe_key),
			KEY idx_billing_notices(tenant_id,created_at),CONSTRAINT fk_billing_notice_tenant FOREIGN KEY(tenant_id) REFERENCES tenants(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
	}}
}
