// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

// Assign public IDs as each page is viewed so upgrading does not rewrite the
// original tenant's entire table of historical references.
const channelMappingPublicIDsDDL = `CREATE TABLE IF NOT EXISTS channel_mapping_public_ids (
	mapping_id BIGINT NOT NULL PRIMARY KEY,
	tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
	public_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
	UNIQUE KEY uq_channel_mapping_public (public_id),
	KEY idx_channel_mapping_public_tenant (tenant_id, mapping_id),
	FOREIGN KEY (mapping_id) REFERENCES channel_id_migration_map(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`
