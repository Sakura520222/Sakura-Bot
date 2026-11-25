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

	"github.com/go-sql-driver/mysql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLTeamQuotaConcurrency(t *testing.T) {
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
	name := "sakura_team_test_" + database.NewUUIDv7Hex()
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
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	migrations := tenantstore.P0Migrations()
	runner, err := database.NewMigrationRunner(migrations...)
	if err != nil {
		t.Fatal(err)
	}
	runner.LockName = name
	if _, err := runner.Apply(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	if report, err := runner.Apply(t.Context(), db); err != nil || len(report.Applied) != 0 {
		t.Fatalf("repeat apply %+v %v", report, err)
	}
	pdb := database.NewPlatformDB(db)
	s := NewService(pdb, database.DialectMySQL)
	bill := billing.NewService(pdb, database.DialectMySQL)
	a := registerTeamUser(t, s, "alice")
	b := registerTeamUser(t, s, "bob")
	c := registerTeamUser(t, s, "carol")
	tid := a.Principal.TenantID
	owner := teamCtx(t.Context(), tid, a.Principal.UserID)
	assignment := TeamAssignment{Role: tenant.RoleTenantAdmin}
	type invitation struct{ id, user string }
	var pending []invitation
	for _, user := range []*SessionTokens{b, c} {
		id, err := s.InviteTeammate(owner, user.Principal.Username, assignment)
		if err != nil {
			t.Fatal(err)
		}
		pending = append(pending, invitation{id, user.Principal.UserID})
	}
	result := make(chan error, 2)
	for _, i := range pending {
		go func() { result <- s.RespondTeamInvite(t.Context(), i.user, i.id, true, bill.AdmitTeamResource) }()
	}
	expectOneQuota := func() {
		t.Helper()
		var ok, limit int
		for range 2 {
			switch err := <-result; {
			case err == nil:
				ok++
			case errors.Is(err, billing.ErrEntitlementExceeded):
				limit++
			default:
				t.Fatal(err)
			}
		}
		if ok != 1 || limit != 1 {
			t.Fatalf("want exactly one admission; successes %d denials %d", ok, limit)
		}
	}
	expectOneQuota()
	makeCommunity := func(slug string) error {
		_, err := s.SaveCommunity(owner, "", CommunityEdit{Name: "Community", Slug: slug, Locale: "en-US", Policy: tenant.AdminSyncModerator}, bill.AdmitTeamResource)
		return err
	}
	if err := makeCommunity("second"); !errors.Is(err, billing.ErrEntitlementExceeded) {
		t.Fatalf("free community cap: %v", err)
	}
	if _, err := bill.UpsertSubscription(owner, "pro", time.Now().UTC(), nil); err != nil {
		t.Fatal(err)
	}
	for _, slug := range []string{"second", "third", "fourth"} {
		if err := makeCommunity(slug); err != nil {
			t.Fatal(err)
		}
	}
	for _, slug := range []string{"fifth", "sixth"} {
		go func() { result <- makeCommunity(slug) }()
	}
	expectOneQuota()
	overview, err := s.TeamOverview(owner)
	if err != nil || len(overview.Members) != 2 || len(overview.Invitations) != 1 {
		t.Fatalf("team overview %+v %v", overview, err)
	}
}
