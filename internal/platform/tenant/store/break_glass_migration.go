// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func breakGlassMigration() database.Migration {
	return database.Migration{Version: 32, Name: "break_glass_support", Description: "租户批准的资源级排障授权与追加式审计", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS break_glass_operators (
 user_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
 active BOOLEAN NOT NULL, epoch CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, assigned_by CHAR(32) NOT NULL,
 updated_at BIGINT NOT NULL,chain_id CHAR(32) NOT NULL UNIQUE,audit_salt CHAR(64) NOT NULL,
 head_hash CHAR(64) NOT NULL DEFAULT '',event_count BIGINT NOT NULL DEFAULT 0,
 FOREIGN KEY(user_id) REFERENCES platform_users(id) ON DELETE CASCADE
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS break_glass_tickets (
 id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 asset_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,resource_kind VARCHAR(24) NOT NULL,message_id BIGINT NOT NULL DEFAULT 0,
 operator_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,operator_epoch VARCHAR(96) NOT NULL,reason VARCHAR(512) NOT NULL,
 created_at BIGINT NOT NULL,expires_at BIGINT NOT NULL,chain_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL UNIQUE,
 audit_salt CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,scope_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 KEY idx_bg_tenant(tenant_id,created_at),KEY idx_bg_operator(operator_id,created_at),FOREIGN KEY(tenant_id) REFERENCES tenants(id) ON DELETE CASCADE
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS break_glass_decisions (
 ticket_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 state VARCHAR(20) NOT NULL,approved_by CHAR(32) NOT NULL DEFAULT '',owner_epoch VARCHAR(40) NOT NULL DEFAULT '',
 resource_revision BIGINT NOT NULL DEFAULT 0,decided_at BIGINT NOT NULL DEFAULT 0,event_count BIGINT NOT NULL DEFAULT 0,
 head_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',
 FOREIGN KEY(ticket_id) REFERENCES break_glass_tickets(id) ON DELETE CASCADE, KEY idx_bg_decision(tenant_id,state)
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS break_glass_audit (
 chain_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, ordinal BIGINT NOT NULL,at_ms BIGINT NOT NULL,
 event_name VARCHAR(24) NOT NULL,result_code VARCHAR(32) NOT NULL,approved_revision BIGINT NOT NULL,
 actor_ref CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 scope_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,prev_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 event_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,PRIMARY KEY(chain_id,ordinal)
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TRIGGER IF NOT EXISTS bg_ticket_no_edit BEFORE UPDATE ON break_glass_tickets FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='Break-glass request scope is immutable'`,
		`CREATE TRIGGER IF NOT EXISTS bg_audit_no_update BEFORE UPDATE ON break_glass_audit FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='Break-glass audit is append-only'`,
		`CREATE TRIGGER IF NOT EXISTS bg_audit_no_delete BEFORE DELETE ON break_glass_audit FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='Break-glass audit is append-only'`,
	}}
}
