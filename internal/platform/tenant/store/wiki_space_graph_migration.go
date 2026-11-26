// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func wikiSpaceGraphMigration() database.Migration {
	const id = "CHAR(32) CHARACTER SET ascii COLLATE ascii_bin"
	return database.Migration{Version: 47, Name: "wiki_space_graph", Description: "Wiki 修订的关系和事件证据", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS wiki_space_graph_items (
 tenant_id ` + id + ` NOT NULL, community_id ` + id + ` NOT NULL, space_id ` + id + ` NOT NULL, revision_id ` + id + ` NOT NULL,
 ordinal INT NOT NULL, evidence_ordinal INT NOT NULL, kind VARCHAR(8) NOT NULL, label VARCHAR(200) NOT NULL,
 target_slug VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, event_date CHAR(10) CHARACTER SET ascii NOT NULL,
 PRIMARY KEY(tenant_id,community_id,space_id,revision_id,ordinal),
 FOREIGN KEY(revision_id,evidence_ordinal) REFERENCES wiki_space_evidence(revision_id,ordinal) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
	}}
}
