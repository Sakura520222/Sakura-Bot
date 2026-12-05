// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/channelindex"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func TestMySQLChannelIndexMainMembership(t *testing.T) {
	withMySQLIngress(t, exerciseIndexMembership)
}
func exerciseIndexMembership(t *testing.T, db *sql.DB, d database.Dialect) {
	ctx := t.Context()
	const bot = int64(719)
	const chatID = int64(-1000000071234)
	const creator = int64(8001)
	var live, degraded atomic.Bool
	live.Store(true)
	var calls atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Peer int64 `json:"chat_id"`
			User int64 `json:"user_id"`
		}
		if r.URL.Path != "/bot719:fixture/getChatMember" || json.NewDecoder(r.Body).Decode(&q) != nil || q.Peer != chatID || q.User != bot {
			t.Error("unexpected outbound Telegram request")
			w.WriteHeader(400)
			return
		}
		calls.Add(1)
		if degraded.Load() {
			w.WriteHeader(503)
			return
		}
		role := "administrator"
		if !live.Load() {
			role = "left"
		}
		fmt.Fprintf(w, `{"ok":true,"result":{"status":%q,"user":{"id":719,"is_bot":true}}}`, role)
	}))
	defer remote.Close()
	dir := t.TempDir()
	env := filepath.Join(dir, ".env")
	if e := os.WriteFile(env, []byte("TELEGRAM_BOT_TOKEN=719:fixture\nTELEGRAM_WEBHOOK_SECRET=index-main-fixture\n"), 0600); e != nil {
		t.Fatal(e)
	}
	cfg := config.New(env, filepath.Join(dir, "config.json"))
	pdb := database.NewPlatformDB(db)
	runtime, e := NewMain(cfg, pdb, d, tg.NewDirectBotAPI(tg.WithDirectBaseURL(remote.URL)), nil)
	if e != nil {
		t.Fatal(e)
	}
	owned, community, e := runtime.repo.CreateTenant(ctx, "membership-index", "Membership", "en-US", "UTC")
	if e != nil {
		t.Fatal(e)
	}
	uid := database.NewUUIDv7Hex()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := db.Exec(q, args...); e != nil {
			t.Fatal(e)
		}
	}
	exec("INSERT INTO platform_users(id,username,display_name) VALUES(?,'index-member','index fixture')", uid)
	exec("INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,'tenant_owner','active')", owned.ID, uid)
	exec("INSERT INTO user_identities(id,user_id,provider,subject) VALUES(?,?,'telegram_oidc','8001')", database.NewUUIDv7Hex(), uid)
	scope := tenant.WithContext(ctx, tenant.Context{TenantID: owned.ID, CommunityID: community.ID, ActorID: uid})
	chat, e := runtime.repo.BindManagedChat(scope, community.ID, chatID, tenant.ChatTypeChannel, "Channel", "")
	if e != nil {
		t.Fatal(e)
	}
	index := channelindex.New(pdb, d)
	proof := func(context.Context, int64, int64) (channelindex.MainProof, error) {
		return channelindex.MainProof{ChatID: chatID, MainBotID: bot, CreatorTelegramID: creator, PublicUsername: "fixture"}, nil
	}
	v, e := index.Enable(scope, community.ID, chat.ID, 0, bot, proof)
	if e != nil {
		t.Fatal(e)
	}
	v, e = index.SetPublic(scope, community.ID, chat.ID, v.Revision, bot, true, proof)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = runtime.archive.SetEnabled(scope, *chat, true); e != nil {
		t.Fatal(e)
	}
	baseline := time.Now().Add(-time.Hour).Unix()
	exec("UPDATE channel_index_enrollments SET started_at=?,verified_at=?,public_since=? WHERE tenant_id=? AND managed_chat_id=?", baseline*1000, baseline*1000, baseline*1000, owned.ID, chat.ID)
	request := func(kind string, id, at, who int64, oldState, newState, secret string, want int) {
		t.Helper()
		u := map[string]any{"id": who, "is_bot": true}
		member := map[string]any{"chat": map[string]any{"id": chatID, "type": "channel"}, "date": at, "from": map[string]any{"id": creator}, "old_chat_member": map[string]any{"status": oldState, "user": u}, "new_chat_member": map[string]any{"status": newState, "user": u}}
		raw, _ := json.Marshal(map[string]any{"update_id": id, kind: member})
		req := httptest.NewRequest("POST", "/webhooks/telegram/bot/main", bytes.NewReader(raw))
		req.SetPathValue("account_id", "main")
		req.Header.Set(botapi.HeaderSecretToken, secret)
		out := httptest.NewRecorder()
		runtime.Handler.ServeHTTP(out, req)
		if out.Code != want {
			t.Fatalf("update %d got HTTP %d want %d (%s)", id, out.Code, want, out.Body.String())
		}
	}
	send := func(id, at int64, oldState, newState string) {
		t.Helper()
		request("my_chat_member", id, at, bot, oldState, newState, "index-main-fixture", 200)
	}
	check := func(rev int64, on, pub bool) {
		t.Helper()
		s, e := index.Get(scope, community.ID, chat.ID)
		if e != nil || s.Revision != rev || s.Enabled != on || s.PublicConsent != pub || !pub && (s.PublicSince != 0 || s.PublicUsername != "") {
			t.Fatalf("registration = %+v / %v", s, e)
		}
	}
	request("my_chat_member", 20, baseline+2, bot, "administrator", "left", "wrong", http.StatusUnauthorized)
	request("chat_member", 21, baseline+2, bot, "administrator", "left", "index-main-fixture", 200)
	request("my_chat_member", 22, baseline+2, bot+1, "administrator", "left", "index-main-fixture", 200)
	check(2, true, true)
	send(24, baseline+3, "administrator", "administrator")
	send(23, baseline+3, "administrator", "left")
	send(80, baseline+2, "administrator", "left")
	check(2, true, true)
	send(25, baseline+4, "administrator", "member")
	send(25, baseline+4, "administrator", "member")
	check(3, false, false)
	send(26, baseline+5, "member", "administrator")
	check(3, false, false)
	v, e = index.Enable(scope, community.ID, chat.ID, 3, bot, proof)
	if e != nil {
		t.Fatal(e)
	}
	send(90, baseline+5, "administrator", "kicked")
	check(4, true, false)
	second := v.VerifiedAt / 1000
	send(91, second, "administrator", "member")
	check(4, true, false)
	if calls.Load() != 1 {
		t.Fatal("same-second overlap was not resolved by the main Bot")
	}
	live.Store(false)
	degraded.Store(true)
	request("my_chat_member", 92, second, bot, "administrator", "left", "index-main-fixture", 503)
	check(4, true, false)
	degraded.Store(false)
	send(92, second, "administrator", "left")
	check(5, false, false)
	// Change the owner grant between live verification and its atomic write.
	v, e = index.Enable(scope, community.ID, chat.ID, 5, bot, proof)
	if e != nil {
		t.Fatal(e)
	}
	chg := channelindex.MainMembershipChange{MainBotID: bot, ChatID: chatID, Date: v.VerifiedAt / 1000, UpdateID: 100, WasAdmin: true}
	e = index.ObserveMainMembership(scope, *chat, chg, func(context.Context, int64, int64) (bool, error) {
		prev, e := index.Disable(scope, community.ID, chat.ID, v.Revision)
		if e != nil {
			return false, e
		}
		_, e = index.Enable(scope, community.ID, chat.ID, prev.Revision, bot, proof)
		return false, e
	})
	if e != nil && !errors.Is(e, channelindex.ErrConflict) {
		t.Fatal(e)
	}
	check(8, true, false)
	fresh, e := index.Get(scope, community.ID, chat.ID)
	if e != nil {
		t.Fatal(e)
	}
	// Promotion arriving before an older demotion proves the same later
	// privilege gap. It requires a fresh owner grant; it never reactivates one.
	send(101, fresh.VerifiedAt/1000+2, "member", "administrator")
	check(9, false, false)
	state, e := runtime.archive.State(scope, *chat)
	if e != nil || !state.Enabled {
		t.Fatal("membership event modified legacy archive", e)
	}
	var audits int
	e = db.QueryRow("SELECT COUNT(*) FROM audit_events WHERE tenant_id=? AND action='channel_index.membership_suspend' AND actor_id='system'", owned.ID).Scan(&audits)
	if e != nil || audits != 3 {
		t.Fatalf("suspensions %d: %v", audits, e)
	}
}
