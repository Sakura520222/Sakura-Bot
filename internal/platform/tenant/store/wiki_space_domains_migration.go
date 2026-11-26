// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func wikiDomainMigration() database.Migration {
	const id = "CHAR(32) CHARACTER SET ascii COLLATE ascii_bin"
	const host = "VARCHAR(253) CHARACTER SET ascii COLLATE ascii_bin"
	const end = ") ENGINE=InnoDB DEFAULT CHARSET=utf8mb4"
	return database.Migration{Version: 36, Name: "wiki_space_verified_domains", Description: "Wiki 空间域名所有权、跨域一次性交换码及受限读者会话", UpStatements: []string{
		"CREATE TABLE IF NOT EXISTS wiki_space_domain_requests (space_id " + id + " PRIMARY KEY,tenant_id " + id + " NOT NULL,community_id " + id + " NOT NULL,hostname " + host + " NOT NULL,proof CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,expires_at BIGINT NOT NULL,FOREIGN KEY(space_id) REFERENCES wiki_spaces(id) ON DELETE CASCADE" + end,
		"CREATE TABLE IF NOT EXISTS wiki_space_domains (id " + id + " PRIMARY KEY,hostname " + host + " NOT NULL UNIQUE,space_id " + id + " NOT NULL UNIQUE,tenant_id " + id + " NOT NULL,community_id " + id + " NOT NULL,proof CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,verified_at BIGINT NOT NULL,check_after BIGINT NOT NULL DEFAULT 0,INDEX idx_wdomain_check(check_after),FOREIGN KEY(space_id) REFERENCES wiki_spaces(id) ON DELETE CASCADE" + end,
		"CREATE TABLE IF NOT EXISTS wiki_domain_tickets (token_hash BINARY(32) PRIMARY KEY,domain_id " + id + " NOT NULL,tenant_id " + id + " NOT NULL,state_hash BINARY(32) NOT NULL,session_id " + id + " NOT NULL,expires_at BIGINT NOT NULL,INDEX idx_wdt_expiry(expires_at),FOREIGN KEY(domain_id) REFERENCES wiki_space_domains(id) ON DELETE CASCADE,FOREIGN KEY(session_id) REFERENCES auth_sessions(id) ON DELETE CASCADE" + end,
		"CREATE TABLE IF NOT EXISTS wiki_domain_sessions (token_hash BINARY(32) PRIMARY KEY,domain_id " + id + " NOT NULL,tenant_id " + id + " NOT NULL,session_id " + id + " NOT NULL,expires_at BIGINT NOT NULL,INDEX idx_wds_expiry(expires_at),FOREIGN KEY(domain_id) REFERENCES wiki_space_domains(id) ON DELETE CASCADE,FOREIGN KEY(session_id) REFERENCES auth_sessions(id) ON DELETE CASCADE" + end,
	}}
}
