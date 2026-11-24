// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/Sakura520222/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

// Package store 提供 Tenant / Community / ManagedChat 的持久化仓储与 P0 版本化数据库迁移。
package store

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// P0Migrations 返回 Sakura-Bot 3.0 P0 阶段的不可变版本化 MySQL 迁移清单（RFC §4.3 / §14）。
// 所有迁移严格遵循 Expand-Migrate-Contract：
//   - 禁止 DROP TABLE 与 SET SESSION sql_mode = ”；
//   - 禁止在启动期对存量大表执行阻塞性的 DROP/ADD PRIMARY KEY；
//   - 存量表采用幂等 ADD COLUMN + 租户前导唯一索引扩展，并默认归属 DefaultTenantID。
func P0Migrations() []database.Migration {
	return []database.Migration{
		{
			Version:     1,
			Name:        "p0_tenant_core_schema",
			Description: "创建 Tenant -> Community -> ManagedChat 核心领域表、外部数据源表与频道清洗映射表，并初始化默认租户",
			UpStatements: []string{
				`CREATE TABLE IF NOT EXISTS tenants (
					id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
					slug VARCHAR(64) NOT NULL UNIQUE,
					name VARCHAR(128) NOT NULL,
					status VARCHAR(24) NOT NULL DEFAULT 'active',
					default_locale VARCHAR(16) NOT NULL DEFAULT 'zh-CN',
					timezone VARCHAR(64) NOT NULL DEFAULT 'UTC',
					created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
					updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
					INDEX idx_tenants_status (status)
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

				`CREATE TABLE IF NOT EXISTS communities (
					id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
					tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					slug VARCHAR(64) NOT NULL,
					name VARCHAR(128) NOT NULL,
					locale VARCHAR(16) NOT NULL DEFAULT 'zh-CN',
					telegram_admin_sync_policy VARCHAR(32) NOT NULL DEFAULT 'sync_moderator',
					created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
					updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
					UNIQUE KEY uq_communities_tenant_slug (tenant_id, slug),
					INDEX idx_communities_tenant (tenant_id),
					CONSTRAINT fk_communities_tenant FOREIGN KEY (tenant_id) REFERENCES tenants(id)
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

				// 受管 Chat 全平台唯一防抢注（RFC §2.4）：telegram_chat_id 规范带符号 BIGINT 全局 UNIQUE。
				`CREATE TABLE IF NOT EXISTS managed_chats (
					id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
					tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					telegram_chat_id BIGINT NOT NULL,
					chat_type VARCHAR(24) NOT NULL DEFAULT 'channel',
					title VARCHAR(255) NOT NULL DEFAULT '',
					username VARCHAR(64) NULL,
					linked_chat_id BIGINT NULL,
					enabled BOOLEAN NOT NULL DEFAULT TRUE,
					verified_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
					created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
					updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
					UNIQUE KEY uq_managed_chats_tg_id (telegram_chat_id),
					INDEX idx_managed_chats_tenant_community (tenant_id, community_id),
					INDEX idx_managed_chats_username (username),
					CONSTRAINT fk_managed_chats_tenant FOREIGN KEY (tenant_id) REFERENCES tenants(id),
					CONSTRAINT fk_managed_chats_community FOREIGN KEY (community_id) REFERENCES communities(id)
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

				// 外部数据源引用（转发上游/公开监听源）：不占用资产唯一归属权，允许多租户各自引用。
				`CREATE TABLE IF NOT EXISTS external_source_chats (
					id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
					tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					telegram_chat_id BIGINT NULL,
					username VARCHAR(64) NULL,
					source_ref VARCHAR(255) NOT NULL,
					title VARCHAR(255) NOT NULL DEFAULT '',
					created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
					updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
					UNIQUE KEY uq_external_source_tenant_ref (tenant_id, community_id, source_ref(191)),
					INDEX idx_external_source_tenant_chat (tenant_id, telegram_chat_id),
					CONSTRAINT fk_external_source_tenant FOREIGN KEY (tenant_id) REFERENCES tenants(id),
					CONSTRAINT fk_external_source_community FOREIGN KEY (community_id) REFERENCES communities(id)
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

				// 存量频道标识归一化映射表（RFC §4.3.2）：记录 2.6.x 混合 channel_id 到规范 BIGINT / managed_chat_id 的清洗状态。
				`CREATE TABLE IF NOT EXISTS channel_id_migration_map (
					id BIGINT AUTO_INCREMENT PRIMARY KEY,
					tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					legacy_key VARCHAR(255) NOT NULL,
					username_alias VARCHAR(128) NOT NULL DEFAULT '',
					telegram_chat_id BIGINT NULL,
					managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
					status VARCHAR(24) NOT NULL DEFAULT 'unresolved',
					source VARCHAR(32) NOT NULL DEFAULT 'legacy_import',
					created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
					updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
					UNIQUE KEY uq_channel_mig_tenant_key (tenant_id, legacy_key(191)),
					INDEX idx_channel_mig_status (tenant_id, status)
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

				// 初始化默认自部署租户与默认社区（幂等）。
				fmt.Sprintf(`INSERT IGNORE INTO tenants (id, slug, name, status, default_locale, timezone)
					VALUES ('%s', '%s', 'Default Tenant', 'active', 'zh-CN', 'UTC')`,
					tenant.DefaultTenantID, tenant.DefaultTenantSlug),

				fmt.Sprintf(`INSERT IGNORE INTO communities (id, tenant_id, slug, name, locale, telegram_admin_sync_policy)
					VALUES ('%s', '%s', 'default', 'Default Community', 'zh-CN', 'sync_moderator')`,
					tenant.DefaultCommunityID, tenant.DefaultTenantID),
			},
			DownStatements: []string{
				"-- 回滚参考：仅在未投入生产数据的全新库中执行清理",
				"DELETE FROM communities WHERE tenant_id = '" + tenant.DefaultTenantID + "' AND id = '" + tenant.DefaultCommunityID + "'",
				"DELETE FROM tenants WHERE id = '" + tenant.DefaultTenantID + "'",
			},
		},
		{
			Version:     2,
			Name:        "p0_config_and_state_store",
			Description: "建立配置平面 tenant_configs、summary_watermarks 与共享 interactive_sessions 表（RFC §3.2）",
			UpStatements: []string{
				`CREATE TABLE IF NOT EXISTS tenant_configs (
					tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					namespace VARCHAR(64) NOT NULL,
					version BIGINT NOT NULL DEFAULT 1,
					payload JSON NOT NULL,
					updated_by VARCHAR(128) NOT NULL DEFAULT 'system',
					created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
					updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
					PRIMARY KEY (tenant_id, namespace),
					INDEX idx_tenant_configs_updated (tenant_id, updated_at),
					CONSTRAINT fk_tenant_configs_tenant FOREIGN KEY (tenant_id) REFERENCES tenants(id)
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

				`CREATE TABLE IF NOT EXISTS summary_watermarks (
					tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					channel_key VARCHAR(255) NOT NULL,
					telegram_chat_id BIGINT NULL,
					managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
					last_summary_at DATETIME(6) NOT NULL,
					updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
					PRIMARY KEY (tenant_id, channel_key(191)),
					INDEX idx_summary_watermarks_chat (tenant_id, telegram_chat_id),
					CONSTRAINT fk_summary_watermarks_tenant FOREIGN KEY (tenant_id) REFERENCES tenants(id)
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

				`CREATE TABLE IF NOT EXISTS interactive_sessions (
					id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
					tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					actor_id BIGINT NOT NULL,
					session_kind VARCHAR(32) NOT NULL,
					state_key VARCHAR(128) NOT NULL,
					payload JSON NOT NULL,
					expires_at DATETIME(6) NOT NULL,
					created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
					updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
					UNIQUE KEY uq_interactive_session_key (tenant_id, session_kind, actor_id, state_key),
					INDEX idx_interactive_session_expiry (expires_at),
					CONSTRAINT fk_interactive_sessions_tenant FOREIGN KEY (tenant_id) REFERENCES tenants(id)
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
			},
			DownStatements: []string{
				"-- 回滚参考：停止新配置平面写入后可保留表作为只读快照",
			},
		},
		{
			Version:     3,
			Name:        "p0_expand_high_risk_legacy_tables",
			Description: "按 Expand-Migrate-Contract 为高危存量表幂等扩展 tenant_id / community_id / telegram_chat_id 与租户前导索引（不锁表改大表主键）",
			UpFunc:      expandHighRiskLegacyTables,
			DownStatements: []string{
				"-- Expand 阶段向后兼容：2.6.x 与 3.0 读写双兼容，无需破坏性删列",
			},
		},
		{
			Version:     4,
			Name:        "p1_identity_rbac_and_invites",
			Description: "创建平台统一身份（platform_users / user_identities / auth_sessions / api_keys）、租户成员与内测邀请码表（RFC §2.5 / §14.1）",
			UpStatements: []string{
				`CREATE TABLE IF NOT EXISTS platform_users (
					id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
					username VARCHAR(64) NOT NULL UNIQUE,
					display_name VARCHAR(128) NOT NULL,
					status VARCHAR(24) NOT NULL DEFAULT 'active',
					locale VARCHAR(16) NOT NULL DEFAULT 'zh-CN',
					timezone VARCHAR(64) NOT NULL DEFAULT 'UTC',
					is_platform_owner BOOLEAN NOT NULL DEFAULT FALSE,
					mfa_enabled BOOLEAN NOT NULL DEFAULT FALSE,
					created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
					updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
					INDEX idx_platform_users_status (status)
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

				`CREATE TABLE IF NOT EXISTS user_identities (
					id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
					user_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					provider VARCHAR(32) NOT NULL,
					subject VARCHAR(191) NOT NULL,
					secret_hash VARCHAR(255) NOT NULL DEFAULT '',
					metadata JSON NULL,
					created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
					updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
					UNIQUE KEY uq_user_identities_provider_subject (provider, subject),
					INDEX idx_user_identities_user (user_id),
					CONSTRAINT fk_user_identities_user FOREIGN KEY (user_id) REFERENCES platform_users(id) ON DELETE CASCADE
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

				`CREATE TABLE IF NOT EXISTS auth_sessions (
					id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
					user_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					access_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL UNIQUE,
					refresh_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL UNIQUE,
					csrf_token CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					client_ip VARCHAR(64) NOT NULL DEFAULT '',
					user_agent VARCHAR(255) NOT NULL DEFAULT '',
					access_until DATETIME(6) NOT NULL,
					refresh_until DATETIME(6) NOT NULL,
					revoked_at DATETIME(6) NULL,
					created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
					INDEX idx_auth_sessions_user (user_id, revoked_at),
					INDEX idx_auth_sessions_expiry (refresh_until),
					CONSTRAINT fk_auth_sessions_user FOREIGN KEY (user_id) REFERENCES platform_users(id) ON DELETE CASCADE
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

				`CREATE TABLE IF NOT EXISTS api_keys (
					id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
					tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					user_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					name VARCHAR(128) NOT NULL,
					key_prefix VARCHAR(16) NOT NULL,
					key_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL UNIQUE,
					scopes JSON NOT NULL,
					allowed_ips JSON NULL,
					expires_at DATETIME(6) NULL,
					revoked_at DATETIME(6) NULL,
					last_used_at DATETIME(6) NULL,
					created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
					INDEX idx_api_keys_tenant (tenant_id, revoked_at),
					CONSTRAINT fk_api_keys_tenant FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE CASCADE,
					CONSTRAINT fk_api_keys_user FOREIGN KEY (user_id) REFERENCES platform_users(id) ON DELETE CASCADE
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

				`CREATE TABLE IF NOT EXISTS tenant_members (
					tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					user_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					role VARCHAR(32) NOT NULL DEFAULT 'member',
					status VARCHAR(24) NOT NULL DEFAULT 'active',
					created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
					updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
					PRIMARY KEY (tenant_id, user_id),
					INDEX idx_tenant_members_user (user_id, status),
					CONSTRAINT fk_tenant_members_tenant FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE CASCADE,
					CONSTRAINT fk_tenant_members_user FOREIGN KEY (user_id) REFERENCES platform_users(id) ON DELETE CASCADE
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

				`CREATE TABLE IF NOT EXISTS invite_codes (
					code VARCHAR(64) PRIMARY KEY,
					created_by CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
					max_uses INT NOT NULL DEFAULT 1,
					used_count INT NOT NULL DEFAULT 0,
					expires_at DATETIME(6) NULL,
					disabled BOOLEAN NOT NULL DEFAULT FALSE,
					created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6)
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
			},
			DownStatements: []string{
				"-- 回滚参考：停用 v1 认证后可保留表作为只读归档",
			},
		},
	}
}

// expandHighRiskLegacyTables 对 RFC §14.2 识别的全部高危存量表与核心业务表执行
// 非破坏性、幂等 Expand 阶段扩展（仅 ADD COLUMN / ADD INDEX，严禁 DROP TABLE 或大表改 PK）。
func expandHighRiskLegacyTables(ctx context.Context, conn *sql.Conn) error {
	tenantColDef := fmt.Sprintf(
		"CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '%s'",
		tenant.DefaultTenantID,
	)
	communityColDef := fmt.Sprintf(
		"CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '%s'",
		tenant.DefaultCommunityID,
	)
	managedChatColDef := "CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL"
	tgChatColDef := "BIGINT NULL"

	type colSpec struct {
		table  string
		column string
		def    string
	}
	type idxSpec struct {
		table   string
		name    string
		unique  bool
		columns string
	}

	columns := []colSpec{
		{"summaries", "tenant_id", tenantColDef},
		{"summaries", "community_id", communityColDef},
		{"summaries", "managed_chat_id", managedChatColDef},
		{"summaries", "telegram_chat_id", tgChatColDef},
		{"channel_profiles", "tenant_id", tenantColDef},
		{"channel_profiles", "community_id", communityColDef},
		{"channel_profiles", "managed_chat_id", managedChatColDef},
		{"channel_profiles", "telegram_chat_id", tgChatColDef},
		{"forwarded_messages", "tenant_id", tenantColDef},
		{"forwarded_messages", "community_id", communityColDef},
		{"forwarding_stats", "tenant_id", tenantColDef},
		{"poll_regenerations", "tenant_id", tenantColDef},
		{"poll_voters", "tenant_id", tenantColDef},
		{"submissions", "tenant_id", tenantColDef},
		{"submissions", "community_id", communityColDef},
		{"request_queue", "tenant_id", tenantColDef},
		{"notification_queue", "tenant_id", tenantColDef},
		{"system_audit_logs", "tenant_id", tenantColDef},
		{"image_assets", "tenant_id", tenantColDef},
		{"message_images", "tenant_id", tenantColDef},
		{"qa_comments", "tenant_id", tenantColDef},
		{"qa_comments", "community_id", communityColDef},
		{"qa_posts", "tenant_id", tenantColDef},
		{"qa_posts", "community_id", communityColDef},

		{"usage_quota", "tenant_id", tenantColDef},
		{"qa_message_reservations", "tenant_id", tenantColDef},
		{"qa_points", "tenant_id", tenantColDef},
		{"qa_checkins", "tenant_id", tenantColDef},
		{"qa_points_ledger", "tenant_id", tenantColDef},
		{"qa_daily_total", "tenant_id", tenantColDef},

		{"moderation_blacklist", "tenant_id", tenantColDef},
		{"moderation_whitelist", "tenant_id", tenantColDef},
		{"moderation_cases", "tenant_id", tenantColDef},
		{"moderation_cases", "community_id", communityColDef},
		{"moderation_deleted_cleanup_jobs", "tenant_id", tenantColDef},
		{"moderation_appeal_inputs", "tenant_id", tenantColDef},
		{"moderation_appeals", "tenant_id", tenantColDef},
		{"moderation_verification_assistants", "tenant_id", tenantColDef},
		{"moderation_verification_sessions", "tenant_id", tenantColDef},
		{"moderation_ai_samples", "tenant_id", tenantColDef},
		{"moderation_ai_learning_jobs", "tenant_id", tenantColDef},
		{"moderation_ai_rules", "tenant_id", tenantColDef},
		{"moderation_ai_rule_hits", "tenant_id", tenantColDef},
		{"moderation_ai_rule_feedback", "tenant_id", tenantColDef},
		{"moderation_ai_rule_scopes", "tenant_id", tenantColDef},

		{"wiki_channels", "tenant_id", tenantColDef},
		{"wiki_channels", "managed_chat_id", managedChatColDef},
		{"wiki_channels", "telegram_chat_id", tgChatColDef},
		{"wiki_channel_aliases", "tenant_id", tenantColDef},
		{"wiki_search_usage", "tenant_id", tenantColDef},
	}

	for _, c := range columns {
		if err := database.EnsureColumn(ctx, conn, c.table, c.column, c.def); err != nil {
			return fmt.Errorf("扩展列 %s.%s 失败: %w", c.table, c.column, err)
		}
	}

	indexes := []idxSpec{
		{"summaries", "idx_summaries_tenant_chat_created", false, "`tenant_id`, `telegram_chat_id`, `created_at`"},
		{"channel_profiles", "idx_channel_profiles_tenant_chat", false, "`tenant_id`, `telegram_chat_id`"},
		{"image_assets", "uq_image_assets_tenant_sha256", true, "`tenant_id`, `sha256`"},
		{"qa_comments", "idx_qa_comments_tenant_chat_root", false, "`tenant_id`, `chat_id`, `root_id`, `message_date`"},
		{"qa_posts", "uq_qa_posts_tenant_channel_post", true, "`tenant_id`, `channel_id`, `post_id`"},
		{"moderation_blacklist", "uq_moderation_blacklist_tenant_user", true, "`tenant_id`, `user_id`"},
		{"moderation_deleted_cleanup_jobs", "idx_mod_cleanup_tenant_bot_active", false, "`tenant_id`, `bot_id`, `active_key`"},
		{"moderation_appeal_inputs", "uq_mod_appeal_inputs_tenant_actor", true, "`tenant_id`, `actor_id`"},
		{"moderation_verification_assistants", "uq_mod_verify_assistants_tenant_user", true, "`tenant_id`, `username`"},
		{"moderation_cases", "uq_mod_cases_tenant_event", true, "`tenant_id`, `event_key`"},
		{"moderation_appeals", "idx_mod_appeals_tenant_active", false, "`tenant_id`, `active_key`"},
		{"moderation_ai_samples", "uq_mod_ai_samples_tenant_idem", true, "`tenant_id`, `idempotency_key`"},
		{"moderation_ai_rules", "uq_mod_ai_rules_tenant_key", true, "`tenant_id`, `rule_key`"},
		{"wiki_channels", "idx_wiki_channels_tenant_chat", false, "`tenant_id`, `telegram_chat_id`"},
		{"wiki_channel_aliases", "uq_wiki_aliases_tenant_alias", true, "`tenant_id`, `alias`(191)"},
		{"wiki_search_usage", "uq_wiki_search_usage_tenant_day_provider", true, "`tenant_id`, `day`, `provider`"},
	}

	for _, idx := range indexes {
		if err := database.EnsureIndex(ctx, conn, idx.table, idx.name, idx.unique, idx.columns); err != nil {
			return fmt.Errorf("创建索引 %s.%s 失败: %w", idx.table, idx.name, err)
		}
	}
	return nil
}
