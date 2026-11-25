// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/go-sql-driver/mysql"
)

func TestMySQLHostedQuotaAndPaymentReplay(t *testing.T) {
	dsn := os.Getenv("MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("MYSQL_TEST_DSN is not configured")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DBName = ""
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := "sakura_wallet_test_" + database.NewUUIDv7Hex()
	if _, err := admin.Exec("CREATE DATABASE " + name + " CHARACTER SET utf8mb4"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.Exec("DROP DATABASE " + name); err != nil {
			t.Error(err)
		}
	}()
	cfg.DBName = name
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(8)
	migrations := tenantstore.P0Migrations()
	legacyCall := database.NewUUIDv7Hex()
	for _, ms := range [][]database.Migration{migrations[:7], migrations[:9], migrations, migrations} {
		runner, err := database.NewMigrationRunner(ms...)
		if err != nil {
			t.Fatal(err)
		}
		runner.LockName = name
		if _, err := runner.Apply(t.Context(), db); err != nil {
			t.Fatal(err)
		}
		if len(ms) == 9 {
			if _, err := db.Exec(`INSERT INTO billing_exposures (id,tenant_id,idempotency_key,model,status,expires_at)
				VALUES(?,?,'completion:old','old-model','expired','2020-01-01')`, legacyCall, tenant.DefaultTenantID); err != nil {
				t.Fatal(err)
			}
		}
	}
	pdb := database.NewPlatformDB(db)
	svc := NewService(pdb, database.DialectMySQL)
	ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: tenant.DefaultTenantID})
	if err := svc.RecoverInference(ctx); err != nil {
		t.Fatal(err)
	}
	legacy, err := svc.readCall(ctx, legacyCall)
	if err != nil || legacy.state != "review" || legacy.hasPrice {
		t.Fatalf("legacy call state %+v %v", legacy, err)
	}

	// Race independent transactions for the last free-plan slots.
	var wg sync.WaitGroup
	binds := make(chan error, 12)
	for i := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			binds <- pdb.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
				if err := svc.AdmitManagedChat(ctx, tx); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `INSERT INTO managed_chats (id, tenant_id, community_id, telegram_chat_id, chat_type)
					VALUES (?, ?, ?, ?, 'channel')`, database.NewUUIDv7Hex(), tenant.DefaultTenantID, tenant.DefaultCommunityID, -1000000001000-int64(i))
				return err
			})
		}()
	}
	wg.Wait()
	close(binds)
	admitted := 0
	for err := range binds {
		if err == nil {
			admitted++
		} else if !errors.Is(err, ErrEntitlementExceeded) {
			t.Fatal(err)
		}
	}
	if admitted != DefaultPlans()[0].Entitlements.MaxManagedChats {
		t.Fatalf("admitted %d", admitted)
	}
	// A paid plan in grace allows additional assets. At expiry the same writes become read-only.
	now := time.Now().UTC()
	end := now.Add(-time.Hour)
	if _, err := svc.UpsertSubscription(ctx, "pro", now.Add(-31*24*time.Hour), &end); err != nil {
		t.Fatal(err)
	}
	check := func(tx *database.TenantTx) error { return svc.AdmitManagedChat(ctx, tx) }
	if err := pdb.Scoped().WithTenantTx(ctx, nil, check); err != nil {
		t.Fatal(err)
	}
	svc.nowFn = func() time.Time { return now.Add(8 * 24 * time.Hour) }
	if err := pdb.Scoped().WithTenantTx(ctx, nil, check); !errors.Is(err, ErrSubscriptionReadOnly) {
		t.Fatal(err)
	}

	router := NewPaymentRouter(svc)
	p := NewHMACPaymentProvider("relay", "test-secret")
	router.Register(p)
	if _, err := router.RecordOrder(ctx, p.Name(), "invoice", 5_000_000); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"external_order_id":"invoice","external_event_id":"evt1","amount_micros":5000000,"currency":"USD"}`)
	results := make(chan error, 12)
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := router.HandleWebhook(context.Background(), p.Name(), body, p.ComputeSignature(body))
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
	acc, err := svc.GetAccount(ctx)
	if err != nil || acc.AvailableBalanceMicros != 5_000_000 {
		t.Fatalf("balance %+v: %v", acc, err)
	}
	t.Run("prepaid terms", func(t *testing.T) {
		customer, _, err := tenantstore.NewRepository(pdb).CreateTenant(t.Context(), "prepaid", "Plan buyer", "", "")
		if err != nil {
			t.Fatal(err)
		}
		verifyPrepaidTerms(t, tenant.WithContext(t.Context(), tenant.Context{TenantID: customer.ID}), svc)
	})
	t.Run("priced concurrent inference", func(t *testing.T) { verifyMySQLInference(t, ctx, svc) })
	t.Run("concurrent financial review", func(t *testing.T) {
		decision := ReviewDecision{Action: "waive", EvidenceRef: "old-provider-case"}
		var wg sync.WaitGroup
		errors := make(chan error, 8)
		for range cap(errors) {
			wg.Add(1)
			go func() { defer wg.Done(); errors <- svc.ResolveInference(ctx, legacyCall, "owner", decision) }()
		}
		wg.Wait()
		close(errors)
		for err := range errors {
			if err != nil {
				t.Fatal(err)
			}
		}
		if c, err := svc.readCall(ctx, legacyCall); err != nil || c.state != "voided" {
			t.Fatal(c, err)
		}
	})
}
