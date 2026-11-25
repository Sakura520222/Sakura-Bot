// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package knowledgearchive

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/vectorstore"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const indexFixture = `CREATE TABLE private_archive_indexes (
  id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, community_id TEXT NOT NULL, managed_chat_id TEXT NOT NULL,
  active_marker INTEGER, model_id TEXT NOT NULL, dimension INTEGER NOT NULL, credential_id TEXT NOT NULL,
  cursor_revision INTEGER NOT NULL DEFAULT 0,cursor_message_id INTEGER NOT NULL DEFAULT 0,
  available_at INTEGER NOT NULL DEFAULT 0,lease_id TEXT NOT NULL DEFAULT '', failures INTEGER NOT NULL DEFAULT 0,
  UNIQUE (tenant_id,community_id,managed_chat_id,active_marker)
);`

func TestArchiveIndexLifecycle(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.Exec("CREATE TABLE tenants(id TEXT PRIMARY KEY,status TEXT);INSERT INTO tenants (id,status) VALUES ('test','active')"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("PRAGMA foreign_keys=ON;" + fixtureDDL + indexFixture); err != nil {
		t.Fatal(err)
	}
	chat := tenant.ManagedChat{ID: "archive-chat", TenantID: "test", CommunityID: "community", TelegramChatID: -100111222333, ChatType: tenant.ChatTypeChannel, Enabled: true}
	if _, err = db.Exec(`INSERT INTO managed_chats (id,tenant_id,community_id,telegram_chat_id,chat_type,enabled)
        VALUES (?,?,?,?, 'channel', TRUE)`, chat.ID, chat.TenantID, chat.CommunityID, chat.TelegramChatID); err != nil {
		t.Fatal(err)
	}
	exerciseIndex(t, db, database.DialectSQLite, chat)
}

func exerciseIndex(t *testing.T, db *sql.DB, dialect database.Dialect, chat tenant.ManagedChat) {
	t.Helper()
	platform := database.NewPlatformDB(db)
	archive := NewStore(platform.Scoped(), dialect)
	now := time.Unix(1780000000, 0)
	archive.now = func() time.Time { return now }
	mode := IndexSettings{Model: vectorstore.Model{ID: "test-model", Dimension: 2}, CredentialID: "test-credential"}
	local := vectorstore.NewLocal(t.TempDir())
	defer local.Close()
	calls := 0
	var embedErr error
	var revokeDuringEmbed func()
	index := NewIndexer(archive, platform, local, func(ctx context.Context, s IndexSettings, text string) ([]float32, error) {
		calls++
		if s != mode {
			t.Fatalf("unexpected model: %+v", s)
		}
		if tenantID, err := tenant.RequireTenantID(ctx); err != nil || tenantID != chat.TenantID {
			t.Fatal("missing tenant context")
		}
		if revokeDuringEmbed != nil {
			f := revokeDuringEmbed
			revokeDuringEmbed = nil
			f()
		}
		return []float32{1, 0}, embedErr
	})
	ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: chat.TenantID})
	configure := func(on bool) IndexState {
		t.Helper()
		s, err := index.Configure(ctx, chat, mode, on)
		if err != nil || s.Enabled != on {
			t.Fatalf("configure: %+v %v", s, err)
		}
		return s
	}
	poll := func() {
		t.Helper()
		if worked, err := index.ProcessOne(ctx); !worked || err != nil {
			t.Fatalf("poll: worked=%v,err=%v", worked, err)
		}
	}
	find := func(want string) {
		t.Helper()
		hits, err := index.Search(ctx, chat, "query", 5)
		if err != nil || want == "" && len(hits) != 0 || want != "" && (len(hits) != 1 || hits[0].Text != want) {
			t.Fatalf("search: %+v %v", hits, err)
		}
	}
	mutate := func(pts int64, text string, deleted bool) {
		t.Helper()
		err := archive.Apply(ctx, chat, pts, []Mutation{{MessageID: 22, Text: text, Deleted: deleted, PublishedAt: now.Unix()}})
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := archive.SetEnabled(ctx, chat, true); err != nil {
		t.Fatal(err)
	}
	mutate(1, "original", false)
	if worked, err := index.ProcessOne(ctx); worked || err != nil || calls != 0 {
		t.Fatalf("ran before opt-in: %v %v", worked, err)
	}
	first := configure(true)
	if again := configure(true); again.id != first.id {
		t.Fatal("duplicate generation")
	}
	scope, err := vectorstore.NewArchiveScope(ctx, &chat, mode.Model, first.id)
	if err != nil {
		t.Fatal(err)
	}
	userScope, err := vectorstore.NewScope(ctx, &chat, mode.Model)
	if err != nil {
		t.Fatal(err)
	}
	if err = local.Upsert(ctx, userScope, []vectorstore.Point{{ID: "22", Text: "manual document", Vector: []float32{1, 0}}}); err != nil {
		t.Fatal(err)
	}
	poll()
	find("original")
	mutate(2, "edited", false)
	find("") // the old embedding is already ineligible
	embedErr = errors.New("provider offline")
	if _, err = index.ProcessOne(ctx); err == nil {
		t.Fatal("lost provider failure")
	}
	state, err := index.State(ctx, chat)
	if err != nil || !state.Retrying || state.Revision != 1 {
		t.Fatalf("failed cursor advanced: %+v %v", state, err)
	}
	if worked, err := index.ProcessOne(ctx); worked || err != nil {
		t.Fatal("backoff ignored")
	}
	now = now.Add(8 * time.Second)
	embedErr = nil
	poll()
	find("edited")
	mutate(3, "", true)
	find("")
	before := calls
	poll()
	if calls != before {
		t.Fatal("deletion consumed embedding")
	}
	if hits, err := local.Search(ctx, scope, []float32{1, 0}, 5); err != nil || len(hits) != 0 {
		t.Fatalf("withdrawn vector retained: %+v %v", hits, err)
	}
	if err = archive.Apply(ctx, chat, 4, []Mutation{{MessageID: 23, Text: "last", PublishedAt: now.Unix()}}); err != nil {
		t.Fatal(err)
	}
	// Simulate a second replica changing consent while the provider is in flight.
	revokeDuringEmbed = func() { configure(false) }
	poll()
	if _, err = index.Search(ctx, chat, "query", 5); !errors.Is(err, ErrArchiveIndexDisabled) {
		t.Fatal("disabled generation was readable")
	}
	if hits, err := local.Search(ctx, scope, []float32{1, 0}, 5); err != nil || len(hits) != 0 {
		t.Fatal("late provider response wrote to retired generation")
	}
	poll() // retire and purge
	updated := configure(true)
	if updated.id == first.id {
		t.Fatal("re-used retired generation")
	}
	poll() // delete prior source 22
	poll() // source 23
	find("last")
	otherCtx := tenant.WithContext(ctx, tenant.Context{TenantID: "other"})
	if _, err = index.Search(otherCtx, chat, "query", 5); !errors.Is(err, tenant.ErrCrossTenantAccess) {
		t.Fatal("cross-tenant retrieval")
	}
	if _, err = db.ExecContext(ctx, "DELETE FROM managed_chats WHERE tenant_id=? AND id=?", chat.TenantID, chat.ID); err != nil {
		t.Fatal(err)
	}
	// Unbinding deletes source data immediately; the detached job clears external vectors.
	if _, err = index.Search(ctx, chat, "query", 5); !errors.Is(err, ErrArchiveIndexDisabled) {
		t.Fatal("unbound generation remained active")
	}
	poll()
	secondScope, err := vectorstore.NewArchiveScope(ctx, &chat, mode.Model, updated.id)
	if err != nil {
		t.Fatal(err)
	}
	if hits, err := local.Search(ctx, secondScope, []float32{1, 0}, 5); err != nil || len(hits) != 0 {
		t.Fatal("unbind cleanup missing")
	}
	if hits, err := local.Search(ctx, userScope, []float32{1, 0}, 5); err != nil || len(hits) != 1 || hits[0].Text != "manual document" {
		t.Fatal("cleanup touched client-owned vectors")
	}
}
