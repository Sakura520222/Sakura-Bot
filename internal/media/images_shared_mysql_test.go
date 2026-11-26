// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package media

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/sessions"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/go-sql-driver/mysql"
)

func isolatedImageDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("MYSQL_TEST_DSN not configured")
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
	cfg.DBName = "sakura_image_" + database.NewUUIDv7Hex()
	if _, err = admin.ExecContext(t.Context(), "CREATE DATABASE "+cfg.DBName+" CHARACTER SET utf8mb4"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, "DROP DATABASE "+cfg.DBName); err != nil {
			t.Error(err)
		}
	})
	sqlDB, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()[:2]...)
	if err != nil {
		t.Fatal(err)
	}
	runner.LockName = "images-" + database.NewUUIDv7Hex()
	if _, err = runner.Apply(t.Context(), sqlDB); err != nil {
		t.Fatal(err)
	}
	return sqlDB
}

func TestMySQLSharedImageContextsTransferAndFence(t *testing.T) {
	raw := isolatedImageDB(t)
	db := database.NewScopedDB(raw)
	keys, err := crypto.NewKeyRing("fixture", map[string][32]byte{"fixture": {42}})
	if err != nil {
		t.Fatal(err)
	}
	owner := tenant.WithContext(t.Context(), tenant.Context{TenantID: tenant.DefaultTenantID, ActorID: "synthetic"})
	otherID := database.NewUUIDv7Hex()
	if _, err = raw.ExecContext(t.Context(), `INSERT INTO tenants(id,slug,name) VALUES(?,'images-other','Other tenant')`, otherID); err != nil {
		t.Fatal(err)
	}
	otherTenant := tenant.WithContext(t.Context(), tenant.Context{TenantID: otherID, ActorID: "other synthetic"})
	now := time.Now().UTC()
	newWorker := func(bot int64) *Store {
		s := NewSharedStore(5*time.Minute, sessions.NewStore(db, database.DialectMySQL), keys, bot)
		s.now = func() time.Time { return now }
		return s
	}
	first, second := newWorker(81), newWorker(81)
	scope := Scope{UserID: 911, ChatID: -191, Thread: "thread:44"}
	add := func(store *Store, ctx context.Context, id int, fileID string) {
		t.Helper()
		if added, _, err := store.AddContext(ctx, scope, Ref{MessageID: id, FileID: fileID}); err != nil || !added {
			t.Fatalf("add image ref: %t, %v", added, err)
		}
	}
	newScope := func(chat int64, thread string) Scope {
		return Scope{UserID: scope.UserID, ChatID: chat, Thread: thread}
	}
	begin := func(store *Store, ctx context.Context, key Scope, session, query string) *Lease {
		t.Helper()
		lease, err := store.BeginContext(ctx, key, session, query, false)
		if err != nil {
			t.Fatal(err)
		}
		return lease
	}
	add(first, owner, 22, "synth-media-token-b")
	add(second, owner, 21, "synth-media-token-a")
	if added, _, err := second.AddContext(owner, scope, Ref{MessageID: 21, FileID: "duplicate"}); err != nil || added {
		t.Fatal("replayed Telegram update changed the image list", err)
	}
	var payload string
	if err = raw.QueryRowContext(t.Context(), `SELECT CAST(payload AS CHAR) FROM interactive_sessions WHERE tenant_id=? AND actor_id=? AND session_kind=?`, tenant.DefaultTenantID, scope.UserID, sessions.KindImageContext).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(payload, "synth-media-token") || strings.Contains(payload, "thread:44") {
		t.Fatal("private media metadata persisted without sealing")
	}
	if begin(second, otherTenant, scope, "session", "image") != nil ||
		begin(second, owner, newScope(scope.ChatID, "thread:99"), "session", "image") != nil ||
		begin(second, owner, newScope(-192, scope.Thread), "session", "image") != nil ||
		begin(newWorker(82), owner, scope, "session", "image") != nil {
		t.Fatal("image scope leaked across a tenant, Bot, chat or topic")
	}
	add(second, otherTenant, 21, "tenant-two-only")
	tenantTwo := begin(second, otherTenant, scope, "session", "image")
	if tenantTwo == nil || len(tenantTwo.Refs) != 1 || tenantTwo.Refs[0].FileID != "tenant-two-only" {
		t.Fatal("wrong tenant's image")
	}
	if err = first.FinishContext(otherTenant, tenantTwo, true); err != nil {
		t.Fatal(err)
	}

	// Two replicas share a single image claim.
	type attempt struct {
		lease *Lease
		err   error
	}
	attempts := make([]attempt, 8)
	var wait sync.WaitGroup
	for i := range attempts {
		wait.Go(func() {
			attempts[i].lease, attempts[i].err = newWorker(81).BeginContext(owner, scope, "session", "what is shown?", false)
		})
	}
	wait.Wait()
	var acquired *Lease
	for _, a := range attempts {
		if a.err != nil {
			var busy InputError
			if !errors.As(a.err, &busy) {
				t.Fatal(a.err)
			}
			continue
		}
		if acquired != nil || a.lease == nil {
			t.Fatal("multiple or missing claims")
		}
		acquired = a.lease
	}
	if acquired == nil || len(acquired.Refs) != 2 || acquired.Refs[0].MessageID != 21 {
		t.Fatal("missing or misordered album")
	}
	if err = second.FinishContext(otherTenant, acquired, true); !errors.Is(err, tenant.ErrCrossTenantAccess) {
		t.Fatal("cross-tenant completion was not refused", err)
	}
	if err = second.FinishContext(owner, acquired, true); err != nil {
		t.Fatal(err)
	}
	if begin(second, owner, scope, "session", "tell a joke") != nil {
		t.Fatal("unrelated question reused an image")
	}
	follow := begin(newWorker(81), owner, scope, "session", "上图的颜色")
	if follow == nil || len(follow.Refs) != 2 {
		t.Fatal("replacement worker lost follow-up context")
	}
	if err = first.ClearScopeContext(owner, scope); err != nil {
		t.Fatal(err)
	}
	if err = second.FinishContext(owner, follow, false); err != nil {
		t.Fatal(err)
	}
	if begin(second, owner, scope, "session", "image") != nil {
		t.Fatal("late finish resurrected cleared references")
	}

	// Recover the images after a worker dies with an unfinished request.
	add(first, owner, 25, "retry-after-interruption")
	work, cancel := context.WithDeadline(owner, now.Add(20*time.Second))
	abandoned := begin(first, work, scope, "second-session", "question")
	cancel()
	if abandoned == nil {
		t.Fatal("missing interrupted claim")
	}
	now = now.Add(30 * time.Second)
	retry := begin(second, owner, scope, "second-session", "question")
	if retry == nil || len(retry.Refs) != 1 || retry.Refs[0].MessageID != 25 {
		t.Fatal("expired claim lost an unprocessed image")
	}
	// A stale completion cannot clear the replacement worker's lease.
	if err = first.FinishContext(owner, abandoned, true); err != nil {
		t.Fatal(err)
	}
	if _, err = first.BeginContext(owner, scope, "second-session", "question", false); err == nil {
		t.Fatal("stale completion released the active lease")
	}
	done, cancelDone := context.WithCancel(owner)
	cancelDone()
	if err = second.FinishContext(done, retry, true); err != nil {
		t.Fatal(err)
	}
	now = now.Add(5 * time.Minute)
	if lease, err := first.BeginContext(owner, scope, "second-session", "上图", false); err == nil || lease != nil {
		t.Fatal("expired media returned", err)
	}
	if lease, err := first.BeginContext(owner, scope, "second-session", "上图", false); err != nil || lease != nil {
		t.Fatal("expiry notice repeated", err)
	}
	add(first, owner, 30, "for-clear")
	botTwo := newWorker(82)
	add(botTwo, owner, 30, "another-bot")
	first.ClearUser(scope.UserID)
	if begin(second, owner, scope, "session", "image") != nil ||
		begin(botTwo, owner, scope, "session", "image") == nil {
		t.Fatal("clearing a user did not stay within one bot")
	}
}
