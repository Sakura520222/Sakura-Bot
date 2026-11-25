package store

import (
	"context"
	"database/sql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func channelAIMigration() database.Migration {
	return database.Migration{Version: 14, Name: "managed_channel_ai", Description: "受管频道 AI 授权与用量归属",
		UpStatements: []string{`CREATE TABLE IF NOT EXISTS private_channel_ai_settings (
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			version CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			summary_enabled BOOLEAN NOT NULL, assistant_enabled BOOLEAN NOT NULL,
			credential_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',
			model VARCHAR(128) NOT NULL DEFAULT '', PRIMARY KEY (tenant_id,community_id,managed_chat_id),
			CONSTRAINT fk_channel_ai_managed FOREIGN KEY(managed_chat_id) REFERENCES managed_chats(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`},
		UpFunc: func(ctx context.Context, conn *sql.Conn) error {
			const idDef = "CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT ''"
			for _, c := range []struct{ table, name, def string }{
				{"billing_inference_calls", "feature_code", "VARCHAR(64) NOT NULL DEFAULT 'ai_completion'"},
				{"billing_inference_calls", "community_id", idDef}, {"billing_inference_calls", "managed_chat_id", idDef},
				{"ai_usage_records", "managed_chat_id", idDef},
			} {
				if err := database.EnsureColumn(ctx, conn, c.table, c.name, c.def); err != nil {
					return err
				}
			}
			return nil
		},
	}
}
