package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func sharedKnowledgeMigration() database.Migration {
	return database.Migration{Version: 18, Name: "consented_shared_knowledge", Description: "频道共享授权审核、独立索引、索引引用与日配额", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS shared_knowledge_grants (
			id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			public_name VARCHAR(100) NOT NULL, state VARCHAR(16) NOT NULL, active_marker TINYINT NULL,
			requested_by VARCHAR(64) NOT NULL, reviewed_by VARCHAR(64) NOT NULL DEFAULT '', updated_at BIGINT NOT NULL,
			UNIQUE KEY uq_shared_request (tenant_id,community_id,managed_chat_id,active_marker),
			KEY idx_shared_review (state,id),
			CONSTRAINT fk_shared_grant_chat FOREIGN KEY(managed_chat_id) REFERENCES managed_chats(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		// The worker must retain its routing coordinates after the binding is removed, until vector cleanup succeeds.
		`CREATE TABLE IF NOT EXISTS shared_knowledge_indexes (
			id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			model_id VARCHAR(128) NOT NULL, dimension INT NOT NULL, space_epoch BIGINT NOT NULL,
			cursor_revision BIGINT NOT NULL DEFAULT 0, cursor_message_id BIGINT NOT NULL DEFAULT 0,
			lease_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '', available_at BIGINT NOT NULL,
			skipped BIGINT NOT NULL DEFAULT 0, KEY idx_shared_work (available_at,id)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS shared_knowledge_refs (
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			grant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			message_id BIGINT NOT NULL, revision BIGINT NOT NULL, storage_bytes BIGINT NOT NULL,
			PRIMARY KEY(tenant_id,grant_id,message_id),
			KEY idx_shared_reference (grant_id,message_id,revision),
			CONSTRAINT fk_shared_ref_job FOREIGN KEY(grant_id) REFERENCES shared_knowledge_indexes(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS shared_knowledge_daily (
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			bucket_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, usage_day DATE NOT NULL,
			units INT NOT NULL, input_bytes BIGINT NOT NULL, PRIMARY KEY(tenant_id,bucket_id,usage_day)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
	}}
}
