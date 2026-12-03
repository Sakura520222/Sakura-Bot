// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package knowledgearchive

import (
	"context"
	"database/sql"
	"errors"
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

func newArchiveMySQLFixture(t *testing.T) (*sql.DB, *mysql.Config) {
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
	return db, cfg
}

func TestMySQLArchiveUpgradeAndLifecycle(t *testing.T) {
	db, cfg := newArchiveMySQLFixture(t)
	name := cfg.DBName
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

func TestMySQLQdrantSharedGrantWithdrawalAcrossReplicas(t *testing.T) {
	endpoint := os.Getenv("QDRANT_TEST_URL")
	if endpoint == "" {
		t.Skip("QDRANT_TEST_URL is not configured")
	}
	db, cfg := newArchiveMySQLFixture(t)
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if err != nil {
		t.Fatal(err)
	}
	runner.LockName = cfg.DBName
	if _, err := runner.Apply(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	replicaDB, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = replicaDB.Close() })
	key := os.Getenv("QDRANT_TEST_API_KEY")
	writerVectors, err := vectorstore.NewQdrant(endpoint, key)
	if err != nil {
		t.Fatal(err)
	}
	replicaEndpoint := os.Getenv("QDRANT_TEST_REPLICA_URL")
	if replicaEndpoint == "" {
		replicaEndpoint = endpoint
	}
	readerVectors, err := vectorstore.NewQdrant(replicaEndpoint, key)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	now := time.Now().UTC()
	model := vectorstore.Model{ID: "shared-integration-v1", Dimension: 2}
	embed := func(context.Context, string) ([]float32, error) { return []float32{1, 0}, nil }
	primaryDB, secondaryDB := database.NewPlatformDB(db), database.NewPlatformDB(replicaDB)
	archive := NewStore(primaryDB.Scoped(), database.DialectMySQL)
	archive.now = func() time.Time { return now }
	replicaArchive := NewStore(secondaryDB.Scoped(), database.DialectMySQL)
	replicaArchive.now = archive.now
	writer := NewSharing(archive, primaryDB, writerVectors, model, 1, embed, DefaultShareLimits())
	reader := NewSharing(replicaArchive, secondaryDB, readerVectors, model, 1, embed, DefaultShareLimits())
	repo := tenantstore.NewRepository(primaryDB)
	type publication struct {
		owner context.Context
		chat  tenant.ManagedChat
		id    string
		scope vectorstore.Scope
	}
	publish := func(name, body string, chatID int64) publication {
		t.Helper()
		account, community, err := repo.CreateTenant(ctx, name, name, "en-US", "UTC")
		if err != nil {
			t.Fatal(err)
		}
		owner := tenant.WithContext(ctx, tenant.Context{TenantID: account.ID, CommunityID: community.ID, ActorID: "fixture-owner"})
		chat, err := repo.BindManagedChat(owner, community.ID, chatID, tenant.ChatTypeChannel, name, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := archive.SetEnabled(owner, *chat, true); err != nil {
			t.Fatal(err)
		}
		if err := archive.Apply(owner, *chat, 1, []Mutation{{ProtectionKnown: true, MessageID: 1, PublishedAt: now.Unix() + 1, Text: body}}); err != nil {
			t.Fatal(err)
		}
		if err := writer.Consent(owner, *chat, true, name, ""); err != nil {
			t.Fatal(err)
		}
		state, err := writer.OwnerState(owner, *chat)
		if err != nil || state.ID == "" {
			t.Fatalf("missing publication grant: %v", err)
		}
		scope, err := vectorstore.NewSharedScope(owner, chat, model, state.ID)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			clean, stop := context.WithTimeout(context.WithoutCancel(owner), 5*time.Second)
			defer stop()
			if err := writerVectors.ClearArchive(clean, scope); err != nil {
				t.Error("clear isolated shared vector fixture", err)
			}
		})
		if err := writer.Review(ctx, state.ID, "fixture-reviewer", true); err != nil {
			t.Fatal(err)
		}
		// Index one message, then let the cursor reach the end before creating the next grant.
		for range 2 {
			if worked, err := writer.ProcessOne(ctx); err != nil || !worked {
				t.Fatalf("publish grant %s: %v %v", name, worked, err)
			}
		}
		return publication{owner: owner, chat: *chat, id: state.ID, scope: scope}
	}
	first := publish("share-alpha", "First shared fixture", -1007450281001)
	second := publish("share-beta", "Second shared fixture", -1007450281002)
	guest, _, err := repo.CreateTenant(ctx, "share-reader", "Fixture reader", "en-US", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	readerContext := tenant.WithContext(ctx, tenant.Context{TenantID: guest.ID, ActorID: "fixture-reader"})
	before, err := reader.Search(readerContext, []string{first.id, second.id}, "search before withdrawal", 4)
	if err != nil || len(before) != 2 {
		t.Fatalf("the second replica did not retrieve both granted sources: %v %v", before, err)
	}
	text := map[string]string{before[0].ShareID: before[0].Text, before[1].ShareID: before[1].Text}
	if text[first.id] != "First shared fixture" || text[second.id] != "Second shared fixture" {
		t.Fatalf("incorrect granted content: %v", text)
	}
	if err := reader.Verify(readerContext, before); err != nil {
		t.Fatal(err)
	}

	started := time.Now()
	if err := writer.Consent(first.owner, first.chat, false, "", first.id); err != nil {
		t.Fatal(err)
	}
	revokeElapsed := time.Since(started)
	if points, err := readerVectors.Search(first.owner, first.scope, []float32{1, 0}, 4); err != nil || len(points) != 1 || points[0].ID != "1" {
		t.Fatalf("expected the stale Qdrant point before asynchronous cleanup: %v %v", points, err)
	}
	denyStarted := time.Now()
	if hits, err := reader.Search(readerContext, []string{first.id}, "fresh search after withdrawal", 4); !errors.Is(err, ErrSharedDenied) || len(hits) != 0 {
		t.Fatalf("withdrawn grant was still searchable on the other replica: %v %v", hits, err)
	}
	if err := reader.Verify(readerContext, before); !errors.Is(err, ErrSharedDenied) {
		t.Fatalf("previously returned evidence survived withdrawal: %v", err)
	}
	t.Logf("isolated fixture withdrew the grant and denied fresh search and saved evidence in %s, excluding the direct Qdrant inspection", revokeElapsed+time.Since(denyStarted))
	if hits, err := reader.Search(readerContext, []string{second.id}, "unrelated source after withdrawal", 4); err != nil || len(hits) != 1 || hits[0].ShareID != second.id || hits[0].Text != "Second shared fixture" {
		t.Fatalf("withdrawing one tenant's grant damaged another tenant's source: %v %v", hits, err)
	}
}
