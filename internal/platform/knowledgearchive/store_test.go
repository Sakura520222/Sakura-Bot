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
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"

	_ "modernc.org/sqlite"
)

const fixtureDDL = `
CREATE TABLE managed_chats (
 id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, community_id TEXT NOT NULL,
 telegram_chat_id INTEGER NOT NULL, chat_type TEXT NOT NULL, enabled BOOLEAN NOT NULL
);
CREATE TABLE private_knowledge_archives (
 tenant_id TEXT NOT NULL, community_id TEXT NOT NULL, managed_chat_id TEXT NOT NULL,
 enabled BOOLEAN NOT NULL, enabled_since INTEGER NOT NULL, revision INTEGER NOT NULL,
 PRIMARY KEY (tenant_id, community_id, managed_chat_id),
 FOREIGN KEY (managed_chat_id) REFERENCES managed_chats(id) ON DELETE CASCADE
);
CREATE TABLE private_knowledge_sources (
 tenant_id TEXT NOT NULL, community_id TEXT NOT NULL, managed_chat_id TEXT NOT NULL,
 telegram_message_id INTEGER NOT NULL, telegram_pts INTEGER NOT NULL, revision INTEGER NOT NULL,
 published_at INTEGER NOT NULL, deleted BOOLEAN NOT NULL, content TEXT NOT NULL,
 PRIMARY KEY (tenant_id, community_id, managed_chat_id, telegram_message_id),
 FOREIGN KEY (tenant_id, community_id, managed_chat_id)
 REFERENCES private_knowledge_archives(tenant_id, community_id, managed_chat_id) ON DELETE CASCADE
);`

func TestArchiveLifecycle(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "fixture.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("PRAGMA foreign_keys=ON"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(fixtureDDL); err != nil {
		t.Fatal(err)
	}
	chat := tenant.ManagedChat{
		ID: "archive-chat", TenantID: "owner", CommunityID: "community",
		TelegramChatID: -1002000333444, ChatType: tenant.ChatTypeChannel, Enabled: true,
	}
	if _, err := db.Exec(`INSERT INTO managed_chats (id, tenant_id, community_id, telegram_chat_id, chat_type, enabled)
		VALUES (?, ?, ?, ?, 'channel', TRUE)`, chat.ID, chat.TenantID, chat.CommunityID, chat.TelegramChatID); err != nil {
		t.Fatal(err)
	}
	exerciseArchive(t, db, database.DialectSQLite, chat)
}

func TestSourceCaptureUsesIndependentEnrollment(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "fixture.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(fixtureDDL); err != nil {
		t.Fatal(err)
	}
	chat := tenant.ManagedChat{TenantID: "owner", CommunityID: "community", ID: "asset", TelegramChatID: -1002000333444, ChatType: tenant.ChatTypeChannel, Enabled: true}
	if _, err := db.Exec(`INSERT INTO managed_chats (id, tenant_id, community_id, telegram_chat_id, chat_type, enabled)
		VALUES (?, ?, ?, ?, 'channel', TRUE)`, chat.ID, chat.TenantID, chat.CommunityID, chat.TelegramChatID); err != nil {
		t.Fatal(err)
	}
	var since int64
	var indexed []int64
	store := NewStore(database.NewScopedDB(db), database.DialectSQLite).
		WithChangeHook(func(context.Context, *database.TenantTx, tenant.ManagedChat, int64, int64, bool) error {
			t.Error("index-only capture invoked private archive integrations")
			return nil
		}).WithSourceCapture(func(context.Context, *database.TenantTx, tenant.ManagedChat) (int64, error) {
		return since, nil
	}, func(_ context.Context, _ *database.TenantTx, _ tenant.ManagedChat, message int64, _ int64, _ bool) error {
		indexed = append(indexed, message)
		return nil
	})
	ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: chat.TenantID})
	apply := func(id, publish int64) {
		t.Helper()
		if err := store.Apply(ctx, chat, id, []Mutation{{MessageID: id, PublishedAt: publish, Text: "channel post"}}); err != nil {
			t.Fatal(err)
		}
	}
	apply(1, 100)
	since = 105
	apply(2, 104)
	apply(3, 106)
	since = 0
	apply(4, 107)
	state, err := store.State(ctx, chat)
	if err != nil || state.Enabled || state.EnabledSince != 0 || state.Revision != 1 {
		t.Fatalf("capture changed the private archive settings: %+v %v", state, err)
	}
	page, err := store.List(ctx, chat, Cursor{}, 10)
	if err != nil || len(page.Items) != 1 || page.Items[0].MessageID != 3 || len(indexed) != 1 || indexed[0] != 3 {
		t.Fatalf("unexpected capture history %+v, projected %v: %v", page, indexed, err)
	}
}

