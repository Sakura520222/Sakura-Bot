// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func runtimeHistoryMigration() database.Migration {
	return database.Migration{Version: 28, Name: "versioned_runtime_config_history", Description: "运行配置的加密版本历史与共享认证限流", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS public_rate_windows (
		group_key VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,subject_hash BINARY(16) NOT NULL,
		calls INT NOT NULL,expires_at BIGINT NOT NULL,PRIMARY KEY(group_key,subject_hash),KEY idx_public_rate_expiry(expires_at)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS runtime_config_history (
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,namespace VARCHAR(64) NOT NULL,version BIGINT NOT NULL,
 payload JSON NOT NULL, changed_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
 PRIMARY KEY(tenant_id,namespace,version),FOREIGN KEY(tenant_id) REFERENCES tenants(id) ON DELETE CASCADE
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
	}}
}
