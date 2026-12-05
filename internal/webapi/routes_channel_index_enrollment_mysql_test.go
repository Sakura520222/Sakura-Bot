// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	dbmanager "github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/channelsearch"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/channelindex"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func TestMySQLChannelIndexOwnerEnrollment(t *testing.T) {
	ctx := t.Context()
	db := isolatedMySQLWikiStore(t).DB
	runner, e := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if e != nil {
		t.Fatal(e)
	}
	runner.LockName = "index-" + database.NewUUIDv7Hex()
	if _, e = runner.Apply(ctx, db); e != nil {
		t.Fatal(e)
	}
	pdb := database.NewPlatformDB(db)
	repo := tenantstore.NewRepository(pdb)
	ident := identity.NewService(pdb, database.DialectMySQL)
	admission := channelindex.New(pdb, database.DialectMySQL)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := db.ExecContext(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	const peer = int64(-1000000007204)
	const main = int64(178)
	const creator = int64(7205)
	var public, protected, mainRemoved, ownerChanged, offline atomic.Bool
	var visits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		visits.Add(1)
		var q struct {
			Chat int64 `json:"chat_id"`
			User int64 `json:"user_id"`
		}
		if !strings.HasPrefix(r.URL.Path, "/bot178:fixture/") || json.NewDecoder(r.Body).Decode(&q) != nil || q.Chat != peer {
			t.Error("client selected unexpected Telegram credential or peer")
			w.WriteHeader(403)
			return
		}
		if offline.Load() {
			w.WriteHeader(503)
			return
		}
		switch r.URL.Path {
		case "/bot178:fixture/getChat":
			name := ""
			if public.Load() {
				name = "Index_Fixture"
			}
			fmt.Fprintf(w, `{"ok":true,"result":{"id":%d,"type":"channel","username":%q,"has_protected_content":%t}}`, peer, name, protected.Load())
		case "/bot178:fixture/getChatMember":
			role := "administrator"
			if q.User == main && mainRemoved.Load() {
				role = "left"
			} else if q.User == creator && !ownerChanged.Load() {
				role = "creator"
			}
			fmt.Fprintf(w, `{"ok":true,"result":{"status":%q,"user":{"id":%d,"is_bot":%t}}}`, role, q.User, q.User == main)
		default:
			t.Error("unexpected Telegram method")
			w.WriteHeader(400)
		}
	}))
	defer up.Close()
	server := New(Deps{Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\nTELEGRAM_BOT_TOKEN=178:fixture\n"), ControlPlane: true, Identity: ident, TenantRepo: repo, ChannelIndex: admission, DirectBotAPI: tg.NewDirectBotAPI(tg.WithDirectBaseURL(up.URL)), Logger: webTestLogger()})
	a, c, e := repo.CreateTenant(ctx, "channel-index-a", "A", "en-US", "UTC")
	if e != nil {
		t.Fatal(e)
	}
	b, bc, e := repo.CreateTenant(ctx, "channel-index-b", "B", "en-US", "UTC")
	if e != nil {
		t.Fatal(e)
	}
	account := func(tid, name, role string, tgid int64) *identity.SessionTokens {
		t.Helper()
		uid := database.NewUUIDv7Hex()
		exec("INSERT INTO platform_users(id,username,display_name) VALUES(?,?,?)", uid, name, name)
		exec("INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,?,'active')", tid, uid, role)
		if tgid > 0 {
			exec("INSERT INTO user_identities(id,user_id,provider,subject) VALUES(?,?,'telegram_oidc',?)", database.NewUUIDv7Hex(), uid, strconv.FormatInt(tgid, 10))
		}
		sess, e := ident.IssueSessionForPrincipal(ctx, identity.Principal{UserID: uid, TenantID: tid, Username: name, Roles: []string{role}}, "192.0.2.7", "fixture")
		if e != nil {
			t.Fatal(e)
		}
		return sess
	}
	owner := account(a.ID, "channel_owner", tenant.RoleTenantOwner, creator)
	other := account(b.ID, "foreign_owner", tenant.RoleTenantOwner, 801)
	delegated := account(a.ID, "channel_admin", tenant.RoleTenantAdmin, creator+1)
	unlinked := account(a.ID, "unlinked_admin", tenant.RoleTenantAdmin, 0)
	scoped := tenant.WithContext(ctx, tenant.Context{TenantID: a.ID, CommunityID: c.ID, ActorID: owner.Principal.UserID, Roles: []string{tenant.RoleTenantOwner}})
	foreign := tenant.WithContext(ctx, tenant.Context{TenantID: b.ID, CommunityID: bc.ID, ActorID: other.Principal.UserID})
	ch, e := repo.BindManagedChat(scoped, c.ID, peer, tenant.ChatTypeChannel, "Fixture", "")
	if e != nil {
		t.Fatal(e)
	}
	base := "/api/v1/communities/" + c.ID + "/managed-chats/" + ch.ID + "/channel-index"
	request := func(who *identity.SessionTokens, method, path string, body any, csrf bool, want int) channelindex.Enrollment {
		t.Helper()
		encoded, _ := json.Marshal(body)
		r := httptest.NewRequest(method, "https://console.test"+path, bytes.NewReader(encoded))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", "https://console.test")
		if csrf {
			r.Header.Set("X-CSRF-Token", who.CSRFToken)
		}
		r.AddCookie(&http.Cookie{Name: cookieNameHTTPS, Value: who.AccessToken})
		res := httptest.NewRecorder()
		server.ServeHTTP(res, r)
		if res.Code != want {
			t.Fatalf("%s %s as %s got %d want %d: %s", method, path, who.Principal.Username, res.Code, want, res.Body.String())
		}
		if strings.Contains(res.Body.String(), "178:fixture") || strings.Contains(res.Body.String(), "creator_telegram_id") {
			t.Fatal("response exposed credential or creator linkage")
		}
		var env struct{ Data channelindex.Enrollment }
		if e := json.Unmarshal(res.Body.Bytes(), &env); e != nil {
			t.Fatal(e)
		}
		return env.Data
	}
	grant := map[string]any{"consent": true, "revision": 0}
	v := request(owner, "GET", base, nil, false, 200)
	if v.Enabled || v.PublicConsent || v.Revision != 0 {
		t.Fatal("pre-existing implicit enrollment")
	}
	request(owner, "PUT", base, grant, false, 403)
	request(other, "PUT", base, grant, true, 404)
	request(owner, "PUT", base, map[string]any{"revision": 0, "consent": true, "main_bot_id": 999}, true, 400)
	request(owner, "PUT", base, map[string]any{"revision": 0, "consent": false}, true, 400)
	request(unlinked, "PUT", base, grant, true, 403)
	if visits.Load() != 0 {
		t.Fatal("unauthorized request reached Telegram")
	}
	request(delegated, "PUT", base, grant, true, 403) // Telegram admin is not the creator.
	mainRemoved.Store(true)
	request(owner, "PUT", base, grant, true, 403)
	mainRemoved.Store(false)
	protected.Store(true)
	request(owner, "PUT", base, grant, true, 403)
	protected.Store(false)
	offline.Store(true)
	request(owner, "PUT", base, grant, true, 503)
	offline.Store(false)
	v = request(owner, "PUT", base, grant, true, 200)
	if v.Revision != 1 || !v.Enabled || v.PublicConsent || v.PublicSince != 0 || v.StartedAt <= 0 {
		t.Fatal("private enrollment", v)
	}
	firstStart := v.StartedAt
	consent := map[string]any{"revision": 1, "enabled": true, "consent": true}
	request(owner, "PUT", base+"/public-consent", consent, true, 403) // Private channel.
	public.Store(true)
	request(owner, "PUT", base+"/public-consent", map[string]any{"revision": 1, "enabled": true}, true, 400)
	v = request(owner, "PUT", base+"/public-consent", consent, true, 200)
	if v.Revision != 2 || !v.PublicConsent || v.PublicUsername != "index_fixture" || v.PublicSince < v.StartedAt || v.StartedAt != firstStart {
		t.Fatal("public consent", v)
	}
	permit, e := admission.Admit(scoped, *ch, main, true, server.verifyIndexMain)
	if e != nil || permit.Revision != 2 {
		t.Fatal("live permit", permit, e)
	}
	if _, e = admission.Current(foreign, *ch, main, false); !errors.Is(e, channelindex.ErrInactive) {
		t.Fatal("foreign permit", e)
	}
	if _, e = admission.Current(scoped, *ch, 999, false); !errors.Is(e, channelindex.ErrInactive) {
		t.Fatal("custom Bot accepted", e)
	}
	ownerChanged.Store(true)
	if _, e = admission.Admit(scoped, *ch, main, true, server.verifyIndexMain); !errors.Is(e, channelindex.ErrTelegram) {
		t.Fatal("stale creator accepted", e)
	}
	ownerChanged.Store(false)
	protected.Store(true)
	if _, e = admission.Admit(scoped, *ch, main, false, server.verifyIndexMain); !errors.Is(e, channelindex.ErrTelegram) {
		t.Fatal("protected source accepted", e)
	}
	protected.Store(false)
	public.Store(false)
	if _, e = admission.Admit(scoped, *ch, main, true, server.verifyIndexMain); !errors.Is(e, channelindex.ErrTelegram) {
		t.Fatal("private channel accepted by public admission", e)
	}
	public.Store(true)
	offline.Store(true)
	request(owner, "DELETE", base, map[string]any{"revision": 1}, true, 409)
	v = request(delegated, "PUT", base+"/public-consent", map[string]any{"revision": 2, "enabled": false}, true, 200)
	if v.Revision != 3 || !v.Enabled || v.PublicConsent || v.PublicSince != 0 {
		t.Fatal("withdraw public consent", v)
	}
	checkGate := func(revision int64, public bool) error {
		return pdb.Scoped().WithTenantTx(scoped, nil, func(tx *database.TenantTx) error { return admission.Gate(scoped, tx, *ch, main, revision, public) })
	}
	if e = checkGate(2, false); !errors.Is(e, channelindex.ErrConflict) {
		t.Fatal("stale revision accepted", e)
	}
	if e = checkGate(3, true); !errors.Is(e, channelindex.ErrInactive) {
		t.Fatal("revoked public permit accepted", e)
	}
	if e = checkGate(3, false); e != nil {
		t.Fatal("private consent inadvertently lost", e)
	}
	v = request(unlinked, "DELETE", base, map[string]any{"revision": 3}, true, 200)
	if v.Enabled || v.PublicConsent || v.Revision != 4 {
		t.Fatal("disabled enrollment", v)
	}
	if e = checkGate(4, false); !errors.Is(e, channelindex.ErrInactive) {
		t.Fatal("disabled collection accepted", e)
	}
	offline.Store(false)
	v = request(owner, "PUT", base, map[string]any{"revision": 4, "consent": true}, true, 200)
	if v.Revision != 5 || v.StartedAt <= firstStart || v.PublicConsent {
		t.Fatal("old grant revived", v)
	}
	var archiveCount, auditCount int
	e = db.QueryRow("SELECT COUNT(*) FROM private_knowledge_archives WHERE tenant_id=? AND managed_chat_id=?", a.ID, ch.ID).Scan(&archiveCount)
	if e != nil || archiveCount != 0 {
		t.Fatal("legacy archive was changed", e, archiveCount)
	}
	e = db.QueryRow("SELECT COUNT(*) FROM audit_events WHERE tenant_id=? AND action LIKE 'channel_index.%'", a.ID).Scan(&auditCount)
	if e != nil || auditCount != 5 {
		t.Fatal("audit records", e, auditCount)
	}
	t.Run("source_edited_after_public_search", func(t *testing.T) {
		publicGrant, err := admission.SetPublic(scoped, c.ID, ch.ID, v.Revision, main, true, server.verifyIndexMain)
		if err != nil {
			t.Fatal(err)
		}
		archive := knowledgearchive.NewStore(pdb.Scoped(), database.DialectMySQL)
		if _, err = archive.SetEnabled(scoped, *ch, true); err != nil {
			t.Fatal(err)
		}
		published := publicGrant.StartedAt/1000 + 2
		source := knowledgearchive.Mutation{MessageID: 551, PublishedAt: published, ChangedAt: published, Text: "synthetic current post", ProtectionKnown: true}
		if err = archive.ApplyBotPost(scoped, *ch, 91, source); err != nil {
			t.Fatal(err)
		}
		scope := channelsearch.Scope{TenantID: a.ID, CommunityID: c.ID, AssetID: ch.ID, Generation: publicGrant.StartedAt}
		ref := channelsearch.Reference{Scope: scope, MessageID: source.MessageID, Revision: 1}
		key := fmt.Sprintf("%s/%s/%s/%d/%d", scope.TenantID, scope.CommunityID, scope.AssetID, scope.Generation, ref.MessageID)
		index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"hits": map[string]any{"hits": []any{map[string]any{"_id": fmt.Sprintf("%x", sha256.Sum256([]byte(key))), "_source": ref}}}})
		}))
		defer index.Close()
		search := &Server{deps: Deps{Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\nTELEGRAM_BOT_TOKEN=178:fixture\nSAKURA_CHANNEL_INDEX_URL="+index.URL+"\nSAKURA_CHANNEL_INDEX_PREFIX=fixture-public\n"), ChannelIndex: admission, DB: &dbmanager.Manager{DB: db}, DirectBotAPI: server.deps.DirectBotAPI}}
		read, err := search.preparePublicChannelPosts(ctx, "synthetic", 1)
		if err != nil {
			t.Fatal(err)
		}
		calls := visits.Load()
		first := read(ctx)
		if len(first.Items) != 1 || first.Items[0].Excerpt != source.Text {
			t.Fatal("eligible hit missing", first)
		}
		source.Text = "synthetic revision"
		source.ChangedAt++
		if err = archive.ApplyBotPost(scoped, *ch, 92, source); err != nil {
			t.Fatal(err)
		}
		if next := read(ctx); len(next.Items) != 0 || visits.Load() != calls {
			t.Fatal("returned stale excerpt or repeated Telegram calls", next)
		}
	})
	if e = repo.RemoveManagedChat(scoped, c.ID, ch.ID); e != nil {
		t.Fatal(e)
	}
	if _, e = admission.Current(scoped, *ch, main, false); !errors.Is(e, channelindex.ErrInactive) {
		t.Fatal("detached asset active", e)
	}
	replacement, e := repo.BindManagedChat(foreign, bc.ID, peer, tenant.ChatTypeChannel, "Other", "")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = admission.Current(foreign, *replacement, main, false); !errors.Is(e, channelindex.ErrInactive) {
		t.Fatal("new owner inherited consent", e)
	}
}
