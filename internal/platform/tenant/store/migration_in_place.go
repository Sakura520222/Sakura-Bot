// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

// V29 maps per-chat MTProto event identities to durable, ordered inbox numbers.
// Only opted-in platform operations enter this table; no message text is stored.
func inPlaceIngressMigration() database.Migration {
	return database.Migration{Version: 29, Name: "in_place_mtproto_receipts", Description: "原位主 Bot 的 MTProto 租户事件去重及顺序编号", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS mtproto_ingress_receipts (
			id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY, bot_id BIGINT NOT NULL,
			event_hash BINARY(32) NOT NULL,
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			asset_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',
			routed BOOLEAN NOT NULL DEFAULT FALSE,created_ms BIGINT NOT NULL, UNIQUE KEY uq_native_event(bot_id,event_hash),
			KEY idx_native_gc(created_ms), KEY idx_native_scope(tenant_id,id)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
	}}
}
