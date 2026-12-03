// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/go-sql-driver/mysql"
)

func TestMySQLLowBalanceAdmissionAcrossIndependentPools(t *testing.T) {
	withBillingMySQL(t, func(primary *database.PlatformDB) {
		ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: tenant.DefaultTenantID})
		var schema string
		if err := primary.Raw().QueryRowContext(ctx, "SELECT DATABASE()").Scan(&schema); err != nil || schema == "" {
			t.Fatalf("identify isolated billing fixture: %v", err)
		}
		cfg, err := mysql.ParseDSN(os.Getenv("MYSQL_TEST_DSN"))
		if err != nil {
			t.Fatal(err)
		}
		cfg.DBName = schema
		secondaryDB, err := sql.Open("mysql", cfg.FormatDSN())
		if err != nil {
			t.Fatal(err)
		}
		defer secondaryDB.Close()
		primary.Raw().SetMaxOpenConns(4)
		secondaryDB.SetMaxOpenConns(4)
		secondary := database.NewPlatformDB(secondaryDB)
		services := [2]*Service{NewService(primary, database.DialectMySQL), NewService(secondary, database.DialectMySQL)}
		const (
			requests = 200
			balance  = 10_000
			reserve  = 5_000
		)
		enabled := true
		if _, err := services[0].UpdateAccountSettings(ctx, AccountSettingsPatch{AIEnabled: &enabled}); err != nil {
			t.Fatal(err)
		}
		if after, already, err := services[0].CreditTopUp(ctx, balance, LedgerTypeTopUp, "admission-fixture-credit", "", ""); err != nil || already || after != balance {
			t.Fatalf("initialize synthetic balance: %d %v %v", after, already, err)
		}
		account, err := services[1].GetAccount(ctx)
		if err != nil || account.CreditLimitMicros != 0 || account.ReservedExposureMicros != 0 || account.MaxInflightPlatform <= 2 {
			t.Fatalf("fixture must start with no exposure or credit and an independent slot limit: %+v %v", account, err)
		}

		type result struct {
			key     string
			replica int
			admit   *AdmitResult
			err     error
		}
		admissionCtx, stopAdmissions := context.WithTimeout(ctx, 20*time.Second)
		defer stopAdmissions()
		start := make(chan struct{})
		results := make(chan result, requests)
		var workers sync.WaitGroup
		for i := range requests {
			workers.Go(func() {
				<-start
				key := fmt.Sprintf("admission-fixture-%03d", i)
				replica := i % len(services)
				admit, err := services[replica].AdmitAndReserve(admissionCtx, AdmitRequest{
					IdempotencyKey: key, BillingMode: BillingModePlatform, Model: "fixture-model", MinReserveMicros: reserve,
				})
				results <- result{key: key, replica: replica, admit: admit, err: err}
			})
		}
		started := time.Now()
		close(start)
		workers.Wait()
		close(results)
		var admitted []result
		seen := make(map[string]bool)
		denied := 0
		for r := range results {
			switch {
			case r.err == nil:
				if r.admit == nil || r.admit.ExposureID == "" || r.admit.ReservedMicros != reserve || seen[r.admit.ExposureID] {
					t.Fatalf("invalid admission for distinct request %s: %+v", r.key, r.admit)
				}
				seen[r.admit.ExposureID] = true
				admitted = append(admitted, r)
			case errors.Is(r.err, ErrInsufficientBalance), errors.Is(r.err, ErrInflightLimitExceeded):
				denied++
			default:
				t.Fatalf("unexpected admission failure for %s: %v", r.key, r.err)
			}
		}
		stopAdmissions()
		if len(admitted) != 2 || denied != requests-2 {
			t.Fatalf("low-balance admissions: admitted=%d denied=%d", len(admitted), denied)
		}
		t.Logf("isolated MySQL admitted %d and rejected %d distinct requests across two pools in %s", len(admitted), denied, time.Since(started))

		check := func(wantOpen int, wantReserved int64) {
			t.Helper()
			account, err := services[1].GetAccount(ctx)
			if err != nil || account.AvailableBalanceMicros != balance || account.ReservedExposureMicros != wantReserved || account.SpendableMicros() != balance-wantReserved {
				t.Fatalf("unexpected visible account balance: %+v %v", account, err)
			}
			row := secondaryDB.QueryRowContext(ctx, `SELECT COUNT(*),
				COUNT(CASE WHEN status='open' THEN 1 END), COUNT(CASE WHEN status='released' THEN 1 END),
				COALESCE(SUM(CASE WHEN status='open' THEN reserved_micros END),0)
				FROM billing_exposures WHERE tenant_id=?`, tenant.DefaultTenantID)
			var total, open, released int
			var reserved int64
			if err := row.Scan(&total, &open, &released, &reserved); err != nil || total != 2 || open != wantOpen || released != 2-wantOpen || reserved != wantReserved {
				t.Fatalf("unexpected exposure history: total=%d open=%d released=%d reserved=%d error=%v", total, open, released, reserved, err)
			}
		}
		check(2, balance)
		releaseCtx, stopRelease := context.WithTimeout(ctx, 5*time.Second)
		defer stopRelease()
		for _, r := range admitted {
			if err := services[1-r.replica].ReleaseExposure(releaseCtx, r.key); err != nil {
				t.Fatal(err)
			}
			if err := services[r.replica].ReleaseExposure(releaseCtx, r.key); err != nil {
				t.Fatal(err)
			}
		}
		check(0, 0)
	})
}
