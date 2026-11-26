package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func wikiBuildMigration() database.Migration {
	return database.Migration{Version: 35, Name: "wiki_space_builds", Description: "租户空间持久生成、独立审校与计费回执", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS wiki_space_builds (
 id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 space_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 actor_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 request_key CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 input_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 slug VARCHAR(180) NOT NULL,title VARCHAR(240) NOT NULL,input_json JSON NOT NULL,evidence_json JSON NOT NULL,
 state VARCHAR(20) NOT NULL,reason VARCHAR(40) NOT NULL DEFAULT '',revision_id CHAR(32) NOT NULL DEFAULT '',review_summary JSON NULL,
 fence CHAR(32) NOT NULL DEFAULT '',lease_until BIGINT NOT NULL DEFAULT 0,due_at BIGINT NOT NULL DEFAULT 0,
 created_at BIGINT NOT NULL,updated_at BIGINT NOT NULL,
 UNIQUE KEY wiki_build_idem (tenant_id,space_id,actor_id,request_key),
 KEY wiki_build_due (state,due_at,lease_until),
 KEY wiki_build_list (tenant_id,community_id,space_id,created_at),
 FOREIGN KEY(space_id) REFERENCES wiki_spaces(id) ON DELETE CASCADE
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS wiki_space_build_outputs (
 tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 job_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,stage VARCHAR(16) NOT NULL,
 call_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,body MEDIUMTEXT NOT NULL,
 PRIMARY KEY(tenant_id,job_id,stage),FOREIGN KEY(job_id) REFERENCES wiki_space_builds(id) ON DELETE CASCADE
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
	}}
}
