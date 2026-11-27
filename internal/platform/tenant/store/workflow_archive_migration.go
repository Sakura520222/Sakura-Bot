package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func workflowArchiveMigration() database.Migration {
	return database.Migration{Version: 59, Name: "workflow_outbox_archive", Description: "按 UTC 月份归档已执行的工作流事件并保留审计和去重", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS workflow_archive_control (
			id TINYINT PRIMARY KEY, enabled BOOLEAN NOT NULL DEFAULT FALSE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`INSERT INTO workflow_archive_control (id,enabled) VALUES (1,FALSE) ON DUPLICATE KEY UPDATE id=id`,
		`CREATE TABLE IF NOT EXISTS workflow_event_archive (
			id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
			outbox_id BIGINT NOT NULL UNIQUE,
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			asset_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			workflow_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			version INT NOT NULL, seq BIGINT NOT NULL,
			kind VARCHAR(32) NOT NULL, source_key VARCHAR(96) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			message_id BIGINT NOT NULL, revision BIGINT NOT NULL,
			state VARCHAR(24) NOT NULL, branch VARCHAR(12) NOT NULL, step INT NOT NULL, attempts INT NOT NULL,
			approved_by VARCHAR(64) NOT NULL, created_at BIGINT NOT NULL, updated_at BIGINT NOT NULL,
			dead_letter_reason VARCHAR(96), dead_letter_created_at BIGINT,
			archive_month CHAR(6) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			UNIQUE KEY uq_workflow_archive_source (tenant_id,asset_id,workflow_id,kind,source_key),
			UNIQUE KEY uq_workflow_archive_seq (tenant_id,community_id,asset_id,seq),
			KEY idx_workflow_archive_month (archive_month,id),
			KEY idx_workflow_archive_history (tenant_id,community_id,created_at,id),
			FOREIGN KEY(tenant_id,community_id,asset_id) REFERENCES event_partition_locks(tenant_id,community_id,asset_id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS workflow_action_archive (
			run_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, step INT NOT NULL,
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			kind VARCHAR(24) NOT NULL, detail VARCHAR(500) NOT NULL, created_at BIGINT NOT NULL,
			PRIMARY KEY(run_id,step), KEY idx_workflow_action_archive_tenant (tenant_id,run_id),
			FOREIGN KEY(run_id) REFERENCES workflow_event_archive(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
	}}
}
