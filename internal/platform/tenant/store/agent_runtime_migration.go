package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func agentRuntimeMigration() database.Migration {
	return database.Migration{Version: 22, Name: "tenant_agent_runtime", Description: "社区 Agent 权限策略、持久化运行、审批与草稿", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS agent_policies (
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			version INT NOT NULL, enabled BOOLEAN NOT NULL, model VARCHAR(128) NOT NULL, credential_id CHAR(32) NOT NULL DEFAULT '',
			max_steps INT NOT NULL, timeout_seconds INT NOT NULL, tag_grant JSON NOT NULL, grant_author VARCHAR(64) NOT NULL DEFAULT '',
			updated_by VARCHAR(64) NOT NULL, PRIMARY KEY(tenant_id,community_id),
			CONSTRAINT fk_agent_policy_tenant FOREIGN KEY(tenant_id) REFERENCES tenants(id) ON DELETE CASCADE,
			CONSTRAINT fk_agent_policy_community FOREIGN KEY(community_id) REFERENCES communities(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS agent_events(
			id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY, tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, run_id CHAR(32) NOT NULL DEFAULT '',
			event VARCHAR(32) NOT NULL,actor_id VARCHAR(64) NOT NULL,detail TEXT NOT NULL,created_at BIGINT NOT NULL,
			KEY idx_agent_events(tenant_id,community_id,created_at), CONSTRAINT fk_agent_event_tenant FOREIGN KEY(tenant_id) REFERENCES tenants(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS agent_runs (
			id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY, tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, asset_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			actor_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, request_key VARCHAR(96) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			instruction TEXT NOT NULL, policy_version INT NOT NULL, price_version VARCHAR(32) NOT NULL, max_steps INT NOT NULL,
			state VARCHAR(24) NOT NULL, step_no INT NOT NULL DEFAULT 0, result LONGTEXT NULL, reason VARCHAR(40) NOT NULL DEFAULT '',
			lease_id CHAR(32) NOT NULL DEFAULT '', available_at BIGINT NOT NULL, deadline BIGINT NOT NULL, created_at BIGINT NOT NULL, updated_at BIGINT NOT NULL,
			UNIQUE KEY uq_agent_request (tenant_id,actor_id,request_key), KEY idx_agent_due (state,available_at,id),
			KEY idx_agent_runs (tenant_id,community_id,created_at), CONSTRAINT fk_agent_run_tenant FOREIGN KEY(tenant_id) REFERENCES tenants(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS agent_steps (
			tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, run_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, step_no INT NOT NULL,
			state VARCHAR(24) NOT NULL, tool_name VARCHAR(40) NOT NULL DEFAULT '', risk INT NOT NULL DEFAULT 0, arguments TEXT NULL, output MEDIUMTEXT NULL,
			signature CHAR(64) NULL, decision VARCHAR(16) NOT NULL DEFAULT '', decided_by VARCHAR(64) NOT NULL DEFAULT '', decided_at BIGINT NOT NULL DEFAULT 0,
			inference_key VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, created_at BIGINT NOT NULL, updated_at BIGINT NOT NULL,
			PRIMARY KEY(tenant_id,run_id,step_no), UNIQUE KEY uq_agent_action(tenant_id,run_id,signature),
			CONSTRAINT fk_agent_step_run FOREIGN KEY(run_id) REFERENCES agent_runs(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS agent_drafts (
			id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY, tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,asset_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			run_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,step_no INT NOT NULL,title VARCHAR(120) NOT NULL,body TEXT NOT NULL,created_at BIGINT NOT NULL,
			UNIQUE KEY uq_agent_draft_step (tenant_id,run_id,step_no),KEY idx_agent_drafts(tenant_id,community_id,asset_id,created_at),
			CONSTRAINT fk_agent_draft_tenant FOREIGN KEY(tenant_id) REFERENCES tenants(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
	}}
}
