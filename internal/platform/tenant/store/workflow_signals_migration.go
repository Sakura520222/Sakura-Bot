package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func workflowSignalsMigration() database.Migration {
	return database.Migration{Version: 39, Name: "workflow_business_signals", Description: "群成员加入、Guard 举报与可信分类事实", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS workflow_signals(
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 asset_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 kind VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 source_key CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 sample VARCHAR(128) NOT NULL, created_at BIGINT NOT NULL,space_id CHAR(32) NOT NULL DEFAULT '',source_message BIGINT NOT NULL DEFAULT 0,source_revision BIGINT NOT NULL DEFAULT 0,grant_version BIGINT NOT NULL DEFAULT 0,source_epoch BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(tenant_id,community_id,asset_id,kind,source_key),
 FOREIGN KEY(asset_id) REFERENCES managed_chats(id) ON DELETE CASCADE
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS managed_guard_reports(
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 asset_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,command_id BIGINT NOT NULL, target_id BIGINT NOT NULL,
 reporter_id BIGINT NOT NULL,created_at BIGINT NOT NULL,PRIMARY KEY(tenant_id,community_id,asset_id,command_id),
 FOREIGN KEY(asset_id) REFERENCES managed_chats(id) ON DELETE CASCADE
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS workflow_join_receipts(
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 asset_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,bucket BINARY(32) NOT NULL,stream VARCHAR(24) CHARACTER SET ascii NOT NULL,
 delivery BIGINT NOT NULL,ordinal BIGINT NOT NULL,PRIMARY KEY(tenant_id,community_id,asset_id,bucket,stream,delivery),
 UNIQUE KEY uq_join_ordinal(tenant_id,asset_id,bucket,stream,ordinal),FOREIGN KEY(asset_id) REFERENCES managed_chats(id) ON DELETE CASCADE
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
	}}
}
