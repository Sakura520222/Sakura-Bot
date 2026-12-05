// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/mediaassets"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/wiki"
)

type originalWikiMessenger struct {
	mtproto.Messenger
	targets []any
	photo   int64
}

func (m *originalWikiMessenger) IsConnected() bool { return true }
func (m *originalWikiMessenger) SendMessage(_ context.Context, target any, _ string, _ mtproto.SendOptions) (int, error) {
	m.targets = append(m.targets, target)
	return 100, nil
}

func (m *originalWikiMessenger) ResolveChannel(context.Context, string) (*mtproto.ChannelInfo, error) {
	return &mtproto.ChannelInfo{ID: 864213, PhotoID: m.photo}, nil
}
func (m *originalWikiMessenger) DownloadProfilePhoto(context.Context, any, int64) ([]byte, int64, error) {
	return []byte{0xff, 0xd8, 0xff, byte(m.photo)}, m.photo, nil
}
func (m *originalWikiMessenger) GetMessages(context.Context, any, []int) ([]*mtproto.IncomingMessage, error) {
	return nil, nil
}

func TestMySQLOriginalWikiWebReplicas(t *testing.T)        { testOriginalWikiWebReplicas(t, true) }
func TestMySQLOriginalWikiCompatibilityMedia(t *testing.T) { testOriginalWikiWebReplicas(t, false) }
func testOriginalWikiWebReplicas(t *testing.T, withObjects bool) {
	ctx := t.Context()
	base := isolatedMySQLWikiStore(t)
	raw := base.DB
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	runner, e := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	must(e)
	runner.LockName = "old-web-" + database.NewUUIDv7Hex()
	_, e = runner.Apply(ctx, raw)
	must(e)
	const origin = "https://wiki.example.test"
	bridge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status" || r.Header.Get("X-Wiki-User") != "778899" || r.Header.Get("Authorization") != "Bearer "+wiki.AssistantBearer("synthetic-internal-secret") || r.Header.Get("X-Wiki-Session") == "" {
			t.Errorf("unexpected internal Wiki request: %s", r.URL.Path)
			w.WriteHeader(403)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ready"}`))
	}))
	defer bridge.Close()
	cfg := newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\nWIKI_LOGIN_ENABLED=true\nWIKI_LOGIN_ORIGIN="+origin+"\nWIKI_TELEGRAM_CLIENT_SECRET=fixture-secret\nQA_BOT_TOKEN=123456:fixture\nWIKI_ASSISTANT_ENABLED=true\nWIKI_ASSISTANT_URL="+bridge.URL+"\nINTERNAL_SERVICE_SECRET=synthetic-internal-secret\nREPORT_ADMIN_IDS=987654\n")
	static := t.TempDir()
	must(os.WriteFile(filepath.Join(static, "index.html"), []byte("original-wiki-spa"), 0600))
	mgr := &db.Manager{DB: raw}
	ident := identity.NewService(mgr.PlatformDB(), database.DialectMySQL)
	owner, e := ident.SetupLocalAdmin(ctx, "original_owner", "Owner", "StrongFixture!123")
	must(e)
	session, e := ident.IssueSessionForPrincipal(ctx, *owner, "192.0.2.1", "fixture")
	must(e)
	admin := []*http.Cookie{{Name: cookieNameHTTPS, Value: session.AccessToken}}
	_, e = ident.CreateInviteCode(ctx, "", "PRIVATE-WIKI", 1, time.Hour)
	must(e)
	other, e := ident.RegisterWithInvite(ctx, "PRIVATE-WIKI", "other_owner", "", "StrongFixture!123", "", "", "", "")
	must(e)
	foreign := []*http.Cookie{{Name: cookieNameHTTPS, Value: other.AccessToken}}
	_, e = raw.ExecContext(ctx, `INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,'tenant_admin','active')`, other.Principal.TenantID, owner.UserID)
	must(e)
	switched := *owner
	switched.TenantID = other.Principal.TenantID
	switchedSession, e := ident.IssueSessionForPrincipal(ctx, switched, "192.0.2.2", "fixture")
	must(e)
	switchedCookies := []*http.Cookie{{Name: cookieNameHTTPS, Value: switchedSession.AccessToken}}

	var bucket *fixtureWikiBucket
	var workerStorage *mediaassets.Store
	configureMedia := func(store *wiki.Store) *mediaassets.Store {
		if !withObjects {
			return nil
		}
		objects := mediaassets.New(raw, database.DialectMySQL, bucket.client(t), "s3-v41-fixture", nil)
		must(store.UseMedia(objects, "mirror"))
		return objects
	}
	if withObjects {
		bucket = newFixtureWikiBucket(t)
		workerStorage = configureMedia(base)
	}
	replica := func() *Server {
		store := wiki.NewStore(raw)
		objects := configureMedia(store)
		rt, e := wiki.NewHostedHTTPRuntime(ctx, store, cfg)
		must(e)
		return New(Deps{DB: mgr, Wiki: rt, MediaAssets: objects, Config: cfg, ControlPlane: true, Identity: ident, Logger: webTestLogger(), StaticDir: static})
	}
	first, second := replica(), replica()
	call := func(s *Server, method, path string, cookies []*http.Cookie, body any, etag string, want int) *httptest.ResponseRecorder {
		t.Helper()
		data, e := json.Marshal(body)
		must(e)
		r := httptest.NewRequest(method, origin+path, bytes.NewReader(data))
		r.Header.Set("Origin", origin)
		r.Header.Set("X-Wiki-Request", "1")
		r.Header.Set("Content-Type", "application/json")
		if etag != "" {
			r.Header.Set("If-None-Match", etag)
		}
		for _, c := range cookies {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: %d %s, want %d", method, path, w.Code, w.Body.String(), want)
		}
		return w
	}
	ch, e := base.RegisterChannel(ctx, wiki.ChannelEntity{ID: 864213, Title: "Original example", Username: "original_fixture", Broadcast: true}, "")
	must(e)
	settings := wiki.DefaultWikiConfig()
	settings.Enabled = true
	settings.Public = true
	settings.ProposalsEnabled = true
	settings.ProposalNotifications = true
	must(base.ConfigureChannel(ctx, ch.ID, settings, "fixture"))
	page := seedWebAPIPublishedPage(t, base, ch.ID, "fixture", "text", 101)
	call(first, "GET", "/wiki", nil, nil, "", 200)
	news := call(first, "GET", publicNewsFeedPath+"?mode=latest", nil, nil, "", 200)
	newsETag := news.Header().Get("ETag")
	if newsETag == "" || !strings.Contains(news.Body.String(), page.pageID) {
		t.Fatal("existing published article missing from the news feed", news.Body.String())
	}
	call(second, "GET", "/wiki/"+ch.ID+"/"+page.pageID, nil, nil, "", 200)
	pagePath := "/api/public/wiki/channels/" + ch.ID + "/pages/" + page.pageID
	w := call(first, "GET", pagePath, nil, nil, "", 200)
	etag := w.Header().Get("ETag")
	if etag == "" || !strings.Contains(w.Body.String(), page.revID) {
		t.Fatal("missing original revision/etag")
	}
	call(second, "HEAD", pagePath, nil, nil, etag, 304)
	call(first, "GET", "/api/wiki/admin/channels", nil, nil, "", 401)
	call(first, "GET", "/api/wiki/admin/channels", foreign, nil, "", 403)
	call(second, "GET", "/api/wiki/admin/channels", switchedCookies, nil, "", 403)
	call(second, "GET", "/api/wiki/admin/channels", admin, nil, "", 200)
	flags := call(first, "GET", "/api/v1/auth/session", admin, nil, "", 200)
	if !strings.Contains(flags.Body.String(), `"original_wiki_admin_access":true`) || !strings.Contains(flags.Body.String(), `"legacy_admin_access":false`) {
		t.Fatal("legacy scope was broadened")
	}
	call(first, "GET", "/api/system/status", admin, nil, "", 403)
	w = call(first, "POST", "/api/wiki/account/start", nil, map[string]string{"return_to": "/wiki"}, "", 200)
	var start struct {
		URL string `json:"authorization_url"`
	}
	must(json.Unmarshal(w.Body.Bytes(), &start))
	auth, e := url.Parse(start.URL)
	must(e)
	nonce, state, challenge := auth.Query().Get("nonce"), auth.Query().Get("state"), auth.Query().Get("code_challenge")
	calls := 0
	second.wikiExchange = func(_ context.Context, c wiki.LoginConfig, code, verifier, receivedNonce string) (*wiki.TelegramIdentity, error) {
		calls++
		sum := sha256.Sum256([]byte(verifier))
		if c.Origin != origin || code != "synthetic-code" || nonce == "" || state == "" || receivedNonce != nonce || base64.RawURLEncoding.EncodeToString(sum[:]) != challenge {
			t.Fatal("incorrect OIDC binding")
		}
		return &wiki.TelegramIdentity{TelegramID: 778899, Subject: []byte("verified-sub"), DisplayName: "Reader"}, nil
	}
	callback := "/api/wiki/account/callback?state=" + url.QueryEscape(state) + "&code=synthetic-code"
	browser := w.Result().Cookies()
	reader := call(second, "GET", callback, browser, nil, "", 303).Result().Cookies()
	if calls != 1 {
		t.Fatal("callback not exchanged")
	}
	call(second, "GET", callback, browser, nil, "", 303)
	if calls != 1 {
		t.Fatal("callback replay")
	}
	profile := call(first, "GET", "/api/wiki/account/session", reader, nil, "", 200)
	if !strings.Contains(profile.Body.String(), "Reader") {
		t.Fatal("reader session did not cross replicas")
	}
	call(first, "GET", "/api/wiki/assistant/status", reader, nil, "", 200)
	w = call(second, "POST", "/api/wiki/community/proposals", reader, map[string]any{"channel": ch.ID, "page": page.pageID, "revision": page.revID, "kind": "edit", "text": "Updated fixture title"}, "", 201)
	var proposal struct {
		ID string `json:"id"`
	}
	must(json.Unmarshal(w.Body.Bytes(), &proposal))
	call(first, "GET", "/api/wiki/admin/proposals/"+proposal.ID, foreign, nil, "", 403)
	call(first, "GET", "/api/wiki/admin/proposals/"+proposal.ID, admin, nil, "", 200)
	workerBot := &originalWikiMessenger{photo: 4207}
	worker := wiki.NewRuntime(base, cfg, func() (mtproto.Messenger, mtproto.Messenger) { return workerBot, workerBot })
	worker.Avatar = wiki.NewAvatarService(base, func() (mtproto.Messenger, mtproto.Messenger) { return workerBot, workerBot }, t.TempDir())
	worked, e := worker.RunHostedWebTask(ctx)
	must(e)
	if !worked || len(workerBot.targets) != 1 || workerBot.targets[0] != int64(987654) {
		t.Fatal("proposal notification not delivered")
	}
	worked, e = worker.RunHostedWebTask(ctx)
	must(e)
	if worked || len(workerBot.targets) != 1 {
		t.Fatal("duplicate proposal notification")
	}
	call(second, "POST", "/api/wiki/admin/proposals/"+proposal.ID, admin, map[string]string{"action": "rejected", "note": "fixture review"}, "", 200)
	w = call(first, "GET", "/api/wiki/community/proposals", reader, nil, "", 200)
	if !strings.Contains(w.Body.String(), "rejected") {
		t.Fatal("missing review result")
	}
	call(first, "POST", "/api/wiki/admin/channels/"+ch.ID+"/excluded/refresh", admin, nil, "", 202)
	call(second, "GET", "/api/wiki/admin/channels/"+ch.ID+"/excluded/refresh", admin, nil, "", 200)
	worked, e = worker.RunHostedWebTask(ctx)
	must(e)
	if !worked {
		t.Fatal("missing original repair work")
	}
	check := call(first, "GET", "/api/wiki/admin/channels/"+ch.ID+"/excluded/refresh", admin, nil, "", 200)
	if !strings.Contains(check.Body.String(), `"state":"done"`) {
		t.Fatalf("repair result %s", check.Body.String())
	}
	// A cold channel avatar is fetched by the original RPC owner. Both web
	// replicas then serve the same photo without any Telegram client.
	avatarPath := "/api/public/wiki/channels/" + ch.ID + "/avatar"
	imageDone := make(chan *httptest.ResponseRecorder, 1)
	imageCtx, stopImage := context.WithTimeout(ctx, 10*time.Second)
	defer stopImage()
	go func() {
		req := httptest.NewRequestWithContext(imageCtx, "GET", origin+avatarPath, nil)
		out := httptest.NewRecorder()
		first.ServeHTTP(out, req)
		imageDone <- out
	}()
	until := time.Now().Add(8 * time.Second)
	for time.Now().Before(until) {
		worked, e = worker.RunHostedWebTask(ctx)
		must(e)
		if worked {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	img := <-imageDone
	if img.Code != 200 || img.Header().Get("Content-Type") != "image/jpeg" || img.Header().Get("ETag") == "" {
		t.Fatalf("original avatar %d %s", img.Code, img.Body.String())
	}
	call(second, "HEAD", avatarPath, nil, nil, img.Header().Get("ETag"), 304)
	var object string
	var bytesStored int
	must(raw.QueryRowContext(ctx, `SELECT object_id,COALESCE(LENGTH(compat_image),0) FROM original_wiki_channel_avatars WHERE tenant_id=? AND channel_id=?`, tenant.DefaultTenantID, ch.ID).Scan(&object, &bytesStored))
	if withObjects && (object == "" || bytesStored != 0) || !withObjects && (object != "" || bytesStored == 0) {
		t.Fatal("avatar storage mode mismatch")
	}
	workerBot.photo = 4208
	_, e = raw.ExecContext(ctx, `UPDATE original_wiki_channel_avatars SET checked_at=0 WHERE tenant_id=? AND channel_id=?`, tenant.DefaultTenantID, ch.ID)
	must(e)
	call(first, "GET", avatarPath, nil, nil, "", 200)
	worked, e = worker.RunHostedWebTask(ctx)
	must(e)
	if !worked {
		t.Fatal("missing avatar refresh")
	}
	updated := call(second, "GET", avatarPath, nil, nil, img.Header().Get("ETag"), 200)
	if updated.Header().Get("ETag") == img.Header().Get("ETag") || bytes.Equal(img.Body.Bytes(), updated.Body.Bytes()) {
		t.Fatal("stale avatar returned")
	}
	if withObjects {
		var phase string
		must(raw.QueryRowContext(ctx, `SELECT status FROM media_objects WHERE tenant_id=? AND id=?`, tenant.DefaultTenantID, object).Scan(&phase))
		if phase != "deleting" {
			t.Fatal("old avatar not retired")
		}
		// Make this fixture's retired asset eligible without waiting the normal five-minute grace.
		_, e = raw.ExecContext(ctx, `UPDATE media_objects SET due_ms=0 WHERE tenant_id=? AND id=? AND status='deleting'`, tenant.DefaultTenantID, object)
		must(e)
		must(workerStorage.Collect(ctx))
		bucket.mu.Lock()
		writes, reads, deletes := bucket.writes, bucket.reads, bucket.deletes
		bucket.mu.Unlock()
		if writes != 2 || reads < 3 || deletes < 1 {
			t.Fatalf("signed object requests: PUT=%d read=%d DELETE=%d", writes, reads, deletes)
		}
	}
	// Transfer/disable is checked before stale conditional requests may return 304.
	repo := tenantstore.NewRepository(mgr.PlatformDB())
	otherCtx := tenant.WithContext(ctx, tenant.Context{TenantID: other.Principal.TenantID, ActorID: other.Principal.UserID, Roles: other.Principal.Roles})
	otherCid, e := repo.DefaultCommunityID(otherCtx)
	must(e)
	_, e = repo.BindManagedChat(otherCtx, otherCid, -1000000864213, tenant.ChatTypeChannel, "foreign", "")
	must(e)
	call(second, "GET", pagePath, nil, nil, etag, 404)
	news = call(second, "GET", publicNewsFeedPath+"?mode=latest", nil, nil, newsETag, 200)
	if strings.Contains(news.Body.String(), page.pageID) {
		t.Fatal("foreign channel article visible in the news feed")
	}
	w = call(first, "GET", "/api/public/wiki/channels", nil, nil, "", 200)
	if strings.Contains(w.Body.String(), ch.ID) {
		t.Fatal("foreign channel visible in directory")
	}
	call(first, "GET", "/api/wiki/admin/proposals/"+proposal.ID, admin, nil, "", 404)
	call(second, "GET", "/api/wiki/admin/channels/"+ch.ID+"/config", admin, nil, "", 404)
}
