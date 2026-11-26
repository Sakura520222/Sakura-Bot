package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func wikiSpacesMigration() database.Migration {
	const id = "CHAR(32) CHARACTER SET ascii COLLATE ascii_bin"
	const end = ") ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci"
	return database.Migration{Version: 34, Name: "tenant_wiki_spaces", Description: "租户 Wiki 空间、证据授权、审校与不可变发布", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS wiki_space_slugs (slug VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,tenant_id ` + id + ` NOT NULL,community_id ` + id + ` NOT NULL,space_id ` + id + ` NOT NULL UNIQUE,
 retired BOOLEAN NOT NULL DEFAULT FALSE, FOREIGN KEY(tenant_id) REFERENCES tenants(id) ON DELETE CASCADE` + end,
		`CREATE TABLE IF NOT EXISTS wiki_spaces (id ` + id + ` PRIMARY KEY, tenant_id ` + id + ` NOT NULL, community_id ` + id + ` NOT NULL,
 slug VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL UNIQUE,name VARCHAR(128) NOT NULL, enabled BOOLEAN NOT NULL, deleted BOOLEAN NOT NULL DEFAULT FALSE,
 version BIGINT NOT NULL,current_publication ` + id + ` NOT NULL DEFAULT '',public_current ` + id + ` NOT NULL DEFAULT '', KEY idx_wspace_tenant(tenant_id,community_id),
 FOREIGN KEY (community_id) REFERENCES communities(id) ON DELETE CASCADE` + end,
		`CREATE TABLE IF NOT EXISTS wiki_publication_policies (tenant_id ` + id + ` NOT NULL,community_id ` + id + ` NOT NULL,space_id ` + id + ` NOT NULL,asset_id ` + id + ` NOT NULL,
 version BIGINT NOT NULL,enabled BOOLEAN NOT NULL,public_allowed BOOLEAN NOT NULL,authorized_by ` + id + ` NOT NULL,PRIMARY KEY(tenant_id,community_id,space_id,asset_id),KEY idx_wpolicy_asset(tenant_id,community_id,asset_id),
 FOREIGN KEY(space_id) REFERENCES wiki_spaces(id) ON DELETE CASCADE, FOREIGN KEY(asset_id) REFERENCES managed_chats(id) ON DELETE CASCADE` + end,
		`CREATE TABLE IF NOT EXISTS wiki_space_readers (tenant_id ` + id + ` NOT NULL,community_id ` + id + ` NOT NULL,space_id ` + id + ` NOT NULL,user_id ` + id + ` NOT NULL,
 PRIMARY KEY(tenant_id,community_id,space_id,user_id),FOREIGN KEY(space_id) REFERENCES wiki_spaces(id) ON DELETE CASCADE,
 FOREIGN KEY(tenant_id,user_id) REFERENCES tenant_members(tenant_id,user_id) ON DELETE CASCADE` + end,
		`CREATE TABLE IF NOT EXISTS wiki_space_revisions (id ` + id + ` PRIMARY KEY,tenant_id ` + id + ` NOT NULL,community_id ` + id + ` NOT NULL,space_id ` + id + ` NOT NULL,
 slug VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,title VARCHAR(200) NOT NULL,markdown MEDIUMTEXT NOT NULL,links_json TEXT NOT NULL,
 state VARCHAR(16) NOT NULL, author_id ` + id + ` NOT NULL, reviewer_id ` + id + ` NOT NULL DEFAULT '', created_ms BIGINT NOT NULL, request_key VARCHAR(112) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 input_hash CHAR(64) NOT NULL,UNIQUE KEY uq_wrev_key(tenant_id,community_id,space_id,request_key),KEY idx_wrev_list(tenant_id,community_id,space_id,created_ms),
 FOREIGN KEY(space_id) REFERENCES wiki_spaces(id) ON DELETE CASCADE` + end,
		`CREATE TABLE IF NOT EXISTS wiki_space_evidence (tenant_id ` + id + ` NOT NULL,community_id ` + id + ` NOT NULL,space_id ` + id + ` NOT NULL,
 revision_id ` + id + ` NOT NULL,ordinal INT NOT NULL,asset_id ` + id + ` NOT NULL,message_id BIGINT NOT NULL,source_revision BIGINT NOT NULL,
 grant_version BIGINT NOT NULL,source_epoch BIGINT NOT NULL,excerpt TEXT NOT NULL,PRIMARY KEY(revision_id,ordinal),
 KEY idx_wref_source(tenant_id,community_id,asset_id,message_id,source_revision),
 FOREIGN KEY(revision_id) REFERENCES wiki_space_revisions(id) ON DELETE CASCADE` + end,
		`CREATE TABLE IF NOT EXISTS wiki_space_publications (id ` + id + ` PRIMARY KEY,tenant_id ` + id + ` NOT NULL,community_id ` + id + ` NOT NULL,space_id ` + id + ` NOT NULL,
 previous_id ` + id + ` NOT NULL DEFAULT '', action VARCHAR(16) NOT NULL, created_ms BIGINT NOT NULL,actor_id ` + id + ` NOT NULL,
 KEY idx_wpub_history(tenant_id,community_id,space_id,created_ms), FOREIGN KEY(space_id) REFERENCES wiki_spaces(id) ON DELETE CASCADE` + end,
		`CREATE TABLE IF NOT EXISTS wiki_space_manifest (tenant_id ` + id + ` NOT NULL,community_id ` + id + ` NOT NULL,space_id ` + id + ` NOT NULL,publication_id ` + id + ` NOT NULL,
 slug VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,revision_id ` + id + ` NOT NULL, PRIMARY KEY(publication_id,slug),
 FOREIGN KEY(publication_id) REFERENCES wiki_space_publications(id) ON DELETE CASCADE,FOREIGN KEY(revision_id) REFERENCES wiki_space_revisions(id) ON DELETE CASCADE` + end,
		`CREATE TABLE IF NOT EXISTS wiki_space_source_epochs (tenant_id ` + id + ` NOT NULL,community_id ` + id + ` NOT NULL,asset_id ` + id + ` NOT NULL,
 message_id BIGINT NOT NULL,epoch BIGINT NOT NULL,PRIMARY KEY(tenant_id,community_id,asset_id,message_id),
 FOREIGN KEY(asset_id) REFERENCES managed_chats(id) ON DELETE CASCADE` + end,
		`CREATE TRIGGER IF NOT EXISTS wiki_space_source_withdrawn AFTER DELETE ON assistant_source_permissions FOR EACH ROW
 INSERT INTO wiki_space_source_epochs(tenant_id,community_id,asset_id,message_id,epoch) SELECT OLD.tenant_id,OLD.community_id,OLD.managed_chat_id,OLD.telegram_message_id,1
 WHERE EXISTS(SELECT 1 FROM wiki_publication_policies g WHERE g.tenant_id=OLD.tenant_id AND g.community_id=OLD.community_id AND g.asset_id=OLD.managed_chat_id AND g.enabled=TRUE)
 ON DUPLICATE KEY UPDATE epoch=epoch+1`,
		`CREATE TRIGGER IF NOT EXISTS wiki_space_archive_paused AFTER UPDATE ON private_knowledge_archives FOR EACH ROW
 UPDATE wiki_publication_policies SET enabled=FALSE,version=version+1 WHERE tenant_id=OLD.tenant_id AND community_id=OLD.community_id AND asset_id=OLD.managed_chat_id AND enabled=TRUE AND OLD.enabled=TRUE AND NEW.enabled=FALSE`,
		`CREATE TRIGGER IF NOT EXISTS wiki_space_asset_unbound AFTER UPDATE ON managed_chats FOR EACH ROW
 UPDATE wiki_publication_policies SET enabled=FALSE,version=version+1 WHERE tenant_id=OLD.tenant_id AND community_id=OLD.community_id AND asset_id=OLD.id AND enabled=TRUE
 AND (NEW.enabled=FALSE OR NEW.tenant_id<>OLD.tenant_id OR NEW.community_id<>OLD.community_id OR NEW.telegram_chat_id<>OLD.telegram_chat_id OR NEW.chat_type<>'channel')`,
	}}
}
