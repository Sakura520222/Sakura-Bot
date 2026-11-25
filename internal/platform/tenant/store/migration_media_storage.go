// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func mediaStorageMigration() database.Migration {
	return database.Migration{Version: 19, Name: "tenant_media_objects", Description: "社区私有媒体元数据、对象清理状态与可回切的 Wiki 图片引用", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS media_objects (
			id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, object_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL UNIQUE,
			module VARCHAR(32) NOT NULL, backend VARCHAR(40) NOT NULL, name VARCHAR(160) NOT NULL, content_type VARCHAR(80) NOT NULL,
			size_bytes BIGINT NOT NULL,digest CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,status VARCHAR(16) NOT NULL,
			created_ms BIGINT NOT NULL, due_ms BIGINT NOT NULL, PRIMARY KEY(tenant_id,module,community_id,id), INDEX idx_media_scope(tenant_id,community_id,module,status,id),
			INDEX idx_media_lifecycle(backend,status,due_ms)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS wiki_media_refs (
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,module VARCHAR(32) NOT NULL,
			source_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,source_version VARCHAR(96) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			asset_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, PRIMARY KEY(tenant_id,module,source_id), UNIQUE KEY uq_wiki_media_asset(asset_id)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
	}}
}
