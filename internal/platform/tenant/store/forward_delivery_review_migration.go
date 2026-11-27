// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func forwardDeliveryReviewMigration() database.Migration {
	return database.Migration{
		Version: 57,
		Name:    "forward_delivery_reviews",
		UpFunc: func(ctx context.Context, conn *sql.Conn) error {
			if err := database.EnsureColumn(ctx, conn, "forward_message_mappings", "review_id",
				"CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '', ALGORITHM=INSTANT"); err != nil {
				return err
			}
			if err := database.EnsureIndex(ctx, conn, "forward_message_mappings", "idx_forward_mapping_review", false,
				"tenant_id,community_id,rule_id,review_id,sync_status"); err != nil {
				return err
			}
			_, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS forward_delivery_reviews (
 id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 rule_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 rule_revision BIGINT NOT NULL, delivery_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 state VARCHAR(16) NOT NULL, item_count INT NOT NULL, preview_json MEDIUMTEXT NOT NULL,
 created_at BIGINT NOT NULL, decided_at BIGINT NOT NULL DEFAULT 0, reviewer_id VARCHAR(96) NOT NULL DEFAULT '',
 KEY idx_forward_review_queue(tenant_id,community_id,state,id),
 KEY idx_forward_review_rule(tenant_id,community_id,rule_id,state),
 CONSTRAINT fk_forward_review_rule FOREIGN KEY(rule_id) REFERENCES forwarding_rules(id) ON DELETE CASCADE
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`)
			return err
		},
	}
}
