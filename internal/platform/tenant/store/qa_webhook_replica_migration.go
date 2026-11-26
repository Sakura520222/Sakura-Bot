// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func qaWebhookReplicaMigration() database.Migration {
	return database.Migration{Version: 45, Name: "original_qa_webhook_replicas", Description: "原 QA Webhook 消费者登记与聊天分区归属", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS telegram_qa_consumers (
 bot_id BIGINT NOT NULL,owner_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 PRIMARY KEY(bot_id,owner_id)
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS telegram_qa_partition_owners (
 bot_id BIGINT NOT NULL,partition_key VARCHAR(96) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 owner_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,last_used_ms BIGINT NOT NULL,
 PRIMARY KEY(bot_id,partition_key), KEY idx_qa_partition_owner(bot_id,owner_id), KEY idx_qa_partition_used(bot_id,last_used_ms)
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
	}}
}
