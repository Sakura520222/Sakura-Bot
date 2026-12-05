// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/channelidentity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestMySQLLegacyChannelBackfill(t *testing.T) {
	ctx := t.Context()
	store := isolatedMySQLWikiStore(t)
	manager := &db.Manager{DB: store.DB}
	if err := manager.InitMainDatabase(ctx); err != nil {
		t.Fatal(err)
	}
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := store.DB.ExecContext(ctx, stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	const chat = int64(-1000000000042)
	const asset = "01900000000070008000000000000089"
	const other = "019000000000700080000000000000aa"
	exec(`INSERT INTO managed_chats(id,tenant_id,community_id,telegram_chat_id) VALUES(?,?,?,?)`, asset, tenant.DefaultTenantID, tenant.DefaultCommunityID, chat)
	exec(`INSERT INTO wiki_channels(id,title,username,config,coverage,updated_at) VALUES('42','Fixture','fixture_news','{}','{}',NOW())`)
	exec(`INSERT INTO wiki_channel_aliases(alias,channel_id) VALUES('other_name','42')`)
	exec(`INSERT INTO channel_profiles(channel_id) VALUES('other_name')`)
	exec(`INSERT INTO summary_watermarks(tenant_id,channel_key,last_summary_at) VALUES(?, '42', NOW())`, tenant.DefaultTenantID)
	for range 65 {
		exec(`INSERT INTO summaries(channel_id,summary_text) VALUES('https://t.me/fixture_news','fixture')`)
	}
	exec(`INSERT INTO summaries(channel_id,summary_text) VALUES('@changed_owner','ambiguous'),('https://t.me/+11112222','private')`)
	exec(`INSERT INTO summaries(channel_id,summary_text,tenant_id) VALUES('42','foreign',?)`, other)
	file := filepath.Join(t.TempDir(), "bot.peers.json")
	if err := os.WriteFile(file, []byte(`{"peers":[{"kind":"channel","raw_id":42,"marked_id":-1000000000042,"username":"fixture_news","active_usernames":["changed_owner"]},{"kind":"channel","raw_id":43,"username":"changed_owner"},{"kind":"user","raw_id":1,"username":"fixture_news"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	apply := func() channelidentity.Report {
		t.Helper()
		r, err := channelidentity.Backfill(ctx, store.DB, []string{"42"}, []string{file})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	report := apply()
	if report.Updated != 68 || report.Unresolved != 1 || report.Conflicts != 1 {
		t.Fatalf("backfill %+v", report)
	}
	if again := apply(); again.Updated != 0 {
		t.Fatalf("repeat %+v", again)
	}
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := store.DB.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if count(`SELECT COUNT(*) FROM summaries WHERE tenant_id=? AND telegram_chat_id=? AND managed_chat_id=?`, tenant.DefaultTenantID, chat, asset) != 65 ||
		count(`SELECT COUNT(*) FROM summaries WHERE tenant_id=? AND telegram_chat_id IS NULL`, other) != 1 ||
		count(`SELECT COUNT(*) FROM channel_id_migration_map WHERE legacy_key LIKE '%11112222%'`) != 0 {
		t.Fatal("unexpected mapping or tenant change")
	}
	current, err := manager.SaveSummary(ctx, db.SummaryInsert{TelegramChatID: chat, ChannelID: "@renamed", SummaryText: "live"})
	if err != nil {
		t.Fatal(err)
	}
	var got string
	if err = store.DB.QueryRowContext(ctx, `SELECT managed_chat_id FROM summaries WHERE id=? AND tenant_id=?`, current, tenant.DefaultTenantID).Scan(&got); err != nil || got != asset {
		t.Fatalf("new write %q %v", got, err)
	}
	otherCtx := tenant.WithContext(ctx, tenant.Context{TenantID: other})
	if r, err := manager.GetSummaryByID(otherCtx, current); err != nil || r != nil {
		t.Fatalf("foreign summary: found=%v err=%v", r != nil, err)
	}
	if n, err := manager.CountSummaries(otherCtx, "", nil, nil); err != nil || n != 1 {
		t.Fatalf("foreign stats: count=%d err=%v", n, err)
	}
	if err := manager.UpdateSummaryMetadata(otherCtx, current, []string{"other"}, nil, "", nil); err != nil {
		t.Fatal(err)
	}
	var keywords sql.NullString
	if err := store.DB.QueryRowContext(ctx, `SELECT keywords FROM summaries WHERE id=?`, current).Scan(&keywords); err != nil || keywords.Valid {
		t.Fatal("cross-tenant update", err)
	}
}

func TestMySQLLegacyChannelBackfillConfirmedRows(t *testing.T) {
	ctx := t.Context()
	dbase := isolatedMySQLWikiStore(t).DB
	manager := &db.Manager{DB: dbase}
	if err := manager.InitMainDatabase(ctx); err != nil {
		t.Fatal(err)
	}
	if err := manager.EnsureAuditSchema(ctx); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) sql.Result {
		t.Helper()
		r, err := dbase.ExecContext(ctx, q, args...)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	check := func(q string, want int, args ...any) {
		t.Helper()
		var n int
		if err := dbase.QueryRowContext(ctx, q, args...).Scan(&n); err != nil || n != want {
			t.Fatalf("count %d want %d: %v", n, want, err)
		}
	}
	const oldChat, newChat = int64(-1000000000090), int64(-1000000000091)
	const oldAsset = "01900000000070008000000000000080"
	const newAsset = "01900000000070008000000000000081"
	const newComm = "01900000000070008000000000000082"
	const tid = tenant.DefaultTenantID
	exec("INSERT INTO communities(id,tenant_id,slug,name) VALUES(?,?,'alternate','Alternate')", newComm, tid)
	exec("INSERT INTO managed_chats(id,tenant_id,community_id,telegram_chat_id) VALUES(?,?,?,?),(?,?,?,?)", oldAsset, tid, tenant.DefaultCommunityID, oldChat, newAsset, tid, newComm, newChat)
	file := filepath.Join(t.TempDir(), "test.peers.json")
	peers := func(raw int) {
		t.Helper()
		if err := os.WriteFile(file, []byte(fmt.Sprintf(`{"peers":[{"kind":"channel","raw_id":%d,"username":"movefixture"}]}`, raw)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	peers(90)
	const alias = "@movefixture"
	for range 65 {
		exec("INSERT INTO summaries(channel_id,summary_text) VALUES(?,'automatic')", alias)
	}
	// Business-owned columns and a partly populated row must never become a
	// migration-owned ID just because they once agreed with an automatic mapping.
	exec("INSERT INTO summaries(channel_id,summary_text,telegram_chat_id,managed_chat_id) VALUES(?,'business',?,?),(?,'partial',?,NULL)", alias, oldChat, oldAsset, alias, oldChat)
	exec("INSERT INTO summary_watermarks(tenant_id,channel_key,last_summary_at,updated_at) VALUES(?,?,'2001-02-03 00:00:00','2004-05-06 00:00:00')", tid, alias)
	apply := func() (channelidentity.Report, error) {
		return channelidentity.Backfill(ctx, dbase, nil, []string{file})
	}
	// Crash the second batch after the business update but before its write
	// receipt is durable. Resuming must start from the last committed row.
	exec("CREATE TRIGGER fixture_backfill_interrupt BEFORE INSERT ON channel_backfill_writes FOR EACH ROW BEGIN IF NEW.source_table='summaries' AND NEW.row_hash=UNHEX(SHA2('65',256)) THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='synthetic stop'; END IF; END")
	if _, err := apply(); err == nil {
		t.Fatal("missing second batch failure")
	}
	check("SELECT COUNT(*) FROM channel_backfill_cursors WHERE tenant_id=? AND source_table='summaries' AND last_key='64'", 1, tid)
	check("SELECT COUNT(*) FROM summaries WHERE tenant_id=? AND id=65 AND telegram_chat_id IS NULL", 1, tid)
	check("SELECT COUNT(*) FROM channel_backfill_writes WHERE tenant_id=? AND source_table='summaries'", 64, tid)
	exec("DROP TRIGGER fixture_backfill_interrupt")
	if _, err := apply(); err != nil {
		t.Fatal(err)
	}
	check("SELECT COUNT(*) FROM channel_backfill_cursors WHERE tenant_id=? AND source_table='summaries' AND last_key=''", 1, tid)
	check("SELECT COUNT(*) FROM summaries WHERE tenant_id=? AND telegram_chat_id=? AND managed_chat_id=?", 67, tid, oldChat, oldAsset)
	// Preserve edits made after the automatic backfill, including an explicit
	// NULL and a changed original reference that resolves to the same channel.
	exec("UPDATE summaries SET telegram_chat_id=NULL WHERE tenant_id=? AND id=1", tid)
	exec("UPDATE summaries SET channel_id='movefixture' WHERE tenant_id=? AND id=2", tid)
	peers(91)
	if _, err := apply(); err != nil {
		t.Fatal(err)
	}
	owner := tenant.DefaultSelfHostedContext("fixture_owner", "en-US")
	ownerCtx := tenant.WithContext(ctx, owner)
	pending, _, err := channelidentity.Pending(ownerCtx, dbase, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	var confirmed bool
	for _, m := range pending {
		if m.Reference == alias && m.Status == "conflict" {
			if err := channelidentity.Confirm(ownerCtx, dbase, m.ID, m.Version, newAsset); err != nil {
				t.Fatal(err)
			}
			confirmed = true
		}
	}
	if !confirmed {
		t.Fatalf("no ambiguous mapping for owner: %+v", pending)
	}
	r, err := apply()
	if err != nil || r.Updated != 64 || r.Conflicts != 4 {
		t.Fatalf("repair %+v: %v", r, err)
	}
	check("SELECT COUNT(*) FROM summaries WHERE tenant_id=? AND telegram_chat_id=? AND managed_chat_id=? AND community_id=?", 63, tid, newChat, newAsset, newComm)
	check("SELECT COUNT(*) FROM summaries WHERE tenant_id=? AND summary_text IN ('business','partial') AND telegram_chat_id=? AND managed_chat_id=?", 2, tid, oldChat, oldAsset)
	check("SELECT COUNT(*) FROM summaries WHERE tenant_id=? AND id=1 AND telegram_chat_id IS NULL AND managed_chat_id=?", 1, tid, oldAsset)
	check("SELECT COUNT(*) FROM summaries WHERE tenant_id=? AND id=2 AND channel_id='movefixture' AND telegram_chat_id=?", 1, tid, oldChat)
	check("SELECT COUNT(*) FROM summary_watermarks WHERE tenant_id=? AND telegram_chat_id=? AND managed_chat_id=? AND last_summary_at='2001-02-03' AND updated_at='2004-05-06'", 1, tid, newChat, newAsset)
	r, err = apply()
	if err != nil || r.Updated != 0 || r.Conflicts != 4 {
		t.Fatalf("repeat repair %+v: %v", r, err)
	}
	const replacement = "01900000000070008000000000000083"
	exec(`DELETE FROM managed_chats WHERE tenant_id=? AND id=?`, tid, newAsset)
	exec(`INSERT INTO managed_chats(id,tenant_id,community_id,telegram_chat_id) VALUES(?,?,?,?)`, replacement, tid, tenant.DefaultCommunityID, newChat)
	if _, err := apply(); err != nil {
		t.Fatal(err)
	}
	check(`SELECT COUNT(*) FROM channel_id_migration_map WHERE tenant_id=? AND legacy_key=?
		AND telegram_chat_id=? AND managed_chat_id=? AND source='owner_confirmed' AND status='conflict'`,
		1, tid, channelidentity.MapKey(alias), newChat, newAsset)
	check(`SELECT COUNT(*) FROM summaries WHERE tenant_id=? AND telegram_chat_id=? AND managed_chat_id=? AND community_id=?`, 63, tid, newChat, newAsset, newComm)
	check(`SELECT COUNT(*) FROM summaries WHERE tenant_id=? AND managed_chat_id=?`, 0, tid, replacement)
}
