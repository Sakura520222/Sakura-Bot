package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func nativeMainWebhookMigration() database.Migration {
	return database.Migration{Version: 44, Name: "original_main_webhook", Description: "原主 Bot 单一接收传输与隔离的兼容分发回执", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS main_bot_transport (
 bot_id BIGINT PRIMARY KEY,mode VARCHAR(12) NOT NULL,changed_ms BIGINT NOT NULL,
 observed_since_ms BIGINT NOT NULL DEFAULT 0, heartbeat_ms BIGINT NOT NULL DEFAULT 0
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS original_main_checkpoints(
 bot_id BIGINT NOT NULL,tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,asset_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 event_key BINARY(32) NOT NULL,source_time BIGINT NOT NULL,edited BOOLEAN NOT NULL,update_id BIGINT NOT NULL,body_hash BINARY(32) NOT NULL,seen_ms BIGINT NOT NULL,
 PRIMARY KEY(bot_id,tenant_id,asset_id,event_key),KEY idx_original_checkpoint_time(seen_ms)
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS original_main_discussions(
 bot_id BIGINT NOT NULL,tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,chat_id BIGINT NOT NULL,
 source_chat BIGINT NOT NULL,expires_at BIGINT NOT NULL,PRIMARY KEY(bot_id,tenant_id,chat_id)
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS original_main_members(
 bot_id BIGINT NOT NULL,tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,asset_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 fact BINARY(32) NOT NULL,stream VARCHAR(16) NOT NULL,delivery BIGINT NOT NULL,ordinal BIGINT NOT NULL,seen_ms BIGINT NOT NULL,
 PRIMARY KEY(bot_id,tenant_id,asset_id,fact,stream,delivery),KEY idx_original_member_order(bot_id,tenant_id,asset_id,fact,ordinal),KEY idx_original_member_seen(seen_ms)
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS original_main_updates(
 bot_id BIGINT NOT NULL,update_id BIGINT NOT NULL,chat_id BIGINT NOT NULL,tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
 community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',asset_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',old_guard BOOLEAN NOT NULL DEFAULT FALSE,
 status VARCHAR(20) NOT NULL,body MEDIUMBLOB NULL,claim CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',
 lease_ms BIGINT NOT NULL DEFAULT 0,created_ms BIGINT NOT NULL,PRIMARY KEY(bot_id,update_id),
 KEY idx_original_delivery(bot_id,status,lease_ms,update_id), KEY idx_original_peer(bot_id,chat_id,update_id)
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
	}}
}
