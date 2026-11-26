// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package guardstate contains the shared schema used by the hosted and original Guard.
package guardstate

const tenantColumn = "tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,"
const communityColumn = "community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,"
const tableEnd = ") ENGINE=InnoDB DEFAULT CHARSET=utf8mb4"

// Tables are also created by the standalone Guard initializer used before platform migration.
func Tables() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS guard_state_progress (` + tenantColumn + `source_table VARCHAR(48) NOT NULL,last_key VARCHAR(160) NOT NULL DEFAULT '[]',PRIMARY KEY(tenant_id,source_table)` + tableEnd,
		`CREATE TABLE IF NOT EXISTS guard_legacy_namespaces (tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY` + tableEnd,
		`CREATE TABLE IF NOT EXISTS guard_subject_blocks (` + tenantColumn + `user_id BIGINT NOT NULL,source_chat_id BIGINT NOT NULL,case_id CHAR(32) NOT NULL,
 payload JSON NOT NULL,reviewer_id BIGINT NULL,reviewer_actor VARCHAR(64) NOT NULL,first_seen_at DATETIME NOT NULL,last_seen_at DATETIME NOT NULL,status VARCHAR(24) NOT NULL DEFAULT 'permanent',
 legacy_mirrored BOOLEAN NOT NULL DEFAULT FALSE,PRIMARY KEY(tenant_id,user_id),INDEX idx_guard_subject_chat(tenant_id,source_chat_id,user_id)` + tableEnd,
		`CREATE TABLE IF NOT EXISTS guard_chat_exemptions (` + tenantColumn + `chat_id BIGINT NOT NULL,user_id BIGINT NOT NULL,reviewer_id BIGINT NULL,reviewer_actor VARCHAR(64) NOT NULL,created_at DATETIME NOT NULL,
 legacy_mirrored BOOLEAN NOT NULL DEFAULT FALSE,PRIMARY KEY(tenant_id,chat_id,user_id)` + tableEnd,
		`CREATE TABLE IF NOT EXISTS guard_appeal_drafts (` + tenantColumn + communityColumn + `actor_id BIGINT NOT NULL,token CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 appeal_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,mode VARCHAR(16) NOT NULL,payload JSON NOT NULL,updated_at DATETIME(6) NOT NULL,
 legacy_mirrored BOOLEAN NOT NULL DEFAULT FALSE,PRIMARY KEY(tenant_id,community_id,actor_id),INDEX idx_guard_draft_appeal(tenant_id,appeal_id)` + tableEnd,
		`CREATE TABLE IF NOT EXISTS guard_verifier_presence (` + tenantColumn + `username VARCHAR(32) CHARACTER SET ascii COLLATE ascii_general_ci NOT NULL,bot_id BIGINT NOT NULL,seen_at DATETIME NOT NULL,
 legacy_mirrored BOOLEAN NOT NULL DEFAULT FALSE,PRIMARY KEY(tenant_id,username),INDEX idx_guard_verifier_active(tenant_id,bot_id,seen_at)` + tableEnd,
	}
}
