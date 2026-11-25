// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func teamMigration() database.Migration {
	return database.Migration{Version: 12, Name: "team_invitations_and_community_members", Description: "定向团队邀请、成员社区授权与团队操作记录",
		UpStatements: []string{
			`CREATE TABLE IF NOT EXISTS team_invitations (
				id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
				tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				target_user_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				inviter_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				role VARCHAR(32) NOT NULL, community_ids JSON NOT NULL,
				status VARCHAR(20) NOT NULL, expires_at DATETIME(6) NOT NULL, created_at DATETIME(6) NOT NULL,
				INDEX idx_team_invites_recipient(target_user_id,status,expires_at),
				INDEX idx_team_invites_tenant(tenant_id,status,expires_at),
				FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE CASCADE,
				FOREIGN KEY (target_user_id) REFERENCES platform_users(id) ON DELETE CASCADE
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
			`CREATE TABLE IF NOT EXISTS team_community_grants (
				tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				user_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				role VARCHAR(32) NOT NULL, PRIMARY KEY (tenant_id,user_id,community_id),
				FOREIGN KEY (tenant_id,user_id) REFERENCES tenant_members(tenant_id,user_id) ON DELETE CASCADE,
				FOREIGN KEY (community_id) REFERENCES communities(id) ON DELETE CASCADE
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
			`CREATE TABLE IF NOT EXISTS team_audit_events (
				id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
				tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				actor_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				action VARCHAR(48) NOT NULL, target_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				created_at DATETIME(6) NOT NULL, INDEX idx_team_audit_tenant (tenant_id,id),
				FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE CASCADE
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
	}
}
