// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

// Package store 提供 Tenant / Community / ManagedChat 的持久化仓储与 P0 版本化数据库迁移。
package store

import (
	"context"
	"database/sql"
	"errors"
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
		{
			Version:     5,
			Name:        "p2_billing_plans_and_byok",
			Description: "创建 P2 商业化闭环核心表：plans、tenant_subscriptions、billing_accounts、billing_exposures、model_prices、ai_usage_records、usage_ledger、payment_orders 与 ai_byok_credentials（RFC §8.4 / §8.5 / §14.1）",
			UpStatements: []string{
				`CREATE TABLE IF NOT EXISTS plans (
					code VARCHAR(32) PRIMARY KEY,
					name VARCHAR(64) NOT NULL,
					monthly_price_micros BIGINT NOT NULL DEFAULT 0,
					monthly_grant_micros BIGINT NOT NULL DEFAULT 0,
					grace_period_days INT NOT NULL DEFAULT 7,
					entitlements JSON NOT NULL,
					active BOOLEAN NOT NULL DEFAULT TRUE,
					created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
					updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6)
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

				`CREATE TABLE IF NOT EXISTS tenant_subscriptions (
					tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
					plan_code VARCHAR(32) NOT NULL DEFAULT 'free',
					status VARCHAR(32) NOT NULL DEFAULT 'active',
					current_period_start DATETIME(6) NOT NULL,
					current_period_end DATETIME(6) NULL,
					grace_until DATETIME(6) NULL,
					updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
					INDEX idx_tenant_subscriptions_status (status, grace_until),
					CONSTRAINT fk_tenant_subscriptions_tenant FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE CASCADE,
					CONSTRAINT fk_tenant_subscriptions_plan FOREIGN KEY (plan_code) REFERENCES plans(code)
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

				`CREATE TABLE IF NOT EXISTS billing_accounts (
					tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
					available_balance_micros BIGINT NOT NULL DEFAULT 0,
					reserved_exposure_micros BIGINT NOT NULL DEFAULT 0,
					credit_limit_micros BIGINT NOT NULL DEFAULT 0,
					credit_tier VARCHAR(24) NOT NULL DEFAULT 'prepaid',
					max_inflight_platform INT NOT NULL DEFAULT 4,
					ai_enabled BOOLEAN NOT NULL DEFAULT FALSE,
					auto_topup_enabled BOOLEAN NOT NULL DEFAULT FALSE,
					auto_topup_threshold_micros BIGINT NOT NULL DEFAULT 0,
					auto_topup_amount_micros BIGINT NOT NULL DEFAULT 0,
					low_balance_alert_micros BIGINT NOT NULL DEFAULT 1000000,
					updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
					CONSTRAINT fk_billing_accounts_tenant FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE CASCADE
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

				`CREATE TABLE IF NOT EXISTS billing_exposures (
					id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
					tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					idempotency_key VARCHAR(128) NOT NULL,
					model VARCHAR(128) NOT NULL DEFAULT '',
					reserved_micros BIGINT NOT NULL DEFAULT 0,
					status VARCHAR(24) NOT NULL DEFAULT 'open',
					expires_at DATETIME(6) NOT NULL,
					created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
					updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
					UNIQUE KEY uq_billing_exposures_tenant_idem (tenant_id, idempotency_key),
					INDEX idx_billing_exposures_tenant_status (tenant_id, status, expires_at),
					CONSTRAINT fk_billing_exposures_tenant FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE CASCADE
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

				`CREATE TABLE IF NOT EXISTS model_prices (
					id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
					provider VARCHAR(64) NOT NULL,
					model VARCHAR(128) NOT NULL,
					price_version VARCHAR(32) NOT NULL,
					input_micros_per_1m BIGINT NOT NULL DEFAULT 0,
					output_micros_per_1m BIGINT NOT NULL DEFAULT 0,
					cache_read_micros_per_1m BIGINT NOT NULL DEFAULT 0,
					cache_write_micros_per_1m BIGINT NOT NULL DEFAULT 0,
					reasoning_micros_per_1m BIGINT NOT NULL DEFAULT 0,
					min_reserve_micros BIGINT NOT NULL DEFAULT 5000,
					context_window INT NOT NULL DEFAULT 128000,
					active BOOLEAN NOT NULL DEFAULT TRUE,
					created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
					UNIQUE KEY uq_model_prices_version (provider, model, price_version),
					INDEX idx_model_prices_active (model, active)
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

				`CREATE TABLE IF NOT EXISTS ai_usage_records (
					id BIGINT AUTO_INCREMENT PRIMARY KEY,
					public_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL UNIQUE,
					tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',
					actor_user_id VARCHAR(64) NOT NULL DEFAULT '',
					feature_code VARCHAR(64) NOT NULL DEFAULT '',
					idempotency_key VARCHAR(128) NOT NULL,
					billing_mode VARCHAR(16) NOT NULL DEFAULT 'platform',
					provider VARCHAR(64) NOT NULL DEFAULT '',
					model VARCHAR(128) NOT NULL DEFAULT '',
					usage_source VARCHAR(32) NOT NULL DEFAULT 'provider_reported',
					input_tokens INT NOT NULL DEFAULT 0,
					output_tokens INT NOT NULL DEFAULT 0,
					cache_read_tokens INT NOT NULL DEFAULT 0,
					cache_write_tokens INT NOT NULL DEFAULT 0,
					reasoning_tokens INT NOT NULL DEFAULT 0,
					image_tokens INT NOT NULL DEFAULT 0,
					audio_tokens INT NOT NULL DEFAULT 0,
					price_version VARCHAR(32) NOT NULL DEFAULT '',
					total_cost_micros BIGINT NOT NULL DEFAULT 0,
					settlement_status VARCHAR(24) NOT NULL DEFAULT 'settled',
					created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
					UNIQUE KEY uq_ai_usage_tenant_idem (tenant_id, idempotency_key),
					INDEX idx_ai_usage_tenant_created (tenant_id, created_at),
					INDEX idx_ai_usage_tenant_feature (tenant_id, feature_code, created_at),
					CONSTRAINT fk_ai_usage_records_tenant FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE CASCADE
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

				`CREATE TABLE IF NOT EXISTS usage_ledger (
					id BIGINT AUTO_INCREMENT PRIMARY KEY,
					public_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL UNIQUE,
					tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					entry_type VARCHAR(32) NOT NULL,
					amount_micros BIGINT NOT NULL,
					balance_after_micros BIGINT NOT NULL,
					idempotency_key VARCHAR(128) NOT NULL,
					reference_id VARCHAR(64) NOT NULL DEFAULT '',
					note VARCHAR(255) NOT NULL DEFAULT '',
					created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
					UNIQUE KEY uq_usage_ledger_tenant_idem (tenant_id, idempotency_key),
					INDEX idx_usage_ledger_tenant_created (tenant_id, created_at),
					CONSTRAINT fk_usage_ledger_tenant FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE CASCADE
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

				`CREATE TABLE IF NOT EXISTS payment_orders (
					id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
					tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					provider VARCHAR(32) NOT NULL,
					external_order_id VARCHAR(128) NOT NULL,
					external_event_id VARCHAR(128) NOT NULL DEFAULT '',
					amount_micros BIGINT NOT NULL DEFAULT 0,
					currency VARCHAR(16) NOT NULL DEFAULT 'USD',
					credits_micros BIGINT NOT NULL DEFAULT 0,
					status VARCHAR(24) NOT NULL DEFAULT 'pending',
					created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
					updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
					UNIQUE KEY uq_payment_orders_provider_ext (provider, external_order_id),
					INDEX idx_payment_orders_tenant_created (tenant_id, created_at),
					CONSTRAINT fk_payment_orders_tenant FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE CASCADE
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

				`CREATE TABLE IF NOT EXISTS ai_byok_credentials (
					id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
					tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					name VARCHAR(64) NOT NULL,
					provider VARCHAR(64) NOT NULL DEFAULT 'openai_compatible',
					base_url VARCHAR(512) NOT NULL,
					encrypted_api_key TEXT NOT NULL,
					key_hint VARCHAR(32) NOT NULL DEFAULT '',
					context_window INT NOT NULL DEFAULT 128000,
					enabled BOOLEAN NOT NULL DEFAULT TRUE,
					created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
					updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
					UNIQUE KEY uq_byok_tenant_name (tenant_id, name),
					INDEX idx_byok_tenant_enabled (tenant_id, enabled),
					CONSTRAINT fk_byok_credentials_tenant FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE CASCADE
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

				// 种子化默认 4 档套餐（RFC §8.5：全档位支持 BYOK 与无单次 Token 硬截断）。
				`INSERT IGNORE INTO plans (code, name, monthly_price_micros, monthly_grant_micros, grace_period_days, entitlements, active) VALUES
					('free', 'Free', 0, 1000000, 7, '{"max_communities":1,"max_managed_chats":3,"max_members":2,"max_userbots":0,"custom_bot":false,"edge_relay":false,"max_forwarding_rules":3,"max_workflows":2,"max_wiki_spaces":1,"custom_domain":false,"storage_mb":512,"retention_days":30}', TRUE),
					('pro', 'Pro', 9900000, 5000000, 7, '{"max_communities":5,"max_managed_chats":20,"max_members":5,"max_userbots":1,"custom_bot":true,"edge_relay":true,"max_forwarding_rules":30,"max_workflows":20,"max_wiki_spaces":5,"custom_domain":true,"storage_mb":10240,"retention_days":180}', TRUE),
					('team', 'Team', 29900000, 20000000, 7, '{"max_communities":20,"max_managed_chats":100,"max_members":25,"max_userbots":5,"custom_bot":true,"edge_relay":true,"max_forwarding_rules":200,"max_workflows":100,"max_wiki_spaces":20,"custom_domain":true,"storage_mb":51200,"retention_days":365}', TRUE),
					('enterprise', 'Enterprise', 99000000, 100000000, 14, '{"max_communities":200,"max_managed_chats":1000,"max_members":200,"max_userbots":50,"custom_bot":true,"edge_relay":true,"max_forwarding_rules":2000,"max_workflows":1000,"max_wiki_spaces":200,"custom_domain":true,"storage_mb":512000,"retention_days":1095}', TRUE)`,
			},
			DownStatements: []string{
				"-- 回滚参考：商业化表为增量新增，停用计费功能后保留为只读历史审计快照",
			},
		},
		{
			Version:     6,
			Name:        "chat_bind_receipts",
			Description: "保存 Bot-First 绑定令牌摘要和 Telegram 选群回执",
			UpStatements: []string{
				`CREATE TABLE IF NOT EXISTS chat_bind_challenges (
					challenge_hash BINARY(32) PRIMARY KEY,
					tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					actor_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					bot_id BIGINT NOT NULL,
					picker_id INT NOT NULL,
					telegram_user_id BIGINT NULL,
					telegram_chat_id BIGINT NULL,
					is_channel BOOLEAN NOT NULL DEFAULT FALSE,
					managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
					expires_at DATETIME(6) NOT NULL,
					UNIQUE KEY uq_chat_bind_picker (bot_id, picker_id),
					INDEX idx_chat_bind_tenant_expiry (tenant_id, expires_at),
					CONSTRAINT fk_chat_bind_tenant FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE CASCADE,
					CONSTRAINT fk_chat_bind_community FOREIGN KEY (community_id) REFERENCES communities(id) ON DELETE CASCADE
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
			},
		},
		{
			Version:     7,
			Name:        "private_knowledge_archive",
			Description: "受管频道私有消息归档与单调变更游标",
			UpStatements: []string{
				`CREATE TABLE IF NOT EXISTS private_knowledge_archives (
					tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					enabled BOOLEAN NOT NULL,
					enabled_since BIGINT NOT NULL,
					revision BIGINT NOT NULL DEFAULT 0,
					PRIMARY KEY (tenant_id, community_id, managed_chat_id),
					CONSTRAINT fk_knowledge_archive_chat FOREIGN KEY (managed_chat_id) REFERENCES managed_chats(id) ON DELETE CASCADE
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
				`CREATE TABLE IF NOT EXISTS private_knowledge_sources (
					tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
					telegram_message_id BIGINT NOT NULL,
					telegram_pts BIGINT NOT NULL,
					revision BIGINT NOT NULL,
					published_at BIGINT NOT NULL,
					deleted BOOLEAN NOT NULL,
					content TEXT NOT NULL,
					PRIMARY KEY (tenant_id, community_id, managed_chat_id, telegram_message_id),
					KEY idx_knowledge_sources_cursor (tenant_id, community_id, managed_chat_id, revision, telegram_message_id),
					CONSTRAINT fk_knowledge_source_archive FOREIGN KEY (tenant_id, community_id, managed_chat_id)
						REFERENCES private_knowledge_archives(tenant_id, community_id, managed_chat_id) ON DELETE CASCADE
				) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
			},
		},
		{
			Version: 8, Name: "private_archive_index_jobs",
			Description: "Per-chat opt-in embedding jobs, version cursors and revocation cleanup",
			// An index job must survive deletion of its source chat to purge the independent vector store.
			UpStatements: []string{`CREATE TABLE IF NOT EXISTS private_archive_indexes (
				id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
				tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				active_marker TINYINT NULL,
				model_id VARCHAR(128) NOT NULL,
				dimension INT NOT NULL,
				credential_id VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				cursor_revision BIGINT NOT NULL DEFAULT 0,
				cursor_message_id BIGINT NOT NULL DEFAULT 0,
				available_at BIGINT NOT NULL DEFAULT 0,
				lease_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',
				failures INT NOT NULL DEFAULT 0,
				UNIQUE KEY uq_private_archive_active (tenant_id, community_id, managed_chat_id, active_marker),
				KEY idx_private_archive_due (available_at, id)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`},
		},
		{
			Version: 9, Name: "payment_event_receipts",
			Description: "支付渠道事件在全平台的唯一核销回执",
			UpStatements: []string{`CREATE TABLE IF NOT EXISTS payment_event_receipts (
				provider VARCHAR(32) NOT NULL,
				event_id VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				order_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				PRIMARY KEY (provider, event_id),
				INDEX idx_payment_receipts_tenant_order (tenant_id, order_id),
				CONSTRAINT fk_payment_receipt_order FOREIGN KEY (order_id) REFERENCES payment_orders(id) ON DELETE CASCADE
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`},
		},
		inferenceSettlementMigration(),
		{
			Version: 11, Name: "telegram_webhook_inbox",
			Description: "主 Bot 入站去重、可恢复分发及归档双协议版本记录",
			UpStatements: []string{`CREATE TABLE IF NOT EXISTS telegram_webhook_inbox (
				account_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				bot_id BIGINT NOT NULL, update_id BIGINT NOT NULL,
				tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',
				kind VARCHAR(24) NOT NULL, payload MEDIUMTEXT NOT NULL,
				partition_key VARCHAR(96) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				status VARCHAR(24) NOT NULL DEFAULT 'pending', attempts INT NOT NULL DEFAULT 0,
				lease_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',
				available_at BIGINT NOT NULL, created_at BIGINT NOT NULL,
				PRIMARY KEY (account_id,bot_id,update_id),
				KEY idx_webhook_due (account_id,bot_id,status,available_at,update_id),
				KEY idx_webhook_partition (account_id,bot_id,partition_key,update_id,status),
				KEY idx_webhook_retention (created_at)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
				`CREATE TABLE IF NOT EXISTS telegram_webhook_send_limits (
				account_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, bot_id BIGINT NOT NULL,
				bucket_key VARCHAR(100) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				next_ms BIGINT NOT NULL DEFAULT 0, cooldown_until BIGINT NOT NULL DEFAULT 0,
				PRIMARY KEY (account_id,bot_id,bucket_key), KEY idx_send_limit_cleanup (next_ms)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
				`CREATE TABLE IF NOT EXISTS telegram_webhook_partitions (
				account_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, bot_id BIGINT NOT NULL,
				partition_key VARCHAR(96) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				lease_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',
				lease_until BIGINT NOT NULL DEFAULT 0,
				PRIMARY KEY (account_id,bot_id,partition_key), KEY idx_webhook_partition_expiry (lease_until)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
				`CREATE TABLE IF NOT EXISTS private_knowledge_source_clocks (
				tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				managed_chat_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				telegram_message_id BIGINT NOT NULL, changed_at BIGINT NOT NULL, bot_update_id BIGINT NOT NULL,
				PRIMARY KEY (tenant_id,community_id,managed_chat_id,telegram_message_id),
				CONSTRAINT fk_private_source_clock FOREIGN KEY (tenant_id,community_id,managed_chat_id,telegram_message_id)
				 REFERENCES private_knowledge_sources(tenant_id,community_id,managed_chat_id,telegram_message_id) ON DELETE CASCADE
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`},
		},
		teamMigration(),
		managedGuardMigration(),
		channelAIMigration(),
		customBotMigration(),
		prepaidPlanMigration(),
		managedDistributionMigration(),
		sharedKnowledgeMigration(),
		mediaStorageMigration(),
		automationMigration(),
		hostedUserBotMigration(),
		agentRuntimeMigration(),
		tenantLifecycleMigration(),
		externalAPIMigration(),
		edgeRelayMigration(),
		recurringBillingMigration(),
		hostedAssistantMigration(),
		runtimeHistoryMigration(),
		inPlaceIngressMigration(),
		publicRegistrationMigration(),
		smartDistributionMigration(),
		breakGlassMigration(),
		channelBackfillMigration(),
		wikiSpacesMigration(),
		wikiBuildMigration(),
		wikiDomainMigration(),
		roleGrantsMigration(),
		qaTenantBillingMigration(),
		workflowSignalsMigration(),
		guardStateMigration(),
		modelPriceSavesMigration(),
		hostedWikiRuntimeMigration(),
		qaWebhookConsumerMigration(),
		nativeMainWebhookMigration(),
		qaWebhookReplicaMigration(),
		mainWebhookHandoverMigration(),
		wikiSpaceGraphMigration(),
		forwardingReconciliationMigration(),
		forwardingTargetReconciliationMigration(),
		forwardingHistoryReconciliationMigration(),
		externalDistributionMigration(),
		forwardingMediaMigration(),
		reconciliationWakeMigration(),
		edgeForwardingMigration(),
		forwardRuleFiltersMigration(),
		forwardSourceHashMigration(),
		forwardDeliveryReviewMigration(),
		forwardUsageNoticeMigration(),
		workflowArchiveMigration(),
		operationsScrapeMigration(),
		runtimeObservabilityMigration(),
		paddleCheckoutMigration(),
		paddleAdjustmentMigration(),
		starsCheckoutMigration(),
		starsHistoryMigration(),
		activityReportMigration(),
		scheduledPublicationMigration(),
		submissionReviewMigration(),
		distributionRuleEditMigration(),
		managedAppealMigration(),
		chatTakeoverMigration(),
		detachTakeoverNoticesMigration(),
		stripeCheckoutMigration(),
		deletedMemberScanMigration(),
		deletedMemberRemovalMigration(),
		forwardingMutationOrderMigration(),
		paymentRetirementMigration(),
		assistantReplyPartsMigration(),
		assistantReplyBillingMigration(),
		operationAuditMigration(),
		retiredPaymentRefsMigration(),
		workflowKeyAuthorizationMigration(),
		channelIndexEnrollmentMigration(),
		channelIndexProjectionMigration(),
		channelIndexMembershipMigration(),
		channelIndexHistoryProvenanceMigration(),
		edgeIndexHistoryPinsMigration(),
	}
}

// ExpandHighRiskLegacyTables 在全部子系统建表完成后重新收敛执行 V3 的 Expand 扩列。
//
// 版本化迁移在启动早期执行，而 Wiki、Guard 与 QA 计费表由各子系统稍后才建（QA 表甚至由另一个进程创建）：
// 全新安装时这些表在 V3 执行的瞬间尚不存在，EnsureColumn 会跳过它们，而 V3 仍被记为已应用，
// 于是同一份代码在全新安装与存量升级上得到不同的表结构（前者永久缺少 tenant_id）。
// 本函数与 V3 共用同一份扩列清单，幂等且允许多实例并发执行，用于在每次启动时把结构收敛到一致。
func ExpandHighRiskLegacyTables(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return errors.New("数据库连接池不能为空")
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("获取扩列数据库连接失败: %w", err)
	}
	defer conn.Close() //nolint:errcheck // 归还池连接
	return expandHighRiskLegacyTables(ctx, conn)
}

// ExpandLegacyOnConnection lets the original Wiki bootstrap reuse its
// dedicated schema-lock connection when tables appeared after migration V3.
func ExpandLegacyOnConnection(ctx context.Context, conn *sql.Conn) error {
	return expandHighRiskLegacyTables(ctx, conn)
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
