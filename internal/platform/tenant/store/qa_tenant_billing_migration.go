package store

import (
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/qaaccount"
)

func qaTenantBillingMigration() database.Migration {
	return database.Migration{Version: 38, Name: "qa_tenant_billing", Description: "租户和社区的 QA 钱包、预约、签到、增量双写与回填游标", UpStatements: qaaccount.Statements(), UpFunc: qaaccount.InstallBridge}
}
