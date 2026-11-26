// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func channelBackfillMigration() database.Migration {
	return database.Migration{Version: 33, Name: "legacy_channel_identity_backfill", Description: "记录原租户频道标识分批回填进度", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS channel_backfill_cursors (
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 source_table VARCHAR(32) NOT NULL, last_key VARCHAR(255) NOT NULL DEFAULT '',
 PRIMARY KEY(tenant_id,source_table), FOREIGN KEY(tenant_id) REFERENCES tenants(id)
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS channel_backfill_writes (
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 source_table VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 row_hash BINARY(32) NOT NULL, ref_hash BINARY(32) NOT NULL,
 written_chat BIGINT NULL, written_asset CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
 written_community CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
 PRIMARY KEY(tenant_id,source_table,row_hash), FOREIGN KEY(tenant_id) REFERENCES tenants(id)
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		channelMappingPublicIDsDDL,
	}}
}
