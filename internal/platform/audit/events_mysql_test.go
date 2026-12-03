// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package audit_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/audit"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/go-sql-driver/mysql"
)

func TestMySQLTenantAuditErasureFence(t *testing.T) {
	ctx := t.Context()
	raw := openAuditMySQL(t)
	platform := database.NewPlatformDB(raw)
	repo := tenantstore.NewRepository(platform)
	newScope := func(slug string) (string, context.Context) {
		t.Helper()
		row, _, err := repo.CreateTenant(ctx, slug, slug, "en-US", "UTC")
		if err != nil {
			t.Fatal(err)
		}
		return row.ID, tenant.WithContext(ctx, tenant.Context{TenantID: row.ID, ActorID: database.NewUUIDv7Hex()})
	}
	retiring, retiredScope := newScope("audit-retiring")
	_, activeScope := newScope("audit-active")
	appendAudit := func(scope context.Context, action string) error {
		return audit.AppendTenant(scope, platform, audit.Entry{Action: action, Success: true})
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := raw.ExecContext(ctx, query, args...)
		must(err)
	}
	must(appendAudit(retiredScope, "fixture.active"))
	must(appendAudit(activeScope, "fixture.other"))
	exec("UPDATE tenants SET status='cooling' WHERE id=?", retiring)
	must(appendAudit(retiredScope, "fixture.cooling"))

	// Erasure takes the tenant row first. An already-started audit writer
	// must wait for that transaction and observe the new committed state.
	waitCtx, cancel := context.WithTimeout(retiredScope, 5*time.Second)
	defer cancel()
	tx, err := raw.BeginTx(waitCtx, nil)
	must(err)
	defer tx.Rollback()
	_, err = tx.ExecContext(waitCtx, "UPDATE tenants SET status='deleting' WHERE id=?", retiring)
	must(err)

	result := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		result <- appendAudit(waitCtx, "fixture.late")
	}()
	defer func() {
		cancel()
		<-finished
	}()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for raw.Stats().InUse < 2 {
		select {
		case err := <-result:
			t.Fatalf("audit did not wait for the tenant lock: %v", err)
		case <-waitCtx.Done():
			t.Fatal("audit did not reach the tenant lock")
		case <-tick.C:
		}
	}
	must(tx.Commit())
	if err := <-result; !errors.Is(err, audit.ErrTenantInactive) {
		t.Fatalf("late audit did not see deleting status: %v", err)
	}

	wantActions := func(scope context.Context, want ...string) {
		t.Helper()
		list, err := audit.ListTenant(scope, platform, "")
		must(err)
		var got []string
		for _, item := range list.Items {
			got = append(got, item.Action)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("tenant actions = %v, want %v", got, want)
		}
	}
	wantActions(retiredScope, "fixture.active", "fixture.cooling")
	exec("DELETE FROM audit_events WHERE tenant_id=?", retiring)
	exec("DELETE FROM communities WHERE tenant_id=?", retiring)
	exec("DELETE FROM tenants WHERE id=?", retiring)
	if err := appendAudit(retiredScope, "fixture.after_erasure"); !errors.Is(err, audit.ErrTenantInactive) {
		t.Fatalf("audit created an event after the tenant row was erased: %v", err)
	}
	wantActions(retiredScope)
	wantActions(activeScope, "fixture.other")
	must(audit.AppendPlatform(retiredScope, platform, audit.Entry{Action: "fixture.platform", Success: true}))
	global, err := audit.ListPlatform(ctx, platform, "")
	must(err)
	if len(global.Items) != 1 || global.Items[0].Action != "fixture.platform" {
		t.Fatalf("platform audit changed: %+v", global)
	}
}

func openAuditMySQL(t *testing.T) *sql.DB {
	t.Helper()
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
	t.Cleanup(func() { _ = admin.Close() })

	name := "sakura_audit_test_" + database.NewUUIDv7Hex()
	if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+name+" CHARACTER SET utf8mb4"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, "DROP DATABASE "+name); err != nil {
			t.Error(err)
		}
	})

	cfg.DBName = name
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	raw, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if err != nil {
		t.Fatal(err)
	}
	runner.LockName = name
	if _, err := runner.Apply(t.Context(), raw); err != nil {
		t.Fatal(err)
	}
	return raw
}
