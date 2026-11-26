// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func externalDistributionMigration() database.Migration {
	return database.Migration{
		Version: 51, Name: "external_distribution", Description: "公开上游来源与租户授权采集账号",
		UpFunc: func(ctx context.Context, conn *sql.Conn) error {
			ok, err := database.ColumnExists(ctx, conn, "forwarding_rules", "external_source")
			if err != nil {
				return err
			}
			if !ok {
				_, err = conn.ExecContext(ctx, `ALTER TABLE forwarding_rules
 MODIFY source_asset CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
 ADD external_source CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
 ADD source_userbot CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
 ADD UNIQUE KEY uq_distribution_external(tenant_id,community_id,external_source,target_asset),
 ADD KEY idx_distribution_userbot(tenant_id,source_userbot,enabled),
 ADD CONSTRAINT fk_distribution_external FOREIGN KEY(external_source) REFERENCES external_source_chats(id) ON DELETE CASCADE`)
				if err != nil {
					return err
				}
			}
			_, err = conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS userbot_external_peer_cache (
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 account_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 source_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 generation BIGINT NOT NULL, peer_box JSON NOT NULL,
 PRIMARY KEY(tenant_id,account_id,source_id),
 FOREIGN KEY(account_id) REFERENCES tenant_userbots(id) ON DELETE CASCADE,
 FOREIGN KEY(source_id) REFERENCES external_source_chats(id) ON DELETE CASCADE
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`)
			return err
		},
	}
}
