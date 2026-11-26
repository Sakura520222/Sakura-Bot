// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	originalguard "github.com/Sakura520222/Sakura-Bot/internal/db/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/guardstate"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLGuardTenantSubjects(t *testing.T) {
	ctx := t.Context()
	raw := isolatedMySQLWikiStore(t).DB
	manager := &db.Manager{DB: raw}
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	legacy := originalguard.New(raw)
	must(legacy.Initialize(ctx))
	must(manager.InitMainDatabase(ctx))
	pdb := manager.PlatformDB()
	ids := identity.NewService(pdb, database.DialectMySQL)
	repo := tenantstore.NewRepository(pdb)
	foreign, c, e := repo.CreateTenant(ctx, "guard-b", "Guard B", "en-US", "UTC")
	must(e)
	sqlExec := func(q string, args ...any) { t.Helper(); _, e := raw.ExecContext(ctx, q, args...); must(e) }
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		must(raw.QueryRowContext(ctx, q, args...).Scan(&n))
		return n
	}
	type fixture struct {
		c       context.Context
		chat    tenant.ManagedChat
		session *identity.SessionTokens
	}
	makeFixture := func(tid, cid string, chat int64) fixture {
		t.Helper()
		uid := database.NewUUIDv7Hex()
		sqlExec(`INSERT INTO platform_users(id,username,display_name) VALUES(?,?,'fixture')`, uid, uid)
		sqlExec(`INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,'tenant_owner','active')`, tid, uid)
		c := tenant.WithContext(ctx, tenant.Context{TenantID: tid, CommunityID: cid, ActorID: uid, Roles: []string{tenant.RoleTenantOwner}})
		session, e := ids.IssueSessionForPrincipal(c, identity.Principal{UserID: uid, TenantID: tid, Roles: []string{tenant.RoleTenantOwner}}, "192.0.2.1", "fixture")
		must(e)
		asset, e := repo.BindManagedChat(c, cid, chat, tenant.ChatTypeSupergroup, "group", "")
		must(e)
		return fixture{c, *asset, session}
	}
	a := makeFixture(tenant.DefaultTenantID, tenant.DefaultCommunityID, -1000000000040)
	b := makeFixture(foreign.ID, c.ID, -1000000000041)
	s := New(Deps{DB: manager, Identity: ids, TenantRepo: repo, ControlPlane: true, Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\n"), Logger: webTestLogger()})
	call := func(target, caller fixture, method, kind, suffix string, enable bool, want int) managedguard.SubjectPage {
		t.Helper()
		body, _ := json.Marshal(map[string]bool{"enabled": enable})
		req := httptest.NewRequest(method, "https://guard.example.com/api/v1/communities/"+target.chat.CommunityID+"/managed-chats/"+target.chat.ID+"/guard/subjects/"+kind+suffix, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://guard.example.com")
		req.Header.Set("X-CSRF-Token", caller.session.CSRFToken)
		req.AddCookie(&http.Cookie{Name: cookieNameHTTPS, Value: caller.session.AccessToken})
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s got %d: %s", method, kind, w.Code, w.Body.String())
		}
		var env struct{ Data managedguard.SubjectPage }
		_ = json.Unmarshal(w.Body.Bytes(), &env)
		return env.Data
	}
	const user = 42
	for i := 0; i < 65; i++ {
		sqlExec(`INSERT INTO moderation_blacklist(user_id,source_chat_id,case_id,payload,reviewer_actor,first_seen_at,last_seen_at) VALUES(?,?,'source','{}','original',NOW(),NOW())`, 1000+i, a.chat.TelegramChatID)
	}
	sqlExec(`CREATE TRIGGER fixture_guard_backfill BEFORE INSERT ON guard_subject_blocks FOR EACH ROW BEGIN IF NEW.user_id=1064 THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture'; END IF; END`)
	n, e := guardstate.Import(ctx, raw)
	if e == nil || n != 64 {
		t.Fatal("partial batch was not checkpointed", n, e)
	}
	sqlExec(`DROP TRIGGER fixture_guard_backfill`)
	n, e = guardstate.Import(ctx, raw)
	must(e)
	if n != 1 {
		t.Fatal("wrong backfill", n)
	}
	page := call(a, a, "GET", "block", "", false, 200)
	if len(page.Users) != 50 || page.Next == "" {
		t.Fatal("legacy page", page)
	}
	if n := len(call(a, a, "GET", "block", "?after="+page.Next, false, 200).Users); n != 15 {
		t.Fatal("second page", n)
	}
	call(a, b, "GET", "block", "", false, 404)
	if p := call(b, b, "GET", "block", "", false, 200); len(p.Users) != 0 {
		t.Fatal("leaked list")
	}
	call(b, b, "PUT", "block", "/42", true, 200)
	if count(`SELECT COUNT(*) FROM moderation_blacklist WHERE user_id=42`) != 0 {
		t.Fatal("foreign original mirror")
	}
	call(a, a, "PUT", "block", "/42", true, 200)
	if count(`SELECT COUNT(*) FROM moderation_blacklist WHERE user_id=42`) != 1 || count(`SELECT COUNT(*) FROM guard_subject_blocks WHERE user_id=42`) != 2 {
		t.Fatal("expected two scoped records")
	}
	runtime := s.deps.ManagedGuard
	policy, e := runtime.Policy(a.c, a.chat)
	must(e)
	policy.Mode = "delete"
	policy, e = runtime.Configure(a.c, a.chat, policy)
	must(e)
	msg := managedguard.Message{ID: 1, Sender: user, Bot: 5, Update: 1, Published: time.Now().Unix() + 1, Changed: time.Now().Unix() + 2}
	hit, e := runtime.Observe(a.c, a.chat, msg)
	must(e)
	if hit == nil || hit.RuleID != "tenant_block" {
		t.Fatal("missing blacklist case")
	}
	call(a, a, "PUT", "exempt", "/42", true, 200)
	called := false
	must(runtime.Complete(a.c, a.chat, *hit, func() (string, error) { called = true; return "deleted", nil }))
	if called {
		t.Fatal("new exemption ignored")
	}
	// A failed mirror write must not leave the original administrator's deletion half applied.
	sqlExec(`CREATE TRIGGER fixture_guard_delete BEFORE DELETE ON guard_subject_blocks FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture'`)
	call(a, a, "PUT", "block", "/42", false, 503)
	if count(`SELECT COUNT(*) FROM moderation_blacklist WHERE user_id=42`) != 1 {
		t.Fatal("lost original block on rollback")
	}
	sqlExec(`DROP TRIGGER fixture_guard_delete`)
	call(a, a, "PUT", "block", "/42", false, 200)
	if count(`SELECT COUNT(*) FROM guard_subject_blocks WHERE user_id=42`) != 1 {
		t.Fatal("cross-tenant deletion")
	}
	sqlExec(`DELETE FROM moderation_blacklist WHERE user_id=1000`)
	_, e = guardstate.Import(ctx, raw)
	must(e)
	if count(`SELECT COUNT(*) FROM guard_subject_blocks WHERE tenant_id=? AND user_id=1000`, tenant.DefaultTenantID) != 0 {
		t.Fatal("stale rollback-era row")
	}
	for _, f := range []fixture{a, b} {
		caseID, appeal := database.NewUUIDv7Hex(), database.NewUUIDv7Hex()
		sqlExec(`INSERT INTO moderation_cases(tenant_id,community_id,id,event_key,chat_id,user_id,action,status,payload,created_at,updated_at) VALUES(?,?,?,?,?,?,'ban','pending','{}',NOW(),NOW())`, f.chat.TenantID, f.chat.CommunityID, caseID, caseID, f.chat.TelegramChatID, user)
		sqlExec(`INSERT INTO moderation_appeals(tenant_id,id,case_id,chat_id,user_id,status,payload,retry_at,created_at,updated_at) VALUES(?,?,?,?,?,'open','{}',NOW(),NOW(),NOW())`, f.chat.TenantID, appeal, caseID, f.chat.TelegramChatID, user)
		must(legacy.WithLock(f.c, user, func(store *originalguard.Store) error {
			_, e := store.SaveInput(f.c, user, appeal, "input", map[string]string{"tenant": f.chat.TenantID}, database.NewUUIDv7Hex())
			return e
		}))
		must(legacy.VerificationHeartbeat(f.c, "same_name", f.chat.TelegramChatID*-1))
		must(legacy.Reader(f.c, func(store *originalguard.Store) error {
			row, e := store.Input(f.c, user)
			if e == nil && (row == nil || row["payload"].(map[string]any)["tenant"] != f.chat.TenantID) {
				t.Fatal("appeal scope:", strconv.FormatInt(user, 10))
			}
			return e
		}))
	}
	if count(`SELECT COUNT(*) FROM guard_verifier_presence WHERE username='same_name'`) != 2 || count(`SELECT COUNT(*) FROM guard_appeal_drafts WHERE actor_id=?`, user) != 2 {
		t.Fatal("shared subject collisions")
	}
	must(legacy.WithLock(a.c, user, func(_ *originalguard.Store) error {
		bounded, cancel := context.WithTimeout(b.c, 2*time.Second)
		defer cancel()
		return legacy.WithLock(bounded, user, func(_ *originalguard.Store) error { return nil })
	}))
}
