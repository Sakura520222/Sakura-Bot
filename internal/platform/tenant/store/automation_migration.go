// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func automationMigration() database.Migration {
	return database.Migration{Version: 20, Name: "tenant_workflows_and_ordered_outbox", Description: "社区自动化版本、按资产顺序的事务发件箱及执行记录", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS workflows (
			id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			name VARCHAR(120) NOT NULL, trigger_kind VARCHAR(32) NOT NULL, enabled BOOLEAN NOT NULL, archived BOOLEAN NOT NULL DEFAULT FALSE, version INT NOT NULL,
			KEY idx_workflows_trigger (tenant_id,community_id,trigger_kind,enabled),
			FOREIGN KEY (community_id) REFERENCES communities(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS workflow_versions (
			workflow_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, version INT NOT NULL,
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			author_id VARCHAR(64) NOT NULL, definition JSON NOT NULL, created_at BIGINT NOT NULL,
			PRIMARY KEY(workflow_id,version), KEY idx_workflow_versions_tenant(tenant_id,workflow_id),
			FOREIGN KEY(workflow_id) REFERENCES workflows(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS workflow_schedules (
			workflow_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			asset_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			cron_expr VARCHAR(128) NOT NULL,next_at BIGINT NOT NULL,
			KEY idx_workflow_schedules_due(next_at,workflow_id),
			FOREIGN KEY(workflow_id) REFERENCES workflows(id) ON DELETE CASCADE,
			FOREIGN KEY(asset_id) REFERENCES managed_chats(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS event_partition_locks (
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			asset_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			head_seq BIGINT NOT NULL DEFAULT 1, tail_seq BIGINT NOT NULL DEFAULT 0, due_at BIGINT NOT NULL DEFAULT 0,
			PRIMARY KEY(tenant_id,community_id,asset_id), KEY idx_workflow_partition_ready (due_at,asset_id),
			FOREIGN KEY(asset_id) REFERENCES managed_chats(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS event_outbox (
			id BIGINT AUTO_INCREMENT PRIMARY KEY, public_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin UNIQUE NOT NULL,
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			asset_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			workflow_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, version INT NOT NULL,
			seq BIGINT NOT NULL, kind VARCHAR(32) NOT NULL, source_key VARCHAR(96) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			message_id BIGINT NOT NULL DEFAULT 0, revision BIGINT NOT NULL DEFAULT 0,
			UNIQUE KEY uq_workflow_event_source(tenant_id,asset_id,workflow_id,kind,source_key),
			UNIQUE KEY uq_workflow_event_seq(tenant_id,community_id,asset_id,seq),
			FOREIGN KEY(tenant_id,community_id,asset_id) REFERENCES event_partition_locks(tenant_id,community_id,asset_id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS workflow_runs (
			id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			workflow_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			version INT NOT NULL, state VARCHAR(24) NOT NULL, branch VARCHAR(12) NOT NULL DEFAULT '',
			step INT NOT NULL DEFAULT 0, attempts INT NOT NULL DEFAULT 0, approved_by VARCHAR(64) NOT NULL DEFAULT '',
			created_at BIGINT NOT NULL, updated_at BIGINT NOT NULL,
			KEY idx_workflow_runs_scope(tenant_id,community_id,created_at),
			FOREIGN KEY(id) REFERENCES event_outbox(public_id) ON DELETE CASCADE,
			FOREIGN KEY(community_id) REFERENCES communities(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS workflow_actions (
			run_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, step INT NOT NULL,
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			kind VARCHAR(24) NOT NULL, detail VARCHAR(500) NOT NULL, created_at BIGINT NOT NULL,
			PRIMARY KEY(run_id,step),KEY idx_workflow_actions_tenant(tenant_id,run_id),
			FOREIGN KEY(run_id) REFERENCES workflow_runs(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS workflow_asset_tags (
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			asset_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, label VARCHAR(64) NOT NULL,
			PRIMARY KEY(tenant_id,asset_id,label), FOREIGN KEY(asset_id) REFERENCES managed_chats(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS event_dead_letters (
			run_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, reason VARCHAR(96) NOT NULL, created_at BIGINT NOT NULL,
			FOREIGN KEY(run_id) REFERENCES workflow_runs(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
	}}
}
