// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package userbotpool

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/go-sql-driver/mysql"
	_ "modernc.org/sqlite"
)

type mockTransport struct {
	login  func(context.Context, int64, Dialog) error
	read   func(context.Context, Access, tenant.ManagedChat, Peer, Job) (Page, []byte, error)
	logout func(context.Context, Access) error
}

func (m mockTransport) Login(c context.Context, id int64, d Dialog) error { return m.login(c, id, d) }
func (m mockTransport) Read(c context.Context, a Access, ch tenant.ManagedChat, p Peer, j Job) (Page, []byte, error) {
	return m.read(c, a, ch, p, j)
}
func (m mockTransport) Logout(c context.Context, a Access) error { return m.logout(c, a) }

func openUserBotMySQLFixture(t *testing.T) (*sql.DB, *mysql.Config) {
	t.Helper()
	dsn := os.Getenv("MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("MYSQL_TEST_DSN is not configured")
	}
	dc, e := mysql.ParseDSN(dsn)
	if e != nil {
		t.Fatal(e)
	}
	dc.DBName = ""
	admin, e := sql.Open("mysql", dc.FormatDSN())
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = admin.Close() })
	name := "sakura_userbot_test_" + database.NewUUIDv7Hex()
	if _, e = admin.Exec("CREATE DATABASE " + name + " CHARACTER SET utf8mb4"); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		if _, e := admin.Exec("DROP DATABASE " + name); e != nil {
			t.Error(e)
		}
	})
	dc.DBName = name
	db, e := sql.Open("mysql", dc.FormatDSN())
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, dc
}

