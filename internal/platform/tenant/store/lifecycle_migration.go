// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func tenantLifecycleMigration() database.Migration {
	return database.Migration{Version: 23, Name: "tenant_lifecycle", Description: "租户导出、冷静期注销及匿名财务留存", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS tenant_erasure_jobs (
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
 receipt CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL UNIQUE,
 phase VARCHAR(24) NOT NULL,requested_at BIGINT NOT NULL,deadline BIGINT NOT NULL,due_at BIGINT NOT NULL,
 lease_id CHAR(32) NOT NULL DEFAULT '', reason_code VARCHAR(48) NOT NULL DEFAULT '',
 object_backend VARCHAR(64) NOT NULL,vector_backend VARCHAR(64) NOT NULL,
 KEY idx_erasure_due(due_at)
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS tenant_exports (
 id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,requested_by CHAR(32) NOT NULL,
 state VARCHAR(16) NOT NULL,created_at BIGINT NOT NULL,expires_at BIGINT NOT NULL,due_at BIGINT NOT NULL,
 generation CHAR(32) NOT NULL DEFAULT '',parts INT NOT NULL DEFAULT 0,byte_count BIGINT NOT NULL DEFAULT 0,
 backend VARCHAR(64) NOT NULL,ticket_hash CHAR(64) NOT NULL DEFAULT '',ticket_until BIGINT NOT NULL DEFAULT 0,
 reason_code VARCHAR(48) NOT NULL DEFAULT '',KEY idx_exports_owner(tenant_id,created_at),KEY idx_exports_due(state,due_at)
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS erased_financial_records (
 receipt CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, category VARCHAR(32) NOT NULL,
 record_ref CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, event_time VARCHAR(40) NOT NULL,
 event_type VARCHAR(40) NOT NULL,amount_micros BIGINT NOT NULL,balance_micros BIGINT NOT NULL,
 currency VARCHAR(8) NOT NULL,provider VARCHAR(32) NOT NULL,purge_after BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(receipt,category,record_ref),KEY idx_erased_finance_expiry(purge_after)
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS tenant_storage_locations (
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,kind VARCHAR(12) NOT NULL,backend VARCHAR(64) NOT NULL,
 swept BOOLEAN NOT NULL DEFAULT FALSE,PRIMARY KEY(tenant_id,kind,backend),
 CONSTRAINT fk_lifecycle_storage_owner FOREIGN KEY(tenant_id) REFERENCES tenants(id) ON DELETE CASCADE
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
	}}
}
