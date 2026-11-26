package store

import "github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"

// Updates themselves use the V11 inbox and its existing per-account receipts.
func qaWebhookConsumerMigration() database.Migration {
	return database.Migration{Version: 43, Name: "shared_original_qa_transport", Description: "原 QA Bot 的传输模式与独立 Webhook 消费者", UpStatements: []string{
		`CREATE TABLE IF NOT EXISTS telegram_qa_transports (bot_id BIGINT PRIMARY KEY, mode VARCHAR(12) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,updated_at BIGINT NOT NULL) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
	}}
}
