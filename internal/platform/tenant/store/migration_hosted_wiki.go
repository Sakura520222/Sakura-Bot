// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func hostedWikiRuntimeMigration() database.Migration {
	return database.Migration{Version: 42, Name: "original_wiki_web_tasks", Description: "原 Wiki Web 副本与后台 RPC 工单", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS original_wiki_web_tasks(
 id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 kind VARCHAR(24) NOT NULL,channel_id VARCHAR(32) NOT NULL,subject_id VARCHAR(64) NOT NULL DEFAULT '',actor_id VARCHAR(128) NOT NULL DEFAULT '',recipient BIGINT NOT NULL DEFAULT 0,
 active_key VARCHAR(160) CHARACTER SET ascii COLLATE ascii_bin NULL,state VARCHAR(16) NOT NULL DEFAULT 'queued',lease_id CHAR(32) NOT NULL DEFAULT '',due_at BIGINT NOT NULL DEFAULT 0,paused_job CHAR(32) NOT NULL DEFAULT '',
 result_json JSON NULL,created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
 UNIQUE KEY uq_original_wiki_active(tenant_id,active_key),KEY idx_original_wiki_work(tenant_id,state,due_at),KEY idx_original_wiki_channel(tenant_id,channel_id,kind,id),
 FOREIGN KEY(tenant_id) REFERENCES tenants(id) ON DELETE CASCADE) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS original_wiki_channel_avatars(
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,channel_id VARCHAR(32) NOT NULL,photo_id BIGINT NOT NULL,mime VARCHAR(48) NOT NULL,
 object_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',compat_image MEDIUMBLOB NULL,checked_at BIGINT NOT NULL,
 PRIMARY KEY(tenant_id,channel_id),FOREIGN KEY(tenant_id) REFERENCES tenants(id) ON DELETE CASCADE) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
	}}
}
