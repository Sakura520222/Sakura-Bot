package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

func inferenceSettlementMigration() database.Migration {
	return database.Migration{
		Version: 10, Name: "inference_settlement_recovery", Description: "推理请求的发送、结算与财务对账记录",
		UpStatements: []string{
			`CREATE TABLE IF NOT EXISTS billing_inference_calls (
				id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
				tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
				actor_id VARCHAR(64) NOT NULL DEFAULT '', billing_mode VARCHAR(16) NOT NULL,
				provider VARCHAR(64) NOT NULL, model VARCHAR(128) NOT NULL,
				price_json JSON NULL, usage_json JSON NULL,
				state VARCHAR(16) NOT NULL, evidence_ref VARCHAR(128) NOT NULL DEFAULT '',
				resolved_by VARCHAR(64) NOT NULL DEFAULT '', decision VARCHAR(16) NOT NULL DEFAULT '',
				retry_at DATETIME(6) NOT NULL, created_at DATETIME(6) NOT NULL, updated_at DATETIME(6) NOT NULL,
				KEY idx_inference_retry (state,retry_at,id), KEY idx_inference_tenant (tenant_id,id),
				CONSTRAINT fk_inference_exposure FOREIGN KEY(id) REFERENCES billing_exposures(id) ON DELETE CASCADE
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
			`INSERT INTO billing_inference_calls (id,tenant_id,actor_id,billing_mode,provider,model,state,retry_at,created_at,updated_at)
			 SELECT e.id,e.tenant_id,'',CASE WHEN e.reserved_micros>0 THEN 'platform' ELSE 'byok' END,
			        CASE WHEN e.reserved_micros>0 THEN 'platform' ELSE 'byok' END,e.model,'sending',e.expires_at,e.created_at,UTC_TIMESTAMP(6)
			 FROM billing_exposures e WHERE e.idempotency_key LIKE 'completion:%' AND e.status IN ('open','expired')
			   AND NOT EXISTS (SELECT 1 FROM ai_usage_records u WHERE u.tenant_id=e.tenant_id AND u.idempotency_key=e.idempotency_key)
			   AND NOT EXISTS (SELECT 1 FROM billing_inference_calls c WHERE c.tenant_id=e.tenant_id AND c.id=e.id)`,
		},
	}
}
