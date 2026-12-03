// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package identity

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/audit"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/go-sql-driver/mysql"
)

func TestMySQLPlatformOperationsCommitWithAudit(t *testing.T) {
	ctx := t.Context()
	raw := openPlatformOperationAuditDB(t)
	platform := database.NewPlatformDB(raw)
	s := NewService(platform, database.DialectMySQL)
	owner, err := s.SetupLocalAdmin(ctx, "audit_test_owner", "Audit fixture owner", "SyntheticAudit!2026")
	if err != nil {
		t.Fatal(err)
	}

	before, err := s.RegistrationPolicy(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `CREATE TRIGGER fail_platform_audit BEFORE INSERT ON audit_events
		FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'audit fixture unavailable'`); err != nil {
		t.Fatal(err)
	}

	// Bootstrap/internal callers without an audit marker keep the existing API.
	const existingCode = "FIXTURE-EXISTING"
	const newCode = "FIXTURE-NEW"
	if _, err := s.CreateInviteCode(ctx, owner.UserID, existingCode, 2, time.Hour); err != nil {
		t.Fatal(err)
	}
	auditedCtx := WithPlatformOperationAudit(ctx, owner.UserID)
	requireAuditFailure := func(err error) {
		t.Helper()
		var failure *mysql.MySQLError
		if !errors.Is(err, ErrPlatformOperationAudit) || !errors.As(err, &failure) ||
			failure.Number != 1644 || failure.Message != "audit fixture unavailable" {
			t.Fatalf("expected injected audit write failure, got %v", err)
		}
	}
	_, err = s.CreateInviteCode(auditedCtx, owner.UserID, newCode, 1, time.Hour)
	requireAuditFailure(err)
	requireAuditFailure(s.DisableInviteCode(auditedCtx, existingCode))
	_, err = s.SetRegistrationPolicy(auditedCtx, !before.Public, before.Revision)
	requireAuditFailure(err)

	var disabled bool
	if err := raw.QueryRowContext(ctx, "SELECT disabled FROM invite_codes WHERE code=?", existingCode).Scan(&disabled); err != nil || disabled {
		t.Fatalf("failed audit changed existing invite: disabled=%v err=%v", disabled, err)
	}
	var count int
	if err := raw.QueryRowContext(ctx, "SELECT COUNT(*) FROM invite_codes WHERE code=?", newCode).Scan(&count); err != nil || count != 0 {
		t.Fatalf("failed audit left a partially created invite: count=%d err=%v", count, err)
	}
	if after, err := s.RegistrationPolicy(ctx); err != nil || after != before {
		t.Fatalf("failed audit changed registration policy from %+v to %+v: %v", before, after, err)
	}

	if _, err := raw.ExecContext(ctx, "DROP TRIGGER fail_platform_audit"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateInviteCode(auditedCtx, owner.UserID, newCode, 1, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := s.DisableInviteCode(auditedCtx, existingCode); err != nil {
		t.Fatal(err)
	}
	wantPolicy := RegistrationPolicy{Public: !before.Public, Revision: before.Revision + 1}
	if after, err := s.SetRegistrationPolicy(auditedCtx, wantPolicy.Public, before.Revision); err != nil || after != wantPolicy {
		t.Fatalf("update returned policy %+v, want %+v: %v", after, wantPolicy, err)
	}
	if _, err := s.SetRegistrationPolicy(auditedCtx, before.Public, before.Revision); !errors.Is(err, ErrRegistrationPolicyChanged) {
		t.Fatalf("expected stale revision conflict, got %v", err)
	}
	if after, err := s.RegistrationPolicy(ctx); err != nil || after != wantPolicy {
		t.Fatalf("committed policy %+v, want %+v: %v", after, wantPolicy, err)
	}
	if err := raw.QueryRowContext(ctx, "SELECT COUNT(*) FROM invite_codes WHERE code=? AND disabled=FALSE", newCode).Scan(&count); err != nil || count != 1 {
		t.Fatalf("successful audit did not commit creating the invite: count=%d err=%v", count, err)
	}
	if err := raw.QueryRowContext(ctx, "SELECT disabled FROM invite_codes WHERE code=?", existingCode).Scan(&disabled); err != nil || !disabled {
		t.Fatalf("successful audit did not commit disabling invite: disabled=%v err=%v", disabled, err)
	}

	feed, err := audit.ListPlatform(ctx, platform, "")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"platform_invite.create": 1, "platform_invite.disable": 1, "platform_registration.update": 1}
	for _, item := range feed.Items {
		if want[item.Action] != 1 || item.Actor != owner.UserID || !item.Success || item.Target != "" {
			t.Fatalf("unexpected platform audit event: %+v", item)
		}
		delete(want, item.Action)
	}
	if len(want) != 0 {
		t.Fatalf("committed operations lack audit events: %v", want)
	}
}

func openPlatformOperationAuditDB(t *testing.T) *sql.DB {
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

	name := "sakura_identity_audit_" + database.NewUUIDv7Hex()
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
