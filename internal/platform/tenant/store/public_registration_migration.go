// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func publicRegistrationMigration() database.Migration {
	return database.Migration{Version: 30, Name: "public_registration_policy", Description: "平台注册策略和跨实例自助注册额度", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS platform_registration_policy (
			id TINYINT NOT NULL PRIMARY KEY, public_enabled BOOLEAN NOT NULL DEFAULT FALSE,
			revision BIGINT NOT NULL DEFAULT 1
		) ENGINE=InnoDB`,
		`INSERT IGNORE INTO platform_registration_policy (id, public_enabled, revision) VALUES (1, FALSE, 1)`,
		`CREATE TABLE IF NOT EXISTS platform_registration_counts (
			window_hour BIGINT NOT NULL, subject_key CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			used INT NOT NULL, PRIMARY KEY(window_hour, subject_key)
		) ENGINE=InnoDB`,
	}}
}
