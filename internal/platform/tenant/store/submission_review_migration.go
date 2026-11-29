// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func submissionReviewMigration() database.Migration {
	return database.Migration{
		Version: 68, Name: "scoped_submission_review", Description: "投稿审核版本与平台审核人",
		UpFunc: func(ctx context.Context, conn *sql.Conn) error {
			exists, err := database.TableExists(ctx, conn, "submissions")
			if err != nil || !exists {
				return err
			}
			for _, field := range []struct{ name, definition string }{
				{"review_revision", "BIGINT NOT NULL DEFAULT 1"},
				{"reviewed_by_platform_id", "CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL"},
				{"managed_chat_id", "CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL"},
				{"telegram_chat_id", "BIGINT NULL"},
			} {
				if err := database.EnsureColumn(ctx, conn, "submissions", field.name, field.definition+", ALGORITHM=INSTANT"); err != nil {
					return err
				}
			}
			index, err := database.IndexExists(ctx, conn, "submissions", "idx_submission_review_scope")
			if err != nil || index {
				return err
			}
			_, err = conn.ExecContext(ctx, `ALTER TABLE submissions ADD INDEX idx_submission_review_scope
				(tenant_id,community_id,status,created_at,id), ALGORITHM=INPLACE, LOCK=NONE`)
			return err
		},
	}
}
