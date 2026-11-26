package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func smartDistributionMigration() database.Migration {
	return database.Migration{Version: 31, Name: "smart_distribution", Description: "频道改写模型授权与逐版本投递回执", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS forward_smart_policies (
		rule_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
		tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		policy_json TEXT NOT NULL, KEY idx_smart_policy_tenant(tenant_id),
		FOREIGN KEY(rule_id) REFERENCES forwarding_rules(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		`CREATE TABLE IF NOT EXISTS forward_smart_versions (
		billing_key VARCHAR(112) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
		mapping_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		rule_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		policy_hash CHAR(64) NOT NULL,utc_day BIGINT NOT NULL,state VARCHAR(32) NOT NULL,output_text TEXT NOT NULL,
		KEY idx_smart_day(tenant_id,rule_id,utc_day),
		KEY idx_smart_mapping(tenant_id,rule_id,mapping_id),
		FOREIGN KEY(mapping_id) REFERENCES forward_message_mappings(id) ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
	}}
}
