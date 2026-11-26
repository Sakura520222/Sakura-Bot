package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

// The empty save_key locks publication for one model. Other keys are
// immutable request receipts, including successful saves that changed no rates.
func modelPriceSavesMigration() database.Migration {
	return database.Migration{Version: 41, Name: "platform_model_price_saves", Description: "为模型价格快照保存提供并发控制与幂等回执", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS model_price_saves (
 provider VARCHAR(64) NOT NULL,model VARCHAR(128) COLLATE utf8mb4_bin NOT NULL,save_key VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 snapshot_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
 PRIMARY KEY(provider,model,save_key),
 FOREIGN KEY(snapshot_id) REFERENCES model_prices(id)
 ) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
	}}
}
