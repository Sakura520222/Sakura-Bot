// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"bytes"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/storage"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/mediaassets"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestCommunityMediaHTTPIsolationAndLifecycle(t *testing.T) {
	var db *sql.DB
	s := openP1WrapupServer(t, "", nil, nil, func(raw *sql.DB) { db = raw })
	if _, err := db.Exec(`CREATE TABLE media_objects(id TEXT,tenant_id TEXT,community_id TEXT,object_id TEXT UNIQUE,module TEXT,backend TEXT,name TEXT,content_type TEXT,size_bytes INTEGER,digest TEXT,status TEXT,created_ms INTEGER,due_ms INTEGER,PRIMARY KEY(tenant_id,module,community_id,id));
 CREATE TABLE forward_message_mappings(tenant_id TEXT,community_id TEXT,media_asset TEXT);`); err != nil {
		t.Fatal(err)
	}
	local, err := storage.NewLocalFSStorage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store := mediaassets.New(db, database.DialectSQLite, local, "local", nil)
	s.deps.MediaAssets = store
	type user struct{ token, tid, community, uid string }
	register := func(name string) user {
		code := "MEDIA-" + name
		if _, err := s.identitySvc.CreateInviteCode(t.Context(), "", code, 1, time.Hour); err != nil {
			t.Fatal(err)
		}
		p, err := s.identitySvc.RegisterWithInvite(t.Context(), code, name, name, "TestOnlyPassword123", name, "en-US", "", "")
		if err != nil {
			t.Fatal(err)
		}
		ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: p.Principal.TenantID})
		id, err := s.tenantRepo.DefaultCommunityID(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return user{p.AccessToken, p.Principal.TenantID, id, p.Principal.UserID}
	}
	a, b := register("alice"), register("bob")
	const logical = "0000000000007000800000000000aa55"
	path := func(u user) string { return "/api/v1/communities/" + u.community + "/media/" + logical }
	call := func(method, p string, data []byte, actor user, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "https://console.test"+p, bytes.NewReader(data))
		r.Header.Set("Origin", "https://console.test")
		r.Header.Set("Content-Type", "application/octet-stream")
		if actor.token != "" {
			r.AddCookie(&http.Cookie{Name: cookieNameHTTPS, Value: actor.token})
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s -> %d want %d: %s", method, p, w.Code, status, w.Body.String())
		}
		return w
	}
	png := []byte("\x89PNG\r\n\x1a\nbytefixture")
	other := append(bytes.Clone(png), '2')
	call("PUT", path(a)+"?name=a.png", png, a, 200)
	call("PUT", path(a)+"?name=a.png", png, a, 200)
	call("PUT", path(a)+"?name=a.png", other, a, 409)
	call("PUT", path(b)+"?name=b.png", other, b, 200)
	ownerCtx := tenant.WithContext(t.Context(), tenant.Context{TenantID: a.tid, ActorID: a.uid})
	extraID, err := s.identitySvc.SaveCommunity(ownerCtx, "", identity.CommunityEdit{Name: "Scope", Slug: "scope", Locale: "en-US", Policy: tenant.AdminSyncModerator}, nil)
	if err != nil {
		t.Fatal(err)
	}
	extra := a
	extra.community = extraID
	call("PUT", path(extra)+"?name=extra.png", other, a, 200)
	c := register("carol")
	invite, err := s.identitySvc.InviteTeammate(ownerCtx, "carol", identity.TeamAssignment{Role: tenant.RoleAnalyst, CommunityIDs: []string{extraID}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.identitySvc.RespondTeamInvite(t.Context(), c.uid, invite, true, nil); err != nil {
		t.Fatal(err)
	}
	scoped, err := s.identitySvc.SwitchTenant(t.Context(), c.token, a.tid, "", "")
	if err != nil {
		t.Fatal(err)
	}
	c.token = scoped.AccessToken
	call("GET", path(extra), nil, c, 200)
	call("GET", path(a), nil, c, 403)
	call("DELETE", path(extra), nil, c, 403)
	call("DELETE", path(extra), nil, a, 200)
	call("GET", path(a), nil, user{}, 401)
	call("GET", path(a), nil, b, 404)
	call("DELETE", path(a), nil, b, 200)
	w := call("GET", path(a), nil, a, 200)
	if !bytes.Equal(w.Body.Bytes(), png) || w.Header().Get("Cache-Control") != "private, no-store" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("private payload or response policy mismatch")
	}
	call("DELETE", path(a), nil, a, 200)
	call("GET", path(a), nil, a, 404)
	if err := store.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	if w := call("GET", path(b), nil, b, 200); !bytes.Equal(w.Body.Bytes(), other) {
		t.Fatal("other tenant affected by cleanup")
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM media_objects WHERE tenant_id=?`, a.tid).Scan(&n); err != nil || n != 0 {
		t.Fatal("deleted asset not collected")
	}
	call("PUT", path(a)+"?name=untrusted.html", []byte("<html></html>"), a, 422)
}