func TestMySQLHostedUserBotLifecycle(t *testing.T) {
	db, fixture := openUserBotMySQLFixture(t)
	name := fixture.DBName
	ctx := t.Context()
	all := tenantstore.P0Migrations()
	through := func(version int) {
		t.Helper()
		var migrations []database.Migration
		for _, m := range all {
			if m.Version <= version {
				migrations = append(migrations, m)
			}
		}
		runner, err := database.NewMigrationRunner(migrations...)
		if err != nil {
			t.Fatal(err)
		}
		runner.LockName = name
		if _, err = runner.Apply(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	through(50)
	pdb := database.NewPlatformDB(db)
	repo := tenantstore.NewRepository(pdb)
	checkLegacyRule := seedLegacyForwarding(t, db, repo)
	through(51)
	checkLegacyMedia := seedLegacyMedia(t, db, repo)
	migration, e := database.NewMigrationRunner(all...)
	if e != nil {
		t.Fatal(e)
	}
	migration.LockName = name
	if _, e = migration.Apply(ctx, db); e != nil {
		t.Fatal(e)
	}
	if again, e := migration.Apply(ctx, db); e != nil || len(again.Applied) > 0 {
		t.Fatalf("repeat %+v %v", again, e)
	}
	checkLegacyRule()
	checkLegacyMedia()
	dir := t.TempDir()
	env := filepath.Join(dir, ".env")
	if e = os.WriteFile(env, []byte("SAKURA_DEPLOY_MODE=saas\nSAKURA_HOSTED_USERBOTS=true\nSAKURA_MASTER_KEK=v1:synthetic-userbot-test-key-value\nTELEGRAM_BOT_TOKEN=81:test\nTELEGRAM_WEBHOOK_SECRET=test-secret\n"), 0600); e != nil {
		t.Fatal(e)
	}
	cfg := config.New(env, filepath.Join(dir, "config.json"))
	s, e := Open(cfg, pdb, database.DialectMySQL)
	if e != nil || s == nil {
		t.Fatalf("open worker: %v", e)
	}
	worker2, e := Open(cfg, pdb, database.DialectMySQL)
	if e != nil {
		t.Fatal(e)
	}
	ident := identity.NewService(pdb, database.DialectMySQL)
	register := func(name string, tg int64) (context.Context, string, *identity.SessionTokens) {
		code := "TEST-" + name
		if _, e := ident.CreateInviteCode(ctx, "", code, 1, time.Hour); e != nil {
			t.Fatal(e)
		}
		u, e := ident.RegisterWithInvite(ctx, code, name, name, "SyntheticStrongPass123", name, "en-US", "", "")
		if e != nil {
			t.Fatal(e)
		}
		c := tenant.WithContext(ctx, tenant.Context{TenantID: u.Principal.TenantID, ActorID: u.Principal.UserID, Roles: u.Principal.Roles})
		if _, e := s.Enroll(c, true); !errors.Is(e, ErrIdentity) {
			t.Fatalf("unlinked Telegram identity: %v", e)
		}
		if e := ident.LinkTelegram(ctx, u.SessionID, u.AccessToken, identity.TelegramOIDCProfile{TelegramID: tg, Subject: "sub-" + name}); e != nil {
			t.Fatal(e)
		}
		if _, e := s.Enroll(c, true); !errors.Is(e, billing.ErrEntitlementExceeded) {
			t.Fatalf("free plan: %v", e)
		}
		if _, e := s.bill.UpsertSubscription(c, "pro", time.Now(), nil); e != nil {
			t.Fatal(e)
		}
		com, e := repo.DefaultCommunityID(c)
		if e != nil {
			t.Fatal(e)
		}
		return c, com, u
	}
	a, com, oldSession := register("alice", 1001)
	b, _, foreignSession := register("bob", 1002)
	if _, e := s.Enroll(a, false); !errors.Is(e, ErrInput) {
		t.Fatalf("consent not checked %v", e)
	}
	id, e := s.Enroll(a, true)
	if e != nil {
		t.Fatal(e)
	}
	stale, ok, e := s.take(ctx, false, false, false)
	if e != nil || !ok {
		t.Fatalf("first lease %v", e)
	}
	if _, ok, e := worker2.take(ctx, false, false, false); e != nil || ok {
		t.Fatalf("concurrent lease %v", e)
	}
	if e := s.publish(ctx, stale, Prompt{Kind: "qr", QR: []byte("old-qr"), Until: time.Now().Add(time.Minute).UnixMilli()}); e != nil {
		t.Fatal(e)
	}
	if _, e := db.Exec(`UPDATE tenant_userbots SET lease_until=0 WHERE id=?`, id); e != nil {
		t.Fatal(e)
	}
	const rawSession = "synthetic-session-NEVER-PLAINTEXT"
	shown := make(chan struct{})
	proceed := make(chan struct{})
	done := make(chan error, 1)
	mock := mockTransport{login: func(c context.Context, expected int64, d Dialog) error {
		if expected != 1001 {
			return ErrMismatch
		}
		if e := d.Guard(c); e != nil {
			return e
		}
		if e := d.ShowQR(c, []byte("synthetic-qr-payload"), time.Now().Add(time.Minute)); e != nil {
			return e
		}
		close(shown)
		select {
		case <-c.Done():
			return c.Err()
		case <-proceed:
		}
		proof, e := d.SRP(c, SRPParameters{Salt1: []byte("synthetic"), Salt2: []byte("salt"), G: 3, P: bytes.Repeat([]byte{1}, 256), B: []byte{2}})
		if e != nil {
			return e
		}
		if len(proof.A) != 256 || len(proof.M1) != 32 {
			return ErrInput
		}
		return d.Accept(c, []byte(rawSession))
	}}
	go func() { _, e := worker2.Step(ctx, mock); done <- e }()
	select {
	case <-shown:
	case e := <-done:
		t.Fatalf("login failed early %v", e)
	case <-time.After(10 * time.Second):
		t.Fatal("QR never shown")
	}
	if e := s.publish(ctx, stale, Prompt{Kind: "qr"}); !errors.Is(e, ErrLease) {
		t.Fatalf("retired worker overwrote QR: %v", e)
	}
	p, e := s.Prompt(a, id)
	if e != nil || string(p.QR) != "synthetic-qr-payload" {
		t.Fatalf("current prompt: %v", e)
	}
	p, e = s.Prompt(b, id)
	if e != nil || len(p.QR) > 0 {
		t.Fatalf("foreign QR: %v", e)
	}
	close(proceed)
	end := time.Now().Add(10 * time.Second)
	for time.Now().Before(end) {
		p, e = s.Prompt(a, id)
		if e != nil {
			t.Fatal(e)
		}
		if p.Kind == "srp" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if p.Kind != "srp" {
		t.Fatal("SRP challenge missing")
	}
	proof := Proof{Nonce: p.Nonce, A: bytes.Repeat([]byte{0x91}, 256), M1: bytes.Repeat([]byte{0x34}, 32)}
	if e := s.SubmitProof(b, id, proof); !errors.Is(e, ErrConflict) {
		t.Fatalf("foreign proof accepted %v", e)
	}
	if err := ident.RevokeAccessSession(ctx, oldSession.AccessToken); err != nil {
		t.Fatal(err)
	}
	active, err := ident.IssueSessionForPrincipal(ctx, oldSession.Principal, "", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	expired, err := ident.IssueSessionForPrincipal(ctx, oldSession.Principal, "", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE auth_sessions SET access_until=UTC_TIMESTAMP(6)-INTERVAL 1 MINUTE
		WHERE tenant_id=? AND id=?`, oldSession.Principal.TenantID, expired.SessionID); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []struct{ name, sessionID string }{
		{"empty", ""},
		{"foreign", foreignSession.SessionID},
		{"revoked", oldSession.SessionID},
		{"expired", expired.SessionID},
	} {
		if err := s.SubmitProofForSession(a, id, proof, invalid.sessionID); !errors.Is(err, ErrIdentity) {
			t.Fatalf("%s session did not fail the identity gate: %v", invalid.name, err)
		}
	}
	var noProof bool
	if err := db.QueryRowContext(ctx, `SELECT proof_box IS NULL FROM tenant_userbots WHERE tenant_id=? AND id=?`, oldSession.Principal.TenantID, id).Scan(&noProof); err != nil || !noProof {
		t.Fatalf("an invalid session stored a proof: %v", err)
	}
	if err := s.SubmitProofForSession(a, id, proof, active.SessionID); err != nil {
		t.Fatal(err)
	}
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	var stored string
	if e := db.QueryRow(`SELECT session_box FROM tenant_userbots WHERE id=? AND state='ready' AND proof_box IS NULL AND prompt_box IS NULL`, id).Scan(&stored); e != nil || strings.Contains(stored, rawSession) {
		t.Fatalf("session not protected %v", e)
	}
	chat, e := repo.BindManagedChat(a, com, -1001234567890, tenant.ChatTypeChannel, "fixture", "Fixture")
	if e != nil {
		t.Fatal(e)
	}
	exerciseHostedForwarding(t, db, cfg, s, worker2, a, b, com, id, *chat, rawSession)
	exerciseHostedMedia(t, db, cfg, s, worker2, a, b, com, id, *chat, rawSession)
	nativeTarget, e := repo.BindManagedChat(a, com, -1001234567921, tenant.ChatTypeChannel, "Native private target", "")
	if e != nil {
		t.Fatal(e)
	}
	exerciseHostedNative(t, db, cfg, s, worker2, a, b, com, id, *nativeTarget, rawSession)
	if _, e := s.StartHistory(a, id, com, chat.ID, 4, 10, true, ""); !errors.Is(e, ErrNotFound) {
		t.Fatalf("disabled archive %v", e)
	}
	if _, e := s.archive.SetEnabled(a, *chat, true); e != nil {
		t.Fatal(e)
	}
	if _, e := s.StartHistory(b, id, com, chat.ID, 4, 10, true, ""); !errors.Is(e, ErrNotFound) {
		t.Fatalf("foreign backfill %v", e)
	}
	job, e := s.StartHistory(a, id, com, chat.ID, 4, 10, true, "")
	if e != nil {
		t.Fatal(e)
	}
	const hash int64 = 789123456789
	marker := time.Now().Add(-48 * time.Hour).Unix()
	mock.read = func(c context.Context, acc Access, target tenant.ManagedChat, peer Peer, j Job) (Page, []byte, error) {
		if e := acc.Guard(c); e != nil {
			return Page{}, nil, e
		}
		if string(acc.Session) != rawSession || acc.Expected != 1001 || target.ID != chat.ID || peer.ID != 0 {
			return Page{}, nil, ErrMismatch
		}
		checkOnline := func(want int64) {
			t.Helper()
			ready, online, err := PlatformOnlineCounts(c, pdb)
			if err != nil || ready != 1 || online != want {
				t.Fatalf("hosted connection counts ready=%d online=%d want=%d: %v", ready, online, want, err)
			}
		}
		// A lease alone and an observation from its retired owner both stay offline.
		s.recordConnection(c, stale, true)
		checkOnline(0)
		func() {
			stop := acc.observeConnection(c, func() bool { return true })
			defer stop()
			checkOnline(1)
			s.recordConnection(c, stale, false)
			checkOnline(1)
			if _, err := db.ExecContext(c, `UPDATE tenant_userbots SET online_until=0 WHERE id=?`, id); err != nil {
				t.Fatal(err)
			}
			checkOnline(0)
			acc.online(c, true)
			checkOnline(1)
		}()
		checkOnline(0)
		return Page{Seen: 1, Offset: 150, Peer: Peer{1234567890, hash}, Items: []knowledgearchive.Mutation{{MessageID: 150, PublishedAt: marker, ChangedAt: marker, Text: "historical fixture"}}}, acc.Session, nil
	}
	if ok, e := s.Step(ctx, mock); e != nil || !ok {
		t.Fatalf("first page %v", e)
	}
	if e := db.QueryRow(`SELECT peer_box FROM userbot_peer_cache WHERE account_id=? AND managed_chat_id=?`, id, chat.ID).Scan(&stored); e != nil || strings.Contains(stored, "789123456789") {
		t.Fatalf("peer not sealed %v", e)
	}
	if _, e := db.Exec(`UPDATE tenant_userbots SET next_ms=0 WHERE id=?`, id); e != nil {
		t.Fatal(e)
	}
	mock.read = func(c context.Context, acc Access, target tenant.ManagedChat, peer Peer, j Job) (Page, []byte, error) {
		if e := acc.Guard(c); e != nil {
			return Page{}, nil, e
		}
		if peer.Hash != hash || j.Offset != 150 || j.ID != job {
			return Page{}, nil, ErrProtected
		}
		return Page{Done: true, Seen: 1, Offset: 149, Peer: peer, Items: []knowledgearchive.Mutation{{MessageID: 150, PublishedAt: marker, ChangedAt: marker, Text: "must not overwrite"}}}, acc.Session, nil
	}
	if ok, e := worker2.Step(ctx, mock); e != nil || !ok {
		t.Fatalf("failover page %v", e)
	}
	jobs, e := s.Jobs(a, id)
	if e != nil || len(jobs) != 1 || jobs[0].State != "completed" || jobs[0].Saved != 1 {
		t.Fatalf("jobs %+v %v", jobs, e)
	}
	var content string
	if e := db.QueryRow(`SELECT content FROM private_knowledge_sources WHERE managed_chat_id=? AND telegram_message_id=150`, chat.ID).Scan(&content); e != nil || content != "historical fixture" {
		t.Fatal("archive history changed")
	}
	// Pausing then immediately reopening an archive still withdraws the earlier import grant.
	pending, e := s.StartHistory(a, id, com, chat.ID, 4, 10, true, "https://t.me/+synthetic-invite")
	if e != nil {
		t.Fatal(e)
	}
	var hint string
	if e := db.QueryRow(`SELECT invite_box FROM userbot_history_jobs WHERE id=?`, pending).Scan(&hint); e != nil || strings.Contains(hint, "synthetic-invite") {
		t.Fatal("private invite was not sealed")
	}
	if _, e := s.archive.SetEnabled(a, *chat, false); e != nil {
		t.Fatal(e)
	}
	if _, e := s.archive.SetEnabled(a, *chat, true); e != nil {
		t.Fatal(e)
	}
	var cancelled bool
	if e := db.QueryRow(`SELECT state='cancelled' AND invite_box IS NULL FROM userbot_history_jobs WHERE id=?`, pending).Scan(&cancelled); e != nil || !cancelled {
		t.Fatal("archive pause did not withdraw prior grant")
	}
	if e := s.Disable(b, id); !errors.Is(e, ErrNotFound) {
		t.Fatalf("cross-tenant disable %v", e)
	}
	exerciseLiveForwarding(t, db, s, worker2, a, com, id, *chat, rawSession)
	if e := s.Disable(a, id); e != nil {
		t.Fatal(e)
	}
	var cachedSources int
	if e := db.QueryRow(`SELECT COUNT(*) FROM userbot_external_peer_cache WHERE account_id=?`, id).Scan(&cachedSources); e != nil || cachedSources != 0 {
		t.Fatalf("external peer retained after revocation: %d %v", cachedSources, e)
	}
	if _, e := s.StartHistory(a, id, com, chat.ID, 4, 10, true, ""); !errors.Is(e, ErrNotFound) {
		t.Fatalf("disabled account admitted work %v", e)
	}
	mock.logout = func(c context.Context, acc Access) error {
		if string(acc.Session) != rawSession {
			return ErrMismatch
		}
		return acc.Guard(c)
	}
	if ok, e := worker2.Step(ctx, mock); e != nil || !ok {
		t.Fatalf("remote logout %v", e)
	}
	var purged bool
	if e := db.QueryRow(`SELECT session_box IS NULL FROM tenant_userbots WHERE id=? AND state='disabled'`, id).Scan(&purged); e != nil || !purged {
		t.Fatalf("session retained %v", e)
	}
	if e := s.cleanup(ctx); e != nil {
		t.Fatalf("worker maintenance %v", e)
	}
	var count int
	if e := db.QueryRow(`SELECT COUNT(*) FROM userbot_peer_cache WHERE account_id=?`, id).Scan(&count); e != nil || count != 0 {
		t.Fatal("peer cache retained")
	}
}

func seedLegacyMedia(t *testing.T, db *sql.DB, repo *tenantstore.Repository) func() {
	t.Helper()
	tc, community, err := repo.CreateTenant(t.Context(), "legacy-media", "Legacy external attachment", "en-US", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: tc.ID, CommunityID: community.ID})
	target, err := repo.BindManagedChat(ctx, community.ID, -1001234567010, tenant.ChatTypeChannel, "Fixture target", "")
	if err != nil {
		t.Fatal(err)
	}
	source, rule, mapping := database.NewUUIDv7Hex(), database.NewUUIDv7Hex(), database.NewUUIDv7Hex()
	if _, err = db.Exec(`INSERT INTO external_source_chats(id,tenant_id,community_id,telegram_chat_id,username,source_ref,title)
 VALUES(?,?,?,-1001234567011,'legacy_media','-1001234567011','Fixture source')`, source, tc.ID, community.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO forwarding_rules(id,tenant_id,community_id,external_source,source_userbot,target_asset,mode,sync_edits,delete_policy,enabled,enabled_since,revision,created_by,updated_by)
 VALUES(?,?,?,?,?,?,'copy',TRUE,'mark',FALSE,100,1,'fixture','fixture')`, rule, tc.ID, community.ID, source, database.NewUUIDv7Hex(), target.ID); err != nil {
		t.Fatal(err)
	}
	const legacyJSON = `{"message_id":18,"date":101,"changed":101,"kind":"photo","text":"keep caption","media":{"file_id":"legacy-source-session-reference","file_unique_id":"90118"}}`
	if _, err = db.Exec(`INSERT INTO forward_message_mappings(id,tenant_id,community_id,rule_id,source_chat_id,source_message_id,target_chat_id,bot_id,source_time,source_update,desired_json,applied_json,sync_status,reason_code,updated_at)
 VALUES(?,?,?,?,-1001234567011,18,?,81,101,0,?,'','blocked','external_media_unavailable',105000)`, mapping, tc.ID, community.ID, rule, target.TelegramChatID, legacyJSON); err != nil {
		t.Fatal(err)
	}
	return func() {
		var desired, state, reason, asset string
		var pending bool
		err := db.QueryRow(`SELECT desired_json,sync_status,reason_code,media_asset,media_pending FROM forward_message_mappings WHERE id=?`, mapping).Scan(&desired, &state, &reason, &asset, &pending)
		if err != nil || state != "pending" || reason != "external_media_waiting" || asset != "" || !pending ||
			strings.Contains(desired, "legacy-source-session-reference") || !strings.Contains(desired, "keep caption") || !strings.Contains(desired, "90118") {
			t.Fatalf("V51 attachment upgrade failed: %s %s %v", state, reason, err)
		}
	}
}

func seedLegacyForwarding(t *testing.T, db *sql.DB, repo *tenantstore.Repository) func() {
	t.Helper()
	tc, community, err := repo.CreateTenant(t.Context(), "legacy-rule", "Legacy distribution", "en-US", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: tc.ID, CommunityID: community.ID, ActorID: "fixture"})
	bind := func(chat int64) string {
		asset, err := repo.BindManagedChat(ctx, community.ID, chat, tenant.ChatTypeChannel, "Legacy channel", "")
		if err != nil {
			t.Fatal(err)
		}
		return asset.ID
	}
	source, target := bind(-1001234567007), bind(-1001234567008)
	id := database.NewUUIDv7Hex()
	if _, err := db.Exec(`INSERT INTO forwarding_rules(id,tenant_id,community_id,source_asset,target_asset,mode,sync_edits,delete_policy,enabled,enabled_since,revision,created_by,updated_by)
 VALUES(?,?,?,?,?,'copy',TRUE,'mark',FALSE,100,7,'fixture','fixture')`, id, tc.ID, community.ID, source, target); err != nil {
		t.Fatal(err)
	}
	return func() {
		var present int
		if err := db.QueryRow(`SELECT COUNT(*) FROM forwarding_rules
 WHERE id=? AND source_asset=? AND target_asset=? AND external_source IS NULL AND source_userbot IS NULL AND revision=7 AND enabled=FALSE`,
			id, source, target).Scan(&present); err != nil || present != 1 {
			t.Fatalf("V51 changed an existing managed-channel rule: %d %v", present, err)
		}
	}
}
