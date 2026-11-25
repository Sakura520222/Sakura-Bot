// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package knowledgearchive

import (
	"context"
	"database/sql"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/vectorstore"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLArchiveUpgradeAndLifecycle(t *testing.T) {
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
	name := "sakura_archive_test_" + database.NewUUIDv7Hex()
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
	from, err := database.NewMigrationRunner(migrations[:6]...)
	if err != nil {
		t.Fatal(err)
	}
	from.LockName = name
	if _, err := from.Apply(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	repo := tenantstore.NewRepository(database.NewPlatformDB(db))
	ctx := tenant.WithContext(t.Context(), tenant.DefaultSelfHostedContext("owner", "en-US"))
	chat, err := repo.BindManagedChat(ctx, tenant.DefaultCommunityID, -1002000333444, tenant.ChatTypeChannel, "", "")
	if err != nil {
		t.Fatal(err)
	}
	to, err := database.NewMigrationRunner(migrations[:8]...)
	if err != nil {
		t.Fatal(err)
	}
	to.LockName = name
	report, err := to.Apply(t.Context(), db)
	if err != nil || !slices.Equal(report.Applied, []int{7, 8}) {
		t.Fatalf("V6 to V8 failed: %+v %v", report, err)
	}
	report, err = to.Apply(t.Context(), db)
	if err != nil || len(report.Applied) != 0 {
		t.Fatalf("repeat migration failed: %+v %v", report, err)
	}
	exerciseArchive(t, db, database.DialectMySQL, *chat)
	chat, err = repo.BindManagedChat(ctx, tenant.DefaultCommunityID, -1002000333444, tenant.ChatTypeChannel, "", "")
	if err != nil {
		t.Fatal(err)
	}
	exerciseIndex(t, db, database.DialectMySQL, *chat)
	t.Run("shared_knowledge", func(t *testing.T) {
		latest, err := database.NewMigrationRunner(migrations...)
		if err != nil {
			t.Fatal(err)
		}
		latest.LockName = name
		if _, err = latest.Apply(t.Context(), db); err != nil {
			t.Fatal(err)
		}
		var chats []tenant.ManagedChat
		for i, suffix := range []string{"a", "b"} {
			owner, comm, err := repo.CreateTenant(t.Context(), "shared-"+suffix, "Shared fixture", "en-US", "UTC")
			if err != nil {
				t.Fatal(err)
			}
			ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: owner.ID})
			c, err := repo.BindManagedChat(ctx, comm.ID, -1007778888000-int64(i), tenant.ChatTypeChannel, "Fixture", "")
			if err != nil {
				t.Fatal(err)
			}
			chats = append(chats, *c)
		}
		local := vectorstore.NewLocal(t.TempDir())
		defer local.Close()
		exerciseShared(t, db, database.DialectMySQL, local, chats)
	})
}