func exerciseArchive(t *testing.T, db *sql.DB, dialect database.Dialect, chat tenant.ManagedChat) {
	t.Helper()
	store := NewStore(database.NewScopedDB(db), dialect)
	clock := time.Unix(1770000000, 0)
	store.now = func() time.Time { return clock }
	ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: chat.TenantID})
	apply := func(pts int64, changes ...Mutation) {
		t.Helper()
		if err := store.Apply(ctx, chat, pts, changes); err != nil {
			t.Fatal(err)
		}
	}
	list := func(cursor Cursor, size int) Page {
		t.Helper()
		page, err := store.List(ctx, chat, cursor, size)
		if err != nil {
			t.Fatal(err)
		}
		return page
	}
	post := func(id int64, text string) Mutation {
		return Mutation{MessageID: id, Text: text, PublishedAt: clock.Unix()}
	}
	apply(1, post(1, "when disabled"))
	if page := list(Cursor{}, 10); len(page.Items) != 0 {
		t.Fatal("captured text before consent")
	}
	state, err := store.SetEnabled(ctx, chat, true)
	if err != nil || !state.Enabled || state.Revision != 0 {
		t.Fatalf("enable: %+v %v", state, err)
	}
	tec := state.EnabledSince
	clock = clock.Add(time.Second)
	state, err = store.SetEnabled(ctx, chat, true)
	if err != nil || state.EnabledSince != tec {
		t.Fatal("repeat enable reset the capture window")
	}
	apply(2, Mutation{MessageID: 2, Text: "old history", PublishedAt: tec - 1})
	apply(15, post(8, "first post"))
	a := list(Cursor{}, 1)
	if len(a.Items) != 1 || a.Items[0].MessageID != 8 || a.Next.Revision != 1 {
		t.Fatal("first post or revision missing")
	}
	apply(11, post(7, "late post"))
	b := list(a.Next, 1)
	if len(b.Items) != 1 || b.Items[0].MessageID != 7 || b.Next.Revision != 2 {
		t.Fatal("late arrival was skipped by the commit cursor")
	}
	apply(16, post(8, "edited"))
	apply(16, post(8, "duplicate"))
	apply(14, post(8, "stale"))
	c := list(b.Next, 10)
	if len(c.Items) != 1 || c.Items[0].Text != "edited" || c.Next.Revision != 3 {
		t.Fatal("edit did not replace the original or old PTS was applied")
	}
	apply(17, post(8, ""))
	clear := list(c.Next, 10)
	if len(clear.Items) != 1 || !clear.Items[0].Deleted || clear.Items[0].Text != "" {
		t.Fatal("caption clear did not retract text")
	}
	apply(18, post(8, "restored caption"))
	restored := list(clear.Next, 10)
	if len(restored.Items) != 1 || restored.Items[0].Deleted || restored.Items[0].Text != "restored caption" {
		t.Fatal("new caption could not replace an empty caption")
	}
	if _, err := store.SetEnabled(ctx, chat, false); err != nil {
		t.Fatal(err)
	}
	apply(19, post(9, "while paused"))
	apply(21, Mutation{MessageID: 7, Deleted: true}, Mutation{MessageID: 8, Deleted: true})
	first := list(restored.Next, 1)
	second := list(first.Next, 1)
	if !first.HasMore || len(first.Items) != 1 || len(second.Items) != 1 ||
		first.Items[0].MessageID == second.Items[0].MessageID {
		t.Fatal("multi-delete changes could not be paged")
	}
	for _, source := range []Source{first.Items[0], second.Items[0]} {
		if !source.Deleted || source.Text != "" {
			t.Fatal("withdrawn text still returned while paused")
		}
	}
	if _, err := store.SetEnabled(ctx, chat, true); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 2)
	for i := range 2 {
		go func() { done <- store.Apply(ctx, chat, int64(30+i), []Mutation{post(int64(10+i), "concurrent post")}) }()
	}
	if errA, errB := <-done, <-done; errA != nil || errB != nil {
		t.Fatalf("concurrent archive writes: %v %v", errA, errB)
	}
	concurrent := list(second.Next, 10)
	if len(concurrent.Items) != 2 || concurrent.Items[0].Revision+1 != concurrent.Items[1].Revision {
		t.Fatal("concurrent posts did not receive distinct monotonic revisions")
	}

	other := tenant.WithContext(t.Context(), tenant.Context{TenantID: "other"})
	if _, err := store.List(other, chat, Cursor{}, 10); !errors.Is(err, tenant.ErrCrossTenantAccess) {
		t.Fatalf("other tenant accessed archive: %v", err)
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM managed_chats WHERE tenant_id = ? AND id = ?", chat.TenantID, chat.ID); err != nil {
		t.Fatal(err)
	}
	if got := list(Cursor{}, 10); len(got.Items) != 0 {
		t.Fatal("unbind did not cascade to archived text")
	}
	if _, err := store.SetEnabled(ctx, chat, true); !errors.Is(err, ErrArchiveChatUnavailable) {
		t.Fatalf("archive activated on an unbound asset: %v", err)
	}
}
