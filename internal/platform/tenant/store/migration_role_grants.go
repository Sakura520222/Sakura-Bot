// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func roleGrantsMigration() database.Migration {
	const id = "CHAR(32) CHARACTER SET ascii COLLATE ascii_bin"
	return database.Migration{Version: 37, Name: "tenant_business_role_grants", Description: "可组合的租户业务角色与限时授权", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS business_roles (
 id ` + id + ` PRIMARY KEY,tenant_id ` + id + ` NOT NULL,name VARCHAR(80) NOT NULL,permissions JSON NOT NULL,
 enabled BOOLEAN NOT NULL DEFAULT TRUE,version BIGINT NOT NULL DEFAULT 1,
 UNIQUE KEY uq_business_role_scope(tenant_id,id),KEY idx_business_roles_name(tenant_id,name),
 FOREIGN KEY(tenant_id) REFERENCES tenants(id) ON DELETE CASCADE) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS business_role_grants (
 id ` + id + ` PRIMARY KEY,tenant_id ` + id + ` NOT NULL,role_id ` + id + ` NOT NULL,user_id ` + id + ` NOT NULL,
 community_id ` + id + ` NOT NULL DEFAULT '',member_stamp DATETIME(6) NOT NULL,expires_at_ms BIGINT NOT NULL,
 enabled BOOLEAN NOT NULL DEFAULT TRUE,version BIGINT NOT NULL DEFAULT 1,
 UNIQUE KEY uq_business_grant_scope(tenant_id,role_id,user_id,community_id),KEY idx_business_grant_member(tenant_id,user_id,community_id),
 FOREIGN KEY(tenant_id,role_id) REFERENCES business_roles(tenant_id,id) ON DELETE CASCADE,
 FOREIGN KEY(tenant_id,user_id) REFERENCES tenant_members(tenant_id,user_id) ON DELETE CASCADE) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS business_role_audit (
 id ` + id + ` PRIMARY KEY,tenant_id ` + id + ` NOT NULL,actor_id ` + id + ` NOT NULL,action VARCHAR(32) NOT NULL,
 role_id ` + id + ` NOT NULL,grant_id ` + id + ` NOT NULL DEFAULT '',subject_id ` + id + ` NOT NULL DEFAULT '',
 community_id ` + id + ` NOT NULL DEFAULT '',details JSON NOT NULL,at_ms BIGINT NOT NULL,
 KEY idx_business_role_audit(tenant_id,id),FOREIGN KEY(tenant_id) REFERENCES tenants(id) ON DELETE CASCADE
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
	}}
}
