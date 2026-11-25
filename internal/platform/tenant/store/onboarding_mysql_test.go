// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import (
	"context"
	"database/sql"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func TestMySQLBotFirstOnboardingUpgrade(t *testing.T) {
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

	name := "sakura_bind_test_" + database.NewUUIDv7Hex()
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

	migrations := P0Migrations()
	upgradeFrom, err := database.NewMigrationRunner(migrations[:5]...)
	if err != nil {
		t.Fatal(err)
	}
	upgradeFrom.LockName = name
	if _, err := upgradeFrom.Apply(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	upgradeTo, err := database.NewMigrationRunner(migrations[:6]...)
	if err != nil {
		t.Fatal(err)
	}
	upgradeTo.LockName = name
	report, err := upgradeTo.Apply(t.Context(), db)
	if err != nil || !slices.Equal(report.Applied, []int{6}) {
		t.Fatalf("V5 → V6: report=%+v err=%v", report, err)
	}
	report, err = upgradeTo.Apply(t.Context(), db)
	if err != nil || len(report.Applied) != 0 {
		t.Fatalf("repeat migration: report=%+v err=%v", report, err)
	}
	testBotFirstOnboarding(t, database.NewPlatformDB(db))
}
