// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
)

func prepareTeamSchema(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, ddl := range []string{
		`CREATE TABLE team_invitations (id TEXT PRIMARY KEY,tenant_id TEXT,target_user_id TEXT,inviter_id TEXT,role TEXT,community_ids TEXT,status TEXT,expires_at TEXT,created_at TEXT)`,
		`CREATE TABLE team_community_grants (tenant_id TEXT,user_id TEXT,community_id TEXT,role TEXT,PRIMARY KEY(tenant_id,user_id,community_id))`,
		`CREATE TABLE team_audit_events (id TEXT PRIMARY KEY,tenant_id TEXT,actor_id TEXT,action TEXT,target_id TEXT,created_at TEXT)`,
	} {
		if _, err := db.Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}
}

func TestScopedTeamHTTP(t *testing.T) {
	s := openP1WrapupServer(t, "", nil, nil)
	register := func(name string) *identity.SessionTokens {
		code := "INVITE-" + name
		if _, err := s.identitySvc.CreateInviteCode(t.Context(), "", code, 1, time.Hour); err != nil {
			t.Fatal(err)
		}
		tokens, err := s.identitySvc.RegisterWithInvite(t.Context(), code, name, name, "TeamPassword123", name, "en-US", "", "")
		if err != nil {
			t.Fatal(err)
		}
		return tokens
	}
	a, b := register("alice"), register("bob")
	call := func(method, path, body, access, expected string, status int) (map[string]any, []*http.Cookie) {
		t.Helper()
		req := httptest.NewRequest(method, "https://console.test"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://console.test")
		if expected != "" {
			req.Header.Set("X-Tenant-ID", expected)
		}
		req.AddCookie(&http.Cookie{Name: cookieNameHTTPS, Value: access})
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s %s got %d want %d: %s", method, path, w.Code, status, w.Body.String())
		}
		var resp struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp.Data, w.Result().Cookies()
	}
	me, _ := call("GET", "/api/v1/auth/session", "", a.AccessToken, "", 200)
	other := me["community_id"].(string)
	community, _ := call("POST", "/api/v1/communities", `{"name":"Work","slug":"work","locale":"en-US","telegram_admin_sync_policy":"sync_moderator"}`, a.AccessToken, "", 200)
	cid := community["id"].(string)
	inv, _ := call("POST", "/api/v1/team/invites", `{"username":"bob","role":"community_admin","community_ids":["`+cid+`"]}`, a.AccessToken, "", 200)
	path := "/api/v1/team/invites/" + inv["id"].(string) + "/respond"
	call("POST", path, `{"accept":true}`, a.AccessToken, "", 404)
	call("POST", path, `{"accept":true}`, b.AccessToken, "", 200)
	_, cookies := call("POST", "/api/v1/team/switch", `{"tenant_id":"`+a.Principal.TenantID+`"}`, b.AccessToken, b.Principal.TenantID, 200)
	var access string
	for _, c := range cookies {
		if c.Name == cookieNameHTTPS {
			access = c.Value
		}
	}
	visible, _ := call("GET", "/api/v1/communities", "", access, "", 200)
	items := visible["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["id"] != cid || visible["can_bind_chats"] != true {
		t.Fatalf("community scope mismatch %+v", visible)
	}
	call("GET", "/api/v1/communities/"+other+"/managed-chats", "", access, "", 403)
	call("GET", "/api/v1/communities/"+cid+"/managed-chats", "", access, "", 200)
	call("GET", "/api/v1/team", "", access, "", 403)
	call("POST", "/api/v1/communities/"+cid+"/managed-chats/asset/knowledge/archive/search", `{"query":"test"}`, access, "", 403)
	edit := `{"name":"Renamed","locale":"en-US","telegram_admin_sync_policy":"strict_webui_only"}`
	call("PUT", "/api/v1/communities/"+cid, edit, access, b.Principal.TenantID, 409)
	call("PUT", "/api/v1/communities/"+other, edit, access, a.Principal.TenantID, 403)
	call("PUT", "/api/v1/communities/"+cid, edit, access, a.Principal.TenantID, 200)
	call("DELETE", "/api/v1/team/members/"+b.Principal.UserID, "", a.AccessToken, a.Principal.TenantID, 200)
	call("GET", "/api/v1/team/me", "", access, "", 401)
}
