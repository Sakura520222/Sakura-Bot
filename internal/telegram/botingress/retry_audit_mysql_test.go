// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"database/sql"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/audit"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestMySQLWebhookRetryStoresMatchingTraceInAudit(t *testing.T) {
	withMySQLIngress(t, func(t *testing.T, raw *sql.DB, dialect database.Dialect) {
		ctx := t.Context()
		platform := database.NewPlatformDB(raw)
		now := time.Now()
		runtime := &Runtime{db: platform, account: "main", botID: 782, dialect: dialect, now: func() time.Time { return now }}
		actor := database.NewUUIDv7Hex()
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		exec := func(q string, args ...any) {
			t.Helper()
			_, err := raw.ExecContext(ctx, q, args...)
			must(err)
		}
		for id, status := range map[int64]string{1: "failed", 2: "unknown", 3: "failed"} {
			payload := "{}"
			if id == 3 {
				payload = ""
			}
			exec(`INSERT INTO telegram_webhook_inbox(account_id,bot_id,update_id,tenant_id,
				partition_key,kind,payload,status,attempts,available_at,created_at)
				VALUES('main',782,?,?,'user:10','picker',?,?,10,?,?)`, id, tenant.DefaultTenantID, payload, status, now.UnixMilli(), now.UnixMilli())
		}
		issues, err := runtime.RecentIssues(ctx)
		must(err)
		if len(issues) != 3 || !issues[2].Retryable || issues[1].Retryable || issues[0].Retryable {
			t.Fatalf("incorrect retryability in the queue: %+v", issues)
		}
		exec(`CREATE TRIGGER fixture_reject_retry_audit BEFORE INSERT ON audit_events FOR EACH ROW
			SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='audit write failed'`)
		if ok, err := runtime.RetryFailedAudited(ctx, 1, actor); err == nil || ok {
			t.Fatalf("retry committed without its audit: %t, %v", ok, err)
		}
		assertReceipt := func(id int64, want string, wantAttempts int) {
			t.Helper()
			var status string
			var attempts int
			must(raw.QueryRowContext(ctx, `SELECT status,attempts FROM telegram_webhook_inbox
				WHERE tenant_id=? AND account_id='main' AND bot_id=782 AND update_id=?`, tenant.DefaultTenantID, id).Scan(&status, &attempts))
			if status != want || attempts != wantAttempts {
				t.Fatalf("receipt %d status=%s attempts=%d", id, status, attempts)
			}
		}
		assertReceipt(1, "failed", 10)
		exec("DROP TRIGGER fixture_reject_retry_audit")
		if ok, err := runtime.RetryFailedAudited(ctx, 1, actor); err != nil || !ok {
			t.Fatalf("retry did not commit: %t, %v", ok, err)
		}
		for _, id := range []int64{1, 2, 3} {
			if ok, err := runtime.RetryFailedAudited(ctx, id, actor); err != nil || ok {
				t.Fatalf("unavailable receipt %d was replayed: %t, %v", id, ok, err)
			}
		}
		assertReceipt(1, "pending", 0)
		assertReceipt(2, "unknown", 10)
		assertReceipt(3, "failed", 10)
		page, err := audit.ListPlatform(ctx, platform, "")
		must(err)
		if len(page.Items) != 1 || page.Items[0].Action != "telegram.webhook.retry" || page.Items[0].Actor != actor ||
			page.Items[0].Target != issues[2].TraceID || !page.Items[0].Success {
			t.Fatalf("audit did not match the replayed receipt: %+v", page.Items)
		}
	})
}
