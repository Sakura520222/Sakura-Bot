// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const systemAuditTenantColumn = "CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '" + tenant.DefaultTenantID + "'"

// SystemAuditCompatDDL also supports the legacy reader and domain transactions
// on hosts initialized only through platform migrations. Keep this V80 DDL fixed.
const SystemAuditCompatDDL = `CREATE TABLE IF NOT EXISTS system_audit_logs (
	id BIGINT AUTO_INCREMENT PRIMARY KEY,
	tenant_id ` + systemAuditTenantColumn + `,
	action VARCHAR(100) NOT NULL,
	actor VARCHAR(100) NOT NULL,
	target VARCHAR(500),
	params_summary TEXT,
	success BOOLEAN DEFAULT TRUE,
	message TEXT,
	duration_ms INT DEFAULT 0,
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	INDEX idx_system_audit_created (created_at DESC),
	INDEX idx_system_audit_action (action),
	INDEX idx_system_audit_actor (actor)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`

func operationAuditMigration() database.Migration {
	return database.Migration{
		Version:     80,
		Name:        "operation_audit",
		Description: "追加记录租户操作、平台运维和会话安全事件",
		UpStatements: []string{SystemAuditCompatDDL, `CREATE TABLE IF NOT EXISTS audit_events (
			id BIGINT AUTO_INCREMENT PRIMARY KEY,
			event_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL UNIQUE,
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
			scope VARCHAR(16) NOT NULL,
			actor_id VARCHAR(100) NOT NULL,
			action VARCHAR(100) NOT NULL,
			target_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
			success BOOLEAN NOT NULL,
			created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
			CONSTRAINT chk_audit_events_scope CHECK (
				(scope='tenant' AND tenant_id IS NOT NULL) OR (scope='platform' AND tenant_id IS NULL)
			),
			INDEX idx_audit_events_tenant (tenant_id, event_id),
			INDEX idx_audit_events_platform (scope, event_id)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`},
		UpFunc: func(ctx context.Context, conn *sql.Conn) error {
			return database.EnsureColumn(ctx, conn, "system_audit_logs", "tenant_id", systemAuditTenantColumn)
		},
	}
}
