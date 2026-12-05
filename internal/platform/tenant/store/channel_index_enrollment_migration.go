// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func channelIndexEnrollmentMigration() database.Migration {
	return database.Migration{Version: 83, Name: "channel_index_enrollments", Description: "频道所有者对主 Bot 采集与公开索引的独立授权", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS channel_index_enrollments (
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 telegram_chat_id BIGINT NOT NULL, main_bot_id BIGINT NOT NULL,
 creator_user_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 creator_telegram_id BIGINT NOT NULL, enabled BOOLEAN NOT NULL,
 revision BIGINT NOT NULL, started_at BIGINT NOT NULL, verified_at BIGINT NOT NULL,
 public_consent BOOLEAN NOT NULL DEFAULT FALSE, public_username VARCHAR(32) NOT NULL DEFAULT '', public_since BIGINT NOT NULL DEFAULT 0,
 updated_by CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, updated_at BIGINT NOT NULL,
 PRIMARY KEY(tenant_id,community_id,managed_chat_id),
 KEY idx_channel_index_main(main_bot_id,enabled,telegram_chat_id),
 FOREIGN KEY(managed_chat_id) REFERENCES managed_chats(id) ON DELETE CASCADE,
 CHECK (main_bot_id>0 AND creator_telegram_id>0 AND telegram_chat_id<0 AND revision>0),
 CHECK ((public_consent=FALSE AND public_username='' AND public_since=0) OR
        (public_consent=TRUE AND enabled=TRUE AND public_username<>'' AND public_since>=started_at))
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
	}}
}
