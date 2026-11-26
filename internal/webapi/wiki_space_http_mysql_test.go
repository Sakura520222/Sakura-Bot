// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/wikispaces"
)

func TestMySQLWikiSpaceHTTP(t *testing.T) {
	ctx := t.Context()
	raw := isolatedMySQLWikiStore(t).DB
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	must(err)
	runner.LockName = "http-wiki-" + database.NewUUIDv7Hex()
	_, err = runner.Apply(ctx, raw)
	must(err)
	mgr := &db.Manager{DB: raw}
	pdb := mgr.PlatformDB()
	ident := identity.NewService(pdb, database.DialectMySQL)
	repo := tenantstore.NewRepository(pdb)
	tid, cid := tenant.DefaultTenantID, tenant.DefaultCommunityID
	account := func(role string) *identity.SessionTokens {
		t.Helper()
		uid := database.NewUUIDv7Hex()
		_, err := raw.ExecContext(ctx, `INSERT INTO platform_users(id,username,display_name) VALUES(?,?,?)`, uid, uid, "fixture")
		must(err)
		_, err = raw.ExecContext(ctx, `INSERT INTO tenant_members(tenant_id,user_id,role) VALUES(?,?,?)`, tid, uid, role)
		must(err)
		p, err := ident.IssueSessionForPrincipal(ctx, identity.Principal{UserID: uid, TenantID: tid, Roles: []string{role}}, "192.0.2.1", "fixture")
		must(err)
		return p
	}
	owner, reviewer, reader := account(tenant.RoleTenantOwner), account(tenant.RoleModerator), account(tenant.RoleAnalyst)
	ownerCtx := tenant.WithContext(ctx, tenant.Context{ActorID: owner.Principal.UserID, TenantID: tid, Roles: owner.Principal.Roles})
	asset, err := repo.BindManagedChat(ownerCtx, cid, -10012345678, tenant.ChatTypeChannel, "fixture", "")
	must(err)
	archive := knowledgearchive.NewStore(pdb.Scoped(), database.DialectMySQL)
	_, err = archive.SetEnabled(ownerCtx, *asset, true)
	must(err)
	now := time.Now().Unix() + 1
	must(archive.Apply(ownerCtx, *asset, now, []knowledgearchive.Mutation{{MessageID: 77, ChangedAt: now, PublishedAt: now, Text: "private-context do not expose this whole row; reviewed quotation", ProtectionKnown: true}}))
	s := New(Deps{DB: mgr, ControlPlane: true, Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\n"), Logger: webTestLogger(), Identity: ident, TenantRepo: repo, KnowledgeArchive: archive})
	call := func(method, path string, user *identity.SessionTokens, input any, etag string, want int) *httptest.ResponseRecorder {
		t.Helper()
		d, err := json.Marshal(input)
		must(err)
		r := httptest.NewRequest(method, "https://wiki.example.test"+path, bytes.NewReader(d))
		r.Header.Set("Origin", "https://wiki.example.test")
		r.Header.Set("Content-Type", "application/json")
		if etag != "" {
			r.Header.Set("If-None-Match", etag)
		}
		if user != nil {
			r.AddCookie(&http.Cookie{Name: cookieNameHTTPS, Value: user.AccessToken})
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d %s, want %d", method, path, w.Code, w.Body.String(), want)
		}
		return w
	}
	data := func(w *httptest.ResponseRecorder, out any) {
		t.Helper()
		var env struct{ Data json.RawMessage }
		must(json.Unmarshal(w.Body.Bytes(), &env))
		must(json.Unmarshal(env.Data, out))
	}
	root := "/api/v1/communities/" + cid + "/wiki-spaces"
	call("GET", root, nil, nil, "", 401)
	var sp wikispaces.Space
	data(call("POST", root, owner, map[string]string{"name": "Wiki fixture", "slug": "city-guides"}, "", 201), &sp)
	path := root + "/" + sp.ID
	public := "/api/public/w/" + sp.Slug
	get := func() { t.Helper(); data(call("GET", path, owner, nil, "", 200), &sp) }
	grant := path + "/grants/" + asset.ID
	data(call("PUT", grant, owner, map[string]any{"version": 0, "enabled": true, "public": true}, "", 200), &wikispaces.Grant{})
	var refs []wikispaces.Evidence
	data(call("GET", path+"/sources/"+asset.ID, owner, nil, "", 200), &refs)
	if len(refs) != 1 {
		t.Fatal("missing evidence")
	}
	refs[0].Excerpt = "reviewed quotation"
	refs[0].Text = ""
	draft := func(slug, title string, links []string) wikispaces.Revision {
		t.Helper()
		var rev wikispaces.Revision
		data(call("POST", path+"/revisions", owner, wikispaces.DraftInput{Key: "fixture-" + slug, Title: title, Slug: slug, Markdown: "searchable chapter " + slug, Evidence: refs, Links: links}, "", 201), &rev)
		call("POST", path+"/revisions/"+rev.ID+"/review", owner, map[string]bool{"approve": true}, "", 403)
		call("POST", path+"/revisions/"+rev.ID+"/review", reviewer, map[string]bool{"approve": true}, "", 200)
		return rev
	}
	a, b := draft("alpha", "First chapter", []string{"beta"}), draft("beta", "Second chapter", nil)
	manifest := []string{a.ID, b.ID}
	publish := func() wikispaces.Publication {
		t.Helper()
		var p wikispaces.Publication
		get()
		data(call("POST", path+"/publications", owner, map[string]any{"version": sp.Version, "revisions": manifest}, "", 201), &p)
		return p
	}
	publish()
	call("GET", public, nil, nil, "", 404)
	call("GET", path+"/read", reader, nil, "", 403)
	call("PUT", path+"/readers/"+reader.Principal.UserID, owner, map[string]bool{"enabled": true}, "", 200)
	call("GET", path+"/read/pages/alpha", reader, nil, "", 200)
	call("GET", path+"/revisions", reader, nil, "", 403)
	get()
	data(call("PUT", path, owner, map[string]any{"version": sp.Version, "name": sp.Name, "enabled": true}, "", 200), &sp)
	call("GET", public, nil, nil, "", 404)
	pub := publish()
	for _, suffix := range []string{"", "/search?q=searchable", "/graph", "/pages/alpha", "/pages/alpha/citations/1"} {
		w := call("GET", public+suffix, nil, nil, "", 200)
		if w.Header().Get("ETag") == "" || !strings.Contains(w.Header().Get("Cache-Control"), "must-revalidate") || !strings.Contains(strings.Join(w.Header().Values("Vary"), ","), "Authorization") {
			t.Fatal("missing revalidation headers", suffix, w.Header())
		}
		for _, secret := range []string{"private-context", asset.ID, owner.Principal.UserID, tid, cid, sp.ID} {
			if strings.Contains(w.Body.String(), secret) {
				t.Fatal("private field returned at", suffix)
			}
		}
		switch suffix {
		case "/search?q=searchable":
			if !strings.Contains(w.Body.String(), "First chapter") || !strings.Contains(w.Body.String(), "Second chapter") {
				t.Fatal("search must match Markdown as well as titles")
			}
		case "/graph":
			if !strings.Contains(w.Body.String(), `"from":"alpha"`) || !strings.Contains(w.Body.String(), `"to":"beta"`) {
				t.Fatal("missing visible graph edge")
			}
		case "/pages/alpha/citations/1":
			if !strings.Contains(w.Body.String(), "reviewed quotation") {
				t.Fatal("missing reviewed excerpt")
			}
		}
		h := call("HEAD", public+suffix, nil, nil, "", 200)
		if h.Body.Len() != 0 || h.Header().Get("ETag") != w.Header().Get("ETag") {
			t.Fatal("HEAD mismatch", suffix)
		}
		call("GET", public+suffix, nil, nil, w.Header().Get("ETag"), 304)
	}
	call("GET", public+"/pages/alpha/citations/2", nil, nil, "", 404)
	call("POST", public, nil, nil, "", 401)
	call("GET", public+"/private", nil, nil, "", 401)
	old := call("GET", public+"/pages/alpha", nil, nil, "", 200).Header().Get("ETag")
	get()
	call("POST", path+"/withdraw", owner, map[string]int64{"version": sp.Version}, "", 200)
	call("GET", public+"/pages/alpha", nil, nil, old, 404)
	get()
	call("POST", path+"/publications/"+pub.ID+"/rollback", owner, map[string]int64{"version": sp.Version}, "", 200)
	call("GET", public+"/pages/alpha", nil, nil, "", 200)
	call("PUT", grant, owner, map[string]any{"version": 1, "enabled": false, "public": false}, "", 200)
	w := call("GET", public+"/pages/alpha", nil, nil, old, 404)
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("revoked error cache")
	}
	w = call("GET", public+"/search?q=searchable", nil, nil, "", 200)
	if strings.Contains(w.Body.String(), "First chapter") {
		t.Fatal("revoked search result")
	}
	w = call("GET", public+"/graph", nil, nil, "", 200)
	if strings.Contains(w.Body.String(), "alpha") {
		t.Fatal("revoked edge/node")
	}
	call("HEAD", public+"/pages/alpha/citations/1", nil, nil, old, 404)
}
